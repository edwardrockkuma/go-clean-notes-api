// Acceptance tests for the assembled router (backend-harness ticket GCN-6,
// spec §9's auth row): every protected operation in api/openapi.yaml refuses
// a request without a token; a presented but invalid token is a 401 whose
// Reason reaches OnAuthFail; scope=all is the service's 403; the OpenAPI
// validator checks shape and never authenticates (GHSA-r277-6w6q-xmqw); the
// public routes need no token; unknown routes and wrong methods answer with
// Problem Details; the access log carries the authenticated user.
//
// Every request goes through the handler NewServer returns — never a handler
// on its own — with a real note.Service over notetest.MemStore and a real
// auth.Verifier pointed at authtest's fake issuer. It is an internal test
// (package server) only so TestNewServer_BadSpec can hand newServer a broken
// spec; everything else uses the exported API.
package server

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"go.opentelemetry.io/otel"
	otelprom "go.opentelemetry.io/otel/exporters/prometheus"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/resource"

	"github.com/edwardrockkuma/go-clean-notes-api/api"
	"github.com/edwardrockkuma/go-clean-notes-api/internal/auth"
	"github.com/edwardrockkuma/go-clean-notes-api/internal/auth/authtest"
	"github.com/edwardrockkuma/go-clean-notes-api/internal/note"
	"github.com/edwardrockkuma/go-clean-notes-api/internal/note/notetest"
)

const (
	// testNoteID is a syntactically valid note id that names no note.
	testNoteID    = "019ad4c2-6b1e-7c3a-9f00-0123456789ab"
	testAdminRole = "notes-admin"
	// testMetricsBody is what the fake /metrics handler serves.
	testMetricsBody = "notes_fake_metric 1\n"
)

// authFails records every Reason OnAuthFail is called with.
type authFails struct {
	mu  sync.Mutex
	got []auth.Reason
}

func (f *authFails) record(_ context.Context, r auth.Reason) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.got = append(f.got, r)
}

// take returns the recorded Reasons and forgets them.
func (f *authFails) take() []auth.Reason {
	f.mu.Lock()
	defer f.mu.Unlock()
	got := f.got
	f.got = nil
	return got
}

// fakePinger answers Ping with err at once and records the deadline of the
// context it was given.
type fakePinger struct {
	mu          sync.Mutex
	err         error
	calls       int
	deadline    time.Time
	hasDeadline bool
}

func (p *fakePinger) Ping(ctx context.Context) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls++
	p.deadline, p.hasDeadline = ctx.Deadline()
	return p.err
}

func (p *fakePinger) setErr(err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.err = err
}

// countMetrics is the note.Metrics the handler reports business events to.
type countMetrics struct {
	mu              sync.Mutex
	created, shared int
}

func (m *countMetrics) NoteCreated(context.Context) { m.mu.Lock(); m.created++; m.mu.Unlock() }
func (m *countMetrics) NoteShared(context.Context)  { m.mu.Lock(); m.shared++; m.mu.Unlock() }

// fixture is one assembled server and the doubles behind it.
type fixture struct {
	h     http.Handler
	iss   *authtest.Issuer
	svc   *note.Service
	db    *fakePinger
	fails *authFails
	logs  *bytes.Buffer
}

// newDeps returns a complete Deps and the fixture its doubles belong to
// (fixture.h is left nil). RequestTimeout is an hour so no test meets it.
func newDeps(t *testing.T) (Deps, *fixture) {
	t.Helper()
	f := &fixture{
		iss:   authtest.NewIssuer(t),
		svc:   note.NewService(notetest.NewMemStore(), time.Now),
		db:    &fakePinger{},
		fails: &authFails{},
		logs:  new(bytes.Buffer),
	}
	v, err := auth.NewVerifier(t.Context(), f.iss.IssuerURL(), f.iss.JWKSURL(), authtest.DefaultAudience, &http.Client{Timeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("test setup: NewVerifier: %v", err)
	}
	d := Deps{
		Notes:    note.NewHandler(f.svc, &countMetrics{}),
		Verifier: v,
		DB:       f.db,
		Metrics: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/plain; version=0.0.4")
			_, _ = w.Write([]byte(testMetricsBody))
		}),
		OnAuthFail:     f.fails.record,
		Logger:         slog.New(slog.NewJSONHandler(f.logs, nil)),
		RequestTimeout: time.Hour,
	}
	return d, f
}

