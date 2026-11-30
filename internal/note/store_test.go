// Acceptance tests for the PostgreSQL store: visibility in one query, the
// newest-first cursor, cascading and idempotent shares, the table's CHECK
// constraints and the notedb import boundary (backend-harness ticket GCN-2).
//
// Every test starts its own database with dbtest.New, so none of them may
// call t.Parallel (dbtest.New uses t.Setenv). Fixtures are written and read
// back with plain SQL, so each test exercises only the Store method it is
// about.
package note

import (
	"errors"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/edwardrockkuma/go-clean-notes-api/internal/platform/db/dbtest"
)

// base is a fixed instant with microsecond precision, the precision of
// timestamptz, so what the database stores equals what the test wrote.
var base = time.Date(2026, 11, 30, 9, 0, 0, 0, time.UTC)

func id(s string) uuid.UUID { return uuid.MustParse(s) }

func newStore(t *testing.T) (*Store, *pgxpool.Pool) {
	t.Helper()
	pool := dbtest.New(t)
	return NewStore(pool), pool
}

// seedNote writes n with plain SQL, bypassing Store.Insert.
func seedNote(t *testing.T, pool *pgxpool.Pool, n Note) {
	t.Helper()
	_, err := pool.Exec(t.Context(),
		`INSERT INTO notes (id, author_id, title, body, created_at, updated_at) VALUES ($1, $2, $3, $4, $5, $6)`,
		[16]byte(n.ID), n.AuthorID, n.Title, n.Body, n.CreatedAt, n.UpdatedAt)
	if err != nil {
		t.Fatalf("seed note %s: %v", n.ID, err)
	}
}

// seedShare writes a share with plain SQL, bypassing Store.AddShare.
func seedShare(t *testing.T, pool *pgxpool.Pool, noteID uuid.UUID, userID string) {
	t.Helper()
	_, err := pool.Exec(t.Context(),
		`INSERT INTO note_shares (note_id, user_id, created_at) VALUES ($1, $2, $3)`,
		[16]byte(noteID), userID, base)
	if err != nil {
		t.Fatalf("seed share %s -> %s: %v", noteID, userID, err)
	}
}

// countShares counts note_shares rows with plain SQL.
func countShares(t *testing.T, pool *pgxpool.Pool, noteID uuid.UUID) int {
	t.Helper()
	var n int
	err := pool.QueryRow(t.Context(),
		`SELECT count(*) FROM note_shares WHERE note_id = $1`, [16]byte(noteID)).Scan(&n)
	if err != nil {
		t.Fatalf("count shares of %s: %v", noteID, err)
	}
	return n
}

// readRow reads a note's columns with plain SQL, bypassing the Store.
func readRow(t *testing.T, pool *pgxpool.Pool, noteID uuid.UUID) Note {
	t.Helper()
	var n Note
	err := pool.QueryRow(t.Context(),
		`SELECT author_id, title, body, created_at, updated_at FROM notes WHERE id = $1`,
		[16]byte(noteID)).Scan(&n.AuthorID, &n.Title, &n.Body, &n.CreatedAt, &n.UpdatedAt)
	if err != nil {
		t.Fatalf("read note %s: %v", noteID, err)
	}
	n.ID = noteID
	return n
}

func ids(notes []Note) []uuid.UUID {
	out := make([]uuid.UUID, 0, len(notes))
	for _, n := range notes {
		out = append(out, n.ID)
	}
	return out
}

func sameNote(t *testing.T, label string, got, want Note) {
	t.Helper()
	if got.ID != want.ID || got.AuthorID != want.AuthorID || got.Title != want.Title || got.Body != want.Body {
		t.Errorf("%s: got {%s %q %q %q}, want {%s %q %q %q}", label,
			got.ID, got.AuthorID, got.Title, got.Body, want.ID, want.AuthorID, want.Title, want.Body)
	}
	if !got.CreatedAt.Equal(want.CreatedAt) || !got.UpdatedAt.Equal(want.UpdatedAt) {
		t.Errorf("%s: times got (%v, %v), want (%v, %v)", label,
			got.CreatedAt, got.UpdatedAt, want.CreatedAt, want.UpdatedAt)
	}
}

