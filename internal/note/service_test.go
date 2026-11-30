// Acceptance tests for the notes service: who may read and change a note
// (404 vs 403, admin may read but not change), input limits counted the way
// the table counts them, and newest-first pagination (backend-harness ticket
// GCN-3).
//
// The tests run against notetest.MemStore, so they need no database. They
// live in package note_test because notetest imports note; a test in package
// note importing notetest would be an import cycle. Every test drives time
// through a clock it owns, never time.Now, so each run sees the same values.
package note_test

import (
	"errors"
	"go/parser"
	"go/token"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/edwardrockkuma/go-clean-notes-api/internal/note"
	"github.com/edwardrockkuma/go-clean-notes-api/internal/note/notetest"
)

// base is a fixed instant with microsecond precision, the precision
// PostgreSQL stores.
var base = time.Date(2026, 11, 30, 9, 0, 0, 0, time.UTC)

var (
	alice = note.Actor{ID: "alice"}
	bob   = note.Actor{ID: "bob"}
	carol = note.Actor{ID: "carol"}
	admin = note.Actor{ID: "root", Admin: true}
)

// clock is the service's time source. Tests are single-goroutine, so a plain
// field is enough.
type clock struct{ t time.Time }

func (c *clock) now() time.Time { return c.t }

func newService(t *testing.T) (*note.Service, *clock) {
	t.Helper()
	c := &clock{t: base}
	return note.NewService(notetest.NewMemStore(), c.now), c
}

func mustCreate(t *testing.T, svc *note.Service, a note.Actor, title string) note.Note {
	t.Helper()
	n, err := svc.Create(t.Context(), a, title, "body of "+title)
	if err != nil {
		t.Fatalf("create %q as %s: %v", title, a.ID, err)
	}
	return n
}

func mustShare(t *testing.T, svc *note.Service, id uuid.UUID, userID string) {
	t.Helper()
	if err := svc.Share(t.Context(), alice, id, userID); err != nil {
		t.Fatalf("alice shares %s with %s: %v", id, userID, err)
	}
}

func mustGet(t *testing.T, svc *note.Service, a note.Actor, id uuid.UUID) note.Note {
	t.Helper()
	n, err := svc.Get(t.Context(), a, id)
	if err != nil {
		t.Fatalf("get %s as %s: %v", id, a.ID, err)
	}
	return n
}

func ids(notes []note.Note) []uuid.UUID {
	out := make([]uuid.UUID, 0, len(notes))
	for _, n := range notes {
		out = append(out, n.ID)
	}
	return out
}

