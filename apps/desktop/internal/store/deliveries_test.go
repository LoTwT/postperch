package store

import (
	"context"
	"encoding/json"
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

	// 5. MessageGet lazily settles expired claimed deliveries for the requested message.
	cLazy, err := st.DeliveryClaim(ctx, domain.DeliveryClaimInput{TargetID: tgt.TargetID})
	if err != nil || cLazy.Delivery == nil {
		t.Fatalf("claim for MessageGet lazy settle: (%+v, %v)", cLazy, err)
	}
	clock.Advance(15 * time.Second)
	msgGetOut, err := st.MessageGet(ctx, cLazy.Delivery.MessageID)
	if err != nil {
		t.Fatalf("MessageGet lazy settle: %v", err)
	}
	if len(msgGetOut.Deliveries) != 1 || msgGetOut.Deliveries[0].Status != domain.DeliveryStatusPending {
		t.Fatalf("MessageGet did not lazily settle expired delivery: %+v", msgGetOut.Deliveries)
	}
}