func TestGetVisible(t *testing.T) {
	s, pool := newStore(t)
	ctx := t.Context()
	n := Note{
		ID: id("01900000-0000-7000-8000-00000000a001"), AuthorID: "alice",
		Title: "alice's note", Body: "body text",
		CreatedAt: base, UpdatedAt: base.Add(time.Minute),
	}
	other := Note{
		ID: id("01900000-0000-7000-8000-00000000c001"), AuthorID: "carol",
		Title: "carol's note", Body: "shared with dave only",
		CreatedAt: base, UpdatedAt: base,
	}
	seedNote(t, pool, n)
	seedNote(t, pool, other)
	seedShare(t, pool, other.ID, "dave")

	got, err := s.GetVisible(ctx, n.ID, "alice", false)
	if err != nil {
		t.Errorf("author: err = %v, want nil", err)
	} else {
		sameNote(t, "author", got, n)
	}

	if _, err := s.GetVisible(ctx, n.ID, "bob", false); !errors.Is(err, ErrNotFound) {
		t.Errorf("stranger: err = %v, want ErrNotFound", err)
	}

	if got, err := s.GetVisible(ctx, n.ID, "zed", true); err != nil || got.ID != n.ID {
		t.Errorf("all=true: got id %s, err = %v; want id %s, nil", got.ID, err, n.ID)
	}

	seedShare(t, pool, n.ID, "bob")
	if got, err := s.GetVisible(ctx, n.ID, "bob", false); err != nil || got.ID != n.ID {
		t.Errorf("after sharing with bob: got id %s, err = %v; want id %s, nil", got.ID, err, n.ID)
	}
	// bob now has a share row, but not for carol's note.
	if _, err := s.GetVisible(ctx, other.ID, "bob", false); !errors.Is(err, ErrNotFound) {
		t.Errorf("bob reading a note shared only with dave: err = %v, want ErrNotFound", err)
	}

	missing := id("01900000-0000-7000-8000-0000000000ff")
	if _, err := s.GetVisible(ctx, missing, "alice", true); !errors.Is(err, ErrNotFound) {
		t.Errorf("missing id with all=true: err = %v, want ErrNotFound", err)
	}
}

func TestGetVisible_AfterUnshare(t *testing.T) {
	s, pool := newStore(t)
	ctx := t.Context()
	n := Note{ID: id("01900000-0000-7000-8000-00000000a001"), AuthorID: "alice",
		Title: "to unshare", Body: "b", CreatedAt: base, UpdatedAt: base}
	own := Note{ID: id("01900000-0000-7000-8000-00000000b001"), AuthorID: "bob",
		Title: "bob's own", Body: "b", CreatedAt: base.Add(-time.Hour), UpdatedAt: base}
	seedNote(t, pool, n)
	seedNote(t, pool, own)
	seedShare(t, pool, n.ID, "bob")
	seedShare(t, pool, n.ID, "carol")

	if _, err := s.GetVisible(ctx, n.ID, "bob", false); err != nil {
		t.Errorf("before unsharing: bob err = %v, want nil", err)
	}

	if err := s.RemoveShare(ctx, n.ID, "bob"); err != nil {
		t.Errorf("RemoveShare: err = %v, want nil", err)
	}

	if _, err := s.GetVisible(ctx, n.ID, "bob", false); !errors.Is(err, ErrNotFound) {
		t.Errorf("after unsharing: bob err = %v, want ErrNotFound", err)
	}
	list, err := s.ListVisible(ctx, "bob", false, nil, 10)
	if err != nil {
		t.Errorf("ListVisible for bob: err = %v, want nil", err)
	}
	if got, want := ids(list), []uuid.UUID{own.ID}; !slices.Equal(got, want) {
		t.Errorf("bob's list after unsharing = %v, want %v (his own note only)", got, want)
	}
	if _, err := s.GetVisible(ctx, n.ID, "carol", false); err != nil {
		t.Errorf("carol, still shared: err = %v, want nil", err)
	}
	if got := countShares(t, pool, n.ID); got != 1 {
		t.Errorf("share rows left = %d, want 1 (carol's)", got)
	}
}

