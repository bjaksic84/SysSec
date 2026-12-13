package rooms

import (
	"context"
	"errors"
	"net/http"

	"github.com/bjaksic84/glas/internal/auth"
	"github.com/bjaksic84/glas/internal/polls"
	"github.com/bjaksic84/glas/internal/store"
	"github.com/bjaksic84/glas/internal/web"
)

// LoadPoll loads a poll through its room with Load, the ownership helper
// (D-069): another lecturer's poll is store.ErrNotFound, as for an unknown or
// malformed ID. A poll's room never changes.
func LoadPoll(ctx context.Context, db *store.DB, viewer store.User, id string) (store.Poll, store.Room, error) {
	p, err := db.PollByID(ctx, id)
	if err != nil {
		return store.Poll{}, store.Room{}, err
	}
	room, err := Load(ctx, db, viewer, p.RoomID)
	if err != nil {
		return store.Poll{}, store.Room{}, err
	}
	return p, room, nil
}

// ownedPoll loads the {id} poll through LoadPoll and answers like an unknown
// path when the user may not see it.
func (h *Host) ownedPoll(next func(http.ResponseWriter, *http.Request, store.User, store.Room, store.Poll)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		u, _ := auth.UserFrom(r.Context())
		p, room, err := LoadPoll(r.Context(), h.o.DB, u, r.PathValue("id"))
		switch {
		case errors.Is(err, store.ErrNotFound):
			h.o.Auth.NotFound(w, r)
		case err != nil:
			h.failed(w, r, err)
		default:
			next(w, r, u, room, p)
		}
	}
}

const (
	msgPollsClosed = "This room is closed, so its polls can't change."
	msgNotDraft    = "Only a draft can change. To ask this again, duplicate it."
	msgOtherOpen   = "Another poll is open. Close it first, or confirm closing it."
	msgPollClosed  = "A closed poll can't open again. Duplicate it to ask again."
	msgNotOpen     = "This poll is a draft, so it isn't open."
	msgDirection   = "Choose up or down."
)

// refused answers a poll write that the store refused, on the panel.
func (h *Host) refused(w http.ResponseWriter, r *http.Request, u store.User, room store.Room, err error) {
	msg := map[error]string{
		store.ErrArchived: msgArchived, store.ErrClosed: msgPollsClosed, store.ErrNotDraft: msgNotDraft,
		store.ErrOtherOpen: msgOtherOpen, store.ErrPollClosed: msgPollClosed, store.ErrNotOpen: msgNotOpen,
	}
	for e, m := range msg {
		if errors.Is(err, e) {
			h.renderPanel(w, r, http.StatusConflict, u, room, m)
			return
		}
	}
	if errors.Is(err, store.ErrNotFound) {
		h.o.Auth.NotFound(w, r)
		return
	}
	h.failed(w, r, err)
}

func content(d polls.Draft) store.PollContent {
	return store.PollContent{Question: d.Question, Kind: d.Kind, MaxChoices: d.MaxChoices, Visibility: d.Visibility, Options: d.Options}
}

func backToPolls(w http.ResponseWriter, r *http.Request, room store.Room) {
	http.Redirect(w, r, "/host/rooms/"+room.ID+"#polls", http.StatusSeeOther)
}

// createPoll is POST /host/rooms/{id}/polls: a draft at the end.
func (h *Host) createPoll(w http.ResponseWriter, r *http.Request, u store.User, room store.Room) {
	_ = r.ParseForm()
	d, msg := polls.ParseDraft(r.PostForm)
	if msg != "" {
		h.renderPanelWith(w, r, http.StatusUnprocessableEntity, u, room, msg, formOf(d))
		return
	}
	_, err := h.o.DB.CreatePoll(r.Context(), room.ID, content(d))
	if err != nil {
		h.refused(w, r, u, room, err)
		return
	}
	backToPolls(w, r, room)
}

// pollPage is GET /host/polls/{id}: the editor for a draft in an open room,
// read only with its results otherwise.
func (h *Host) pollPage(w http.ResponseWriter, r *http.Request, u store.User, room store.Room, p store.Poll) {
	h.renderPoll(w, r, http.StatusOK, u, room, p, "", nil)
}

func (h *Host) renderPoll(w http.ResponseWriter, r *http.Request, status int, u store.User, room store.Room, p store.Poll, msg string, d *polls.Draft) {
	row, err := h.pollRow(r.Context(), p, nil)
	if err != nil {
		h.failed(w, r, err)
		return
	}
	page := web.PollPage{Room: roomView(room), Poll: row, Error: msg,
		Editable: p.Status == store.PollDraft && room.Status == store.RoomOpen}
	if d == nil {
		labels := make([]string, len(p.Options))
		for i, o := range p.Options {
			labels[i] = o.Label
		}
		page.Draft = web.NewPollForm(p.Question, p.Kind, p.Visibility, p.MaxChoices, labels)
	} else {
		page.Draft = formOf(*d)
	}
	h.o.Pages.Render(w, r, status, "poll", auth.ViewUser(u), page)
}

