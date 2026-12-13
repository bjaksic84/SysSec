// Package rooms is the lecturer's side of rooms: the rooms list, the room
// panel, and the one ownership helper every /host handler loads rooms through
// (spec sections 6 and 7).
package rooms

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/bjaksic84/glas/internal/auth"
	"github.com/bjaksic84/glas/internal/httpx"
	"github.com/bjaksic84/glas/internal/kv"
	"github.com/bjaksic84/glas/internal/metrics"
	"github.com/bjaksic84/glas/internal/polls"
	"github.com/bjaksic84/glas/internal/store"
	"github.com/bjaksic84/glas/internal/web"
)

// HostWriteLimit bounds every /host POST, per user (D-072). S2's poll
// actions share it.
var HostWriteLimit = kv.Limit{Scope: "host_write", Max: 60, Window: time.Minute}

// maxTitle is the longest room title (spec section 5).
const maxTitle = 120

// Load is the ownership helper (spec section 7, D-069). It returns the room
// if viewer owns it or is an admin, and store.ErrNotFound otherwise, for
// another lecturer's room as for an unknown or malformed ID, so a lecturer
// can't tell them apart. Polls load through their room with it. A room's owner never changes, so a later write by ID can't
// disagree with this check.
func Load(ctx context.Context, db *store.DB, viewer store.User, id string) (store.Room, error) {
	r, err := db.RoomByID(ctx, id)
	if err != nil {
		return store.Room{}, err
	}
	if r.OwnerID != viewer.ID && !viewer.Admin() {
		return store.Room{}, store.ErrNotFound
	}
	return r, nil
}

// Options configure the handlers. glas serve fills them.
type Options struct {
	DB        *store.DB
	Auth      *auth.Auth
	Pages     *web.Pages
	Limiter   *kv.Limiter
	Metrics   *metrics.Metrics
	Logger    *slog.Logger
	PublicURL *url.URL   // for the join link and its QR code
	Snapshots *Snapshots // the presenter view's poll (D-088)
}

// Host holds the /host handlers.
type Host struct{ o Options }

// New checks the options and starts host_write's counter at 0.
func New(o Options) (*Host, error) {
	if o.DB == nil || o.Auth == nil || o.Pages == nil || o.Limiter == nil || o.Metrics == nil || o.Logger == nil ||
		o.PublicURL == nil || o.Snapshots == nil {
		return nil, errors.New("rooms: every option is required")
	}
	o.Metrics.RateLimitRejections.WithLabelValues(HostWriteLimit.Scope).Add(0)
	return &Host{o: o}, nil
}

// Routes lists every /host route, each behind RequireUser, and every one with
// an {id} behind Load. glas serve registers this list and the 404 test walks
// it (D-069). A poll route loads its poll through LoadPoll.
func (h *Host) Routes() []auth.Route {
	signedIn := h.o.Auth.RequireUser
	return []auth.Route{
		{Pattern: "GET /host", Handler: signedIn(http.HandlerFunc(h.list))},
		{Pattern: "POST /host/rooms", Handler: signedIn(h.limited(http.HandlerFunc(h.create)))},
		{Pattern: "GET /host/rooms/{id}", Handler: signedIn(h.owned(h.panel))},
		{Pattern: "POST /host/rooms/{id}", Handler: signedIn(h.limited(h.owned(h.save)))},
		{Pattern: "POST /host/rooms/{id}/close", Handler: signedIn(h.limited(h.owned(h.close)))},
		{Pattern: "POST /host/rooms/{id}/archive", Handler: signedIn(h.limited(h.owned(h.archive)))},
		{Pattern: "GET /host/rooms/{id}/qr.png", Handler: signedIn(h.owned(h.qr))},
		{Pattern: "GET /host/rooms/{id}/present", Handler: signedIn(h.owned(h.present))},
		{Pattern: "POST /host/rooms/{id}/polls", Handler: signedIn(h.limited(h.owned(h.createPoll)))},
		{Pattern: "GET /host/polls/{id}", Handler: signedIn(h.ownedPoll(h.pollPage))},
		{Pattern: "POST /host/polls/{id}", Handler: signedIn(h.limited(h.ownedPoll(h.savePoll)))},
		{Pattern: "POST /host/polls/{id}/open", Handler: signedIn(h.limited(h.ownedPoll(h.openPoll)))},
		{Pattern: "POST /host/polls/{id}/close", Handler: signedIn(h.limited(h.ownedPoll(h.closePoll)))},
		{Pattern: "POST /host/polls/{id}/duplicate", Handler: signedIn(h.limited(h.ownedPoll(h.duplicatePoll)))},
		{Pattern: "POST /host/polls/{id}/move", Handler: signedIn(h.limited(h.ownedPoll(h.movePoll)))},
	}
}

