package store

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// ErrInvalidChoices means a ballot chose nothing, an option of another poll,
// or more options than the poll allows.
var ErrInvalidChoices = errors.New("store: invalid choices")

// CastBallot records a participant's one ballot in a poll of the room
// (decision 9, D-086). It reports whether the ballot was counted: false with
// a nil error is already_voted, which a second ballot gets whatever its
// choices and whatever the poll's state is now, so a retry after a lost
// response is always safe, even once the poll has closed (spec section 4).
//
// The checks run in this order: a poll that isn't the room's is ErrNotFound;
// an existing ballot is already_voted; a draft is ErrNotOpen and a closed
// poll ErrPollClosed; then the choices (ErrInvalidChoices), with repeats
// dropped. A participant who isn't in the room, for example after a purge,
// is ErrNotJoined, from its foreign key.
//
// The transaction is READ COMMITTED and holds the poll FOR SHARE, so a close
// (an UPDATE of the row) waits for it, and poll_results counts it (D-078).
// It locks nothing else but the foreign keys' FOR KEY SHARE on the poll and
// the participant: never the room, which poll writes lock before the poll.
func (db *DB) CastBallot(ctx context.Context, roomID, pollID, participantID string, optionIDs []string) (bool, error) {
	if !canonicalUUID.MatchString(roomID) || !canonicalUUID.MatchString(pollID) {
		return false, ErrNotFound
	}
	if !canonicalUUID.MatchString(participantID) {
		return false, ErrNotJoined
	}
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	tx, err := db.beginReadCommitted(ctx)
	if err != nil {
		return false, fmt.Errorf("cast ballot: %w", err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()

	var status string
	var maxChoices int
	err = tx.QueryRow(ctx, "SELECT status, max_choices FROM polls WHERE id = $1 AND room_id = $2 FOR SHARE",
		pollID, roomID).Scan(&status, &maxChoices)
	if err := notFound("cast ballot", err); err != nil {
		return false, err
	}
	var voted bool
	if err := tx.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM ballots WHERE poll_id = $1 AND participant_id = $2)",
		pollID, participantID).Scan(&voted); err != nil {
		return false, fmt.Errorf("cast ballot: %w", err)
	}
	switch {
	case voted:
		return false, nil
	case status == PollDraft:
		return false, ErrNotOpen
	case status == PollClosed:
		return false, ErrPollClosed
	}
	choices, err := validChoices(ctx, tx, pollID, maxChoices, optionIDs)
	if err != nil {
		return false, err
	}

	tag, err := tx.Exec(ctx, `INSERT INTO ballots (poll_id, participant_id, room_id) VALUES ($1, $2, $3)
		ON CONFLICT DO NOTHING`, pollID, participantID, roomID)
	var pgErr *pgconn.PgError
	switch {
	case errors.As(err, &pgErr) && pgErr.Code == "23503" && pgErr.ConstraintName == "ballots_participant_id_room_id_fkey":
		return false, ErrNotJoined
	case errors.As(err, &pgErr) && pgErr.Code == "23503":
		return false, ErrNotFound // the poll's foreign key, behind the room check above
	case err != nil:
		return false, fmt.Errorf("cast ballot: %w", err)
	case tag.RowsAffected() == 0:
		return false, nil // a concurrent ballot of the same participant committed first
	}
	if _, err := tx.Exec(ctx, `INSERT INTO ballot_choices (poll_id, participant_id, option_id)
		SELECT $1, $2, unnest($3::uuid[])`, pollID, participantID, choices); err != nil {
		return false, fmt.Errorf("cast ballot: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return false, fmt.Errorf("cast ballot: %w", err)
	}
	return true, nil
}

// validChoices returns the chosen options without repeats, or
// ErrInvalidChoices: none, one that isn't the poll's, or more than
// maxChoices (1 for a single-choice poll, D-076).
func validChoices(ctx context.Context, tx pgx.Tx, pollID string, maxChoices int, optionIDs []string) ([]string, error) {
	rows, err := tx.Query(ctx, "SELECT id FROM poll_options WHERE poll_id = $1", pollID)
	if err != nil {
		return nil, fmt.Errorf("cast ballot: %w", err)
	}
	options, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("cast ballot: %w", err)
	}
	var choices []string
	for _, id := range optionIDs {
		if !slices.Contains(options, id) {
			return nil, ErrInvalidChoices
		}
		if !slices.Contains(choices, id) {
			choices = append(choices, id)
		}
	}
	if len(choices) == 0 || len(choices) > maxChoices {
		return nil, ErrInvalidChoices
	}
	return choices, nil
}

// MyBallot returns the options a participant chose in a poll, in the
// options' order, or nil before they vote.
func (db *DB) MyBallot(ctx context.Context, pollID, participantID string) ([]string, error) {
	if !canonicalUUID.MatchString(pollID) || !canonicalUUID.MatchString(participantID) {
		return nil, nil
	}
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	rows, err := db.pool.Query(ctx, `SELECT c.option_id FROM ballot_choices c
		JOIN poll_options o ON o.id = c.option_id
		WHERE c.poll_id = $1 AND c.participant_id = $2 ORDER BY o.position, o.id`, pollID, participantID)
	if err != nil {
		return nil, fmt.Errorf("my ballot: %w", err)
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("my ballot: %w", err)
	}
	if len(ids) == 0 {
		return nil, nil
	}
	return ids, nil
}

// CurrentPoll is the poll a room shows its participants (decision 7): the
// open one, else the one that closed last, else nil.
func (db *DB) CurrentPoll(ctx context.Context, roomID string) (*Poll, error) {
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	p, err := scanPoll(db.pool.QueryRow(ctx, "SELECT "+pollColumns+` FROM polls
		WHERE room_id = $1 AND status IN ('open', 'closed')
		ORDER BY status = 'open' DESC, closed_at DESC NULLS LAST, position DESC LIMIT 1`, roomID))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("current poll: %w", err)
	}
	if p, err = withOptionsOne(ctx, db.pool, p); err != nil {
		return nil, err
	}
	return &p, nil
}

// PollResult returns a closed poll's poll_results, and false for a poll
// without them.
func (db *DB) PollResult(ctx context.Context, pollID string) (Tally, bool, error) {
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	t := Tally{Counts: map[string]int64{}}
	err := db.pool.QueryRow(ctx, "SELECT counts, voters FROM poll_results WHERE poll_id = $1", pollID).Scan(&t.Counts, &t.Voters)
	if errors.Is(err, pgx.ErrNoRows) {
		return Tally{}, false, nil
	}
	if err != nil {
		return Tally{}, false, fmt.Errorf("poll result: %w", err)
	}
	return t, true, nil
}
