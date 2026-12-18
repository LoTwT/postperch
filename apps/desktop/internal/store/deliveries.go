package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/LoTwT/postperch/apps/desktop/internal/domain"
)

const deliverySelectColumns = `
	id, message_id, target_id, target_instance_id, config_revision,
	target_idempotency, request_id, status, attempt_count, max_attempts,
	send_attempted, claim_id, lease_expires_at, finalized_by,
	receipt_json, error_json, created_at, updated_at
`

func scanDelivery(scanner rowScanner) (domain.Delivery, error) {
	var (
		del               domain.Delivery
		targetIdempotency string
		status            string
		sendAttempted     int
		claimID           sql.NullString
		leaseExpiresAt    sql.NullString
		finalizedBy       sql.NullString
		receiptJSON       sql.NullString
		errorJSON         sql.NullString
	)
	if err := scanner.Scan(
		&del.ID,
		&del.MessageID,
		&del.TargetID,
		&del.TargetInstanceID,
		&del.ConfigRevision,
		&targetIdempotency,
		&del.RequestID,
		&status,
		&del.AttemptCount,
		&del.MaxAttempts,
		&sendAttempted,
		&claimID,
		&leaseExpiresAt,
		&finalizedBy,
		&receiptJSON,
		&errorJSON,
		&del.CreatedAt,
		&del.UpdatedAt,
	); err != nil {
		return domain.Delivery{}, err
	}

	del.TargetIdempotency = domain.TargetIdempotency(targetIdempotency)
	del.Status = domain.DeliveryStatus(status)
	del.SendAttempted = sendAttempted != 0
	del.ClaimID = scanNullableString(claimID)
	del.LeaseExpiresAt = scanNullableString(leaseExpiresAt)
	if finalizedBy.Valid {
		fb := domain.FinalizedBy(finalizedBy.String)
		del.FinalizedBy = &fb
	}
	if receiptJSON.Valid {
		del.ReceiptJSON = json.RawMessage(receiptJSON.String)
	}
	if errorJSON.Valid {
		del.ErrorJSON = json.RawMessage(errorJSON.String)
	}
	return del, nil
}

func evaluateRetryEligibility(
	delivery domain.Delivery,
	liveTarget *domain.TargetConfig,
	trigger domain.RetryTrigger,
	abandonError json.RawMessage,
	nowISO string,
) (domain.RetrySettlement, error) {
	return domain.EvaluateRetryEligibility(delivery, liveTarget, trigger, abandonError, nowISO)
}

func lookupMessageSourceIDTx(ctx context.Context, conn *sql.Conn, messageID string) (string, error) {
	var sourceID string
	if err := conn.QueryRowContext(
		ctx,
		"SELECT source_id FROM messages WHERE id = ?",
		messageID,
	).Scan(&sourceID); err != nil {
		return "", fmt.Errorf("lookup source_id for message %q: %w", messageID, err)
	}
	return sourceID, nil
}

func persistDeliveryStateTx(ctx context.Context, wtx *writeTx, del domain.Delivery) error {
	sendAttemptedInt := 0
	if del.SendAttempted {
		sendAttemptedInt = 1
	}
	var claimID any
	if del.ClaimID != nil {
		claimID = *del.ClaimID
	}
	var leaseExpiresAt any
	if del.LeaseExpiresAt != nil {
		leaseExpiresAt = *del.LeaseExpiresAt
	}
	var finalizedBy any
	if del.FinalizedBy != nil {
		finalizedBy = string(*del.FinalizedBy)
	}
	var receiptJSON any
	if len(del.ReceiptJSON) > 0 {
		receiptJSON = string(del.ReceiptJSON)
	}
	var errorJSON any
	if len(del.ErrorJSON) > 0 {
		errorJSON = string(del.ErrorJSON)
	}

	// Enforce R5-b monotonicity at the SQL level: send_attempted can only transition 0 -> 1.
	_, err := wtx.conn.ExecContext(
		ctx,
		`UPDATE deliveries
		 SET status = ?,
		     attempt_count = ?,
		     send_attempted = CASE WHEN send_attempted = 1 OR ? = 1 THEN 1 ELSE 0 END,
		     claim_id = ?,
		     lease_expires_at = ?,
		     finalized_by = ?,
		     receipt_json = ?,
		     error_json = ?,
		     updated_at = ?
		 WHERE id = ?`,
		string(del.Status),
		del.AttemptCount,
		sendAttemptedInt,
		claimID,
		leaseExpiresAt,
		finalizedBy,
		receiptJSON,
		errorJSON,
		del.UpdatedAt,
		del.ID,
	)
	if err != nil {
		return fmt.Errorf("persist delivery %q state: %w", del.ID, err)
	}
	return nil
}

func emitDeliverySettledEventTx(
	ctx context.Context,
	wtx *writeTx,
	settlement domain.RetrySettlement,
	sourceID string,
	nowISO string,
) error {
	var (
		ev  domain.NewDomainEvent
		err error
	)
	switch settlement.Delivery.Status {
	case domain.DeliveryStatusPending:
		ev, err = domain.NewDeliveryPendingEvent(settlement.Delivery, sourceID, settlement.PendingReason, nowISO)
	case domain.DeliveryStatusFailed:
		ev, err = domain.NewDeliveryFailedEvent(settlement.Delivery, sourceID, nowISO)
	case domain.DeliveryStatusUnknown:
		ev, err = domain.NewDeliveryUnknownEvent(settlement.Delivery, sourceID, nowISO)
	default:
		return fmt.Errorf("unexpected settled delivery status %q", settlement.Delivery.Status)
	}
	if err != nil {
		return fmt.Errorf("build settled delivery event: %w", err)
	}
	_, err = wtx.appendEvent(ctx, ev)
	return err
}

func (s *SQLiteStore) settleDeliveryIfLeaseExpiredTx(
	ctx context.Context,
	wtx *writeTx,
	del domain.Delivery,
	now time.Time,
) (domain.Delivery, bool, error) {
	if del.Status != domain.DeliveryStatusClaimed || del.LeaseExpiresAt == nil {
		return del, false, nil
	}
	expired, err := domain.IsLeaseExpired(*del.LeaseExpiresAt, now)
	if err != nil {
		return domain.Delivery{}, false, fmt.Errorf("parse lease_expires_at for delivery %q: %w", del.ID, err)
	}
	if !expired {
		return del, false, nil
	}

	liveTarget, err := queryTargetConfigByInstanceTx(ctx, wtx.conn, del.TargetInstanceID)
	if err != nil {
		return domain.Delivery{}, false, err
	}
	nowISO := domain.FormatUTC(now)
	settlement, err := evaluateRetryEligibility(del, liveTarget, domain.RetryTriggerLeaseExpired, nil, nowISO)
	if err != nil {
		return domain.Delivery{}, false, err
	}
	if err := persistDeliveryStateTx(ctx, wtx, settlement.Delivery); err != nil {
		return domain.Delivery{}, false, err
	}
	sourceID, err := lookupMessageSourceIDTx(ctx, wtx.conn, del.MessageID)
	if err != nil {
		return domain.Delivery{}, false, err
	}
	if err := emitDeliverySettledEventTx(ctx, wtx, settlement, sourceID, nowISO); err != nil {
		return domain.Delivery{}, false, err
	}
	return settlement.Delivery, true, nil
}