// newFixture assembles a server through NewServer.
func newFixture(t *testing.T) *fixture {
	t.Helper()
	d, f := newDeps(t)
	h, err := NewServer(d)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	if h == nil {
		t.Fatal("NewServer returned a nil handler and no error")
	}
	f.h = h
	return f
}

// token signs a valid token for subject, with roles (nil: no realm_access).
func (f *fixture) token(t *testing.T, subject string, roles ...string) string {
	t.Helper()
	return f.iss.Token(t, authtest.TokenOpts{Subject: subject, Roles: roles})
}

// do serves one request. authz "" sends no Authorization header; body ""
// sends no body, otherwise it is sent as application/json.
func (f *fixture) do(t *testing.T, method, target, authz, body string) *httptest.ResponseRecorder {
	t.Helper()
	var req *http.Request
	if body == "" {
		req = httptest.NewRequestWithContext(t.Context(), method, target, nil)
	} else {
		req = httptest.NewRequestWithContext(t.Context(), method, target, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
	}
	if authz != "" {
		req.Header.Set("Authorization", authz)
	}
	rec := httptest.NewRecorder()
	f.h.ServeHTTP(rec, req)
	return rec
}

func bearer(tok string) string { return "Bearer " + tok }

// testWantProblem checks a Problem Details response with status and returns the
// decoded body.
func testWantProblem(t *testing.T, rec *httptest.ResponseRecorder, status int) map[string]any {
	t.Helper()
	if rec.Code != status {
		t.Fatalf("status %d, want %d; body %q", rec.Code, status, rec.Body.String())
	}
	if ct := rec.Result().Header.Get("Content-Type"); ct != "application/problem+json" {
		t.Errorf("Content-Type %q, want application/problem+json; body %q", ct, rec.Body.String())
	}
	var got map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("body is not a JSON object: %v; body %q", err, rec.Body.String())
	}
	if got["status"] != float64(status) {
		t.Errorf("problem status field %v, want %d", got["status"], status)
	}
	return got
}

// testWantUnauthorized checks a 401 Problem Details with WWW-Authenticate: Bearer.
func testWantUnauthorized(t *testing.T, rec *httptest.ResponseRecorder) {
	t.Helper()
	testWantProblem(t, rec, http.StatusUnauthorized)
	if got := rec.Result().Header.Get("WWW-Authenticate"); got != "Bearer" {
		t.Errorf("WWW-Authenticate %q, want Bearer", got)
	}
}

// allNotes lists every stored note, as an admin, straight from the service.
func (f *fixture) allNotes(t *testing.T) []note.Note {
	t.Helper()
	notes, _, err := f.svc.List(t.Context(), note.Actor{ID: "test-admin", Admin: true}, true, nil, note.MaxLimit)
	if err != nil {
		t.Fatalf("list all notes: %v", err)
	}
	return notes
}

