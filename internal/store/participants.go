package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// ErrNotJoined means the participant isn't in the room, for example after
// purge-participants deleted it.
var ErrNotJoined = errors.New("store: no such participant in the room")

// Participant is a student in one room, known only by a signed cookie (spec
// section 7). Postgres holds no IP address or user agent for one.
type Participant struct {
	ID, RoomID string
	CreatedAt  time.Time
}

const participantColumns = "id, room_id, created_at"

func scanParticipant(row pgx.Row) (Participant, error) {
	var p Participant
	err := row.Scan(&p.ID, &p.RoomID, &p.CreatedAt)
	return p, err
}

// RoomByCode finds the room that holds a join code: an open or closed one.
// An archived room's code is free (D-071), so it isn't found.
func (db *DB) RoomByCode(ctx context.Context, code string) (Room, error) {
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	r, err := scanRoom(db.pool.QueryRow(ctx, "SELECT "+roomColumns+" FROM rooms WHERE code = $1 AND status <> 'archived'", code))
	return r, notFound("room by code", err)
}

// CreateParticipant adds a participant to an open room. Any other room gives
// ErrClosed: a closed room issues no new participants (decision 9).
func (db *DB) CreateParticipant(ctx context.Context, roomID string) (Participant, error) {
	if !canonicalUUID.MatchString(roomID) {
		return Participant{}, ErrNotFound
	}
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	p, err := scanParticipant(db.pool.QueryRow(ctx, `INSERT INTO participants (room_id)
		SELECT id FROM rooms WHERE id = $1 AND status = 'open' RETURNING `+participantColumns, roomID))
	if errors.Is(err, pgx.ErrNoRows) {
		return Participant{}, ErrClosed
	}
	if err != nil {
		return Participant{}, fmt.Errorf("create participant: %w", err)
	}
	return p, nil
}

// Participant finds a participant of the room. Another room's participant,
// or an unknown or malformed ID, is ErrNotFound.
func (db *DB) Participant(ctx context.Context, roomID, id string) (Participant, error) {
	if !canonicalUUID.MatchString(roomID) || !canonicalUUID.MatchString(id) {
		return Participant{}, ErrNotFound
	}
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	p, err := scanParticipant(db.pool.QueryRow(ctx, "SELECT "+participantColumns+" FROM participants WHERE id = $1 AND room_id = $2", id, roomID))
	return p, notFound("participant", err)
}

// CountParticipants is how many participants have joined the room, which
// the panel shows beside the voters (spec section 7).
func (db *DB) CountParticipants(ctx context.Context, roomID string) (int64, error) {
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	var n int64
	if err := db.pool.QueryRow(ctx, "SELECT count(*) FROM participants WHERE room_id = $1", roomID).Scan(&n); err != nil {
		return 0, fmt.Errorf("count participants: %w", err)
	}
	return n, nil
}
