package store

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// AuditEvent is one row of the security audit log (spec section 5). It never
// holds a secret, question text or an IP address.
type AuditEvent struct {
	ActorID string            // the user who acted; "" for none, such as glas admin or a failed login
	Action  string            // one of the actions in migrations/00003_audit_events.sql
	Target  string            // what was acted on, such as user:<id>; "" for none
	Meta    map[string]string // small facts, such as {"reason": "wrong_password"}
}

// Audit writes one event.
func (db *DB) Audit(ctx context.Context, e AuditEvent) error {
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	return insertAudit(ctx, db.pool, e)
}

// execer is a pool or a transaction.
type execer interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

func insertAudit(ctx context.Context, q execer, e AuditEvent) error {
	meta := []byte("{}")
	if len(e.Meta) > 0 {
		var err error
		if meta, err = json.Marshal(e.Meta); err != nil {
			return fmt.Errorf("audit %s: %w", e.Action, err)
		}
	}
	_, err := q.Exec(ctx,
		"INSERT INTO audit_events (actor_user_id, action, target, meta) VALUES (nullif($1, '')::uuid, $2, nullif($3, ''), $4)",
		e.ActorID, e.Action, e.Target, meta)
	if err != nil {
		return fmt.Errorf("audit %s: %w", e.Action, err)
	}
	return nil
}

// AuditEntry is an audit event as the audit log page shows it, with the
// names and emails of its actor and of a target of the form user:<id>.
type AuditEntry struct {
	ID                      int64
	At                      time.Time
	Action                  string
	Target                  string
	Meta                    map[string]string
	ActorName, ActorEmail   string // empty for no actor
	TargetName, TargetEmail string // empty unless the target is a user
}

// AuditEvents returns up to limit events, newest first by ID. before > 0
// returns only events older than that ID: keyset paging, so events written
// meanwhile cause no gaps or repeats (D-063).
func (db *DB) AuditEvents(ctx context.Context, before int64, limit int) ([]AuditEntry, error) {
	if before <= 0 {
		before = math.MaxInt64 // one plain bound, so the index scan starts at it
	}
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	rows, err := db.pool.Query(ctx, `SELECT e.id, e.at, e.action, coalesce(e.target, ''), e.meta,
		coalesce(a.display_name, ''), coalesce(a.email::text, ''), coalesce(t.display_name, ''), coalesce(t.email::text, '')
		FROM audit_events e
		LEFT JOIN users a ON a.id = e.actor_user_id
		LEFT JOIN users t ON e.target = 'user:' || t.id::text
		WHERE e.id < $1
		ORDER BY e.id DESC
		LIMIT $2`, before, limit)
	if err != nil {
		return nil, fmt.Errorf("audit events: %w", err)
	}
	out, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (AuditEntry, error) {
		var e AuditEntry
		var meta map[string]any
		err := r.Scan(&e.ID, &e.At, &e.Action, &e.Target, &meta, &e.ActorName, &e.ActorEmail, &e.TargetName, &e.TargetEmail)
		if len(meta) > 0 {
			e.Meta = make(map[string]string, len(meta))
			for k, v := range meta {
				e.Meta[k] = fmt.Sprint(v)
			}
		}
		return e, err
	})
	if err != nil {
		return nil, fmt.Errorf("audit events: %w", err)
	}
	return out, nil
}
