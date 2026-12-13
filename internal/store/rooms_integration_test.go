//go:build integration

package store_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/bjaksic84/glas/internal/store"
)

func codes(cs ...string) func() string {
	i := 0
	return func() string {
		c := cs[min(i, len(cs)-1)]
		i++
		return c
	}
}

func addRoom(t *testing.T, db *store.DB, owner store.User, title, code string) store.Room {
	t.Helper()
	r, err := db.CreateRoom(ctx(t), store.NewRoom{OwnerID: owner.ID, Title: title}, codes(code))
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// Plan S1d, checks 1 and 2: a room starts open at version 1 with the
// settings it was given; a code taken by a room that isn't archived is
// drawn again, up to 5 times.
func TestCreateRoom(t *testing.T) {
	t.Parallel()
	db := migrated(t)
	ana := addUser(t, db, "ana@example.org", store.RoleLecturer)
	r := addRoom(t, db, ana, "Physics 101", "ABCDEF")
	if r.ID == "" || r.OwnerID != ana.ID || r.Title != "Physics 101" || r.Code != "ABCDEF" || r.Status != store.RoomOpen ||
		r.Version != 1 || r.ClosedAt != nil {
		t.Errorf("CreateRoom() = %+v", r)
	}

	again, err := db.CreateRoom(ctx(t), store.NewRoom{OwnerID: ana.ID, Title: "Again"}, codes("ABCDEF", "ABCDEG"))
	if err != nil || again.Code != "ABCDEG" {
		t.Errorf("CreateRoom() after a collision = %+v, %v; want the second code", again, err)
	}
	tries := 0
	_, err = db.CreateRoom(ctx(t), store.NewRoom{OwnerID: ana.ID, Title: "Stuck"},
		func() string { tries++; return "ABCDEF" })
	if err == nil || tries != 5 {
		t.Errorf("CreateRoom() with only taken codes = %v after %d tries; want an error after 5", err, tries)
	}
}

// Plan S1d, check 3, at the store: unknown, malformed and non-UTF-8 IDs are
// ErrNotFound.
func TestRoomByID(t *testing.T) {
	t.Parallel()
	db := migrated(t)
	ana := addUser(t, db, "ana@example.org", store.RoleLecturer)
	r := addRoom(t, db, ana, "Physics 101", "ABCDEF")
	if got, err := db.RoomByID(ctx(t), strings.ToUpper(r.ID)); err != nil || got.ID != r.ID {
		t.Errorf("RoomByID(upper case) = %+v, %v", got, err)
	}
	for _, id := range []string{"00000000-0000-4000-8000-000000000000", "not-a-uuid", "\xff", "a\x00b", ""} {
		if _, err := db.RoomByID(ctx(t), id); !errors.Is(err, store.ErrNotFound) {
			t.Errorf("RoomByID(%q) = %v, want ErrNotFound", id, err)
		}
	}
}

// Plan S1d, check 4.
func TestUpdateRoom(t *testing.T) {
	t.Parallel()
	db := migrated(t)
	ana := addUser(t, db, "ana@example.org", store.RoleLecturer)
	r := addRoom(t, db, ana, "Physics 101", "ABCDEF")
	got, err := db.UpdateRoom(ctx(t), r.ID, "Physics 102")
	if err != nil || got.Title != "Physics 102" || got.Version != 2 {
		t.Errorf("UpdateRoom() = %+v, %v", got, err)
	}
	if _, err := db.UpdateRoom(ctx(t), "00000000-0000-4000-8000-000000000000", "x"); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("UpdateRoom(unknown) = %v, want ErrNotFound", err)
	}
}

