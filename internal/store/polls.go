package store

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

var (
	// ErrNotDraft means the poll isn't a draft, so it can't be edited.
	ErrNotDraft = errors.New("store: the poll is not a draft")
	// ErrNotOpen means the poll is a draft, so there's nothing to close.
	ErrNotOpen = errors.New("store: the poll is not open")
	// ErrPollClosed means the poll is closed, which is final (D-076).
	ErrPollClosed = errors.New("store: the poll is closed")
	// ErrOtherOpen means another poll in the room is open, and the caller
	// didn't confirm closing it (D-076).
	ErrOtherOpen = errors.New("store: another poll in the room is open")
)

// Poll states (spec section 2): draft, then open, then closed, which is final.
const (
	PollDraft  = "draft"
	PollOpen   = "open"
	PollClosed = "closed"
)

// Poll is a poll with its options, in order. Its room never changes.
type Poll struct {
	ID, RoomID, Question string
	Kind                 string // "single" or "multi"
	MaxChoices           int
	Status               string
	Visibility           string // results_visibility: "live", "after_close" or "hidden"
	Position             int
	OpenedAt, ClosedAt   *time.Time
	Version              int64 // up by one on every change; events carry it
	CreatedAt, UpdatedAt time.Time
	Options              []Option
}

// Option is one answer of a poll.
type Option struct {
	ID, Label string
	Position  int
}

// PollContent is what a lecturer writes: polls.ParseDraft has checked it.
type PollContent struct {
	Question   string
	Kind       string
	MaxChoices int
	Visibility string
	Options    []string
}

// Tally is a poll's counts: ballots per option ID, every option included,
// and the number of voters.
type Tally struct {
	Counts map[string]int64
	Voters int64
}

// ClosedPoll is a poll that a write just closed, with the exact counts it
// wrote to poll_results.
type ClosedPoll struct {
	Poll  Poll
	Tally Tally
}

// querier is a pool or a transaction.
type querier interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

const pollColumns = "id, room_id, question, kind, max_choices, status, results_visibility, position, opened_at, closed_at, " +
	"version, created_at, updated_at"

func scanPoll(row pgx.Row) (Poll, error) {
	var p Poll
	err := row.Scan(&p.ID, &p.RoomID, &p.Question, &p.Kind, &p.MaxChoices, &p.Status, &p.Visibility, &p.Position,
		&p.OpenedAt, &p.ClosedAt, &p.Version, &p.CreatedAt, &p.UpdatedAt)
	return p, err
}

// withOptions loads the options of every poll in ps.
func withOptions(ctx context.Context, q querier, ps []Poll) error {
	if len(ps) == 0 {
		return nil
	}
	ids := make([]string, len(ps))
	at := map[string]int{}
	for i, p := range ps {
		ids[i], at[p.ID] = p.ID, i
		ps[i].Options = nil
	}
	rows, err := q.Query(ctx, `SELECT poll_id, id, label, position FROM poll_options
		WHERE poll_id = ANY($1::uuid[]) ORDER BY poll_id, position, id`, ids)
	if err != nil {
		return fmt.Errorf("poll options: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var pollID string
		var o Option
		if err := rows.Scan(&pollID, &o.ID, &o.Label, &o.Position); err != nil {
			return fmt.Errorf("poll options: %w", err)
		}
		ps[at[pollID]].Options = append(ps[at[pollID]].Options, o)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("poll options: %w", err)
	}
	return nil
}

func withOptionsOne(ctx context.Context, q querier, p Poll) (Poll, error) {
	ps := []Poll{p}
	err := withOptions(ctx, q, ps)
	return ps[0], err
}

// PollByID finds a poll with its options. An unknown or malformed ID is
// ErrNotFound.
func (db *DB) PollByID(ctx context.Context, id string) (Poll, error) {
	if !canonicalUUID.MatchString(id) {
		return Poll{}, ErrNotFound
	}
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	p, err := scanPoll(db.pool.QueryRow(ctx, "SELECT "+pollColumns+" FROM polls WHERE id = $1", id))
	if err := notFound("poll by id", err); err != nil {
		return Poll{}, err
	}
	return withOptionsOne(ctx, db.pool, p)
}

// ListPolls returns a room's polls in order, with their options.
func (db *DB) ListPolls(ctx context.Context, roomID string) ([]Poll, error) {
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	rows, err := db.pool.Query(ctx, "SELECT "+pollColumns+" FROM polls WHERE room_id = $1 ORDER BY position, created_at, id", roomID)
	if err != nil {
		return nil, fmt.Errorf("list polls: %w", err)
	}
	ps, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (Poll, error) { return scanPoll(row) })
	if err != nil {
		return nil, fmt.Errorf("list polls: %w", err)
	}
	return ps, withOptions(ctx, db.pool, ps)
}

