// Acceptance tests for run, the function that assembles the service and shuts
// it down (backend-harness ticket GCN-8): a JWKS that cannot be fetched fails
// the start before anything listens; an assembled service answers through
// every dependency it was given and returns nil once its context is cancelled
// or it is sent SIGINT or SIGTERM; a shutdown that runs out of time is
// reported, and the pool and the telemetry are closed all the same.
//
// run is called as a function, never as a process, with a getenv built from a
// map. OpenTelemetry reads the real process environment instead, so every
// test points the OTLP exporter at a port nothing listens on and caps one
// export at 100ms: spans are produced, every export fails, and no shutdown
// waits on a collector.
//
// Every test starts its own database with dbtest.New, so none of them may
// call t.Parallel (dbtest.New uses t.Setenv). run is given a database of its
// own inside that server, with no tables: the tables it serves from are the
// ones its own migration created, and every connection to that database is
// one run opened.
package main

import (
	"bufio"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/signal"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"

	"github.com/edwardrockkuma/go-clean-notes-api/internal/auth/authtest"
	"github.com/edwardrockkuma/go-clean-notes-api/internal/platform/db/dbtest"
)

const (
	// testWaitLimit bounds every wait in this file. A wait that reaches it
	// fails the test; none of them is expected to come close.
	testWaitLimit = 15 * time.Second
	// testPollEvery is the pause between two attempts of a bounded poll.
	testPollEvery = 20 * time.Millisecond
	// testDatabase is the empty database run is pointed at.
	testDatabase = "runtest"
	// testShutdownTimeout is the SHUTDOWN_TIMEOUT of the tests that expect a
	// clean shutdown, and the longest they wait for run to return.
	testShutdownTimeout = 10 * time.Second
)

var (
	// testCreatedLine matches the notes_created_total sample with value 1.
	testCreatedLine = regexp.MustCompile(`(?m)^notes_created_total(\{[^}]*\})? 1(\.0)?( |$)`)
	// testAuthFailLine matches a notes_auth_failures_total sample with a
	// reason label and value 1.
	testAuthFailLine = regexp.MustCompile(`(?m)^notes_auth_failures_total\{[^}]*reason="[^"]+"[^}]*\} 1(\.0)?( |$)`)
	// testPoolLine matches any sample of the connection pool statistics.
	testPoolLine = regexp.MustCompile(`(?m)^pgxpool_[a-z_]+(\{[^}]*\})? `)
)

// syncBuffer is an io.Writer the server's goroutines can log to while the
// test goroutine reads it.
type syncBuffer struct {
	mu  sync.Mutex
	buf strings.Builder
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// testIsolateOTel points the OTLP exporter at a port nothing listens on, caps
// one export at 100ms, blanks the SDK variables a shell could export, and
// puts the global providers back when the test ends (approximately: see
// testRestoreGlobals in the observability tests).
func testIsolateOTel(t *testing.T) {
	t.Helper()
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "http://127.0.0.1:1")
	t.Setenv("OTEL_EXPORTER_OTLP_TIMEOUT", "100")
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_TIMEOUT", "100")
	for _, k := range []string{
		"OTEL_EXPORTER_OTLP_TRACES_ENDPOINT",
		"OTEL_EXPORTER_OTLP_INSECURE",
		"OTEL_EXPORTER_OTLP_TRACES_INSECURE",
		"OTEL_TRACES_SAMPLER",
		"OTEL_TRACES_SAMPLER_ARG",
		"OTEL_METRICS_EXEMPLAR_FILTER",
		"OTEL_SERVICE_NAME",
		"OTEL_RESOURCE_ATTRIBUTES",
		"OTEL_SDK_DISABLED",
	} {
		t.Setenv(k, "")
	}
	tp, mp, prop := otel.GetTracerProvider(), otel.GetMeterProvider(), otel.GetTextMapPropagator()
	t.Cleanup(func() {
		otel.SetTracerProvider(tp)
		otel.SetMeterProvider(mp)
		otel.SetTextMapPropagator(prop)
	})
}

