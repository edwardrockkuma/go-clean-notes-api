// Acceptance tests for the notes HTTP handler and its cursor (backend-harness
// ticket GCN-5): status codes and headers per spec §5, domain errors mapped to
// Problem Details per spec §7, tampered cursors answered with 400 (Review
// Focus 2), and shared_with shown to the author only.
//
// Requests go through the generated code exactly as Task 6 will mount it —
// noteapi.NewStrictHandlerWithOptions with the Handler's two error handlers,
// on a chi router via HandlerFromMux — but without the auth middleware or the
// OpenAPI validator: the test puts the auth.User into the request context
// itself. The service is a stub that records what it was called with, so
// each test can check both what the client got and what reached the
// business layer.
//
// Package note_test, like service_test.go. Top-level names here are prefixed
// or distinct from that file's (base, alice, ids, …), which shares the
// namespace.
package note_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/go-chi/chi/v5"

	"github.com/edwardrockkuma/go-clean-notes-api/internal/auth"
	"github.com/edwardrockkuma/go-clean-notes-api/internal/note"
	"github.com/edwardrockkuma/go-clean-notes-api/internal/note/noteapi"
)

// Fixed values: every run sees the same ids and instants. handlerTime has
// nanoseconds so a lossy time format would show.
var (
	handlerTime = time.Date(2026, 11, 30, 9, 15, 30, 123456789, time.UTC)
	noteID      = uuid.MustParse("019ad4c2-6b1e-7c3a-9f00-0123456789ab")
	otherNoteID = uuid.MustParse("019ad4c2-6b1e-7c3a-9f00-0123456789ac")

	userAlice = auth.User{ID: "alice-sub", Username: "alice", Roles: []string{"offline_access"}}
	userAdmin = auth.User{ID: "root-sub", Username: "admin", Roles: []string{"offline_access", "notes-admin"}}
)

// errUnstubbed is what a stub method returns when the test did not expect
// that method to be called.
var errUnstubbed = errors.New("stub: unexpected call")

// stubService records every call and answers with the function the test
// set. Requests are served synchronously by ServeHTTP, so no locking.
type stubService struct {
	calls   int
	actor   note.Actor
	id      uuid.UUID
	title   *string
	body    *string
	userID  string
	all     bool
	after   *note.Cursor
	limit   int
	create  func() (note.Note, error)
	list    func() ([]note.Note, *note.Cursor, error)
	get     func() (note.Note, error)
	update  func() (note.Note, error)
	delete  func() error
	share   func() error
	unshare func() error
}

func (s *stubService) Create(_ context.Context, a note.Actor, title, body string) (note.Note, error) {
	s.calls++
	s.actor, s.title, s.body = a, &title, &body
	if s.create == nil {
		return note.Note{}, errUnstubbed
	}
	return s.create()
}

func (s *stubService) List(_ context.Context, a note.Actor, all bool, after *note.Cursor, limit int) ([]note.Note, *note.Cursor, error) {
	s.calls++
	s.actor, s.all, s.after, s.limit = a, all, after, limit
	if s.list == nil {
		return nil, nil, errUnstubbed
	}
	return s.list()
}

func (s *stubService) Get(_ context.Context, a note.Actor, id uuid.UUID) (note.Note, error) {
	s.calls++
	s.actor, s.id = a, id
	if s.get == nil {
		return note.Note{}, errUnstubbed
	}
	return s.get()
}

func (s *stubService) Update(_ context.Context, a note.Actor, id uuid.UUID, title, body *string) (note.Note, error) {
	s.calls++
	s.actor, s.id, s.title, s.body = a, id, title, body
	if s.update == nil {
		return note.Note{}, errUnstubbed
	}
	return s.update()
}

func (s *stubService) Delete(_ context.Context, a note.Actor, id uuid.UUID) error {
	s.calls++
	s.actor, s.id = a, id
	if s.delete == nil {
		return errUnstubbed
	}
	return s.delete()
}

func (s *stubService) Share(_ context.Context, a note.Actor, id uuid.UUID, userID string) error {
	s.calls++
	s.actor, s.id, s.userID = a, id, userID
	if s.share == nil {
		return errUnstubbed
	}
	return s.share()
}

func (s *stubService) Unshare(_ context.Context, a note.Actor, id uuid.UUID, userID string) error {
	s.calls++
	s.actor, s.id, s.userID = a, id, userID
	if s.unshare == nil {
		return errUnstubbed
	}
	return s.unshare()
}

