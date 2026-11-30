// Acceptance tests for MemStore: it must follow the same rules as the SQL in
// internal/note/queries.sql, case for case with internal/note/store_test.go —
// visibility, the newest-first cursor with tied timestamps, Update writing
// only the content, cascading and idempotent shares — and be safe for
// concurrent use (backend-harness ticket GCN-3).
//
// The service tests stand on MemStore, so a MemStore that disagrees with the
// SQL would make them prove nothing about the real store.
package notetest_test

import (
	"errors"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"
	"uuid"

	"github.com/edwardrockkuma/go-clean-notes-api/internal/note"
	"github.com/edwardrockkuma/go-clean-notes-api/internal/note/notetest"
)

var base = time.Date(2026, 11, 30, 9, 0, 0, 0, time.UTC)

func id(s string) uuid.UUID { return uuid.MustParse(s) }

func mustInsert(t *testing.T, m *notetest.MemStore, n note.Note) {
	t.Helper()
	if err := m.Insert(t.Context(), n); err != nil {
		t.Fatalf("insert %s: %v", n.ID, err)
	}
}

func mustAddShare(t *testing.T, m *notetest.MemStore, noteID uuid.UUID, userID string) {
	t.Helper()
	if err := m.AddShare(t.Context(), noteID, userID, base); err != nil {
		t.Fatalf("share %s with %s: %v", noteID, userID, err)
	}
}

func mustList(t *testing.T, m *notetest.MemStore, viewer string, all bool, after *note.Cursor, limit int) []note.Note {
	t.Helper()
	notes, err := m.ListVisible(t.Context(), viewer, all, after, limit)
	if err != nil {
		t.Fatalf("list as %q (all %v, limit %d): %v", viewer, all, limit, err)
	}
	return notes
}

func ids(notes []note.Note) []uuid.UUID {
	out := make([]uuid.UUID, 0, len(notes))
	for _, n := range notes {
		out = append(out, n.ID)
	}
	return out
}

func TestMemStore_Visibility(t *testing.T) {
	m := notetest.NewMemStore()
	mine := note.Note{
		ID: id("01900000-0000-7000-8000-00000000a001"), AuthorID: "alice",
		Title: "alice's note", Body: "body", CreatedAt: base, UpdatedAt: base.Add(time.Minute),
		// Insert stores the note's columns only; shares come from AddShare.
		SharedWith: []string{"mallory"},
	}
	other := note.Note{
		ID: id("01900000-0000-7000-8000-00000000c001"), AuthorID: "carol",
		Title: "carol's note", Body: "body", CreatedAt: base.Add(time.Second), UpdatedAt: base.Add(time.Second),
	}
	mustInsert(t, m, mine)
	mustInsert(t, m, other)
	mustAddShare(t, m, other.ID, "dave")

	visible := []struct {
		name   string
		noteID uuid.UUID
		viewer string
		all    bool
	}{
		{"author", mine.ID, "alice", false},
		{"shared reader", other.ID, "dave", false},
		{"anyone with all", mine.ID, "bob", true},
	}
	for _, tc := range visible {
		t.Run("visible to "+tc.name, func(t *testing.T) {
			got, err := m.GetVisible(t.Context(), tc.noteID, tc.viewer, tc.all)
			if err != nil {
				t.Fatalf("got %v, want the note", err)
			}
			if got.ID != tc.noteID {
				t.Errorf("got note %s, want %s", got.ID, tc.noteID)
			}
		})
	}

	hidden := []struct {
		name   string
		noteID uuid.UUID
		viewer string
	}{
		{"a stranger", mine.ID, "bob"},
		{"a user listed in the inserted SharedWith", mine.ID, "mallory"},
		{"anyone, when it does not exist", id("01900000-0000-7000-8000-0000000000ff"), "alice"},
	}
	for _, tc := range hidden {
		t.Run("hidden from "+tc.name, func(t *testing.T) {
			if _, err := m.GetVisible(t.Context(), tc.noteID, tc.viewer, false); !errors.Is(err, note.ErrNotFound) {
				t.Errorf("got %v, want ErrNotFound", err)
			}
		})
	}

	t.Run("read returns the stored columns and no share list", func(t *testing.T) {
		got, err := m.GetVisible(t.Context(), mine.ID, "alice", false)
		if err != nil {
			t.Fatalf("get: %v", err)
		}
		if got.AuthorID != "alice" || got.Title != "alice's note" || got.Body != "body" ||
			!got.CreatedAt.Equal(base) || !got.UpdatedAt.Equal(base.Add(time.Minute)) {
			t.Errorf("got %+v, want the inserted columns", got)
		}
		if got.SharedWith != nil {
			t.Errorf("got SharedWith %q, want nil: like the SQL store, reads never fill it", got.SharedWith)
		}
	})

	t.Run("list follows the same rule", func(t *testing.T) {
		if got, want := ids(mustList(t, m, "dave", false, nil, 10)), []uuid.UUID{other.ID}; !slices.Equal(got, want) {
			t.Errorf("dave: got %v, want %v", got, want)
		}
		if got := ids(mustList(t, m, "mallory", false, nil, 10)); len(got) != 0 {
			t.Errorf("mallory: got %v, want none", got)
		}
		if got, want := ids(mustList(t, m, "bob", true, nil, 10)), []uuid.UUID{other.ID, mine.ID}; !slices.Equal(got, want) {
			t.Errorf("all: got %v, want %v (newest first)", got, want)
		}
	})

	t.Run("inserting an existing ID fails", func(t *testing.T) {
		if err := m.Insert(t.Context(), mine); err == nil {
			t.Errorf("got nil, want an error: the ID is a primary key")
		}
	})
}