// lockRoom takes the room's row lock, which every poll write takes first, so
// opens, positions and the room's own close happen one at a time (D-076). FOR
// NO KEY UPDATE doesn't block the foreign-key checks of participant inserts,
// as FOR UPDATE would. Only an open room's polls change: a closed room gives
// ErrClosed, an archived one ErrArchived.
func lockRoom(ctx context.Context, tx pgx.Tx, roomID string) error {
	var status string
	err := tx.QueryRow(ctx, "SELECT status FROM rooms WHERE id = $1 FOR NO KEY UPDATE", roomID).Scan(&status)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return ErrNotFound
	case err != nil:
		return fmt.Errorf("lock room: %w", err)
	case status == RoomArchived:
		return ErrArchived
	case status != RoomOpen:
		return ErrClosed
	}
	return nil
}

// beginReadCommitted starts a transaction that may close a poll. It asks for
// READ COMMITTED whatever the database's default: closeOpen's counts must
// see the ballots that committed while its UPDATE waited for them, and under
// REPEATABLE READ the transaction's snapshot would predate them (D-078).
func (db *DB) beginReadCommitted(ctx context.Context) (pgx.Tx, error) {
	return db.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
}

// inRoom runs fn in a transaction that holds the room's lock, and marks
// the room active.
func (db *DB) inRoom(ctx context.Context, op, roomID string, fn func(ctx context.Context, tx pgx.Tx) error) error {
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	tx, err := db.beginReadCommitted(ctx)
	if err != nil {
		return fmt.Errorf("%s: %w", op, err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	if err := lockRoom(ctx, tx, roomID); err != nil {
		return err
	}
	if err := fn(ctx, tx); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("%s: %w", op, err)
	}
	return nil
}

// onPoll runs fn in a transaction that holds the poll's room lock, then the
// poll's own row lock: the order every poll write follows.
func (db *DB) onPoll(ctx context.Context, op, pollID string, fn func(ctx context.Context, tx pgx.Tx, p Poll) error) error {
	if !canonicalUUID.MatchString(pollID) {
		return ErrNotFound
	}
	var roomID string
	qctx, cancel := context.WithTimeout(ctx, queryTimeout)
	err := db.pool.QueryRow(qctx, "SELECT room_id FROM polls WHERE id = $1", pollID).Scan(&roomID)
	cancel()
	if err := notFound(op, err); err != nil {
		return err
	}
	return db.inRoom(ctx, op, roomID, func(ctx context.Context, tx pgx.Tx) error {
		p, err := scanPoll(tx.QueryRow(ctx, "SELECT "+pollColumns+" FROM polls WHERE id = $1 FOR NO KEY UPDATE", pollID))
		if err != nil {
			return fmt.Errorf("%s: %w", op, err)
		}
		return fn(ctx, tx, p)
	})
}

func insertOptions(ctx context.Context, tx pgx.Tx, pollID string, labels []string) error {
	_, err := tx.Exec(ctx, `INSERT INTO poll_options (poll_id, label, position)
		SELECT $1, l, n FROM unnest($2::text[]) WITH ORDINALITY AS t(l, n)`, pollID, labels)
	if err != nil {
		return fmt.Errorf("insert options: %w", err)
	}
	return nil
}

// CreatePoll adds a draft at the end of an open room's polls.
func (db *DB) CreatePoll(ctx context.Context, roomID string, c PollContent) (Poll, error) {
	if !canonicalUUID.MatchString(roomID) {
		return Poll{}, ErrNotFound
	}
	var p Poll
	err := db.inRoom(ctx, "create poll", roomID, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		p, err = scanPoll(tx.QueryRow(ctx, `INSERT INTO polls (room_id, question, kind, max_choices, results_visibility, position)
			VALUES ($1, $2, $3, $4, $5, (SELECT coalesce(max(position), 0) + 1 FROM polls WHERE room_id = $1))
			RETURNING `+pollColumns, roomID, c.Question, c.Kind, c.MaxChoices, c.Visibility))
		if err != nil {
			return fmt.Errorf("create poll: %w", err)
		}
		if err := insertOptions(ctx, tx, p.ID, c.Options); err != nil {
			return err
		}
		p, err = withOptionsOne(ctx, tx, p)
		return err
	})
	return p, err
}

