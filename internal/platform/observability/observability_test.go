// Acceptance tests for the observability package (backend-harness ticket
// GCN-7, spec §8): log lines carry the span's trace_id and span_id; the
// business counters and notes_auth_failures_total{reason} count what they
// say; RouteTag names spans and labels the RED histogram with the chi route
// template, never the actual path; Setup installs global providers, serves
// OpenMetrics with exemplars from its own registry, and exports traces over
// OTLP gRPC to OTEL_EXPORTER_OTLP_ENDPOINT.
//
// No test talks to a real collector. Traces go to an in-memory exporter and
// metrics to a ManualReader, handed to otelhttp as options so no global is
// touched — except in the two Setup tests, whose whole subject is the
// globals; they restore them in t.Cleanup. The trace export test points the
// endpoint at a bare TCP listener and only reads the first bytes sent to it.
package observability_test

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/prometheus/client_golang/prometheus"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"

	"github.com/edwardrockkuma/go-clean-notes-api/internal/auth"
	"github.com/edwardrockkuma/go-clean-notes-api/internal/note"
	"github.com/edwardrockkuma/go-clean-notes-api/internal/platform/observability"
)

// Metrics is what the note handler reports to, and its AuthFailed fits
// server.Deps.OnAuthFail.
var (
	_ note.Metrics                                                = (*observability.Metrics)(nil)
	_ func(*observability.Metrics, context.Context, auth.Reason) = (*observability.Metrics).AuthFailed
)

const (
	// testTraceHex and testSpanHex are testTraceID and testSpanID in hex.
	testTraceHex = "0102030405060708090a0b0c0d0e0f10"
	testSpanHex  = "1112131415161718"
	// testNoteID is a note id as a client would send it.
	testNoteID = "019ad4c2-6b1e-7c3a-9f00-0123456789ab"
	// testServiceName is the serviceName the Setup tests pass.
	testServiceName = "notes-api-test"
	// testHTTP2Preface is the first thing an HTTP/2 client, and so a gRPC
	// client, sends on a new connection (RFC 9113 §3.4).
	testHTTP2Preface = "PRI * HTTP/2.0\r\n\r\nSM\r\n\r\n"
)

var (
	testTraceID = trace.TraceID{0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08, 0x09, 0x0a, 0x0b, 0x0c, 0x0d, 0x0e, 0x0f, 0x10}
	testSpanID  = trace.SpanID{0x11, 0x12, 0x13, 0x14, 0x15, 0x16, 0x17, 0x18}
)

// testSpanContext returns ctx carrying a sampled span context with
// testTraceID and testSpanID, built by hand so no SDK is involved.
func testSpanContext(ctx context.Context) context.Context {
	sc := trace.NewSpanContext(trace.SpanContextConfig{
		TraceID:    testTraceID,
		SpanID:     testSpanID,
		TraceFlags: trace.FlagsSampled,
	})
	return trace.ContextWithSpanContext(ctx, sc)
}

// testOneLine decodes the single JSON log line in buf.
func testOneLine(t *testing.T, buf *bytes.Buffer) map[string]any {
	t.Helper()
	var lines []string
	for line := range strings.SplitSeq(buf.String(), "\n") {
		if strings.TrimSpace(line) != "" {
			lines = append(lines, line)
		}
	}
	if len(lines) != 1 {
		t.Fatalf("%d log lines, want 1; log:\n%s", len(lines), buf.String())
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &m); err != nil {
		t.Fatalf("log line is not JSON: %v; line %q", err, lines[0])
	}
	return m
}

func TestLogger_AddsTraceIDs(t *testing.T) {
	t.Run("span in context: trace_id and span_id", func(t *testing.T) {
		var buf bytes.Buffer
		observability.NewLogger(&buf).InfoContext(testSpanContext(t.Context()), "with span")
		line := testOneLine(t, &buf)
		if line["msg"] != "with span" {
			t.Errorf("msg = %v, want %q", line["msg"], "with span")
		}
		if line["trace_id"] != testTraceHex {
			t.Errorf("trace_id = %v, want %s", line["trace_id"], testTraceHex)
		}
		if line["span_id"] != testSpanHex {
			t.Errorf("span_id = %v, want %s", line["span_id"], testSpanHex)
		}
	})

	t.Run("no span: neither field", func(t *testing.T) {
		var buf bytes.Buffer
		observability.NewLogger(&buf).InfoContext(t.Context(), "no span")
		line := testOneLine(t, &buf)
		if line["msg"] != "no span" {
			t.Errorf("msg = %v, want %q", line["msg"], "no span")
		}
		for _, k := range []string{"trace_id", "span_id"} {
			if v, ok := line[k]; ok {
				t.Errorf("%s = %v present on a line logged without a span", k, v)
			}
		}
	})

	t.Run("logger derived with With still adds them", func(t *testing.T) {
		var buf bytes.Buffer
		log := observability.NewLogger(&buf).With("request_id", "rid-1")
		log.InfoContext(testSpanContext(t.Context()), "derived")
		line := testOneLine(t, &buf)
		want := map[string]any{"request_id": "rid-1", "trace_id": testTraceHex, "span_id": testSpanHex}
		for k, v := range want {
			if line[k] != v {
				t.Errorf("%s = %v, want %v", k, line[k], v)
			}
		}
	})
}

