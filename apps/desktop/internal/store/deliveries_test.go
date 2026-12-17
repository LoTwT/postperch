package store

import (
	"context"
	"encoding/json"
	"math"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/LoTwT/postperch/apps/desktop/internal/domain"
)

func createTestMessage(t *testing.T, st *SQLiteStore, sourceID, extID string) domain.Message {
	t.Helper()
	out, err := st.MessageCreate(context.Background(), domain.MessageCreateInput{
		SourceID:    sourceID,
		ExternalID:  extID,
		Kind:        "note",
		Title:       "Title " + extID,
		Content:     "Body " + extID,
		ContentType: domain.ContentTypePlain,
	})
	if err != nil {
		t.Fatalf("MessageCreate(%s/%s): %v", sourceID, extID, err)
	}
	return out.Message
}

func mustDecodeDeliveryErrorCode(t *testing.T, raw json.RawMessage) string {
	t.Helper()
	var errObj domain.DeliveryError
	if err := json.Unmarshal(raw, &errObj); err != nil {
		t.Fatalf("unmarshal delivery error %q: %v", string(raw), err)
	}
	return errObj.Code
}

func TestTargetConfigsCRUDAndR5aInvariants(t *testing.T) {
	baseTime := time.Date(2026, 4, 2, 10, 0, 0, 0, time.UTC)
	clock := newStepClock(baseTime)
	st := openTestStore(t, Options{
		Clock:       clock,
		IDGenerator: newSeqIDGen("id"),
		LeaseTTL:    30 * time.Second,
	})
	ctx := context.Background()
	msg := createTestMessage(t, st, "src-1", "ext-r5a")

	// 1. DeliveryCreate against missing target returns not_found and inserts 0 rows (never config_revision=0).
	if _, err := st.DeliveryCreate(ctx, domain.DeliveryCreateInput{
		MessageID: msg.ID,
		TargetID:  "webhook-missing",
		RequestID: "req-missing",
	}); !domain.IsErrorCode(err, domain.ErrCodeNotFound) {
		t.Fatalf("DeliveryCreate missing target: got %v, want not_found", err)
	}
	if count := mustCountRows(t, st.db, "deliveries"); count != 0 {
		t.Fatalf("deliveries count = %d, want 0", count)
	}

	// 2. Create target config -> instance_id assigned, config_revision = 1; duplicate active target rejected.
	t1, err := st.TargetConfigCreate(ctx, domain.TargetConfigCreateInput{
		TargetID:            "webhook-1",
		PluginInstanceID:    "plug-1",
		DestinationMetaJSON: json.RawMessage(`{"url":"https://dest-a.example/hook"}`),
		Idempotency:         domain.TargetIdempotencyDeliveryID,
		MaxAttempts:         3,
	})
	if err != nil {
		t.Fatalf("TargetConfigCreate: %v", err)
	}
	if t1.InstanceID == "" || t1.ConfigRevision != 1 || t1.DeletedAt != nil || t1.MaxAttempts != 3 {
		t.Fatalf("unexpected created target config: %+v", t1)
	}
	if _, err := st.TargetConfigCreate(ctx, domain.TargetConfigCreateInput{
		TargetID:         "webhook-1",
		PluginInstanceID: "plug-2",
		Idempotency:      domain.TargetIdempotencyUnknown,
	}); !domain.IsErrorCode(err, domain.ErrCodeConflict) {
		t.Fatalf("duplicate active TargetConfigCreate: got %v, want conflict", err)
	}

	// 3. Monotonic revision CAS: advance 1 -> 2 -> 3; reject non-positive, stale/reused, and regressed revisions.
	clock.Advance(time.Second)
	t1v2, err := st.TargetConfigUpdate(ctx, domain.TargetConfigUpdateInput{
		TargetID:            "webhook-1",
		ExpectedRevision:    1,
		DestinationMetaJSON: json.RawMessage(`{"url":"https://dest-a.example/hook-v2"}`),
	})
	if err != nil {
		t.Fatalf("TargetConfigUpdate 1->2: %v", err)
	}
	if t1v2.ConfigRevision != 2 || t1v2.InstanceID != t1.InstanceID {
		t.Fatalf("unexpected updated target config: %+v", t1v2)
	}

	// Non-positive expected_revision / new_revision -> invalid_argument.
	if _, err := st.TargetConfigUpdate(ctx, domain.TargetConfigUpdateInput{
		TargetID:         "webhook-1",
		ExpectedRevision: 0,
	}); !domain.IsErrorCode(err, domain.ErrCodeInvalidArgument) {
		t.Fatalf("update with expected_revision=0: got %v, want invalid_argument", err)
	}
	if _, err := st.TargetConfigUpdate(ctx, domain.TargetConfigUpdateInput{
		TargetID:         "webhook-1",
		ExpectedRevision: 2,
		NewRevision:      domain.Ptr(int64(0)),
	}); !domain.IsErrorCode(err, domain.ErrCodeInvalidArgument) {
		t.Fatalf("update with new_revision=0: got %v, want invalid_argument", err)
	}

	// Stale expected_revision (reusing old revision 1) -> conflict.
	if _, err := st.TargetConfigUpdate(ctx, domain.TargetConfigUpdateInput{
		TargetID:         "webhook-1",
		ExpectedRevision: 1,
	}); !domain.IsErrorCode(err, domain.ErrCodeConflict) {
		t.Fatalf("update with stale expected_revision=1: got %v, want conflict", err)
	}

	// Reusing current revision (2) or regressing to 1 via NewRevision -> conflict.
	for _, badRev := range []int64{1, 2} {
		if _, err := st.TargetConfigUpdate(ctx, domain.TargetConfigUpdateInput{
			TargetID:         "webhook-1",
			ExpectedRevision: 2,
			NewRevision:      domain.Ptr(badRev),
		}); !domain.IsErrorCode(err, domain.ErrCodeConflict) {
			t.Fatalf("update with NewRevision=%d (current=2): got %v, want conflict", badRev, err)
		}
	}

	// 4. Create a pending delivery bound to (t1.InstanceID, rev=2), then soft-delete webhook-1.
	clock.Advance(time.Second)
	oldDelOut, err := st.DeliveryCreate(ctx, domain.DeliveryCreateInput{
		MessageID: msg.ID,
		TargetID:  "webhook-1",
		RequestID: "req-old-target",
	})
	if err != nil {
		t.Fatalf("DeliveryCreate on rev=2: %v", err)
	}
	if oldDelOut.Delivery.TargetInstanceID != t1.InstanceID || oldDelOut.Delivery.ConfigRevision != 2 {
		t.Fatalf("delivery not bound to (inst, rev=2): %+v", oldDelOut.Delivery)
	}

	clock.Advance(time.Second)
	deleted, err := st.TargetConfigDelete(ctx, "webhook-1")
	if err != nil {
		t.Fatalf("TargetConfigDelete: %v", err)
	}
	if deleted.DeletedAt == nil || deleted.InstanceID != t1.InstanceID || deleted.ConfigRevision != 2 {
		t.Fatalf("tombstone did not preserve instance_id/config_revision/deleted_at: %+v", deleted)
	}

	// Active lookup fails with not_found; by-instance lookup still returns tombstone.
	if _, err := st.TargetConfigGet(ctx, "webhook-1"); !domain.IsErrorCode(err, domain.ErrCodeNotFound) {
		t.Fatalf("TargetConfigGet soft-deleted target: got %v, want not_found", err)
	}
	tombstone, err := st.TargetConfigGetByInstanceID(ctx, t1.InstanceID)
	if err != nil || tombstone.DeletedAt == nil {
		t.Fatalf("TargetConfigGetByInstanceID tombstone: (%+v, %v)", tombstone, err)
	}

	// DeliveryCreate against soft-deleted target returns not_found.
	if _, err := st.DeliveryCreate(ctx, domain.DeliveryCreateInput{
		MessageID: msg.ID,
		TargetID:  "webhook-1",
		RequestID: "req-after-delete",
	}); !domain.IsErrorCode(err, domain.ErrCodeNotFound) {
		t.Fatalf("DeliveryCreate on soft-deleted target: got %v, want not_found", err)
	}

	// 5. Recreate same target_id "webhook-1" -> MUST allocate brand-new instance_id and revision 1.
	clock.Advance(time.Second)
	t2, err := st.TargetConfigCreate(ctx, domain.TargetConfigCreateInput{
		TargetID:            "webhook-1",
		PluginInstanceID:    "plug-new",
		DestinationMetaJSON: json.RawMessage(`{"url":"https://dest-b.example/hook"}`),
		Idempotency:         domain.TargetIdempotencyDeliveryID,
		MaxAttempts:         3,
	})
	if err != nil {
		t.Fatalf("recreate webhook-1: %v", err)
	}
	if t2.InstanceID == t1.InstanceID || t2.ConfigRevision != 1 {
		t.Fatalf("recreated target reused instance_id or wrong revision: old=%+v new=%+v", t1, t2)
	}

	activeList, err := st.TargetConfigList(ctx, false)
	if err != nil {
		t.Fatalf("TargetConfigList(active): %v", err)
	}
	if len(activeList) != 1 || activeList[0].InstanceID != t2.InstanceID {
		t.Fatalf("activeList = %+v, want only %s", activeList, t2.InstanceID)
	}
	allList, err := st.TargetConfigList(ctx, true)
	if err != nil {
		t.Fatalf("TargetConfigList(all): %v", err)
	}
	if len(allList) != 2 {
		t.Fatalf("allList len = %d, want 2 (active + tombstone)", len(allList))
	}

	// Create a new delivery bound to the recreated target t2 (later in queue than oldDelOut).
	clock.Advance(time.Second)
	newDelOut, err := st.DeliveryCreate(ctx, domain.DeliveryCreateInput{
		MessageID: msg.ID,
		TargetID:  "webhook-1",
		RequestID: "req-new-target",
	})
	if err != nil {
		t.Fatalf("DeliveryCreate on recreated target: %v", err)
	}
	if newDelOut.Delivery.TargetInstanceID != t2.InstanceID || newDelOut.Delivery.ConfigRevision != 1 {
		t.Fatalf("new delivery not bound to t2: %+v", newDelOut.Delivery)
	}

	// 6. DeliveryClaim MUST immediately settle the stale pending oldDelOut (!send_attempted -> failed)
	//    and skip straight to newDelOut without routing oldDelOut to destination B or jamming the queue!
	clock.Advance(time.Second)
	claimOut, err := st.DeliveryClaim(ctx, domain.DeliveryClaimInput{TargetID: "webhook-1"})
	if err != nil {
		t.Fatalf("DeliveryClaim after recreate: %v", err)
	}
	if claimOut.Delivery == nil || claimOut.Delivery.ID != newDelOut.Delivery.ID || claimOut.Delivery.TargetInstanceID != t2.InstanceID {
		t.Fatalf("DeliveryClaim claimed wrong delivery: %+v (want %s)", claimOut.Delivery, newDelOut.Delivery.ID)
	}

	oldSettled, err := st.DeliveryGet(ctx, oldDelOut.Delivery.ID)
	if err != nil {
		t.Fatalf("DeliveryGet historical deleted-target delivery: %v", err)
	}
	if oldSettled.Status != domain.DeliveryStatusFailed || mustDecodeDeliveryErrorCode(t, oldSettled.ErrorJSON) != "target_deleted" {
		t.Fatalf("stale pending delivery settled as %+v, want failed(target_deleted)", oldSettled)
	}

	// Historical delivery for deleted target remains queryable via MessageGet and DeliveryList.
	msgOut, err := st.MessageGet(ctx, msg.ID)
	if err != nil {
		t.Fatalf("MessageGet with deleted-target delivery: %v", err)
	}
	if len(msgOut.Deliveries) != 2 || msgOut.Deliveries[0].ID != oldDelOut.Delivery.ID || msgOut.Deliveries[1].ID != newDelOut.Delivery.ID {
		t.Fatalf("MessageGet deliveries = %+v", msgOut.Deliveries)
	}
}