func (s *SQLiteStore) settleClaimedDeliveriesTx(
	ctx context.Context,
	wtx *writeTx,
	query string,
	args []any,
	now time.Time,
) (int, *time.Time, error) {
	rows, err := wtx.conn.QueryContext(ctx, query, args...)
	if err != nil {
		return 0, nil, fmt.Errorf("query claimed deliveries for settlement: %w", err)
	}
	var claimed []domain.Delivery
	for rows.Next() {
		del, err := scanDelivery(rows)
		if err != nil {
			_ = rows.Close()
			return 0, nil, fmt.Errorf("scan claimed delivery: %w", err)
		}
		claimed = append(claimed, del)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return 0, nil, fmt.Errorf("iterate claimed deliveries: %w", err)
	}
	if err := rows.Close(); err != nil {
		return 0, nil, fmt.Errorf("close claimed deliveries rows: %w", err)
	}

	settledCount := 0
	var earliestActive *time.Time
	for _, del := range claimed {
		if del.LeaseExpiresAt == nil {
			continue
		}
		expiresAt, err := domain.ParseUTC(*del.LeaseExpiresAt)
		if err != nil {
			return 0, nil, fmt.Errorf("parse lease_expires_at for delivery %q: %w", del.ID, err)
		}
		if !now.UTC().Before(expiresAt) {
			if _, settled, err := s.settleDeliveryIfLeaseExpiredTx(ctx, wtx, del, now); err != nil {
				return 0, nil, err
			} else if settled {
				settledCount++
			}
		} else {
			if earliestActive == nil || expiresAt.Before(*earliestActive) {
				t := expiresAt
				earliestActive = &t
			}
		}
	}
	return settledCount, earliestActive, nil
}

// DeliveryCreate creates a new pending delivery bound to the active target_configs instance
// and revision (R5-a), or deduplicates idempotently by request_id.
func (s *SQLiteStore) DeliveryCreate(
	ctx context.Context,
	input domain.DeliveryCreateInput,
) (domain.DeliveryCreateOutput, error) {
	if err := domain.ValidateDeliveryCreateInput(input); err != nil {
		return domain.DeliveryCreateOutput{}, err
	}

	var output domain.DeliveryCreateOutput
	err := s.withImmediateTx(ctx, func(ctx context.Context, wtx *writeTx) error {
		existing, err := scanDelivery(
			wtx.conn.QueryRowContext(
				ctx,
				"SELECT "+deliverySelectColumns+" FROM deliveries WHERE request_id = ?",
				input.RequestID,
			),
		)
		if err == nil {
			if existing.MessageID != input.MessageID || existing.TargetID != input.TargetID {
				return domain.Conflict(
					fmt.Sprintf("request_id %q already exists with a different message_id or target_id", input.RequestID),
				)
			}
			settled, _, settleErr := s.settleDeliveryIfLeaseExpiredTx(ctx, wtx, existing, s.clock.Now())
			if settleErr != nil {
				return settleErr
			}
			output = domain.DeliveryCreateOutput{
				Delivery:     settled,
				Deduplicated: true,
			}
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("lookup delivery by request_id %q: %w", input.RequestID, err)
		}

		// R1: If a pending_dispatches intent already exists for this request_id, enforce
		// strict identity binding against its persisted (message_id, target_id, target_instance_id)
		// so a deleted-and-recreated target with the same target_id cannot hijack the intent.
		var pendingIntent *domain.PendingDispatch
		pd, pdErr := scanPendingDispatch(
			wtx.conn.QueryRowContext(
				ctx,
				"SELECT "+pendingDispatchSelectColumns+" FROM pending_dispatches WHERE request_id = ?",
				input.RequestID,
			),
		)
		if pdErr == nil {
			if pd.MessageID != input.MessageID || pd.TargetID != input.TargetID {
				return domain.Conflict(
					fmt.Sprintf(
						"request_id %q conflicts with pending dispatch for message %q / target %q",
						input.RequestID,
						pd.MessageID,
						pd.TargetID,
					),
				)
			}
			pendingIntent = &pd
		} else if !errors.Is(pdErr, sql.ErrNoRows) {
			return fmt.Errorf("lookup pending dispatch by request_id %q: %w", input.RequestID, pdErr)
		}

		var sourceID string
		if err := wtx.conn.QueryRowContext(
			ctx,
			"SELECT source_id FROM messages WHERE id = ?",
			input.MessageID,
		).Scan(&sourceID); errors.Is(err, sql.ErrNoRows) {
			return domain.NotFound(fmt.Sprintf("message %q not found", input.MessageID))
		} else if err != nil {
			return fmt.Errorf("lookup message %q: %w", input.MessageID, err)
		}

		// R5-a: refuse missing or tombstone-deleted target_id; never persist config_revision=0.
		target, found, err := queryActiveTargetConfigTx(ctx, wtx.conn, input.TargetID)
		if err != nil {
			return err
		}
		if !found {
			return domain.NotFound(fmt.Sprintf("active target %q not found", input.TargetID))
		}
		if pendingIntent != nil && target.InstanceID != pendingIntent.TargetInstanceID {
			return domain.Conflict(
				fmt.Sprintf(
					"pending dispatch request_id %q is bound to target instance %q, not active instance %q",
					input.RequestID,
					pendingIntent.TargetInstanceID,
					target.InstanceID,
				),
			)
		}
		if target.ConfigRevision < 1 {
			return domain.Conflict(fmt.Sprintf("target %q has invalid config_revision %d", input.TargetID, target.ConfigRevision))
		}
		if input.ExpectedConfigRevision > 0 && target.ConfigRevision != input.ExpectedConfigRevision {
			return domain.Conflict(
				fmt.Sprintf(
					"target %q config_revision mismatch: expected %d, actual %d",
					target.TargetID,
					input.ExpectedConfigRevision,
					target.ConfigRevision,
				),
			)
		}

		nowISO := domain.FormatUTC(s.clock.Now())
		del := domain.Delivery{
			ID:                s.idGen.NextID(),
			MessageID:         input.MessageID,
			TargetID:          target.TargetID,
			TargetInstanceID:  target.InstanceID,
			ConfigRevision:    target.ConfigRevision,
			TargetIdempotency: target.Idempotency,
			RequestID:         input.RequestID,
			Status:            domain.DeliveryStatusPending,
			AttemptCount:      0,
			MaxAttempts:       target.MaxAttempts,
			SendAttempted:     false,
			CreatedAt:         nowISO,
			UpdatedAt:         nowISO,
		}

		if _, err := wtx.conn.ExecContext(
			ctx,
			`INSERT INTO deliveries (
				id, message_id, target_id, target_instance_id, config_revision,
				target_idempotency, request_id, status, attempt_count, max_attempts,
				send_attempted, claim_id, lease_expires_at, finalized_by,
				receipt_json, error_json, created_at, updated_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, 'pending', 0, ?, 0, NULL, NULL, NULL, NULL, NULL, ?, ?)`,
			del.ID,
			del.MessageID,
			del.TargetID,
			del.TargetInstanceID,
			del.ConfigRevision,
			string(del.TargetIdempotency),
			del.RequestID,
			del.MaxAttempts,
			del.CreatedAt,
			del.UpdatedAt,
		); err != nil {
			return fmt.Errorf("insert delivery: %w", err)
		}

		ev, err := domain.NewDeliveryPendingEvent(del, sourceID, domain.PendingReasonCreated, nowISO)
		if err != nil {
			return fmt.Errorf("build delivery.pending event: %w", err)
		}
		if _, err := wtx.appendEvent(ctx, ev); err != nil {
			return err
		}

		output = domain.DeliveryCreateOutput{
			Delivery:     del,
			Deduplicated: false,
		}
		return nil
	})
	if err != nil {
		return domain.DeliveryCreateOutput{}, err
	}
	return output, nil
}