// Plan S1d, check 5: close once; archive once, audited, freeing the code and
// leaving the room read only.
func TestCloseAndArchiveRoom(t *testing.T) {
	t.Parallel()
	db := migrated(t)
	ana := addUser(t, db, "ana@example.org", store.RoleLecturer)
	r := addRoom(t, db, ana, "Physics 101", "ABCDEF")

	closed, changed, _, err := db.CloseRoom(ctx(t), r.ID)
	if err != nil || !changed || closed.Status != store.RoomClosed || closed.ClosedAt == nil || closed.Version != 2 {
		t.Fatalf("CloseRoom() = %+v, %v, %v", closed, changed, err)
	}
	if again, changed, _, err := db.CloseRoom(ctx(t), r.ID); err != nil || changed || again.Version != 2 {
		t.Errorf("closing a closed room = %+v, %v, %v; want no change", again, changed, err)
	}
	if _, err := db.UpdateRoom(ctx(t), r.ID, "x"); !errors.Is(err, store.ErrClosed) {
		t.Errorf("UpdateRoom(closed) = %v, want ErrClosed", err)
	}

	archived, wasOpen, changed, _, err := db.ArchiveRoom(ctx(t), r.ID, ana.ID)
	if err != nil || !changed || wasOpen || archived.Status != store.RoomArchived || archived.Version != 3 ||
		!archived.ClosedAt.Equal(*closed.ClosedAt) {
		t.Fatalf("ArchiveRoom(closed) = %+v, %v, %v, %v", archived, wasOpen, changed, err)
	}
	if _, _, changed, _, err := db.ArchiveRoom(ctx(t), r.ID, ana.ID); err != nil || changed {
		t.Errorf("archiving an archived room = %v, %v; want no change", changed, err)
	}
	if _, err := db.UpdateRoom(ctx(t), r.ID, "x"); !errors.Is(err, store.ErrArchived) {
		t.Errorf("UpdateRoom(archived) = %v, want ErrArchived", err)
	}
	if _, _, _, err := db.CloseRoom(ctx(t), r.ID); !errors.Is(err, store.ErrArchived) {
		t.Errorf("CloseRoom(archived) = %v, want ErrArchived", err)
	}
	if reused := addRoom(t, db, ana, "Reused code", "ABCDEF"); reused.Code != "ABCDEF" {
		t.Errorf("the archived room's code wasn't freed: %+v", reused)
	}

	open := addRoom(t, db, ana, "Open, then archived", "ABCDEH")
	got, wasOpen, changed, _, err := db.ArchiveRoom(ctx(t), open.ID, ana.ID)
	if err != nil || !changed || !wasOpen || got.ClosedAt == nil {
		t.Errorf("ArchiveRoom(open) = %+v, %v, %v, %v; want closed_at set and wasOpen", got, wasOpen, changed, err)
	}

	var archives []map[string]any
	for _, row := range auditRows(t, db) {
		if row["action"] == "room.archive" {
			archives = append(archives, row)
		}
	}
	if len(archives) != 2 || archives[0]["actor"] != ana.ID || archives[0]["target"] != "room:"+r.ID {
		t.Errorf("room.archive rows = %v, want one per archive, by Ana", archives)
	}
}

// Plan S1d, check 6, at the store: an owner's rooms, or every room with its
// owner's name, newest first.
func TestListRooms(t *testing.T) {
	t.Parallel()
	db := migrated(t)
	ana := addUser(t, db, "ana@example.org", store.RoleLecturer)
	bo := addUser(t, db, "bo@example.org", store.RoleLecturer)
	addRoom(t, db, ana, "Ana's first", "ABCDEF")
	addRoom(t, db, bo, "Bo's", "ABCDEG")
	addRoom(t, db, ana, "Ana's second", "ABCDEH")

	titles := func(rs []store.RoomListing) string {
		var out []string
		for _, r := range rs {
			out = append(out, r.Title+"/"+r.OwnerName)
		}
		return strings.Join(out, ", ")
	}
	anas, err := db.ListRooms(ctx(t), ana.ID)
	if err != nil || titles(anas) != "Ana's second/ana, Ana's first/ana" {
		t.Errorf("ListRooms(Ana) = %s, %v", titles(anas), err)
	}
	all, err := db.ListRooms(ctx(t), "")
	if err != nil || titles(all) != "Ana's second/ana, Bo's/bo, Ana's first/ana" {
		t.Errorf("ListRooms(all) = %s, %v", titles(all), err)
	}
}