// testCollect collects reader once and indexes the metrics by name.
func testCollect(t *testing.T, reader *sdkmetric.ManualReader) map[string]metricdata.Metrics {
	t.Helper()
	var rm metricdata.ResourceMetrics
	if err := reader.Collect(t.Context(), &rm); err != nil {
		t.Fatalf("collect: %v", err)
	}
	out := map[string]metricdata.Metrics{}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			out[m.Name] = m
		}
	}
	return out
}

// testInt64Counter returns the named metric as a monotonic int64 sum.
func testInt64Counter(t *testing.T, got map[string]metricdata.Metrics, name string) metricdata.Sum[int64] {
	t.Helper()
	m, ok := got[name]
	if !ok {
		t.Fatalf("no metric %q; collected %v", name, slices.Sorted(maps.Keys(got)))
	}
	sum, ok := m.Data.(metricdata.Sum[int64])
	if !ok {
		t.Fatalf("%s is %T, want metricdata.Sum[int64] (an Int64Counter)", name, m.Data)
	}
	if !sum.IsMonotonic {
		t.Errorf("%s is not monotonic, want a counter", name)
	}
	return sum
}

// testNewMetrics returns Metrics on a fresh MeterProvider and its reader.
func testNewMetrics(t *testing.T) (*observability.Metrics, *sdkmetric.ManualReader) {
	t.Helper()
	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	m, err := observability.NewMetrics(mp.Meter("observability-test"))
	if err != nil {
		t.Fatalf("NewMetrics: %v", err)
	}
	if m == nil {
		t.Fatal("NewMetrics returned nil and no error")
	}
	return m, reader
}

func TestMetrics_AuthFailedLabel(t *testing.T) {
	m, reader := testNewMetrics(t)
	ctx := t.Context()
	m.AuthFailed(ctx, auth.ReasonExpired)
	m.AuthFailed(ctx, auth.ReasonExpired)
	m.AuthFailed(ctx, auth.ReasonBadSignature)

	sum := testInt64Counter(t, testCollect(t, reader), "notes_auth_failures_total")
	got := map[string]int64{}
	for _, dp := range sum.DataPoints {
		if dp.Attributes.Len() != 1 {
			t.Errorf("data point attributes %v, want reason alone", dp.Attributes.ToSlice())
		}
		v, ok := dp.Attributes.Value("reason")
		if !ok {
			t.Errorf("data point %v has no reason attribute", dp.Attributes.ToSlice())
			continue
		}
		got[v.AsString()] += dp.Value
	}
	want := map[string]int64{"expired": 2, "bad_signature": 1}
	if !maps.Equal(got, want) {
		t.Errorf("notes_auth_failures_total by reason = %v, want %v", got, want)
	}
}

func TestMetrics_NoteCounters(t *testing.T) {
	m, reader := testNewMetrics(t)
	ctx := t.Context()
	m.NoteCreated(ctx)
	m.NoteCreated(ctx)
	m.NoteShared(ctx)

	got := testCollect(t, reader)
	for name, want := range map[string]int64{"notes_created_total": 2, "notes_shares_total": 1} {
		sum := testInt64Counter(t, got, name)
		if len(sum.DataPoints) != 1 {
			t.Errorf("%s has %d data points, want 1", name, len(sum.DataPoints))
			continue
		}
		dp := sum.DataPoints[0]
		if dp.Attributes.Len() != 0 {
			t.Errorf("%s attributes %v, want none", name, dp.Attributes.ToSlice())
		}
		if dp.Value != want {
			t.Errorf("%s = %d, want %d", name, dp.Value, want)
		}
	}
}

// copyRequest hands next a copy of the request, as httpx.Log and every other
// middleware between RouteTag and the router in internal/server do. chi then
// writes r.Pattern on the copy, so otelhttp cannot see the route itself and
// RouteTag is the only thing that can name the span — which is the
// production situation, and what keeps a RouteTag that does nothing from
// passing.
func copyRequest(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		next.ServeHTTP(w, r.WithContext(r.Context()))
	})
}

