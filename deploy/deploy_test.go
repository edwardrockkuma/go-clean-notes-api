// Acceptance tests for the local deployment (ticket GCN-9):
// the Dockerfile, docker-compose.yml, the Keycloak realm import, the Makefile
// targets that drive them and the build tag that keeps the end-to-end tests
// out of an ordinary test run.
//
// Nothing here starts a container. The files are parsed and their fixed values
// compared; the Makefile is asked what it would run (make -n), and the two
// targets that only speak HTTP, token and wait-ready, are run for real against
// an httptest server standing in for Keycloak or for the API. The end-to-end
// flow itself lives in e2e/ behind the e2e build tag and needs `make e2e`.
//
// Every path is relative to the repository root, one directory above this
// package. None of these tests may call t.Parallel: the make runs share the
// repository directory.
package deploy_test

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"go/ast"
	"go/build/constraint"
	"go/parser"
	"go/token"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"go.yaml.in/yaml/v3"
)

const (
	// repoRoot is the repository root as seen from this package's directory,
	// which is where `go test` runs.
	repoRoot = ".."

	// commandTimeout bounds every subprocess and everything it starts, so a
	// hung command fails the test instead of stalling it. See boundedCommand.
	commandTimeout = 2 * time.Minute

	// killGrace is how long Run waits for the output pipes after the timeout
	// killed the process group.
	killGrace = 5 * time.Second

	tokenPath = "/realms/notes/protocol/openid-connect/token"

	// asRequired is what `make token` says when AS was not given on the
	// command line.
	asRequired = "AS is required"
)

var (
	// dockerCommand matches a docker CLI invocation in a line of `make -n`
	// output. The isolated config directory (.docker-isolated) and the
	// docker-config target do not match.
	dockerCommand = regexp.MustCompile(`(^|[^\w./-])docker\s+(compose|build|buildx|run|pull|image)\b`)

	golangImage     = regexp.MustCompile(`^golang:(\d+)\.(\d+)\.\d+-[a-z0-9.]+$`)
	distrolessImage = regexp.MustCompile(`^gcr\.io/distroless/static(-debian\d+)?:nonroot@sha256:[0-9a-f]{64}$`)
	postgresImage   = regexp.MustCompile(`^postgres:\d+\.\d+(-[a-z0-9.]+)?$`)
	keycloakImage   = regexp.MustCompile(`^quay\.io/keycloak/keycloak:\d+\.\d+\.\d+(-\d+)?$`)

	cgoDisabled   = regexp.MustCompile(`(^|\s)CGO_ENABLED=0(\s|$)`)
	devTCPOnAdmin = regexp.MustCompile(`/dev/tcp/(localhost|127\.0\.0\.1)/9000\b`)
	goTestE2E     = regexp.MustCompile(`\bgo test\b.*-tags[= ]e2e\b`)
)

// ---------------------------------------------------------------------------
// Reading the repository
// ---------------------------------------------------------------------------

func readRoot(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(repoRoot, name))
	if err != nil {
		t.Fatalf("read %s: %v", name, err)
	}
	return data
}

// absRoot is the repository root the way make reports it in $(CURDIR).
func absRoot(t *testing.T) string {
	t.Helper()
	abs, err := filepath.Abs(repoRoot)
	if err != nil {
		t.Fatalf("resolve the repository root: %v", err)
	}
	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		t.Fatalf("resolve the repository root: %v", err)
	}
	return resolved
}

// ---------------------------------------------------------------------------
// Dockerfile
// ---------------------------------------------------------------------------

type instruction struct {
	keyword string // upper case
	args    string
}

type stage struct {
	image string
	name  string
	body  []instruction
}

