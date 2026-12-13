//go:build integration

package store_test

import (
	"context"
	"errors"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/bjaksic84/glas/internal/store"
	"github.com/bjaksic84/glas/internal/testenv"
)

// pgCode is the SQLSTATE of err, "ok" for nil, or the error text.
func pgCode(err error) string {
	var pgErr *pgconn.PgError
	switch {
	case errors.As(err, &pgErr):
		return pgErr.Code
	case err != nil:
		return err.Error()
	}
	return "ok"
}

// Plan S2a, check 1: the rules spec sections 2 and 5 put on the poll,
// participant and ballot tables, written straight in SQL, past the app.
func TestPollSchemaRules(t *testing.T) {
	t.Parallel()
	u := testenv.DatabaseURL(t)
	migrate(t, u)
	pool := open(t, u).Pool()
	exec := func(sql string, args ...any) error {
		_, err := pool.Exec(ctx(t), sql, args...)
		return err
	}
	id := func(sql string, args ...any) string {
		t.Helper()
		var v string
		if err := pool.QueryRow(ctx(t), sql+" RETURNING id", args...).Scan(&v); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
		return v
	}
	const (
		ok        = "ok"
		unique    = "23505"
		foreign   = "23503"
		violation = "23514"
	)
	owner := id("INSERT INTO users (email, password_hash, role, display_name) VALUES ('ana@example.org', 'x', 'lecturer', 'Ana')")
	addRoom := "INSERT INTO rooms (owner_id, title, code) VALUES ($1, 't', $2)"
	room, other := id(addRoom, owner, "ABCDEF"), id(addRoom, owner, "ABCDEG")
	addPoll := "INSERT INTO polls (room_id, question, kind, max_choices, status, results_visibility, position) VALUES ($1, $2, $3, $4, $5, $6, 1)"
	poll := id(addPoll, room, "Which law?", "single", 1, "draft", "live")
	otherPoll := id(addPoll, room, "Which unit?", "multi", 2, "draft", "hidden")
	addOption := "INSERT INTO poll_options (poll_id, label, position) VALUES ($1, $2, 1)"
	option, otherOption := id(addOption, poll, "Newton"), id(addOption, otherPoll, "Joule")
	addParticipant := "INSERT INTO participants (room_id) VALUES ($1)"
	student, outsider := id(addParticipant, room), id(addParticipant, other)
	ballot := "INSERT INTO ballots (poll_id, participant_id, room_id) VALUES ($1, $2, $3)"
	choice := "INSERT INTO ballot_choices (poll_id, participant_id, option_id) VALUES ($1, $2, $3)"

	tests := []struct {
		name string
		err  error
		want string
	}{
		{"question of 200 characters", exec(addPoll, room, strings.Repeat("q", 200), "single", 1, "draft", "live"), ok},
		{"question of 201 characters", exec(addPoll, room, strings.Repeat("q", 201), "single", 1, "draft", "live"), violation},
		{"empty question", exec(addPoll, room, "", "single", 1, "draft", "live"), violation},
		{"kind outside the list", exec(addPoll, room, "q", "ranked", 1, "draft", "live"), violation},
		{"no choices", exec(addPoll, room, "q", "multi", 0, "draft", "live"), violation},
		{"11 choices", exec(addPoll, room, "q", "multi", 11, "draft", "live"), violation},
		{"single with 2 choices", exec(addPoll, room, "q", "single", 2, "draft", "live"), violation},
		{"multi with 10 choices", exec(addPoll, room, "q", "multi", 10, "draft", "after_close"), ok},
		{"status outside the list", exec(addPoll, room, "q", "single", 1, "paused", "live"), violation},
		{"visibility outside the list", exec(addPoll, room, "q", "single", 1, "draft", "public"), violation},
		{"an open poll", exec(addPoll, room, "q", "single", 1, "open", "live"), ok},
		{"a second open poll in the room", exec(addPoll, room, "q", "single", 1, "open", "live"), unique},
		{"an open poll in another room", exec(addPoll, other, "q", "single", 1, "open", "live"), ok},
		{"two closed polls", errors.Join(exec(addPoll, room, "q", "single", 1, "closed", "live"),
			exec(addPoll, room, "q", "single", 1, "closed", "live")), ok},
		{"label of 80 characters", exec(addOption, poll, strings.Repeat("l", 80)), ok},
		{"label of 81 characters", exec(addOption, poll, strings.Repeat("l", 81)), violation},
		{"empty label", exec(addOption, poll, ""), violation},
		{"a ballot", exec(ballot, poll, student, room), ok},
		{"a second ballot on the poll", exec(ballot, poll, student, room), unique},
		{"a ballot by a participant of another room", exec(ballot, poll, outsider, other), foreign},
		{"a ballot claiming the participant's room", exec(ballot, poll, outsider, room), foreign},
		{"a choice", exec(choice, poll, student, option), ok},
		{"the same choice twice", exec(choice, poll, student, option), unique},
		{"an option of another poll", exec(choice, poll, student, otherOption), foreign},
		{"a choice without a ballot", exec(choice, otherPoll, student, otherOption), foreign},
		{"negative voters", exec("INSERT INTO poll_results (poll_id, counts, voters) VALUES ($1, '{}', -1)", poll), violation},
		{"results", exec("INSERT INTO poll_results (poll_id, counts, voters) VALUES ($1, '{}', 1)", poll), ok},
	}
	for _, tt := range tests {
		if got := pgCode(tt.err); got != tt.want {
			t.Errorf("%s: got %s, want %s", tt.name, got, tt.want)
		}
	}

	// purge-participants (S5) deletes participants; their ballots go with
	// them, and the results stay (spec section 5).
	if err := exec("DELETE FROM participants WHERE id = $1", student); err != nil {
		t.Fatalf("delete a participant who voted: %v", err)
	}
	var ballots, choices, results int
	if err := pool.QueryRow(ctx(t), `SELECT (SELECT count(*) FROM ballots), (SELECT count(*) FROM ballot_choices),
		(SELECT count(*) FROM poll_results)`).Scan(&ballots, &choices, &results); err != nil {
		t.Fatal(err)
	}
	if ballots != 0 || choices != 0 || results != 1 {
		t.Errorf("after the purge: %d ballots, %d choices, %d results; want 0, 0, 1", ballots, choices, results)
	}
}