// testFreshDatabase creates testDatabase, empty, in the server pool is
// connected to, and returns the URL of that database.
func testFreshDatabase(t *testing.T, pool *pgxpool.Pool) string {
	t.Helper()
	if _, err := pool.Exec(t.Context(), "CREATE DATABASE "+testDatabase); err != nil {
		t.Fatalf("test setup: create database %s: %v", testDatabase, err)
	}
	u, err := url.Parse(pool.Config().ConnString())
	if err != nil {
		t.Fatalf("test setup: parse the pool's connection string: %v", err)
	}
	if u.Scheme != "postgres" && u.Scheme != "postgresql" {
		t.Fatalf("test setup: the pool's connection string has scheme %q, want a postgres URL", u.Scheme)
	}
	u.Path = "/" + testDatabase
	return u.String()
}

// testConns counts the connections open to testDatabase, asked through pool,
// which is connected to another database of the same server.
func testConns(t *testing.T, pool *pgxpool.Pool) int {
	t.Helper()
	var n int
	err := pool.QueryRow(t.Context(), "SELECT count(*) FROM pg_stat_activity WHERE datname = $1", testDatabase).Scan(&n)
	if err != nil {
		t.Fatalf("count connections to %s: %v", testDatabase, err)
	}
	return n
}

// testWantNoConns polls until no connection to testDatabase is left, and
// fails at testWaitLimit. A closed connection leaves pg_stat_activity only
// once its backend has exited, hence the poll.
func testWantNoConns(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	deadline := time.NewTimer(testWaitLimit)
	defer deadline.Stop()
	tick := time.NewTicker(testPollEvery)
	defer tick.Stop()
	for {
		n := testConns(t, pool)
		if n == 0 {
			return
		}
		select {
		case <-deadline.C:
			t.Errorf("%d connection(s) to %s still open %v after run returned, want 0", n, testDatabase, testWaitLimit)
			return
		case <-tick.C:
		}
	}
}

// testFreeAddr returns a loopback address nothing listens on: it listens on
// port 0, notes the address and closes the listener.
func testFreeAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("test setup: listen: %v", err)
	}
	addr := ln.Addr().String()
	if err := ln.Close(); err != nil {
		t.Fatalf("test setup: close the listener: %v", err)
	}
	return addr
}

// testEnv is a getenv that knows only kv.
func testEnv(kv map[string]string) func(string) string {
	return func(k string) string { return kv[k] }
}

// testStart calls run in a goroutine. done receives what run returned. When
// the test ends, run's context is cancelled and the test waits for run to be
// gone, so no run outlives its test.
func testStart(t *testing.T, getenv func(string) string, stdout io.Writer) (cancel context.CancelFunc, done <-chan error) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	result := make(chan error, 1)
	gone := make(chan struct{})
	go func() {
		defer close(gone)
		result <- run(ctx, getenv, stdout)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-gone:
		case <-time.After(testWaitLimit):
			t.Errorf("run is still running %v after its test ended", testWaitLimit)
		}
	})
	return cancel, result
}

// testWantReturn waits for run to return, at most limit, and hands back its
// error.
func testWantReturn(t *testing.T, done <-chan error, limit time.Duration) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(limit):
		t.Fatalf("run did not return within %v", limit)
		return nil
	}
}

// testClient opens a new connection for every request, so nothing of the
// test's is left connected to the server between two requests.
func testClient() *http.Client {
	return &http.Client{
		Timeout:   5 * time.Second,
		Transport: &http.Transport{DisableKeepAlives: true},
	}
}