// DeliveryCreateReplacingPendingDispatch atomically verifies inside a single BEGIN IMMEDIATE
// transaction that OldRequestID still has no materialized delivery and still belongs to the
// active ExpectedTargetInstance, creates the replacement delivery under NewRequestID, and
// deletes OldRequestID (and any NewRequestID placeholder) from pending_dispatches.
// Any failure rolls back the entire transaction so replacement delivery creation and old
// intent cleanup can never diverge across restarts (R3).
func (s *SQLiteStore) DeliveryCreateReplacingPendingDispatch(
	ctx context.Context,
	input domain.DeliveryCreateReplacingPendingDispatchInput,
) (domain.DeliveryCreateOutput, error) {
	if err := domain.ValidateDeliveryCreateReplacingPendingDispatchInput(input); err != nil {
		return domain.DeliveryCreateOutput{}, err
	}

	var output domain.DeliveryCreateOutput
	err := s.withImmediateTx(ctx, func(ctx context.Context, wtx *writeTx) error {
		// 1. Re-verify inside BEGIN IMMEDIATE that OldRequestID has NO materialized delivery.
		var existingOldDelID string
		if err := wtx.conn.QueryRowContext(
			ctx,
			"SELECT id FROM deliveries WHERE request_id = ?",
			input.OldRequestID,
		).Scan(&existingOldDelID); err == nil {
			return domain.Conflict(
				fmt.Sprintf(
					"pending dispatch %q already has materialized delivery %q",
					input.OldRequestID,
					existingOldDelID,
				),
			)
		} else if !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("check materialized delivery for old request_id %q: %w", input.OldRequestID, err)
		}

		// 2. Verify OldRequestID still exists in pending_dispatches and matches identity.
		oldPD, err := scanPendingDispatch(
			wtx.conn.QueryRowContext(
				ctx,
				"SELECT "+pendingDispatchSelectColumns+" FROM pending_dispatches WHERE request_id = ?",
				input.OldRequestID,
			),
		)
		if errors.Is(err, sql.ErrNoRows) {
			return domain.NotFound(fmt.Sprintf("pending dispatch %q not found", input.OldRequestID))
		}
		if err != nil {
			return fmt.Errorf("lookup old pending dispatch %q: %w", input.OldRequestID, err)
		}
		if oldPD.MessageID != input.MessageID ||
			oldPD.TargetID != input.TargetID ||
			oldPD.TargetInstanceID != input.ExpectedTargetInstance {
			return domain.Conflict(
				fmt.Sprintf("pending dispatch %q identity does not match replacement request", input.OldRequestID),
			)
		}

		// 3. Ensure NewRequestID is fresh in deliveries and non-conflicting in pending_dispatches.
		var existingNewDelID string
		if err := wtx.conn.QueryRowContext(
			ctx,
			"SELECT id FROM deliveries WHERE request_id = ?",
			input.NewRequestID,
		).Scan(&existingNewDelID); err == nil {
			return domain.Conflict(fmt.Sprintf("new request_id %q already exists on delivery %q", input.NewRequestID, existingNewDelID))
		} else if !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("check new request_id %q: %w", input.NewRequestID, err)
		}

		if newPD, pdErr := scanPendingDispatch(
			wtx.conn.QueryRowContext(
				ctx,
				"SELECT "+pendingDispatchSelectColumns+" FROM pending_dispatches WHERE request_id = ?",
				input.NewRequestID,
			),
		); pdErr == nil {
			if newPD.MessageID != input.MessageID ||
				newPD.TargetID != input.TargetID ||
				newPD.TargetInstanceID != input.ExpectedTargetInstance {
				return domain.Conflict(
					fmt.Sprintf("new request_id %q conflicts with existing pending dispatch", input.NewRequestID),
				)
			}
		} else if !errors.Is(pdErr, sql.ErrNoRows) {
			return fmt.Errorf("lookup new pending dispatch %q: %w", input.NewRequestID, pdErr)
		}

		// 4. Verify message and active target still match ExpectedTargetInstance (R2 + R5-a).
		var sourceID string
		if err := wtx.conn.QueryRowContext(
			ctx,
			"SELECT source_id FROM messages WHERE id = ?",
			input.MessageID,
		).Scan(&sourceID); errors.Is(err, sql.ErrNoRows) {
			return domain.NotFound(fmt.Sprintf("message %q not found", input.MessageID))
		} else if err != nil {
			return fmt.Errorf("lookup message %q: %w", input.MessageID, err)
		}

		target, found, err := queryActiveTargetConfigTx(ctx, wtx.conn, input.TargetID)
		if err != nil {
			return err
		}
		if !found {
			return domain.NotFound(fmt.Sprintf("active target %q not found", input.TargetID))
		}
		if target.InstanceID != input.ExpectedTargetInstance {
			return domain.Conflict(
				fmt.Sprintf(
					"pending dispatch %q is bound to target instance %q, not active instance %q",
					input.OldRequestID,
					input.ExpectedTargetInstance,
					target.InstanceID,
				),
			)
		}
		if target.ConfigRevision < 1 {
			return domain.Conflict(fmt.Sprintf("target %q has invalid config_revision %d", input.TargetID, target.ConfigRevision))
		}

		// 5. Insert replacement delivery and emit Outbox event.
		nowISO := domain.FormatUTC(s.clock.Now())
		del := domain.Delivery{
			ID:                s.idGen.NextID(),
			MessageID:         input.MessageID,
			TargetID:          target.TargetID,
			TargetInstanceID:  target.InstanceID,
			ConfigRevision:    target.ConfigRevision,
			TargetIdempotency: target.Idempotency,
			RequestID:         input.NewRequestID,
			Status:            domain.DeliveryStatusPending,
			AttemptCount:      0,
			MaxAttempts:       target.MaxAttempts,
			SendAttempted:     false,
			CreatedAt:         nowISO,
			UpdatedAt:         nowISO,
		}

		if _, err := wtx.conn.ExecContext(
			ctx,
			`INSERT INTO deliveries (
				id, message_id, target_id, target_instance_id, config_revision,
				target_idempotency, request_id, status, attempt_count, max_attempts,
				send_attempted, claim_id, lease_expires_at, finalized_by,
				receipt_json, error_json, created_at, updated_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, 'pending', 0, ?, 0, NULL, NULL, NULL, NULL, NULL, ?, ?)`,
			del.ID,
			del.MessageID,
			del.TargetID,
			del.TargetInstanceID,
			del.ConfigRevision,
			string(del.TargetIdempotency),
			del.RequestID,
			del.MaxAttempts,
			del.CreatedAt,
			del.UpdatedAt,
		); err != nil {
			return fmt.Errorf("insert replacement delivery: %w", err)
		}

		ev, err := domain.NewDeliveryPendingEvent(del, sourceID, domain.PendingReasonCreated, nowISO)
		if err != nil {
			return fmt.Errorf("build delivery.pending event: %w", err)
		}
		if _, err := wtx.appendEvent(ctx, ev); err != nil {
			return err
		}

		// 6. Atomically remove OldRequestID (and any NewRequestID placeholder) in the SAME tx.
		res, err := wtx.conn.ExecContext(
			ctx,
			"DELETE FROM pending_dispatches WHERE request_id = ?",
			input.OldRequestID,
		)
		if err != nil {
			return fmt.Errorf("delete replaced pending dispatch %q: %w", input.OldRequestID, err)
		}
		affected, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("check replaced pending dispatch rows affected: %w", err)
		}
		if affected != 1 {
			return domain.Conflict(fmt.Sprintf("pending dispatch %q was modified concurrently", input.OldRequestID))
		}

		if _, err := wtx.conn.ExecContext(
			ctx,
			"DELETE FROM pending_dispatches WHERE request_id = ?",
			input.NewRequestID,
		); err != nil {
			return fmt.Errorf("delete new pending dispatch placeholder %q: %w", input.NewRequestID, err)
		}

		output = domain.DeliveryCreateOutput{
			Delivery:     del,
			Deduplicated: false,
		}
		return nil
	})
	if err != nil {
		return domain.DeliveryCreateOutput{}, err
	}
	return output, nil
}