func addPoll(t *testing.T, db *store.DB, roomID, question string, options ...string) store.Poll {
	t.Helper()
	p, err := db.CreatePoll(ctx(t), roomID, store.PollContent{Question: question, Kind: "single", MaxChoices: 1,
		Visibility: "live", Options: options})
	if err != nil {
		t.Fatalf("CreatePoll(%q): %v", question, err)
	}
	return p
}

// vote writes a participant and their ballot straight in SQL, as S2b's
// ballot endpoint will.
func vote(t *testing.T, db *store.DB, p store.Poll, optionIDs ...string) {
	t.Helper()
	var participant string
	if err := db.Pool().QueryRow(ctx(t), "INSERT INTO participants (room_id) VALUES ($1) RETURNING id", p.RoomID).Scan(&participant); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Pool().Exec(ctx(t), "INSERT INTO ballots (poll_id, participant_id, room_id) VALUES ($1, $2, $3)", p.ID, participant, p.RoomID); err != nil {
		t.Fatal(err)
	}
	for _, o := range optionIDs {
		if _, err := db.Pool().Exec(ctx(t), "INSERT INTO ballot_choices (poll_id, participant_id, option_id) VALUES ($1, $2, $3)",
			p.ID, participant, o); err != nil {
			t.Fatal(err)
		}
	}
}

func labels(p store.Poll) []string {
	var out []string
	for _, o := range p.Options {
		out = append(out, o.Label)
	}
	return out
}