// dockerfileStages splits the Dockerfile into its build stages. Comments and
// blank lines are dropped and a trailing backslash joins the next line.
func dockerfileStages(t *testing.T) []stage {
	t.Helper()
	var stages []stage
	var pending string
	for line := range strings.Lines(string(readRoot(t, "Dockerfile"))) {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if rest, ok := strings.CutSuffix(line, `\`); ok {
			pending += rest + " "
			continue
		}
		keyword, args, _ := strings.Cut(pending+line, " ")
		pending = ""
		in := instruction{keyword: strings.ToUpper(keyword), args: strings.TrimSpace(args)}
		if in.keyword == "FROM" {
			var fields []string
			for f := range strings.FieldsSeq(in.args) {
				if !strings.HasPrefix(f, "--") {
					fields = append(fields, f)
				}
			}
			if len(fields) == 0 {
				t.Fatalf("Dockerfile has a FROM with no image: %q", in.args)
			}
			st := stage{image: fields[0]}
			if len(fields) == 3 && strings.EqualFold(fields[1], "as") {
				st.name = fields[2]
			}
			stages = append(stages, st)
			continue
		}
		if len(stages) == 0 {
			t.Fatalf("Dockerfile has %s before the first FROM; image tags must be written out, not passed as ARG", in.keyword)
		}
		last := &stages[len(stages)-1]
		last.body = append(last.body, in)
	}
	if len(stages) < 2 {
		t.Fatalf("Dockerfile has %d stage(s), want a build stage and a runtime stage", len(stages))
	}
	return stages
}

func TestDockerfileImagesArePinned(t *testing.T) {
	stages := dockerfileStages(t)

	build := stages[0].image
	m := golangImage.FindStringSubmatch(build)
	if m == nil {
		t.Fatalf("build stage image = %q, want golang:<major>.<minor>.<patch>-<variant>", build)
	}
	major, _ := strconv.Atoi(m[1])
	minor, _ := strconv.Atoi(m[2])
	if major != 1 || minor < 27 {
		t.Errorf("build stage image = %q, want Go 1.27 or newer: go.mod says go 1.27 and the official image does not download toolchains", build)
	}

	runtime := stages[len(stages)-1].image
	if !distrolessImage.MatchString(runtime) {
		t.Errorf("runtime stage image = %q, want gcr.io/distroless/static-debian<N>:nonroot@sha256:<digest>", runtime)
	}

	var names []string
	for i, st := range stages {
		isEarlierStage := slices.Contains(names, st.image)
		_, tag, hasTag := strings.Cut(path.Base(st.image), ":")
		if !isEarlierStage && (!hasTag || tag == "" || strings.HasPrefix(tag, "latest")) {
			t.Errorf("stage %d image = %q, want an exact tag", i, st.image)
		}
		names = append(names, st.name, strconv.Itoa(i))
	}
}

func TestDockerfileBuildsStaticBinary(t *testing.T) {
	stages := dockerfileStages(t)

	var built bool
	for _, st := range stages[:len(stages)-1] {
		cgoOff := false
		for _, in := range st.body {
			switch in.keyword {
			case "ENV":
				if cgoDisabled.MatchString(in.args) {
					cgoOff = true
				}
			case "RUN":
				before, _, isBuild := strings.Cut(in.args, "go build")
				if !isBuild {
					continue
				}
				if !cgoOff && !cgoDisabled.MatchString(before) {
					t.Errorf("RUN %q builds without CGO_ENABLED=0 in effect", in.args)
				}
				if !slices.Contains(strings.Fields(in.args), "./cmd/api") {
					t.Errorf("RUN %q does not build ./cmd/api", in.args)
				}
				built = true
			}
		}
	}
	if !built {
		t.Errorf("no build stage runs `go build`")
	}
}

func TestDockerfileRuntimeStage(t *testing.T) {
	stages := dockerfileStages(t)
	final := stages[len(stages)-1]

	var earlier []string
	for i, st := range stages[:len(stages)-1] {
		earlier = append(earlier, strconv.Itoa(i))
		if st.name != "" {
			earlier = append(earlier, st.name)
		}
	}

	var binary string
	var entrypoint []string
	for _, in := range final.body {
		switch in.keyword {
		case "RUN":
			t.Errorf("runtime stage has RUN %q; distroless static has no shell", in.args)
		case "USER":
			if !slices.Contains([]string{"nonroot", "nonroot:nonroot", "65532", "65532:65532"}, in.args) {
				t.Errorf("runtime stage has USER %s, want the image's nonroot user", in.args)
			}
		case "COPY":
			fields := strings.Fields(in.args)
			for _, f := range fields {
				if from, ok := strings.CutPrefix(f, "--from="); ok && slices.Contains(earlier, from) {
					binary = fields[len(fields)-1]
				}
			}
		case "ENTRYPOINT":
			if err := json.Unmarshal([]byte(in.args), &entrypoint); err != nil {
				t.Errorf("ENTRYPOINT %s is not in exec form (a JSON array); the shell form needs /bin/sh", in.args)
			}
		}
	}
	if binary == "" {
		t.Fatalf("runtime stage has no COPY --from=<build stage>")
	}
	if len(entrypoint) == 0 || entrypoint[0] != binary {
		t.Errorf("ENTRYPOINT = %q, want its first element to be the copied binary %q", entrypoint, binary)
	}
}

func TestDockerignore(t *testing.T) {
	var lines []string
	for line := range strings.Lines(string(readRoot(t, ".dockerignore"))) {
		lines = append(lines, strings.TrimSuffix(strings.TrimSpace(line), "/"))
	}
	for _, want := range []string{".git", ".docker-isolated"} {
		if !slices.Contains(lines, want) {
			t.Errorf(".dockerignore has no line %q", want)
		}
	}
}

// ---------------------------------------------------------------------------
// docker-compose.yml
// ---------------------------------------------------------------------------

type composeFile struct {
	Name     string             `yaml:"name"`
	Services map[string]service `yaml:"services"`
}

type service struct {
	Image       string `yaml:"image"`
	Build       any    `yaml:"build"`
	Command     any    `yaml:"command"`
	Ports       []any  `yaml:"ports"`
	Environment any    `yaml:"environment"`
	Volumes     []any  `yaml:"volumes"`
	DependsOn   any    `yaml:"depends_on"`
	Restart     string `yaml:"restart"`
	Healthcheck struct {
		Test any `yaml:"test"`
	} `yaml:"healthcheck"`
}

func loadCompose(t *testing.T) composeFile {
	t.Helper()
	var c composeFile
	if err := yaml.Unmarshal(readRoot(t, "docker-compose.yml"), &c); err != nil {
		t.Fatalf("parse docker-compose.yml: %v", err)
	}
	return c
}

func (c composeFile) service(t *testing.T, name string) service {
	t.Helper()
	svc, ok := c.Services[name]
	if !ok {
		t.Fatalf("docker-compose.yml has no service %q", name)
	}
	return svc
}

// words flattens a compose value that may be one string or a list.
func words(v any) []string {
	switch v := v.(type) {
	case string:
		return strings.Fields(v)
	case []any:
		var out []string
		for _, item := range v {
			out = append(out, fmt.Sprint(item))
		}
		return out
	}
	return nil
}

// environment reads both spellings compose accepts: a mapping, or a list of
// NAME=value strings.
func (s service) environment() map[string]string {
	env := map[string]string{}
	switch v := s.Environment.(type) {
	case map[string]any:
		for name, value := range v {
			env[name] = fmt.Sprint(value)
		}
	case []any:
		for _, item := range v {
			name, value, _ := strings.Cut(fmt.Sprint(item), "=")
			env[name] = value
		}
	}
	return env
}

// dependsOn maps each dependency to its condition. The short list form means
// service_started.
func (s service) dependsOn() map[string]string {
	deps := map[string]string{}
	switch v := s.DependsOn.(type) {
	case map[string]any:
		for name, spec := range v {
			fields, _ := spec.(map[string]any)
			deps[name] = fmt.Sprint(fields["condition"])
		}
	case []any:
		for _, item := range v {
			deps[fmt.Sprint(item)] = "service_started"
		}
	}
	return deps
}

func (s service) hasPort(mapping string) bool {
	return slices.ContainsFunc(s.Ports, func(p any) bool { return fmt.Sprint(p) == mapping })
}

func wantEnv(t *testing.T, svc string, env map[string]string, name, want string) {
	t.Helper()
	if got, ok := env[name]; !ok || got != want {
		t.Errorf("%s environment %s = %q (set: %v), want %q", svc, name, got, ok, want)
	}
}

func TestComposeServicesAndImages(t *testing.T) {
	c := loadCompose(t)

	if c.Name != "go-clean-notes-api" {
		t.Errorf("compose project name = %q, want go-clean-notes-api so a worktree and the main checkout drive the same stack", c.Name)
	}
	if img := c.service(t, "postgres").Image; !postgresImage.MatchString(img) {
		t.Errorf("postgres image = %q, want postgres:<major>.<minor>[-variant]", img)
	}
	if img := c.service(t, "keycloak").Image; !keycloakImage.MatchString(img) {
		t.Errorf("keycloak image = %q, want quay.io/keycloak/keycloak:<major>.<minor>.<patch>[-build]", img)
	}
	if api := c.service(t, "api"); api.Build == nil {
		t.Errorf("api has no build section; it must be built from this repository's Dockerfile")
	}
}

func TestComposeKeycloak(t *testing.T) {
	kc := loadCompose(t).service(t, "keycloak")

	command := words(kc.Command)
	for _, want := range []string{"start-dev", "--import-realm"} {
		if !slices.Contains(command, want) {
			t.Errorf("keycloak command = %q, want it to contain %s", command, want)
		}
	}
	if !kc.hasPort("8081:8080") {
		t.Errorf("keycloak ports = %v, want 8081:8080", kc.Ports)
	}
	env := kc.environment()
	wantEnv(t, "keycloak", env, "KC_HEALTH_ENABLED", "true")
	wantEnv(t, "keycloak", env, "KC_HOSTNAME", "http://localhost:8081")

	const importDir = "/opt/keycloak/data/import"
	mounted := slices.ContainsFunc(kc.Volumes, func(v any) bool {
		parts := strings.Split(fmt.Sprint(v), ":")
		if len(parts) < 2 {
			return false
		}
		source, target := filepath.ToSlash(filepath.Clean(parts[0])), path.Clean(parts[1])
		switch source {
		case "deploy/keycloak/realm.json":
			return path.Dir(target) == importDir && path.Ext(target) == ".json"
		case "deploy/keycloak":
			return target == importDir
		}
		return false
	})
	if !mounted {
		t.Errorf("keycloak volumes = %v, want ./deploy/keycloak/realm.json mounted under %s", kc.Volumes, importDir)
	}
}

func TestComposeKeycloakHealthcheck(t *testing.T) {
	kc := loadCompose(t).service(t, "keycloak")

	test := words(kc.Healthcheck.Test)
	if len(test) == 0 || !slices.Contains([]string{"CMD", "CMD-SHELL"}, test[0]) {
		t.Fatalf("keycloak healthcheck test = %q, want a CMD or CMD-SHELL check", test)
	}
	script := strings.Join(test[1:], " ")
	if !devTCPOnAdmin.MatchString(script) {
		t.Errorf("keycloak healthcheck = %q, want it to open /dev/tcp/localhost/9000 (the management port)", script)
	}
	if !strings.Contains(script, "/health/ready") {
		t.Errorf("keycloak healthcheck = %q, want it to request /health/ready", script)
	}
	for _, missing := range []string{"curl", "wget"} {
		if slices.Contains(strings.Fields(script), missing) {
			t.Errorf("keycloak healthcheck = %q uses %s, which the Keycloak image does not ship", script, missing)
		}
	}
}

func TestComposeAPI(t *testing.T) {
	api := loadCompose(t).service(t, "api")

	// The host side comes from API_PORT (.env, or the environment), 8082 when unset.
	if !api.hasPort("${API_PORT:-8082}:8080") {
		t.Errorf("api ports = %v, want ${API_PORT:-8082}:8080", api.Ports)
	}
	env := api.environment()
	wantEnv(t, "api", env, "OIDC_ISSUER_URL", "http://localhost:8081/realms/notes")
	wantEnv(t, "api", env, "OIDC_JWKS_URL", "http://keycloak:8080/realms/notes/protocol/openid-connect/certs")
	if got, ok := env["OIDC_AUDIENCE"]; ok && got != "notes-api" {
		t.Errorf("api environment OIDC_AUDIENCE = %q, want notes-api or unset", got)
	}
	if got := api.dependsOn()["keycloak"]; got != "service_healthy" {
		t.Errorf("api depends_on keycloak condition = %q, want service_healthy", got)
	}
	if api.Restart != "on-failure" {
		t.Errorf("api restart = %q, want on-failure", api.Restart)
	}
}

func TestComposeDatabase(t *testing.T) {
	c := loadCompose(t)
	pg, api := c.service(t, "postgres"), c.service(t, "api")

	pgEnv := pg.environment()
	for _, name := range []string{"POSTGRES_USER", "POSTGRES_PASSWORD", "POSTGRES_DB"} {
		if pgEnv[name] == "" {
			t.Errorf("postgres environment %s is empty or unset", name)
		}
	}
	if check := strings.Join(words(pg.Healthcheck.Test), " "); !strings.Contains(check, "pg_isready") {
		t.Errorf("postgres healthcheck = %q, want pg_isready", check)
	}
	if got := api.dependsOn()["postgres"]; got != "service_healthy" {
		t.Errorf("api depends_on postgres condition = %q, want service_healthy", got)
	}

	raw, ok := api.environment()["DATABASE_URL"]
	if !ok {
		t.Fatalf("api environment has no DATABASE_URL")
	}
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatalf("api DATABASE_URL %q: %v", raw, err)
	}
	password, _ := u.User.Password()
	if !slices.Contains([]string{"postgres", "postgresql"}, u.Scheme) ||
		u.Hostname() != "postgres" ||
		!slices.Contains([]string{"", "5432"}, u.Port()) ||
		u.User.Username() != pgEnv["POSTGRES_USER"] ||
		password != pgEnv["POSTGRES_PASSWORD"] ||
		strings.TrimPrefix(u.Path, "/") != pgEnv["POSTGRES_DB"] {
		t.Errorf("api DATABASE_URL = %q does not point at the postgres service with its POSTGRES_USER, POSTGRES_PASSWORD and POSTGRES_DB (%q, %q, %q)",
			raw, pgEnv["POSTGRES_USER"], pgEnv["POSTGRES_PASSWORD"], pgEnv["POSTGRES_DB"])
	}
}

// ---------------------------------------------------------------------------
// deploy/keycloak/realm.json
// ---------------------------------------------------------------------------

type realm struct {
	Realm   string `json:"realm"`
	Enabled bool   `json:"enabled"`
	Roles   struct {
		Realm []struct {
			Name string `json:"name"`
		} `json:"realm"`
	} `json:"roles"`
	Clients []realmClient `json:"clients"`
	Users   []realmUser   `json:"users"`
}

type realmClient struct {
	ClientID                  string `json:"clientId"`
	Enabled                   bool   `json:"enabled"`
	BearerOnly                bool   `json:"bearerOnly"`
	PublicClient              bool   `json:"publicClient"`
	DirectAccessGrantsEnabled bool   `json:"directAccessGrantsEnabled"`
	ProtocolMappers           []struct {
		Protocol       string            `json:"protocol"`
		ProtocolMapper string            `json:"protocolMapper"`
		Config         map[string]string `json:"config"`
	} `json:"protocolMappers"`
}

type realmUser struct {
	Username        string   `json:"username"`
	Enabled         bool     `json:"enabled"`
	RealmRoles      []string `json:"realmRoles"`
	RequiredActions []string `json:"requiredActions"`
	Credentials     []struct {
		Type      string `json:"type"`
		Value     string `json:"value"`
		Temporary bool   `json:"temporary"`
	} `json:"credentials"`
}

func loadRealm(t *testing.T) realm {
	t.Helper()
	var r realm
	if err := json.Unmarshal(readRoot(t, "deploy/keycloak/realm.json"), &r); err != nil {
		t.Fatalf("parse deploy/keycloak/realm.json: %v", err)
	}
	return r
}

func (r realm) client(t *testing.T, id string) realmClient {
	t.Helper()
	i := slices.IndexFunc(r.Clients, func(c realmClient) bool { return c.ClientID == id })
	if i < 0 {
		t.Fatalf("realm.json has no client %q", id)
	}
	return r.Clients[i]
}

func (r realm) user(t *testing.T, name string) realmUser {
	t.Helper()
	i := slices.IndexFunc(r.Users, func(u realmUser) bool { return u.Username == name })
	if i < 0 {
		t.Fatalf("realm.json has no user %q", name)
	}
	return r.Users[i]
}

// password is the user's permanent password credential.
func (u realmUser) password(t *testing.T) string {
	t.Helper()
	for _, c := range u.Credentials {
		if c.Type == "password" && c.Value != "" && !c.Temporary {
			return c.Value
		}
	}
	t.Fatalf("realm.json user %q has no permanent password credential: %+v", u.Username, u.Credentials)
	return ""
}

func TestRealmClients(t *testing.T) {
	r := loadRealm(t)

	if r.Realm != "notes" || !r.Enabled {
		t.Errorf("realm = %q, enabled = %v; want notes, enabled", r.Realm, r.Enabled)
	}
	if api := r.client(t, "notes-api"); !api.Enabled || !api.BearerOnly {
		t.Errorf("client notes-api: enabled = %v, bearerOnly = %v; want both true", api.Enabled, api.BearerOnly)
	}
	cli := r.client(t, "notes-cli")
	if !cli.Enabled || !cli.PublicClient || !cli.DirectAccessGrantsEnabled || cli.BearerOnly {
		t.Errorf("client notes-cli: enabled = %v, publicClient = %v, directAccessGrantsEnabled = %v, bearerOnly = %v; want true, true, true, false",
			cli.Enabled, cli.PublicClient, cli.DirectAccessGrantsEnabled, cli.BearerOnly)
	}
}

func TestRealmAudienceMapper(t *testing.T) {
	cli := loadRealm(t).client(t, "notes-cli")

	for _, m := range cli.ProtocolMappers {
		if m.Protocol == "openid-connect" &&
			m.ProtocolMapper == "oidc-audience-mapper" &&
			m.Config["included.client.audience"] == "notes-api" &&
			m.Config["access.token.claim"] == "true" {
			return
		}
	}
	t.Errorf("client notes-cli has no openid-connect oidc-audience-mapper that adds notes-api to the access token; protocolMappers = %+v", cli.ProtocolMappers)
}

func TestRealmRolesAndUsers(t *testing.T) {
	r := loadRealm(t)

	hasRole := slices.ContainsFunc(r.Roles.Realm, func(role struct {
		Name string `json:"name"`
	}) bool {
		return role.Name == "notes-admin"
	})
	if !hasRole {
		t.Errorf("realm roles = %+v, want notes-admin", r.Roles.Realm)
	}

	for _, tc := range []struct {
		name  string
		admin bool
	}{
		{"alice", false},
		{"bob", false},
		{"admin", true},
	} {
		u := r.user(t, tc.name)
		if !u.Enabled {
			t.Errorf("user %s is not enabled", tc.name)
		}
		if len(u.RequiredActions) != 0 {
			t.Errorf("user %s has required actions %v; a password grant would be refused", tc.name, u.RequiredActions)
		}
		u.password(t)
		if got := slices.Contains(u.RealmRoles, "notes-admin"); got != tc.admin {
			t.Errorf("user %s has notes-admin = %v, want %v", tc.name, got, tc.admin)
		}
	}
}

// ---------------------------------------------------------------------------
// Makefile
// ---------------------------------------------------------------------------

// boundedCommand prepares a command, run in the repository root, that cannot
// outlive commandTimeout — and neither can anything it starts.
//
// exec.CommandContext alone kills only the process it started. A recipe's
// shell would live on as an orphan holding the output pipe open, and Run
// would wait on that pipe for ever, so a Makefile loop that never ends would
// stall the test instead of failing it. Hence the command gets its own
// process group, the timeout kills the whole group, and WaitDelay makes Run
// return even if something still holds the pipe.
func boundedCommand(t *testing.T, name string, args ...string) *exec.Cmd {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), commandTimeout)
	t.Cleanup(cancel)
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = repoRoot
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
	cmd.WaitDelay = killGrace
	return cmd
}

// runMake runs make in the repository root with nothing in its environment
// but PATH, a throwaway HOME and extraEnv. In particular AS is unset unless
// extraEnv sets it.
func runMake(t *testing.T, extraEnv []string, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	cmd := boundedCommand(t, "make", args...)
	cmd.Env = append([]string{"PATH=" + os.Getenv("PATH"), "HOME=" + t.TempDir()}, extraEnv...)
	var out, errOut strings.Builder
	cmd.Stdout, cmd.Stderr = &out, &errOut
	err = cmd.Run()
	return out.String(), errOut.String(), err
}

// dryRun returns the lines `make -n <target>` prints.
func dryRun(t *testing.T, args ...string) []string {
	t.Helper()
	stdout, stderr, err := runMake(t, nil, append([]string{"-n"}, args...)...)
	if err != nil {
		t.Fatalf("make -n %s: %v\n%s%s", strings.Join(args, " "), err, stdout, stderr)
	}
	return slices.Collect(strings.Lines(stdout))
}

// wantIsolatedDocker checks every docker invocation in lines: each must be
// prefixed with the absolute isolated DOCKER_CONFIG, and the docker-config
// recipe must have been printed before the first of them. It returns the
// index of the first docker compose line that carries every word in want,
// failing the test if there is none.
func wantIsolatedDocker(t *testing.T, lines []string, want ...string) int {
	t.Helper()
	prefix := "DOCKER_CONFIG=" + absRoot(t) + "/.docker-isolated docker "
	configured, found := false, -1
	for i, line := range lines {
		if strings.Contains(line, "isolation.invalid") {
			configured = true
		}
		if !dockerCommand.MatchString(line) {
			continue
		}
		if !strings.HasPrefix(strings.TrimSpace(line), prefix) {
			t.Errorf("docker runs without the isolated config:\n  %s\nwant the line to start with %q", strings.TrimSpace(line), prefix)
		}
		if !configured {
			t.Errorf("docker runs before the docker-config recipe:\n  %s", strings.TrimSpace(line))
		}
		fields := strings.Fields(line)
		hasAll := !slices.ContainsFunc(want, func(w string) bool { return !slices.Contains(fields, w) })
		if found < 0 && slices.Contains(fields, "compose") && hasAll {
			found = i
		}
	}
	if found < 0 {
		t.Fatalf("no `docker compose` line with %q in:\n%s", want, strings.Join(lines, ""))
	}
	return found
}

func TestMakeUp(t *testing.T) {
	wantIsolatedDocker(t, dryRun(t, "up"), "up", "-d")
}

func TestMakeDown(t *testing.T) {
	wantIsolatedDocker(t, dryRun(t, "down"), "down")
}

func TestMakeE2E(t *testing.T) {
	lines := dryRun(t, "e2e")

	up := wantIsolatedDocker(t, lines, "up", "-d")
	ready := slices.IndexFunc(lines, func(l string) bool {
		return strings.Contains(l, "http://localhost:8082/readyz")
	})
	test := slices.IndexFunc(lines, func(l string) bool {
		return goTestE2E.MatchString(l) && slices.Contains(strings.Fields(l), "./e2e/")
	})
	if ready < 0 || test < 0 || up >= ready || ready >= test {
		t.Fatalf("make -n e2e: compose up at line %d, wait for http://localhost:8082/readyz at %d, `go test -tags e2e ./e2e/` at %d; want all three, in that order:\n%s",
			up, ready, test, strings.Join(lines, ""))
	}
	if !slices.Contains(strings.Fields(lines[test]), "-count=1") {
		t.Errorf("e2e runs %q without -count=1; a cached pass says nothing about the stack that is up now", strings.TrimSpace(lines[test]))
	}
	for _, line := range lines {
		fields := strings.Fields(line)
		if dockerCommand.MatchString(line) && slices.Contains(fields, "down") {
			t.Errorf("e2e tears the stack down, want it left running:\n  %s", strings.TrimSpace(line))
		}
	}
}

// wantOffline fails the test unless `make -n <args>` succeeds and prints no
// docker invocation. It guards the tests that go on to run the target for
// real: they must never start containers.
func wantOffline(t *testing.T, args ...string) []string {
	t.Helper()
	lines := dryRun(t, args...)
	for _, line := range lines {
		if dockerCommand.MatchString(line) {
			t.Fatalf("make %s would run docker:\n  %s", strings.Join(args, " "), strings.TrimSpace(line))
		}
	}
	return lines
}

type recordedRequest struct {
	method string
	path   string
	form   url.Values
}

// fakeHTTP is an httptest server that records every request and answers with
// respond, which is told how many requests came before this one.
type fakeHTTP struct {
	url string

	mu       sync.Mutex
	requests []recordedRequest
}

func newFakeHTTP(t *testing.T, respond func(earlier int, w http.ResponseWriter)) *fakeHTTP {
	t.Helper()
	f := &fakeHTTP{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		f.mu.Lock()
		earlier := len(f.requests)
		f.requests = append(f.requests, recordedRequest{method: r.Method, path: r.URL.Path, form: r.PostForm})
		f.mu.Unlock()
		respond(earlier, w)
	}))
	t.Cleanup(srv.Close)
	f.url = srv.URL
	return f
}

func (f *fakeHTTP) seen() []recordedRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.requests)
}

// tokenResponse has the fields of a Keycloak token response, in its order.
type tokenResponse struct {
	AccessToken      string `json:"access_token"`
	ExpiresIn        int    `json:"expires_in"`
	RefreshExpiresIn int    `json:"refresh_expires_in"`
	RefreshToken     string `json:"refresh_token"`
	TokenType        string `json:"token_type"`
	Scope            string `json:"scope"`
}

func TestMakeTokenRequiresAS(t *testing.T) {
	wantOffline(t, "token", "AS=alice")
	keycloak := newFakeHTTP(t, func(_ int, w http.ResponseWriter) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.MarshalWrite(w, tokenResponse{AccessToken: "must-not-be-requested", TokenType: "Bearer"})
	})

	for _, tc := range []struct {
		name string
		env  []string
		args []string
	}{
		{"dry run, AS not given", nil, []string{"-n", "token"}},
		{"dry run, AS only in the environment", []string{"AS=mallory"}, []string{"-n", "token"}},
		{"real run, AS not given", nil, []string{"token", "KEYCLOAK_URL=" + keycloak.url}},
		{"real run, AS only in the environment", []string{"AS=mallory"}, []string{"token", "KEYCLOAK_URL=" + keycloak.url}},
	} {
		stdout, stderr, err := runMake(t, tc.env, tc.args...)
		if err == nil {
			t.Errorf("%s: make %s succeeded, want it to fail\nstdout: %s", tc.name, strings.Join(tc.args, " "), stdout)
		}
		if !strings.Contains(stdout+stderr, asRequired) {
			t.Errorf("%s: output does not say %q:\n%s%s", tc.name, asRequired, stdout, stderr)
		}
	}
	if seen := keycloak.seen(); len(seen) != 0 {
		t.Errorf("make token without AS still asked Keycloak for a token: %+v", seen)
	}
}

func TestMakeTokenPrintsOnlyTheToken(t *testing.T) {
	lines := wantOffline(t, "token", "AS=alice")
	if def := "http://localhost:8081" + tokenPath; !strings.Contains(strings.Join(lines, ""), def) {
		t.Errorf("make -n token AS=alice does not post to %s:\n%s", def, strings.Join(lines, ""))
	}

	r := loadRealm(t)
	for _, user := range []string{"alice", "bob", "admin"} {
		access := "eyJhbGciOiJSUzI1NiJ9.access-" + user + ".c2ln"
		keycloak := newFakeHTTP(t, func(_ int, w http.ResponseWriter) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.MarshalWrite(w, tokenResponse{
				AccessToken:      access,
				ExpiresIn:        300,
				RefreshExpiresIn: 1800,
				RefreshToken:     "eyJhbGciOiJIUzUxMiJ9.refresh-" + user + ".c2ln",
				TokenType:        "Bearer",
				Scope:            "profile email",
			})
		})

		stdout, stderr, err := runMake(t, nil, "token", "AS="+user, "KEYCLOAK_URL="+keycloak.url)
		if err != nil {
			t.Fatalf("make token AS=%s: %v\n%s%s", user, err, stdout, stderr)
		}
		if stdout != access+"\n" {
			t.Errorf("make token AS=%s printed %q on stdout, want exactly the access token and a newline (%q)", user, stdout, access+"\n")
		}

		seen := keycloak.seen()
		if len(seen) != 1 {
			t.Fatalf("make token AS=%s made %d requests, want 1: %+v", user, len(seen), seen)
		}
		req := seen[0]
		if req.method != http.MethodPost || req.path != tokenPath {
			t.Errorf("make token AS=%s sent %s %s, want POST %s", user, req.method, req.path, tokenPath)
		}
		for name, want := range map[string]string{
			"grant_type": "password",
			"client_id":  "notes-cli",
			"username":   user,
			"password":   r.user(t, user).password(t),
		} {
			if got := req.form.Get(name); got != want {
				t.Errorf("make token AS=%s posted %s=%q, want %q", user, name, got, want)
			}
		}
	}
}

func TestMakeTokenFailsWhenGrantIsRefused(t *testing.T) {
	wantOffline(t, "token", "AS=alice")
	keycloak := newFakeHTTP(t, func(_ int, w http.ResponseWriter) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":"invalid_grant","error_description":"Invalid user credentials"}`))
	})

	stdout, stderr, err := runMake(t, nil, "token", "AS=alice", "KEYCLOAK_URL="+keycloak.url)
	if err == nil {
		t.Errorf("make token succeeded although Keycloak answered 401\n%s", stderr)
	}
	if stdout != "" {
		t.Errorf("make token printed %q on stdout after a refused grant, want nothing", stdout)
	}
	if seen := keycloak.seen(); len(seen) != 1 {
		t.Errorf("make token made %d requests, want exactly 1 (no retry of a refused grant): %+v", len(seen), seen)
	}
}