var _ note.NoteService = (*stubService)(nil)

// stubMetrics counts the events the handler reports.
type stubMetrics struct{ created, shared int }

func (m *stubMetrics) NoteCreated(context.Context) { m.created++ }
func (m *stubMetrics) NoteShared(context.Context)  { m.shared++ }

// newRouter mounts a Handler on the generated router with both of its error
// handlers.
func newRouter(svc *stubService, m *stubMetrics) http.Handler {
	h := note.NewHandler(svc, m)
	si := noteapi.NewStrictHandlerWithOptions(h, nil, noteapi.StrictHTTPServerOptions{
		RequestErrorHandlerFunc:  h.RequestErrorHandler,
		ResponseErrorHandlerFunc: h.ErrorHandler,
	})
	return noteapi.HandlerFromMux(si, chi.NewRouter())
}

// call serves one request through the generated router. user nil means no
// auth.User in the context. body "" sends no body.
func call(t *testing.T, svc *stubService, m *stubMetrics, user *auth.User, method, target, body string) *httptest.ResponseRecorder {
	t.Helper()
	router := newRouter(svc, m)

	var req *http.Request
	if body == "" {
		req = httptest.NewRequestWithContext(t.Context(), method, target, nil)
	} else {
		req = httptest.NewRequestWithContext(t.Context(), method, target, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
	}
	if user != nil {
		req = req.WithContext(auth.WithUser(req.Context(), *user))
	}
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	return rec
}

// jsonObject decodes the recorded body as a JSON object.
func jsonObject(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var got map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("body is not a JSON object: %v; status %d, body %q", err, rec.Code, rec.Body.String())
	}
	return got
}

// wantProblem checks a Problem Details response with the given status and
// returns its decoded body.
func wantProblem(t *testing.T, rec *httptest.ResponseRecorder, status int) map[string]any {
	t.Helper()
	if rec.Code != status {
		t.Fatalf("status %d, want %d; body %q", rec.Code, status, rec.Body.String())
	}
	// Result().Header is what was sent with the status line; a header set
	// after WriteHeader is not in it.
	if got := rec.Result().Header.Get("Content-Type"); got != "application/problem+json" {
		t.Errorf("Content-Type %q, want application/problem+json", got)
	}
	got := jsonObject(t, rec)
	if got["status"] != float64(status) {
		t.Errorf("problem status %v, want %d", got["status"], status)
	}
	if got["title"] != http.StatusText(status) {
		t.Errorf("problem title %v, want %q", got["title"], http.StatusText(status))
	}
	if got["type"] != "about:blank" {
		t.Errorf("problem type %v, want about:blank", got["type"])
	}
	return got
}

// sampleNote is a note alice wrote, as the service returns it.
func sampleNote(id uuid.UUID) note.Note {
	return note.Note{
		ID: id, AuthorID: "alice-sub", Title: "groceries", Body: "milk",
		CreatedAt: handlerTime, UpdatedAt: handlerTime.Add(time.Hour),
	}
}

// wantNoteJSON checks that got is n as JSON: field names, the UUID as text,
// both times to the nanosecond.
func wantNoteJSON(t *testing.T, got map[string]any, n note.Note) {
	t.Helper()
	want := map[string]string{
		"id":         n.ID.String(),
		"author_id":  n.AuthorID,
		"title":      n.Title,
		"body":       n.Body,
		"created_at": n.CreatedAt.Format(time.RFC3339Nano),
		"updated_at": n.UpdatedAt.Format(time.RFC3339Nano),
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %v, want %q", k, got[k], v)
		}
	}
}