// savePoll is POST /host/polls/{id}: saves a draft.
func (h *Host) savePoll(w http.ResponseWriter, r *http.Request, u store.User, room store.Room, p store.Poll) {
	_ = r.ParseForm()
	d, msg := polls.ParseDraft(r.PostForm)
	if msg != "" {
		h.renderPoll(w, r, http.StatusUnprocessableEntity, u, room, p, msg, &d)
		return
	}
	_, err := h.o.DB.UpdateDraft(r.Context(), p.ID, content(d))
	if errors.Is(err, store.ErrNotDraft) {
		h.renderPoll(w, r, http.StatusConflict, u, room, p, msgNotDraft, nil)
		return
	}
	if err != nil {
		h.refused(w, r, u, room, err)
		return
	}
	backToPolls(w, r, room)
}

// openPoll is POST /host/polls/{id}/open. With confirm=close it closes the
// open poll first (D-076).
func (h *Host) openPoll(w http.ResponseWriter, r *http.Request, u store.User, room store.Room, p store.Poll) {
	if _, _, _, err := h.o.DB.OpenPoll(r.Context(), p.ID, r.PostFormValue("confirm") == "close"); err != nil {
		h.refused(w, r, u, room, err)
		return
	}
	backToPolls(w, r, room)
}

// closePoll is POST /host/polls/{id}/close.
func (h *Host) closePoll(w http.ResponseWriter, r *http.Request, u store.User, room store.Room, p store.Poll) {
	if _, _, err := h.o.DB.ClosePoll(r.Context(), p.ID); err != nil {
		h.refused(w, r, u, room, err)
		return
	}
	backToPolls(w, r, room)
}

// duplicatePoll is POST /host/polls/{id}/duplicate: a new draft at the end.
func (h *Host) duplicatePoll(w http.ResponseWriter, r *http.Request, u store.User, room store.Room, p store.Poll) {
	copied, err := h.o.DB.DuplicatePoll(r.Context(), p.ID)
	if err != nil {
		h.refused(w, r, u, room, err)
		return
	}
	http.Redirect(w, r, "/host/polls/"+copied.ID, http.StatusSeeOther) // the copy's editor, to change it
}

// movePoll is POST /host/polls/{id}/move, with dir=up or dir=down.
func (h *Host) movePoll(w http.ResponseWriter, r *http.Request, u store.User, room store.Room, p store.Poll) {
	dir := r.PostFormValue("dir")
	if dir != "up" && dir != "down" {
		h.renderPanel(w, r, http.StatusUnprocessableEntity, u, room, msgDirection)
		return
	}
	if _, err := h.o.DB.MovePoll(r.Context(), p.ID, dir == "up"); err != nil {
		h.refused(w, r, u, room, err)
		return
	}
	backToPolls(w, r, room)
}

// pollRows are the panel's polls in order, with results where a poll has
// them, and the open poll's question and number.
func (h *Host) pollRows(ctx context.Context, room store.Room) ([]web.PollRow, string, int, error) {
	list, err := h.o.DB.ListPolls(ctx, room.ID)
	if err != nil {
		return nil, "", 0, err
	}
	results, err := h.o.DB.PollResults(ctx, room.ID)
	if err != nil {
		return nil, "", 0, err
	}
	rows := make([]web.PollRow, 0, len(list))
	open, openNumber := "", 0
	for i, p := range list {
		var t *store.Tally
		if res, ok := results[p.ID]; ok {
			t = &res
		}
		row, err := h.pollRow(ctx, p, t)
		if err != nil {
			return nil, "", 0, err
		}
		row.First, row.Last = i == 0, i == len(list)-1
		if p.Status == store.PollOpen {
			open, openNumber = p.Question, row.Number
		}
		rows = append(rows, row)
	}
	return rows, open, openNumber, nil
}

// pollRow is a poll with its results: counted from Postgres while it's open, its
// poll_results once closed (closed, or read here when nil), none as a draft.
// Lecturers always see results (spec section 2).
func (h *Host) pollRow(ctx context.Context, p store.Poll, closed *store.Tally) (web.PollRow, error) {
	// Positions run from 1 without gaps: a poll goes to the end, moves swap,
	// and none is deleted (D-076). A copy has the same question, so the
	// number tells them apart.
	row := web.PollRow{ID: p.ID, Question: p.Question, Kind: p.Kind, Status: p.Status, Visibility: p.Visibility,
		Number: p.Position, MaxChoices: p.MaxChoices}
	var t store.Tally
	switch {
	case p.Status == store.PollOpen:
		live, err := h.o.DB.CountBallots(ctx, p.ID)
		if err != nil {
			return web.PollRow{}, err
		}
		t = live
	case p.Status == store.PollClosed && closed != nil:
		t = *closed
	case p.Status == store.PollClosed:
		results, err := h.o.DB.PollResults(ctx, p.RoomID)
		if err != nil {
			return web.PollRow{}, err
		}
		t = results[p.ID]
	default:
		return row, nil
	}
	row.Voters = t.Voters
	for _, o := range p.Options {
		n := t.Counts[o.ID]
		row.Results = append(row.Results, web.ResultRow{Label: o.Label, Count: n, Percent: percent(n, t.Voters)})
	}
	return row, nil
}

func formOf(d polls.Draft) web.PollForm {
	return web.NewPollForm(d.Question, d.Kind, d.Visibility, d.MaxChoices, d.Options)
}