// Same shape as the SQL store's TestListVisible_CursorBoundary.
func TestMemStore_CursorBoundary(t *testing.T) {
	m := notetest.NewMemStore()
	tie := base.Add(time.Hour)
	notes := []note.Note{
		{ID: id("01900000-0000-7000-8000-000000000001"), CreatedAt: base},
		{ID: id("01900000-0000-7000-8000-000000000002"), CreatedAt: tie},
		{ID: id("01900000-0000-7000-8000-000000000003"), CreatedAt: tie},
		{ID: id("01900000-0000-7000-8000-000000000004"), CreatedAt: tie},
		{ID: id("01900000-0000-7000-8000-000000000005"), CreatedAt: base.Add(2 * time.Hour)},
	}
	// Inserted out of order, so the order returned is the store's own.
	for _, i := range []int{2, 0, 4, 1, 3} {
		n := notes[i]
		n.AuthorID, n.Title, n.Body, n.UpdatedAt = "alice", "note "+strconv.Itoa(i), "body", n.CreatedAt
		mustInsert(t, m, n)
	}
	// created_at DESC, then id DESC among the three tied notes.
	want := []uuid.UUID{notes[4].ID, notes[3].ID, notes[2].ID, notes[1].ID, notes[0].ID}

	var seen []uuid.UUID
	var after *note.Cursor
	for page := 0; page < 10; page++ {
		got := mustList(t, m, "alice", false, after, 2)
		if len(got) > 2 {
			t.Fatalf("page %d holds %d notes, more than the limit 2", page, len(got))
		}
		if len(got) == 0 {
			break
		}
		seen = append(seen, ids(got)...)
		last := got[len(got)-1]
		after = &note.Cursor{CreatedAt: last.CreatedAt, ID: last.ID}
	}
	if !slices.Equal(seen, want) {
		t.Errorf("paging by 2 returned %v, want %v", seen, want)
	}

	t.Run("limit 0 returns nothing, like LIMIT 0", func(t *testing.T) {
		if got := mustList(t, m, "alice", false, nil, 0); len(got) != 0 {
			t.Errorf("got %d notes, want 0", len(got))
		}
	})
	t.Run("a negative limit fails, like a negative LIMIT", func(t *testing.T) {
		if _, err := m.ListVisible(t.Context(), "alice", false, nil, -1); err == nil {
			t.Errorf("got nil, want an error")
		}
	})
}

