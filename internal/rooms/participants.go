package rooms

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/bjaksic84/glas/internal/auth"
	"github.com/bjaksic84/glas/internal/httpx"
	"github.com/bjaksic84/glas/internal/kv"
	"github.com/bjaksic84/glas/internal/metrics"
	"github.com/bjaksic84/glas/internal/polls"
	"github.com/bjaksic84/glas/internal/store"
	"github.com/bjaksic84/glas/internal/web"
)

// The participant limits (spec section 7, decision 10, D-087). An IP address
// is only ever the limiter's HMAC input, through httpx.IPKey.
var (
	ParticipantNewLimit = kv.Limit{Scope: "participant_new", Max: 600, Window: time.Minute} // per IP: GET /r/{code} that creates a participant
	BallotLimit         = kv.Limit{Scope: "ballot", Max: 10, Window: time.Minute}           // per participant
	JoinLimit           = kv.Limit{Scope: "join", Max: 600, Window: time.Minute}            // per IP: POST /join, and requests that find no room or no participant
)

// participantCookieAge is how long a participant cookie lives (decision 8).
// A key removed from GLAS_SECRET_KEYS stays in the list this long first.
const participantCookieAge = 30 * 24 * time.Hour

// ParticipantOptions configure the participant routes. glas serve fills them.
type ParticipantOptions struct {
	DB        *store.DB
	Pages     *web.Pages
	Limiter   *kv.Limiter
	Metrics   *metrics.Metrics
	Logger    *slog.Logger
	Snapshots *Snapshots
	Cookies   *ParticipantCookies
	// TrustedProxies are the peers whose X-Forwarded-For counts (D-053).
	TrustedProxies []netip.Prefix
	// PlainCookies drops Secure; set it only when auth.PlainCookies says so
	// (D-058).
	PlainCookies bool
}

// Participants holds the routes for students, who sign in with nothing but
// a signed cookie per room (spec section 6).
type Participants struct{ o ParticipantOptions }

// NewParticipants checks the options and starts each limit's counter at 0.
func NewParticipants(o ParticipantOptions) (*Participants, error) {
	if o.DB == nil || o.Pages == nil || o.Limiter == nil || o.Metrics == nil || o.Logger == nil ||
		o.Snapshots == nil || o.Cookies == nil {
		return nil, errors.New("rooms: every participant option except TrustedProxies and PlainCookies is required")
	}
	for _, l := range []kv.Limit{ParticipantNewLimit, BallotLimit, JoinLimit} {
		o.Metrics.RateLimitRejections.WithLabelValues(l.Scope).Add(0)
	}
	for _, result := range []string{"ok", "duplicate", "rejected"} {
		o.Metrics.Votes.WithLabelValues(result).Add(0)
	}
	return &Participants{o: o}, nil
}

// Routes lists every participant route (D-090). glas serve registers this
// list, and the tests walk it: every {code} route is 404 for a code no open
// or closed room holds, every POST under /r/{code} needs its room's cookie,
// and every POST has a check of what it publishes. S4 adds its routes here.
func (p *Participants) Routes() []auth.Route {
	return []auth.Route{
		{Pattern: "POST /join", Handler: http.HandlerFunc(p.join)},
		{Pattern: "GET /r/{code}", Handler: p.inRoom(p.page)},
		{Pattern: "GET /r/{code}/state", Handler: p.inRoom(p.state)},
		{Pattern: "POST /r/{code}/polls/{pollID}/ballot", Handler: p.inRoom(p.joined(BallotLimit, p.ballot))},
	}
}

// Viewer is the participant a request's cookie names for the room, or the
// zero Viewer. It checks the signature, not Postgres. The page and
// GET /r/{code}/state use it (D-088).
func (p *Participants) Viewer(r *http.Request, room store.Room) Viewer {
	c, err := r.Cookie(ParticipantCookieName(room.ID))
	if err != nil {
		return Viewer{}
	}
	id, ok := p.o.Cookies.Verify(room.ID, c.Value)
	if !ok {
		return Viewer{}
	}
	return Viewer{ParticipantID: id}
}