func TestListVisible_OwnAndShared(t *testing.T) {
	s, pool := newStore(t)
	ctx := t.Context()
	a1 := Note{ID: id("01900000-0000-7000-8000-00000000a001"), AuthorID: "alice",
		Title: "a1", Body: "first", CreatedAt: base.Add(1 * time.Hour), UpdatedAt: base.Add(1 * time.Hour)}
	a2 := Note{ID: id("01900000-0000-7000-8000-00000000a002"), AuthorID: "alice",
		Title: "a2", Body: "second", CreatedAt: base.Add(3 * time.Hour), UpdatedAt: base.Add(3 * time.Hour)}
	b1 := Note{ID: id("01900000-0000-7000-8000-00000000b001"), AuthorID: "bob",
		Title: "b1", Body: "shared with alice", CreatedAt: base.Add(2 * time.Hour), UpdatedAt: base.Add(2 * time.Hour)}
	b2 := Note{ID: id("01900000-0000-7000-8000-00000000b002"), AuthorID: "bob",
		Title: "b2", Body: "shared with carol", CreatedAt: base.Add(4 * time.Hour), UpdatedAt: base.Add(4 * time.Hour)}
	c1 := Note{ID: id("01900000-0000-7000-8000-00000000c001"), AuthorID: "carol",
		Title: "c1", Body: "private", CreatedAt: base.Add(5 * time.Hour), UpdatedAt: base.Add(5 * time.Hour)}
	for _, n := range []Note{a1, a2, b1, b2, c1} {
		seedNote(t, pool, n)
	}
	seedShare(t, pool, b1.ID, "alice")
	seedShare(t, pool, b2.ID, "carol")

	list, err := s.ListVisible(ctx, "alice", false, nil, 10)
	if err != nil {
		t.Errorf("alice: err = %v, want nil", err)
	}
	if got, want := ids(list), []uuid.UUID{a2.ID, b1.ID, a1.ID}; !slices.Equal(got, want) {
		t.Errorf("alice's list = %v, want %v (own and shared, newest first)", got, want)
	} else {
		sameNote(t, "alice's list[1]", list[1], b1)
	}

	list, err = s.ListVisible(ctx, "zed", true, nil, 10)
	if err != nil {
		t.Errorf("all=true: err = %v, want nil", err)
	}
	if got, want := ids(list), []uuid.UUID{c1.ID, b2.ID, a2.ID, b1.ID, a1.ID}; !slices.Equal(got, want) {
		t.Errorf("all=true list = %v, want %v", got, want)
	}

	list, err = s.ListVisible(ctx, "alice", false, nil, 2)
	if err != nil {
		t.Errorf("alice, limit 2: err = %v, want nil", err)
	}
	if got, want := ids(list), []uuid.UUID{a2.ID, b1.ID}; !slices.Equal(got, want) {
		t.Errorf("alice's list with limit 2 = %v, want %v", got, want)
	}
}

func TestListVisible_CursorBoundary(t *testing.T) {
	s, pool := newStore(t)
	ctx := t.Context()
	newest := base.Add(3 * time.Hour)
	tied := base.Add(2 * time.Hour) // three of alice's notes share this exact instant
	oldest := base.Add(1 * time.Hour)
	note := func(u, author string, at time.Time) Note {
		return Note{ID: id(u), AuthorID: author, Title: "t", Body: "b", CreatedAt: at, UpdatedAt: at}
	}
	n1 := note("01900000-0000-7000-8000-000000000005", "alice", newest)
	x := note("01900000-0000-7000-8000-000000000001", "alice", tied)
	y := note("01900000-0000-7000-8000-000000000002", "alice", tied)
	z := note("01900000-0000-7000-8000-000000000004", "alice", tied)
	n5 := note("01900000-0000-7000-8000-000000000009", "alice", oldest)
	// bob's note sits inside the tie, between y and z, and alice cannot see it.
	hidden := note("01900000-0000-7000-8000-000000000003", "bob", tied)
	// Written out of order, so insertion order cannot pass for the sort.
	for _, n := range []Note{y, n5, hidden, z, n1, x} {
		seedNote(t, pool, n)
	}
	want := []uuid.UUID{n1.ID, z.ID, y.ID, x.ID, n5.ID}

	var (
		got   []uuid.UUID
		sizes []int
		after *Cursor
	)
	for page := 1; ; page++ {
		if page > 10 {
			t.Fatalf("still paging after 10 pages; collected %v", got)
		}
		list, err := s.ListVisible(ctx, "alice", false, after, 2)
		if err != nil {
			t.Fatalf("page %d: err = %v, want nil", page, err)
		}
		got = append(got, ids(list)...)
		sizes = append(sizes, len(list))
		if len(list) < 2 {
			break
		}
		last := list[len(list)-1]
		after = &Cursor{CreatedAt: last.CreatedAt, ID: last.ID}
	}
	if !slices.Equal(got, want) {
		t.Errorf("paged through %v, want %v (all five, once each, newest first)", got, want)
	}
	if !slices.Equal(sizes, []int{2, 2, 1}) {
		t.Errorf("page sizes = %v, want [2 2 1]", sizes)
	}
}

