package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/LoTwT/postperch/apps/desktop/internal/domain"
)

const pendingDispatchSelectColumns = `
	request_id, message_id, target_id, target_instance_id, created_at, status
`

func scanPendingDispatch(scanner rowScanner) (domain.PendingDispatch, error) {
	var (
		pd     domain.PendingDispatch
		status string
	)
	if err := scanner.Scan(
		&pd.RequestID,
		&pd.MessageID,
		&pd.TargetID,
		&pd.TargetInstanceID,
		&pd.CreatedAt,
		&status,
	); err != nil {
		return domain.PendingDispatch{}, err
	}
	pd.Status = domain.PendingDispatchStatus(status)
	return pd, nil
}

// PendingDispatchCreate persists a local outbound dispatch intent keyed by request_id.
// Multiple independent intents for the same (message_id, target_id) may coexist simultaneously.
func (s *SQLiteStore) PendingDispatchCreate(
	ctx context.Context,
	input domain.PendingDispatchCreateInput,
) (domain.PendingDispatch, error) {
	if err := domain.ValidatePendingDispatchCreateInput(input); err != nil {
		return domain.PendingDispatch{}, err
	}

	var result domain.PendingDispatch
	err := s.withImmediateTx(ctx, func(ctx context.Context, wtx *writeTx) error {
		existing, err := scanPendingDispatch(
			wtx.conn.QueryRowContext(
				ctx,
				"SELECT "+pendingDispatchSelectColumns+" FROM pending_dispatches WHERE request_id = ?",
				input.RequestID,
			),
		)
		if err == nil {
			if existing.MessageID != input.MessageID ||
				existing.TargetID != input.TargetID ||
				(input.TargetInstanceID != "" && existing.TargetInstanceID != input.TargetInstanceID) {
				return domain.Conflict(
					fmt.Sprintf("pending dispatch request_id %q already exists with different parameters", input.RequestID),
				)
			}
			result = existing
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("lookup pending dispatch %q: %w", input.RequestID, err)
		}

		// Ensure referenced message exists.
		var msgID string
		if err := wtx.conn.QueryRowContext(
			ctx,
			"SELECT id FROM messages WHERE id = ?",
			input.MessageID,
		).Scan(&msgID); errors.Is(err, sql.ErrNoRows) {
			return domain.NotFound(fmt.Sprintf("message %q not found", input.MessageID))
		} else if err != nil {
			return fmt.Errorf("lookup message %q for pending dispatch: %w", input.MessageID, err)
		}

		// Resolve active target config so the intent binds to a real non-deleted target instance.
		activeTarget, found, err := queryActiveTargetConfigTx(ctx, wtx.conn, input.TargetID)
		if err != nil {
			return err
		}
		if !found {
			return domain.NotFound(fmt.Sprintf("active target %q not found", input.TargetID))
		}
		if input.TargetInstanceID != "" && activeTarget.InstanceID != input.TargetInstanceID {
			return domain.Conflict(
				fmt.Sprintf("target %q active instance_id is %q, not %q", input.TargetID, activeTarget.InstanceID, input.TargetInstanceID),
			)
		}

		nowISO := domain.FormatUTC(s.clock.Now())
		if _, err := wtx.conn.ExecContext(
			ctx,
			`INSERT INTO pending_dispatches (
				request_id, message_id, target_id, target_instance_id, created_at, status
			) VALUES (?, ?, ?, ?, ?, ?)`,
			input.RequestID,
			input.MessageID,
			activeTarget.TargetID,
			activeTarget.InstanceID,
			nowISO,
			string(domain.PendingDispatchStatusPending),
		); err != nil {
			return fmt.Errorf("insert pending dispatch %q: %w", input.RequestID, err)
		}

		result = domain.PendingDispatch{
			RequestID:        input.RequestID,
			MessageID:        input.MessageID,
			TargetID:         activeTarget.TargetID,
			TargetInstanceID: activeTarget.InstanceID,
			CreatedAt:        nowISO,
			Status:           domain.PendingDispatchStatusPending,
		}
		return nil
	})
	if err != nil {
		return domain.PendingDispatch{}, err
	}
	return result, nil
}

// PendingDispatchGet fetches a persisted pending dispatch intent by request_id.
func (s *SQLiteStore) PendingDispatchGet(ctx context.Context, requestID string) (domain.PendingDispatch, error) {
	if strings.TrimSpace(requestID) == "" {
		return domain.PendingDispatch{}, domain.InvalidArgument("request_id must be a non-empty string")
	}

	pd, err := scanPendingDispatch(
		s.db.QueryRowContext(
			ctx,
			"SELECT "+pendingDispatchSelectColumns+" FROM pending_dispatches WHERE request_id = ?",
			requestID,
		),
	)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.PendingDispatch{}, domain.NotFound(fmt.Sprintf("pending dispatch %q not found", requestID))
	}
	if err != nil {
		return domain.PendingDispatch{}, fmt.Errorf("query pending dispatch %q: %w", requestID, err)
	}
	return pd, nil
}