func TestDeliveryR5bMonotonicSendAttemptedAndRetryMatrix(t *testing.T) {
	baseTime := time.Date(2026, 4, 2, 11, 0, 0, 0, time.UTC)
	clock := newStepClock(baseTime)
	dbPath := filepath.Join(t.TempDir(), "r5b.sqlite")
	st := openTestStore(t, Options{
		DBPath:      dbPath,
		Clock:       clock,
		IDGenerator: newSeqIDGen("r5b"),
		LeaseTTL:    10 * time.Second,
	})
	ctx := context.Background()
	msg := createTestMessage(t, st, "src-1", "ext-r5b")

	// Scenario A: !send_attempted + config changed before MarkDeliverySendAttempted -> failed.
	tgtA, err := st.TargetConfigCreate(ctx, domain.TargetConfigCreateInput{
		TargetID:         "tgt-never-sent",
		PluginInstanceID: "plug-a",
		Idempotency:      domain.TargetIdempotencyDeliveryID,
		MaxAttempts:      3,
	})
	if err != nil {
		t.Fatalf("create tgtA: %v", err)
	}
	delAOut, err := st.DeliveryCreate(ctx, domain.DeliveryCreateInput{
		MessageID: msg.ID,
		TargetID:  tgtA.TargetID,
		RequestID: "req-never-sent",
	})
	if err != nil {
		t.Fatalf("DeliveryCreate A: %v", err)
	}
	claimA, err := st.DeliveryClaim(ctx, domain.DeliveryClaimInput{TargetID: tgtA.TargetID})
	if err != nil || claimA.Delivery == nil {
		t.Fatalf("DeliveryClaim A: (%+v, %v)", claimA, err)
	}
	// Config changes BEFORE MarkDeliverySendAttempted runs.
	if _, err := st.TargetConfigUpdate(ctx, domain.TargetConfigUpdateInput{
		TargetID:            tgtA.TargetID,
		ExpectedRevision:    1,
		DestinationMetaJSON: json.RawMessage(`{"url":"https://dest-b.example"}`),
	}); err != nil {
		t.Fatalf("update tgtA: %v", err)
	}
	settledA, err := st.MarkDeliverySendAttempted(ctx, claimA.Delivery.ID, *claimA.Delivery.ClaimID)
	if !domain.IsErrorCode(err, domain.ErrCodeConflict) {
		t.Fatalf("MarkDeliverySendAttempted after config change: got err=%v, want conflict", err)
	}
	if settledA.Status != domain.DeliveryStatusFailed || settledA.SendAttempted || mustDecodeDeliveryErrorCode(t, settledA.ErrorJSON) != "target_config_changed" {
		t.Fatalf("never-sent delivery settled as %+v, want failed(target_config_changed) with send_attempted=false", settledA)
	}
	// Verify DB persisted failed and send_attempted=0 (F10: check query error).
	var rawStatus string
	var rawSendAttempted int
	if err := st.db.QueryRowContext(ctx, "SELECT status, send_attempted FROM deliveries WHERE id = ?", delAOut.Delivery.ID).Scan(&rawStatus, &rawSendAttempted); err != nil {
		t.Fatalf("query delivery A state: %v", err)
	}
	if rawStatus != "failed" || rawSendAttempted != 0 {
		t.Fatalf("DB delivery A = (%q, %d), want (failed, 0)", rawStatus, rawSendAttempted)
	}

	// Scenario B (R5-b core): send_attempted=true -> abandon returns to pending ->
	// config changed/deleted -> claim / pre-send / lease-expiry / restart ALL settle to unknown!
	runAttemptedThenMutated := func(name string, mutateTarget func(targetID string), triggerPath string) {
		t.Run(name, func(t *testing.T) {
			targetID := "tgt-" + name
			if _, err := st.TargetConfigCreate(ctx, domain.TargetConfigCreateInput{
				TargetID:         targetID,
				PluginInstanceID: "plug-" + name,
				Idempotency:      domain.TargetIdempotencyDeliveryID,
				MaxAttempts:      3,
			}); err != nil {
				t.Fatalf("create %s: %v", targetID, err)
			}
			delOut, err := st.DeliveryCreate(ctx, domain.DeliveryCreateInput{
				MessageID: msg.ID,
				TargetID:  targetID,
				RequestID: "req-" + name,
			})
			if err != nil {
				t.Fatalf("DeliveryCreate %s: %v", name, err)
			}

			// Attempt 1: claim -> MarkDeliverySendAttempted -> abandon back to pending.
			c1, err := st.DeliveryClaim(ctx, domain.DeliveryClaimInput{TargetID: targetID})
			if err != nil || c1.Delivery == nil {
				t.Fatalf("claim 1 %s: (%+v, %v)", name, c1, err)
			}
			marked, err := st.MarkDeliverySendAttempted(ctx, c1.Delivery.ID, *c1.Delivery.ClaimID)
			if err != nil || !marked.SendAttempted {
				t.Fatalf("MarkDeliverySendAttempted %s: (%+v, %v)", name, marked, err)
			}
			clock.Advance(time.Second)
			abandoned, err := st.DeliveryAbandon(ctx, domain.DeliveryAbandonInput{
				DeliveryID: c1.Delivery.ID,
				ClaimID:    *c1.Delivery.ClaimID,
			})
			if err != nil {
				t.Fatalf("DeliveryAbandon %s: %v", name, err)
			}
			if abandoned.Status != domain.DeliveryStatusPending || !abandoned.SendAttempted {
				t.Fatalf("after abandon: status=%q send_attempted=%v, want pending & true", abandoned.Status, abandoned.SendAttempted)
			}

			switch triggerPath {
			case "claim_evict":
				mutateTarget(targetID)
				c2, err := st.DeliveryClaim(ctx, domain.DeliveryClaimInput{TargetID: targetID})
				if err != nil {
					t.Fatalf("claim 2 %s: %v", name, err)
				}
				if c2.Delivery != nil {
					t.Fatalf("expected nil claim after target mutated, got %+v", c2.Delivery)
				}
			case "pre_send":
				c2, err := st.DeliveryClaim(ctx, domain.DeliveryClaimInput{TargetID: targetID})
				if err != nil || c2.Delivery == nil || !c2.Delivery.SendAttempted {
					t.Fatalf("claim 2 %s: (%+v, %v)", name, c2, err)
				}
				mutateTarget(targetID)
				settled, err := st.MarkDeliverySendAttempted(ctx, c2.Delivery.ID, *c2.Delivery.ClaimID)
				if !domain.IsErrorCode(err, domain.ErrCodeConflict) {
					t.Fatalf("pre-send MarkDeliverySendAttempted: got err=%v, want conflict", err)
				}
				if settled.Status != domain.DeliveryStatusUnknown {
					t.Fatalf("pre-send settled status = %q, want unknown", settled.Status)
				}
			case "lease_expire_after_restart":
				c2, err := st.DeliveryClaim(ctx, domain.DeliveryClaimInput{TargetID: targetID})
				if err != nil || c2.Delivery == nil || !c2.Delivery.SendAttempted {
					t.Fatalf("claim 2 %s: (%+v, %v)", name, c2, err)
				}
				mutateTarget(targetID)
				clock.Advance(15 * time.Second)

				// Reopen store to prove send_attempted persists across crash/restart.
				reopened, err := Open(ctx, Options{DBPath: dbPath, Clock: clock, LeaseTTL: 10 * time.Second})
				if err != nil {
					t.Fatalf("reopen store: %v", err)
				}
				defer func() {
					if err := reopened.Close(); err != nil {
						t.Errorf("close reopened store: %v", err)
					}
				}()
				rec, err := reopened.RecoverExpiredLeases(ctx)
				if err != nil {
					t.Fatalf("RecoverExpiredLeases after restart: %v", err)
				}
				if rec.SettledCount != 1 {
					t.Fatalf("RecoverExpiredLeases settled=%d, want 1", rec.SettledCount)
				}
			case "second_attempt_abandon":
				c2, err := st.DeliveryClaim(ctx, domain.DeliveryClaimInput{TargetID: targetID})
				if err != nil || c2.Delivery == nil || !c2.Delivery.SendAttempted {
					t.Fatalf("claim 2 %s: (%+v, %v)", name, c2, err)
				}
				mutateTarget(targetID)
				eventsBeforeAbandon := mustCountRows(t, st.db, "events")
				settled, err := st.DeliveryAbandon(ctx, domain.DeliveryAbandonInput{
					DeliveryID: c2.Delivery.ID,
					ClaimID:    *c2.Delivery.ClaimID,
				})
				if err != nil {
					t.Fatalf("DeliveryAbandon %s: %v", name, err)
				}
				if settled.Status != domain.DeliveryStatusUnknown ||
					!settled.SendAttempted ||
					settled.FinalizedBy == nil || *settled.FinalizedBy != domain.FinalizedBySystem {
					t.Fatalf("DeliveryAbandon %s returned %+v, want unknown(system, send_attempted=true)", name, settled)
				}
				if got := mustCountRows(t, st.db, "events"); got != eventsBeforeAbandon+1 {
					t.Fatalf("events count after abandon %s = %d, want %d", name, got, eventsBeforeAbandon+1)
				}
			}

			finalDel, err := st.DeliveryGet(ctx, delOut.Delivery.ID)
			if err != nil {
				t.Fatalf("DeliveryGet final %s: %v", name, err)
			}
			if finalDel.Status != domain.DeliveryStatusUnknown || !finalDel.SendAttempted {
				t.Fatalf("R5-b violated for %s: final=%+v, want status=unknown and send_attempted=true", name, finalDel)
			}
		})
	}

	updateTarget := func(targetID string) {
		if _, err := st.TargetConfigUpdate(ctx, domain.TargetConfigUpdateInput{
			TargetID:            targetID,
			ExpectedRevision:    1,
			DestinationMetaJSON: json.RawMessage(`{"url":"https://changed.example"}`),
		}); err != nil {
			t.Fatalf("update %s: %v", targetID, err)
		}
	}
	deleteTarget := func(targetID string) {
		if _, err := st.TargetConfigDelete(ctx, targetID); err != nil {
			t.Fatalf("delete %s: %v", targetID, err)
		}
	}

	runAttemptedThenMutated("changed_claim_evict", updateTarget, "claim_evict")
	runAttemptedThenMutated("deleted_claim_evict", deleteTarget, "claim_evict")
	runAttemptedThenMutated("changed_pre_send", updateTarget, "pre_send")
	runAttemptedThenMutated("deleted_pre_send", deleteTarget, "pre_send")
	runAttemptedThenMutated("changed_lease_restart", updateTarget, "lease_expire_after_restart")
	runAttemptedThenMutated("deleted_lease_restart", deleteTarget, "lease_expire_after_restart")
	runAttemptedThenMutated("changed_second_attempt_abandon", updateTarget, "second_attempt_abandon")
	runAttemptedThenMutated("deleted_second_attempt_abandon", deleteTarget, "second_attempt_abandon")

	// Direct first-attempt DeliveryAbandon when send_attempted==true and target config changed/deleted ->
	// MUST settle directly to unknown (never pending, never failed) with 1 delivery.unknown event.
	for _, tc := range []struct {
		name     string
		mutate   func(string)
		wantCode string
	}{
		{name: "direct_abandon_changed", mutate: updateTarget, wantCode: "target_config_changed"},
		{name: "direct_abandon_deleted", mutate: deleteTarget, wantCode: "target_deleted"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			targetID := "tgt-" + tc.name
			if _, err := st.TargetConfigCreate(ctx, domain.TargetConfigCreateInput{
				TargetID:         targetID,
				PluginInstanceID: "plug-" + tc.name,
				Idempotency:      domain.TargetIdempotencyDeliveryID,
				MaxAttempts:      3,
			}); err != nil {
				t.Fatalf("create %s: %v", targetID, err)
			}
			delOut, err := st.DeliveryCreate(ctx, domain.DeliveryCreateInput{
				MessageID: msg.ID,
				TargetID:  targetID,
				RequestID: "req-" + tc.name,
			})
			if err != nil {
				t.Fatalf("DeliveryCreate %s: %v", tc.name, err)
			}
			c1, err := st.DeliveryClaim(ctx, domain.DeliveryClaimInput{TargetID: targetID})
			if err != nil || c1.Delivery == nil {
				t.Fatalf("claim %s: (%+v, %v)", tc.name, c1, err)
			}
			if _, err := st.MarkDeliverySendAttempted(ctx, c1.Delivery.ID, *c1.Delivery.ClaimID); err != nil {
				t.Fatalf("MarkDeliverySendAttempted %s: %v", tc.name, err)
			}
			tc.mutate(targetID)

			eventsBefore := mustCountRows(t, st.db, "events")
			abandoned, err := st.DeliveryAbandon(ctx, domain.DeliveryAbandonInput{
				DeliveryID: c1.Delivery.ID,
				ClaimID:    *c1.Delivery.ClaimID,
			})
			if err != nil {
				t.Fatalf("DeliveryAbandon %s: %v", tc.name, err)
			}
			if abandoned.Status != domain.DeliveryStatusUnknown ||
				!abandoned.SendAttempted ||
				abandoned.FinalizedBy == nil || *abandoned.FinalizedBy != domain.FinalizedBySystem ||
				mustDecodeDeliveryErrorCode(t, abandoned.ErrorJSON) != tc.wantCode {
				t.Fatalf("direct abandon %s = %+v, want unknown(system, %s, send_attempted=true)", tc.name, abandoned, tc.wantCode)
			}

			// Verify persisted SQLite row & exact event type/count (F10).
			var dbStatus string
			var dbSendAttempted int
			if err := st.db.QueryRowContext(
				ctx,
				"SELECT status, send_attempted FROM deliveries WHERE id = ?",
				delOut.Delivery.ID,
			).Scan(&dbStatus, &dbSendAttempted); err != nil {
				t.Fatalf("query persisted delivery %s: %v", tc.name, err)
			}
			if dbStatus != "unknown" || dbSendAttempted != 1 {
				t.Fatalf("persisted delivery %s = (%q, %d), want (unknown, 1)", tc.name, dbStatus, dbSendAttempted)
			}
			if got := mustCountRows(t, st.db, "events"); got != eventsBefore+1 {
				t.Fatalf("events count after %s = %d, want %d", tc.name, got, eventsBefore+1)
			}
			evList, err := st.EventList(ctx, domain.EventListInput{
				AfterSeq: 0,
				TargetID: domain.Ptr(targetID),
			})
			if err != nil {
				t.Fatalf("EventList %s: %v", tc.name, err)
			}
			lastEv := evList.Events[len(evList.Events)-1]
			if lastEv.Type != domain.EventDeliveryUnknown || lastEv.EntityID != delOut.Delivery.ID {
				t.Fatalf("last event for %s = %+v, want delivery.unknown for %s", tc.name, lastEv, delOut.Delivery.ID)
			}
		})
	}

	// Scenario C: Matching config + delivery_id + attempts remaining -> lease expiry returns to pending;
	// hitting max_attempts settles to unknown(max_attempts_exceeded).
	if _, err := st.TargetConfigCreate(ctx, domain.TargetConfigCreateInput{
		TargetID:         "tgt-idem-retry",
		PluginInstanceID: "plug-idem",
		Idempotency:      domain.TargetIdempotencyDeliveryID,
		MaxAttempts:      2,
	}); err != nil {
		t.Fatalf("create tgt-idem-retry: %v", err)
	}
	idemDel, err := st.DeliveryCreate(ctx, domain.DeliveryCreateInput{
		MessageID: msg.ID,
		TargetID:  "tgt-idem-retry",
		RequestID: "req-idem-retry",
	})
	if err != nil {
		t.Fatalf("DeliveryCreate idem: %v", err)
	}
	// Attempt 1 expires -> returns to pending.
	c1, err := st.DeliveryClaim(ctx, domain.DeliveryClaimInput{TargetID: "tgt-idem-retry"})
	if err != nil || c1.Delivery == nil || c1.Delivery.AttemptCount != 1 {
		t.Fatalf("idem claim 1: (%+v, %v)", c1, err)
	}
	clock.Advance(11 * time.Second)
	got1, err := st.DeliveryGet(ctx, idemDel.Delivery.ID)
	if err != nil {
		t.Fatalf("DeliveryGet after 1st expiry: %v", err)
	}
	if got1.Status != domain.DeliveryStatusPending || got1.AttemptCount != 1 {
		t.Fatalf("after 1st expiry got %+v, want pending(attempt=1)", got1)
	}
	// Attempt 2 (reaches max_attempts=2) expires -> settles to unknown(max_attempts_exceeded).
	c2, err := st.DeliveryClaim(ctx, domain.DeliveryClaimInput{TargetID: "tgt-idem-retry"})
	if err != nil || c2.Delivery == nil || c2.Delivery.AttemptCount != 2 {
		t.Fatalf("idem claim 2: (%+v, %v)", c2, err)
	}
	clock.Advance(11 * time.Second)
	got2, err := st.DeliveryGet(ctx, idemDel.Delivery.ID)
	if err != nil {
		t.Fatalf("DeliveryGet after 2nd expiry: %v", err)
	}
	if got2.Status != domain.DeliveryStatusUnknown ||
		got2.FinalizedBy == nil || *got2.FinalizedBy != domain.FinalizedByLeaseExpired ||
		mustDecodeDeliveryErrorCode(t, got2.ErrorJSON) != "max_attempts_exceeded" {
		t.Fatalf("after 2nd expiry got %+v, want unknown(lease_expired, max_attempts_exceeded)", got2)
	}

	// Scenario D: Matching config + unknown idempotency -> lease expiry immediately settles to unknown(lease_expired).
	if _, err := st.TargetConfigCreate(ctx, domain.TargetConfigCreateInput{
		TargetID:         "tgt-non-idem",
		PluginInstanceID: "plug-non-idem",
		Idempotency:      domain.TargetIdempotencyUnknown,
	}); err != nil {
		t.Fatalf("create tgt-non-idem: %v", err)
	}
	nonIdemDel, err := st.DeliveryCreate(ctx, domain.DeliveryCreateInput{
		MessageID: msg.ID,
		TargetID:  "tgt-non-idem",
		RequestID: "req-non-idem",
	})
	if err != nil {
		t.Fatalf("DeliveryCreate non-idem: %v", err)
	}
	if _, err := st.DeliveryClaim(ctx, domain.DeliveryClaimInput{TargetID: "tgt-non-idem"}); err != nil {
		t.Fatalf("claim non-idem: %v", err)
	}
	clock.Advance(11 * time.Second)
	gotNonIdem, err := st.DeliveryGet(ctx, nonIdemDel.Delivery.ID)
	if err != nil {
		t.Fatalf("DeliveryGet non-idem after expiry: %v", err)
	}
	if gotNonIdem.Status != domain.DeliveryStatusUnknown ||
		gotNonIdem.FinalizedBy == nil || *gotNonIdem.FinalizedBy != domain.FinalizedByLeaseExpired ||
		mustDecodeDeliveryErrorCode(t, gotNonIdem.ErrorJSON) != "lease_expired" {
		t.Fatalf("non-idem after expiry got %+v, want unknown(lease_expired)", gotNonIdem)
	}
}