// newRouteTagRouter returns a chi router behind otelhttp and RouteTag, wired
// to its own in-memory span exporter and ManualReader.
func newRouteTagRouter() (http.Handler, *tracetest.InMemoryExporter, *sdkmetric.ManualReader) {
	spans := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(spans))
	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))

	r := chi.NewRouter()
	r.Use(
		otelhttp.NewMiddleware("observability-test", otelhttp.WithTracerProvider(tp), otelhttp.WithMeterProvider(mp)),
		observability.RouteTag,
		copyRequest,
	)
	r.Patch("/notes/{id}", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	return r, spans, reader
}

func TestRouteTag(t *testing.T) {
	cases := []struct {
		name, method, target string
		status               int
		wantSpan, wantRoute  string
	}{
		{"matched route", http.MethodPatch, "/notes/" + testNoteID, http.StatusNoContent, "PATCH /notes/{id}", "/notes/{id}"},
		{"no route matched", http.MethodGet, "/nope", http.StatusNotFound, "GET unmatched", "unmatched"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h, spans, reader := newRouteTagRouter()
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), c.method, c.target, nil))
			if rec.Code != c.status {
				t.Fatalf("status %d, want %d", rec.Code, c.status)
			}

			// WithSyncer exports when otelhttp ends the span, which is
			// before ServeHTTP returns.
			got := spans.GetSpans()
			if len(got) != 1 {
				t.Fatalf("%d spans, want 1", len(got))
			}
			if got[0].Name != c.wantSpan {
				t.Errorf("span name %q, want %q", got[0].Name, c.wantSpan)
			}
			spanAttrs := attribute.NewSet(got[0].Attributes...)
			if v, ok := spanAttrs.Value("http.route"); !ok || v.AsString() != c.wantRoute {
				t.Errorf("span http.route = %q (present %v), want %q", v.AsString(), ok, c.wantRoute)
			}

			// otelhttp records the histogram before ServeHTTP returns too.
			m, ok := testCollect(t, reader)["http.server.request.duration"]
			if !ok {
				t.Fatal("no http.server.request.duration recorded")
			}
			hist, ok := m.Data.(metricdata.Histogram[float64])
			if !ok {
				t.Fatalf("http.server.request.duration is %T, want metricdata.Histogram[float64]", m.Data)
			}
			var routes []string
			for _, dp := range hist.DataPoints {
				if v, ok := dp.Attributes.Value("http.route"); ok {
					routes = append(routes, v.AsString())
				}
				for _, kv := range dp.Attributes.ToSlice() {
					if strings.Contains(kv.Value.Emit(), testNoteID) {
						t.Errorf("metric attribute %s = %q carries the actual note id", kv.Key, kv.Value.Emit())
					}
				}
			}
			if !slices.Equal(routes, []string{c.wantRoute}) {
				t.Errorf("http.route on the duration histogram = %v, want [%s]", routes, c.wantRoute)
			}
		})
	}
}

// testIsolateOTelEnv points the OTLP exporter at endpoint and blanks every
// other SDK variable that would change what these tests see, so a shell
// that exports them cannot.
func testIsolateOTelEnv(t *testing.T, endpoint string) {
	t.Helper()
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", endpoint)
	for _, k := range []string{
		"OTEL_EXPORTER_OTLP_TRACES_ENDPOINT",
		"OTEL_EXPORTER_OTLP_INSECURE",
		"OTEL_EXPORTER_OTLP_TRACES_INSECURE",
		"OTEL_TRACES_SAMPLER",
		"OTEL_METRICS_EXEMPLAR_FILTER",
		"OTEL_SERVICE_NAME",
		"OTEL_RESOURCE_ATTRIBUTES",
		"OTEL_SDK_DISABLED",
	} {
		t.Setenv(k, "")
	}
}

// testRestoreGlobals puts the global tracer provider, meter provider and
// propagator back when the test ends. It is only approximate: the first
// otel.Set* in a process makes the default providers delegate to what was
// set, for good, so the restored default still forwards to the test's
// (by then shut down) providers. Nothing else in this package reads the
// globals.
func testRestoreGlobals(t *testing.T) {
	t.Helper()
	tp, mp, prop := otel.GetTracerProvider(), otel.GetMeterProvider(), otel.GetTextMapPropagator()
	t.Cleanup(func() {
		otel.SetTracerProvider(tp)
		otel.SetMeterProvider(mp)
		otel.SetTextMapPropagator(prop)
	})
}

// testCreatedLine matches the notes_created_total sample with value 1, with or
// without labels, and with or without an exemplar after it.
var testCreatedLine = regexp.MustCompile(`(?m)^notes_created_total(\{[^}]*\})? 1(\.0)?( |$)`)