// inRoom loads the {code} room: open or closed, never archived. A code that
// normalises to another spelling is redirected on the page, since cookie
// paths are case-sensitive, and is 404 anywhere else. Any code no room holds is 404
// and counts against JoinLimit (D-085, D-087).
func (p *Participants) inRoom(next func(http.ResponseWriter, *http.Request, store.Room)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		raw := r.PathValue("code")
		code, ok := NormalizeCode(raw)
		// Only the page itself is redirected; any other path with another
		// spelling is 404, so a redirect never drops the rest of a path
		// (review finding 4).
		if ok && code != raw && r.Method == http.MethodGet && r.URL.Path == "/r/"+raw {
			http.Redirect(w, r, "/r/"+code, http.StatusMovedPermanently)
			return
		}
		var room store.Room
		var err error
		if ok && code == raw {
			room, err = p.o.DB.RoomByCode(r.Context(), code)
		}
		switch {
		case !ok || code != raw || errors.Is(err, store.ErrNotFound):
			if p.allowIP(w, r, JoinLimit, nil) {
				p.notFound(w, r)
			}
		case err != nil:
			p.failed(w, r, err)
		default:
			next(w, r, room)
		}
	}
}

// joined lets a POST through only with a valid cookie of the room, then
// counts it against lim for the participant. Without one, it counts against
// JoinLimit and answers 403 not_joined, or sends a form back to the page,
// which issues a cookie.
func (p *Participants) joined(lim kv.Limit, next func(http.ResponseWriter, *http.Request, store.Room, string)) func(http.ResponseWriter, *http.Request, store.Room) {
	return func(w http.ResponseWriter, r *http.Request, room store.Room) {
		v := p.Viewer(r, room)
		if v.ParticipantID == "" {
			if p.allowIP(w, r, JoinLimit, &room) {
				p.notJoined(w, r, room)
			}
			return
		}
		if p.allow(w, r, lim, v.ParticipantID, &room) {
			next(w, r, room, v.ParticipantID)
		}
	}
}

func (p *Participants) notJoined(w http.ResponseWriter, r *http.Request, room store.Room) {
	if wantsJSON(r) {
		writeError(w, http.StatusForbidden, "not_joined", "Open the room's page first.")
		return
	}
	http.Redirect(w, r, "/r/"+room.Code, http.StatusSeeOther)
}

func (p *Participants) allowIP(w http.ResponseWriter, r *http.Request, lim kv.Limit, room *store.Room) bool {
	return p.allow(w, r, lim, httpx.IPKey(httpx.ClientIP(r, p.o.TrustedProxies)), room)
}

// allow counts a request against lim and refuses it when it's over: 429
// with Retry-After, as JSON, the room's page, or the start page.
func (p *Participants) allow(w http.ResponseWriter, r *http.Request, lim kv.Limit, key string, room *store.Room) bool {
	n, retry, err := p.o.Limiter.Hit(r.Context(), lim, key)
	if err != nil {
		p.failed(w, r, err)
		return false
	}
	if n <= lim.Max {
		return true
	}
	p.o.Metrics.RateLimitRejections.WithLabelValues(lim.Scope).Inc()
	w.Header().Set("Retry-After", strconv.Itoa(int(retry/time.Second)))
	const msg = "Too many requests from here. Wait a minute, then try again."
	switch {
	case wantsJSON(r):
		writeError(w, http.StatusTooManyRequests, "rate_limited", msg)
	case room != nil: // a static page: a refused request costs no snapshot (review finding 8)
		w.Header().Set("Cache-Control", "no-store")
		p.o.Pages.Render(w, r, http.StatusTooManyRequests, "participant", nil,
			web.ParticipantPage{Room: roomView(*room), Ended: room.Status != store.RoomOpen, Error: msg})
	default:
		p.o.Pages.Render(w, r, http.StatusTooManyRequests, "home", nil, web.HomePage{Error: msg})
	}
	return false
}