// Same shape as the SQL store's TestUpdate_Missing and its check that
// Update never writes the author.
func TestMemStore_UpdateWritesOnlyContent(t *testing.T) {
	m := notetest.NewMemStore()
	n := note.Note{
		ID: id("01900000-0000-7000-8000-00000000a001"), AuthorID: "alice",
		Title: "before", Body: "before", CreatedAt: base, UpdatedAt: base,
	}
	mustInsert(t, m, n)

	err := m.Update(t.Context(), note.Note{
		ID: n.ID, AuthorID: "mallory", Title: "after", Body: "after body",
		CreatedAt: base.Add(48 * time.Hour), UpdatedAt: base.Add(time.Hour),
	})
	if err != nil {
		t.Fatalf("update: %v", err)
	}
	got, err := m.GetVisible(t.Context(), n.ID, "alice", false)
	if err != nil {
		t.Fatalf("alice reads after update: %v", err)
	}
	if got.AuthorID != "alice" || !got.CreatedAt.Equal(base) {
		t.Errorf("got author %q created %v, want alice and %v: Update writes title, body and updated_at only",
			got.AuthorID, got.CreatedAt, base)
	}
	if got.Title != "after" || got.Body != "after body" || !got.UpdatedAt.Equal(base.Add(time.Hour)) {
		t.Errorf("got {%q %q %v}, want {after, after body, %v}", got.Title, got.Body, got.UpdatedAt, base.Add(time.Hour))
	}

	t.Run("missing note", func(t *testing.T) {
		err := m.Update(t.Context(), note.Note{ID: id("01900000-0000-7000-8000-0000000000ff"), Title: "x", Body: "x"})
		if !errors.Is(err, note.ErrNotFound) {
			t.Errorf("got %v, want ErrNotFound", err)
		}
	})
}

// Same shape as the SQL store's TestDelete_CascadesShares.
func TestMemStore_DeleteCascadesShares(t *testing.T) {
	m := notetest.NewMemStore()
	n := note.Note{
		ID: id("01900000-0000-7000-8000-00000000a001"), AuthorID: "alice",
		Title: "t", Body: "b", CreatedAt: base, UpdatedAt: base,
	}
	mustInsert(t, m, n)
	mustAddShare(t, m, n.ID, "bob")

	if err := m.Delete(t.Context(), n.ID); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if _, err := m.GetVisible(t.Context(), n.ID, "alice", false); !errors.Is(err, note.ErrNotFound) {
		t.Errorf("author reads after delete: got %v, want ErrNotFound", err)
	}
	if users, err := m.ListShares(t.Context(), n.ID); err != nil || len(users) != 0 {
		t.Errorf("shares after delete: got %q, %v, want none", users, err)
	}

	// A note created again under the same ID must not inherit the old share.
	mustInsert(t, m, n)
	if _, err := m.GetVisible(t.Context(), n.ID, "bob", false); !errors.Is(err, note.ErrNotFound) {
		t.Errorf("bob reads the re-created note: got %v, want ErrNotFound (the share went with the delete)", err)
	}

	t.Run("deleting a missing note is not an error", func(t *testing.T) {
		if err := m.Delete(t.Context(), id("01900000-0000-7000-8000-0000000000ff")); err != nil {
			t.Errorf("got %v, want nil", err)
		}
	})
}

