package auth

import (
	"encoding/json"
	"net/http"
	"strings"
)

// Route is a pattern and its handler. Packages list their routes as Routes,
// glas serve registers them, and the tests walk the lists (D-069).
type Route struct {
	Pattern string
	Handler http.Handler
}

// NotFound answers like an unknown path: the 404 page, or JSON not_found
// for a request that accepts JSON. A lecturer on another lecturer's room
// gets it, so they don't learn that the room exists (D-062).
func (a *Auth) NotFound(w http.ResponseWriter, r *http.Request) {
	if strings.Contains(r.Header.Get("Accept"), "application/json") {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]string{"code": "not_found", "message": "Not found."}})
		return
	}
	a.o.Pages.NotFound().ServeHTTP(w, r)
}