func TestCreate_Validation(t *testing.T) {
	invalid := []struct {
		name, title, body string
	}{
		{"empty title", "", "body"},
		{"title of 201 characters", strings.Repeat("a", 201), "body"},
		// 34,134 CJK characters are 102,402 bytes: under any character
		// limit, over the table's byte limit (Review Focus 1).
		{"body of 102,402 bytes", "title", strings.Repeat("字", 34134)},
		{"body of 102,401 bytes", "title", strings.Repeat("a", note.MaxBodyBytes+1)},
	}
	for _, tc := range invalid {
		t.Run(tc.name, func(t *testing.T) {
			svc, _ := newService(t)
			_, err := svc.Create(t.Context(), alice, tc.title, tc.body)
			if !errors.Is(err, note.ErrInvalid) {
				t.Fatalf("got %v, want ErrInvalid", err)
			}
			notes, _, err := svc.List(t.Context(), alice, false, nil, 0)
			if err != nil {
				t.Fatalf("list after refused create: %v", err)
			}
			if len(notes) != 0 {
				t.Errorf("got %d notes after a refused create, want 0: nothing may be stored", len(notes))
			}
		})
	}

	valid := []struct {
		name, title, body string
	}{
		// 200 characters but 600 bytes: the title is counted in runes.
		{"title of 200 CJK characters", strings.Repeat("字", note.MaxTitleRunes), "body"},
		{"body of exactly 102,400 bytes", "title", strings.Repeat("a", note.MaxBodyBytes)},
	}
	for _, tc := range valid {
		t.Run(tc.name, func(t *testing.T) {
			svc, _ := newService(t)
			n, err := svc.Create(t.Context(), alice, tc.title, tc.body)
			if err != nil {
				t.Fatalf("got %v, want success", err)
			}
			if n.Title != tc.title || len(n.Body) != len(tc.body) {
				t.Errorf("got title of %d runes and body of %d bytes, want %d and %d",
					len([]rune(n.Title)), len(n.Body), len([]rune(tc.title)), len(tc.body))
			}
		})
	}

	t.Run("stored note", func(t *testing.T) {
		svc, c := newService(t)
		// A clock reading with nanoseconds, outside UTC: the service keeps
		// microseconds, which is what PostgreSQL would give back.
		c.t = time.Date(2026, 11, 30, 17, 0, 0, 123456789, time.FixedZone("UTC+8", 8*3600))
		want := c.t.Truncate(time.Microsecond)

		n, err := svc.Create(t.Context(), alice, "groceries", "milk")
		if err != nil {
			t.Fatalf("create: %v", err)
		}
		if n.ID == (uuid.UUID{}) {
			t.Errorf("got the nil UUID, want a generated ID")
		}
		// RFC 9562: the version is the high nibble of byte 6.
		if v := n.ID[6] >> 4; v != 7 {
			t.Errorf("got a version %d UUID %s, want version 7 (uuid.NewV7)", v, n.ID)
		}
		if n.AuthorID != "alice" || n.Title != "groceries" || n.Body != "milk" {
			t.Errorf("got {%q %q %q}, want {alice groceries milk}", n.AuthorID, n.Title, n.Body)
		}
		if !n.CreatedAt.Equal(want) || !n.UpdatedAt.Equal(want) {
			t.Errorf("got CreatedAt %v and UpdatedAt %v, want both %v (now, cut to microseconds)",
				n.CreatedAt, n.UpdatedAt, want)
		}

		got := mustGet(t, svc, alice, n.ID)
		if got.Title != "groceries" || got.Body != "milk" || got.AuthorID != "alice" {
			t.Errorf("read back {%q %q %q}, want {alice groceries milk}", got.AuthorID, got.Title, got.Body)
		}
		if !got.CreatedAt.Equal(want) {
			t.Errorf("read back CreatedAt %v, want %v", got.CreatedAt, want)
		}

		other := mustCreate(t, svc, alice, "second")
		if other.ID == n.ID {
			t.Errorf("two notes got the same ID %s", n.ID)
		}
	})
}

func TestGet_Visibility(t *testing.T) {
	svc, _ := newService(t)
	n := mustCreate(t, svc, alice, "alice's note")
	mustShare(t, svc, n.ID, "bob")

	t.Run("author sees the share list", func(t *testing.T) {
		got := mustGet(t, svc, alice, n.ID)
		if got.Title != "alice's note" {
			t.Errorf("got title %q, want %q", got.Title, "alice's note")
		}
		if !slices.Equal(got.SharedWith, []string{"bob"}) {
			t.Errorf("got SharedWith %q, want [bob]", got.SharedWith)
		}
	})
	t.Run("shared reader sees the note without the share list", func(t *testing.T) {
		got := mustGet(t, svc, bob, n.ID)
		if got.Title != "alice's note" {
			t.Errorf("got title %q, want %q", got.Title, "alice's note")
		}
		// nil, not an empty slice: the handler omits a zero shared_with.
		if got.SharedWith != nil {
			t.Errorf("got SharedWith %q, want nil: only the author sees who it is shared with", got.SharedWith)
		}
	})
	t.Run("stranger gets not found", func(t *testing.T) {
		_, err := svc.Get(t.Context(), carol, n.ID)
		if !errors.Is(err, note.ErrNotFound) {
			t.Errorf("got %v, want ErrNotFound", err)
		}
	})
	t.Run("admin reads it without the share list", func(t *testing.T) {
		got := mustGet(t, svc, admin, n.ID)
		if got.Title != "alice's note" {
			t.Errorf("got title %q, want %q", got.Title, "alice's note")
		}
		if got.SharedWith != nil {
			t.Errorf("got SharedWith %q, want nil: admin is not the author", got.SharedWith)
		}
	})
	t.Run("missing note is not found, even for admin", func(t *testing.T) {
		_, err := svc.Get(t.Context(), admin, uuid.MustParse("01900000-0000-7000-8000-0000000000ff"))
		if !errors.Is(err, note.ErrNotFound) {
			t.Errorf("got %v, want ErrNotFound", err)
		}
	})
}

// nonAuthors is who may not change alice's note shared with bob, and what
// each of them gets: bob and admin can read it (403), carol cannot (404).
var nonAuthors = []struct {
	actor note.Actor
	want  error
}{
	{bob, note.ErrForbidden},
	{carol, note.ErrNotFound},
	{admin, note.ErrForbidden}, // Review Focus 3
}

