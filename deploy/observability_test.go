// Acceptance tests for the observability stack (ticket GCN-10): the five
// services Task 10 adds to docker-compose.yml, the Alloy, Prometheus and Tempo
// configuration, Grafana's provisioned datasources, dashboards and alert
// rules, the notes-load Keycloak client, and the `make load` target with its
// k6 script.
//
// Like deploy_test.go, nothing here starts a container: the files are parsed
// and their fixed values compared, and the Makefile is only asked what it
// would run (make -n). Whether the stack actually works — dashboards with
// data, the jumps between logs, traces and exemplars, an alert firing — is a
// manual check in a browser after `make up` and `make load`.
//
// config.alloy and k6.js have no parser available here (the ticket allows no
// new Go dependency), so they are read with a small block splitter and with
// string checks. That splitter is a deliberately minimal hand-written reader,
// not an Alloy parser: it knows braces, quoted and raw strings and line
// comments, and nothing else.
//
// None of these tests may call t.Parallel: the make runs share the repository
// directory.
package deploy_test

import (
	"cmp"
	"encoding/json/v2"
	"fmt"
	"maps"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"go.yaml.in/yaml/v3"
)

const (
	// The fixed datasource uids. Every jump between datasources, every
	// dashboard panel and every alert rule refers to a datasource by uid;
	// without a fixed one Grafana generates its own and none of them resolve.
	promUID  = "prometheus"
	lokiUID  = "loki"
	tempoUID = "tempo"

	// exprUID is Grafana's pseudo-datasource for server-side expressions.
	exprUID = "__expr__"

	dockerSocket    = "/var/run/docker.sock"
	dockerSocketURL = "unix:///var/run/docker.sock"

	// composeServiceLabel and composeProjectLabel are the docker labels
	// compose puts on every container, as Alloy's docker discovery names them.
	composeServiceLabel = "__meta_docker_container_label_com_docker_compose_service"
	composeProjectLabel = "__meta_docker_container_label_com_docker_compose_project"

	// sampleTraceID and sampleLogLine are an access log line the way the api
	// writes it (internal/platform/httpx/middleware.go, log.go). span_id comes
	// before trace_id so a matcher that grabs the first *_id value is caught.
	sampleTraceID = "4bf92f3577b34da6a3ce929d0e0e4736"
	sampleLogLine = `{"time":"2026-12-01T05:00:00.000Z","level":"INFO","msg":"request","method":"GET","route":"/notes","status":200,"duration_ms":3,"request_id":"0193a1b2","span_id":"00f067aa0ba902b7","trace_id":"4bf92f3577b34da6a3ce929d0e0e4736","user_id":"u-1"}`

	// lokiStream is the stream selector Tempo's traces-to-logs query uses;
	// Alloy has to set the label it names.
	lokiStream = `{service="api"}`
)

var (
	observabilityImages = map[string]*regexp.Regexp{
		"alloy":      regexp.MustCompile(`^grafana/alloy:v\d+\.\d+\.\d+$`),
		"loki":       regexp.MustCompile(`^grafana/loki:\d+\.\d+\.\d+$`),
		"tempo":      regexp.MustCompile(`^grafana/tempo:\d+\.\d+\.\d+$`),
		"prometheus": regexp.MustCompile(`^prom/prometheus:v\d+\.\d+\.\d+$`),
		"grafana":    regexp.MustCompile(`^grafana/grafana:\d+\.\d+\.\d+$`),
	}
	k6Image = regexp.MustCompile(`^grafana/k6:\d+\.\d+\.\d+$`)

	// What the api exports on /metrics (otelhttp, internal/platform/
	// observability/metrics.go, otelpgx) as the OpenTelemetry Prometheus
	// exporter names it, plus the label names a query may use. Any name with
	// one of exportedPrefixes that a dashboard or rule uses must be here.
	exportedNames = []string{
		"http_server_request_duration_seconds_bucket",
		"http_server_request_duration_seconds_count",
		"http_server_request_duration_seconds_sum",
		"http_route",
		"http_response_status_code",
		"http_request_method",
		"notes_auth_failures_total",
		"notes_created_total",
		"notes_shares_total",
		"pgxpool_acquired_connections",
		"pgxpool_idle_connections",
		"pgxpool_constructing_connections",
		"pgxpool_total_connections",
		"pgxpool_max_connections",
		"pgxpool_acquires_total",
		"pgxpool_canceled_acquires_total",
		"pgxpool_empty_acquire_total",
		"pgxpool_new_connections_total",
	}
	exportedPrefixes = []string{"http_", "notes_", "pgxpool_"}

	stringLiteral = regexp.MustCompile(`"(?:[^"\\]|\\.)*"`)
	identifier    = regexp.MustCompile(`[A-Za-z_:][A-Za-z0-9_:]*`)
	rangeWindow   = regexp.MustCompile(`\[([^\]:]+)\]`)
	groupBy       = regexp.MustCompile(`\bby\s*\(([^)]*)\)`)
	fiveXX        = regexp.MustCompile(`http_response_status_code\s*=~\s*"5\.\."`)
	p95           = regexp.MustCompile(`histogram_quantile\(\s*0\.95\s*,`)
	orVectorZero  = regexp.MustCompile(`\bor\s+vector\(\s*0\s*\)`)

	alloyHeader = regexp.MustCompile(`^([A-Za-z_][\w.]*)(?:\s+"([^"]*)")?$`)

	k6Duration        = regexp.MustCompile(`duration\s*:\s*['"]3m['"]`)
	k6ChecksThreshold = regexp.MustCompile(`checks['"]?\s*:\s*\[\s*['"]rate\s*==\s*1(\.0)?['"]`)
)

func loadYAML(t *testing.T, name string, out any) {
	t.Helper()
	if err := yaml.Unmarshal(readRoot(t, name), out); err != nil {
		t.Fatalf("parse %s: %v", name, err)
	}
}

// dig walks nested YAML mappings and returns nil where a key is missing.
func dig(v any, keys ...string) any {
	for _, k := range keys {
		m, ok := v.(map[string]any)
		if !ok {
			return nil
		}
		v = m[k]
	}
	return v
}

// mounts maps each short-syntax volume's container path to its host path,
// both cleaned, with any mode such as ":ro" dropped.
func (s service) mounts() map[string]string {
	m := map[string]string{}
	for _, v := range s.Volumes {
		parts := strings.Split(fmt.Sprint(v), ":")
		if len(parts) < 2 {
			continue
		}
		m[path.Clean(parts[1])] = filepath.ToSlash(filepath.Clean(parts[0]))
	}
	return m
}