// MarkDeliverySendAttempted validates that claimID is active and that the bound target config
// (instance_id, config_revision, not deleted) still matches before monotonically persisting
// send_attempted = true (R5-b). If the lease expired or the target config changed/deleted,
// the resulting settlement and outbox event are committed before returning the error so the
// caller must NOT issue any outbound network request.
func (s *SQLiteStore) MarkDeliverySendAttempted(
	ctx context.Context,
	deliveryID string,
	claimID string,
) (domain.Delivery, error) {
	if strings.TrimSpace(deliveryID) == "" {
		return domain.Delivery{}, domain.InvalidArgument("delivery_id must be a non-empty string")
	}
	if strings.TrimSpace(claimID) == "" {
		return domain.Delivery{}, domain.InvalidArgument("claim_id must be a non-empty string")
	}

	var (
		result     domain.Delivery
		outcomeErr error
	)
	err := s.withImmediateTx(ctx, func(ctx context.Context, wtx *writeTx) error {
		record, err := scanDelivery(
			wtx.conn.QueryRowContext(
				ctx,
				"SELECT "+deliverySelectColumns+" FROM deliveries WHERE id = ?",
				deliveryID,
			),
		)
		if errors.Is(err, sql.ErrNoRows) {
			return domain.NotFound(fmt.Sprintf("delivery %q not found", deliveryID))
		}
		if err != nil {
			return fmt.Errorf("query delivery %q: %w", deliveryID, err)
		}

		now := s.clock.Now()
		if record.Status == domain.DeliveryStatusClaimed && record.LeaseExpiresAt != nil {
			settled, expired, settleErr := s.settleDeliveryIfLeaseExpiredTx(ctx, wtx, record, now)
			if settleErr != nil {
				return settleErr
			}
			if expired {
				result = settled
				outcomeErr = domain.ClaimNotActive(fmt.Sprintf("claim for delivery %q has expired and was settled", record.ID))
				return nil
			}
		}

		if record.Status != domain.DeliveryStatusClaimed || record.ClaimID == nil || *record.ClaimID != claimID {
			return domain.ClaimNotActive(fmt.Sprintf("claim_id %q is not active for delivery %q", claimID, record.ID))
		}

		liveTarget, err := queryTargetConfigByInstanceTx(ctx, wtx.conn, record.TargetInstanceID)
		if err != nil {
			return err
		}
		nowISO := domain.FormatUTC(now)

		// Pre-send config mismatch: NEVER set send_attempted=true for this attempt;
		// settle via evaluateRetryEligibility using persisted historical send_attempted.
		if !domain.TargetConfigMatchesDelivery(record, liveTarget) {
			settlement, err := evaluateRetryEligibility(
				record,
				liveTarget,
				domain.RetryTriggerPreSendConfigMismatch,
				nil,
				nowISO,
			)
			if err != nil {
				return err
			}
			if err := persistDeliveryStateTx(ctx, wtx, settlement.Delivery); err != nil {
				return err
			}
			sourceID, err := lookupMessageSourceIDTx(ctx, wtx.conn, record.MessageID)
			if err != nil {
				return err
			}
			if err := emitDeliverySettledEventTx(ctx, wtx, settlement, sourceID, nowISO); err != nil {
				return err
			}
			result = settlement.Delivery
			outcomeErr = domain.Conflict(
				fmt.Sprintf(
					"target %q config changed or deleted before send; delivery %q settled to %q",
					record.TargetID,
					record.ID,
					settlement.Delivery.Status,
				),
			)
			return nil
		}

		res, err := wtx.conn.ExecContext(
			ctx,
			`UPDATE deliveries
			 SET send_attempted = 1, updated_at = ?
			 WHERE id = ? AND claim_id = ? AND status = 'claimed'`,
			nowISO,
			record.ID,
			claimID,
		)
		if err != nil {
			return fmt.Errorf("mark delivery %q send_attempted: %w", record.ID, err)
		}
		affected, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("check send_attempted rows affected: %w", err)
		}
		if affected != 1 {
			return domain.ClaimNotActive(fmt.Sprintf("claim_id %q is not active for delivery %q", claimID, record.ID))
		}

		updated := record.Clone()
		updated.SendAttempted = true
		updated.UpdatedAt = nowISO
		result = updated
		return nil
	})
	if err != nil {
		return domain.Delivery{}, err
	}
	if outcomeErr != nil {
		return result, outcomeErr
	}
	return result, nil
}

// DeliveryAbandon releases an active claim via the unified evaluateRetryEligibility matrix.
// If the lease has already expired, the expired-lease settlement is committed and broadcast
// before returning claim_not_active.
func (s *SQLiteStore) DeliveryAbandon(
	ctx context.Context,
	input domain.DeliveryAbandonInput,
) (domain.Delivery, error) {
	if err := domain.ValidateDeliveryAbandonInput(input); err != nil {
		return domain.Delivery{}, err
	}

	var (
		result     domain.Delivery
		outcomeErr error
	)
	err := s.withImmediateTx(ctx, func(ctx context.Context, wtx *writeTx) error {
		record, err := scanDelivery(
			wtx.conn.QueryRowContext(
				ctx,
				"SELECT "+deliverySelectColumns+" FROM deliveries WHERE id = ?",
				input.DeliveryID,
			),
		)
		if errors.Is(err, sql.ErrNoRows) {
			return domain.NotFound(fmt.Sprintf("delivery %q not found", input.DeliveryID))
		}
		if err != nil {
			return fmt.Errorf("query delivery %q: %w", input.DeliveryID, err)
		}

		now := s.clock.Now()
		if record.Status == domain.DeliveryStatusClaimed && record.LeaseExpiresAt != nil {
			settled, expired, settleErr := s.settleDeliveryIfLeaseExpiredTx(ctx, wtx, record, now)
			if settleErr != nil {
				return settleErr
			}
			if expired {
				result = settled
				outcomeErr = domain.ClaimNotActive(fmt.Sprintf("claim for delivery %q has expired and was settled", record.ID))
				return nil
			}
		}

		if record.Status != domain.DeliveryStatusClaimed || record.ClaimID == nil || *record.ClaimID != input.ClaimID {
			return domain.ClaimNotActive(fmt.Sprintf("claim_id %q is not active for delivery %q", input.ClaimID, record.ID))
		}

		liveTarget, err := queryTargetConfigByInstanceTx(ctx, wtx.conn, record.TargetInstanceID)
		if err != nil {
			return err
		}
		nowISO := domain.FormatUTC(now)
		settlement, err := evaluateRetryEligibility(
			record,
			liveTarget,
			domain.RetryTriggerAbandon,
			input.ErrorJSON,
			nowISO,
		)
		if err != nil {
			return err
		}
		if err := persistDeliveryStateTx(ctx, wtx, settlement.Delivery); err != nil {
			return err
		}
		sourceID, err := lookupMessageSourceIDTx(ctx, wtx.conn, record.MessageID)
		if err != nil {
			return err
		}
		if err := emitDeliverySettledEventTx(ctx, wtx, settlement, sourceID, nowISO); err != nil {
			return err
		}
		result = settlement.Delivery
		return nil
	})
	if err != nil {
		return domain.Delivery{}, err
	}
	if outcomeErr != nil {
		return result, outcomeErr
	}
	return result, nil
}