// testDo sends one request to the server at addr and returns the status and
// the body. authz "" sends no Authorization header; body "" sends no body,
// otherwise it is sent as application/json; accept "" sends no Accept header.
func testDo(t *testing.T, method, addr, path, authz, body, accept string) (int, string) {
	t.Helper()
	var payload io.Reader
	if body != "" {
		payload = strings.NewReader(body)
	}
	req, err := http.NewRequestWithContext(t.Context(), method, "http://"+addr+path, payload)
	if err != nil {
		t.Fatalf("build %s %s: %v", method, path, err)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if authz != "" {
		req.Header.Set("Authorization", authz)
	}
	if accept != "" {
		req.Header.Set("Accept", accept)
	}
	resp, err := testClient().Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	got, err := io.ReadAll(resp.Body)
	if cerr := resp.Body.Close(); cerr != nil {
		t.Fatalf("%s %s: close body: %v", method, path, cerr)
	}
	if err != nil {
		t.Fatalf("%s %s: read body: %v", method, path, err)
	}
	return resp.StatusCode, string(got)
}

// testWaitHealthy polls GET /healthz at addr until it answers 200. It fails
// at once when run returns first, and at testWaitLimit otherwise.
func testWaitHealthy(t *testing.T, addr string, done <-chan error) {
	t.Helper()
	client := testClient()
	deadline := time.NewTimer(testWaitLimit)
	defer deadline.Stop()
	tick := time.NewTicker(testPollEvery)
	defer tick.Stop()
	for {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+addr+"/healthz", nil)
		if err != nil {
			t.Fatalf("build GET /healthz: %v", err)
		}
		if resp, err := client.Do(req); err == nil {
			status := resp.StatusCode
			if cerr := resp.Body.Close(); cerr != nil {
				t.Fatalf("GET /healthz: close body: %v", cerr)
			}
			if status == http.StatusOK {
				return
			}
		}
		select {
		case err := <-done:
			t.Fatalf("run returned (error: %v) before GET /healthz answered 200, want it to keep serving", err)
		case <-deadline.C:
			t.Fatalf("GET /healthz did not answer 200 within %v", testWaitLimit)
		case <-tick.C:
		}
	}
}

// testWantNotListening fails when addr accepts a connection.
func testWantNotListening(t *testing.T, addr string) {
	t.Helper()
	conn, err := net.DialTimeout("tcp", addr, time.Second)
	if err == nil {
		_ = conn.Close()
		t.Errorf("%s accepts connections, want nothing listening there", addr)
	}
}

// testProvider returns the global TracerProvider, which must be the SDK's:
// the one observability.Setup installed for the run now serving.
func testProvider(t *testing.T) *sdktrace.TracerProvider {
	t.Helper()
	tp, ok := otel.GetTracerProvider().(*sdktrace.TracerProvider)
	if !ok {
		t.Fatalf("global TracerProvider is %T, want *sdktrace.TracerProvider", otel.GetTracerProvider())
	}
	return tp
}

// testRecording reports whether a span started on tp records. A provider
// that was shut down hands out spans that do not.
func testRecording(t *testing.T, tp *sdktrace.TracerProvider) bool {
	t.Helper()
	_, span := tp.Tracer("main-test").Start(t.Context(), "probe")
	defer span.End()
	return span.IsRecording()
}

// testWantJWKSError checks what run returned when the JWKS was out of reach.
func testWantJWKSError(t *testing.T, err error) {
	t.Helper()
	if err == nil {
		t.Fatal("run returned nil, want an error that mentions JWKS")
	}
	if !strings.Contains(err.Error(), "JWKS") {
		t.Errorf("run returned %q, want an error that mentions JWKS", err)
	}
}