func TestDelete_CascadesShares(t *testing.T) {
	s, pool := newStore(t)
	ctx := t.Context()
	n := Note{ID: id("01900000-0000-7000-8000-00000000a001"), AuthorID: "alice",
		Title: "to delete", Body: "b", CreatedAt: base.Add(time.Hour), UpdatedAt: base}
	keep := Note{ID: id("01900000-0000-7000-8000-00000000a002"), AuthorID: "alice",
		Title: "to keep", Body: "b", CreatedAt: base, UpdatedAt: base}
	seedNote(t, pool, n)
	seedNote(t, pool, keep)
	seedShare(t, pool, n.ID, "bob")
	seedShare(t, pool, n.ID, "carol")
	seedShare(t, pool, keep.ID, "bob")

	if err := s.Delete(ctx, n.ID); err != nil {
		t.Errorf("Delete: err = %v, want nil", err)
	}

	shares, err := s.ListShares(ctx, n.ID)
	if err != nil || len(shares) != 0 {
		t.Errorf("ListShares of deleted note = %v, err = %v; want empty, nil", shares, err)
	}
	if got := countShares(t, pool, n.ID); got != 0 {
		t.Errorf("share rows of deleted note = %d, want 0", got)
	}
	if _, err := s.GetVisible(ctx, n.ID, "bob", false); !errors.Is(err, ErrNotFound) {
		t.Errorf("bob reading deleted note: err = %v, want ErrNotFound", err)
	}
	if _, err := s.GetVisible(ctx, n.ID, "alice", true); !errors.Is(err, ErrNotFound) {
		t.Errorf("deleted note with all=true: err = %v, want ErrNotFound", err)
	}
	list, err := s.ListVisible(ctx, "bob", false, nil, 10)
	if err != nil {
		t.Errorf("ListVisible for bob: err = %v, want nil", err)
	}
	if got, want := ids(list), []uuid.UUID{keep.ID}; !slices.Equal(got, want) {
		t.Errorf("bob's list after delete = %v, want %v", got, want)
	}
	if got, err := s.ListShares(ctx, keep.ID); err != nil || !slices.Equal(got, []string{"bob"}) {
		t.Errorf("ListShares of the other note = %v, err = %v; want [bob], nil", got, err)
	}
}

func TestAddShare_Idempotent(t *testing.T) {
	s, pool := newStore(t)
	ctx := t.Context()
	n := Note{ID: id("01900000-0000-7000-8000-00000000a001"), AuthorID: "alice",
		Title: "t", Body: "b", CreatedAt: base, UpdatedAt: base}
	seedNote(t, pool, n)
	first, second := base.Add(time.Minute), base.Add(2*time.Minute)

	if err := s.AddShare(ctx, n.ID, "bob", first); err != nil {
		t.Errorf("first AddShare: err = %v, want nil", err)
	}
	if err := s.AddShare(ctx, n.ID, "bob", second); err != nil {
		t.Errorf("second AddShare: err = %v, want nil", err)
	}
	if got, err := s.ListShares(ctx, n.ID); err != nil || !slices.Equal(got, []string{"bob"}) {
		t.Errorf("ListShares = %v, err = %v; want [bob], nil", got, err)
	}
	if got := countShares(t, pool, n.ID); got != 1 {
		t.Errorf("share rows = %d, want 1", got)
	}
	var at time.Time
	if err := pool.QueryRow(ctx,
		`SELECT created_at FROM note_shares WHERE note_id = $1 AND user_id = 'bob'`,
		[16]byte(n.ID)).Scan(&at); err != nil {
		t.Errorf("read bob's share: %v", err)
	} else if !at.Equal(first) {
		t.Errorf("bob's share created_at = %v, want %v (the second share must change nothing)", at, first)
	}

	// Added after bob, so insertion order and user ID order differ.
	for _, user := range []string{"carol", "aaron"} {
		if err := s.AddShare(ctx, n.ID, user, first); err != nil {
			t.Errorf("AddShare %s: err = %v, want nil", user, err)
		}
	}
	if got, err := s.ListShares(ctx, n.ID); err != nil || !slices.Equal(got, []string{"aaron", "bob", "carol"}) {
		t.Errorf("ListShares = %v, err = %v; want [aaron bob carol] (ordered by user ID), nil", got, err)
	}
	if _, err := s.GetVisible(ctx, n.ID, "bob", false); err != nil {
		t.Errorf("bob after AddShare: err = %v, want nil", err)
	}
}