func TestDeliveryReportPrecisionIdempotencyAndLateExpiry(t *testing.T) {
	baseTime := time.Date(2026, 4, 2, 12, 0, 0, 0, time.UTC)
	clock := newStepClock(baseTime)
	st := openTestStore(t, Options{
		Clock:       clock,
		IDGenerator: newSeqIDGen("rep"),
		LeaseTTL:    10 * time.Second,
	})
	ctx := context.Background()
	msg := createTestMessage(t, st, "src-1", "ext-rep")

	if _, err := st.TargetConfigCreate(ctx, domain.TargetConfigCreateInput{
		TargetID:         "tgt-rep",
		PluginInstanceID: "plug-rep",
		Idempotency:      domain.TargetIdempotencyDeliveryID,
		MaxAttempts:      2,
	}); err != nil {
		t.Fatalf("create tgt-rep: %v", err)
	}

	// 1. Delivered report: returns full ReceiptJSON; key-reordered equivalent repeat is idempotent (0 new events);
	//    big integer 9007199254740992 vs 9007199254740993 triggers conflict!
	d1, err := st.DeliveryCreate(ctx, domain.DeliveryCreateInput{
		MessageID: msg.ID,
		TargetID:  "tgt-rep",
		RequestID: "req-rep-1",
	})
	if err != nil {
		t.Fatalf("create d1: %v", err)
	}
	c1, err := st.DeliveryClaim(ctx, domain.DeliveryClaimInput{TargetID: "tgt-rep"})
	if err != nil || c1.Delivery == nil {
		t.Fatalf("claim d1: (%+v, %v)", c1, err)
	}

	reported1, err := st.DeliveryReport(ctx, domain.DeliveryReportInput{
		DeliveryID:  d1.Delivery.ID,
		ClaimID:     *c1.Delivery.ClaimID,
		Outcome:     domain.DeliveryStatusDelivered,
		ReceiptJSON: json.RawMessage(`{"provider_id":9007199254740992,"meta":{"b":2,"a":1}}`),
	})
	if err != nil {
		t.Fatalf("DeliveryReport delivered: %v", err)
	}
	if reported1.Status != domain.DeliveryStatusDelivered || !strings.Contains(string(reported1.ReceiptJSON), "9007199254740992") {
		t.Fatalf("DeliveryReport returned unexpected delivery: %+v", reported1)
	}

	eventsAfterFirst := mustCountRows(t, st.db, "events")

	// Equivalent key-reordered repeat -> idempotent success, no duplicate event.
	repeated1, err := st.DeliveryReport(ctx, domain.DeliveryReportInput{
		DeliveryID:  d1.Delivery.ID,
		ClaimID:     *c1.Delivery.ClaimID,
		Outcome:     domain.DeliveryStatusDelivered,
		ReceiptJSON: json.RawMessage(`{"meta":{"a":1,"b":2},"provider_id":9007199254740992}`),
	})
	if err != nil {
		t.Fatalf("idempotent repeat DeliveryReport: %v", err)
	}
	if repeated1.Status != domain.DeliveryStatusDelivered || string(repeated1.ReceiptJSON) != string(reported1.ReceiptJSON) {
		t.Fatalf("repeated DeliveryReport mismatch: %+v vs %+v", repeated1, reported1)
	}
	if got := mustCountRows(t, st.db, "events"); got != eventsAfterFirst {
		t.Fatalf("events count after idempotent repeat = %d, want %d", got, eventsAfterFirst)
	}

	// Conflicting big integer (9007199254740993 vs 9007199254740992) -> conflict!
	if _, err := st.DeliveryReport(ctx, domain.DeliveryReportInput{
		DeliveryID:  d1.Delivery.ID,
		ClaimID:     *c1.Delivery.ClaimID,
		Outcome:     domain.DeliveryStatusDelivered,
		ReceiptJSON: json.RawMessage(`{"provider_id":9007199254740993,"meta":{"b":2,"a":1}}`),
	}); !domain.IsErrorCode(err, domain.ErrCodeConflict) {
		t.Fatalf("big-int conflict DeliveryReport: got %v, want conflict", err)
	}

	// 2. Failed report returns full ErrorJSON and supports idempotent repeat + conflict check.
	d2, err := st.DeliveryCreate(ctx, domain.DeliveryCreateInput{
		MessageID: msg.ID,
		TargetID:  "tgt-rep",
		RequestID: "req-rep-2",
	})
	if err != nil {
		t.Fatalf("create d2: %v", err)
	}
	c2, err := st.DeliveryClaim(ctx, domain.DeliveryClaimInput{TargetID: "tgt-rep"})
	if err != nil || c2.Delivery == nil {
		t.Fatalf("claim d2: (%+v, %v)", c2, err)
	}
	reported2, err := st.DeliveryReport(ctx, domain.DeliveryReportInput{
		DeliveryID: d2.Delivery.ID,
		ClaimID:    *c2.Delivery.ClaimID,
		Outcome:    domain.DeliveryStatusFailed,
		ErrorJSON:  json.RawMessage(`{"code":"http_400","message":"bad request","trace":9007199254740992}`),
	})
	if err != nil {
		t.Fatalf("DeliveryReport failed: %v", err)
	}
	if reported2.Status != domain.DeliveryStatusFailed || !strings.Contains(string(reported2.ErrorJSON), "http_400") {
		t.Fatalf("failed DeliveryReport missing ErrorJSON: %+v", reported2)
	}
	eventsAfterFailed := mustCountRows(t, st.db, "events")
	// Key-reordered equivalent ErrorJSON repeat for failed -> idempotent success, 0 new events.
	repeated2, err := st.DeliveryReport(ctx, domain.DeliveryReportInput{
		DeliveryID: d2.Delivery.ID,
		ClaimID:    *c2.Delivery.ClaimID,
		Outcome:    domain.DeliveryStatusFailed,
		ErrorJSON:  json.RawMessage(`{"trace":9007199254740992,"message":"bad request","code":"http_400"}`),
	})
	if err != nil {
		t.Fatalf("idempotent repeat failed DeliveryReport: %v", err)
	}
	if repeated2.Status != domain.DeliveryStatusFailed || string(repeated2.ErrorJSON) != string(reported2.ErrorJSON) {
		t.Fatalf("repeated failed DeliveryReport mismatch: %+v vs %+v", repeated2, reported2)
	}
	if got := mustCountRows(t, st.db, "events"); got != eventsAfterFailed {
		t.Fatalf("events count after idempotent failed repeat = %d, want %d", got, eventsAfterFailed)
	}
	// Conflicting big integer in ErrorJSON (9007199254740993 vs 9007199254740992) -> conflict, 0 new events.
	if _, err := st.DeliveryReport(ctx, domain.DeliveryReportInput{
		DeliveryID: d2.Delivery.ID,
		ClaimID:    *c2.Delivery.ClaimID,
		Outcome:    domain.DeliveryStatusFailed,
		ErrorJSON:  json.RawMessage(`{"code":"http_400","message":"bad request","trace":9007199254740993}`),
	}); !domain.IsErrorCode(err, domain.ErrCodeConflict) {
		t.Fatalf("big-int conflict failed DeliveryReport: got %v, want conflict", err)
	}
	if got := mustCountRows(t, st.db, "events"); got != eventsAfterFailed {
		t.Fatalf("events count after conflicting failed repeat = %d, want %d", got, eventsAfterFailed)
	}

	// 2b. Unknown report without error -> idempotent repeat succeeds; adding error triggers conflict.
	d2b, err := st.DeliveryCreate(ctx, domain.DeliveryCreateInput{
		MessageID: msg.ID,
		TargetID:  "tgt-rep",
		RequestID: "req-rep-2b",
	})
	if err != nil {
		t.Fatalf("create d2b: %v", err)
	}
	c2b, err := st.DeliveryClaim(ctx, domain.DeliveryClaimInput{TargetID: "tgt-rep"})
	if err != nil || c2b.Delivery == nil {
		t.Fatalf("claim d2b: (%+v, %v)", c2b, err)
	}
	repUnknown, err := st.DeliveryReport(ctx, domain.DeliveryReportInput{
		DeliveryID: d2b.Delivery.ID,
		ClaimID:    *c2b.Delivery.ClaimID,
		Outcome:    domain.DeliveryStatusUnknown,
	})
	if err != nil || repUnknown.Status != domain.DeliveryStatusUnknown || len(repUnknown.ErrorJSON) != 0 {
		t.Fatalf("DeliveryReport unknown: (%+v, %v)", repUnknown, err)
	}
	eventsAfterUnknown := mustCountRows(t, st.db, "events")
	if _, err := st.DeliveryReport(ctx, domain.DeliveryReportInput{
		DeliveryID: d2b.Delivery.ID,
		ClaimID:    *c2b.Delivery.ClaimID,
		Outcome:    domain.DeliveryStatusUnknown,
	}); err != nil {
		t.Fatalf("idempotent repeat unknown DeliveryReport: %v", err)
	}
	if got := mustCountRows(t, st.db, "events"); got != eventsAfterUnknown {
		t.Fatalf("events count after idempotent unknown repeat = %d, want %d", got, eventsAfterUnknown)
	}
	if _, err := st.DeliveryReport(ctx, domain.DeliveryReportInput{
		DeliveryID: d2b.Delivery.ID,
		ClaimID:    *c2b.Delivery.ClaimID,
		Outcome:    domain.DeliveryStatusUnknown,
		ErrorJSON:  json.RawMessage(`{"code":"timeout","message":"timed out"}`),
	}); !domain.IsErrorCode(err, domain.ErrCodeConflict) {
		t.Fatalf("conflicting unknown DeliveryReport: got %v, want conflict", err)
	}

	// 2c. Unknown report WITH ErrorJSON -> deep-equal repeat succeeds (0 new events);
	//     different big-int payload or omitted error returns conflict (0 new events).
	d2c, err := st.DeliveryCreate(ctx, domain.DeliveryCreateInput{
		MessageID: msg.ID,
		TargetID:  "tgt-rep",
		RequestID: "req-rep-2c",
	})
	if err != nil {
		t.Fatalf("create d2c: %v", err)
	}
	c2c, err := st.DeliveryClaim(ctx, domain.DeliveryClaimInput{TargetID: "tgt-rep"})
	if err != nil || c2c.Delivery == nil {
		t.Fatalf("claim d2c: (%+v, %v)", c2c, err)
	}
	repUnknownErr, err := st.DeliveryReport(ctx, domain.DeliveryReportInput{
		DeliveryID: d2c.Delivery.ID,
		ClaimID:    *c2c.Delivery.ClaimID,
		Outcome:    domain.DeliveryStatusUnknown,
		ErrorJSON:  json.RawMessage(`{"code":"timeout","message":"upstream timed out","req_seq":9007199254740992}`),
	})
	if err != nil || repUnknownErr.Status != domain.DeliveryStatusUnknown || !strings.Contains(string(repUnknownErr.ErrorJSON), "9007199254740992") {
		t.Fatalf("DeliveryReport unknown with error: (%+v, %v)", repUnknownErr, err)
	}
	eventsAfterUnknownErr := mustCountRows(t, st.db, "events")
	repUnknownErrDup, err := st.DeliveryReport(ctx, domain.DeliveryReportInput{
		DeliveryID: d2c.Delivery.ID,
		ClaimID:    *c2c.Delivery.ClaimID,
		Outcome:    domain.DeliveryStatusUnknown,
		ErrorJSON:  json.RawMessage(`{"req_seq":9007199254740992,"message":"upstream timed out","code":"timeout"}`),
	})
	if err != nil {
		t.Fatalf("idempotent repeat unknown-with-error DeliveryReport: %v", err)
	}
	if repUnknownErrDup.Status != domain.DeliveryStatusUnknown || string(repUnknownErrDup.ErrorJSON) != string(repUnknownErr.ErrorJSON) {
		t.Fatalf("repeated unknown-with-error mismatch: %+v vs %+v", repUnknownErrDup, repUnknownErr)
	}
	if got := mustCountRows(t, st.db, "events"); got != eventsAfterUnknownErr {
		t.Fatalf("events count after idempotent unknown-with-error repeat = %d, want %d", got, eventsAfterUnknownErr)
	}
	if _, err := st.DeliveryReport(ctx, domain.DeliveryReportInput{
		DeliveryID: d2c.Delivery.ID,
		ClaimID:    *c2c.Delivery.ClaimID,
		Outcome:    domain.DeliveryStatusUnknown,
		ErrorJSON:  json.RawMessage(`{"code":"timeout","message":"upstream timed out","req_seq":9007199254740993}`),
	}); !domain.IsErrorCode(err, domain.ErrCodeConflict) {
		t.Fatalf("big-int conflict unknown-with-error DeliveryReport: got %v, want conflict", err)
	}
	if _, err := st.DeliveryReport(ctx, domain.DeliveryReportInput{
		DeliveryID: d2c.Delivery.ID,
		ClaimID:    *c2c.Delivery.ClaimID,
		Outcome:    domain.DeliveryStatusUnknown,
	}); !domain.IsErrorCode(err, domain.ErrCodeConflict) {
		t.Fatalf("missing-error conflict unknown-with-error DeliveryReport: got %v, want conflict", err)
	}
	if got := mustCountRows(t, st.db, "events"); got != eventsAfterUnknownErr {
		t.Fatalf("events count after conflicting unknown-with-error repeats = %d, want %d", got, eventsAfterUnknownErr)
	}

	// 3. Late report against expired lease: commits settlement + event AND broadcasts post-commit hook
	//    BEFORE returning claim_not_active!
	d3, err := st.DeliveryCreate(ctx, domain.DeliveryCreateInput{
		MessageID: msg.ID,
		TargetID:  "tgt-rep",
		RequestID: "req-rep-late",
	})
	if err != nil {
		t.Fatalf("create d3: %v", err)
	}
	c3, err := st.DeliveryClaim(ctx, domain.DeliveryClaimInput{TargetID: "tgt-rep"})
	if err != nil || c3.Delivery == nil {
		t.Fatalf("claim d3: (%+v, %v)", c3, err)
	}

	var (
		hookMu         sync.Mutex
		hookEvents     []domain.DomainEvent
		hookReadStatus domain.DeliveryStatus
		hookReadErr    error
	)
	unsub := st.RegisterCommitHook(func(events []domain.DomainEvent) {
		hookMu.Lock()
		hookEvents = append(hookEvents, events...)
		hookMu.Unlock()
		// Re-entrant read proves writeMu was released before broadcasting!
		got, err := st.DeliveryGet(ctx, d3.Delivery.ID)
		hookMu.Lock()
		hookReadStatus = got.Status
		hookReadErr = err
		hookMu.Unlock()
	})
	defer unsub()

	clock.Advance(15 * time.Second)
	eventsBeforeLate := mustCountRows(t, st.db, "events")
	_, lateErr := st.DeliveryReport(ctx, domain.DeliveryReportInput{
		DeliveryID:  d3.Delivery.ID,
		ClaimID:     *c3.Delivery.ClaimID,
		Outcome:     domain.DeliveryStatusDelivered,
		ReceiptJSON: json.RawMessage(`{"ok":true}`),
	})
	if !domain.IsErrorCode(lateErr, domain.ErrCodeClaimNotActive) {
		t.Fatalf("late DeliveryReport: got %v, want claim_not_active", lateErr)
	}

	// Settlement MUST have committed (returned to pending because delivery_id & attempt 1 < max 2)
	// AND emitted 1 delivery.pending event AND broadcast via commit hook!
	if got := mustCountRows(t, st.db, "events"); got != eventsBeforeLate+1 {
		t.Fatalf("events count after late report = %d, want %d", got, eventsBeforeLate+1)
	}
	hookMu.Lock()
	gotHookEvents := slices.Clone(hookEvents)
	gotHookStatus := hookReadStatus
	gotHookErr := hookReadErr
	hookMu.Unlock()
	if gotHookErr != nil {
		t.Fatalf("re-entrant DeliveryGet inside late-report commit hook failed: %v", gotHookErr)
	}
	if len(gotHookEvents) != 1 || gotHookEvents[0].Type != domain.EventDeliveryPending {
		t.Fatalf("late report broadcast events = %+v, want [delivery.pending]", gotHookEvents)
	}
	if gotHookStatus != domain.DeliveryStatusPending {
		t.Fatalf("committed delivery status after late report = %q, want pending", gotHookStatus)
	}
}