func pollIn(t *testing.T, db *store.DB, id string) store.Poll {
	t.Helper()
	p, err := db.PollByID(ctx(t), id)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// Plan S2a, check 2, at the store: a draft goes to the end with its options
// in order; only a draft is edited, and editing replaces its options.
func TestCreateAndEditPoll(t *testing.T) {
	t.Parallel()
	db := migrated(t)
	ana := addUser(t, db, "ana@example.org", store.RoleLecturer)
	r := addRoom(t, db, ana, "Physics 101", "ABCDEF")

	first := addPoll(t, db, r.ID, "Which law?", "Newton", "Hooke", "Ohm")
	if first.ID == "" || first.RoomID != r.ID || first.Status != store.PollDraft || first.Position != 1 || first.Version != 1 ||
		first.Kind != "single" || first.MaxChoices != 1 || first.Visibility != "live" || first.OpenedAt != nil || first.ClosedAt != nil {
		t.Errorf("CreatePoll() = %+v", first)
	}
	if got := labels(first); strings.Join(got, ",") != "Newton,Hooke,Ohm" {
		t.Errorf("options %v, want Newton, Hooke, Ohm in order", got)
	}
	if second := addPoll(t, db, r.ID, "Which unit?", "J", "W"); second.Position != 2 {
		t.Errorf("the second poll's position = %d, want 2", second.Position)
	}
	if got := pollIn(t, db, strings.ToUpper(first.ID)); got.ID != first.ID || len(got.Options) != 3 || got.Options[0].ID != first.Options[0].ID {
		t.Errorf("PollByID() = %+v", got)
	}
	for _, id := range []string{"00000000-0000-4000-8000-000000000000", "not-a-uuid", "\xff", ""} {
		if _, err := db.PollByID(ctx(t), id); !errors.Is(err, store.ErrNotFound) {
			t.Errorf("PollByID(%q) = %v, want ErrNotFound", id, err)
		}
	}

	edited, err := db.UpdateDraft(ctx(t), first.ID, store.PollContent{Question: "Which laws?", Kind: "multi", MaxChoices: 2,
		Visibility: "hidden", Options: []string{"Hooke", "Newton"}})
	if err != nil || edited.Question != "Which laws?" || edited.Kind != "multi" || edited.MaxChoices != 2 ||
		edited.Visibility != "hidden" || edited.Version != 2 || strings.Join(labels(edited), ",") != "Hooke,Newton" {
		t.Fatalf("UpdateDraft() = %+v, %v", edited, err)
	}
	var options int
	if err := db.Pool().QueryRow(ctx(t), "SELECT count(*) FROM poll_options WHERE poll_id = $1", first.ID).Scan(&options); err != nil || options != 2 {
		t.Errorf("%d option rows after the edit (%v), want 2: the old ones replaced", options, err)
	}

	if _, _, _, err := db.OpenPoll(ctx(t), first.ID, false); err != nil {
		t.Fatal(err)
	}
	if _, err := db.UpdateDraft(ctx(t), first.ID, store.PollContent{Question: "x", Kind: "single", MaxChoices: 1,
		Visibility: "live", Options: []string{"a", "b"}}); !errors.Is(err, store.ErrNotDraft) {
		t.Errorf("UpdateDraft(open) = %v, want ErrNotDraft", err)
	}
	if _, err := db.CreatePoll(ctx(t), "00000000-0000-4000-8000-000000000000", store.PollContent{Question: "x", Kind: "single",
		MaxChoices: 1, Visibility: "live", Options: []string{"a", "b"}}); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("CreatePoll(unknown room) = %v, want ErrNotFound", err)
	}
}