// UpdateDraft saves a draft and replaces its options; a draft has no
// ballots. Any other state gives ErrNotDraft.
func (db *DB) UpdateDraft(ctx context.Context, id string, c PollContent) (Poll, error) {
	var p Poll
	err := db.onPoll(ctx, "update draft", id, func(ctx context.Context, tx pgx.Tx, cur Poll) error {
		if cur.Status != PollDraft {
			return ErrNotDraft
		}
		var err error
		p, err = scanPoll(tx.QueryRow(ctx, `UPDATE polls SET question = $2, kind = $3, max_choices = $4, results_visibility = $5,
			version = version + 1, updated_at = now() WHERE id = $1 RETURNING `+pollColumns,
			id, c.Question, c.Kind, c.MaxChoices, c.Visibility))
		if err != nil {
			return fmt.Errorf("update draft: %w", err)
		}
		if _, err := tx.Exec(ctx, "DELETE FROM poll_options WHERE poll_id = $1", id); err != nil {
			return fmt.Errorf("update draft: %w", err)
		}
		if err := insertOptions(ctx, tx, id, c.Options); err != nil {
			return err
		}
		p, err = withOptionsOne(ctx, tx, p)
		return err
	})
	return p, err
}

// OpenPoll opens a draft. If another poll in the room is open, closeOther
// must be set, and that poll closes in the same transaction, with its
// results (D-076); otherwise the result is ErrOtherOpen. Opening an open poll
// changes nothing; a closed poll gives ErrPollClosed.
func (db *DB) OpenPoll(ctx context.Context, id string, closeOther bool) (Poll, *ClosedPoll, bool, error) {
	var (
		p       Poll
		closed  *ClosedPoll
		changed bool
	)
	err := db.onPoll(ctx, "open poll", id, func(ctx context.Context, tx pgx.Tx, cur Poll) error {
		switch cur.Status {
		case PollOpen:
			var err error
			p, err = withOptionsOne(ctx, tx, cur)
			return err
		case PollClosed:
			return ErrPollClosed
		}
		var other string
		err := tx.QueryRow(ctx, "SELECT id FROM polls WHERE room_id = $1 AND status = 'open'", cur.RoomID).Scan(&other)
		switch {
		case errors.Is(err, pgx.ErrNoRows):
		case err != nil:
			return fmt.Errorf("open poll: %w", err)
		case !closeOther:
			return ErrOtherOpen
		default:
			c, _, err := closeOpen(ctx, tx, other)
			if err != nil {
				return err
			}
			closed = &c
		}
		p, err = scanPoll(tx.QueryRow(ctx, `UPDATE polls SET status = 'open', opened_at = now(), version = version + 1,
			updated_at = now() WHERE id = $1 RETURNING `+pollColumns, id))
		if err != nil {
			return fmt.Errorf("open poll: %w", err)
		}
		changed = true
		p, err = withOptionsOne(ctx, tx, p)
		return err
	})
	if err != nil {
		return Poll{}, nil, false, err
	}
	return p, closed, changed, nil
}

