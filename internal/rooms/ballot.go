package rooms

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/bjaksic84/glas/internal/store"
)

// ballot is POST /r/{code}/polls/{pollID}/ballot (decision 9, D-086). The
// body is a form, option=<id> once per choice; Accept: application/json
// changes only the answer. inRoom and joined have answered a code that finds
// no room, a missing or forged cookie, and the ballot limit.
func (p *Participants) ballot(w http.ResponseWriter, r *http.Request, room store.Room, participantID string) {
	// A URL-encoded or a multipart form, as fetch sends a FormData. The
	// middleware caps every body at 16 KiB; this bound is the handler's own,
	// under maxFormMemory, so no part is ever written to disk.
	r.Body = http.MaxBytesReader(w, r.Body, maxFormMemory)
	_ = r.ParseMultipartForm(maxFormMemory) //nolint:gosec // G120: the body is bounded on the line above, and by the middleware.
	choices := r.PostForm["option"]
	// Postgres matches a UUID in any case; the lower-case spelling keeps
	// one form in logs and answers.
	pollID := strings.ToLower(r.PathValue("pollID"))
	// The client leaving doesn't cancel its ballot: a retry then finds it
	// counted (already_voted). queryTimeout still bounds it.
	counted, err := p.o.DB.CastBallot(context.WithoutCancel(r.Context()), room.ID, pollID, participantID, choices)
	v := Viewer{ParticipantID: participantID}
	switch {
	case errors.Is(err, store.ErrNotFound):
		p.notFound(w, r)
	case errors.Is(err, store.ErrNotJoined):
		p.notJoined(w, r, room)
	case errors.Is(err, store.ErrNotOpen), errors.Is(err, store.ErrPollClosed):
		p.o.Metrics.Votes.WithLabelValues("rejected").Inc()
		msg := "That poll has closed."
		if errors.Is(err, store.ErrNotOpen) {
			msg = "That poll isn't open."
		}
		p.refuse(w, r, http.StatusConflict, "poll_not_open", msg, room, v, kept{})
	case errors.Is(err, store.ErrInvalidChoices):
		p.o.Metrics.Votes.WithLabelValues("rejected").Inc()
		p.invalidChoices(w, r, room, v, pollID, choices)
	case err != nil:
		p.failed(w, r, err)
	case !counted:
		p.o.Metrics.Votes.WithLabelValues("duplicate").Inc()
		p.answer(w, r, room, "already_voted")
	default:
		p.o.Metrics.Votes.WithLabelValues("ok").Inc()
		p.answer(w, r, room, "ok")
	}
}

// maxFormMemory is more than any participant form can hold under the 16 KiB
// body cap (spec section 7).
const maxFormMemory = 32 << 10

// answer is a ballot's 200: {"status": …} as JSON, or the room's page.
func (p *Participants) answer(w http.ResponseWriter, r *http.Request, room store.Room, status string) {
	if wantsJSON(r) {
		writeJSON(w, http.StatusOK, map[string]string{"status": status})
		return
	}
	http.Redirect(w, r, "/r/"+room.Code, http.StatusSeeOther)
}

// invalidChoices is 422: the page with what was ticked still ticked.
func (p *Participants) invalidChoices(w http.ResponseWriter, r *http.Request, room store.Room, v Viewer, pollID string, choices []string) {
	msg := "Choose an option."
	if len(choices) > 0 {
		msg = "Choose one option."
		if poll, err := p.o.DB.PollByID(r.Context(), pollID); err == nil && poll.MaxChoices > 1 {
			msg = "Choose up to " + strconv.Itoa(poll.MaxChoices) + " options."
		}
	}
	if wantsJSON(r) {
		writeError(w, http.StatusUnprocessableEntity, "invalid_choices", msg)
		return
	}
	p.render(w, r, http.StatusUnprocessableEntity, room, v, msg, kept{choices: choices})
}