// owned loads the {id} room through Load and answers like an unknown path
// when the user may not see it.
func (h *Host) owned(next func(http.ResponseWriter, *http.Request, store.User, store.Room)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		u, _ := auth.UserFrom(r.Context())
		room, err := Load(r.Context(), h.o.DB, u, r.PathValue("id"))
		switch {
		case errors.Is(err, store.ErrNotFound):
			h.o.Auth.NotFound(w, r)
		case err != nil:
			h.failed(w, r, err)
		default:
			next(w, r, u, room)
		}
	}
}

// limited counts a /host POST against HostWriteLimit, per user.
func (h *Host) limited(next http.Handler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		u, _ := auth.UserFrom(r.Context())
		n, retry, err := h.o.Limiter.Hit(r.Context(), HostWriteLimit, u.ID)
		if err != nil {
			h.failed(w, r, err)
			return
		}
		if n > HostWriteLimit.Max {
			h.o.Metrics.RateLimitRejections.WithLabelValues(HostWriteLimit.Scope).Inc()
			w.Header().Set("Retry-After", strconv.Itoa(int(retry/time.Second)))
			http.Error(w, http.StatusText(http.StatusTooManyRequests), http.StatusTooManyRequests)
			return
		}
		next.ServeHTTP(w, r)
	}
}

func (h *Host) failed(w http.ResponseWriter, r *http.Request, err error) {
	h.o.Logger.ErrorContext(r.Context(), "host request failed", "request_id", httpx.RequestID(r.Context()), "error", err.Error())
	http.Error(w, http.StatusText(http.StatusServiceUnavailable), http.StatusServiceUnavailable)
}

// list is GET /host: the user's rooms, or every room for an admin (D-072).
func (h *Host) list(w http.ResponseWriter, r *http.Request) {
	h.renderList(w, r, http.StatusOK, "", "")
}

func (h *Host) renderList(w http.ResponseWriter, r *http.Request, status int, title, msg string) {
	u, _ := auth.UserFrom(r.Context())
	owner := u.ID
	if u.Admin() {
		owner = ""
	}
	all, err := h.o.DB.ListRooms(r.Context(), owner)
	if err != nil {
		h.failed(w, r, err)
		return
	}
	page := web.RoomsPage{ShowOwner: u.Admin(), Title: title, Error: msg}
	for _, l := range all {
		row := web.RoomRow{ID: l.ID, Title: l.Title, Code: l.Code, Status: l.Status, Owner: l.OwnerName,
			Created: l.CreatedAt.UTC().Format(time.DateOnly)}
		if l.Status == store.RoomArchived {
			page.Archived = append(page.Archived, row)
		} else {
			page.Rooms = append(page.Rooms, row)
		}
	}
	h.o.Pages.Render(w, r, status, "host", auth.ViewUser(u), page)
}

// create is POST /host/rooms: a room with the defaults, then its panel.
func (h *Host) create(w http.ResponseWriter, r *http.Request) {
	title, ok := web.CleanText(r.PostFormValue("title"), maxTitle)
	if !ok {
		h.renderList(w, r, http.StatusUnprocessableEntity, title, "A title has 1 to 120 characters.")
		return
	}
	u, _ := auth.UserFrom(r.Context())
	room, err := h.o.DB.CreateRoom(r.Context(), store.NewRoom{OwnerID: u.ID, Title: title}, NewCode)
	if err != nil {
		h.failed(w, r, err)
		return
	}
	http.Redirect(w, r, "/host/rooms/"+room.ID, http.StatusSeeOther)
}