func TestCreate(t *testing.T) {
	t.Run("201 with Location and the note", func(t *testing.T) {
		created := sampleNote(noteID)
		svc := &stubService{create: func() (note.Note, error) { return created, nil }}
		m := &stubMetrics{}

		rec := call(t, svc, m, &userAlice, http.MethodPost, "/notes", `{"title":"groceries","body":"milk"}`)

		if rec.Code != http.StatusCreated {
			t.Fatalf("status %d, want 201; body %q", rec.Code, rec.Body.String())
		}
		if got, want := rec.Result().Header.Get("Location"), "/notes/"+noteID.String(); got != want {
			t.Errorf("Location %q, want %q", got, want)
		}
		got := jsonObject(t, rec)
		wantNoteJSON(t, got, created)
		if _, ok := got["shared_with"]; ok {
			t.Errorf("shared_with present in a new note: %v", got["shared_with"])
		}
		if svc.title == nil || *svc.title != "groceries" || svc.body == nil || *svc.body != "milk" {
			t.Errorf("service got title %v body %v, want groceries / milk", svc.title, svc.body)
		}
		if want := (note.Actor{ID: "alice-sub", Admin: false}); svc.actor != want {
			t.Errorf("service got actor %+v, want %+v", svc.actor, want)
		}
		if m.created != 1 {
			t.Errorf("NoteCreated called %d times, want 1", m.created)
		}
	})

	t.Run("service error is not counted", func(t *testing.T) {
		svc := &stubService{create: func() (note.Note, error) {
			return note.Note{}, fmt.Errorf("title must be 1 to 200 characters: %w", note.ErrInvalid)
		}}
		m := &stubMetrics{}

		rec := call(t, svc, m, &userAlice, http.MethodPost, "/notes", `{"title":"","body":"milk"}`)

		wantProblem(t, rec, http.StatusBadRequest)
		if m.created != 0 {
			t.Errorf("NoteCreated called %d times after a failed create, want 0", m.created)
		}
	})

	t.Run("undecodable body is 400", func(t *testing.T) {
		svc := &stubService{create: func() (note.Note, error) { return sampleNote(noteID), nil }}

		rec := call(t, svc, &stubMetrics{}, &userAlice, http.MethodPost, "/notes", `{"title":`)

		wantProblem(t, rec, http.StatusBadRequest)
		if svc.calls != 0 {
			t.Errorf("service called %d times for a body that does not decode", svc.calls)
		}
	})

	t.Run("no user in context is 500 and reaches no service", func(t *testing.T) {
		svc := &stubService{create: func() (note.Note, error) { return sampleNote(noteID), nil }}

		rec := call(t, svc, &stubMetrics{}, nil, http.MethodPost, "/notes", `{"title":"groceries","body":"milk"}`)

		got := wantProblem(t, rec, http.StatusInternalServerError)
		if got["detail"] != "internal error" {
			t.Errorf("detail %v, want \"internal error\"", got["detail"])
		}
		if svc.calls != 0 {
			t.Errorf("service called %d times without a user", svc.calls)
		}
	})
}

func TestErrorMapping(t *testing.T) {
	// The secret is what a database error might carry; it must reach the log,
	// never the client.
	const secret = `relation "notes" column secret_payload at SELECT`
	cases := []struct {
		name       string
		err        error
		status     int
		wantDetail string
	}{
		{"not found", note.ErrNotFound, http.StatusNotFound, "note not found"},
		{"forbidden, wrapped", fmt.Errorf("authorize: %w", note.ErrForbidden), http.StatusForbidden, "forbidden"},
		{"invalid, wrapped", fmt.Errorf("title must be 1 to 200 characters: %w", note.ErrInvalid), http.StatusBadRequest, "title must be 1 to 200 characters: invalid note"},
		{"anything else", errors.New(secret), http.StatusInternalServerError, "internal error"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			svc := &stubService{get: func() (note.Note, error) { return note.Note{}, c.err }}

			rec := call(t, svc, &stubMetrics{}, &userAlice, http.MethodGet, "/notes/"+noteID.String(), "")

			got := wantProblem(t, rec, c.status)
			if got["detail"] != c.wantDetail {
				t.Errorf("detail %v, want %q", got["detail"], c.wantDetail)
			}
			if c.status == http.StatusInternalServerError {
				if body := rec.Body.String(); strings.Contains(body, "secret_payload") || strings.Contains(body, "relation") {
					t.Errorf("500 body leaks the original error: %q", body)
				}
			}
		})
	}

	// The handler has no logger parameter; it logs to slog.Default(). This
	// subtest swaps the default for one writing JSON to a buffer and restores
	// it afterwards. Safe because no test in this package runs in parallel
	// (store_test.go already relies on that for t.Setenv).
	t.Run("anything else is logged in full at error level first", func(t *testing.T) {
		rec := httptest.NewRecorder()
		var logs bytes.Buffer
		probe := &logProbe{Handler: slog.NewJSONHandler(&logs, nil), rec: rec, seen: new([]logSeen)}
		useDefaultLogger(t, probe)
		svc := &stubService{get: func() (note.Note, error) { return note.Note{}, errors.New(secret) }}
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/notes/"+noteID.String(), nil)
		req = req.WithContext(auth.WithUser(req.Context(), userAlice))

		newRouter(svc, &stubMetrics{}).ServeHTTP(rec, req)

		// One JSON object per line, in the order the probe saw them.
		var errorRecords int
		i := 0
		for line := range strings.Lines(logs.String()) {
			var record map[string]any
			if err := json.Unmarshal([]byte(line), &record); err != nil {
				t.Fatalf("log line is not JSON: %v; line %q", err, line)
			}
			if i >= len(*probe.seen) {
				t.Fatalf("log line %d was not seen by the probe: %q", i, line)
			}
			seen := (*probe.seen)[i]
			i++
			if record["level"] != "ERROR" {
				continue
			}
			errorRecords++
			if !anyValueContains(record, secret) {
				t.Errorf("error record does not carry the full error %q: %v", secret, record)
			}
			if seen.bodyLen != 0 {
				t.Errorf("error record logged after %d bytes of the response were written, want before", seen.bodyLen)
			}
			if !seen.hasUser {
				t.Errorf("error record logged without the request's context (no auth.User in it)")
			}
		}
		if errorRecords != 1 {
			t.Errorf("%d records at level ERROR, want 1; logs %q", errorRecords, logs.String())
		}
		got := wantProblem(t, rec, http.StatusInternalServerError)
		if got["detail"] != "internal error" {
			t.Errorf("detail %v, want \"internal error\"", got["detail"])
		}
	})
}