// mountedAt returns the container path the host path source is mounted at.
func (s service) mountedAt(source string) (string, bool) {
	for target, src := range s.mounts() {
		if src == source {
			return target, true
		}
	}
	return "", false
}

// ---------------------------------------------------------------------------
// docker-compose.yml
// ---------------------------------------------------------------------------

func TestObservabilityServicesAndImages(t *testing.T) {
	c := loadCompose(t)
	for _, name := range slices.Sorted(maps.Keys(observabilityImages)) {
		svc, ok := c.Services[name]
		if !ok {
			t.Errorf("docker-compose.yml has no service %q", name)
			continue
		}
		if !observabilityImages[name].MatchString(svc.Image) {
			t.Errorf("%s image = %q, want %s (an exact version, not latest)", name, svc.Image, observabilityImages[name])
		}
	}
}

func TestComposeAPIExportsTracesToAlloy(t *testing.T) {
	api := loadCompose(t).service(t, "api")
	// The api's exporter speaks OTLP over gRPC (otlptracegrpc); the http
	// scheme is what tells the SDK to connect without TLS.
	wantEnv(t, "api", api.environment(), "OTEL_EXPORTER_OTLP_ENDPOINT", "http://alloy:4317")
}

func TestComposeAlloy(t *testing.T) {
	alloy := loadCompose(t).service(t, "alloy")

	target, ok := alloy.mountedAt("deploy/alloy/config.alloy")
	if !ok {
		t.Fatalf("alloy volumes = %v, want ./deploy/alloy/config.alloy mounted", alloy.Volumes)
	}
	command := words(alloy.Command)
	if len(command) == 0 || command[0] != "run" || !slices.Contains(command, target) {
		t.Errorf("alloy command = %q, want `run … %s` (the mounted config)", command, target)
	}
	if got := alloy.mounts()[dockerSocket]; got != dockerSocket {
		t.Errorf("alloy mounts %q at %s, want the docker socket %s", got, dockerSocket, dockerSocket)
	}
}

// ---------------------------------------------------------------------------
// deploy/alloy/config.alloy
// ---------------------------------------------------------------------------

type alloyBlock struct {
	name  string // component or block name, e.g. discovery.relabel or rule
	label string // the quoted label; empty for an unlabelled block
	body  string // the text between the braces
}

// skipQuoted returns the index of the quote that closes the string opening at
// src[i]. Double-quoted strings have backslash escapes; raw (backtick) ones
// do not.
func skipQuoted(src string, i int, quote byte) int {
	for j := i + 1; j < len(src); j++ {
		switch src[j] {
		case '\\':
			if quote == '"' {
				j++
			}
		case quote:
			return j
		}
	}
	return len(src)
}

// alloyUncommented drops every // comment that is not inside a string.
func alloyUncommented(src string) string {
	var out strings.Builder
	for i := 0; i < len(src); i++ {
		switch c := src[i]; {
		case c == '"' || c == '`':
			end := min(skipQuoted(src, i, c), len(src)-1)
			out.WriteString(src[i : end+1])
			i = end
		case c == '/' && i+1 < len(src) && src[i+1] == '/':
			for i+1 < len(src) && src[i+1] != '\n' {
				i++
			}
		default:
			out.WriteByte(c)
		}
	}
	return out.String()
}

// alloyBlocks returns the top-level blocks of an uncommented Alloy fragment.
// An object literal (`values = { … }`) is not a block and is left out; the
// blocks nested inside a block are found by calling this on its body.
func alloyBlocks(t *testing.T, src string) []alloyBlock {
	t.Helper()
	var blocks []alloyBlock
	depth, start, headerStart := 0, 0, 0
	header := ""
	for i := 0; i < len(src); i++ {
		switch c := src[i]; {
		case c == '"' || c == '`':
			i = skipQuoted(src, i, c)
		case c == '{':
			if depth == 0 {
				header = strings.TrimSpace(src[headerStart:i])
				start = i + 1
			}
			depth++
		case c == '}':
			depth--
			if depth < 0 {
				t.Fatalf("config.alloy: unbalanced } at byte %d", i)
			}
			if depth == 0 {
				if m := alloyHeader.FindStringSubmatch(header); m != nil {
					blocks = append(blocks, alloyBlock{name: m[1], label: m[2], body: src[start:i]})
				}
				headerStart = i + 1
			}
		case c == '\n' && depth == 0:
			headerStart = i + 1
		}
	}
	if depth != 0 {
		t.Fatalf("config.alloy: %d unclosed {", depth)
	}
	return blocks
}

func blocksNamed(blocks []alloyBlock, name string) []alloyBlock {
	var out []alloyBlock
	for _, b := range blocks {
		if b.name == name {
			out = append(out, b)
		}
	}
	return out
}

func oneBlock(t *testing.T, blocks []alloyBlock, name string) alloyBlock {
	t.Helper()
	found := blocksNamed(blocks, name)
	if len(found) != 1 {
		t.Fatalf("config.alloy has %d %s block(s) here, want exactly one", len(found), name)
	}
	return found[0]
}

// alloyString reports whether body has a line setting name to the string value.
func alloyString(body, name, value string) bool {
	return regexp.MustCompile(`(?m)^\s*` + regexp.QuoteMeta(name) + `\s*=\s*"` + regexp.QuoteMeta(value) + `"\s*,?\s*$`).MatchString(body)
}

// alloyExprs returns the right-hand side of every `name = …` line in body.
func alloyExprs(body, name string) []string {
	re := regexp.MustCompile(`(?m)^\s*` + regexp.QuoteMeta(name) + `\s*=\s*(.+?)\s*,?\s*$`)
	var out []string
	for _, m := range re.FindAllStringSubmatch(body, -1) {
		out = append(out, m[1])
	}
	return out
}

// alloyKey reports whether body sets the key name, as an attribute or inside
// an object literal.
func alloyKey(body, name string) bool {
	return regexp.MustCompile(`(^|[\s{,])` + regexp.QuoteMeta(name) + `\s*=`).MatchString(body)
}

// wantRef fails unless attribute attr of block b refers to the export ref.
func wantRef(t *testing.T, b alloyBlock, attr, ref string) {
	t.Helper()
	re := regexp.MustCompile(`(^|[^\w.])` + regexp.QuoteMeta(ref) + `($|[^\w.])`)
	if !slices.ContainsFunc(alloyExprs(b.body, attr), re.MatchString) {
		t.Errorf("config.alloy %s %q: %s = %q, want it to refer to %s", b.name, b.label, attr, alloyExprs(b.body, attr), ref)
	}
}