func TestDeliveryRetryYieldOrderDedupAndPendingDispatches(t *testing.T) {
	baseTime := time.Date(2026, 4, 2, 13, 0, 0, 0, time.UTC)
	clock := newStepClock(baseTime)
	st := openTestStore(t, Options{
		Clock:       clock,
		IDGenerator: newSeqIDGen("ord"),
		LeaseTTL:    10 * time.Second,
	})
	ctx := context.Background()
	msg1 := createTestMessage(t, st, "src-1", "ext-ord-1")
	msg2 := createTestMessage(t, st, "src-1", "ext-ord-2")

	tgt, err := st.TargetConfigCreate(ctx, domain.TargetConfigCreateInput{
		TargetID:         "tgt-ord",
		PluginInstanceID: "plug-ord",
		Idempotency:      domain.TargetIdempotencyDeliveryID,
		MaxAttempts:      3,
	})
	if err != nil {
		t.Fatalf("create tgt-ord: %v", err)
	}

	// 1. Multiple independent pending_dispatches for the SAME (message_id, target_id) coexist.
	pd1, err := st.PendingDispatchCreate(ctx, domain.PendingDispatchCreateInput{
		RequestID: "pd-req-1",
		MessageID: msg1.ID,
		TargetID:  tgt.TargetID,
	})
	if err != nil {
		t.Fatalf("PendingDispatchCreate 1: %v", err)
	}
	clock.Advance(time.Millisecond)
	pd2, err := st.PendingDispatchCreate(ctx, domain.PendingDispatchCreateInput{
		RequestID: "pd-req-2",
		MessageID: msg1.ID,
		TargetID:  tgt.TargetID,
	})
	if err != nil {
		t.Fatalf("PendingDispatchCreate 2: %v", err)
	}
	if pd1.TargetInstanceID != tgt.InstanceID || pd2.TargetInstanceID != tgt.InstanceID {
		t.Fatalf("pending dispatches did not bind target_instance_id: %+v %+v", pd1, pd2)
	}

	pdList, err := st.PendingDispatchList(ctx, domain.PendingDispatchListInput{
		MessageID: domain.Ptr(msg1.ID),
		TargetID:  domain.Ptr(tgt.TargetID),
	})
	if err != nil {
		t.Fatalf("PendingDispatchList: %v", err)
	}
	if len(pdList) != 2 || pdList[0].RequestID != "pd-req-1" || pdList[1].RequestID != "pd-req-2" {
		t.Fatalf("PendingDispatchList = %+v, want [pd-req-1, pd-req-2]", pdList)
	}

	// Reconcile before DeliveryCreate -> Found=false and MUST NOT auto-create a delivery.
	recBefore, err := st.PendingDispatchReconcile(ctx, "pd-req-1")
	if err != nil {
		t.Fatalf("PendingDispatchReconcile before create: %v", err)
	}
	if recBefore.Found || recBefore.Delivery != nil || recBefore.Dispatch == nil || recBefore.Dispatch.RequestID != "pd-req-1" {
		t.Fatalf("unexpected reconcile before create: %+v", recBefore)
	}
	if count := mustCountRows(t, st.db, "deliveries"); count != 0 {
		t.Fatalf("reconcile auto-created delivery: count=%d, want 0", count)
	}

	// 2. DeliveryCreate idempotency & conflict on request_id; watermark check (events advances, inbox does not).
	inboxWMBefore, err := st.GetResourceWatermark(ctx, domain.ResourceURIInbox)
	if err != nil {
		t.Fatalf("GetResourceWatermark(inbox): %v", err)
	}
	eventsWMBefore, err := st.GetResourceWatermark(ctx, domain.ResourceURIEvents)
	if err != nil {
		t.Fatalf("GetResourceWatermark(events): %v", err)
	}

	clock.Set(baseTime.Add(time.Second))
	d1, err := st.DeliveryCreate(ctx, domain.DeliveryCreateInput{
		MessageID: msg1.ID,
		TargetID:  tgt.TargetID,
		RequestID: "pd-req-1",
	})
	if err != nil || d1.Deduplicated {
		t.Fatalf("DeliveryCreate d1: (%+v, %v)", d1, err)
	}

	inboxWMAfter, err := st.GetResourceWatermark(ctx, domain.ResourceURIInbox)
	if err != nil {
		t.Fatalf("GetResourceWatermark(inbox) after delivery: %v", err)
	}
	eventsWMAfter, err := st.GetResourceWatermark(ctx, domain.ResourceURIEvents)
	if err != nil {
		t.Fatalf("GetResourceWatermark(events) after delivery: %v", err)
	}
	if inboxWMAfter != inboxWMBefore || eventsWMAfter <= eventsWMBefore {
		t.Fatalf("watermarks = (events:%d->%d, inbox:%d->%d), want only events to advance",
			eventsWMBefore, eventsWMAfter, inboxWMBefore, inboxWMAfter)
	}

	// Same request_id + same (message_id, target_id) -> deduplicated=true.
	d1Dup, err := st.DeliveryCreate(ctx, domain.DeliveryCreateInput{
		MessageID: msg1.ID,
		TargetID:  tgt.TargetID,
		RequestID: "pd-req-1",
	})
	if err != nil || !d1Dup.Deduplicated || d1Dup.Delivery.ID != d1.Delivery.ID {
		t.Fatalf("DeliveryCreate dedup: (%+v, %v)", d1Dup, err)
	}
	// Same request_id + different message_id -> conflict.
	if _, err := st.DeliveryCreate(ctx, domain.DeliveryCreateInput{
		MessageID: msg2.ID,
		TargetID:  tgt.TargetID,
		RequestID: "pd-req-1",
	}); !domain.IsErrorCode(err, domain.ErrCodeConflict) {
		t.Fatalf("DeliveryCreate request_id conflict: got %v, want conflict", err)
	}

	// Reconcile pd-req-1 now finds d1; delete pd-req-2 works cleanly.
	recAfter, err := st.PendingDispatchReconcile(ctx, "pd-req-1")
	if err != nil || !recAfter.Found || recAfter.Delivery == nil || recAfter.Delivery.ID != d1.Delivery.ID {
		t.Fatalf("PendingDispatchReconcile after create: (%+v, %v)", recAfter, err)
	}
	if err := st.PendingDispatchDelete(ctx, "pd-req-2"); err != nil {
		t.Fatalf("PendingDispatchDelete pd-req-2: %v", err)
	}

	// 3. Retry-yield order (updated_at ASC, created_at ASC, id ASC):
	//    Create d2 at the same millisecond as d1 (d1.ID < d2.ID), claim d1, abandon d1 at +2s ->
	//    d1.updated_at is now newer than d2.updated_at, so next claim MUST pick d2 first!
	d2, err := st.DeliveryCreate(ctx, domain.DeliveryCreateInput{
		MessageID: msg2.ID,
		TargetID:  tgt.TargetID,
		RequestID: "req-ord-2",
	})
	if err != nil {
		t.Fatalf("DeliveryCreate d2: %v", err)
	}

	clock.Advance(time.Second)
	firstClaim, err := st.DeliveryClaim(ctx, domain.DeliveryClaimInput{TargetID: tgt.TargetID})
	if err != nil || firstClaim.Delivery == nil || firstClaim.Delivery.ID != d1.Delivery.ID {
		t.Fatalf("first claim = %+v, want d1 (%s)", firstClaim.Delivery, d1.Delivery.ID)
	}

	clock.Advance(time.Second)
	if _, err := st.DeliveryAbandon(ctx, domain.DeliveryAbandonInput{
		DeliveryID: d1.Delivery.ID,
		ClaimID:    *firstClaim.Delivery.ClaimID,
	}); err != nil {
		t.Fatalf("abandon d1: %v", err)
	}

	clock.Advance(time.Second)
	secondClaim, err := st.DeliveryClaim(ctx, domain.DeliveryClaimInput{TargetID: tgt.TargetID})
	if err != nil || secondClaim.Delivery == nil || secondClaim.Delivery.ID != d2.Delivery.ID {
		t.Fatalf("second claim = %+v, want d2 (%s) due to retry-yield order", secondClaim.Delivery, d2.Delivery.ID)
	}

	// 4. DeliveryList pagination + lazy lease expiry on DeliveryList.
	clock.Advance(15 * time.Second) // d2's lease expires -> DeliveryList lazily settles d2 back to pending.
	page1, err := st.DeliveryList(ctx, domain.DeliveryListInput{
		TargetID: domain.Ptr(tgt.TargetID),
		Limit:    domain.Ptr(1),
	})
	if err != nil {
		t.Fatalf("DeliveryList page1: %v", err)
	}
	if len(page1.Deliveries) != 1 || page1.NextCursor == nil {
		t.Fatalf("unexpected DeliveryList page1: %+v", page1)
	}
	page2, err := st.DeliveryList(ctx, domain.DeliveryListInput{
		TargetID: domain.Ptr(tgt.TargetID),
		Limit:    domain.Ptr(1),
		Cursor:   page1.NextCursor,
	})
	if err != nil {
		t.Fatalf("DeliveryList page2: %v", err)
	}
	if len(page2.Deliveries) != 1 || page2.NextCursor != nil {
		t.Fatalf("unexpected DeliveryList page2: %+v", page2)
	}
	// Both d1 and d2 must now be pending (d2 settled lazily by DeliveryList).
	for _, d := range append(page1.Deliveries, page2.Deliveries...) {
		if d.Status != domain.DeliveryStatusPending {
			t.Fatalf("expected delivery %s to be pending after lazy settlement, got %q", d.ID, d.Status)
		}
	}

	// 5. MessageGet is a pure read path with zero write side effects: it MUST NOT lazily settle
	// expired claimed deliveries. Expired lease settlement is performed explicitly by
	// RecoverExpiredLeases (driven by service.NextDeadlineTimer and startup recovery).
	cLazy, err := st.DeliveryClaim(ctx, domain.DeliveryClaimInput{TargetID: tgt.TargetID})
	if err != nil || cLazy.Delivery == nil {
		t.Fatalf("claim for MessageGet pure-read check: (%+v, %v)", cLazy, err)
	}
	wmBefore, err := st.GetResourceWatermark(ctx, domain.ResourceURIEvents)
	if err != nil {
		t.Fatalf("GetResourceWatermark before MessageGet: %v", err)
	}
	clock.Advance(15 * time.Second)
	msgGetOut, err := st.MessageGet(ctx, cLazy.Delivery.MessageID)
	if err != nil {
		t.Fatalf("MessageGet pure read: %v", err)
	}
	if len(msgGetOut.Deliveries) != 1 || msgGetOut.Deliveries[0].Status != domain.DeliveryStatusClaimed {
		t.Fatalf("MessageGet must not mutate expired delivery on read; got %+v", msgGetOut.Deliveries)
	}
	wmAfterRead, err := st.GetResourceWatermark(ctx, domain.ResourceURIEvents)
	if err != nil {
		t.Fatalf("GetResourceWatermark after MessageGet: %v", err)
	}
	if wmAfterRead != wmBefore {
		t.Fatalf("MessageGet emitted unexpected outbox events: seq %d -> %d", wmBefore, wmAfterRead)
	}

	// Explicit RecoverExpiredLeases settles the expired lease, and subsequent MessageGet sees pending.
	recOut, err := st.RecoverExpiredLeases(ctx)
	if err != nil {
		t.Fatalf("RecoverExpiredLeases: %v", err)
	}
	if recOut.SettledCount != 1 {
		t.Fatalf("RecoverExpiredLeases settled=%d, want 1", recOut.SettledCount)
	}
	msgAfterRecover, err := st.MessageGet(ctx, cLazy.Delivery.MessageID)
	if err != nil {
		t.Fatalf("MessageGet after RecoverExpiredLeases: %v", err)
	}
	if len(msgAfterRecover.Deliveries) != 1 || msgAfterRecover.Deliveries[0].Status != domain.DeliveryStatusPending {
		t.Fatalf("expected pending after RecoverExpiredLeases, got %+v", msgAfterRecover.Deliveries)
	}
}