func TestCheckConstraints(t *testing.T) {
	s, pool := newStore(t)
	var seq byte
	newNote := func(title, body string) Note {
		seq++
		u := uuid.MustParse("01900000-0000-7000-8000-000000000000")
		u[15] = seq
		at := base.Add(time.Duration(seq) * time.Minute)
		return Note{ID: u, AuthorID: "alice", Title: title, Body: body, CreatedAt: at, UpdatedAt: at.Add(time.Second)}
	}
	// 34,133 three-byte characters are 102,399 bytes.
	cjkBody := strings.Repeat("字", 34133)

	accept := func(t *testing.T, n Note) {
		t.Helper()
		if err := s.Insert(t.Context(), n); err != nil {
			t.Fatalf("Insert: err = %v, want nil", err)
		}
		sameNote(t, "stored row", readRow(t, pool, n.ID), n)
	}
	reject := func(t *testing.T, n Note, constraint string) {
		t.Helper()
		err := s.Insert(t.Context(), n)
		pgErr, ok := errors.AsType[*pgconn.PgError](err)
		if !ok {
			t.Fatalf("Insert: err = %v, want a wrapped *pgconn.PgError", err)
		}
		if pgErr.Code != "23514" || pgErr.ConstraintName != constraint {
			t.Errorf("Insert: code %s constraint %q, want 23514 (check_violation) on %q",
				pgErr.Code, pgErr.ConstraintName, constraint)
		}
	}

	t.Run("title_200_runes", func(t *testing.T) {
		accept(t, newNote(strings.Repeat("中", 200), "b"))
	})
	t.Run("title_201_runes", func(t *testing.T) {
		reject(t, newNote(strings.Repeat("中", 201), "b"), "notes_title_length")
	})
	t.Run("title_empty", func(t *testing.T) {
		reject(t, newNote("", "b"), "notes_title_length")
	})
	t.Run("body_102400_bytes", func(t *testing.T) {
		accept(t, newNote("t", cjkBody+"a"))
	})
	t.Run("body_102401_bytes", func(t *testing.T) {
		reject(t, newNote("t", cjkBody+"aa"), "notes_body_size")
	})
}

func TestUpdate_Missing(t *testing.T) {
	s, pool := newStore(t)
	ctx := t.Context()
	n := Note{ID: id("01900000-0000-7000-8000-00000000a001"), AuthorID: "alice",
		Title: "old", Body: "old body", CreatedAt: base, UpdatedAt: base}
	seedNote(t, pool, n)

	missing := n
	missing.ID = id("01900000-0000-7000-8000-0000000000ff")
	missing.Title = "new"
	if err := s.Update(ctx, missing); !errors.Is(err, ErrNotFound) {
		t.Errorf("missing id: err = %v, want ErrNotFound", err)
	}
	if got := readRow(t, pool, n.ID); got.Title != "old" {
		t.Errorf("existing note's title = %q after updating another id, want %q", got.Title, "old")
	}

	edit := Note{ID: n.ID, AuthorID: "mallory", Title: "new", Body: "new body",
		CreatedAt: base.Add(time.Hour), UpdatedAt: base.Add(2 * time.Hour)}
	if err := s.Update(ctx, edit); err != nil {
		t.Errorf("existing id: err = %v, want nil", err)
	}
	want := Note{ID: n.ID, AuthorID: "alice", Title: "new", Body: "new body",
		CreatedAt: base, UpdatedAt: base.Add(2 * time.Hour)}
	sameNote(t, "row after Update (author and created_at never change)", readRow(t, pool, n.ID), want)
}

// TestNotedbImportedOnlyByStore keeps the sqlc types behind store.go: no
// other file in the module, tests included, may import notedb.
func TestNotedbImportedOnlyByStore(t *testing.T) {
	const notedb = "github.com/edwardrockkuma/go-clean-notes-api/internal/note/notedb"
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatalf("module root: %v", err)
	}
	var importers []string
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if path != root && (strings.HasPrefix(d.Name(), ".") || d.Name() == "testdata") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") {
			return nil
		}
		f, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.ImportsOnly)
		if err != nil {
			return err
		}
		for _, imp := range f.Imports {
			if strings.Trim(imp.Path.Value, `"`) == notedb {
				rel, err := filepath.Rel(root, path)
				if err != nil {
					return err
				}
				importers = append(importers, filepath.ToSlash(rel))
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk module: %v", err)
	}
	if want := []string{"internal/note/store.go"}; !slices.Equal(importers, want) {
		t.Errorf("files importing notedb = %v, want %v", importers, want)
	}
}