func hasRule(rules []alloyBlock, sourceLabel string, ok func(alloyBlock) bool) bool {
	return slices.ContainsFunc(rules, func(r alloyBlock) bool {
		return slices.ContainsFunc(alloyExprs(r.body, "source_labels"), func(v string) bool {
			return strings.Contains(v, `"`+sourceLabel+`"`)
		}) && ok(r)
	})
}

func TestAlloyConfig(t *testing.T) {
	blocks := alloyBlocks(t, alloyUncommented(string(readRoot(t, "deploy/alloy/config.alloy"))))

	// Container logs: discovery through the docker socket, kept to the api.
	docker := oneBlock(t, blocks, "discovery.docker")
	if !alloyString(docker.body, "host", dockerSocketURL) {
		t.Errorf("discovery.docker %q does not set host = %q", docker.label, dockerSocketURL)
	}
	relabel := oneBlock(t, blocks, "discovery.relabel")
	wantRef(t, relabel, "targets", "discovery.docker."+docker.label+".targets")
	rules := blocksNamed(alloyBlocks(t, relabel.body), "rule")
	keep := func(regex string) func(alloyBlock) bool {
		return func(r alloyBlock) bool {
			return alloyString(r.body, "regex", regex) && alloyString(r.body, "action", "keep")
		}
	}
	if !hasRule(rules, composeServiceLabel, keep("api")) {
		t.Errorf("discovery.relabel %q has no rule keeping only %s = api", relabel.label, composeServiceLabel)
	}
	if !hasRule(rules, composeProjectLabel, keep("go-clean-notes-api")) {
		t.Errorf("discovery.relabel %q has no rule keeping only %s = go-clean-notes-api", relabel.label, composeProjectLabel)
	}
	if !hasRule(rules, composeServiceLabel, func(r alloyBlock) bool { return alloyString(r.body, "target_label", "service") }) {
		t.Errorf("discovery.relabel %q has no rule copying %s into the label service, which Tempo's traces-to-logs query %s selects on",
			relabel.label, composeServiceLabel, lokiStream)
	}

	process := oneBlock(t, blocks, "loki.process")
	sources := blocksNamed(blocks, "loki.source.docker")
	if len(sources) == 0 {
		t.Fatalf("config.alloy has no loki.source.docker")
	}
	for _, src := range sources {
		if !alloyString(src.body, "host", dockerSocketURL) {
			t.Errorf("loki.source.docker %q does not set host = %q", src.label, dockerSocketURL)
		}
		wantRef(t, src, "targets", "discovery.relabel."+relabel.label+".output")
		wantRef(t, src, "forward_to", "loki.process."+process.label+".receiver")
	}

	// JSON parsed, level a label, trace_id left in the line.
	stages := alloyBlocks(t, process.body)
	if js := oneBlock(t, stages, "stage.json"); !alloyKey(js.body, "level") {
		t.Errorf("loki.process %q: stage.json does not extract level", process.label)
	}
	labels := oneBlock(t, stages, "stage.labels")
	if !alloyKey(labels.body, "level") {
		t.Errorf("loki.process %q: stage.labels does not make level a label", process.label)
	}
	if alloyKey(labels.body, "trace_id") {
		t.Errorf("loki.process %q: stage.labels makes trace_id a label; it must stay in the log line", process.label)
	}
	if out := blocksNamed(stages, "stage.output"); len(out) > 0 {
		t.Errorf("loki.process %q has stage.output, which replaces the log line and drops trace_id from it", process.label)
	}
	write := oneBlock(t, blocks, "loki.write")
	wantRef(t, process, "forward_to", "loki.write."+write.label+".receiver")
	if ep := oneBlock(t, alloyBlocks(t, write.body), "endpoint"); !alloyString(ep.body, "url", "http://loki:3100/loki/api/v1/push") {
		t.Errorf("loki.write %q: endpoint url is not http://loki:3100/loki/api/v1/push", write.label)
	}

	// Traces: OTLP gRPC in, OTLP gRPC out to Tempo.
	receiver := oneBlock(t, blocks, "otelcol.receiver.otlp")
	inner := alloyBlocks(t, receiver.body)
	if grpc := oneBlock(t, inner, "grpc"); !alloyString(grpc.body, "endpoint", "0.0.0.0:4317") {
		t.Errorf("otelcol.receiver.otlp %q: grpc endpoint is not 0.0.0.0:4317", receiver.label)
	}
	exporter := oneBlock(t, blocks, "otelcol.exporter.otlp")
	wantRef(t, oneBlock(t, inner, "output"), "traces", "otelcol.exporter.otlp."+exporter.label+".input")
	client := oneBlock(t, alloyBlocks(t, exporter.body), "client")
	if !alloyString(client.body, "endpoint", "tempo:4317") {
		t.Errorf("otelcol.exporter.otlp %q: client endpoint is not tempo:4317", exporter.label)
	}
	if tls := oneBlock(t, alloyBlocks(t, client.body), "tls"); !slices.Contains(alloyExprs(tls.body, "insecure"), "true") {
		t.Errorf("otelcol.exporter.otlp %q: client tls does not set insecure = true (Tempo listens without TLS)", exporter.label)
	}
}

// ---------------------------------------------------------------------------
// Prometheus and Tempo
// ---------------------------------------------------------------------------

type prometheusConfig struct {
	Global struct {
		ScrapeInterval string `yaml:"scrape_interval"`
	} `yaml:"global"`
	ScrapeConfigs []struct {
		JobName        string `yaml:"job_name"`
		MetricsPath    string `yaml:"metrics_path"`
		ScrapeInterval string `yaml:"scrape_interval"`
		StaticConfigs  []struct {
			Targets []string `yaml:"targets"`
		} `yaml:"static_configs"`
	} `yaml:"scrape_configs"`
}