func TestUpdate_NonAuthor(t *testing.T) {
	svc, _ := newService(t)
	n := mustCreate(t, svc, alice, "original")
	mustShare(t, svc, n.ID, "bob")

	for _, tc := range nonAuthors {
		t.Run(tc.actor.ID, func(t *testing.T) {
			_, err := svc.Update(t.Context(), tc.actor, n.ID, new("changed by "+tc.actor.ID), nil)
			if !errors.Is(err, tc.want) {
				t.Errorf("got %v, want %v", err, tc.want)
			}
		})
	}
	if got := mustGet(t, svc, alice, n.ID); got.Title != "original" {
		t.Errorf("after refused updates the title is %q, want %q", got.Title, "original")
	}
}

func TestDelete_And_Share_NonAuthor(t *testing.T) {
	svc, _ := newService(t)
	n := mustCreate(t, svc, alice, "original")
	mustShare(t, svc, n.ID, "bob")

	ops := []struct {
		name string
		call func(a note.Actor) error
	}{
		{"Delete", func(a note.Actor) error { return svc.Delete(t.Context(), a, n.ID) }},
		{"Share", func(a note.Actor) error { return svc.Share(t.Context(), a, n.ID, "dave") }},
		{"Unshare", func(a note.Actor) error { return svc.Unshare(t.Context(), a, n.ID, "bob") }},
	}
	for _, op := range ops {
		for _, tc := range nonAuthors {
			t.Run(op.name+"/"+tc.actor.ID, func(t *testing.T) {
				if err := op.call(tc.actor); !errors.Is(err, tc.want) {
					t.Errorf("got %v, want %v", err, tc.want)
				}
			})
		}
	}

	// None of the refused calls may have changed anything.
	got := mustGet(t, svc, alice, n.ID)
	if !slices.Equal(got.SharedWith, []string{"bob"}) {
		t.Errorf("after refused calls SharedWith is %q, want [bob]", got.SharedWith)
	}
}

func TestUpdate_Partial(t *testing.T) {
	svc, c := newService(t)
	n := mustCreate(t, svc, alice, "first title") // body "body of first title", at base

	c.t = base.Add(time.Hour)
	got, err := svc.Update(t.Context(), alice, n.ID, new("second title"), nil)
	if err != nil {
		t.Fatalf("update title only: %v", err)
	}
	if got.Title != "second title" || got.Body != "body of first title" {
		t.Errorf("update title only returned {%q %q}, want {second title, body of first title}", got.Title, got.Body)
	}
	if !got.UpdatedAt.Equal(base.Add(time.Hour)) || !got.CreatedAt.Equal(base) {
		t.Errorf("update title only returned times (created %v, updated %v), want (%v, %v)",
			got.CreatedAt, got.UpdatedAt, base, base.Add(time.Hour))
	}
	if got.AuthorID != "alice" || got.ID != n.ID {
		t.Errorf("update returned author %q and ID %s, want alice and %s", got.AuthorID, got.ID, n.ID)
	}

	c.t = base.Add(2 * time.Hour)
	if _, err := svc.Update(t.Context(), alice, n.ID, nil, new("second body")); err != nil {
		t.Fatalf("update body only: %v", err)
	}
	stored := mustGet(t, svc, alice, n.ID)
	if stored.Title != "second title" || stored.Body != "second body" {
		t.Errorf("stored {%q %q}, want {second title, second body}", stored.Title, stored.Body)
	}
	if !stored.UpdatedAt.Equal(base.Add(2*time.Hour)) || !stored.CreatedAt.Equal(base) {
		t.Errorf("stored times (created %v, updated %v), want (%v, %v)",
			stored.CreatedAt, stored.UpdatedAt, base, base.Add(2*time.Hour))
	}

	c.t = base.Add(3 * time.Hour)
	refused := []struct {
		name        string
		title, body *string
	}{
		{"neither title nor body", nil, nil},
		{"empty title", new(""), nil},
		{"body of 102,402 bytes", nil, new(strings.Repeat("字", 34134))},
	}
	for _, tc := range refused {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := svc.Update(t.Context(), alice, n.ID, tc.title, tc.body); !errors.Is(err, note.ErrInvalid) {
				t.Errorf("got %v, want ErrInvalid", err)
			}
		})
	}
	after := mustGet(t, svc, alice, n.ID)
	if after.Title != "second title" || after.Body != "second body" || !after.UpdatedAt.Equal(base.Add(2*time.Hour)) {
		t.Errorf("after refused updates stored {%q %q %v}, want {second title, second body, %v}",
			after.Title, after.Body, after.UpdatedAt, base.Add(2*time.Hour))
	}
}