// Same shape as the SQL store's TestAddShare_Idempotent and its ListShares
// ordering.
func TestMemStore_Shares(t *testing.T) {
	m := notetest.NewMemStore()
	n := note.Note{
		ID: id("01900000-0000-7000-8000-00000000a001"), AuthorID: "alice",
		Title: "t", Body: "b", CreatedAt: base, UpdatedAt: base,
	}
	mustInsert(t, m, n)

	t.Run("no shares is nil, like the SQL store", func(t *testing.T) {
		users, err := m.ListShares(t.Context(), n.ID)
		if err != nil {
			t.Fatalf("list shares: %v", err)
		}
		if users != nil {
			t.Errorf("got %q, want nil", users)
		}
	})

	mustAddShare(t, m, n.ID, "carol")
	if err := m.AddShare(t.Context(), n.ID, "carol", base.Add(time.Hour)); err != nil {
		t.Fatalf("sharing twice: got %v, want nil", err)
	}
	mustAddShare(t, m, n.ID, "aaron")
	mustAddShare(t, m, n.ID, "bob")

	users, err := m.ListShares(t.Context(), n.ID)
	if err != nil {
		t.Fatalf("list shares: %v", err)
	}
	if want := []string{"aaron", "bob", "carol"}; !slices.Equal(users, want) {
		t.Errorf("got %q, want %q (each once, ordered by user ID)", users, want)
	}

	t.Run("the returned slice is the caller's", func(t *testing.T) {
		users[0] = "mallory"
		again, err := m.ListShares(t.Context(), n.ID)
		if err != nil {
			t.Fatalf("list shares: %v", err)
		}
		if want := []string{"aaron", "bob", "carol"}; !slices.Equal(again, want) {
			t.Errorf("after changing a returned slice got %q, want %q", again, want)
		}
	})

	t.Run("remove", func(t *testing.T) {
		if err := m.RemoveShare(t.Context(), n.ID, "bob"); err != nil {
			t.Fatalf("remove: %v", err)
		}
		if err := m.RemoveShare(t.Context(), n.ID, "nobody"); err != nil {
			t.Errorf("removing a share that does not exist: got %v, want nil", err)
		}
		users, err := m.ListShares(t.Context(), n.ID)
		if err != nil {
			t.Fatalf("list shares: %v", err)
		}
		if want := []string{"aaron", "carol"}; !slices.Equal(users, want) {
			t.Errorf("got %q, want %q", users, want)
		}
		if _, err := m.GetVisible(t.Context(), n.ID, "bob", false); !errors.Is(err, note.ErrNotFound) {
			t.Errorf("bob reads after remove: got %v, want ErrNotFound", err)
		}
	})

	t.Run("sharing a missing note fails, like the foreign key", func(t *testing.T) {
		if err := m.AddShare(t.Context(), id("01900000-0000-7000-8000-0000000000ff"), "bob", base); err == nil {
			t.Errorf("got nil, want an error")
		}
	})
}

// Run under -race (the acceptance command always is): unguarded state shows
// up as a reported race, which fails the test.
func TestMemStore_Concurrent(t *testing.T) {
	m := notetest.NewMemStore()
	const workers, each = 8, 25
	var wg sync.WaitGroup
	for w := range workers {
		wg.Go(func() {
			author := "user" + strconv.Itoa(w)
			for i := range each {
				n := note.Note{
					ID:       uuid.UUID{byte(w), byte(i), 0x70, 0, 0x80},
					AuthorID: author, Title: "t", Body: "b",
					CreatedAt: base.Add(time.Duration(w*each+i) * time.Second),
				}
				if err := m.Insert(t.Context(), n); err != nil {
					t.Errorf("insert: %v", err)
					return
				}
				if err := m.AddShare(t.Context(), n.ID, "reader", base); err != nil {
					t.Errorf("share: %v", err)
					return
				}
				if _, err := m.ListVisible(t.Context(), author, false, nil, 5); err != nil {
					t.Errorf("list: %v", err)
					return
				}
			}
		})
	}
	wg.Wait()

	if got := mustList(t, m, "reader", false, nil, workers*each+1); len(got) != workers*each {
		t.Errorf("reader sees %d notes, want %d", len(got), workers*each)
	}
}