// apiScrapeJob returns the Prometheus job that scrapes api:8080, its metrics
// path and its effective scrape interval. It fails unless exactly one job does.
func apiScrapeJob(t *testing.T) (job, metricsPath, interval string) {
	t.Helper()
	var cfg prometheusConfig
	loadYAML(t, "deploy/prometheus/prometheus.yml", &cfg)
	var found []string
	for _, sc := range cfg.ScrapeConfigs {
		for _, st := range sc.StaticConfigs {
			if slices.Contains(st.Targets, "api:8080") {
				found = append(found, sc.JobName)
				job, metricsPath = sc.JobName, sc.MetricsPath
				// Prometheus's own default is one minute.
				interval = cmp.Or(sc.ScrapeInterval, cfg.Global.ScrapeInterval, "1m")
			}
		}
	}
	if len(found) != 1 {
		t.Fatalf("prometheus.yml: jobs scraping api:8080 = %q, want exactly one", found)
	}
	return job, metricsPath, interval
}

func TestPrometheusScrapesAPI(t *testing.T) {
	prom := loadCompose(t).service(t, "prometheus")
	target, ok := prom.mountedAt("deploy/prometheus/prometheus.yml")
	if !ok {
		t.Fatalf("prometheus volumes = %v, want ./deploy/prometheus/prometheus.yml mounted", prom.Volumes)
	}
	command := words(prom.Command)
	if !slices.Contains(command, "--config.file="+target) {
		t.Errorf("prometheus command = %q, want --config.file=%s", command, target)
	}
	if !slices.ContainsFunc(command, func(w string) bool {
		flags, ok := strings.CutPrefix(w, "--enable-feature=")
		return ok && slices.Contains(strings.Split(flags, ","), "exemplar-storage")
	}) {
		t.Errorf("prometheus command = %q, want --enable-feature=exemplar-storage", command)
	}

	job, metricsPath, interval := apiScrapeJob(t)
	if job != "notes-api" {
		t.Errorf("prometheus.yml: the job scraping api:8080 is %q, want notes-api", job)
	}
	if metricsPath != "" && metricsPath != "/metrics" {
		t.Errorf("prometheus.yml: job %s metrics_path = %q, want /metrics", job, metricsPath)
	}
	d, err := time.ParseDuration(interval)
	if err != nil || d > 15*time.Second {
		t.Errorf("prometheus.yml: job %s scrapes every %q, want 15s or less so a 1m rate() has samples to work on", job, interval)
	}
}

func TestTempoConfig(t *testing.T) {
	tempo := loadCompose(t).service(t, "tempo")
	target, ok := tempo.mountedAt("deploy/tempo/tempo.yaml")
	if !ok {
		t.Fatalf("tempo volumes = %v, want ./deploy/tempo/tempo.yaml mounted", tempo.Volumes)
	}
	command := words(tempo.Command)
	if !slices.Contains(command, "-config.file="+target) && !slices.Contains(command, "--config.file="+target) {
		t.Errorf("tempo command = %q, want -config.file=%s", command, target)
	}

	var cfg map[string]any
	loadYAML(t, "deploy/tempo/tempo.yaml", &cfg)
	if got := dig(cfg, "server", "http_listen_port"); got != 3200 {
		t.Errorf("tempo.yaml server.http_listen_port = %v, want 3200 (the Grafana datasource's port)", got)
	}
	if got := dig(cfg, "distributor", "receivers", "otlp", "protocols", "grpc", "endpoint"); got != "0.0.0.0:4317" {
		t.Errorf("tempo.yaml distributor OTLP gRPC endpoint = %v, want 0.0.0.0:4317 (Alloy sends to tempo:4317)", got)
	}
	if got := dig(cfg, "storage", "trace", "backend"); got != "local" {
		t.Errorf("tempo.yaml storage.trace.backend = %v, want local", got)
	}
}

// ---------------------------------------------------------------------------
// Grafana: compose, datasources
// ---------------------------------------------------------------------------

func TestComposeGrafana(t *testing.T) {
	g := loadCompose(t).service(t, "grafana")

	if !g.hasPort("3000:3000") {
		t.Errorf("grafana ports = %v, want 3000:3000", g.Ports)
	}
	if target, _ := g.mountedAt("deploy/grafana/provisioning"); target != "/etc/grafana/provisioning" {
		t.Errorf("grafana mounts ./deploy/grafana/provisioning at %q, want /etc/grafana/provisioning", target)
	}
	dashboards, ok := g.mountedAt("deploy/grafana/dashboards")
	if !ok {
		t.Fatalf("grafana volumes = %v, want ./deploy/grafana/dashboards mounted", g.Volumes)
	}

	var cfg struct {
		Providers []struct {
			Type    string `yaml:"type"`
			Options struct {
				Path string `yaml:"path"`
			} `yaml:"options"`
		} `yaml:"providers"`
	}
	loadYAML(t, "deploy/grafana/provisioning/dashboards/dashboards.yaml", &cfg)
	if !slices.ContainsFunc(cfg.Providers, func(p struct {
		Type    string `yaml:"type"`
		Options struct {
			Path string `yaml:"path"`
		} `yaml:"options"`
	}) bool {
		return (p.Type == "" || p.Type == "file") && path.Clean(p.Options.Path) == dashboards
	}) {
		t.Errorf("dashboards.yaml has no file provider reading %s, where compose mounts ./deploy/grafana/dashboards: %+v", dashboards, cfg.Providers)
	}
}

type datasource struct {
	Name     string `yaml:"name"`
	Type     string `yaml:"type"`
	UID      string `yaml:"uid"`
	URL      string `yaml:"url"`
	JSONData struct {
		DerivedFields []struct {
			Name          string `yaml:"name"`
			MatcherType   string `yaml:"matcherType"`
			MatcherRegex  string `yaml:"matcherRegex"`
			URL           string `yaml:"url"`
			DatasourceUID string `yaml:"datasourceUid"`
		} `yaml:"derivedFields"`
		TracesToLogsV2 struct {
			DatasourceUID string `yaml:"datasourceUid"`
			CustomQuery   bool   `yaml:"customQuery"`
			Query         string `yaml:"query"`
		} `yaml:"tracesToLogsV2"`
		ExemplarTraceIDDestinations []struct {
			Name          string `yaml:"name"`
			DatasourceUID string `yaml:"datasourceUid"`
		} `yaml:"exemplarTraceIdDestinations"`
	} `yaml:"jsonData"`
}

// loadDatasources returns the provisioned datasources by uid.
func loadDatasources(t *testing.T) map[string]datasource {
	t.Helper()
	var cfg struct {
		Datasources []datasource `yaml:"datasources"`
	}
	loadYAML(t, "deploy/grafana/provisioning/datasources/datasources.yaml", &cfg)
	byUID := map[string]datasource{}
	for _, ds := range cfg.Datasources {
		if _, dup := byUID[ds.UID]; dup {
			t.Errorf("datasources.yaml has two datasources with uid %q", ds.UID)
		}
		byUID[ds.UID] = ds
	}
	return byUID
}