// DeliveryReleaseUnsentClaim releases an active claim BEFORE MarkDeliverySendAttempted was ever
// called (for example, when a concurrent plugin upgrade supersedes the claimed runner generation, R2-b).
//   - If the target config changed or was deleted, it settles via evaluateRetryEligibility (R5-a/b).
//   - If the delivery has NEVER been sent (send_attempted == false) and target config still matches,
//     it returns the delivery to pending without consuming an attempt (so even non-idempotent
//     max_attempts=1 targets are never wrongly settled to unknown) and emits delivery.pending.
//   - If send_attempted is already true from a prior attempt, it delegates to evaluateRetryEligibility.
func (s *SQLiteStore) DeliveryReleaseUnsentClaim(
	ctx context.Context,
	deliveryID string,
	claimID string,
) (domain.Delivery, error) {
	if strings.TrimSpace(deliveryID) == "" {
		return domain.Delivery{}, domain.InvalidArgument("delivery_id must be a non-empty string")
	}
	if strings.TrimSpace(claimID) == "" {
		return domain.Delivery{}, domain.InvalidArgument("claim_id must be a non-empty string")
	}

	var (
		result     domain.Delivery
		outcomeErr error
	)
	err := s.withImmediateTx(ctx, func(ctx context.Context, wtx *writeTx) error {
		record, err := scanDelivery(
			wtx.conn.QueryRowContext(
				ctx,
				"SELECT "+deliverySelectColumns+" FROM deliveries WHERE id = ?",
				deliveryID,
			),
		)
		if errors.Is(err, sql.ErrNoRows) {
			return domain.NotFound(fmt.Sprintf("delivery %q not found", deliveryID))
		}
		if err != nil {
			return fmt.Errorf("query delivery %q: %w", deliveryID, err)
		}

		now := s.clock.Now()
		if record.Status == domain.DeliveryStatusClaimed && record.LeaseExpiresAt != nil {
			settled, expired, settleErr := s.settleDeliveryIfLeaseExpiredTx(ctx, wtx, record, now)
			if settleErr != nil {
				return settleErr
			}
			if expired {
				result = settled
				outcomeErr = domain.ClaimNotActive(fmt.Sprintf("claim for delivery %q has expired and was settled", record.ID))
				return nil
			}
		}

		if record.Status != domain.DeliveryStatusClaimed || record.ClaimID == nil || *record.ClaimID != claimID {
			return domain.ClaimNotActive(fmt.Sprintf("claim_id %q is not active for delivery %q", claimID, record.ID))
		}

		liveTarget, err := queryTargetConfigByInstanceTx(ctx, wtx.conn, record.TargetInstanceID)
		if err != nil {
			return err
		}
		nowISO := domain.FormatUTC(now)

		if !domain.TargetConfigMatchesDelivery(record, liveTarget) || record.SendAttempted {
			settlement, err := evaluateRetryEligibility(
				record,
				liveTarget,
				domain.RetryTriggerAbandon,
				nil,
				nowISO,
			)
			if err != nil {
				return err
			}
			if err := persistDeliveryStateTx(ctx, wtx, settlement.Delivery); err != nil {
				return err
			}
			sourceID, err := lookupMessageSourceIDTx(ctx, wtx.conn, record.MessageID)
			if err != nil {
				return err
			}
			if err := emitDeliverySettledEventTx(ctx, wtx, settlement, sourceID, nowISO); err != nil {
				return err
			}
			result = settlement.Delivery
			return nil
		}

		released := record.Clone()
		released.Status = domain.DeliveryStatusPending
		if released.AttemptCount > 0 {
			released.AttemptCount--
		}
		released.ClaimID = nil
		released.LeaseExpiresAt = nil
		released.FinalizedBy = nil
		released.ReceiptJSON = nil
		released.ErrorJSON = nil
		released.UpdatedAt = nowISO

		if err := persistDeliveryStateTx(ctx, wtx, released); err != nil {
			return err
		}
		sourceID, err := lookupMessageSourceIDTx(ctx, wtx.conn, record.MessageID)
		if err != nil {
			return err
		}
		ev, err := domain.NewDeliveryPendingEvent(released, sourceID, domain.PendingReasonAbandoned, nowISO)
		if err != nil {
			return fmt.Errorf("build delivery.pending event: %w", err)
		}
		if _, err := wtx.appendEvent(ctx, ev); err != nil {
			return err
		}
		result = released
		return nil
	})
	if err != nil {
		return domain.Delivery{}, err
	}
	if outcomeErr != nil {
		return result, outcomeErr
	}
	return result, nil
}