// ClosePoll closes an open poll and writes its exact counts to
// poll_results. Closing a closed poll changes nothing; a draft gives
// ErrNotOpen.
func (db *DB) ClosePoll(ctx context.Context, id string) (ClosedPoll, bool, error) {
	var (
		c       ClosedPoll
		changed bool
	)
	err := db.onPoll(ctx, "close poll", id, func(ctx context.Context, tx pgx.Tx, cur Poll) error {
		switch cur.Status {
		case PollDraft:
			return ErrNotOpen
		case PollClosed:
			var err error
			c.Poll, err = withOptionsOne(ctx, tx, cur)
			return err
		}
		var err error
		c, changed, err = closeOpen(ctx, tx, id)
		return err
	})
	if err != nil {
		return ClosedPoll{}, false, err
	}
	return c, changed, nil
}

// closeOpen closes the poll if it's open and writes poll_results, inside
// the caller's transaction, which holds the room's lock. The UPDATE waits
// for every ballot in flight, which holds the poll's row with FOR SHARE
// (S2b), and the counts that follow are a later statement, so they include
// those ballots under READ COMMITTED, which beginReadCommitted asks for; a
// ballot after it sees the poll closed. So poll_results is exact (D-078).
func closeOpen(ctx context.Context, tx pgx.Tx, id string) (ClosedPoll, bool, error) {
	p, err := scanPoll(tx.QueryRow(ctx, `UPDATE polls SET status = 'closed', closed_at = now(), version = version + 1,
		updated_at = now() WHERE id = $1 AND status = 'open' RETURNING `+pollColumns, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return ClosedPoll{}, false, nil
	}
	if err != nil {
		return ClosedPoll{}, false, fmt.Errorf("close poll: %w", err)
	}
	t, err := countBallots(ctx, tx, id)
	if err != nil {
		return ClosedPoll{}, false, err
	}
	if _, err := tx.Exec(ctx, "INSERT INTO poll_results (poll_id, counts, voters) VALUES ($1, $2, $3)", id, t.Counts, t.Voters); err != nil {
		return ClosedPoll{}, false, fmt.Errorf("close poll: %w", err)
	}
	if p, err = withOptionsOne(ctx, tx, p); err != nil {
		return ClosedPoll{}, false, err
	}
	return ClosedPoll{Poll: p, Tally: t}, true, nil
}

// closeRoomPoll closes the room's open poll, if it has one, inside a room
// close or archive (D-076).
func closeRoomPoll(ctx context.Context, tx pgx.Tx, roomID string) (*ClosedPoll, error) {
	var id string
	err := tx.QueryRow(ctx, "SELECT id FROM polls WHERE room_id = $1 AND status = 'open'", roomID).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("close the room's poll: %w", err)
	}
	c, _, err := closeOpen(ctx, tx, id)
	if err != nil {
		return nil, err
	}
	return &c, nil
}

// countBallots counts a poll's ballots per option, every option included, in
// one statement, so the counts and the voters agree.
func countBallots(ctx context.Context, q querier, pollID string) (Tally, error) {
	rows, err := q.Query(ctx, `SELECT o.id, count(c.option_id), (SELECT count(*) FROM ballots WHERE poll_id = $1)
		FROM poll_options o LEFT JOIN ballot_choices c ON c.poll_id = o.poll_id AND c.option_id = o.id
		WHERE o.poll_id = $1 GROUP BY o.id`, pollID)
	if err != nil {
		return Tally{}, fmt.Errorf("count ballots: %w", err)
	}
	defer rows.Close()
	t := Tally{Counts: map[string]int64{}}
	for rows.Next() {
		var option string
		var n int64
		if err := rows.Scan(&option, &n, &t.Voters); err != nil {
			return Tally{}, fmt.Errorf("count ballots: %w", err)
		}
		t.Counts[option] = n
	}
	if err := rows.Err(); err != nil {
		return Tally{}, fmt.Errorf("count ballots: %w", err)
	}
	return t, nil
}