func TestGrafanaDatasources(t *testing.T) {
	ds := loadDatasources(t)
	for uid, want := range map[string]struct{ typ, url string }{
		promUID:  {"prometheus", "http://prometheus:9090"},
		lokiUID:  {"loki", "http://loki:3100"},
		tempoUID: {"tempo", "http://tempo:3200"},
	} {
		got, ok := ds[uid]
		if !ok || got.Type != want.typ || got.URL != want.url {
			t.Errorf("datasource uid %q: type %q, url %q (present: %v); want type %q, url %q", uid, got.Type, got.URL, ok, want.typ, want.url)
		}
	}

	// Prometheus: an exemplar's trace_id opens the trace in Tempo.
	if !slices.ContainsFunc(ds[promUID].JSONData.ExemplarTraceIDDestinations, func(d struct {
		Name          string `yaml:"name"`
		DatasourceUID string `yaml:"datasourceUid"`
	}) bool {
		return d.Name == "trace_id" && d.DatasourceUID == tempoUID
	}) {
		t.Errorf("prometheus datasource has no exemplarTraceIdDestinations entry {name: trace_id, datasourceUid: %s}: %+v",
			tempoUID, ds[promUID].JSONData.ExemplarTraceIDDestinations)
	}

	// Loki: the trace_id in a log line opens the trace in Tempo. Grafana
	// expands $VAR in provisioning files, so a literal ${…} is written $${…}.
	var linked bool
	for _, f := range ds[lokiUID].JSONData.DerivedFields {
		if f.DatasourceUID != tempoUID {
			continue
		}
		if f.MatcherType != "" && f.MatcherType != "regex" {
			t.Errorf("loki derived field %q matcherType = %q, want regex", f.Name, f.MatcherType)
			continue
		}
		re, err := regexp.Compile(f.MatcherRegex)
		if err != nil {
			t.Errorf("loki derived field %q matcherRegex %q: %v", f.Name, f.MatcherRegex, err)
			continue
		}
		if m := re.FindStringSubmatch(sampleLogLine); len(m) < 2 || m[1] != sampleTraceID {
			t.Errorf("loki derived field %q matcherRegex %q captures %q from an access log line, want its trace_id %s", f.Name, f.MatcherRegex, m, sampleTraceID)
			continue
		}
		if f.URL != "$${__value.raw}" {
			t.Errorf("loki derived field %q url = %q, want $${__value.raw}", f.Name, f.URL)
			continue
		}
		linked = true
	}
	if !linked {
		t.Errorf("loki datasource has no working derived field linking trace_id to datasource %s", tempoUID)
	}

	// Tempo: a trace lists the Loki lines carrying its id.
	l := ds[tempoUID].JSONData.TracesToLogsV2
	if l.DatasourceUID != lokiUID || !l.CustomQuery ||
		!strings.Contains(l.Query, lokiStream) || !strings.Contains(l.Query, "$${__trace.traceId}") {
		t.Errorf("tempo tracesToLogsV2 = %+v, want datasourceUid %s, customQuery true and a query on %s containing $${__trace.traceId}",
			l, lokiUID, lokiStream)
	}
}

// ---------------------------------------------------------------------------
// Grafana: dashboards
// ---------------------------------------------------------------------------

type datasourceRef struct {
	Type string `json:"type"`
	UID  string `json:"uid"`
}

func (r *datasourceRef) uid() string {
	if r == nil {
		return ""
	}
	return r.UID
}

type panelTarget struct {
	Expr       string         `json:"expr"`
	Exemplar   bool           `json:"exemplar"`
	Datasource *datasourceRef `json:"datasource"`
}

type panel struct {
	Title       string         `json:"title"`
	Type        string         `json:"type"`
	Datasource  *datasourceRef `json:"datasource"`
	Targets     []panelTarget  `json:"targets"`
	FieldConfig struct {
		Defaults struct {
			Custom struct {
				Stacking struct {
					Mode string `json:"mode"`
				} `json:"stacking"`
			} `json:"custom"`
		} `json:"defaults"`
	} `json:"fieldConfig"`
	Panels []panel `json:"panels"` // a collapsed row's panels
}

type dashboard struct {
	UID    string  `json:"uid"`
	Title  string  `json:"title"`
	Panels []panel `json:"panels"`
}

func loadDashboard(t *testing.T, name string) dashboard {
	t.Helper()
	var d dashboard
	file := "deploy/grafana/dashboards/" + name
	if err := json.Unmarshal(readRoot(t, file), &d); err != nil {
		t.Fatalf("parse %s: %v", file, err)
	}
	return d
}

// allPanels flattens collapsed rows.
func allPanels(panels []panel) []panel {
	var out []panel
	for _, p := range panels {
		out = append(out, p)
		out = append(out, allPanels(p.Panels)...)
	}
	return out
}

// query is one panel target with the datasource it effectively uses.
type query struct {
	expr     string
	exemplar bool
	uid      string
}

func (p panel) queries() []query {
	var out []query
	for _, tg := range p.Targets {
		out = append(out, query{tg.Expr, tg.Exemplar, cmp.Or(tg.Datasource.uid(), p.Datasource.uid())})
	}
	return out
}

func (d dashboard) queries() []query {
	var out []query
	for _, p := range allPanels(d.Panels) {
		out = append(out, p.queries()...)
	}
	return out
}

// metricTokens returns the identifiers of a PromQL expression, string
// literals removed.
func metricTokens(expr string) []string {
	return identifier.FindAllString(stringLiteral.ReplaceAllString(expr, `""`), -1)
}

func uses(expr, name string) bool { return slices.Contains(metricTokens(expr), name) }

func groupedBy(expr, label string) bool {
	for _, m := range groupBy.FindAllStringSubmatch(expr, -1) {
		for l := range strings.SplitSeq(m[1], ",") {
			if strings.TrimSpace(l) == label {
				return true
			}
		}
	}
	return false
}

func windows(expr string) []string {
	var out []string
	for _, m := range rangeWindow.FindAllStringSubmatch(expr, -1) {
		out = append(out, strings.TrimSpace(m[1]))
	}
	return out
}

func allWindows(expr, want string) bool {
	w := windows(expr)
	return len(w) > 0 && !slices.ContainsFunc(w, func(s string) bool { return s != want })
}