func TestShare_Self(t *testing.T) {
	svc, _ := newService(t)
	n := mustCreate(t, svc, alice, "mine")

	for _, userID := range []string{"alice", ""} {
		t.Run(strconv.Quote(userID), func(t *testing.T) {
			if err := svc.Share(t.Context(), alice, n.ID, userID); !errors.Is(err, note.ErrInvalid) {
				t.Errorf("got %v, want ErrInvalid", err)
			}
		})
	}
	if got := mustGet(t, svc, alice, n.ID); len(got.SharedWith) != 0 {
		t.Errorf("after refused shares SharedWith is %q, want empty", got.SharedWith)
	}
}

func TestShare_Idempotent(t *testing.T) {
	svc, c := newService(t)
	n := mustCreate(t, svc, alice, "mine")

	if err := svc.Share(t.Context(), alice, n.ID, "bob"); err != nil {
		t.Fatalf("first share: %v", err)
	}
	c.t = base.Add(time.Minute)
	if err := svc.Share(t.Context(), alice, n.ID, "bob"); err != nil {
		t.Fatalf("second share: got %v, want nil", err)
	}
	if got := mustGet(t, svc, alice, n.ID); !slices.Equal(got.SharedWith, []string{"bob"}) {
		t.Errorf("got SharedWith %q, want [bob] exactly once", got.SharedWith)
	}
}

func TestUnshare_ThenRead(t *testing.T) {
	svc, _ := newService(t)
	n := mustCreate(t, svc, alice, "shared for a while")
	mustShare(t, svc, n.ID, "bob")
	mustGet(t, svc, bob, n.ID) // bob can read it while it is shared

	if err := svc.Unshare(t.Context(), alice, n.ID, "bob"); err != nil {
		t.Fatalf("unshare: %v", err)
	}
	// Review Focus 4.
	if _, err := svc.Get(t.Context(), bob, n.ID); !errors.Is(err, note.ErrNotFound) {
		t.Errorf("bob reads after unshare: got %v, want ErrNotFound", err)
	}
	notes, _, err := svc.List(t.Context(), bob, false, nil, 0)
	if err != nil {
		t.Fatalf("bob lists after unshare: %v", err)
	}
	if slices.Contains(ids(notes), n.ID) {
		t.Errorf("bob's list still holds %s after unshare", n.ID)
	}
	if got := mustGet(t, svc, alice, n.ID); len(got.SharedWith) != 0 {
		t.Errorf("author sees SharedWith %q after unshare, want empty", got.SharedWith)
	}
	if err := svc.Unshare(t.Context(), alice, n.ID, "bob"); err != nil {
		t.Errorf("unsharing again: got %v, want nil", err)
	}
}

func TestList_ScopeAll(t *testing.T) {
	svc, c := newService(t)
	a := mustCreate(t, svc, alice, "alice's")
	c.t = base.Add(time.Second)
	b := mustCreate(t, svc, carol, "carol's")

	t.Run("non-admin asking for all is forbidden", func(t *testing.T) {
		notes, next, err := svc.List(t.Context(), alice, true, nil, 0)
		if !errors.Is(err, note.ErrForbidden) {
			t.Errorf("got %v, want ErrForbidden", err)
		}
		if notes != nil || next != nil {
			t.Errorf("got %d notes and next %v with the error, want neither", len(notes), next)
		}
	})
	t.Run("admin asking for all sees every note", func(t *testing.T) {
		notes, _, err := svc.List(t.Context(), admin, true, nil, 0)
		if err != nil {
			t.Fatalf("list: %v", err)
		}
		if got, want := ids(notes), []uuid.UUID{b.ID, a.ID}; !slices.Equal(got, want) {
			t.Errorf("got %v, want %v (every note, newest first)", got, want)
		}
	})
	t.Run("without all, a user sees only their own", func(t *testing.T) {
		notes, _, err := svc.List(t.Context(), alice, false, nil, 0)
		if err != nil {
			t.Fatalf("list: %v", err)
		}
		if got, want := ids(notes), []uuid.UUID{a.ID}; !slices.Equal(got, want) {
			t.Errorf("got %v, want %v", got, want)
		}
	})
	t.Run("without all, admin is an ordinary reader", func(t *testing.T) {
		notes, _, err := svc.List(t.Context(), admin, false, nil, 0)
		if err != nil {
			t.Fatalf("list: %v", err)
		}
		if len(notes) != 0 {
			t.Errorf("got %v, want none: admin wrote nothing and nothing is shared with them", ids(notes))
		}
	})
}