// CountBallots counts a poll's ballots from Postgres: the fallback when the
// live counts in Valkey are missing (D-078).
func (db *DB) CountBallots(ctx context.Context, pollID string) (Tally, error) {
	if !canonicalUUID.MatchString(pollID) {
		return Tally{}, ErrNotFound
	}
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	return countBallots(ctx, db.pool, pollID)
}

// PollResults returns the poll_results of a room's closed polls, by poll ID.
func (db *DB) PollResults(ctx context.Context, roomID string) (map[string]Tally, error) {
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	rows, err := db.pool.Query(ctx, `SELECT r.poll_id, r.counts, r.voters FROM poll_results r
		JOIN polls p ON p.id = r.poll_id WHERE p.room_id = $1`, roomID)
	if err != nil {
		return nil, fmt.Errorf("poll results: %w", err)
	}
	defer rows.Close()
	out := map[string]Tally{}
	for rows.Next() {
		var id string
		t := Tally{Counts: map[string]int64{}}
		if err := rows.Scan(&id, &t.Counts, &t.Voters); err != nil {
			return nil, fmt.Errorf("poll results: %w", err)
		}
		out[id] = t
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("poll results: %w", err)
	}
	return out, nil
}

// DuplicatePoll copies a poll, in any state, into a new draft at the end.
func (db *DB) DuplicatePoll(ctx context.Context, id string) (Poll, error) {
	var p Poll
	err := db.onPoll(ctx, "duplicate poll", id, func(ctx context.Context, tx pgx.Tx, cur Poll) error {
		var err error
		p, err = scanPoll(tx.QueryRow(ctx, `INSERT INTO polls (room_id, question, kind, max_choices, results_visibility, position)
			SELECT room_id, question, kind, max_choices, results_visibility,
				(SELECT coalesce(max(position), 0) + 1 FROM polls WHERE room_id = $2)
			FROM polls WHERE id = $1 RETURNING `+pollColumns, id, cur.RoomID))
		if err != nil {
			return fmt.Errorf("duplicate poll: %w", err)
		}
		if _, err := tx.Exec(ctx, `INSERT INTO poll_options (poll_id, label, position)
			SELECT $2, label, position FROM poll_options WHERE poll_id = $1`, id, p.ID); err != nil {
			return fmt.Errorf("duplicate poll: %w", err)
		}
		p, err = withOptionsOne(ctx, tx, p)
		return err
	})
	return p, err
}

// MovePoll swaps a poll with the one before it (up) or after it, and returns
// the two polls in their new order. At either end it returns nothing.
func (db *DB) MovePoll(ctx context.Context, id string, up bool) ([]Poll, error) {
	var moved []Poll
	err := db.onPoll(ctx, "move poll", id, func(ctx context.Context, tx pgx.Tx, cur Poll) error {
		neighbour := "SELECT id, position FROM polls WHERE room_id = $1 AND position > $2 ORDER BY position, id LIMIT 1 FOR NO KEY UPDATE"
		if up {
			neighbour = "SELECT id, position FROM polls WHERE room_id = $1 AND position < $2 ORDER BY position DESC, id DESC LIMIT 1 FOR NO KEY UPDATE"
		}
		var otherID string
		var otherPos int
		err := tx.QueryRow(ctx, neighbour, cur.RoomID, cur.Position).Scan(&otherID, &otherPos)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("move poll: %w", err)
		}
		rows, err := tx.Query(ctx, `UPDATE polls SET position = CASE WHEN id = $1 THEN $3::integer ELSE $4::integer END,
			version = version + 1, updated_at = now() WHERE id IN ($1, $2) RETURNING `+pollColumns,
			id, otherID, otherPos, cur.Position)
		if err != nil {
			return fmt.Errorf("move poll: %w", err)
		}
		if moved, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (Poll, error) { return scanPoll(row) }); err != nil {
			return fmt.Errorf("move poll: %w", err)
		}
		slices.SortFunc(moved, func(a, b Poll) int { return a.Position - b.Position })
		return withOptions(ctx, tx, moved)
	})
	return moved, err
}