func exprs(qs []query) []string {
	var out []string
	for _, q := range qs {
		out = append(out, q.expr)
	}
	return out
}

func TestDashboardAPIOverview(t *testing.T) {
	d := loadDashboard(t, "api-overview.json")
	if d.UID != "api-overview" || d.Title != "API 總覽" {
		t.Errorf("api-overview.json uid %q, title %q; want api-overview, API 總覽", d.UID, d.Title)
	}
	qs := d.queries()
	if len(qs) == 0 {
		t.Fatalf("api-overview.json has no queries")
	}
	for _, q := range qs {
		if q.uid != promUID {
			t.Errorf("api-overview.json query %q uses datasource %q, want %s", q.expr, q.uid, promUID)
		}
	}
	want := func(what string, ok func(query) bool) {
		t.Helper()
		if !slices.ContainsFunc(qs, ok) {
			t.Errorf("api-overview.json has no %s; its queries:\n  %s", what, strings.Join(exprs(qs), "\n  "))
		}
	}
	want("request rate per route (rate of http_server_request_duration_seconds_count by http_route)", func(q query) bool {
		return uses(q.expr, "http_server_request_duration_seconds_count") && strings.Contains(q.expr, "rate(") &&
			groupedBy(q.expr, "http_route") && !fiveXX.MatchString(q.expr)
	})
	want(`5xx ratio per route (http_response_status_code=~"5.." divided by all, by http_route)`, func(q query) bool {
		return uses(q.expr, "http_server_request_duration_seconds_count") && fiveXX.MatchString(q.expr) &&
			strings.Contains(q.expr, "/") && groupedBy(q.expr, "http_route")
	})
	want("p95 latency per route with exemplars (histogram_quantile(0.95, … by (le, http_route)), exemplar: true)", func(q query) bool {
		return p95.MatchString(q.expr) && uses(q.expr, "http_server_request_duration_seconds_bucket") &&
			groupedBy(q.expr, "le") && groupedBy(q.expr, "http_route") && q.exemplar
	})
	want("connections in use (pgxpool_acquired_connections)", func(q query) bool {
		return uses(q.expr, "pgxpool_acquired_connections")
	})
	want("idle connections (pgxpool_idle_connections)", func(q query) bool {
		return uses(q.expr, "pgxpool_idle_connections")
	})
	want("acquires that had to wait (rate of pgxpool_empty_acquire_total)", func(q query) bool {
		return uses(q.expr, "pgxpool_empty_acquire_total") && strings.Contains(q.expr, "rate(")
	})
}

func TestDashboardAuth(t *testing.T) {
	d := loadDashboard(t, "auth.json")
	if d.UID != "auth" || d.Title != "認證" {
		t.Errorf("auth.json uid %q, title %q; want auth, 認證", d.UID, d.Title)
	}
	stacked := slices.ContainsFunc(allPanels(d.Panels), func(p panel) bool {
		if p.Type != "timeseries" || p.FieldConfig.Defaults.Custom.Stacking.Mode != "normal" {
			return false
		}
		return slices.ContainsFunc(p.queries(), func(q query) bool {
			return q.uid == promUID && uses(q.expr, "notes_auth_failures_total") &&
				strings.Contains(q.expr, "rate(") && groupedBy(q.expr, "reason")
		})
	})
	if !stacked {
		t.Errorf("auth.json has no stacked (stacking.mode normal) timeseries panel on Prometheus querying the rate of notes_auth_failures_total by reason; its queries:\n  %s",
			strings.Join(exprs(d.queries()), "\n  "))
	}
}

// ---------------------------------------------------------------------------
// Grafana: alert rules
// ---------------------------------------------------------------------------

type alertRule struct {
	UID       string `yaml:"uid"`
	Title     string `yaml:"title"`
	Condition string `yaml:"condition"`
	For       string `yaml:"for"`
	Data      []struct {
		RefID         string `yaml:"refId"`
		DatasourceUID string `yaml:"datasourceUid"`
		Model         struct {
			Expr       string `yaml:"expr"`
			Type       string `yaml:"type"`
			Expression string `yaml:"expression"`
			Conditions []struct {
				Evaluator struct {
					Type   string    `yaml:"type"`
					Params []float64 `yaml:"params"`
				} `yaml:"evaluator"`
			} `yaml:"conditions"`
		} `yaml:"model"`
	} `yaml:"data"`

	interval string // the group's evaluation interval
}

// loadAlertRules returns the provisioned rules by title.
func loadAlertRules(t *testing.T) map[string]alertRule {
	t.Helper()
	var cfg struct {
		Groups []struct {
			Interval string      `yaml:"interval"`
			Rules    []alertRule `yaml:"rules"`
		} `yaml:"groups"`
	}
	loadYAML(t, "deploy/grafana/provisioning/alerting/rules.yaml", &cfg)
	byTitle := map[string]alertRule{}
	for _, g := range cfg.Groups {
		for _, r := range g.Rules {
			r.interval = g.Interval
			byTitle[r.Title] = r
		}
	}
	return byTitle
}

// threshold returns the rule's Prometheus expression and the threshold its
// condition applies to it: the condition must be a server-side threshold
// expression reading a Prometheus query directly.
func (r alertRule) threshold(t *testing.T) (expr, op string, value float64) {
	t.Helper()
	i := slices.IndexFunc(r.Data, func(d struct {
		RefID         string `yaml:"refId"`
		DatasourceUID string `yaml:"datasourceUid"`
		Model         struct {
			Expr       string `yaml:"expr"`
			Type       string `yaml:"type"`
			Expression string `yaml:"expression"`
			Conditions []struct {
				Evaluator struct {
					Type   string    `yaml:"type"`
					Params []float64 `yaml:"params"`
				} `yaml:"evaluator"`
			} `yaml:"conditions"`
		} `yaml:"model"`
	}) bool {
		return d.RefID == r.Condition
	})
	if i < 0 {
		t.Errorf("alert %q: condition %q names no data entry", r.Title, r.Condition)
		return "", "", 0
	}
	cond := r.Data[i]
	if cond.DatasourceUID != exprUID || cond.Model.Type != "threshold" ||
		len(cond.Model.Conditions) != 1 || len(cond.Model.Conditions[0].Evaluator.Params) == 0 {
		t.Errorf("alert %q: condition %q is not one threshold expression (datasourceUid %s, type threshold)", r.Title, r.Condition, exprUID)
		return "", "", 0
	}
	for _, d := range r.Data {
		if d.RefID == cond.Model.Expression && d.DatasourceUID == promUID {
			ev := cond.Model.Conditions[0].Evaluator
			return d.Model.Expr, ev.Type, ev.Params[0]
		}
	}
	t.Errorf("alert %q: threshold reads %q, which is not a query on datasource %s", r.Title, cond.Model.Expression, promUID)
	return "", "", 0
}

