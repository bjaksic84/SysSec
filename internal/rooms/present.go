package rooms

import (
	"net/http"

	"github.com/bjaksic84/glas/internal/auth"
	"github.com/bjaksic84/glas/internal/store"
	"github.com/bjaksic84/glas/internal/web"
)

// present is GET /host/rooms/{id}/present, the presenter view for the
// projector (spec section 2, screen 3; D-105). It faces the students, so it
// shows the poll as a visitor sees it: results only as D-079 allows a
// participant. An open room's page reloads every 3 s (D-151).
func (h *Host) present(w http.ResponseWriter, r *http.Request, u store.User, room store.Room) {
	page := web.PresentPage{Room: roomView(room), Ended: room.Status != store.RoomOpen, Live: room.Status == store.RoomOpen}
	if room.Status != store.RoomArchived { // an archived room's code may belong to another room now
		page.JoinURL = h.o.PublicURL.JoinPath("r", room.Code).String()
		snap, err := h.o.Snapshots.Snapshot(r.Context(), room.ID, Viewer{})
		if err != nil {
			h.failed(w, r, err)
			return
		}
		if snap.Poll != nil {
			page.Shown, page.Note = shownPoll(snap.Poll)
		}
	}
	h.o.Pages.Render(w, r, http.StatusOK, "present", auth.ViewUser(u), page)
}