// logSeen is what logProbe noted when one record reached it.
type logSeen struct {
	bodyLen int  // response bytes already written
	hasUser bool // the record's context carries an auth.User
}

// logProbe hands every record to its JSON handler and notes, per record, how
// much of the response had been written and whether the context passed to
// slog was the request's. seen is shared by handlers derived via WithAttrs
// and WithGroup, so slog.With(...) in the handler still reaches it.
type logProbe struct {
	slog.Handler
	rec  *httptest.ResponseRecorder
	seen *[]logSeen
}

func (p *logProbe) Handle(ctx context.Context, r slog.Record) error {
	_, ok := auth.UserFrom(ctx)
	*p.seen = append(*p.seen, logSeen{bodyLen: p.rec.Body.Len(), hasUser: ok})
	return p.Handler.Handle(ctx, r)
}

func (p *logProbe) WithAttrs(attrs []slog.Attr) slog.Handler {
	return &logProbe{Handler: p.Handler.WithAttrs(attrs), rec: p.rec, seen: p.seen}
}

func (p *logProbe) WithGroup(name string) slog.Handler {
	return &logProbe{Handler: p.Handler.WithGroup(name), rec: p.rec, seen: p.seen}
}

// useDefaultLogger makes h the default slog handler for the rest of the test.
// slog.SetDefault also points the log package at h, and restoring the old
// default does not undo that, so log's output and flags are restored too.
func useDefaultLogger(t *testing.T, h slog.Handler) {
	t.Helper()
	prev, prevOut, prevFlags := slog.Default(), log.Writer(), log.Flags()
	slog.SetDefault(slog.New(h))
	t.Cleanup(func() {
		slog.SetDefault(prev)
		log.SetOutput(prevOut)
		log.SetFlags(prevFlags)
	})
}

// anyValueContains reports whether some string anywhere in v (a decoded JSON
// value) contains want.
func anyValueContains(v any, want string) bool {
	switch v := v.(type) {
	case string:
		return strings.Contains(v, want)
	case map[string]any:
		for _, e := range v {
			if anyValueContains(e, want) {
				return true
			}
		}
	case []any:
		for _, e := range v {
			if anyValueContains(e, want) {
				return true
			}
		}
	}
	return false
}

func TestCursor_Tampered(t *testing.T) {
	cases := []struct{ name, cursor string }{
		{"base64url of hello", base64.RawURLEncoding.EncodeToString([]byte("hello"))},
		{"not base64", "not base64!*"},
		{"bad time", base64.RawURLEncoding.EncodeToString([]byte("yesterday|" + noteID.String()))},
		{"bad uuid", base64.RawURLEncoding.EncodeToString([]byte(handlerTime.Format(time.RFC3339Nano) + "|not-a-uuid"))},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if _, err := note.DecodeCursor(c.cursor); !errors.Is(err, note.ErrInvalid) {
				t.Errorf("DecodeCursor(%q) error %v, want one wrapping ErrInvalid", c.cursor, err)
			}

			svc := &stubService{list: func() ([]note.Note, *note.Cursor, error) { return nil, nil, nil }}
			rec := call(t, svc, &stubMetrics{}, &userAlice, http.MethodGet, "/notes?"+url.Values{"cursor": {c.cursor}}.Encode(), "")

			wantProblem(t, rec, http.StatusBadRequest)
			if svc.calls != 0 {
				t.Errorf("service called %d times with a tampered cursor", svc.calls)
			}
		})
	}
}