// join is POST /join: the typed code, normalised, then the room's page.
func (p *Participants) join(w http.ResponseWriter, r *http.Request) {
	if !p.allowIP(w, r, JoinLimit, nil) {
		return
	}
	typed := r.PostFormValue("code")
	code, ok := NormalizeCode(typed)
	if !ok {
		p.o.Pages.Render(w, r, http.StatusUnprocessableEntity, "home", nil,
			web.HomePage{Code: typed, Error: "A room code has 6 letters and digits, such as K7MXQ2."})
		return
	}
	room, err := p.o.DB.RoomByCode(r.Context(), code)
	switch {
	case errors.Is(err, store.ErrNotFound):
		p.o.Pages.Render(w, r, http.StatusNotFound, "home", nil,
			web.HomePage{Code: typed, Error: "No room has that code. Check it with your lecturer."})
	case err != nil:
		p.failed(w, r, err)
	default:
		http.Redirect(w, r, "/r/"+room.Code, http.StatusSeeOther)
	}
}

// page is GET /r/{code}. An open room gives a student without a valid
// cookie, or whose participant is gone, a new participant and cookie
// (decision 8); a closed room gives none.
func (p *Participants) page(w http.ResponseWriter, r *http.Request, room store.Room) {
	v := p.Viewer(r, room)
	if room.Status == store.RoomOpen {
		if v.ParticipantID != "" {
			if _, err := p.o.DB.Participant(r.Context(), room.ID, v.ParticipantID); errors.Is(err, store.ErrNotFound) {
				v = Viewer{}
			} else if err != nil {
				p.failed(w, r, err)
				return
			}
		}
		// A HEAD, which ServeMux matches to GET patterns, creates nothing
		// (review finding 7).
		if v.ParticipantID == "" && r.Method == http.MethodGet {
			if !p.allowIP(w, r, ParticipantNewLimit, &room) {
				return
			}
			created, err := p.o.DB.CreateParticipant(r.Context(), room.ID)
			switch {
			case errors.Is(err, store.ErrClosed): // it closed just now: no participant, the ended page
				room.Status = store.RoomClosed
			case err != nil:
				p.failed(w, r, err)
				return
			default:
				p.setCookie(w, room, created.ID)
				v = Viewer{ParticipantID: created.ID}
			}
		}
	}
	p.render(w, r, http.StatusOK, room, v, "", kept{})
}

func (p *Participants) setCookie(w http.ResponseWriter, room store.Room, participantID string) {
	http.SetCookie(w, &http.Cookie{ //nolint:gosec // G124: Secure is off only for a loopback http:// public URL, make run (D-058).
		Name: ParticipantCookieName(room.ID), Value: p.o.Cookies.Sign(room.ID, participantID),
		Path: "/r/" + room.Code, MaxAge: int(participantCookieAge / time.Second),
		Secure: !p.o.PlainCookies, HttpOnly: true, SameSite: http.SameSiteLaxMode,
	})
}

// refuse answers a refused participant write: its code as JSON, or the
// room's page with the message and what was typed.
func (p *Participants) refuse(w http.ResponseWriter, r *http.Request, status int, code, msg string, room store.Room, v Viewer, k kept) {
	if wantsJSON(r) {
		writeError(w, status, code, msg)
		return
	}
	p.render(w, r, status, room, v, msg, k)
}

// kept is what a refused form had, shown again on the page.
type kept struct {
	choices []string // the ballot's ticked options
}

