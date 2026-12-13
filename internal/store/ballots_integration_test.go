//go:build integration

package store_test

import (
	"context"
	"errors"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/bjaksic84/glas/internal/store"
)

func openPoll(t *testing.T, db *store.DB, p store.Poll) store.Poll {
	t.Helper()
	opened, _, _, err := db.OpenPoll(ctx(t), p.ID, false)
	if err != nil {
		t.Fatalf("OpenPoll: %v", err)
	}
	return opened
}

func addMulti(t *testing.T, db *store.DB, roomID string, maxChoices int, options ...string) store.Poll {
	t.Helper()
	p, err := db.CreatePoll(ctx(t), roomID, store.PollContent{Question: "Which units?", Kind: "multi", MaxChoices: maxChoices,
		Visibility: "live", Options: options})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func tally(t *testing.T, db *store.DB, pollID string) store.Tally {
	t.Helper()
	got, err := db.CountBallots(ctx(t), pollID)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

// Plan S2b, checks 5 and 6 at the store (decision 9 with 1b, D-086): a ballot
// counts once; a second, with any choices and in any state of the poll, is
// already_voted and changes nothing; the poll must be open and in the room;
// the choices must be this poll's, at least one and at most its maximum.
func TestCastBallot(t *testing.T) {
	t.Parallel()
	db := migrated(t)
	ana := addUser(t, db, "ana@example.org", store.RoleLecturer)
	r := addRoom(t, db, ana, "Physics 101", "ABCDEF")
	other := addRoom(t, db, ana, "Physics 102", "ABCDEG")
	single := openPoll(t, db, addPoll(t, db, r.ID, "Which law?", "Newton", "Hooke"))
	elsewhere := openPoll(t, db, addPoll(t, db, other.ID, "Elsewhere?", "Yes", "No"))
	ann, bo := addParticipant(t, db, r.ID), addParticipant(t, db, r.ID)
	newton, hooke := single.Options[0].ID, single.Options[1].ID

	counted, err := db.CastBallot(ctx(t), r.ID, single.ID, ann.ID, []string{newton})
	if err != nil || !counted {
		t.Fatalf("CastBallot() = %v, %v; want counted", counted, err)
	}
	for _, choices := range [][]string{{newton}, {hooke}, {}, {newton, hooke}} {
		if counted, err := db.CastBallot(ctx(t), r.ID, single.ID, ann.ID, choices); err != nil || counted {
			t.Errorf("a second ballot with %v = %v, %v; want already voted (false, nil)", choices, counted, err)
		}
	}
	if got := tally(t, db, single.ID); got.Voters != 1 || got.Counts[newton] != 1 || got.Counts[hooke] != 0 {
		t.Errorf("after one ballot and four repeats: %+v", got)
	}
	if mine, err := db.MyBallot(ctx(t), single.ID, ann.ID); err != nil || !reflect.DeepEqual(mine, []string{newton}) {
		t.Errorf("MyBallot() = %v, %v; want [Newton's ID]", mine, err)
	}
	if mine, err := db.MyBallot(ctx(t), single.ID, bo.ID); err != nil || mine != nil {
		t.Errorf("MyBallot(before voting) = %v, %v; want nil", mine, err)
	}

	refused := []struct {
		name            string
		room, poll, who string
		choices         []string
		want            error
	}{
		{"no choice", r.ID, single.ID, bo.ID, nil, store.ErrInvalidChoices},
		{"two in a single-choice poll", r.ID, single.ID, bo.ID, []string{newton, hooke}, store.ErrInvalidChoices},
		{"another poll's option", r.ID, single.ID, bo.ID, []string{elsewhere.Options[0].ID}, store.ErrInvalidChoices},
		{"not an option ID", r.ID, single.ID, bo.ID, []string{"Newton"}, store.ErrInvalidChoices},
		{"another room's poll", r.ID, elsewhere.ID, bo.ID, []string{elsewhere.Options[0].ID}, store.ErrNotFound},
		{"an unknown poll", r.ID, "00000000-0000-4000-8000-000000000000", bo.ID, []string{newton}, store.ErrNotFound},
		{"a malformed poll ID", r.ID, "x", bo.ID, []string{newton}, store.ErrNotFound},
		{"a participant of no room", r.ID, single.ID, "00000000-0000-4000-8000-000000000000", []string{newton}, store.ErrNotJoined},
		{"another room's participant", r.ID, single.ID, addParticipant(t, db, other.ID).ID, []string{newton}, store.ErrNotJoined},
	}
	for _, tt := range refused {
		if counted, err := db.CastBallot(ctx(t), tt.room, tt.poll, tt.who, tt.choices); !errors.Is(err, tt.want) || counted {
			t.Errorf("%s: CastBallot() = %v, %v; want %v", tt.name, counted, err, tt.want)
		}
	}
	if got := tally(t, db, single.ID); got.Voters != 1 {
		t.Errorf("refused ballots were counted: %+v", got)
	}

	// A closed poll: refused for a participant without a ballot, and
	// already_voted for one with a ballot, so a retry after a close is safe
	// (1b).
	if _, _, err := db.ClosePoll(ctx(t), single.ID); err != nil {
		t.Fatal(err)
	}
	if counted, err := db.CastBallot(ctx(t), r.ID, single.ID, bo.ID, []string{newton}); !errors.Is(err, store.ErrPollClosed) || counted {
		t.Errorf("a closed poll, no ballot yet: %v, %v; want ErrPollClosed", counted, err)
	}
	if counted, err := db.CastBallot(ctx(t), r.ID, single.ID, ann.ID, []string{newton}); err != nil || counted {
		t.Errorf("a retry after the close: %v, %v; want already voted (false, nil)", counted, err)
	}

	// Multi-choice: up to the maximum, with a repeated option counted once.
	multi := addMulti(t, db, r.ID, 2, "Joule", "Watt", "Volt")
	joule, watt, volt := multi.Options[0].ID, multi.Options[1].ID, multi.Options[2].ID
	if _, err := db.CastBallot(ctx(t), r.ID, multi.ID, bo.ID, []string{joule}); !errors.Is(err, store.ErrNotOpen) {
		t.Errorf("a draft poll: %v, want ErrNotOpen", err)
	}
	openPoll(t, db, multi)
	if _, err := db.CastBallot(ctx(t), r.ID, multi.ID, bo.ID, []string{joule, watt, volt}); !errors.Is(err, store.ErrInvalidChoices) {
		t.Errorf("three in a poll of at most two: %v, want ErrInvalidChoices", err)
	}
	if counted, err := db.CastBallot(ctx(t), r.ID, multi.ID, bo.ID, []string{volt, joule, joule}); err != nil || !counted {
		t.Fatalf("two choices, one repeated: %v, %v; want counted", counted, err)
	}
	if got := tally(t, db, multi.ID); got.Voters != 1 || got.Counts[joule] != 1 || got.Counts[volt] != 1 || got.Counts[watt] != 0 {
		t.Errorf("multi-choice tally %+v", got)
	}
	if mine, _ := db.MyBallot(ctx(t), multi.ID, bo.ID); !reflect.DeepEqual(mine, []string{joule, volt}) {
		t.Errorf("MyBallot() = %v, want Joule and Volt, in the options' order", mine)
	}

	// A purged participant (S5 deletes the row) can't vote with its old ID.
	if _, err := db.Pool().Exec(ctx(t), "DELETE FROM participants WHERE id = $1", ann.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.CastBallot(ctx(t), r.ID, multi.ID, ann.ID, []string{joule}); !errors.Is(err, store.ErrNotJoined) {
		t.Errorf("a purged participant: %v, want ErrNotJoined", err)
	}
}

// Plan S2b, check 6: a participant's concurrent ballots, as a script's
// retries can be, count once; the rest are already_voted.
func TestConcurrentDuplicateBallots(t *testing.T) {
	t.Parallel()
	db := migrated(t)
	ana := addUser(t, db, "ana@example.org", store.RoleLecturer)
	r := addRoom(t, db, ana, "Physics 101", "ABCDEF")
	p := openPoll(t, db, addPoll(t, db, r.ID, "Which law?", "Newton", "Hooke"))
	who := addParticipant(t, db, r.ID)
	var (
		wg               sync.WaitGroup
		mu               sync.Mutex
		counted, already int
		errs             []error
	)
	for i := range 10 {
		wg.Go(func() {
			c, err := db.CastBallot(ctx(t), r.ID, p.ID, who.ID, []string{p.Options[i%2].ID})
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err != nil:
				errs = append(errs, err)
			case c:
				counted++
			default:
				already++
			}
		})
	}
	wg.Wait()
	if counted != 1 || already != 9 || len(errs) != 0 {
		t.Errorf("10 concurrent ballots of one participant: %d counted, %d already voted, errors %v; want 1, 9, none", counted, already, errs)
	}
	if got := tally(t, db, p.ID); got.Voters != 1 {
		t.Errorf("voters = %d, want 1", got.Voters)
	}
}

// Plan S2b, check 9: S2a's TestCloseCountsTheBallotInFlight with the real
// ballot code. The test holds the participant's row, so the ballot stops at
// its foreign-key check while it holds the poll FOR SHARE. The close waits
// for it, and its poll_results count it (D-078).
func TestBallotInFlightIsCounted(t *testing.T) {
	t.Parallel()
	db := migrated(t)
	ana := addUser(t, db, "ana@example.org", store.RoleLecturer)
	r := addRoom(t, db, ana, "Physics 101", "ABCDEF")
	p := openPoll(t, db, addPoll(t, db, r.ID, "Which law?", "Newton", "Hooke"))
	who := addParticipant(t, db, r.ID)

	hold, err := db.Pool().Begin(ctx(t))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = hold.Rollback(context.WithoutCancel(ctx(t))) }()
	if _, err := hold.Exec(ctx(t), "SELECT 1 FROM participants WHERE id = $1 FOR UPDATE", who.ID); err != nil {
		t.Fatal(err)
	}
	type ballot struct {
		counted bool
		err     error
	}
	voted := make(chan ballot, 1)
	go func() {
		c, err := db.CastBallot(ctx(t), r.ID, p.ID, who.ID, []string{p.Options[0].ID})
		voted <- ballot{c, err}
	}()
	waitForLock(t, db, "ballots")
	closed := make(chan error, 1)
	var results store.ClosedPoll
	go func() {
		c, _, err := db.ClosePoll(ctx(t), p.ID)
		results = c
		closed <- err
	}()
	select {
	case err := <-closed:
		t.Fatalf("the close didn't wait for the ballot in flight: %v", err)
	case b := <-voted:
		t.Fatalf("the ballot didn't wait for the held participant: %+v", b)
	case <-time.After(300 * time.Millisecond):
	}
	if err := hold.Rollback(ctx(t)); err != nil {
		t.Fatal(err)
	}
	if b := <-voted; b.err != nil || !b.counted {
		t.Fatalf("the ballot in flight = %+v, want counted", b)
	}
	if err := <-closed; err != nil {
		t.Fatal(err)
	}
	if results.Tally.Voters != 1 || results.Tally.Counts[p.Options[0].ID] != 1 {
		t.Errorf("poll_results = %+v; want the ballot that was in flight", results.Tally)
	}
}

// waitForLock waits until a backend is waiting for a lock while running a
// statement that mentions table, so the test knows the ballot is in flight.
func waitForLock(t *testing.T, db *store.DB, table string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		var n int
		if err := db.Pool().QueryRow(ctx(t), `SELECT count(*) FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event_type = 'Lock' AND query ILIKE '%' || $1 || '%'`, table).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n > 0 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("no statement on %s waited for a lock within 5 s", table)
}

// Plan S2b, check 13 at the store (decision 7): the snapshot's poll is the
// open one, else the one that closed last, else none; a closed poll has its
// poll_results.
func TestCurrentPoll(t *testing.T) {
	t.Parallel()
	db := migrated(t)
	ana := addUser(t, db, "ana@example.org", store.RoleLecturer)
	r := addRoom(t, db, ana, "Physics 101", "ABCDEF")
	current := func() string {
		t.Helper()
		p, err := db.CurrentPoll(ctx(t), r.ID)
		if err != nil {
			t.Fatal(err)
		}
		if p == nil {
			return ""
		}
		if len(p.Options) != 2 {
			t.Errorf("CurrentPoll() has %d options, want 2", len(p.Options))
		}
		return p.Question
	}
	if got := current(); got != "" {
		t.Errorf("no polls: CurrentPoll() = %q", got)
	}
	first := addPoll(t, db, r.ID, "First?", "A", "B")
	second := addPoll(t, db, r.ID, "Second?", "A", "B")
	if got := current(); got != "" {
		t.Errorf("drafts only: CurrentPoll() = %q", got)
	}
	openPoll(t, db, second)
	if got := current(); got != "Second?" {
		t.Errorf("one open: CurrentPoll() = %q", got)
	}
	vote(t, db, pollIn(t, db, second.ID), second.Options[1].ID)
	if _, _, _, err := db.OpenPoll(ctx(t), first.ID, true); err != nil { // closes Second?
		t.Fatal(err)
	}
	if got := current(); got != "First?" {
		t.Errorf("First? open, Second? closed: CurrentPoll() = %q", got)
	}
	if _, _, err := db.ClosePoll(ctx(t), first.ID); err != nil {
		t.Fatal(err)
	}
	if got := current(); got != "First?" {
		t.Errorf("both closed, First? last: CurrentPoll() = %q", got)
	}
	res, ok, err := db.PollResult(ctx(t), second.ID)
	if err != nil || !ok || res.Voters != 1 || res.Counts[second.Options[1].ID] != 1 {
		t.Errorf("PollResult(closed) = %+v, %v, %v", res, ok, err)
	}
	third := addPoll(t, db, r.ID, "Third?", "A", "B")
	openPoll(t, db, third)
	if _, ok, err := db.PollResult(ctx(t), third.ID); ok || err != nil {
		t.Errorf("PollResult(open) = _, %v, %v; want false, nil", ok, err)
	}
}