// readyzAfter answers 503 until it has been asked `failures` times, then 200.
func readyzAfter(failures int) func(int, http.ResponseWriter) {
	return func(earlier int, w http.ResponseWriter) {
		if earlier < failures {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte("ok"))
	}
}

func wantReadyzRequests(t *testing.T, api *fakeHTTP, want int) {
	t.Helper()
	seen := api.seen()
	if len(seen) != want {
		t.Errorf("wait-ready made %d requests, want %d", len(seen), want)
	}
	// A loop with no bound leaves thousands of requests; a few say enough.
	for _, req := range seen[:min(len(seen), want+1)] {
		if req.method != http.MethodGet || req.path != "/readyz" {
			t.Errorf("wait-ready sent %s %s, want GET /readyz", req.method, req.path)
		}
	}
}

func TestMakeWaitReadyReturnsOnceReady(t *testing.T) {
	wantOffline(t, "wait-ready")
	api := newFakeHTTP(t, readyzAfter(2))

	stdout, stderr, err := runMake(t, nil, "wait-ready", "API_URL="+api.url, "READY_TRIES=5", "READY_INTERVAL=0")
	if err != nil {
		t.Errorf("make wait-ready failed although /readyz answered 200 on the third request: %v\n%s%s", err, stdout, stderr)
	}
	wantReadyzRequests(t, api, 3)
}