func forDuration(t *testing.T, r alertRule) time.Duration {
	t.Helper()
	if r.For == "" {
		return 0
	}
	d, err := time.ParseDuration(r.For)
	if err != nil {
		t.Errorf("alert %q: for %q: %v", r.Title, r.For, err)
	}
	return d
}

func TestAlertRules(t *testing.T) {
	rules := loadAlertRules(t)
	titles := []string{"5xx 比例過高", "p95 延遲過高", "認證失敗暴增", "/readyz 失敗"}
	if got := slices.Sorted(maps.Keys(rules)); !slices.Equal(got, slices.Sorted(slices.Values(titles))) {
		t.Errorf("rules.yaml rule titles = %q, want exactly %q", got, titles)
	}
	job, _, _ := apiScrapeJob(t)
	upOfJob := regexp.MustCompile(`\bup\s*\{\s*job\s*=\s*"` + regexp.QuoteMeta(job) + `"\s*\}`)

	for _, tc := range []struct {
		title string
		expr  func(string) bool
		desc  string
		op    string
		value float64
		for_  time.Duration
	}{
		{
			title: "5xx 比例過高",
			expr: func(e string) bool {
				return uses(e, "http_server_request_duration_seconds_count") && fiveXX.MatchString(e) &&
					strings.Contains(e, "/") && allWindows(e, "5m")
			},
			desc: `5xx requests divided by all requests over [5m]`,
			op:   "gt", value: 0.05, for_: 0,
		},
		{
			title: "p95 延遲過高",
			expr: func(e string) bool {
				return p95.MatchString(e) && uses(e, "http_server_request_duration_seconds_bucket") && groupedBy(e, "le")
			},
			desc: `histogram_quantile(0.95, … http_server_request_duration_seconds_bucket … by (le))`,
			op:   "gt", value: 0.5, for_: 5 * time.Minute,
		},
		{
			title: "認證失敗暴增",
			expr: func(e string) bool {
				return uses(e, "notes_auth_failures_total") && strings.Contains(e, "rate(") &&
					!groupedBy(e, "reason") && allWindows(e, "1m")
			},
			desc: `the rate of notes_auth_failures_total over [1m], summed over every reason`,
			op:   "gt", value: 1, for_: 2 * time.Minute,
		},
		{
			title: "/readyz 失敗",
			expr:  func(e string) bool { return upOfJob.MatchString(e) && orVectorZero.MatchString(e) },
			desc:  `up{job="` + job + `"} … or vector(0)`,
			op:    "lt", value: 1, for_: time.Minute,
		},
	} {
		r, ok := rules[tc.title]
		if !ok {
			continue // reported above
		}
		expr, op, value := r.threshold(t)
		if !tc.expr(expr) {
			t.Errorf("alert %q expr = %q, want %s", tc.title, expr, tc.desc)
		}
		if op != tc.op || value != tc.value {
			t.Errorf("alert %q fires when %s %v, want %s %v", tc.title, op, value, tc.op, tc.value)
		}
		if got := forDuration(t, r); got != tc.for_ {
			t.Errorf("alert %q for = %v, want %v", tc.title, got, tc.for_)
		}
	}

	// The 3-minute `make load` has to get the auth alert through 2 minutes of
	// pending, so its group is evaluated at least every 10 seconds.
	if r, ok := rules["認證失敗暴增"]; ok {
		if d, err := time.ParseDuration(r.interval); err != nil || d > 10*time.Second {
			t.Errorf("alert 認證失敗暴增 is evaluated every %q, want 10s or less", r.interval)
		}
	}
}

// TestGrafanaReferencesResolve: every datasource a dashboard or rule names is
// provisioned, and every metric or label name it uses is one the api exports.
func TestGrafanaReferencesResolve(t *testing.T) {
	ds := loadDatasources(t)
	known := func(uid string) bool { _, ok := ds[uid]; return ok }
	checkNames := func(where, expr string) {
		for _, tok := range metricTokens(expr) {
			if slices.ContainsFunc(exportedPrefixes, func(p string) bool { return strings.HasPrefix(tok, p) }) &&
				!slices.Contains(exportedNames, tok) {
				t.Errorf("%s uses %s, which the api does not export; query %q", where, tok, expr)
			}
		}
	}

	for _, name := range []string{"api-overview.json", "auth.json"} {
		for _, p := range allPanels(loadDashboard(t, name).Panels) {
			if uid := p.Datasource.uid(); uid != "" && !known(uid) {
				t.Errorf("%s panel %q uses datasource uid %q, which datasources.yaml does not provision", name, p.Title, uid)
			}
			for _, q := range p.queries() {
				if !known(q.uid) {
					t.Errorf("%s panel %q query %q uses datasource uid %q, which datasources.yaml does not provision", name, p.Title, q.expr, q.uid)
				}
				checkNames(name+" panel "+p.Title, q.expr)
			}
		}
	}
	for title, r := range loadAlertRules(t) {
		for _, d := range r.Data {
			if d.DatasourceUID != exprUID && !known(d.DatasourceUID) {
				t.Errorf("alert %q query %s uses datasource uid %q, which datasources.yaml does not provision", title, d.RefID, d.DatasourceUID)
			}
			checkNames("alert "+title, d.Model.Expr)
		}
	}
}

// ---------------------------------------------------------------------------
// deploy/keycloak/realm.json
// ---------------------------------------------------------------------------

// realmLifespans reads the token lifespans: the realm-wide one, and every
// client's attributes.
func realmLifespans(t *testing.T) (realmWide *int64, attributes map[string]map[string]string) {
	t.Helper()
	var raw struct {
		AccessTokenLifespan *int64 `json:"accessTokenLifespan"`
		Clients             []struct {
			ClientID   string            `json:"clientId"`
			Attributes map[string]string `json:"attributes"`
		} `json:"clients"`
	}
	if err := json.Unmarshal(readRoot(t, "deploy/keycloak/realm.json"), &raw); err != nil {
		t.Fatalf("parse deploy/keycloak/realm.json (client attributes must be strings): %v", err)
	}
	attributes = map[string]map[string]string{}
	for _, c := range raw.Clients {
		attributes[c.ClientID] = c.Attributes
	}
	return raw.AccessTokenLifespan, attributes
}