// render writes the room's page from its snapshot for v: the page and S3's
// live view show the same thing (spec section 16, "Hand-off").
func (p *Participants) render(w http.ResponseWriter, r *http.Request, status int, room store.Room, v Viewer, msg string, k kept) {
	snap, err := p.o.Snapshots.Snapshot(r.Context(), room.ID, v)
	if err != nil {
		p.failed(w, r, err)
		return
	}
	open := room.Status == store.RoomOpen
	page := web.ParticipantPage{Room: roomView(room), Ended: !open, Live: open, Error: msg}
	if sp := snap.Poll; sp != nil {
		page.Shown, page.Note = shownPoll(sp)
		labels := map[string]string{}
		for _, o := range sp.Options {
			labels[o.ID] = o.Label
		}
		var mine []string
		for _, id := range snap.MyBallot {
			mine = append(mine, labels[id])
		}
		page.Mine = listing(mine)
		if sp.Status == store.PollOpen && snap.MyBallot == nil && snap.Joined {
			page.Vote = voteForm(sp.PollState, k.choices)
		}
	}
	w.Header().Set("Cache-Control", "no-store") // it carries this participant's ballot
	p.o.Pages.Render(w, r, status, "participant", nil, page)
}

// shownPoll is a snapshot's poll as the participant page and the presenter
// view draw it: with the results its viewer may see, or the note saying why
// there are none (D-079).
func shownPoll(sp *PollSnapshot) (*web.PollRow, string) {
	row := &web.PollRow{ID: sp.ID, Question: sp.Question, Kind: sp.Kind, Status: sp.Status, Visibility: sp.Visibility,
		Number: sp.Position, MaxChoices: sp.MaxChoices}
	res := sp.Results
	if res == nil {
		return row, resultsNote(sp.Visibility, sp.Status)
	}
	for _, o := range sp.Options {
		n := res.Counts[o.ID]
		row.Results = append(row.Results, web.ResultRow{Label: o.Label, Count: n, Percent: percent(n, res.Voters)})
	}
	row.Voters = res.Voters
	return row, ""
}

func voteForm(sp PollState, checked []string) *web.VoteForm {
	f := &web.VoteForm{PollID: sp.ID, Question: sp.Question, Multi: sp.Kind == polls.KindMulti, MaxChoices: sp.MaxChoices}
	for _, o := range sp.Options {
		f.Options = append(f.Options, web.VoteOption{ID: o.ID, Label: o.Label, Checked: slices.Contains(checked, o.ID)})
	}
	return f
}

// resultsNote says why a participant sees no results (D-079).
func resultsNote(visibility, status string) string {
	if visibility == polls.VisibilityAfterClose && status == store.PollOpen {
		return "Results appear when the poll closes."
	}
	return "The lecturer keeps these results private."
}

// listing joins labels as "A", "A and B", or "A, B and C".
func listing(labels []string) string {
	switch len(labels) {
	case 0:
		return ""
	case 1:
		return labels[0]
	}
	return strings.Join(labels[:len(labels)-1], ", ") + " and " + labels[len(labels)-1]
}

// percent is n's share of the voters in whole percent, rounded (D-079).
func percent(n, voters int64) int64 {
	if voters == 0 {
		return 0
	}
	return (100*n + voters/2) / voters
}

func (p *Participants) notFound(w http.ResponseWriter, r *http.Request) {
	if wantsJSON(r) {
		writeError(w, http.StatusNotFound, "not_found", "Not found.")
		return
	}
	p.o.Pages.NotFound().ServeHTTP(w, r)
}

func (p *Participants) failed(w http.ResponseWriter, r *http.Request, err error) {
	p.o.Logger.ErrorContext(r.Context(), "participant request failed", "request_id", httpx.RequestID(r.Context()), "error", err.Error())
	if wantsJSON(r) { // spec section 6's error shape (review finding 9)
		writeError(w, http.StatusServiceUnavailable, "unavailable", "Try again in a moment.")
		return
	}
	http.Error(w, http.StatusText(http.StatusServiceUnavailable), http.StatusServiceUnavailable)
}

func wantsJSON(r *http.Request) bool {
	return strings.Contains(r.Header.Get("Accept"), "application/json")
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// writeError is spec section 6's JSON error: {"error":{"code":…,"message":…}}.
func writeError(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, map[string]any{"error": map[string]string{"code": code, "message": msg}})
}