func TestPendingDispatchBlocksHijackAfterTargetDeleteAndRecreate(t *testing.T) {
	baseTime := time.Date(2026, 4, 2, 13, 30, 0, 0, time.UTC)
	clock := newStepClock(baseTime)
	st := openTestStore(t, Options{
		Clock:       clock,
		IDGenerator: newSeqIDGen("r1"),
		LeaseTTL:    10 * time.Second,
	})
	ctx := context.Background()
	msg1 := createTestMessage(t, st, "src-1", "ext-r1-1")
	msg2 := createTestMessage(t, st, "src-1", "ext-r1-2")

	// 1. Create target A and persist pending_dispatches intent bound to target A's instance_id.
	targetA, err := st.TargetConfigCreate(ctx, domain.TargetConfigCreateInput{
		TargetID:            "webhook-shared",
		PluginInstanceID:    "plug-a",
		DestinationMetaJSON: json.RawMessage(`{"url":"https://dest-a.example"}`),
		Idempotency:         domain.TargetIdempotencyDeliveryID,
		MaxAttempts:         3,
	})
	if err != nil {
		t.Fatalf("create targetA: %v", err)
	}
	pd, err := st.PendingDispatchCreate(ctx, domain.PendingDispatchCreateInput{
		RequestID: "req-bound-a",
		MessageID: msg1.ID,
		TargetID:  "webhook-shared",
	})
	if err != nil {
		t.Fatalf("PendingDispatchCreate: %v", err)
	}
	if pd.TargetInstanceID != targetA.InstanceID {
		t.Fatalf("pending dispatch bound to %q, want %q", pd.TargetInstanceID, targetA.InstanceID)
	}

	// DeliveryCreate with mismatched message_id against existing pending dispatch -> conflict.
	if _, err := st.DeliveryCreate(ctx, domain.DeliveryCreateInput{
		MessageID: msg2.ID,
		TargetID:  "webhook-shared",
		RequestID: "req-bound-a",
	}); !domain.IsErrorCode(err, domain.ErrCodeConflict) {
		t.Fatalf("DeliveryCreate with mismatched message_id against pending dispatch: got %v, want conflict", err)
	}

	// 2. Delete target A and recreate same target_id as target B (new instance_id).
	clock.Advance(time.Second)
	if _, err := st.TargetConfigDelete(ctx, "webhook-shared"); err != nil {
		t.Fatalf("delete targetA: %v", err)
	}
	clock.Advance(time.Second)
	targetB, err := st.TargetConfigCreate(ctx, domain.TargetConfigCreateInput{
		TargetID:            "webhook-shared",
		PluginInstanceID:    "plug-b",
		DestinationMetaJSON: json.RawMessage(`{"url":"https://dest-b.example"}`),
		Idempotency:         domain.TargetIdempotencyDeliveryID,
		MaxAttempts:         3,
	})
	if err != nil {
		t.Fatalf("recreate targetB: %v", err)
	}
	if targetB.InstanceID == targetA.InstanceID {
		t.Fatalf("recreated target reused instance_id %q", targetA.InstanceID)
	}

	// 3. Reusing the original request_id MUST be rejected with conflict and NEVER create a delivery to target B!
	eventsBefore := mustCountRows(t, st.db, "events")
	if _, err := st.DeliveryCreate(ctx, domain.DeliveryCreateInput{
		MessageID: msg1.ID,
		TargetID:  "webhook-shared",
		RequestID: "req-bound-a",
	}); !domain.IsErrorCode(err, domain.ErrCodeConflict) {
		t.Fatalf("DeliveryCreate reusing pending dispatch request_id on recreated target B: got %v, want conflict", err)
	}
	if count := mustCountRows(t, st.db, "deliveries"); count != 0 {
		t.Fatalf("deliveries count after rejected hijack = %d, want 0", count)
	}
	if count := mustCountRows(t, st.db, "events"); count != eventsBefore {
		t.Fatalf("events count after rejected hijack = %d, want %d", count, eventsBefore)
	}

	// Reconciling req-bound-a still reports Found=false without creating anything.
	recNone, err := st.PendingDispatchReconcile(ctx, "req-bound-a")
	if err != nil || recNone.Found || recNone.Delivery != nil || recNone.Dispatch == nil {
		t.Fatalf("PendingDispatchReconcile before any delivery = (%+v, %v)", recNone, err)
	}

	// 4. Defense-in-depth: even if a delivery with the same request_id exists bound to targetB's
	//    instance_id, PendingDispatchReconcile MUST reject the identity mismatch with conflict.
	nowISO := domain.FormatUTC(clock.Now())
	if _, err := st.db.ExecContext(
		ctx,
		`INSERT INTO deliveries (
			id, message_id, target_id, target_instance_id, config_revision,
			target_idempotency, request_id, status, attempt_count, max_attempts,
			send_attempted, created_at, updated_at
		) VALUES ('del-mismatched', ?, 'webhook-shared', ?, 1, 'delivery_id', 'req-bound-a', 'pending', 0, 3, 0, ?, ?)`,
		msg1.ID,
		targetB.InstanceID,
		nowISO,
		nowISO,
	); err != nil {
		t.Fatalf("seed mismatched delivery row: %v", err)
	}
	if _, err := st.PendingDispatchReconcile(ctx, "req-bound-a"); !domain.IsErrorCode(err, domain.ErrCodeConflict) {
		t.Fatalf("PendingDispatchReconcile with mismatched target_instance_id: got %v, want conflict", err)
	}
}