func TestRun_FailsWhenJWKSUnreachable(t *testing.T) {
	testIsolateOTel(t)
	dbURL := testFreshDatabase(t, dbtest.New(t))

	t.Run("ConnectionRefused", func(t *testing.T) {
		gone := httptest.NewServer(http.NotFoundHandler())
		base := gone.URL
		gone.Close()
		addr := testFreeAddr(t)

		_, done := testStart(t, testEnv(map[string]string{
			"DATABASE_URL":    dbURL,
			"OIDC_ISSUER_URL": base + "/realms/notes",
			"OIDC_JWKS_URL":   base + "/realms/notes/protocol/openid-connect/certs",
			"HTTP_ADDR":       addr,
		}), io.Discard)

		testWantJWKSError(t, testWantReturn(t, done, testWaitLimit))
		testWantNotListening(t, addr)
	})

	// The JWKS URL answers 404, and the handler answering it looks at
	// HTTP_ADDR while run is waiting for that answer: whatever run does
	// after the fetch fails, nothing may be listening during it.
	t.Run("NotFound", func(t *testing.T) {
		addr := testFreeAddr(t)
		probes := make(chan bool, 64)
		idp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			conn, err := net.DialTimeout("tcp", addr, time.Second)
			if err == nil {
				_ = conn.Close()
			}
			select {
			case probes <- err == nil:
			default:
			}
			http.NotFound(w, r)
		}))
		t.Cleanup(idp.Close)

		_, done := testStart(t, testEnv(map[string]string{
			"DATABASE_URL":    dbURL,
			"OIDC_ISSUER_URL": idp.URL + "/realms/notes",
			"OIDC_JWKS_URL":   idp.URL + "/realms/notes/protocol/openid-connect/certs",
			"HTTP_ADDR":       addr,
		}), io.Discard)

		testWantJWKSError(t, testWantReturn(t, done, testWaitLimit))
		testWantNotListening(t, addr)

		n := len(probes)
		if n == 0 {
			t.Error("the JWKS URL was never requested, want run to fetch it at startup")
		}
		for range n {
			if <-probes {
				t.Errorf("%s accepted a connection while the JWKS was being fetched, want run to listen only after the verifier exists", addr)
				break
			}
		}
	})
}