func TestCursor_RoundTrip(t *testing.T) {
	cases := []struct {
		name string
		at   time.Time
	}{
		{"UTC with nanoseconds", handlerTime},
		{"other zone, trailing zero nanoseconds", time.Date(2026, 1, 2, 3, 4, 5, 120000000, time.FixedZone("UTC+8", 8*60*60))},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			in := note.Cursor{CreatedAt: c.at, ID: noteID}

			s := note.EncodeCursor(in)

			raw, err := base64.RawURLEncoding.DecodeString(s)
			if err != nil {
				t.Fatalf("EncodeCursor gave %q, not unpadded base64url: %v", s, err)
			}
			if want := c.at.Format(time.RFC3339Nano) + "|" + noteID.String(); string(raw) != want {
				t.Errorf("cursor content %q, want %q", raw, want)
			}
			out, err := note.DecodeCursor(s)
			if err != nil {
				t.Fatalf("DecodeCursor(EncodeCursor(c)): %v", err)
			}
			if out.ID != in.ID {
				t.Errorf("ID %s, want %s", out.ID, in.ID)
			}
			if !out.CreatedAt.Equal(in.CreatedAt) {
				t.Errorf("CreatedAt %s, want %s (same instant, to the nanosecond)", out.CreatedAt.Format(time.RFC3339Nano), in.CreatedAt.Format(time.RFC3339Nano))
			}
		})
	}
}

func TestGet_SharedWithOnlyForAuthor(t *testing.T) {
	cases := []struct {
		name       string
		sharedWith []string
		want       []string // nil: the field must be absent
	}{
		{"nil", nil, nil},
		{"empty", []string{}, nil},
		{"shared", []string{"bob-sub", "carol-sub"}, []string{"bob-sub", "carol-sub"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			n := sampleNote(noteID)
			n.SharedWith = c.sharedWith
			svc := &stubService{get: func() (note.Note, error) { return n, nil }}

			rec := call(t, svc, &stubMetrics{}, &userAlice, http.MethodGet, "/notes/"+noteID.String(), "")

			if rec.Code != http.StatusOK {
				t.Fatalf("status %d, want 200; body %q", rec.Code, rec.Body.String())
			}
			got := jsonObject(t, rec)
			wantNoteJSON(t, got, n)
			raw, present := got["shared_with"]
			switch {
			case c.want == nil && present:
				t.Errorf("shared_with present as %v, want the field absent", raw)
			case c.want != nil:
				list, ok := raw.([]any)
				var strs []string
				for _, v := range list {
					s, _ := v.(string)
					strs = append(strs, s)
				}
				if !ok || !slices.Equal(strs, c.want) {
					t.Errorf("shared_with %v, want %v", raw, c.want)
				}
			}
			if svc.id != noteID {
				t.Errorf("service got id %s, want %s from the path", svc.id, noteID)
			}
		})
	}
}