func TestSetup_ServesOpenMetrics(t *testing.T) {
	testIsolateOTelEnv(t, "http://127.0.0.1:1")
	testRestoreGlobals(t)

	h, shutdown, err := observability.Setup(t.Context(), testServiceName)
	if err != nil {
		t.Fatalf("Setup: %v", err)
	}
	if h == nil || shutdown == nil {
		t.Fatalf("Setup returned a nil handler (%t) or a nil shutdown (%t) with no error", h == nil, shutdown == nil)
	}
	if tp := otel.GetTracerProvider(); !isSDKTracerProvider(tp) {
		t.Errorf("global TracerProvider is %T, want *sdktrace.TracerProvider", tp)
	}
	if mp := otel.GetMeterProvider(); !isSDKMeterProvider(mp) {
		t.Errorf("global MeterProvider is %T, want *sdkmetric.MeterProvider", mp)
	}

	// Recorded through the global provider under a sampled span, so the
	// sample should carry an exemplar pointing at testTraceID.
	m, err := observability.NewMetrics(otel.Meter("observability-test"))
	if err != nil {
		t.Fatalf("NewMetrics: %v", err)
	}
	m.NoteCreated(testSpanContext(t.Context()))

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/metrics", nil)
	req.Header.Set("Accept", "application/openmetrics-text; version=1.0.0")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	body := rec.Body.String()

	if rec.Code != http.StatusOK {
		t.Fatalf("status %d, want 200; body %q", rec.Code, body)
	}
	if ct := rec.Result().Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/openmetrics-text") {
		t.Errorf("Content-Type %q, want application/openmetrics-text", ct)
	}
	if !strings.HasSuffix(strings.TrimSpace(body), "# EOF") {
		t.Errorf("body does not end with the OpenMetrics # EOF marker:\n%s", body)
	}
	if !testCreatedLine.MatchString(body) {
		t.Errorf("no notes_created_total sample with value 1:\n%s", body)
	}
	if strings.Contains(body, "_total_total") {
		t.Errorf("a counter name ends in _total_total:\n%s", body)
	}
	if want := `trace_id="` + testTraceHex + `"`; !strings.Contains(body, want) {
		t.Errorf("no exemplar with %s:\n%s", want, body)
	}
	if want := `service_name="` + testServiceName + `"`; !strings.Contains(body, want) {
		t.Errorf("no %s, so serviceName did not reach the resource:\n%s", want, body)
	}

	mfs, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatalf("gather the default registry: %v", err)
	}
	for _, mf := range mfs {
		if strings.HasPrefix(mf.GetName(), "notes_") {
			t.Errorf("%s is in client_golang's default registry, want Setup's own", mf.GetName())
		}
	}

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := shutdown(ctx); err != nil {
		t.Errorf("shutdown with no spans to flush: %v", err)
	}
}

func isSDKTracerProvider(tp trace.TracerProvider) bool {
	_, ok := tp.(*sdktrace.TracerProvider)
	return ok
}

func isSDKMeterProvider(mp metric.MeterProvider) bool {
	_, ok := mp.(*sdkmetric.MeterProvider)
	return ok
}

func TestSetup_ExportsTracesOverGRPC(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	testIsolateOTelEnv(t, "http://"+ln.Addr().String())
	testRestoreGlobals(t)

	_, shutdown, err := observability.Setup(t.Context(), testServiceName)
	if err != nil {
		t.Fatalf("Setup: %v", err)
	}
	if shutdown == nil {
		t.Fatal("Setup returned a nil shutdown and no error")
	}
	_, span := otel.Tracer("observability-test").Start(t.Context(), "probe")
	span.End()

	// shutdown flushes the span. The listener speaks no gRPC, so the export
	// fails and shutdown gives up at its deadline with an error that is not
	// the subject here; only the bytes the exporter sent are.
	shutdownCtx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	var wg sync.WaitGroup
	wg.Go(func() { _ = shutdown(shutdownCtx) })
	defer func() {
		cancel()
		wg.Wait()
	}()

	deadline := time.Now().Add(5 * time.Second)
	if err := ln.(*net.TCPListener).SetDeadline(deadline); err != nil {
		t.Fatalf("set accept deadline: %v", err)
	}
	conn, err := ln.Accept()
	if err != nil {
		t.Fatalf("nothing connected to OTEL_EXPORTER_OTLP_ENDPOINT %s within 5s: %v", ln.Addr(), err)
	}
	defer func() { _ = conn.Close() }()
	if err := conn.SetReadDeadline(deadline); err != nil {
		t.Fatalf("set read deadline: %v", err)
	}
	got := make([]byte, len(testHTTP2Preface))
	if _, err := io.ReadFull(conn, got); err != nil {
		t.Fatalf("read the exporter's first bytes: %v (read %q)", err, got)
	}
	if string(got) != testHTTP2Preface {
		t.Errorf("exporter opened with %q, want the HTTP/2 preface %q that gRPC sends (OTLP over HTTP would send a request line)", got, testHTTP2Preface)
	}
}