func TestRun_ServesAndShutsDown(t *testing.T) {
	testIsolateOTel(t)
	pool := dbtest.New(t)
	dbURL := testFreshDatabase(t, pool)
	iss := authtest.NewIssuer(t)
	addr := testFreeAddr(t)
	stdout := new(syncBuffer)

	cancel, done := testStart(t, testEnv(map[string]string{
		"DATABASE_URL":     dbURL,
		"OIDC_ISSUER_URL":  iss.IssuerURL(),
		"OIDC_JWKS_URL":    iss.JWKSURL(),
		"HTTP_ADDR":        addr,
		"SHUTDOWN_TIMEOUT": testShutdownTimeout.String(),
	}), stdout)
	testWaitHealthy(t, addr, done)

	if status, body := testDo(t, http.MethodGet, addr, "/readyz", "", "", ""); status != http.StatusOK {
		t.Errorf("GET /readyz: status %d, want 200; body %q", status, body)
	}

	// testDatabase had no tables: a 201 means run's own migration made them,
	// and the token was accepted by a verifier built from this issuer.
	token := "Bearer " + iss.Token(t, authtest.TokenOpts{})
	status, body := testDo(t, http.MethodPost, addr, "/notes", token, `{"title":"assembled","body":"by run"}`, "")
	if status != http.StatusCreated {
		t.Fatalf("POST /notes: status %d, want 201; body %q", status, body)
	}
	var created struct {
		ID    string `json:"id"`
		Title string `json:"title"`
	}
	if err := json.Unmarshal([]byte(body), &created); err != nil {
		t.Fatalf("POST /notes: body is not a note: %v; body %q", err, body)
	}
	if created.ID == "" || created.Title != "assembled" {
		t.Errorf("POST /notes returned id %q and title %q, want a non-empty id and title %q", created.ID, created.Title, "assembled")
	}
	if status, body := testDo(t, http.MethodGet, addr, "/notes/"+created.ID, token, "", ""); status != http.StatusOK {
		t.Errorf("GET /notes/%s: status %d, want 200; body %q", created.ID, status, body)
	}

	if status, body := testDo(t, http.MethodPost, addr, "/notes", "Bearer not-a-jwt", `{"title":"refused","body":"refused"}`, ""); status != http.StatusUnauthorized {
		t.Errorf("POST /notes with an invalid token: status %d, want 401; body %q", status, body)
	}

	status, metrics := testDo(t, http.MethodGet, addr, "/metrics", "", "", "application/openmetrics-text; version=1.0.0")
	if status != http.StatusOK {
		t.Fatalf("GET /metrics: status %d, want 200; body %q", status, metrics)
	}
	if !testCreatedLine.MatchString(metrics) {
		t.Errorf("/metrics has no notes_created_total sample with value 1, want the one note created above:\n%s", metrics)
	}
	if !testAuthFailLine.MatchString(metrics) {
		t.Errorf("/metrics has no notes_auth_failures_total{reason=…} sample with value 1, want the one refused token above:\n%s", metrics)
	}
	if !testPoolLine.MatchString(metrics) {
		t.Errorf("/metrics has no pgxpool_ sample, want the connection pool statistics:\n%s", metrics)
	}
	if want := `service_name="notes-api"`; !strings.Contains(metrics, want) {
		t.Errorf("/metrics has no %s:\n%s", want, metrics)
	}
	var sawCreate bool
	for line := range strings.SplitSeq(metrics, "\n") {
		if strings.HasPrefix(line, "http_server_request_duration") &&
			strings.Contains(line, `http_route="/notes"`) &&
			strings.Contains(line, `http_response_status_code="201"`) {
			sawCreate = true
			break
		}
	}
	if !sawCreate {
		t.Errorf("/metrics has no http_server_request_duration sample with http_route=\"/notes\" and status 201:\n%s", metrics)
	}

	tp := testProvider(t)
	if !testRecording(t, tp) {
		t.Fatal("a span started on the global TracerProvider does not record while run is serving, want a live provider")
	}
	if n := testConns(t, pool); n == 0 {
		t.Fatalf("no connection to %s while run is serving, want run's pool to hold at least one", testDatabase)
	}

	cancel()
	if err := testWantReturn(t, done, testShutdownTimeout); err != nil {
		t.Errorf("run returned %v after its context was cancelled, want nil", err)
	}

	testWantNotListening(t, addr)
	testWantNoConns(t, pool)
	if testRecording(t, tp) {
		t.Error("a span started on run's TracerProvider still records after run returned, want the provider shut down")
	}

	// The access log line of the POST above, written to the stdout run was
	// given, in JSON, with the trace of the request that produced it.
	var sawLog bool
	for line := range strings.SplitSeq(stdout.String(), "\n") {
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			continue
		}
		if rec["msg"] != "request" || rec["route"] != "/notes" || rec["status"] != float64(http.StatusCreated) {
			continue
		}
		sawLog = true
		if id, _ := rec["trace_id"].(string); id == "" {
			t.Errorf("the access log line of POST /notes has no trace_id: %s", line)
		}
	}
	if !sawLog {
		t.Errorf("stdout has no JSON access log line for POST /notes with status 201:\n%s", stdout.String())
	}

	// The note is a row in the database run was given: the store behind the
	// handler is the PostgreSQL one. Read last, so this connection is not
	// among the ones counted above.
	check, err := pgxpool.New(t.Context(), dbURL)
	if err != nil {
		t.Fatalf("connect to %s: %v", testDatabase, err)
	}
	defer check.Close()
	var author string
	err = check.QueryRow(t.Context(), "SELECT author_id FROM notes WHERE title = $1", "assembled").Scan(&author)
	if err != nil {
		t.Fatalf("read the created note from %s: %v, want exactly one row", testDatabase, err)
	}
	if author != authtest.DefaultSubject {
		t.Errorf("the created note's author_id is %q, want the token's subject %q", author, authtest.DefaultSubject)
	}
}