func TestList(t *testing.T) {
	t.Run("defaults", func(t *testing.T) {
		first, second := sampleNote(noteID), sampleNote(otherNoteID)
		svc := &stubService{list: func() ([]note.Note, *note.Cursor, error) {
			return []note.Note{first, second}, nil, nil
		}}

		rec := call(t, svc, &stubMetrics{}, &userAlice, http.MethodGet, "/notes", "")

		if rec.Code != http.StatusOK {
			t.Fatalf("status %d, want 200; body %q", rec.Code, rec.Body.String())
		}
		got := jsonObject(t, rec)
		items, _ := got["items"].([]any)
		if len(items) != 2 {
			t.Fatalf("items %v, want two notes", got["items"])
		}
		for i, want := range []note.Note{first, second} {
			obj, _ := items[i].(map[string]any)
			wantNoteJSON(t, obj, want)
		}
		if v, ok := got["next_cursor"]; ok {
			t.Errorf("next_cursor %v present on the last page", v)
		}
		if svc.all || svc.after != nil || svc.limit != 0 {
			t.Errorf("service got all=%v after=%v limit=%d, want false, nil, 0", svc.all, svc.after, svc.limit)
		}
		if want := (note.Actor{ID: "alice-sub"}); svc.actor != want {
			t.Errorf("service got actor %+v, want %+v", svc.actor, want)
		}
	})

	t.Run("empty page has an empty items array", func(t *testing.T) {
		svc := &stubService{list: func() ([]note.Note, *note.Cursor, error) { return nil, nil, nil }}

		rec := call(t, svc, &stubMetrics{}, &userAlice, http.MethodGet, "/notes", "")

		if rec.Code != http.StatusOK {
			t.Fatalf("status %d, want 200; body %q", rec.Code, rec.Body.String())
		}
		items, ok := jsonObject(t, rec)["items"].([]any)
		if !ok || len(items) != 0 {
			t.Errorf("items %q, want []", rec.Body.String())
		}
	})

	t.Run("limit, cursor and next_cursor", func(t *testing.T) {
		after := note.Cursor{CreatedAt: handlerTime, ID: otherNoteID}
		next := note.Cursor{CreatedAt: handlerTime.Add(-time.Minute), ID: noteID}
		svc := &stubService{list: func() ([]note.Note, *note.Cursor, error) {
			return []note.Note{sampleNote(noteID)}, &next, nil
		}}
		q := url.Values{"limit": {"5"}, "cursor": {note.EncodeCursor(after)}}

		rec := call(t, svc, &stubMetrics{}, &userAlice, http.MethodGet, "/notes?"+q.Encode(), "")

		if rec.Code != http.StatusOK {
			t.Fatalf("status %d, want 200; body %q", rec.Code, rec.Body.String())
		}
		if svc.limit != 5 {
			t.Errorf("service got limit %d, want 5", svc.limit)
		}
		if svc.after == nil || svc.after.ID != after.ID || !svc.after.CreatedAt.Equal(after.CreatedAt) {
			t.Errorf("service got after %+v, want %+v", svc.after, after)
		}
		if got, want := jsonObject(t, rec)["next_cursor"], note.EncodeCursor(next); got != want {
			t.Errorf("next_cursor %v, want %q", got, want)
		}
	})

	t.Run("scope=all passes all and the admin role", func(t *testing.T) {
		svc := &stubService{list: func() ([]note.Note, *note.Cursor, error) { return nil, nil, nil }}

		rec := call(t, svc, &stubMetrics{}, &userAdmin, http.MethodGet, "/notes?scope=all", "")

		if rec.Code != http.StatusOK {
			t.Fatalf("status %d, want 200; body %q", rec.Code, rec.Body.String())
		}
		if !svc.all {
			t.Error("service got all=false for scope=all")
		}
		if want := (note.Actor{ID: "root-sub", Admin: true}); svc.actor != want {
			t.Errorf("service got actor %+v, want %+v", svc.actor, want)
		}
	})

	t.Run("scope=all without the role reaches the service as a non-admin", func(t *testing.T) {
		svc := &stubService{list: func() ([]note.Note, *note.Cursor, error) { return nil, nil, note.ErrForbidden }}

		rec := call(t, svc, &stubMetrics{}, &userAlice, http.MethodGet, "/notes?scope=all", "")

		wantProblem(t, rec, http.StatusForbidden)
		if want := (note.Actor{ID: "alice-sub", Admin: false}); svc.actor != want || !svc.all {
			t.Errorf("service got actor %+v all=%v, want %+v all=true", svc.actor, svc.all, want)
		}
	})

	t.Run("unknown scope is 400", func(t *testing.T) {
		svc := &stubService{list: func() ([]note.Note, *note.Cursor, error) { return nil, nil, nil }}

		rec := call(t, svc, &stubMetrics{}, &userAdmin, http.MethodGet, "/notes?scope=everything", "")

		wantProblem(t, rec, http.StatusBadRequest)
		if svc.calls != 0 {
			t.Errorf("service called %d times for an unknown scope", svc.calls)
		}
	})
}