// Plan S2a, check 3: open, then close with exact results; repeating either
// changes nothing; a closed poll never opens again.
func TestOpenAndClosePoll(t *testing.T) {
	t.Parallel()
	db := migrated(t)
	ana := addUser(t, db, "ana@example.org", store.RoleLecturer)
	r := addRoom(t, db, ana, "Physics 101", "ABCDEF")
	p := addPoll(t, db, r.ID, "Which law?", "Newton", "Hooke", "Ohm")

	if _, _, err := db.ClosePoll(ctx(t), p.ID); !errors.Is(err, store.ErrNotOpen) {
		t.Errorf("ClosePoll(draft) = %v, want ErrNotOpen", err)
	}
	opened, other, changed, err := db.OpenPoll(ctx(t), p.ID, false)
	if err != nil || !changed || other != nil || opened.Status != store.PollOpen || opened.OpenedAt == nil || opened.Version != 2 ||
		len(opened.Options) != 3 {
		t.Fatalf("OpenPoll() = %+v, %+v, %v, %v", opened, other, changed, err)
	}
	if again, _, changed, err := db.OpenPoll(ctx(t), p.ID, false); err != nil || changed || again.Version != 2 {
		t.Errorf("opening an open poll = %+v, %v, %v; want no change", again, changed, err)
	}

	newton, hooke, ohm := p.Options[0].ID, p.Options[1].ID, p.Options[2].ID
	vote(t, db, p, newton)
	vote(t, db, p, newton)
	vote(t, db, p, hooke)
	closed, changed, err := db.ClosePoll(ctx(t), p.ID)
	if err != nil || !changed || closed.Poll.Status != store.PollClosed || closed.Poll.ClosedAt == nil || closed.Poll.Version != 3 {
		t.Fatalf("ClosePoll() = %+v, %v, %v", closed, changed, err)
	}
	want := store.Tally{Counts: map[string]int64{newton: 2, hooke: 1, ohm: 0}, Voters: 3}
	if !reflect.DeepEqual(closed.Tally, want) {
		t.Errorf("ClosePoll() tally = %+v, want %+v", closed.Tally, want)
	}
	results, err := db.PollResults(ctx(t), r.ID)
	if err != nil || !reflect.DeepEqual(results[p.ID], want) {
		t.Errorf("PollResults() = %+v, %v; want %+v for the poll", results, err, want)
	}
	if _, changed, err := db.ClosePoll(ctx(t), p.ID); err != nil || changed {
		t.Errorf("closing a closed poll = %v, %v; want no change", changed, err)
	}
	if _, _, _, err := db.OpenPoll(ctx(t), p.ID, true); !errors.Is(err, store.ErrPollClosed) {
		t.Errorf("OpenPoll(closed) = %v, want ErrPollClosed", err)
	}
	if got := pollIn(t, db, p.ID); got.Status != store.PollClosed || got.Version != 3 {
		t.Errorf("the closed poll changed: %+v", got)
	}
}

// Plan S2a, check 7, at the store: Postgres's counts, with every option.
func TestCountBallots(t *testing.T) {
	t.Parallel()
	db := migrated(t)
	ana := addUser(t, db, "ana@example.org", store.RoleLecturer)
	r := addRoom(t, db, ana, "Physics 101", "ABCDEF")
	p := addPoll(t, db, r.ID, "Which units?", "J", "W", "N")
	if _, err := db.UpdateDraft(ctx(t), p.ID, store.PollContent{Question: "Which units?", Kind: "multi", MaxChoices: 2,
		Visibility: "live", Options: []string{"J", "W", "N"}}); err != nil {
		t.Fatal(err)
	}
	p = pollIn(t, db, p.ID)
	if _, _, _, err := db.OpenPoll(ctx(t), p.ID, false); err != nil {
		t.Fatal(err)
	}
	j, w, n := p.Options[0].ID, p.Options[1].ID, p.Options[2].ID
	vote(t, db, p, j, w)
	vote(t, db, p, j)
	got, err := db.CountBallots(ctx(t), p.ID)
	want := store.Tally{Counts: map[string]int64{j: 2, w: 1, n: 0}, Voters: 2}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("CountBallots() = %+v, %v; want %+v", got, err, want)
	}
}

// Plan S2a, check 4: opening a draft while another poll is open needs the
// confirmation, and then closes the other in the same transaction.
func TestOpenClosesTheOpenPoll(t *testing.T) {
	t.Parallel()
	db := migrated(t)
	ana := addUser(t, db, "ana@example.org", store.RoleLecturer)
	r := addRoom(t, db, ana, "Physics 101", "ABCDEF")
	a := addPoll(t, db, r.ID, "First?", "Yes", "No")
	b := addPoll(t, db, r.ID, "Second?", "Yes", "No")
	if _, _, _, err := db.OpenPoll(ctx(t), a.ID, false); err != nil {
		t.Fatal(err)
	}
	vote(t, db, a, a.Options[1].ID)

	if _, _, _, err := db.OpenPoll(ctx(t), b.ID, false); !errors.Is(err, store.ErrOtherOpen) {
		t.Errorf("OpenPoll() without the confirmation = %v, want ErrOtherOpen", err)
	}
	if got := pollIn(t, db, a.ID); got.Status != store.PollOpen {
		t.Errorf("the refused open closed the other poll: %+v", got)
	}
	if got := pollIn(t, db, b.ID); got.Status != store.PollDraft || got.Version != 1 {
		t.Errorf("the refused open changed the draft: %+v", got)
	}

	opened, closed, changed, err := db.OpenPoll(ctx(t), b.ID, true)
	if err != nil || !changed || opened.Status != store.PollOpen || closed == nil || closed.Poll.ID != a.ID ||
		closed.Poll.Status != store.PollClosed || closed.Tally.Voters != 1 || closed.Tally.Counts[a.Options[1].ID] != 1 {
		t.Fatalf("OpenPoll(confirmed) = %+v, %+v, %v, %v", opened, closed, changed, err)
	}
	if results, err := db.PollResults(ctx(t), r.ID); err != nil || results[a.ID].Voters != 1 {
		t.Errorf("PollResults() = %+v, %v; want the closed poll's results", results, err)
	}
}

