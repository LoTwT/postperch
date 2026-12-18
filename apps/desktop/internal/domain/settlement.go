package domain

import (
	"encoding/json"
	"fmt"
	"time"
)

// RetryTrigger identifies why retry eligibility / settlement is being evaluated.
type RetryTrigger string

const (
	RetryTriggerLeaseExpired          RetryTrigger = "lease_expired"
	RetryTriggerAbandon               RetryTrigger = "abandon"
	RetryTriggerPreSendConfigMismatch RetryTrigger = "pre_send_config_mismatch"
)

// RetrySettlement describes the outcome of EvaluateRetryEligibility.
type RetrySettlement struct {
	Delivery      Delivery
	PendingReason PendingReason
}

// TargetConfigMatchesDelivery reports whether liveTarget is active (not tombstone-deleted)
// and matches the delivery's bound target_id, target_instance_id, and config_revision (R5-a).
func TargetConfigMatchesDelivery(delivery Delivery, liveTarget *TargetConfig) bool {
	if liveTarget == nil || liveTarget.DeletedAt != nil {
		return false
	}
	return liveTarget.InstanceID == delivery.TargetInstanceID &&
		liveTarget.TargetID == delivery.TargetID &&
		liveTarget.ConfigRevision == delivery.ConfigRevision
}

// IsLeaseExpired reports whether now has reached or passed leaseExpiresAt (fixed .000Z UTC).
func IsLeaseExpired(leaseExpiresAt string, now time.Time) (bool, error) {
	expiresAt, err := ParseUTC(leaseExpiresAt)
	if err != nil {
		return false, err
	}
	return !now.UTC().Before(expiresAt), nil
}

