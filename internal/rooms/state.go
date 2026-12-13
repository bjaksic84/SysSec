package rooms

import (
	"net/http"

	"github.com/bjaksic84/glas/internal/store"
)

// state is GET /r/{code}/state: the room as the cookie's participant sees
// it, as JSON (D-151). The load generator reads it; the page itself is HTML
// that reloads. It creates no participant: a visitor without a cookie gets a
// visitor's view.
func (p *Participants) state(w http.ResponseWriter, r *http.Request, room store.Room) {
	snap, err := p.o.Snapshots.Snapshot(r.Context(), room.ID, p.Viewer(r, room))
	if err != nil {
		p.failed(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, snap)
}