func hasAudienceMapper(c realmClient) bool {
	for _, m := range c.ProtocolMappers {
		if m.Protocol == "openid-connect" &&
			m.ProtocolMapper == "oidc-audience-mapper" &&
			m.Config["included.client.audience"] == "notes-api" &&
			m.Config["access.token.claim"] == "true" {
			return true
		}
	}
	return false
}

func TestRealmLoadClient(t *testing.T) {
	load := loadRealm(t).client(t, "notes-load")
	if !load.Enabled || !load.PublicClient || !load.DirectAccessGrantsEnabled || load.BearerOnly {
		t.Errorf("client notes-load: enabled = %v, publicClient = %v, directAccessGrantsEnabled = %v, bearerOnly = %v; want true, true, true, false",
			load.Enabled, load.PublicClient, load.DirectAccessGrantsEnabled, load.BearerOnly)
	}
	if !hasAudienceMapper(load) {
		t.Errorf("client notes-load has no openid-connect oidc-audience-mapper adding notes-api to the access token; protocolMappers = %+v", load.ProtocolMappers)
	}
	_, attributes := realmLifespans(t)
	if got := attributes["notes-load"]["access.token.lifespan"]; got != "30" {
		t.Errorf("client notes-load attribute access.token.lifespan = %q, want \"30\"", got)
	}
}

func TestRealmCLIKeepsDefaultLifespan(t *testing.T) {
	realmWide, attributes := realmLifespans(t)
	if realmWide != nil {
		t.Errorf("realm.json sets accessTokenLifespan = %d realm-wide, which changes notes-cli's tokens too; want it unset", *realmWide)
	}
	if got, ok := attributes["notes-cli"]["access.token.lifespan"]; ok {
		t.Errorf("client notes-cli has access.token.lifespan = %q, want it unset (Keycloak's default)", got)
	}
}

// ---------------------------------------------------------------------------
// make load and load/k6.js
// ---------------------------------------------------------------------------

// flagValues returns the values given to any of the flags names, as
// `-f value` or `-f=value`.
func flagValues(fields []string, names ...string) []string {
	var out []string
	for i, f := range fields {
		for _, n := range names {
			if f == n && i+1 < len(fields) {
				out = append(out, fields[i+1])
			}
			if v, ok := strings.CutPrefix(f, n+"="); ok {
				out = append(out, v)
			}
		}
	}
	return out
}

func TestMakeLoad(t *testing.T) {
	lines := dryRun(t, "load")

	// Every docker line, the k6 one included, carries the isolated config.
	up := wantIsolatedDocker(t, lines, "up", "-d")
	ready := slices.IndexFunc(lines, func(l string) bool { return strings.Contains(l, "/readyz") })
	k6 := slices.IndexFunc(lines, func(l string) bool {
		return dockerCommand.MatchString(l) && slices.ContainsFunc(strings.Fields(l), k6Image.MatchString)
	})
	if k6 < 0 {
		t.Fatalf("make -n load runs no docker command with image grafana/k6:<x.y.z>:\n%s", strings.Join(lines, ""))
	}
	if ready < 0 || up >= ready || ready >= k6 {
		t.Errorf("make -n load: compose up at line %d, wait for /readyz at %d, k6 at %d; want all three, in that order:\n%s",
			up, ready, k6, strings.Join(lines, ""))
	}

	fields := strings.Fields(lines[k6])
	img := slices.IndexFunc(fields, k6Image.MatchString)
	before, after := fields[:img], fields[img+1:]
	if !slices.Contains(before, "run") || !slices.Contains(before, "--rm") {
		t.Errorf("k6 line %q is not `docker run --rm …`", strings.TrimSpace(lines[k6]))
	}
	if !slices.Contains(flagValues(before, "--network", "--net"), "go-clean-notes-api_default") {
		t.Errorf("k6 line %q does not join the compose network go-clean-notes-api_default", strings.TrimSpace(lines[k6]))
	}
	for _, env := range []string{"KEYCLOAK_URL=http://keycloak:8080", "API_URL=http://api:8080"} {
		if !slices.Contains(flagValues(before, "-e", "--env"), env) {
			t.Errorf("k6 line %q does not pass -e %s", strings.TrimSpace(lines[k6]), env)
		}
	}
	scripts := ""
	for _, v := range flagValues(before, "-v", "--volume") {
		parts := strings.Split(v, ":")
		if len(parts) >= 2 && parts[0] == absRoot(t)+"/load" {
			scripts = path.Clean(parts[1])
		}
	}
	if scripts == "" {
		t.Errorf("k6 line %q does not mount %s/load", strings.TrimSpace(lines[k6]), absRoot(t))
	} else if len(after) < 2 || after[0] != "run" || after[len(after)-1] != path.Join(scripts, "k6.js") {
		t.Errorf("k6 line %q does not end in `run … %s`", strings.TrimSpace(lines[k6]), path.Join(scripts, "k6.js"))
	}

	// load/ is a directory, so without .PHONY a target named load is a file
	// that already exists.
	var phony []string
	for line := range strings.Lines(string(readRoot(t, "Makefile"))) {
		if rest, ok := strings.CutPrefix(line, ".PHONY:"); ok {
			phony = append(phony, strings.Fields(rest)...)
		}
	}
	if !slices.Contains(phony, "load") {
		t.Errorf("Makefile .PHONY = %q, want load in it", phony)
	}
}

func TestLoadScript(t *testing.T) {
	script := string(readRoot(t, "load/k6.js"))
	r := loadRealm(t)

	wants := []string{"notes-cli", "notes-load", "__ENV.KEYCLOAK_URL", "__ENV.API_URL", "/shares/"}
	for _, user := range []string{"alice", "bob", "admin"} {
		if !regexp.MustCompile(`['"]` + user + `['"]`).MatchString(script) {
			t.Errorf("load/k6.js does not name the user %q", user)
		}
		wants = append(wants, r.user(t, user).password(t))
	}
	for _, want := range wants {
		if !strings.Contains(script, want) {
			t.Errorf("load/k6.js does not contain %s", want)
		}
	}
	if !k6Duration.MatchString(script) {
		t.Errorf("load/k6.js does not run for duration: '3m'")
	}
	if !k6ChecksThreshold.MatchString(script) {
		t.Errorf("load/k6.js has no threshold checks: ['rate==1'], so a failed check would not fail the run")
	}
}
