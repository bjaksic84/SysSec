package rooms

import (
	"context"
	"errors"
	"fmt"

	"github.com/bjaksic84/glas/internal/polls"
	"github.com/bjaksic84/glas/internal/store"
)

// The snapshot is what a viewer sees of a room (D-088): the participant page
// and the presenter view render from it, and GET /r/{code}/state sends it as
// JSON (D-151).

// RoomState is a room as the snapshot carries it.
type RoomState struct {
	ID      string `json:"id"`
	Title   string `json:"title"`
	Status  string `json:"status"`
	Version int64  `json:"version"`
}

func roomStateOf(r store.Room) RoomState {
	return RoomState{ID: r.ID, Title: r.Title, Status: r.Status, Version: r.Version}
}

// PollState is a poll as the snapshot carries it.
type PollState struct {
	ID         string        `json:"id"`
	Question   string        `json:"question"`
	Kind       string        `json:"kind"`
	MaxChoices int           `json:"max_choices"`
	Status     string        `json:"status"`
	Visibility string        `json:"results_visibility"`
	Position   int           `json:"position"`
	Version    int64         `json:"version"`
	Options    []OptionState `json:"options"`
}

// OptionState is one option of a poll, in order.
type OptionState struct {
	ID    string `json:"id"`
	Label string `json:"label"`
}

func pollOf(p store.Poll) PollState {
	d := PollState{ID: p.ID, Question: p.Question, Kind: p.Kind, MaxChoices: p.MaxChoices, Status: p.Status,
		Visibility: p.Visibility, Position: p.Position, Version: p.Version, Options: []OptionState{}}
	for _, o := range p.Options {
		d.Options = append(d.Options, OptionState{ID: o.ID, Label: o.Label})
	}
	return d
}

// Viewer is who a snapshot is for. The zero Viewer is a visitor without a
// cookie, such as anyone opening a closed room.
type Viewer struct {
	Host          bool   // the room's owner or an admin: every result
	ParticipantID string // a participant: my_ballot
}

// Snapshot is a room as one viewer sees it (decision 7).
type Snapshot struct {
	Room     RoomState     `json:"room"`
	Poll     *PollSnapshot `json:"poll"`      // the open poll, else the last closed, else null
	MyBallot []string      `json:"my_ballot"` // option IDs; null for a host or a visitor, and before voting
	// Joined is true for a participant of the room, who may vote. A cookie
	// whose participant is gone, such as a purged one, is a visitor's.
	Joined bool `json:"-"`
}

// PollSnapshot is the snapshot's poll and its results.
type PollSnapshot struct {
	PollState
	Results *Results `json:"results"` // null when this viewer may not see them (D-079)
}

// Results are a poll's counts, by option ID, every option included.
type Results struct {
	Counts map[string]int64 `json:"counts"`
	Voters int64            `json:"voters"`
	Final  bool             `json:"final"` // from poll_results: the poll is closed
}

// Snapshots builds snapshots. glas serve makes one and hands it to the
// participant routes and the presenter view.
type Snapshots struct {
	db *store.DB
}

// NewSnapshots returns a builder over Postgres.
func NewSnapshots(db *store.DB) *Snapshots {
	return &Snapshots{db: db}
}

// Snapshot returns the room as v may see it (decision 7). A host gets every
// result and no my_ballot. A participant ID that isn't in the room, such as a
// purged one, is a visitor's. An unknown room is store.ErrNotFound.
func (s *Snapshots) Snapshot(ctx context.Context, roomID string, v Viewer) (Snapshot, error) {
	room, err := s.db.RoomByID(ctx, roomID)
	if err != nil {
		return Snapshot{}, err
	}
	snap := Snapshot{Room: roomStateOf(room)}
	if v.Host {
		v.ParticipantID = ""
	}
	if v.ParticipantID != "" {
		_, err := s.db.Participant(ctx, roomID, v.ParticipantID)
		switch {
		case errors.Is(err, store.ErrNotFound):
			v.ParticipantID = ""
		case err != nil:
			return Snapshot{}, err
		default:
			snap.Joined = true
		}
	}
	p, err := s.db.CurrentPoll(ctx, roomID)
	if err != nil || p == nil {
		return snap, err
	}
	snap.Poll = &PollSnapshot{PollState: pollOf(*p)}
	if v.ParticipantID != "" {
		if snap.MyBallot, err = s.db.MyBallot(ctx, p.ID, v.ParticipantID); err != nil {
			return Snapshot{}, err
		}
	}
	if !resultsVisible(*p, v.Host) {
		return snap, nil
	}
	if p.Status == store.PollOpen {
		t, err := s.db.CountBallots(ctx, p.ID)
		if err != nil {
			return Snapshot{}, err
		}
		snap.Poll.Results = &Results{Counts: t.Counts, Voters: t.Voters}
		return snap, nil
	}
	t, ok, err := s.db.PollResult(ctx, p.ID)
	if err != nil {
		return Snapshot{}, err
	}
	if !ok {
		return Snapshot{}, fmt.Errorf("snapshot: closed poll %s has no poll_results", p.ID)
	}
	snap.Poll.Results = &Results{Counts: t.Counts, Voters: t.Voters, Final: true}
	return snap, nil
}

// resultsVisible is D-079: hosts always see results; participants see a live
// poll's while it's open, live and after_close polls' once closed, and never
// a hidden poll's.
func resultsVisible(p store.Poll, host bool) bool {
	switch {
	case host:
		return true
	case p.Visibility == polls.VisibilityLive:
		return true
	case p.Visibility == polls.VisibilityAfterClose:
		return p.Status == store.PollClosed
	}
	return false
}
