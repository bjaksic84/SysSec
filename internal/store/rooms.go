package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

var (
	// ErrArchived means the room is archived, and so read only (D-071).
	ErrArchived = errors.New("store: the room is archived")
	// ErrClosed means the room is closed: it can still be archived, but its
	// settings don't change (D-074).
	ErrClosed = errors.New("store: the room is closed")
)

// Room states (spec section 5): open, then closed, then archived.
const (
	RoomOpen     = "open"
	RoomClosed   = "closed"
	RoomArchived = "archived"
)

// codeTries is how often CreateRoom draws a new join code after a collision
// with a room that isn't archived. 31^6 codes make even one rare (D-070).
const codeTries = 5

// Room is a lecture's room. Its owner never changes.
type Room struct {
	ID, OwnerID, Title, Code, Status string
	ClosedAt                         *time.Time
	Version                          int64 // up by one on every change; events carry it
	CreatedAt, UpdatedAt             time.Time
}

// NewRoom is what CreateRoom needs.
type NewRoom struct {
	OwnerID, Title string
}

// RoomListing is a room in the rooms list, with its owner's name.
type RoomListing struct {
	Room
	OwnerName string
}

var roomColumnList = []string{"id", "owner_id", "title", "code", "status", "closed_at", "version", "created_at", "updated_at"}

var roomColumns = strings.Join(roomColumnList, ", ")

// roomColumnsAs is roomColumns with a table alias, for joins.
func roomColumnsAs(alias string) string {
	return alias + "." + strings.Join(roomColumnList, ", "+alias+".")
}

func scanRoom(row pgx.Row, extra ...any) (Room, error) {
	var r Room
	err := row.Scan(append([]any{&r.ID, &r.OwnerID, &r.Title, &r.Code, &r.Status, &r.ClosedAt, &r.Version, &r.CreatedAt, &r.UpdatedAt}, extra...)...)
	return r, err
}

// CreateRoom inserts an open room with a join code from newCode. A code that
// a room which isn't archived holds already is drawn again, up to codeTries
// times.
func (db *DB) CreateRoom(ctx context.Context, nr NewRoom, newCode func() string) (Room, error) {
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	for range codeTries {
		r, err := scanRoom(db.pool.QueryRow(ctx, `INSERT INTO rooms (owner_id, title, code)
			VALUES ($1, $2, $3) RETURNING `+roomColumns,
			nr.OwnerID, nr.Title, newCode()))
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" && pgErr.ConstraintName == "rooms_code_not_archived" {
			continue
		}
		if err != nil {
			return Room{}, fmt.Errorf("create room: %w", err)
		}
		return r, nil
	}
	return Room{}, fmt.Errorf("create room: no free join code after %d tries", codeTries)
}

// RoomByID finds a room. An unknown or malformed ID is ErrNotFound.
func (db *DB) RoomByID(ctx context.Context, id string) (Room, error) {
	if !canonicalUUID.MatchString(id) {
		return Room{}, ErrNotFound
	}
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	r, err := scanRoom(db.pool.QueryRow(ctx, "SELECT "+roomColumns+" FROM rooms WHERE id = $1", id))
	return r, notFound("room by id", err)
}

// ListRooms returns the rooms of ownerID, or every room for "", newest first,
// with their owners' names.
func (db *DB) ListRooms(ctx context.Context, ownerID string) ([]RoomListing, error) {
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	rows, err := db.pool.Query(ctx, `SELECT `+roomColumnsAs("r")+`, u.display_name
		FROM rooms r JOIN users u ON u.id = r.owner_id
		WHERE $1 = '' OR r.owner_id = nullif($1, '')::uuid
		ORDER BY r.created_at DESC, r.id`, ownerID)
	if err != nil {
		return nil, fmt.Errorf("list rooms: %w", err)
	}
	out, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (RoomListing, error) {
		var l RoomListing
		var err error
		l.Room, err = scanRoom(row, &l.OwnerName)
		return l, err
	})
	if err != nil {
		return nil, fmt.Errorf("list rooms: %w", err)
	}
	return out, nil
}