func TestMakeWaitReadyGivesUp(t *testing.T) {
	wantOffline(t, "wait-ready")
	api := newFakeHTTP(t, readyzAfter(1000))

	stdout, stderr, err := runMake(t, nil, "wait-ready", "API_URL="+api.url, "READY_TRIES=3", "READY_INTERVAL=0")
	if err == nil {
		t.Errorf("make wait-ready succeeded although /readyz never answered 200\n%s%s", stdout, stderr)
	}
	wantReadyzRequests(t, api, 3)
}

// ---------------------------------------------------------------------------
// e2e/
// ---------------------------------------------------------------------------

// runGo runs the go tool in the repository root with the test's environment.
func runGo(t *testing.T, args ...string) (string, error) {
	t.Helper()
	out, err := boundedCommand(t, "go", args...).CombinedOutput()
	return string(out), err
}

func TestE2EPackage(t *testing.T) {
	const file = "e2e/e2e_test.go"
	src := readRoot(t, file)

	var tags []string
	for line := range strings.Lines(string(src)) {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "package ") {
			break
		}
		if constraint.IsGoBuild(line) {
			expr, err := constraint.Parse(line)
			if err != nil {
				t.Fatalf("%s: %q: %v", file, line, err)
			}
			tags = append(tags, expr.String())
		}
	}
	if !slices.Equal(tags, []string{"e2e"}) {
		t.Errorf("%s build constraints = %q, want exactly //go:build e2e", file, tags)
	}

	parsed, err := parser.ParseFile(token.NewFileSet(), file, src, parser.SkipObjectResolution)
	if err != nil {
		t.Fatalf("parse %s: %v", file, err)
	}
	var funcs []string
	for _, decl := range parsed.Decls {
		if fn, ok := decl.(*ast.FuncDecl); ok && fn.Recv == nil {
			funcs = append(funcs, fn.Name.Name)
		}
	}
	for _, want := range []string{"TestAcceptanceFlow", "TestNoTokenIs401"} {
		if !slices.Contains(funcs, want) {
			t.Errorf("%s declares no %s; top-level functions: %q", file, want, funcs)
		}
	}

	out, err := runGo(t, "list", "./...")
	if err != nil {
		t.Fatalf("go list ./...: %v\n%s", err, out)
	}
	for pkg := range strings.Lines(out) {
		if strings.HasSuffix(strings.TrimSpace(pkg), "/e2e") {
			t.Errorf("go list ./... includes %s; without -tags e2e the package must be excluded, or `go test ./...` needs the stack up", strings.TrimSpace(pkg))
		}
	}
	if out, err := runGo(t, "vet", "-tags", "e2e", "./e2e/"); err != nil {
		t.Errorf("go vet -tags e2e ./e2e/: %v\n%s", err, out)
	}
}