// itemIDs decodes a NotePage body and returns the ids of its items.
func itemIDs(t *testing.T, rec *httptest.ResponseRecorder) []string {
	t.Helper()
	var page struct {
		Items []struct {
			ID string `json:"id"`
		} `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil {
		t.Fatalf("body is not a note page: %v; body %q", err, rec.Body.String())
	}
	ids := make([]string, 0, len(page.Items))
	for _, it := range page.Items {
		ids = append(ids, it.ID)
	}
	return ids
}

// testAccessLines returns the JSON log lines that carry a "method" field.
func testAccessLines(t *testing.T, buf *bytes.Buffer) []map[string]any {
	t.Helper()
	var out []map[string]any
	for line := range strings.SplitSeq(buf.String(), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("log line is not JSON: %v; line %q", err, line)
		}
		if _, ok := m["method"]; ok {
			out = append(out, m)
		}
	}
	return out
}

func TestEveryProtectedOperationRequiresToken(t *testing.T) {
	doc, err := openapi3.NewLoader().LoadFromData(api.Spec)
	if err != nil {
		t.Fatalf("parse api.Spec: %v", err)
	}
	f := newFixture(t)

	// Values that satisfy the contract, so a 401 cannot be a disguised 400.
	pathValues := strings.NewReplacer("{id}", testNoteID, "{userId}", "bob-sub")
	const validBody = `{"title":"a title","body":"a body"}`

	var walked, skipped []string
	for _, path := range slices.Sorted(maps.Keys(doc.Paths.Map())) {
		item := doc.Paths.Value(path)
		for _, method := range slices.Sorted(maps.Keys(item.Operations())) {
			op := item.Operations()[method]
			// security: [] parses to a non-nil, empty list; no security
			// key at all is nil and inherits the global bearerAuth.
			if op.Security != nil && len(*op.Security) == 0 {
				skipped = append(skipped, op.OperationID)
				continue
			}
			walked = append(walked, op.OperationID)
			t.Run(op.OperationID, func(t *testing.T) {
				body := ""
				if op.RequestBody != nil {
					body = validBody
				}
				rec := f.do(t, method, pathValues.Replace(path), "", body)
				testWantUnauthorized(t, rec)
			})
		}
	}

	if len(walked) < 7 {
		t.Errorf("walked %d protected operations %v, want at least 7", len(walked), walked)
	}
	slices.Sort(skipped)
	if want := []string{"healthz", "readyz"}; !slices.Equal(skipped, want) {
		t.Errorf("skipped operations %v, want exactly %v", skipped, want)
	}
	if n := len(f.allNotes(t)); n != 0 {
		t.Errorf("%d notes stored by requests without a token, want 0", n)
	}
	if got := f.fails.take(); len(got) != 0 {
		t.Errorf("OnAuthFail called %v for requests that presented no token", got)
	}
}

func TestInvalidTokens(t *testing.T) {
	f := newFixture(t)
	cases := []struct {
		name  string
		authz string
		want  auth.Reason
	}{
		{"expired", bearer(f.iss.Token(t, authtest.TokenOpts{Expiry: time.Now().Add(-time.Hour)})), auth.ReasonExpired},
		{"bad signature", bearer(f.iss.Token(t, authtest.TokenOpts{SignWithOtherKey: true})), auth.ReasonBadSignature},
		{"wrong audience", bearer(f.iss.Token(t, authtest.TokenOpts{Audience: []string{"other"}})), auth.ReasonBadAudience},
		{"not a JWT", "Bearer not-a-jwt", auth.ReasonMalformed},
		{"not a Bearer header", "Basic dXNlcjpwYXNz", auth.ReasonMalformed},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f.fails.take()
			rec := f.do(t, http.MethodGet, "/notes", c.authz, "")
			testWantUnauthorized(t, rec)
			if got := f.fails.take(); !slices.Equal(got, []auth.Reason{c.want}) {
				t.Errorf("OnAuthFail got %v, want [%s]", got, c.want)
			}
		})
	}
}

func TestScopeAllForbiddenForUser(t *testing.T) {
	f := newFixture(t)
	alices, err := f.svc.Create(t.Context(), note.Actor{ID: "alice-sub"}, "alice's note", "body")
	if err != nil {
		t.Fatalf("test setup: create note: %v", err)
	}

	t.Run("user without notes-admin: 403", func(t *testing.T) {
		rec := f.do(t, http.MethodGet, "/notes?scope=all", bearer(f.token(t, "bob-sub")), "")
		testWantProblem(t, rec, http.StatusForbidden)
	})

	t.Run("notes-admin: 200 with everyone's notes", func(t *testing.T) {
		rec := f.do(t, http.MethodGet, "/notes?scope=all", bearer(f.token(t, "root-sub", testAdminRole)), "")
		if rec.Code != http.StatusOK {
			t.Fatalf("status %d, want 200; body %q", rec.Code, rec.Body.String())
		}
		if ids := itemIDs(t, rec); !slices.Contains(ids, alices.ID.String()) {
			t.Errorf("items %v do not include alice's note %s", ids, alices.ID)
		}
	})
}

func TestValidatorDoesNotAuthenticate(t *testing.T) {
	f := newFixture(t)
	// 300 characters breaks the contract's maxLength 200.
	badBody := `{"title":"` + strings.Repeat("標", 300) + `","body":"x"}`

	t.Run("no token, body breaks the contract: 401, not 400", func(t *testing.T) {
		rec := f.do(t, http.MethodPost, "/notes", "", badBody)
		testWantUnauthorized(t, rec)
	})

	t.Run("valid token, same body: 400", func(t *testing.T) {
		rec := f.do(t, http.MethodPost, "/notes", bearer(f.token(t, "bob-sub")), badBody)
		testWantProblem(t, rec, http.StatusBadRequest)
		if n := len(f.allNotes(t)); n != 0 {
			t.Errorf("%d notes stored from a body that breaks the contract, want 0", n)
		}
	})

	// The service clamps limit=500 to 100 and answers 200; only the
	// validator, mounted and not authenticating, turns it into a 400.
	t.Run("no token, limit out of range: 401", func(t *testing.T) {
		rec := f.do(t, http.MethodGet, "/notes?limit=500", "", "")
		testWantUnauthorized(t, rec)
	})

	t.Run("valid token, limit out of range: 400 from the validator", func(t *testing.T) {
		rec := f.do(t, http.MethodGet, "/notes?limit=500", bearer(f.token(t, "bob-sub")), "")
		testWantProblem(t, rec, http.StatusBadRequest)
	})

	t.Run("valid token, valid body: 201", func(t *testing.T) {
		rec := f.do(t, http.MethodPost, "/notes", bearer(f.token(t, "bob-sub")), `{"title":"fine","body":"fine"}`)
		if rec.Code != http.StatusCreated {
			t.Fatalf("status %d, want 201; body %q", rec.Code, rec.Body.String())
		}
	})
}

func TestBadPathParameter(t *testing.T) {
	f := newFixture(t)

	t.Run("valid token, id not a UUID: 400 problem", func(t *testing.T) {
		rec := f.do(t, http.MethodGet, "/notes/not-a-uuid", bearer(f.token(t, "bob-sub")), "")
		testWantProblem(t, rec, http.StatusBadRequest)
	})

	t.Run("no token, id not a UUID: 401", func(t *testing.T) {
		rec := f.do(t, http.MethodGet, "/notes/not-a-uuid", "", "")
		testWantUnauthorized(t, rec)
	})
}

func TestPublicRoutes(t *testing.T) {
	f := newFixture(t)

	t.Run("healthz without a token: 200", func(t *testing.T) {
		rec := f.do(t, http.MethodGet, "/healthz", "", "")
		if rec.Code != http.StatusOK {
			t.Errorf("status %d, want 200; body %q", rec.Code, rec.Body.String())
		}
	})

	t.Run("readyz when Ping succeeds: 200", func(t *testing.T) {
		f.db.setErr(nil)
		rec := f.do(t, http.MethodGet, "/readyz", "", "")
		if rec.Code != http.StatusOK {
			t.Errorf("status %d, want 200; body %q", rec.Code, rec.Body.String())
		}
	})

	t.Run("readyz when Ping fails: 503 problem, cause not shown", func(t *testing.T) {
		const secret = "dial tcp 10.9.8.7:5432: secret-cause"
		f.db.setErr(errors.New(secret))
		before := time.Now()
		rec := f.do(t, http.MethodGet, "/readyz", "", "")
		after := time.Now()

		testWantProblem(t, rec, http.StatusServiceUnavailable)
		if strings.Contains(rec.Body.String(), "secret-cause") {
			t.Errorf("503 body shows the Ping error: %q", rec.Body.String())
		}

		f.db.mu.Lock()
		calls, deadline, has := f.db.calls, f.db.deadline, f.db.hasDeadline
		f.db.mu.Unlock()
		if calls == 0 {
			t.Fatal("readyz never called Ping")
		}
		// RequestTimeout is an hour, so a deadline about 2s out is readyz's own.
		if !has {
			t.Fatal("Ping's context has no deadline")
		}
		if lo, hi := before.Add(2*time.Second), after.Add(2*time.Second); deadline.Before(lo) || deadline.After(hi) {
			t.Errorf("Ping deadline %v, want 2s after the request, between %v and %v", deadline, lo, hi)
		}
	})

	t.Run("metrics without a token: 200 from Deps.Metrics", func(t *testing.T) {
		rec := f.do(t, http.MethodGet, "/metrics", "", "")
		if rec.Code != http.StatusOK {
			t.Fatalf("status %d, want 200; body %q", rec.Code, rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), testMetricsBody) {
			t.Errorf("body %q is not the Deps.Metrics handler's", rec.Body.String())
		}
	})
}

func TestUnknownRoute(t *testing.T) {
	f := newFixture(t)

	t.Run("unknown path, no token: 404 problem", func(t *testing.T) {
		testWantProblem(t, f.do(t, http.MethodGet, "/nope", "", ""), http.StatusNotFound)
	})

	t.Run("unknown path, valid token: 404 problem", func(t *testing.T) {
		testWantProblem(t, f.do(t, http.MethodGet, "/nope", bearer(f.token(t, "bob-sub")), ""), http.StatusNotFound)
	})

	t.Run("known path, wrong method: 405 problem with Allow", func(t *testing.T) {
		rec := f.do(t, http.MethodPut, "/notes", "", "")
		testWantProblem(t, rec, http.StatusMethodNotAllowed)
		var allow []string
		for _, v := range rec.Result().Header.Values("Allow") {
			for m := range strings.SplitSeq(v, ",") {
				allow = append(allow, strings.TrimSpace(m))
			}
		}
		for _, m := range []string{http.MethodGet, http.MethodPost} {
			if !slices.Contains(allow, m) {
				t.Errorf("Allow %v does not include %s", allow, m)
			}
		}
		if slices.Contains(allow, http.MethodPut) {
			t.Errorf("Allow %v includes PUT, the method that was refused", allow)
		}
	})
}

func TestAccessLogCarriesUser(t *testing.T) {
	f := newFixture(t)
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/notes", nil)
	req.Header.Set("Authorization", bearer(f.token(t, "log-user-sub")))
	req.Header.Set("X-Request-Id", "rid-route-1")
	rec := httptest.NewRecorder()
	f.h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status %d, want 200; body %q", rec.Code, rec.Body.String())
	}
	if got := rec.Result().Header.Get("X-Request-Id"); got != "rid-route-1" {
		t.Errorf("X-Request-Id %q, want rid-route-1 echoed", got)
	}
	lines := testAccessLines(t, f.logs)
	if len(lines) != 1 {
		t.Fatalf("%d access log lines, want 1; log:\n%s", len(lines), f.logs.String())
	}
	want := map[string]any{
		"method":     "GET",
		"route":      "/notes",
		"status":     float64(http.StatusOK),
		"request_id": "rid-route-1",
		"user_id":    "log-user-sub",
	}
	for k, v := range want {
		if lines[0][k] != v {
			t.Errorf("%s = %v, want %v", k, lines[0][k], v)
		}
	}
}

func TestNewServer_BadSpec(t *testing.T) {
	cases := []struct{ name, spec string }{
		{"not YAML", "openapi: [3.0.3\npaths: {"},
		{"loads but is not a valid document", "openapi: 3.0.3\npaths: {}\n"},
		// Server.Validate checks the URL is non-empty and its braces balance,
		// but never parses it; gorillamux.NewRouter does (url.Parse rejects
		// the port), and nethttp-middleware panics on that error. Only an
		// implementation that builds the router itself first returns it.
		{"valid document whose server URL does not parse", "openapi: 3.0.3\ninfo: {title: x, version: \"1\"}\nservers: [{url: \"http://h:bad\"}]\npaths: {}\n"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			d, _ := newDeps(t)
			var (
				h   http.Handler
				err error
			)
			func() {
				defer func() {
					if v := recover(); v != nil {
						t.Fatalf("newServer panicked on a bad spec instead of returning an error: %v", v)
					}
				}()
				h, err = newServer(d, []byte(c.spec))
			}()
			if err == nil {
				t.Fatal("newServer returned no error for a bad spec")
			}
			if h != nil {
				t.Errorf("newServer returned a handler alongside the error")
			}
		})
	}
}

// testUUID matches any UUID, in either case.
var testUUID = regexp.MustCompile(`(?i)[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}`)

// TestMetricsEndpointExposesRED (backend-harness ticket GCN-7, spec §8.2):
// requests through NewServer land on otelhttp's request-duration histogram,
// labelled with the route template and the exact status code, and /metrics
// never carries an actual id from a path.
//
// otelhttp binds its meter to the global MeterProvider when NewServer builds
// the middleware, and Deps has no provider field, so the global is set before
// NewServer and put back in t.Cleanup. The provider is built here, not by
// observability.Setup, because Setup also installs an OTLP trace exporter and
// this test must not reach for a collector. resource.Empty keeps target_info
// from contributing anything the UUID check could trip on.
func TestMetricsEndpointExposesRED(t *testing.T) {
	reg := prometheus.NewRegistry()
	exp, err := otelprom.New(otelprom.WithRegisterer(reg))
	if err != nil {
		t.Fatalf("test setup: prometheus exporter: %v", err)
	}
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(exp), sdkmetric.WithResource(resource.Empty()))
	prev := otel.GetMeterProvider()
	otel.SetMeterProvider(mp)
	t.Cleanup(func() {
		otel.SetMeterProvider(prev)
		if err := mp.Shutdown(context.Background()); err != nil {
			t.Errorf("shut down the test MeterProvider: %v", err)
		}
	})

	d, f := newDeps(t)
	d.Metrics = promhttp.HandlerFor(reg, promhttp.HandlerOpts{})
	h, err := NewServer(d)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	f.h = h
	tok := bearer(f.token(t, "red-user-sub"))

	// Served synchronously through a ResponseRecorder: otelhttp has recorded
	// each request before ServeHTTP returns, and the exporter collects only
	// when /metrics is scraped below.
	if rec := f.do(t, http.MethodGet, "/notes", tok, ""); rec.Code != http.StatusOK {
		t.Fatalf("GET /notes: status %d, want 200; body %q", rec.Code, rec.Body.String())
	}
	if rec := f.do(t, http.MethodGet, "/notes/"+testNoteID, tok, ""); rec.Code != http.StatusNotFound {
		t.Fatalf("GET /notes/{id}: status %d, want 404; body %q", rec.Code, rec.Body.String())
	}
	rec := f.do(t, http.MethodGet, "/metrics", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /metrics: status %d, want 200; body %q", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()

	// durationLine reports whether a request-duration sample carries every
	// one of labels.
	durationLine := func(labels ...string) bool {
		for line := range strings.SplitSeq(body, "\n") {
			if !strings.HasPrefix(line, "http_server_request_duration") {
				continue
			}
			if !slices.ContainsFunc(labels, func(l string) bool { return !strings.Contains(line, l) }) {
				return true
			}
		}
		return false
	}
	if !strings.Contains(body, "http_server_request_duration") {
		t.Fatalf("/metrics has no http_server_request_duration:\n%s", body)
	}
	if !durationLine(`http_route="/notes"`, `http_response_status_code="200"`) {
		t.Errorf("no http_server_request_duration sample with http_route=\"/notes\" and status 200:\n%s", body)
	}
	if !durationLine(`http_route="/notes/{id}"`, `http_response_status_code="404"`) {
		t.Errorf("no http_server_request_duration sample with http_route=\"/notes/{id}\" and status 404:\n%s", body)
	}
	if ids := testUUID.FindAllString(body, -1); len(ids) != 0 {
		t.Errorf("/metrics carries actual ids %v:\n%s", ids, body)
	}
}

func TestNewServer_RejectsIncompleteDeps(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*Deps)
	}{
		{"nil Notes", func(d *Deps) { d.Notes = nil }},
		{"nil Verifier", func(d *Deps) { d.Verifier = nil }},
		{"nil DB", func(d *Deps) { d.DB = nil }},
		{"nil Metrics", func(d *Deps) { d.Metrics = nil }},
		{"nil Logger", func(d *Deps) { d.Logger = nil }},
		{"zero RequestTimeout", func(d *Deps) { d.RequestTimeout = 0 }},
		{"negative RequestTimeout", func(d *Deps) { d.RequestTimeout = -time.Second }},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			d, _ := newDeps(t)
			c.mutate(&d)
			if _, err := NewServer(d); err == nil {
				t.Error("NewServer accepted incomplete Deps")
			}
		})
	}

	t.Run("nil OnAuthFail is allowed", func(t *testing.T) {
		d, _ := newDeps(t)
		d.OnAuthFail = nil
		h, err := NewServer(d)
		if err != nil {
			t.Fatalf("NewServer with nil OnAuthFail: %v", err)
		}
		// Proves a nil OnAuthFail is not merely accepted but survives an
		// invalid token.
		rec := httptest.NewRecorder()
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/notes", nil)
		req.Header.Set("Authorization", "Bearer not-a-jwt")
		h.ServeHTTP(rec, req)
		testWantUnauthorized(t, rec)
	})
}