// panel is GET /host/rooms/{id}.
func (h *Host) panel(w http.ResponseWriter, r *http.Request, u store.User, room store.Room) {
	h.renderPanel(w, r, http.StatusOK, u, room, "")
}

func (h *Host) renderPanel(w http.ResponseWriter, r *http.Request, status int, u store.User, room store.Room, msg string) {
	h.renderPanelWith(w, r, status, u, room, msg, web.NewPollForm("", polls.KindSingle, polls.VisibilityLive, 2, nil))
}

// renderPanelWith renders the panel with draft in its "New poll" form.
func (h *Host) renderPanelWith(w http.ResponseWriter, r *http.Request, status int, u store.User, room store.Room, msg string, draft web.PollForm) {
	rows, open, openNumber, err := h.pollRows(r.Context(), room)
	if err != nil {
		h.failed(w, r, err)
		return
	}
	joined, err := h.o.DB.CountParticipants(r.Context(), room.ID)
	if err != nil {
		h.failed(w, r, err)
		return
	}
	h.o.Pages.Render(w, r, status, "room", auth.ViewUser(u), web.RoomPage{
		Room:    roomView(room),
		JoinURL: h.o.PublicURL.JoinPath("r", room.Code).String(),
		Polls:   rows, Participants: joined, OpenQuestion: open, OpenNumber: openNumber, Draft: draft,
		Error: msg,
	})
}

func roomView(room store.Room) web.RoomView {
	return web.RoomView{
		ID: room.ID, Title: room.Title, Code: room.Code, Status: room.Status,
		Open: room.Status == store.RoomOpen, Archived: room.Status == store.RoomArchived,
	}
}

const (
	msgArchived = "This room is archived, so it can't change."
	msgClosed   = "This room is closed, so its settings can't change. You can still archive it."
)

// save is POST /host/rooms/{id}: the title.
func (h *Host) save(w http.ResponseWriter, r *http.Request, u store.User, room store.Room) {
	title, ok := web.CleanText(r.PostFormValue("title"), maxTitle)
	if !ok {
		h.renderPanel(w, r, http.StatusUnprocessableEntity, u, room, "A title has 1 to 120 characters.")
		return
	}
	_, err := h.o.DB.UpdateRoom(r.Context(), room.ID, title)
	switch {
	case errors.Is(err, store.ErrArchived):
		h.renderPanel(w, r, http.StatusConflict, u, room, msgArchived)
		return
	case errors.Is(err, store.ErrClosed):
		h.renderPanel(w, r, http.StatusConflict, u, room, msgClosed)
		return
	case err != nil:
		h.failed(w, r, err)
		return
	}
	http.Redirect(w, r, "/host/rooms/"+room.ID, http.StatusSeeOther)
}

// close is POST /host/rooms/{id}/close.
func (h *Host) close(w http.ResponseWriter, r *http.Request, u store.User, room store.Room) {
	_, _, _, err := h.o.DB.CloseRoom(r.Context(), room.ID)
	switch {
	case errors.Is(err, store.ErrArchived):
		h.renderPanel(w, r, http.StatusConflict, u, room, msgArchived)
		return
	case err != nil:
		h.failed(w, r, err)
		return
	}
	http.Redirect(w, r, "/host/rooms/"+room.ID, http.StatusSeeOther)
}

// archive is POST /host/rooms/{id}/archive, audited as room.archive.
func (h *Host) archive(w http.ResponseWriter, r *http.Request, u store.User, room store.Room) {
	if _, _, _, _, err := h.o.DB.ArchiveRoom(r.Context(), room.ID, u.ID); err != nil {
		h.failed(w, r, err)
		return
	}
	http.Redirect(w, r, "/host/rooms/"+room.ID, http.StatusSeeOther)
}
