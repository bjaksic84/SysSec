//go:build integration

package rooms_test

import (
	"encoding/json"
	"net/http"
	"reflect"
	"strconv"
	"testing"

	"github.com/bjaksic84/glas/internal/polls"
	"github.com/bjaksic84/glas/internal/rooms"
	"github.com/bjaksic84/glas/internal/store"
)

func (e *env) snapshots() *rooms.Snapshots {
	return rooms.NewSnapshots(e.db)
}

// castBallot votes as a new participant through the store, as the ballot
// route does, and returns the participant's ID.
func (e *env) castBallot(t *testing.T, p store.Poll, optionIDs ...string) string {
	t.Helper()
	who, err := e.db.CreateParticipant(tctx(t), p.RoomID)
	if err != nil {
		t.Fatal(err)
	}
	if counted, err := e.db.CastBallot(tctx(t), p.RoomID, p.ID, who.ID, optionIDs); err != nil || !counted {
		t.Fatalf("CastBallot = %v, %v", counted, err)
	}
	return who.ID
}

// asJSON is v encoded and decoded again, for comparing shapes.
func asJSON(t *testing.T, v any) any {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var out any
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func parse(t *testing.T, s string) any {
	t.Helper()
	var out any
	if err := json.Unmarshal([]byte(s), &out); err != nil {
		t.Fatalf("%v in %s", err, s)
	}
	return out
}

// Plan S2b, check 13 (decision 7, D-088): the snapshot's JSON, which
// GET /r/{code}/state sends (D-151), for a visitor, a host and a
// participant before and after voting.
func TestSnapshot(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.user(t, "ana@example.org", "Ana", store.RoleLecturer)
	cookie := e.signIn(t, "ana@example.org")
	room := e.create(t, cookie, "Physics 101")
	snaps := e.snapshots()
	get := func(v rooms.Viewer) map[string]any {
		t.Helper()
		s, err := snaps.Snapshot(tctx(t), room.ID, v)
		if err != nil {
			t.Fatalf("Snapshot(%+v): %v", v, err)
		}
		return asJSON(t, s).(map[string]any)
	}

	roomJSON := `{"id":"` + room.ID + `","title":"Physics 101","status":"open","version":1}`
	if got, want := get(rooms.Viewer{}), parse(t, `{"room":`+roomJSON+`,"poll":null,"my_ballot":null}`); !reflect.DeepEqual(got, want) {
		t.Errorf("a room without polls:\n got %v\nwant %v", got, want)
	}

	p := e.createPoll(t, cookie, room.ID, "Which law?", "Newton", "Hooke")
	if resp := e.do(t, post("/host/polls/"+p.ID+"/open", cookie, nil)); resp.code != http.StatusSeeOther {
		t.Fatalf("open = %d", resp.code)
	}
	p = e.poll(t, p.ID)
	newton, hooke := p.Options[0].ID, p.Options[1].ID
	voter := e.castBallot(t, p, newton)
	waiting, err := e.db.CreateParticipant(tctx(t), room.ID)
	if err != nil {
		t.Fatal(err)
	}
	results := parse(t, `{"counts":{"`+newton+`":1,"`+hooke+`":0},"voters":1,"final":false}`)

	host := get(rooms.Viewer{Host: true, ParticipantID: voter})
	poll := host["poll"].(map[string]any)
	if !reflect.DeepEqual(poll["results"], results) {
		t.Errorf("the host's results = %v, want %v", poll["results"], results)
	}
	delete(poll, "results")
	if want := parse(t, `{"id":"`+p.ID+`","question":"Which law?","kind":"single","max_choices":1,"status":"open",`+
		`"results_visibility":"live","position":1,"version":`+strconv.FormatInt(p.Version, 10)+`,"options":[`+
		`{"id":"`+newton+`","label":"Newton"},{"id":"`+hooke+`","label":"Hooke"}]}`); !reflect.DeepEqual(poll, want) {
		t.Errorf("the snapshot's poll:\n got %v\nwant %v", poll, want)
	}
	if host["my_ballot"] != nil {
		t.Errorf("a host's my_ballot = %v; want null", host["my_ballot"])
	}
	if !reflect.DeepEqual(host["room"], parse(t, roomJSON)) {
		t.Errorf("the snapshot's room = %v, want room.updated's data", host["room"])
	}

	before := get(rooms.Viewer{ParticipantID: waiting.ID})
	if before["my_ballot"] != nil {
		t.Errorf("before voting: my_ballot %v; want null", before["my_ballot"])
	}
	if s, err := e.snapshots().Snapshot(tctx(t), room.ID, rooms.Viewer{ParticipantID: waiting.ID}); err != nil || !s.Joined {
		t.Errorf("a participant's snapshot: Joined %v (%v), want true", s.Joined, err)
	}
	if got := before["poll"].(map[string]any)["results"]; !reflect.DeepEqual(got, results) {
		t.Errorf("a live poll's results before voting = %v, want %v (D-079)", got, results)
	}
	after := get(rooms.Viewer{ParticipantID: voter})
	if !reflect.DeepEqual(after["my_ballot"], parse(t, `["`+newton+`"]`)) {
		t.Errorf("after voting: my_ballot = %v, want [Newton]", after["my_ballot"])
	}
	gone := get(rooms.Viewer{ParticipantID: "00000000-0000-4000-8000-000000000000"})
	if gone["my_ballot"] != nil {
		t.Errorf("an unknown participant: my_ballot %v; want null", gone["my_ballot"])
	}
	if s, err := e.snapshots().Snapshot(tctx(t), room.ID, rooms.Viewer{ParticipantID: "00000000-0000-4000-8000-000000000000"}); err != nil || s.Joined {
		t.Errorf("an unknown participant's snapshot: Joined %v (%v), want false", s.Joined, err)
	}
}

// Plan S2b, check 13 (D-079): who sees results, for each visibility, open and
// closed. A host always does; a participant sees a live poll's while it's
// open, and live and after_close polls' final counts once closed; never a
// hidden poll's. final is true when the counts come from poll_results.
func TestSnapshotVisibility(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.user(t, "ana@example.org", "Ana", store.RoleLecturer)
	cookie := e.signIn(t, "ana@example.org")
	snaps := e.snapshots()
	type seen struct{ host, participant string } // "" no results, "live" or "final"
	cases := []struct {
		visibility   string
		open, closed seen
	}{
		{polls.VisibilityLive, seen{"live", "live"}, seen{"final", "final"}},
		{polls.VisibilityAfterClose, seen{"live", ""}, seen{"final", "final"}},
		{polls.VisibilityHidden, seen{"live", ""}, seen{"final", ""}},
	}
	for _, c := range cases {
		room := e.create(t, cookie, "Room "+c.visibility)
		p, err := e.db.CreatePoll(tctx(t), room.ID, store.PollContent{Question: "Which law?", Kind: "single", MaxChoices: 1,
			Visibility: c.visibility, Options: []string{"Newton", "Hooke"}})
		if err != nil {
			t.Fatal(err)
		}
		if p, _, _, err = e.db.OpenPoll(tctx(t), p.ID, false); err != nil {
			t.Fatal(err)
		}
		who := e.castBallot(t, p, p.Options[1].ID)
		check := func(state string, want seen) {
			t.Helper()
			for viewer, v := range map[string]rooms.Viewer{"host": {Host: true}, "participant": {ParticipantID: who}, "visitor": {}} {
				s, err := snaps.Snapshot(tctx(t), room.ID, v)
				if err != nil {
					t.Fatal(err)
				}
				expect := want.participant
				if viewer == "host" {
					expect = want.host
				}
				got := ""
				if s.Poll == nil {
					t.Fatalf("%s %s: no poll in the snapshot", c.visibility, state)
				}
				if r := s.Poll.Results; r != nil {
					got = "live"
					if r.Final {
						got = "final"
					}
					if r.Voters != 1 || r.Counts[p.Options[1].ID] != 1 || len(r.Counts) != 2 {
						t.Errorf("%s %s, %s: results %+v", c.visibility, state, viewer, *r)
					}
				}
				if got != expect {
					t.Errorf("%s poll %s, the %s sees results %q, want %q", c.visibility, state, viewer, got, expect)
				}
			}
		}
		check("open", c.open)
		if _, _, err := e.db.ClosePoll(tctx(t), p.ID); err != nil {
			t.Fatal(err)
		}
		check("closed", c.closed)
	}
}
