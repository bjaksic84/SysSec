//go:build integration

package store_test

import (
	"errors"
	"testing"

	"github.com/bjaksic84/glas/internal/store"
)

func addParticipant(t *testing.T, db *store.DB, roomID string) store.Participant {
	t.Helper()
	p, err := db.CreateParticipant(ctx(t), roomID)
	if err != nil {
		t.Fatalf("CreateParticipant: %v", err)
	}
	return p
}

// Plan S2b, check 1 (decision 9): a code finds the room that holds it, open
// or closed; an archived room's code is free (D-071), so it finds nothing,
// or the newer room that took it.
func TestRoomByCode(t *testing.T) {
	t.Parallel()
	db := migrated(t)
	ana := addUser(t, db, "ana@example.org", store.RoleLecturer)
	open := addRoom(t, db, ana, "Physics 101", "ABCDEF")
	closed := addRoom(t, db, ana, "Physics 102", "ABCDEG")
	if _, _, _, err := db.CloseRoom(ctx(t), closed.ID); err != nil {
		t.Fatal(err)
	}
	archived := addRoom(t, db, ana, "Physics 100", "ABCDEH")
	if _, _, _, _, err := db.ArchiveRoom(ctx(t), archived.ID, ana.ID); err != nil {
		t.Fatal(err)
	}
	for code, want := range map[string]string{"ABCDEF": open.ID, "ABCDEG": closed.ID, "ABCDEH": "", "ABCDEJ": "", "abcdef": "", "": ""} {
		r, err := db.RoomByCode(ctx(t), code)
		switch {
		case want == "" && !errors.Is(err, store.ErrNotFound):
			t.Errorf("RoomByCode(%q) = %s, %v; want ErrNotFound", code, r.ID, err)
		case want != "" && (err != nil || r.ID != want):
			t.Errorf("RoomByCode(%q) = %s, %v; want %s", code, r.ID, err, want)
		}
	}
	reused := addRoom(t, db, ana, "Physics 103", "ABCDEH")
	if r, err := db.RoomByCode(ctx(t), "ABCDEH"); err != nil || r.ID != reused.ID {
		t.Errorf("RoomByCode(an archived room's code, taken again) = %s, %v; want the new room %s", r.ID, err, reused.ID)
	}
}

// Plan S2b, checks 2 and 4: participants are created only in an open room,
// found only in their own, and counted per room (spec section 7: voters next
// to participants).
func TestParticipants(t *testing.T) {
	t.Parallel()
	db := migrated(t)
	ana := addUser(t, db, "ana@example.org", store.RoleLecturer)
	r := addRoom(t, db, ana, "Physics 101", "ABCDEF")
	other := addRoom(t, db, ana, "Physics 102", "ABCDEG")
	p := addParticipant(t, db, r.ID)
	if p.ID == "" || p.RoomID != r.ID {
		t.Errorf("CreateParticipant() = %+v", p)
	}
	addParticipant(t, db, r.ID)
	addParticipant(t, db, other.ID)

	if got, err := db.Participant(ctx(t), r.ID, p.ID); err != nil || got.ID != p.ID {
		t.Errorf("Participant(its room) = %+v, %v", got, err)
	}
	for name, ids := range map[string][2]string{
		"another room":  {other.ID, p.ID},
		"an unknown ID": {r.ID, "00000000-0000-4000-8000-000000000000"},
		"a malformed":   {r.ID, "x"},
	} {
		if got, err := db.Participant(ctx(t), ids[0], ids[1]); !errors.Is(err, store.ErrNotFound) {
			t.Errorf("Participant(%s) = %+v, %v; want ErrNotFound", name, got, err)
		}
	}
	if n, err := db.CountParticipants(ctx(t), r.ID); err != nil || n != 2 {
		t.Errorf("CountParticipants() = %d, %v; want 2", n, err)
	}

	if _, _, _, err := db.CloseRoom(ctx(t), r.ID); err != nil {
		t.Fatal(err)
	}
	if got, err := db.CreateParticipant(ctx(t), r.ID); !errors.Is(err, store.ErrClosed) {
		t.Errorf("CreateParticipant(a closed room) = %+v, %v; want ErrClosed", got, err)
	}
	if n, _ := db.CountParticipants(ctx(t), r.ID); n != 2 {
		t.Errorf("a closed room has %d participants after a refused join, want 2", n)
	}
}