func TestRun_ShutsDownOnSignal(t *testing.T) {
	testIsolateOTel(t)
	dbURL := testFreshDatabase(t, dbtest.New(t))
	iss := authtest.NewIssuer(t)

	for _, c := range []struct {
		name string
		sig  syscall.Signal
	}{
		{"SIGINT", syscall.SIGINT},
		{"SIGTERM", syscall.SIGTERM},
	} {
		t.Run(c.name, func(t *testing.T) {
			// With this registration the signal can never take its default
			// action: a run that ignores it leaves the test binary alive
			// to fail the wait below.
			guard := make(chan os.Signal, 1)
			signal.Notify(guard, c.sig)
			t.Cleanup(func() { signal.Stop(guard) })

			addr := testFreeAddr(t)
			_, done := testStart(t, testEnv(map[string]string{
				"DATABASE_URL":     dbURL,
				"OIDC_ISSUER_URL":  iss.IssuerURL(),
				"OIDC_JWKS_URL":    iss.JWKSURL(),
				"HTTP_ADDR":        addr,
				"SHUTDOWN_TIMEOUT": testShutdownTimeout.String(),
			}), io.Discard)
			testWaitHealthy(t, addr, done)

			if err := syscall.Kill(os.Getpid(), c.sig); err != nil {
				t.Fatalf("send %s to this process: %v", c.name, err)
			}
			if err := testWantReturn(t, done, testShutdownTimeout); err != nil {
				t.Errorf("run returned %v after %s, want nil", err, c.name)
			}
			testWantNotListening(t, addr)
		})
	}
}

// A request whose body never arrives keeps its connection active, so
// srv.Shutdown cannot finish and runs into SHUTDOWN_TIMEOUT. run must return
// then, say so, and still have closed the pool and the telemetry.
func TestRun_ReportsShutdownTimeout(t *testing.T) {
	testIsolateOTel(t)
	pool := dbtest.New(t)
	dbURL := testFreshDatabase(t, pool)
	iss := authtest.NewIssuer(t)
	addr := testFreeAddr(t)

	cancel, done := testStart(t, testEnv(map[string]string{
		"DATABASE_URL":     dbURL,
		"OIDC_ISSUER_URL":  iss.IssuerURL(),
		"OIDC_JWKS_URL":    iss.JWKSURL(),
		"HTTP_ADDR":        addr,
		"SHUTDOWN_TIMEOUT": "300ms",
		// An hour, so the request below is never ended by its own deadline.
		"REQUEST_TIMEOUT": "1h",
	}), io.Discard)
	testWaitHealthy(t, addr, done)

	// The server answers "100 Continue" at the moment a handler first reads
	// the body. Reading that line proves the request is inside the handler
	// chain, blocked on a body this test never sends.
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatalf("dial %s: %v", addr, err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	if err := conn.SetDeadline(time.Now().Add(testWaitLimit)); err != nil {
		t.Fatalf("set the connection deadline: %v", err)
	}
	_, err = fmt.Fprintf(conn, "POST /notes HTTP/1.1\r\nHost: %s\r\nAuthorization: Bearer %s\r\n"+
		"Content-Type: application/json\r\nContent-Length: 64\r\nExpect: 100-continue\r\n\r\n",
		addr, iss.Token(t, authtest.TokenOpts{}))
	if err != nil {
		t.Fatalf("write the request head: %v", err)
	}
	line, err := bufio.NewReader(conn).ReadString('\n')
	if err != nil {
		t.Fatalf("read the interim response: %v (got %q)", err, line)
	}
	if got := strings.TrimSpace(line); got != "HTTP/1.1 100 Continue" {
		t.Fatalf("the server answered %q, want HTTP/1.1 100 Continue: the request must be waiting for its body", got)
	}

	tp := testProvider(t)
	if !testRecording(t, tp) {
		t.Fatal("a span started on the global TracerProvider does not record while run is serving, want a live provider")
	}
	if n := testConns(t, pool); n == 0 {
		t.Fatalf("no connection to %s while run is serving, want run's pool to hold at least one", testDatabase)
	}

	cancel()
	err = testWantReturn(t, done, testWaitLimit)
	if err == nil {
		t.Fatal("run returned nil although a request was still in flight at SHUTDOWN_TIMEOUT, want the shutdown error")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("run returned %q, want an error wrapping context.DeadlineExceeded", err)
	}

	testWantNoConns(t, pool)
	if testRecording(t, tp) {
		t.Error("a span started on run's TracerProvider still records after run returned, want the provider shut down even though srv.Shutdown failed")
	}
}