func TestTargetConfigRevisionMaxInt64OverflowGuard(t *testing.T) {
	clock := newStepClock(time.Date(2026, 4, 2, 13, 45, 0, 0, time.UTC))
	st := openTestStore(t, Options{
		Clock:       clock,
		IDGenerator: newSeqIDGen("r2"),
	})
	ctx := context.Background()

	created, err := st.TargetConfigCreate(ctx, domain.TargetConfigCreateInput{
		TargetID:         "tgt-max-rev",
		PluginInstanceID: "plug-max",
		Idempotency:      domain.TargetIdempotencyDeliveryID,
		MaxAttempts:      2,
	})
	if err != nil {
		t.Fatalf("TargetConfigCreate: %v", err)
	}

	// Advance explicitly to math.MaxInt64.
	atMax, err := st.TargetConfigUpdate(ctx, domain.TargetConfigUpdateInput{
		TargetID:         created.TargetID,
		ExpectedRevision: 1,
		NewRevision:      domain.Ptr(int64(math.MaxInt64)),
	})
	if err != nil {
		t.Fatalf("TargetConfigUpdate to MaxInt64: %v", err)
	}
	if atMax.ConfigRevision != math.MaxInt64 {
		t.Fatalf("config_revision = %d, want %d", atMax.ConfigRevision, int64(math.MaxInt64))
	}

	// Omitting NewRevision at math.MaxInt64 MUST return conflict rather than overflowing negative.
	if _, err := st.TargetConfigUpdate(ctx, domain.TargetConfigUpdateInput{
		TargetID:            created.TargetID,
		ExpectedRevision:    math.MaxInt64,
		DestinationMetaJSON: json.RawMessage(`{"url":"https://overflow.example"}`),
	}); !domain.IsErrorCode(err, domain.ErrCodeConflict) {
		t.Fatalf("auto-increment at MaxInt64: got %v, want conflict", err)
	}

	// Explicit NewRevision == math.MaxInt64 also returns conflict.
	if _, err := st.TargetConfigUpdate(ctx, domain.TargetConfigUpdateInput{
		TargetID:         created.TargetID,
		ExpectedRevision: math.MaxInt64,
		NewRevision:      domain.Ptr(int64(math.MaxInt64)),
	}); !domain.IsErrorCode(err, domain.ErrCodeConflict) {
		t.Fatalf("explicit MaxInt64 reuse: got %v, want conflict", err)
	}

	// Verify persisted row is completely unchanged and remains positive math.MaxInt64 (F10).
	got, err := st.TargetConfigGet(ctx, created.TargetID)
	if err != nil {
		t.Fatalf("TargetConfigGet after rejected overflow: %v", err)
	}
	if got.ConfigRevision != math.MaxInt64 || string(got.DestinationMetaJSON) != "{}" {
		t.Fatalf("target mutated on overflow attempt: %+v", got)
	}
	var rawRev int64
	if err := st.db.QueryRowContext(
		ctx,
		"SELECT config_revision FROM target_configs WHERE instance_id = ?",
		created.InstanceID,
	).Scan(&rawRev); err != nil {
		t.Fatalf("query raw config_revision: %v", err)
	}
	if rawRev != math.MaxInt64 {
		t.Fatalf("raw config_revision = %d, want %d", rawRev, int64(math.MaxInt64))
	}
}