// UpdateRoom saves the title of an open room, and moves version. A closed room gives ErrClosed and an archived one
// ErrArchived (D-074).
func (db *DB) UpdateRoom(ctx context.Context, id, title string) (Room, error) {
	if !canonicalUUID.MatchString(id) {
		return Room{}, ErrNotFound
	}
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	r, err := scanRoom(db.pool.QueryRow(ctx, `UPDATE rooms SET title = $2,
		version = version + 1, updated_at = now()
		WHERE id = $1 AND status = 'open' RETURNING `+roomColumns, id, title))
	if errors.Is(err, pgx.ErrNoRows) {
		if err := db.whyNotChanged(ctx, id); err != nil {
			return Room{}, err
		}
		return Room{}, ErrClosed // it exists, isn't archived, and wasn't open
	}
	return r, notFound("update room", err)
}

// CloseRoom closes an open room, and its open poll with the poll's results,
// in one transaction (D-076). It reports whether anything changed, and
// returns the poll it closed, or nil: closing a closed room changes nothing.
// An archived room gives ErrArchived.
func (db *DB) CloseRoom(ctx context.Context, id string) (Room, bool, *ClosedPoll, error) {
	if !canonicalUUID.MatchString(id) {
		return Room{}, false, nil, ErrNotFound
	}
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	tx, err := db.beginReadCommitted(ctx)
	if err != nil {
		return Room{}, false, nil, fmt.Errorf("close room: %w", err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	r, err := scanRoom(tx.QueryRow(ctx, `UPDATE rooms SET status = 'closed', closed_at = now(),
		version = version + 1, updated_at = now()
		WHERE id = $1 AND status = 'open' RETURNING `+roomColumns, id))
	if errors.Is(err, pgx.ErrNoRows) {
		_ = tx.Rollback(ctx)
		if err := db.whyNotChanged(ctx, id); err != nil {
			return Room{}, false, nil, err
		}
		r, err := db.RoomByID(ctx, id)
		return r, false, nil, err
	}
	if err != nil {
		return Room{}, false, nil, fmt.Errorf("close room: %w", err)
	}
	closed, err := closeRoomPoll(ctx, tx, id)
	if err != nil {
		return Room{}, false, nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return Room{}, false, nil, fmt.Errorf("close room: %w", err)
	}
	return r, true, closed, nil
}

// whyNotChanged tells an archived room (ErrArchived) from a missing one
// (ErrNotFound); nil means the room exists and isn't archived.
func (db *DB) whyNotChanged(ctx context.Context, id string) error {
	r, err := db.RoomByID(ctx, id)
	switch {
	case err != nil:
		return err
	case r.Status == RoomArchived:
		return ErrArchived
	}
	return nil
}

// ArchiveRoom archives the room, which frees its code and makes it read
// only, and writes room.archive with the actor, in one transaction. An open
// room's open poll closes in it too, with its results (D-076). It reports
// whether the room was open, so the caller can announce that it closed,
// whether anything changed, and the poll it closed, or nil.
func (db *DB) ArchiveRoom(ctx context.Context, id, actorID string) (r Room, wasOpen, changed bool, closed *ClosedPoll, err error) {
	if !canonicalUUID.MatchString(id) {
		return Room{}, false, false, nil, ErrNotFound
	}
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	tx, err := db.beginReadCommitted(ctx)
	if err != nil {
		return Room{}, false, false, nil, fmt.Errorf("archive room: %w", err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()

	// FOR NO KEY UPDATE, like every poll write (D-076): FOR UPDATE would wait
	// for participant inserts, whose foreign key holds the room FOR KEY SHARE.
	before, err := scanRoom(tx.QueryRow(ctx, "SELECT "+roomColumns+" FROM rooms WHERE id = $1 FOR NO KEY UPDATE", id))
	if err := notFound("archive room", err); err != nil {
		return Room{}, false, false, nil, err
	}
	if before.Status == RoomArchived {
		return before, false, false, nil, nil
	}
	r, err = scanRoom(tx.QueryRow(ctx, `UPDATE rooms SET status = 'archived', closed_at = coalesce(closed_at, now()),
		version = version + 1, updated_at = now() WHERE id = $1 RETURNING `+roomColumns, id))
	if err != nil {
		return Room{}, false, false, nil, fmt.Errorf("archive room: %w", err)
	}
	if before.Status == RoomOpen {
		if closed, err = closeRoomPoll(ctx, tx, id); err != nil {
			return Room{}, false, false, nil, err
		}
	}
	if err := insertAudit(ctx, tx, AuditEvent{ActorID: actorID, Action: "room.archive", Target: "room:" + r.ID}); err != nil {
		return Room{}, false, false, nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return Room{}, false, false, nil, fmt.Errorf("archive room: %w", err)
	}
	return r, before.Status == RoomOpen, true, closed, nil
}
