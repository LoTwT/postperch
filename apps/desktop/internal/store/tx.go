package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"

	"github.com/LoTwT/postperch/apps/desktop/internal/domain"
)

type beforeCommitHooksKey struct{}

// WithBeforeCommitHooks returns a derived context whose fn is invoked immediately after
// SQLite COMMIT + writeMu release and strictly BEFORE synchronous post-commit hooks
// (EventBus listeners) run. Callers holding an external store-access RLock across a store
// write use this to release their lock before external callbacks execute (R3-b).
func WithBeforeCommitHooks(ctx context.Context, fn func()) context.Context {
	if ctx == nil || fn == nil {
		return ctx
	}
	if prev, ok := ctx.Value(beforeCommitHooksKey{}).(func()); ok && prev != nil {
		chained := func() {
			fn()
			prev()
		}
		return context.WithValue(ctx, beforeCommitHooksKey{}, chained)
	}
	return context.WithValue(ctx, beforeCommitHooksKey{}, fn)
}

type writeTx struct {
	store  *SQLiteStore
	conn   *sql.Conn
	events []domain.DomainEvent
}

// withImmediateTx serializes write operations under writeMu using an explicit BEGIN IMMEDIATE
// transaction. Post-commit hooks are dispatched only after COMMIT succeeds AND writeMu is released.
func (s *SQLiteStore) withImmediateTx(
	ctx context.Context,
	fn func(ctx context.Context, wtx *writeTx) error,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	events, err := s.execImmediateTx(ctx, fn)
	if err != nil {
		return err
	}

	if release, ok := ctx.Value(beforeCommitHooksKey{}).(func()); ok && release != nil {
		release()
	}

	if len(events) > 0 {
		s.dispatchCommitHooks(events)
	}
	return nil
}

func (s *SQLiteStore) execImmediateTx(
	ctx context.Context,
	fn func(ctx context.Context, wtx *writeTx) error,
) ([]domain.DomainEvent, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	if err := ctx.Err(); err != nil {
		return nil, err
	}

	conn, err := s.db.Conn(ctx)
	if err != nil {
		return nil, err
	}
	defer func() {
		_ = conn.Close()
	}()

	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		// If ctx cancelled mid-BEGIN, the underlying SQLite connection could be left inside
		// an open transaction; attempt bounded rollback or discard the connection.
		if ctx.Err() != nil {
			s.rollbackOrDiscardConn(conn)
		}
		return nil, err
	}

	committed := false
	defer func() {
		if !committed {
			s.rollbackOrDiscardConn(conn)
		}
	}()

	wtx := &writeTx{
		store: s,
		conn:  conn,
	}
	if err := fn(ctx, wtx); err != nil {
		return nil, err
	}

	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		return nil, err
	}
	committed = true
	return wtx.events, nil
}

// withReadTx executes fn inside a deferred BEGIN read-only snapshot transaction with R1-a
// bounded rollback protection.
func (s *SQLiteStore) withReadTx(
	ctx context.Context,
	fn func(ctx context.Context, conn *sql.Conn) error,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	conn, err := s.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer func() {
		_ = conn.Close()
	}()

	if _, err := conn.ExecContext(ctx, "BEGIN"); err != nil {
		if ctx.Err() != nil {
			s.rollbackOrDiscardConn(conn)
		}
		return err
	}

	committed := false
	defer func() {
		if !committed {
			s.rollbackOrDiscardConn(conn)
		}
	}()

	if err := fn(ctx, conn); err != nil {
		return err
	}

	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		return err
	}
	committed = true
	return nil
}

// rollbackOrDiscardConn enforces R1-a: never reuse a potentially cancelled caller ctx for ROLLBACK.
// If ROLLBACK fails, mark the underlying driver connection bad so database/sql discards it rather
// than returning a dirty transaction state to the pool.
func (s *SQLiteStore) rollbackOrDiscardConn(conn *sql.Conn) {
	cleanupCtx, cancel := context.WithTimeout(context.Background(), s.rollbackTimeout)
	defer cancel()

	var rbErr error
	if s.rollbackFunc != nil {
		rbErr = s.rollbackFunc(cleanupCtx, conn)
	} else {
		_, rbErr = conn.ExecContext(cleanupCtx, "ROLLBACK")
	}

	if rbErr != nil {
		_ = conn.Raw(func(any) error {
			return driver.ErrBadConn
		})
		if s.onRollbackFailure != nil {
			s.onRollbackFailure(rbErr)
		}
	}
}

// appendEvent inserts an outbox event and atomically advances persistent monotonic watermarks
// in the same write transaction (postperch://events for all events, postperch://inbox for message.*).
func (wtx *writeTx) appendEvent(
	ctx context.Context,
	ev domain.NewDomainEvent,
) (domain.DomainEvent, error) {
	var targetID any
	if ev.TargetID != nil {
		targetID = *ev.TargetID
	}

	res, err := wtx.conn.ExecContext(
		ctx,
		`INSERT INTO events (
			type, recorded_at, entity_id, source_id, target_id, payload_json
		) VALUES (?, ?, ?, ?, ?, ?)`,
		string(ev.Type),
		ev.RecordedAt,
		ev.EntityID,
		ev.SourceID,
		targetID,
		string(ev.Payload),
	)
	if err != nil {
		return domain.DomainEvent{}, fmt.Errorf("insert outbox event: %w", err)
	}

	seq, err := res.LastInsertId()
	if err != nil {
		return domain.DomainEvent{}, fmt.Errorf("read outbox event seq: %w", err)
	}

	if err := wtx.advanceWatermark(ctx, domain.ResourceURIEvents, seq, ev.RecordedAt); err != nil {
		return domain.DomainEvent{}, err
	}
	if domain.IsInboxEvent(ev.Type) {
		if err := wtx.advanceWatermark(ctx, domain.ResourceURIInbox, seq, ev.RecordedAt); err != nil {
			return domain.DomainEvent{}, err
		}
	}

	persisted := domain.DomainEvent{
		Seq:        seq,
		Type:       ev.Type,
		RecordedAt: ev.RecordedAt,
		EntityID:   ev.EntityID,
		SourceID:   ev.SourceID,
		TargetID:   ev.TargetID,
		Payload:    append([]byte(nil), ev.Payload...),
	}
	wtx.events = append(wtx.events, persisted)
	return persisted, nil
}

func (wtx *writeTx) advanceWatermark(
	ctx context.Context,
	resourceKey string,
	seq int64,
	updatedAt string,
) error {
	_, err := wtx.conn.ExecContext(
		ctx,
		`INSERT INTO resource_watermarks (resource_key, latest_seq, updated_at)
		 VALUES (?, ?, ?)
		 ON CONFLICT(resource_key) DO UPDATE SET
		   latest_seq = MAX(resource_watermarks.latest_seq, excluded.latest_seq),
		   updated_at = excluded.updated_at`,
		resourceKey,
		seq,
		updatedAt,
	)
	if err != nil {
		return fmt.Errorf("advance resource watermark %q: %w", resourceKey, err)
	}
	return nil
}