func TestDeliveryCreateExpectedConfigRevisionCASAndAtomicPendingReplacement(t *testing.T) {
	clock := newStepClock(time.Date(2026, 4, 2, 14, 0, 0, 0, time.UTC))
	st := openTestStore(t, Options{
		Clock:       clock,
		IDGenerator: newSeqIDGen("r2r3"),
	})
	ctx := context.Background()

	msgOut, err := st.MessageCreate(ctx, domain.MessageCreateInput{
		SourceID:    "rss-1",
		ExternalID:  "ext-r2r3",
		Kind:        "article",
		Title:       "CAS and Atomic Replace Test",
		Content:     "Body",
		ContentType: domain.ContentTypePlain,
	})
	if err != nil {
		t.Fatalf("MessageCreate: %v", err)
	}
	cfgA, err := st.TargetConfigCreate(ctx, domain.TargetConfigCreateInput{
		TargetID:         "webhook-cas",
		PluginInstanceID: "plug-cas",
		Idempotency:      domain.TargetIdempotencyUnknown,
		MaxAttempts:      1,
	})
	if err != nil {
		t.Fatalf("TargetConfigCreate: %v", err)
	}

	// Bump revision v1 -> v2, then try DeliveryCreate with ExpectedConfigRevision=1 -> conflict & zero writes!
	if _, err := st.TargetConfigUpdate(ctx, domain.TargetConfigUpdateInput{
		TargetID:         cfgA.TargetID,
		ExpectedRevision: 1,
	}); err != nil {
		t.Fatalf("TargetConfigUpdate: %v", err)
	}
	eventsBefore := mustCountRows(t, st.db, "events")
	if _, err := st.DeliveryCreate(ctx, domain.DeliveryCreateInput{
		MessageID:              msgOut.Message.ID,
		TargetID:               cfgA.TargetID,
		RequestID:              "req-cas-stale",
		ExpectedConfigRevision: 1,
	}); !domain.IsErrorCode(err, domain.ErrCodeConflict) {
		t.Fatalf("DeliveryCreate with stale ExpectedConfigRevision=1: got %v, want conflict", err)
	}
	if count := mustCountRows(t, st.db, "deliveries"); count != 0 {
		t.Fatalf("deliveries count after rejected CAS = %d, want 0", count)
	}
	if count := mustCountRows(t, st.db, "events"); count != eventsBefore {
		t.Fatalf("events count after rejected CAS = %d, want %d", count, eventsBefore)
	}

	// Matching ExpectedConfigRevision=2 succeeds.
	okOut, err := st.DeliveryCreate(ctx, domain.DeliveryCreateInput{
		MessageID:              msgOut.Message.ID,
		TargetID:               cfgA.TargetID,
		RequestID:              "req-cas-v2",
		ExpectedConfigRevision: 2,
	})
	if err != nil || okOut.Delivery.ConfigRevision != 2 {
		t.Fatalf("DeliveryCreate ExpectedConfigRevision=2 = (%+v, %v)", okOut, err)
	}

	// Atomic replacement: if OldRequestID already materialized ("req-cas-v2"), MUST reject with conflict!
	if _, err := st.PendingDispatchCreate(ctx, domain.PendingDispatchCreateInput{
		RequestID:        "req-cas-v2",
		MessageID:        msgOut.Message.ID,
		TargetID:         cfgA.TargetID,
		TargetInstanceID: cfgA.InstanceID,
	}); err != nil {
		t.Fatalf("PendingDispatchCreate materialized: %v", err)
	}
	if _, err := st.DeliveryCreateReplacingPendingDispatch(ctx, domain.DeliveryCreateReplacingPendingDispatchInput{
		OldRequestID:           "req-cas-v2",
		NewRequestID:           "req-dup-blocked",
		MessageID:              msgOut.Message.ID,
		TargetID:               cfgA.TargetID,
		ExpectedTargetInstance: cfgA.InstanceID,
	}); !domain.IsErrorCode(err, domain.ErrCodeConflict) {
		t.Fatalf("replace already-materialized intent: got %v, want conflict", err)
	}
	if count := mustCountRows(t, st.db, "deliveries"); count != 1 {
		t.Fatalf("deliveries count after blocked replace = %d, want 1", count)
	}

	// Unmaterialized pending dispatch -> atomic replace creates delivery AND deletes old pending_dispatch in one tx!
	if _, err := st.PendingDispatchCreate(ctx, domain.PendingDispatchCreateInput{
		RequestID:        "req-unmat-1",
		MessageID:        msgOut.Message.ID,
		TargetID:         cfgA.TargetID,
		TargetInstanceID: cfgA.InstanceID,
	}); err != nil {
		t.Fatalf("PendingDispatchCreate unmat: %v", err)
	}
	repOut, err := st.DeliveryCreateReplacingPendingDispatch(ctx, domain.DeliveryCreateReplacingPendingDispatchInput{
		OldRequestID:           "req-unmat-1",
		NewRequestID:           "req-unmat-replaced",
		MessageID:              msgOut.Message.ID,
		TargetID:               cfgA.TargetID,
		ExpectedTargetInstance: cfgA.InstanceID,
	})
	if err != nil {
		t.Fatalf("DeliveryCreateReplacingPendingDispatch: %v", err)
	}
	if repOut.Delivery.RequestID != "req-unmat-replaced" {
		t.Fatalf("replacement delivery request_id = %q, want req-unmat-replaced", repOut.Delivery.RequestID)
	}
	if _, err := st.PendingDispatchGet(ctx, "req-unmat-1"); !domain.IsErrorCode(err, domain.ErrCodeNotFound) {
		t.Fatalf("old pending_dispatch must be atomically deleted, got err=%v", err)
	}
}