// TestEnvExample: .env.example documents API_PORT with the same default the
// compose file and the Makefile fall back to, and a real .env stays out of git
// and out of the image.
func TestEnvExample(t *testing.T) {
	example := string(readRoot(t, ".env.example"))
	if !slices.Contains(strings.Split(example, "\n"), "API_PORT=8082") {
		t.Errorf(".env.example does not set API_PORT=8082:\n%s", example)
	}
	if !strings.Contains(string(readRoot(t, "Makefile")), "API_PORT ?= 8082") {
		t.Error("Makefile does not default API_PORT to 8082")
	}
	for _, name := range []string{".gitignore", ".dockerignore"} {
		if !slices.Contains(strings.Fields(string(readRoot(t, name))), ".env") {
			t.Errorf("%s does not list .env", name)
		}
	}
}

// TestMakeE2EFollowsAPIPort: another port reaches both the readiness wait and
// the e2e tests, so the suite never talks to a different port than compose
// published.
func TestMakeE2EFollowsAPIPort(t *testing.T) {
	lines := dryRun(t, "e2e", "API_PORT=9000")

	if !slices.ContainsFunc(lines, func(l string) bool {
		return strings.Contains(l, "http://localhost:9000/readyz")
	}) {
		t.Errorf("make -n e2e API_PORT=9000 does not wait on port 9000:\n%s", strings.Join(lines, ""))
	}
	if !slices.ContainsFunc(lines, func(l string) bool {
		return goTestE2E.MatchString(l) && strings.Contains(l, "E2E_API_URL=http://localhost:9000")
	}) {
		t.Errorf("make -n e2e API_PORT=9000 does not point the e2e tests at port 9000:\n%s", strings.Join(lines, ""))
	}
}