// Plan S2a, check 4: twenty concurrent opens in one room end with exactly
// one open poll, every other one closed with results, and no error.
func TestConcurrentOpens(t *testing.T) {
	t.Parallel()
	db := migrated(t)
	ana := addUser(t, db, "ana@example.org", store.RoleLecturer)
	r := addRoom(t, db, ana, "Physics 101", "ABCDEF")
	var drafts []store.Poll
	for i := range 20 {
		drafts = append(drafts, addPoll(t, db, r.ID, "Poll "+strconv.Itoa(i), "Yes", "No"))
	}
	var wg sync.WaitGroup
	errs := make([]error, len(drafts))
	start := make(chan struct{})
	for i, p := range drafts {
		wg.Go(func() {
			<-start
			_, _, _, errs[i] = db.OpenPoll(ctx(t), p.ID, true)
		})
	}
	close(start)
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Errorf("open %d: %v", i, err)
		}
	}
	var open, closed, results int
	if err := db.Pool().QueryRow(ctx(t), `SELECT count(*) FILTER (WHERE status = 'open'), count(*) FILTER (WHERE status = 'closed'),
		(SELECT count(*) FROM poll_results) FROM polls WHERE room_id = $1`, r.ID).Scan(&open, &closed, &results); err != nil {
		t.Fatal(err)
	}
	if open != 1 || closed != 19 || results != 19 {
		t.Errorf("%d open, %d closed, %d results; want 1, 19, 19", open, closed, results)
	}
}

// Plan S2a, check 5: closing or archiving an open room closes its open poll,
// with results; then every poll write in the room is refused.
func TestCloseRoomClosesItsPoll(t *testing.T) {
	t.Parallel()
	db := migrated(t)
	ana := addUser(t, db, "ana@example.org", store.RoleLecturer)
	r := addRoom(t, db, ana, "Physics 101", "ABCDEF")
	p := addPoll(t, db, r.ID, "Which law?", "Newton", "Hooke")
	draft := addPoll(t, db, r.ID, "Later?", "Yes", "No")
	if _, _, _, err := db.OpenPoll(ctx(t), p.ID, false); err != nil {
		t.Fatal(err)
	}
	vote(t, db, p, p.Options[0].ID)

	room, changed, closed, err := db.CloseRoom(ctx(t), r.ID)
	if err != nil || !changed || room.Status != store.RoomClosed || closed == nil || closed.Poll.ID != p.ID ||
		closed.Poll.Status != store.PollClosed || closed.Tally.Voters != 1 {
		t.Fatalf("CloseRoom() = %+v, %v, %+v, %v", room, changed, closed, err)
	}
	if got := pollIn(t, db, p.ID); got.Status != store.PollClosed {
		t.Errorf("the room's poll is %s after the room closed", got.Status)
	}
	if _, again, closed, err := db.CloseRoom(ctx(t), r.ID); err != nil || again || closed != nil {
		t.Errorf("closing the closed room again = %v, %+v, %v; want no change", again, closed, err)
	}
	d := store.PollContent{Question: "x", Kind: "single", MaxChoices: 1, Visibility: "live", Options: []string{"a", "b"}}
	writes := map[string]error{}
	_, writes["create"] = db.CreatePoll(ctx(t), r.ID, d)
	_, writes["edit"] = db.UpdateDraft(ctx(t), draft.ID, d)
	_, _, _, writes["open"] = db.OpenPoll(ctx(t), draft.ID, true)
	_, _, writes["close"] = db.ClosePoll(ctx(t), p.ID)
	_, writes["duplicate"] = db.DuplicatePoll(ctx(t), p.ID)
	_, writes["move"] = db.MovePoll(ctx(t), draft.ID, true)
	for what, err := range writes {
		if !errors.Is(err, store.ErrClosed) {
			t.Errorf("%s in a closed room = %v, want ErrClosed", what, err)
		}
	}

	open := addRoom(t, db, ana, "Archived while a poll is open", "ABCDEG")
	q := addPoll(t, db, open.ID, "Which law?", "Newton", "Hooke")
	if _, _, _, err := db.OpenPoll(ctx(t), q.ID, false); err != nil {
		t.Fatal(err)
	}
	_, wasOpen, changed, closed, err := db.ArchiveRoom(ctx(t), open.ID, ana.ID)
	if err != nil || !wasOpen || !changed || closed == nil || closed.Poll.ID != q.ID || closed.Tally.Voters != 0 {
		t.Fatalf("ArchiveRoom(open, with an open poll) = %v, %v, %+v, %v", wasOpen, changed, closed, err)
	}
	if _, err := db.DuplicatePoll(ctx(t), q.ID); !errors.Is(err, store.ErrArchived) {
		t.Errorf("duplicate in an archived room = %v, want ErrArchived", err)
	}
}