// SettleOrphanedPendingDeliveriesForTargetInstance settles all pending deliveries bound strictly
// to targetInstanceID whose target config has been soft-deleted or updated (R5-a/b).
// Because the query filters by target_instance_id (not target_id), it can never interfere with
// a newly reinstalled target plugin that reuses the same target_id.
func (s *SQLiteStore) SettleOrphanedPendingDeliveriesForTargetInstance(
	ctx context.Context,
	targetInstanceID string,
) (int, error) {
	targetInstanceID = strings.TrimSpace(targetInstanceID)
	if targetInstanceID == "" {
		return 0, domain.InvalidArgument("target_instance_id must be a non-empty string")
	}

	settledCount := 0
	err := s.withImmediateTx(ctx, func(ctx context.Context, wtx *writeTx) error {
		liveTarget, err := queryTargetConfigByInstanceTx(ctx, wtx.conn, targetInstanceID)
		if err != nil {
			return err
		}
		rows, err := wtx.conn.QueryContext(
			ctx,
			"SELECT "+deliverySelectColumns+
				" FROM deliveries WHERE target_instance_id = ? AND status = 'pending'"+
				" ORDER BY updated_at ASC, created_at ASC, id ASC",
			targetInstanceID,
		)
		if err != nil {
			return fmt.Errorf("query orphaned pending deliveries for target_instance_id %q: %w", targetInstanceID, err)
		}
		var candidates []domain.Delivery
		for rows.Next() {
			del, scanErr := scanDelivery(rows)
			if scanErr != nil {
				_ = rows.Close()
				return fmt.Errorf("scan orphaned pending delivery: %w", scanErr)
			}
			candidates = append(candidates, del)
		}
		if err := rows.Close(); err != nil {
			return fmt.Errorf("close orphaned pending deliveries rows: %w", err)
		}
		if err := rows.Err(); err != nil {
			return fmt.Errorf("iterate orphaned pending deliveries: %w", err)
		}
		if len(candidates) == 0 {
			return nil
		}

		nowISO := domain.FormatUTC(s.clock.Now())
		for _, candidate := range candidates {
			if domain.TargetConfigMatchesDelivery(candidate, liveTarget) {
				continue
			}
			settlement, err := evaluateRetryEligibility(
				candidate,
				liveTarget,
				domain.RetryTriggerPreSendConfigMismatch,
				nil,
				nowISO,
			)
			if err != nil {
				return err
			}
			if err := persistDeliveryStateTx(ctx, wtx, settlement.Delivery); err != nil {
				return err
			}
			sourceID, err := lookupMessageSourceIDTx(ctx, wtx.conn, candidate.MessageID)
			if err != nil {
				return err
			}
			if err := emitDeliverySettledEventTx(ctx, wtx, settlement, sourceID, nowISO); err != nil {
				return err
			}
			settledCount++
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return settledCount, nil
}

// DeliveryClaim settles expired leases for input.TargetID, evicts any pending deliveries whose
// bound (instance_id, config_revision) is no longer valid via evaluateRetryEligibility so stale
// rows never jam the queue or reroute to a new destination, and claims the next valid pending
// delivery in retry-yield order (updated_at ASC, created_at ASC, id ASC).
func (s *SQLiteStore) DeliveryClaim(
	ctx context.Context,
	input domain.DeliveryClaimInput,
) (domain.DeliveryClaimOutput, error) {
	if err := domain.ValidateDeliveryClaimInput(input); err != nil {
		return domain.DeliveryClaimOutput{}, err
	}

	leaseTTL := input.LeaseTTL
	if leaseTTL == 0 {
		leaseTTL = s.leaseTTL
	}

	var output domain.DeliveryClaimOutput
	err := s.withImmediateTx(ctx, func(ctx context.Context, wtx *writeTx) error {
		now := s.clock.Now()
		nowISO := domain.FormatUTC(now)
		nowFloor, err := domain.ParseUTC(nowISO)
		if err != nil {
			return err
		}
		leaseExpiresAt := domain.FormatUTC(nowFloor.Add(leaseTTL))

		// 1. Lazily settle expired claimed leases for this target using idx_deliveries_claimed_expiry.
		if _, _, err := s.settleClaimedDeliveriesTx(
			ctx,
			wtx,
			"SELECT "+deliverySelectColumns+" FROM deliveries WHERE status = 'claimed' AND lease_expires_at IS NOT NULL AND lease_expires_at <= ? AND target_id = ?",
			[]any{nowISO, input.TargetID},
			now,
		); err != nil {
			return err
		}

		// 2. Find the next valid pending delivery in retry-yield order, immediately settling
		//    any pending rows whose target instance or config_revision is invalidated (R5-a/b).
		for {
			candidate, err := scanDelivery(
				wtx.conn.QueryRowContext(
					ctx,
					"SELECT "+deliverySelectColumns+
						" FROM deliveries WHERE target_id = ? AND status = 'pending'"+
						" ORDER BY updated_at ASC, created_at ASC, id ASC LIMIT 1",
					input.TargetID,
				),
			)
			if errors.Is(err, sql.ErrNoRows) {
				output = domain.DeliveryClaimOutput{}
				return nil
			}
			if err != nil {
				return fmt.Errorf("query next pending delivery for target %q: %w", input.TargetID, err)
			}

			liveTarget, err := queryTargetConfigByInstanceTx(ctx, wtx.conn, candidate.TargetInstanceID)
			if err != nil {
				return err
			}
			if !domain.TargetConfigMatchesDelivery(candidate, liveTarget) {
				settlement, err := evaluateRetryEligibility(
					candidate,
					liveTarget,
					domain.RetryTriggerPreSendConfigMismatch,
					nil,
					nowISO,
				)
				if err != nil {
					return err
				}
				if err := persistDeliveryStateTx(ctx, wtx, settlement.Delivery); err != nil {
					return err
				}
				sourceID, err := lookupMessageSourceIDTx(ctx, wtx.conn, candidate.MessageID)
				if err != nil {
					return err
				}
				if err := emitDeliverySettledEventTx(ctx, wtx, settlement, sourceID, nowISO); err != nil {
					return err
				}
				continue
			}

			claimed := candidate.Clone()
			claimed.Status = domain.DeliveryStatusClaimed
			claimed.AttemptCount = candidate.AttemptCount + 1
			claimed.ClaimID = domain.Ptr(s.idGen.NextID())
			claimed.LeaseExpiresAt = domain.Ptr(leaseExpiresAt)
			claimed.FinalizedBy = nil
			claimed.ReceiptJSON = nil
			claimed.ErrorJSON = nil
			claimed.UpdatedAt = nowISO

			if err := persistDeliveryStateTx(ctx, wtx, claimed); err != nil {
				return err
			}

			msg, err := scanProjectedMessage(
				wtx.conn.QueryRowContext(
					ctx,
					"SELECT "+projectedMessageSelectColumns+
						" FROM messages m JOIN entities e ON e.id = m.entity_id WHERE m.id = ?",
					claimed.MessageID,
				),
			)
			if err != nil {
				return fmt.Errorf("load message %q for claimed delivery %q: %w", claimed.MessageID, claimed.ID, err)
			}

			ev, err := domain.NewDeliveryClaimedEvent(claimed, msg.SourceID, nowISO)
			if err != nil {
				return fmt.Errorf("build delivery.claimed event: %w", err)
			}
			if _, err := wtx.appendEvent(ctx, ev); err != nil {
				return err
			}

			output = domain.DeliveryClaimOutput{
				Delivery: &claimed,
				Message:  &msg,
			}
			return nil
		}
	})
	if err != nil {
		return domain.DeliveryClaimOutput{}, err
	}
	return output, nil
}

// DeliveryReport records a sender outcome (delivered / failed / unknown) for an active claim.
//   - Repeated sender reports for the same claim_id use domain.DeepJSONEqual (big-int safe):
//     equivalent payload -> idempotent success without duplicate events; mismatch -> conflict.
//   - Reports arriving after lease expiry first commit the expired-lease settlement & event
//     inside the same BEGIN IMMEDIATE transaction and broadcast after releasing writeMu,
//     then return claim_not_active outside the transaction.
func (s *SQLiteStore) DeliveryReport(
	ctx context.Context,
	input domain.DeliveryReportInput,
) (domain.Delivery, error) {
	if err := domain.ValidateDeliveryReportInput(input); err != nil {
		return domain.Delivery{}, err
	}

	var (
		result     domain.Delivery
		outcomeErr error
	)
	err := s.withImmediateTx(ctx, func(ctx context.Context, wtx *writeTx) error {
		record, err := scanDelivery(
			wtx.conn.QueryRowContext(
				ctx,
				"SELECT "+deliverySelectColumns+" FROM deliveries WHERE id = ?",
				input.DeliveryID,
			),
		)
		if errors.Is(err, sql.ErrNoRows) {
			return domain.NotFound(fmt.Sprintf("delivery %q not found", input.DeliveryID))
		}
		if err != nil {
			return fmt.Errorf("query delivery %q: %w", input.DeliveryID, err)
		}

		// 1. Idempotent repeat / conflict detection for an already accepted sender report.
		if (record.Status == domain.DeliveryStatusDelivered ||
			record.Status == domain.DeliveryStatusFailed ||
			record.Status == domain.DeliveryStatusUnknown) &&
			record.FinalizedBy != nil &&
			*record.FinalizedBy == domain.FinalizedBySender &&
			record.ClaimID != nil &&
			*record.ClaimID == input.ClaimID {
			matches, err := domain.MatchesSenderReportPayload(record, input)
			if err != nil {
				return fmt.Errorf("compare repeated delivery_report payload: %w", err)
			}
			if matches {
				result = record
				return nil
			}
			return domain.Conflict(
				fmt.Sprintf("delivery_report payload conflicts with accepted report for claim_id %q", input.ClaimID),
			)
		}

		now := s.clock.Now()
		nowISO := domain.FormatUTC(now)

		// 2. Late report against an expired lease: commit expired settlement + event first,
		//    broadcast after writeMu release, then surface claim_not_active to the caller.
		if record.Status == domain.DeliveryStatusClaimed && record.LeaseExpiresAt != nil {
			settled, expired, settleErr := s.settleDeliveryIfLeaseExpiredTx(ctx, wtx, record, now)
			if settleErr != nil {
				return settleErr
			}
			if expired {
				result = settled
				outcomeErr = domain.ClaimNotActive(fmt.Sprintf("claim for delivery %q has expired and was settled", record.ID))
				return nil
			}
		}

		// 3. Active matching claim -> finalize with finalized_by = "sender".
		if record.Status == domain.DeliveryStatusClaimed && record.ClaimID != nil && *record.ClaimID == input.ClaimID {
			finalized := record.Clone()
			finalized.Status = input.Outcome
			finalized.FinalizedBy = domain.Ptr(domain.FinalizedBySender)
			finalized.LeaseExpiresAt = nil
			finalized.UpdatedAt = nowISO
			finalized.ReceiptJSON = nil
			finalized.ErrorJSON = nil
			if input.Outcome == domain.DeliveryStatusDelivered {
				finalized.ReceiptJSON = append(json.RawMessage(nil), input.ReceiptJSON...)
			} else if len(input.ErrorJSON) > 0 {
				finalized.ErrorJSON = append(json.RawMessage(nil), input.ErrorJSON...)
			}

			if err := persistDeliveryStateTx(ctx, wtx, finalized); err != nil {
				return err
			}
			sourceID, err := lookupMessageSourceIDTx(ctx, wtx.conn, record.MessageID)
			if err != nil {
				return err
			}

			var ev domain.NewDomainEvent
			switch finalized.Status {
			case domain.DeliveryStatusDelivered:
				ev, err = domain.NewDeliveryDeliveredEvent(finalized, sourceID, nowISO)
			case domain.DeliveryStatusFailed:
				ev, err = domain.NewDeliveryFailedEvent(finalized, sourceID, nowISO)
			default:
				ev, err = domain.NewDeliveryUnknownEvent(finalized, sourceID, nowISO)
			}
			if err != nil {
				return fmt.Errorf("build finalized delivery event: %w", err)
			}
			if _, err := wtx.appendEvent(ctx, ev); err != nil {
				return err
			}

			result = finalized
			return nil
		}

		// 4. All other states (pending, wrong claim_id, finalized by lease_expired/system/other claim).
		return domain.ClaimNotActive(fmt.Sprintf("claim_id %q is not active for delivery %q", input.ClaimID, record.ID))
	})
	if err != nil {
		return domain.Delivery{}, err
	}
	if outcomeErr != nil {
		return result, outcomeErr
	}
	return result, nil
}

// DeliveryGet fetches a single delivery by ID. It checks a read-only WAL snapshot first and
// acquires BEGIN IMMEDIATE only when the delivery has an expired claimed lease that needs
// lazy settlement. Historical deliveries for soft-deleted targets remain queryable.
func (s *SQLiteStore) DeliveryGet(ctx context.Context, deliveryID string) (domain.Delivery, error) {
	if strings.TrimSpace(deliveryID) == "" {
		return domain.Delivery{}, domain.InvalidArgument("delivery_id must be a non-empty string")
	}

	var (
		snapshot    domain.Delivery
		needsSettle bool
	)
	if err := s.withReadTx(ctx, func(ctx context.Context, conn *sql.Conn) error {
		del, err := scanDelivery(
			conn.QueryRowContext(
				ctx,
				"SELECT "+deliverySelectColumns+" FROM deliveries WHERE id = ?",
				deliveryID,
			),
		)
		if errors.Is(err, sql.ErrNoRows) {
			return domain.NotFound(fmt.Sprintf("delivery %q not found", deliveryID))
		}
		if err != nil {
			return fmt.Errorf("query delivery %q: %w", deliveryID, err)
		}
		if del.Status == domain.DeliveryStatusClaimed && del.LeaseExpiresAt != nil {
			expired, expErr := domain.IsLeaseExpired(*del.LeaseExpiresAt, s.clock.Now())
			if expErr != nil {
				return fmt.Errorf("parse lease_expires_at for delivery %q: %w", del.ID, expErr)
			}
			if expired {
				needsSettle = true
				return nil
			}
		}
		snapshot = del
		return nil
	}); err != nil {
		return domain.Delivery{}, err
	}
	if !needsSettle {
		return snapshot, nil
	}

	var result domain.Delivery
	err := s.withImmediateTx(ctx, func(ctx context.Context, wtx *writeTx) error {
		del, err := scanDelivery(
			wtx.conn.QueryRowContext(
				ctx,
				"SELECT "+deliverySelectColumns+" FROM deliveries WHERE id = ?",
				deliveryID,
			),
		)
		if errors.Is(err, sql.ErrNoRows) {
			return domain.NotFound(fmt.Sprintf("delivery %q not found", deliveryID))
		}
		if err != nil {
			return fmt.Errorf("query delivery %q: %w", deliveryID, err)
		}

		settled, _, err := s.settleDeliveryIfLeaseExpiredTx(ctx, wtx, del, s.clock.Now())
		if err != nil {
			return err
		}
		result = settled
		return nil
	})
	if err != nil {
		return domain.Delivery{}, err
	}
	return result, nil
}

func hasExpiredClaimedDeliveriesTx(
	ctx context.Context,
	conn *sql.Conn,
	messageID *string,
	targetID *string,
	nowISO string,
) (bool, error) {
	conds := []string{"status = 'claimed'", "lease_expires_at IS NOT NULL", "lease_expires_at <= ?"}
	args := []any{nowISO}
	if messageID != nil {
		conds = append(conds, "message_id = ?")
		args = append(args, *messageID)
	}
	if targetID != nil {
		conds = append(conds, "target_id = ?")
		args = append(args, *targetID)
	}
	var exists int
	if err := conn.QueryRowContext(
		ctx,
		"SELECT EXISTS(SELECT 1 FROM deliveries WHERE "+strings.Join(conds, " AND ")+" LIMIT 1)",
		args...,
	).Scan(&exists); err != nil {
		return false, fmt.Errorf("check expired claimed deliveries: %w", err)
	}
	return exists != 0, nil
}

func queryDeliveryListTx(
	ctx context.Context,
	conn *sql.Conn,
	validated domain.ValidatedDeliveryListInput,
) (domain.DeliveryListOutput, error) {
	var conds []string
	var args []any
	if validated.MessageID != nil {
		conds = append(conds, "message_id = ?")
		args = append(args, *validated.MessageID)
	}
	if validated.TargetID != nil {
		conds = append(conds, "target_id = ?")
		args = append(args, *validated.TargetID)
	}
	if validated.Status != nil {
		conds = append(conds, "status = ?")
		args = append(args, string(*validated.Status))
	}
	if validated.FinalizedBy != nil {
		conds = append(conds, "finalized_by = ?")
		args = append(args, string(*validated.FinalizedBy))
	}
	if validated.Cursor != nil {
		conds = append(conds, "(created_at < ? OR (created_at = ? AND id < ?))")
		args = append(args, validated.CursorTSUTC, validated.CursorTSUTC, validated.Cursor.ID)
	}

	whereClause := ""
	if len(conds) > 0 {
		whereClause = " WHERE " + strings.Join(conds, " AND ")
	}
	query := "SELECT " + deliverySelectColumns + " FROM deliveries" + whereClause +
		" ORDER BY created_at DESC, id DESC LIMIT ?"
	args = append(args, validated.Limit+1)

	rows, err := conn.QueryContext(ctx, query, args...)
	if err != nil {
		return domain.DeliveryListOutput{}, fmt.Errorf("list deliveries: %w", err)
	}
	defer func() {
		_ = rows.Close()
	}()

	deliveries := make([]domain.Delivery, 0, validated.Limit)
	hasMore := false
	for rows.Next() {
		del, err := scanDelivery(rows)
		if err != nil {
			return domain.DeliveryListOutput{}, fmt.Errorf("scan delivery row: %w", err)
		}
		if len(deliveries) == validated.Limit {
			hasMore = true
			break
		}
		deliveries = append(deliveries, del)
	}
	if err := rows.Err(); err != nil {
		return domain.DeliveryListOutput{}, fmt.Errorf("iterate delivery rows: %w", err)
	}

	var nextCursor *string
	if hasMore && len(deliveries) > 0 {
		last := deliveries[len(deliveries)-1]
		encoded := domain.EncodeKeysetCursor(domain.CursorKindDelivery, last.CreatedAt, last.ID)
		nextCursor = &encoded
	}

	return domain.DeliveryListOutput{
		Deliveries: deliveries,
		NextCursor: nextCursor,
	}, nil
}

// DeliveryList queries deliveries with filters and stable (created_at DESC, id DESC) keyset
// pagination. It checks a read-only WAL snapshot first and acquires BEGIN IMMEDIATE only when
// matching expired claimed leases exist and require lazy settlement.
// Historical deliveries for soft-deleted targets remain queryable.
func (s *SQLiteStore) DeliveryList(
	ctx context.Context,
	input domain.DeliveryListInput,
) (domain.DeliveryListOutput, error) {
	validated, err := domain.ValidateDeliveryListInput(input)
	if err != nil {
		return domain.DeliveryListOutput{}, err
	}

	var (
		output     domain.DeliveryListOutput
		hasExpired bool
	)
	if err := s.withReadTx(ctx, func(ctx context.Context, conn *sql.Conn) error {
		nowISO := domain.FormatUTC(s.clock.Now())
		exists, err := hasExpiredClaimedDeliveriesTx(ctx, conn, validated.MessageID, validated.TargetID, nowISO)
		if err != nil {
			return err
		}
		if exists {
			hasExpired = true
			return nil
		}
		output, err = queryDeliveryListTx(ctx, conn, validated)
		return err
	}); err != nil {
		return domain.DeliveryListOutput{}, err
	}
	if !hasExpired {
		return output, nil
	}

	err = s.withImmediateTx(ctx, func(ctx context.Context, wtx *writeTx) error {
		now := s.clock.Now()
		nowISO := domain.FormatUTC(now)
		// 1. Lazily settle expired claimed deliveries scoped to (message_id, target_id),
		//    filtering lease_expires_at <= nowISO to hit idx_deliveries_claimed_expiry.
		settleConds := []string{"status = 'claimed'", "lease_expires_at IS NOT NULL", "lease_expires_at <= ?"}
		settleArgs := []any{nowISO}
		if validated.MessageID != nil {
			settleConds = append(settleConds, "message_id = ?")
			settleArgs = append(settleArgs, *validated.MessageID)
		}
		if validated.TargetID != nil {
			settleConds = append(settleConds, "target_id = ?")
			settleArgs = append(settleArgs, *validated.TargetID)
		}
		if _, _, err := s.settleClaimedDeliveriesTx(
			ctx,
			wtx,
			"SELECT "+deliverySelectColumns+" FROM deliveries WHERE "+strings.Join(settleConds, " AND "),
			settleArgs,
			now,
		); err != nil {
			return err
		}

		// 2. Query matching deliveries with full filters and keyset cursor pagination.
		out, err := queryDeliveryListTx(ctx, wtx.conn, validated)
		if err != nil {
			return err
		}
		output = out
		return nil
	})
	if err != nil {
		return domain.DeliveryListOutput{}, err
	}
	return output, nil
}

// HasAnyDeliveryHistory reports whether any row exists in deliveries using a pure read-only
// WAL snapshot query (never acquires writeMu, never opens BEGIN IMMEDIATE, zero write side effects).
func (s *SQLiteStore) HasAnyDeliveryHistory(ctx context.Context) (bool, error) {
	var exists int
	err := s.withReadTx(ctx, func(ctx context.Context, conn *sql.Conn) error {
		return conn.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM deliveries LIMIT 1)").Scan(&exists)
	})
	if err != nil {
		return false, fmt.Errorf("check delivery history existence: %w", err)
	}
	return exists != 0, nil
}

// HasPendingOrExpiredDeliveryForTarget reports whether targetID has at least one pending delivery
// or expired claimed lease using a pure read-only WAL snapshot (avoiding redundant artifact/Keychain
// verification and BEGIN IMMEDIATE on idle or draining-complete target wakes, P2-12).
func (s *SQLiteStore) HasPendingOrExpiredDeliveryForTarget(ctx context.Context, targetID string) (bool, error) {
	if strings.TrimSpace(targetID) == "" {
		return false, nil
	}
	var exists int
	nowISO := domain.FormatUTC(s.clock.Now())
	err := s.withReadTx(ctx, func(ctx context.Context, conn *sql.Conn) error {
		return conn.QueryRowContext(
			ctx,
			`SELECT EXISTS(
				SELECT 1 FROM deliveries WHERE target_id = ? AND status = 'pending' LIMIT 1
			) OR EXISTS(
				SELECT 1 FROM deliveries WHERE status = 'claimed' AND lease_expires_at IS NOT NULL AND lease_expires_at <= ? AND target_id = ? LIMIT 1
			)`,
			targetID,
			nowISO,
			targetID,
		).Scan(&exists)
	})
	if err != nil {
		return false, fmt.Errorf("check pending deliveries for target %q: %w", targetID, err)
	}
	return exists != 0, nil
}

// RecoverExpiredLeases settles all expired claimed deliveries across the database in one
// BEGIN IMMEDIATE transaction (for startup, timer expiration, and sleep/wake recovery),
// returning the number of settled rows and the earliest remaining unexpired lease deadline.
func (s *SQLiteStore) RecoverExpiredLeases(
	ctx context.Context,
) (domain.RecoverExpiredLeasesOutput, error) {
	var output domain.RecoverExpiredLeasesOutput
	err := s.withImmediateTx(ctx, func(ctx context.Context, wtx *writeTx) error {
		now := s.clock.Now()
		nowISO := domain.FormatUTC(now)
		settledCount, _, err := s.settleClaimedDeliveriesTx(
			ctx,
			wtx,
			"SELECT "+deliverySelectColumns+" FROM deliveries WHERE status = 'claimed' AND lease_expires_at IS NOT NULL AND lease_expires_at <= ?",
			[]any{nowISO},
			now,
		)
		if err != nil {
			return err
		}
		nextExpires, err := queryNextLeaseExpirationTx(ctx, wtx.conn)
		if err != nil {
			return err
		}
		output = domain.RecoverExpiredLeasesOutput{
			SettledCount:     settledCount,
			NextLeaseExpires: nextExpires,
		}
		return nil
	})
	if err != nil {
		return domain.RecoverExpiredLeasesOutput{}, err
	}
	return output, nil
}

func queryNextLeaseExpirationTx(ctx context.Context, conn *sql.Conn) (*time.Time, error) {
	var minExpires sql.NullString
	err := conn.QueryRowContext(
		ctx,
		"SELECT MIN(lease_expires_at) FROM deliveries WHERE status = 'claimed' AND lease_expires_at IS NOT NULL",
	).Scan(&minExpires)
	if err != nil {
		return nil, fmt.Errorf("query next lease expiration: %w", err)
	}
	if !minExpires.Valid || minExpires.String == "" {
		return nil, nil
	}
	parsed, err := domain.ParseUTC(minExpires.String)
	if err != nil {
		return nil, fmt.Errorf("parse next lease expiration %q: %w", minExpires.String, err)
	}
	return &parsed, nil
}

// NextLeaseExpiration returns the earliest lease_expires_at among currently claimed deliveries,
// or (nil, nil) when no claimed deliveries exist.
func (s *SQLiteStore) NextLeaseExpiration(ctx context.Context) (*time.Time, error) {
	var minExpires sql.NullString
	err := s.db.QueryRowContext(
		ctx,
		"SELECT MIN(lease_expires_at) FROM deliveries WHERE status = 'claimed' AND lease_expires_at IS NOT NULL",
	).Scan(&minExpires)
	if err != nil {
		return nil, fmt.Errorf("query next lease expiration: %w", err)
	}
	if !minExpires.Valid || minExpires.String == "" {
		return nil, nil
	}
	parsed, err := domain.ParseUTC(minExpires.String)
	if err != nil {
		return nil, fmt.Errorf("parse next lease expiration %q: %w", minExpires.String, err)
	}
	return &parsed, nil
}