func TestUpdate(t *testing.T) {
	cases := []struct {
		name      string
		body      string
		wantTitle *string
		wantBody  *string
	}{
		{"title only", `{"title":"new title"}`, new("new title"), nil},
		{"body only", `{"body":"new body"}`, nil, new("new body")},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			updated := sampleNote(noteID)
			svc := &stubService{update: func() (note.Note, error) { return updated, nil }}

			rec := call(t, svc, &stubMetrics{}, &userAlice, http.MethodPatch, "/notes/"+noteID.String(), c.body)

			if rec.Code != http.StatusOK {
				t.Fatalf("status %d, want 200; body %q", rec.Code, rec.Body.String())
			}
			wantNoteJSON(t, jsonObject(t, rec), updated)
			if svc.id != noteID {
				t.Errorf("service got id %s, want %s", svc.id, noteID)
			}
			if !equalPtr(svc.title, c.wantTitle) || !equalPtr(svc.body, c.wantBody) {
				t.Errorf("service got title %v body %v, want %v / %v", deref(svc.title), deref(svc.body), deref(c.wantTitle), deref(c.wantBody))
			}
		})
	}
}

func TestDelete(t *testing.T) {
	t.Run("204", func(t *testing.T) {
		svc := &stubService{delete: func() error { return nil }}

		rec := call(t, svc, &stubMetrics{}, &userAlice, http.MethodDelete, "/notes/"+noteID.String(), "")

		if rec.Code != http.StatusNoContent {
			t.Fatalf("status %d, want 204; body %q", rec.Code, rec.Body.String())
		}
		if svc.calls != 1 || svc.id != noteID {
			t.Errorf("service called %d times with id %s, want once with %s", svc.calls, svc.id, noteID)
		}
		if want := (note.Actor{ID: "alice-sub"}); svc.actor != want {
			t.Errorf("service got actor %+v, want %+v", svc.actor, want)
		}
	})

	t.Run("service error reaches the error handler", func(t *testing.T) {
		svc := &stubService{delete: func() error { return note.ErrForbidden }}

		rec := call(t, svc, &stubMetrics{}, &userAdmin, http.MethodDelete, "/notes/"+noteID.String(), "")

		wantProblem(t, rec, http.StatusForbidden)
	})
}

func TestShare(t *testing.T) {
	t.Run("204 and counted", func(t *testing.T) {
		svc := &stubService{share: func() error { return nil }}
		m := &stubMetrics{}

		rec := call(t, svc, m, &userAlice, http.MethodPut, "/notes/"+noteID.String()+"/shares/bob-sub", "")

		if rec.Code != http.StatusNoContent {
			t.Fatalf("status %d, want 204; body %q", rec.Code, rec.Body.String())
		}
		if svc.id != noteID || svc.userID != "bob-sub" {
			t.Errorf("service got id %s user %q, want %s / bob-sub", svc.id, svc.userID, noteID)
		}
		if m.shared != 1 {
			t.Errorf("NoteShared called %d times, want 1", m.shared)
		}
	})

	t.Run("service error is not counted", func(t *testing.T) {
		svc := &stubService{share: func() error {
			return fmt.Errorf("cannot share a note with its author: %w", note.ErrInvalid)
		}}
		m := &stubMetrics{}

		rec := call(t, svc, m, &userAlice, http.MethodPut, "/notes/"+noteID.String()+"/shares/alice-sub", "")

		wantProblem(t, rec, http.StatusBadRequest)
		if m.shared != 0 {
			t.Errorf("NoteShared called %d times after a failed share, want 0", m.shared)
		}
	})
}

func TestUnshare(t *testing.T) {
	t.Run("204", func(t *testing.T) {
		svc := &stubService{unshare: func() error { return nil }}

		rec := call(t, svc, &stubMetrics{}, &userAlice, http.MethodDelete, "/notes/"+noteID.String()+"/shares/bob-sub", "")

		if rec.Code != http.StatusNoContent {
			t.Fatalf("status %d, want 204; body %q", rec.Code, rec.Body.String())
		}
		if svc.calls != 1 || svc.id != noteID || svc.userID != "bob-sub" {
			t.Errorf("service called %d times with id %s user %q, want once with %s / bob-sub", svc.calls, svc.id, svc.userID, noteID)
		}
	})

	t.Run("service error reaches the error handler", func(t *testing.T) {
		svc := &stubService{unshare: func() error { return note.ErrNotFound }}

		rec := call(t, svc, &stubMetrics{}, &userAlice, http.MethodDelete, "/notes/"+noteID.String()+"/shares/bob-sub", "")

		wantProblem(t, rec, http.StatusNotFound)
	})
}

func equalPtr(a, b *string) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func deref(p *string) string {
	if p == nil {
		return "<nil>"
	}
	return *p
}