// Plan S2a, check 6: duplicate copies a poll into a new draft at the end;
// move swaps a poll with its neighbour and does nothing at either end.
func TestDuplicateAndMovePoll(t *testing.T) {
	t.Parallel()
	db := migrated(t)
	ana := addUser(t, db, "ana@example.org", store.RoleLecturer)
	r := addRoom(t, db, ana, "Physics 101", "ABCDEF")
	a := addPoll(t, db, r.ID, "First?", "Yes", "No")
	b, err := db.CreatePoll(ctx(t), r.ID, store.PollContent{Question: "Second?", Kind: "multi", MaxChoices: 2,
		Visibility: "after_close", Options: []string{"J", "W", "N"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := db.OpenPoll(ctx(t), b.ID, false); err != nil {
		t.Fatal(err)
	}
	if _, _, err := db.ClosePoll(ctx(t), b.ID); err != nil {
		t.Fatal(err)
	}

	c, err := db.DuplicatePoll(ctx(t), b.ID)
	if err != nil || c.ID == b.ID || c.Status != store.PollDraft || c.Position != 3 || c.Version != 1 || c.Question != "Second?" ||
		c.Kind != "multi" || c.MaxChoices != 2 || c.Visibility != "after_close" || strings.Join(labels(c), ",") != "J,W,N" ||
		c.Options[0].ID == b.Options[0].ID {
		t.Fatalf("DuplicatePoll(closed) = %+v, %v", c, err)
	}

	if moved, err := db.MovePoll(ctx(t), a.ID, true); err != nil || len(moved) != 0 {
		t.Errorf("moving the first poll up = %+v, %v; want no change", moved, err)
	}
	if moved, err := db.MovePoll(ctx(t), c.ID, false); err != nil || len(moved) != 0 {
		t.Errorf("moving the last poll down = %+v, %v; want no change", moved, err)
	}
	moved, err := db.MovePoll(ctx(t), c.ID, true)
	if err != nil || len(moved) != 2 {
		t.Fatalf("MovePoll(up) = %+v, %v; want the two swapped polls", moved, err)
	}
	list, err := db.ListPolls(ctx(t), r.ID)
	if err != nil || len(list) != 3 {
		t.Fatalf("ListPolls() = %+v, %v", list, err)
	}
	var order []string
	for _, p := range list {
		order = append(order, p.Question+"@"+strconv.Itoa(p.Position)+"v"+strconv.FormatInt(p.Version, 10)+":"+strconv.Itoa(len(p.Options)))
	}
	// b was opened and closed (version 3), then moved (4); c moved (2).
	if got := strings.Join(order, " "); got != "First?@1v1:2 Second?@2v2:3 Second?@3v4:3" {
		t.Errorf("after the move: %s", got)
	}
	if list[1].ID != c.ID || list[2].ID != b.ID {
		t.Errorf("the copy and the original didn't swap")
	}
}

// Review, finding 3: archiving locks the room like every other poll write,
// FOR NO KEY UPDATE, so it doesn't wait for a participant insert, whose
// foreign key holds the room FOR KEY SHARE until it commits.
func TestArchiveDoesNotWaitForParticipants(t *testing.T) {
	t.Parallel()
	db := migrated(t)
	ana := addUser(t, db, "ana@example.org", store.RoleLecturer)
	r := addRoom(t, db, ana, "Physics 101", "ABCDEF")
	tx, err := db.Pool().Begin(ctx(t))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx(t))) }()
	if _, err := tx.Exec(ctx(t), "INSERT INTO participants (room_id) VALUES ($1)", r.ID); err != nil {
		t.Fatal(err)
	}
	short, cancel := context.WithTimeout(ctx(t), 2*time.Second)
	defer cancel()
	if _, _, changed, _, err := db.ArchiveRoom(short, r.ID, ana.ID); err != nil || !changed {
		t.Errorf("ArchiveRoom() during a participant insert = %v, %v; want it archived without waiting", changed, err)
	}
}