// PendingDispatchList lists persisted pending dispatch intents matching optional filters.
func (s *SQLiteStore) PendingDispatchList(
	ctx context.Context,
	input domain.PendingDispatchListInput,
) ([]domain.PendingDispatch, error) {
	if err := domain.ValidatePendingDispatchListInput(input); err != nil {
		return nil, err
	}

	var conditions []string
	var args []any
	if input.MessageID != nil {
		conditions = append(conditions, "message_id = ?")
		args = append(args, *input.MessageID)
	}
	if input.TargetID != nil {
		conditions = append(conditions, "target_id = ?")
		args = append(args, *input.TargetID)
	}
	if input.Status != nil {
		conditions = append(conditions, "status = ?")
		args = append(args, string(*input.Status))
	}

	query := "SELECT " + pendingDispatchSelectColumns + " FROM pending_dispatches"
	if len(conditions) > 0 {
		query += " WHERE " + strings.Join(conditions, " AND ")
	}
	query += " ORDER BY created_at ASC, request_id ASC"

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list pending dispatches: %w", err)
	}
	defer func() {
		_ = rows.Close()
	}()

	dispatches := []domain.PendingDispatch{}
	for rows.Next() {
		pd, err := scanPendingDispatch(rows)
		if err != nil {
			return nil, fmt.Errorf("scan pending dispatch row: %w", err)
		}
		dispatches = append(dispatches, pd)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate pending dispatch rows: %w", err)
	}
	return dispatches, nil
}

// PendingDispatchDelete removes a pending dispatch intent by request_id.
func (s *SQLiteStore) PendingDispatchDelete(ctx context.Context, requestID string) error {
	if strings.TrimSpace(requestID) == "" {
		return domain.InvalidArgument("request_id must be a non-empty string")
	}

	return s.withImmediateTx(ctx, func(ctx context.Context, wtx *writeTx) error {
		res, err := wtx.conn.ExecContext(
			ctx,
			"DELETE FROM pending_dispatches WHERE request_id = ?",
			requestID,
		)
		if err != nil {
			return fmt.Errorf("delete pending dispatch %q: %w", requestID, err)
		}
		affected, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("check pending dispatch delete rows affected: %w", err)
		}
		if affected == 0 {
			return domain.NotFound(fmt.Sprintf("pending dispatch %q not found", requestID))
		}
		return nil
	})
}

// PendingDispatchReconcile checks whether a persisted pending dispatch (by request_id) has
// a corresponding delivery record, lazily settling an expired claimed delivery if present.
// It never automatically creates or replays a missing delivery.
func (s *SQLiteStore) PendingDispatchReconcile(
	ctx context.Context,
	requestID string,
) (domain.PendingDispatchReconcileResult, error) {
	if strings.TrimSpace(requestID) == "" {
		return domain.PendingDispatchReconcileResult{}, domain.InvalidArgument("request_id must be a non-empty string")
	}

	var result domain.PendingDispatchReconcileResult
	err := s.withImmediateTx(ctx, func(ctx context.Context, wtx *writeTx) error {
		var dispatchPtr *domain.PendingDispatch
		pd, err := scanPendingDispatch(
			wtx.conn.QueryRowContext(
				ctx,
				"SELECT "+pendingDispatchSelectColumns+" FROM pending_dispatches WHERE request_id = ?",
				requestID,
			),
		)
		if err == nil {
			dispatchPtr = &pd
		} else if !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("lookup pending dispatch %q: %w", requestID, err)
		}

		del, err := scanDelivery(
			wtx.conn.QueryRowContext(
				ctx,
				"SELECT "+deliverySelectColumns+" FROM deliveries WHERE request_id = ?",
				requestID,
			),
		)
		if err == nil {
			if dispatchPtr != nil &&
				(del.MessageID != dispatchPtr.MessageID ||
					del.TargetID != dispatchPtr.TargetID ||
					del.TargetInstanceID != dispatchPtr.TargetInstanceID) {
				return domain.Conflict(
					fmt.Sprintf(
						"delivery %q for request_id %q does not match pending dispatch identity (bound to message %q, target %q, instance %q)",
						del.ID,
						requestID,
						dispatchPtr.MessageID,
						dispatchPtr.TargetID,
						dispatchPtr.TargetInstanceID,
					),
				)
			}
			settled, _, settleErr := s.settleDeliveryIfLeaseExpiredTx(ctx, wtx, del, s.clock.Now())
			if settleErr != nil {
				return settleErr
			}
			result = domain.PendingDispatchReconcileResult{
				Dispatch: dispatchPtr,
				Delivery: &settled,
				Found:    true,
			}
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("lookup delivery by request_id %q: %w", requestID, err)
		}

		if dispatchPtr == nil {
			return domain.NotFound(fmt.Sprintf("pending dispatch or delivery for request_id %q not found", requestID))
		}
		result = domain.PendingDispatchReconcileResult{
			Dispatch: dispatchPtr,
			Delivery: nil,
			Found:    false,
		}
		return nil
	})
	if err != nil {
		return domain.PendingDispatchReconcileResult{}, err
	}
	return result, nil
}