func TestList_LimitAndNext(t *testing.T) {
	svc, c := newService(t)
	// 105 notes, one second apart, so their order is fixed by CreatedAt.
	// More than MaxLimit, so a limit that is not clamped returns too many.
	const total = 105
	created := make([]note.Note, 0, total)
	for i := range total {
		c.t = base.Add(time.Duration(i) * time.Second)
		created = append(created, mustCreate(t, svc, alice, "note "+strconv.Itoa(i)))
	}
	newestFirst := slices.Clone(ids(created))
	slices.Reverse(newestFirst)

	list := func(t *testing.T, after *note.Cursor, limit int) ([]note.Note, *note.Cursor) {
		t.Helper()
		notes, next, err := svc.List(t.Context(), alice, false, after, limit)
		if err != nil {
			t.Fatalf("list(after %v, limit %d): %v", after, limit, err)
		}
		return notes, next
	}
	cursorOf := func(n note.Note) note.Cursor { return note.Cursor{CreatedAt: n.CreatedAt, ID: n.ID} }

	for _, limit := range []int{0, -1} {
		t.Run("limit "+strconv.Itoa(limit)+" means the default", func(t *testing.T) {
			notes, next := list(t, nil, limit)
			if got, want := ids(notes), newestFirst[:note.DefaultLimit]; !slices.Equal(got, want) {
				t.Fatalf("got %d notes %v, want the newest %d %v", len(got), got, note.DefaultLimit, want)
			}
			if next == nil {
				t.Fatalf("got no next cursor with %d notes left", total-note.DefaultLimit)
			}
			if want := cursorOf(notes[len(notes)-1]); next.ID != want.ID || !next.CreatedAt.Equal(want.CreatedAt) {
				t.Errorf("got next %v, want the last returned note's %v", *next, want)
			}
		})
	}

	t.Run("limit 500 is clamped to the maximum", func(t *testing.T) {
		notes, next := list(t, nil, 500)
		if got, want := ids(notes), newestFirst[:note.MaxLimit]; !slices.Equal(got, want) {
			t.Fatalf("got %d notes, want the newest %d", len(got), note.MaxLimit)
		}
		if next == nil {
			t.Errorf("got no next cursor with %d notes left", total-note.MaxLimit)
		}
	})

	t.Run("paging with next walks every note once, last page has no next", func(t *testing.T) {
		var seen []uuid.UUID
		var after *note.Cursor
		for page := 0; ; page++ {
			if page > total {
				t.Fatalf("still paging after %d pages", page)
			}
			notes, next := list(t, after, 0)
			if len(notes) > note.DefaultLimit {
				t.Fatalf("page %d holds %d notes, more than the limit %d", page, len(notes), note.DefaultLimit)
			}
			seen = append(seen, ids(notes)...)
			if next == nil {
				break
			}
			after = next
		}
		if !slices.Equal(seen, newestFirst) {
			t.Errorf("paging returned %d notes, want all %d newest first with none skipped or repeated", len(seen), total)
		}
	})

	t.Run("a page that ends exactly at the last note has no next", func(t *testing.T) {
		// After the 100th newest note exactly 5 remain.
		after := cursorOf(created[total-note.MaxLimit])
		notes, next := list(t, &after, 5)
		if got, want := ids(notes), newestFirst[note.MaxLimit:]; !slices.Equal(got, want) {
			t.Fatalf("got %v, want the last 5 %v", got, want)
		}
		if next != nil {
			t.Errorf("got next %v, want nil: nothing is after the last note", *next)
		}
	})
}

// TestServiceImportsDomainOnly keeps database types out of the service: it
// sees only domain types, and the Storage interface stands between it and
// PostgreSQL.
func TestServiceImportsDomainOnly(t *testing.T) {
	f, err := parser.ParseFile(token.NewFileSet(), "service.go", nil, parser.ImportsOnly)
	if err != nil {
		t.Fatalf("parse service.go: %v", err)
	}
	for _, imp := range f.Imports {
		path, err := strconv.Unquote(imp.Path.Value)
		if err != nil {
			t.Fatalf("import path %s: %v", imp.Path.Value, err)
		}
		if strings.HasSuffix(path, "/notedb") || strings.HasPrefix(path, "github.com/jackc/pgx") {
			t.Errorf("service.go imports %s; it may see domain types only", path)
		}
	}
}