// Review, finding 4, and D-078: a close counts a ballot that commits while
// the close waits for it, even when the database defaults to REPEATABLE
// READ, under which a transaction's snapshot would predate the ballot. The
// ballot holds the poll's row FOR SHARE, as S2b's ballots will.
func TestCloseCountsTheBallotInFlight(t *testing.T) {
	t.Parallel()
	u := testenv.DatabaseURL(t)
	migrate(t, u)
	setup := open(t, u)
	if _, err := setup.Pool().Exec(ctx(t), `DO $$ BEGIN
		EXECUTE format('ALTER DATABASE %I SET default_transaction_isolation = %L', current_database(), 'repeatable read');
		END $$`); err != nil {
		t.Fatal(err)
	}
	db := open(t, u) // new connections, with the new default
	var iso string
	if err := db.Pool().QueryRow(ctx(t), "SHOW default_transaction_isolation").Scan(&iso); err != nil || iso != "repeatable read" {
		t.Fatalf("default_transaction_isolation = %q, %v", iso, err)
	}
	ana := addUser(t, db, "ana@example.org", store.RoleLecturer)
	r := addRoom(t, db, ana, "Physics 101", "ABCDEF")
	p := addPoll(t, db, r.ID, "Which law?", "Newton", "Hooke")
	if _, _, _, err := db.OpenPoll(ctx(t), p.ID, false); err != nil {
		t.Fatal(err)
	}
	var participant string
	if err := db.Pool().QueryRow(ctx(t), "INSERT INTO participants (room_id) VALUES ($1) RETURNING id", r.ID).Scan(&participant); err != nil {
		t.Fatal(err)
	}

	ballot, err := db.Pool().Begin(ctx(t))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ballot.Rollback(context.WithoutCancel(ctx(t))) }()
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{"SELECT 1 FROM polls WHERE id = $1 FOR SHARE", []any{p.ID}},
		{"INSERT INTO ballots (poll_id, participant_id, room_id) VALUES ($1, $2, $3)", []any{p.ID, participant, r.ID}},
		{"INSERT INTO ballot_choices (poll_id, participant_id, option_id) VALUES ($1, $2, $3)", []any{p.ID, participant, p.Options[0].ID}},
	} {
		if _, err := ballot.Exec(ctx(t), q.sql, q.args...); err != nil {
			t.Fatal(err)
		}
	}
	type result struct {
		c   store.ClosedPoll
		err error
	}
	done := make(chan result, 1)
	go func() {
		c, _, err := db.ClosePoll(ctx(t), p.ID)
		done <- result{c, err}
	}()
	select {
	case res := <-done:
		t.Fatalf("the close didn't wait for the ballot in flight: %+v", res)
	case <-time.After(300 * time.Millisecond):
	}
	if err := ballot.Commit(ctx(t)); err != nil {
		t.Fatal(err)
	}
	res := <-done
	if res.err != nil || res.c.Tally.Voters != 1 || res.c.Tally.Counts[p.Options[0].ID] != 1 {
		t.Errorf("ClosePoll() = %+v, %v; want the ballot that committed during the close counted", res.c.Tally, res.err)
	}
}