// EvaluateRetryEligibility implements the unified R5-a / R5-b settlement matrix shared by
// DeliveryAbandon, lease-expiry settlement (lazy reads / timer / startup / resume),
// DeliveryClaim pending-queue eviction, and MarkDeliverySendAttempted pre-send validation.
func EvaluateRetryEligibility(
	delivery Delivery,
	liveTarget *TargetConfig,
	trigger RetryTrigger,
	abandonError json.RawMessage,
	nowISO string,
) (RetrySettlement, error) {
	finalizedBy := FinalizedBySystem
	if trigger == RetryTriggerLeaseExpired {
		finalizedBy = FinalizedByLeaseExpired
	}

	// Branch 1 (R5-a + R5-b): Target deleted, missing, or config_revision/instance_id changed.
	if !TargetConfigMatchesDelivery(delivery, liveTarget) {
		var errObj DeliveryError
		if liveTarget == nil || liveTarget.DeletedAt != nil {
			errObj = DeliveryError{
				Code:    "target_deleted",
				Message: fmt.Sprintf("target %q (instance %q) has been deleted", delivery.TargetID, delivery.TargetInstanceID),
			}
		} else {
			errObj = DeliveryError{
				Code: "target_config_changed",
				Message: fmt.Sprintf(
					"target %q (instance %q) config_revision changed from %d to %d",
					delivery.TargetID,
					delivery.TargetInstanceID,
					delivery.ConfigRevision,
					liveTarget.ConfigRevision,
				),
			}
		}
		errJSON, err := json.Marshal(errObj)
		if err != nil {
			return RetrySettlement{}, fmt.Errorf("marshal target mismatch error: %w", err)
		}

		settled := delivery.Clone()
		settled.UpdatedAt = nowISO
		settled.FinalizedBy = Ptr(finalizedBy)
		settled.ReceiptJSON = nil
		settled.ErrorJSON = errJSON
		if trigger != RetryTriggerLeaseExpired {
			settled.LeaseExpiresAt = nil
		}

		// R5-b invariant: ONLY provably never-sent (!send_attempted) deliveries settle to failed;
		// any delivery that may have been sent in any attempt settles to unknown for manual review.
		if delivery.SendAttempted {
			settled.Status = DeliveryStatusUnknown
		} else {
			settled.Status = DeliveryStatusFailed
		}
		return RetrySettlement{Delivery: settled}, nil
	}

	// Branch 2: Target config is active and (instance_id, config_revision) match exactly.
	if delivery.TargetIdempotency == TargetIdempotencyDeliveryID && delivery.AttemptCount < delivery.MaxAttempts {
		settled := delivery.Clone()
		settled.Status = DeliveryStatusPending
		settled.ClaimID = nil
		settled.LeaseExpiresAt = nil
		settled.FinalizedBy = nil
		settled.ReceiptJSON = nil
		settled.ErrorJSON = nil
		settled.UpdatedAt = nowISO
		// settled.SendAttempted is preserved monotonically (never reset to false).

		reason := PendingReasonLeaseExpired
		if trigger == RetryTriggerAbandon {
			reason = PendingReasonAbandoned
		}
		return RetrySettlement{
			Delivery:      settled,
			PendingReason: reason,
		}, nil
	}

	// Config still matches, but target is non-idempotent or attempt_count >= max_attempts -> unknown.
	var errJSON json.RawMessage
	if trigger == RetryTriggerAbandon && len(abandonError) > 0 {
		errJSON = append(json.RawMessage(nil), abandonError...)
	} else if delivery.TargetIdempotency == TargetIdempotencyDeliveryID {
		raw, err := json.Marshal(DeliveryError{
			Code:    "max_attempts_exceeded",
			Message: "Delivery reached max_attempts before sender reported a terminal outcome.",
		})
		if err != nil {
			return RetrySettlement{}, fmt.Errorf("marshal max_attempts_exceeded error: %w", err)
		}
		errJSON = raw
	} else if trigger == RetryTriggerAbandon {
		raw, err := json.Marshal(DeliveryError{
			Code:    "delivery_abandoned",
			Message: "Delivery was abandoned on a non-idempotent target.",
		})
		if err != nil {
			return RetrySettlement{}, fmt.Errorf("marshal delivery_abandoned error: %w", err)
		}
		errJSON = raw
	} else {
		raw, err := json.Marshal(DeliveryError{
			Code:    "lease_expired",
			Message: "Delivery lease expired before sender reported an outcome.",
		})
		if err != nil {
			return RetrySettlement{}, fmt.Errorf("marshal lease_expired error: %w", err)
		}
		errJSON = raw
	}

	settled := delivery.Clone()
	settled.Status = DeliveryStatusUnknown
	settled.FinalizedBy = Ptr(finalizedBy)
	settled.ReceiptJSON = nil
	settled.ErrorJSON = errJSON
	settled.UpdatedAt = nowISO
	if trigger != RetryTriggerLeaseExpired {
		settled.LeaseExpiresAt = nil
	}
	return RetrySettlement{Delivery: settled}, nil
}

// MatchesSenderReportPayload checks whether a repeated DeliveryReportInput for an already
// sender-finalized delivery with the same claim_id carries an equivalent payload using
// arbitrary-precision DeepJSONEqual.
func MatchesSenderReportPayload(delivery Delivery, input DeliveryReportInput) (bool, error) {
	if delivery.Status != input.Outcome {
		return false, nil
	}
	switch delivery.Status {
	case DeliveryStatusDelivered:
		if len(delivery.ReceiptJSON) == 0 || len(input.ReceiptJSON) == 0 {
			return false, nil
		}
		return DeepJSONEqual(delivery.ReceiptJSON, input.ReceiptJSON)
	case DeliveryStatusFailed:
		if len(delivery.ErrorJSON) == 0 || len(input.ErrorJSON) == 0 {
			return false, nil
		}
		return DeepJSONEqual(delivery.ErrorJSON, input.ErrorJSON)
	case DeliveryStatusUnknown:
		if len(delivery.ErrorJSON) == 0 && len(input.ErrorJSON) == 0 {
			return true, nil
		}
		if len(delivery.ErrorJSON) == 0 || len(input.ErrorJSON) == 0 {
			return false, nil
		}
		return DeepJSONEqual(delivery.ErrorJSON, input.ErrorJSON)
	default:
		return false, nil
	}
}
