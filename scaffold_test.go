// Acceptance tests for the module scaffold: go.mod and its tool pins, the
// repository files, the Makefile targets and the cmd/api entry point
// (backend-harness ticket GCN-1).
package gocleannotesapi

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

const (
	modulePath = "github.com/edwardrockkuma/go-clean-notes-api"

	// isolatedDockerConfig is the only acceptable content of
	// .docker-isolated/config.json: an empty {} lets the docker CLI fall back
	// to the macOS keychain credential helper.
	isolatedDockerConfig = `{"auths":{"isolation.invalid":{}}}`

	// commandTimeout bounds every subprocess, so a hung command fails the
	// test instead of stalling it.
	commandTimeout = 2 * time.Minute
)

var requiredNames = []string{"DATABASE_URL", "OIDC_ISSUER_URL", "OIDC_JWKS_URL"}

// runCmd runs name in dir and returns its combined output. A nil env inherits
// the test's environment; a non-nil env, even an empty one, replaces it.
func runCmd(t *testing.T, dir string, env []string, name string, args ...string) (string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), commandTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = dir
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func TestGoMod(t *testing.T) {
	t.Run("module", func(t *testing.T) {
		out, err := runCmd(t, ".", nil, "go", "list", "-m", "-f", "{{.Path}} {{.GoVersion}}")
		if err != nil {
			t.Fatalf("go list -m: %v\n%s", err, out)
		}
		if got, want := strings.TrimSpace(out), modulePath+" 1.27"; got != want {
			t.Errorf("module path and go version = %q, want %q", got, want)
		}
	})

	t.Run("tools", func(t *testing.T) {
		out, err := runCmd(t, ".", nil, "go", "list", "-f", "{{.ImportPath}} {{.Module.Version}}", "tool")
		if err != nil {
			t.Fatalf("go list tool: %v\n%s", err, out)
		}
		lines := slices.Collect(strings.SplitSeq(strings.TrimSpace(out), "\n"))
		for _, want := range []string{
			"github.com/oapi-codegen/oapi-codegen/v2/cmd/oapi-codegen v2.8.2",
			"github.com/sqlc-dev/sqlc/cmd/sqlc v1.31.1",
		} {
			if !slices.Contains(lines, want) {
				t.Errorf("go list tool output lacks %q; got:\n%s", want, out)
			}
		}
	})
}

func TestLicense(t *testing.T) {
	data, err := os.ReadFile("LICENSE")
	if err != nil {
		t.Fatalf("read LICENSE: %v", err)
	}
	text := string(data)
	for _, want := range []string{
		"MIT License",
		"Copyright (c) 2026 ",
		"Permission is hereby granted, free of charge, to any person obtaining a copy",
		`THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND`,
	} {
		if !strings.Contains(text, want) {
			t.Errorf("LICENSE lacks %q", want)
		}
	}
}

func TestGitignore(t *testing.T) {
	data, err := os.ReadFile(".gitignore")
	if err != nil {
		t.Fatalf("read .gitignore: %v", err)
	}
	var lines []string
	for line := range strings.Lines(string(data)) {
		lines = append(lines, strings.TrimSpace(line))
	}
	for _, want := range []string{".docker-isolated/", "bin/"} {
		if !slices.Contains(lines, want) {
			t.Errorf(".gitignore has no line %q", want)
		}
	}
}

func TestMakefileTargets(t *testing.T) {
	cases := []struct {
		target, want string
	}{
		{"generate", "go generate ./..."},
		{"test", "go test -race ./..."},
		{"lint", "go run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.15.0"},
		{"vuln", "go run golang.org/x/vuln/cmd/govulncheck@v1.9.0"},
	}
	for _, tc := range cases {
		t.Run(tc.target, func(t *testing.T) {
			out, err := runCmd(t, ".", nil, "make", "-n", tc.target)
			if err != nil {
				t.Fatalf("make -n %s: %v\n%s", tc.target, err, out)
			}
			if !strings.Contains(out, tc.want) {
				t.Errorf("make -n %s prints:\n%s\nwant it to contain %q", tc.target, out, tc.want)
			}
		})
	}
}

// dockerConfigFixture copies the repository's Makefile into a fresh directory
// and makes a fake HOME, so `make docker-config` never touches the real
// repository or the real ~/.docker.
func dockerConfigFixture(t *testing.T, withPlugins bool) (repo, home string) {
	t.Helper()
	data, err := os.ReadFile("Makefile")
	if err != nil {
		t.Fatalf("read Makefile: %v", err)
	}
	repo, home = t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(repo, "Makefile"), data, 0o644); err != nil {
		t.Fatalf("copy Makefile: %v", err)
	}
	if withPlugins {
		if err := os.MkdirAll(filepath.Join(home, ".docker", "cli-plugins"), 0o755); err != nil {
			t.Fatalf("create fake cli-plugins: %v", err)
		}
	}
	return repo, home
}

func makeDockerConfig(t *testing.T, repo, home string) {
	t.Helper()
	env := []string{"PATH=" + os.Getenv("PATH"), "HOME=" + home}
	if out, err := runCmd(t, repo, env, "make", "docker-config"); err != nil {
		t.Fatalf("make docker-config: %v\n%s", err, out)
	}
}

func assertIsolatedConfig(t *testing.T, repo string) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(repo, ".docker-isolated", "config.json"))
	if err != nil {
		t.Fatalf("read .docker-isolated/config.json: %v", err)
	}
	if got := strings.TrimSpace(string(data)); got != isolatedDockerConfig {
		t.Errorf(".docker-isolated/config.json = %q, want %q", got, isolatedDockerConfig)
	}
}

func assertLinksToPlugins(t *testing.T, repo, home string) {
	t.Helper()
	link := filepath.Join(repo, ".docker-isolated", "cli-plugins")
	info, err := os.Lstat(link)
	if err != nil {
		t.Fatalf("lstat .docker-isolated/cli-plugins: %v", err)
	}
	if info.Mode()&fs.ModeSymlink == 0 {
		t.Fatalf(".docker-isolated/cli-plugins is %v, want a symlink", info.Mode())
	}
	got, err := filepath.EvalSymlinks(link)
	if err != nil {
		t.Fatalf("resolve .docker-isolated/cli-plugins: %v", err)
	}
	want, err := filepath.EvalSymlinks(filepath.Join(home, ".docker", "cli-plugins"))
	if err != nil {
		t.Fatalf("resolve fake ~/.docker/cli-plugins: %v", err)
	}
	if got != want {
		t.Errorf(".docker-isolated/cli-plugins resolves to %s, want %s", got, want)
	}
}

func assertAbsent(t *testing.T, path, why string) {
	t.Helper()
	if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("%s exists (lstat err = %v); %s", path, err, why)
	}
}

func TestMakefileDockerConfig(t *testing.T) {
	t.Run("with_cli_plugins", func(t *testing.T) {
		repo, home := dockerConfigFixture(t, true)
		makeDockerConfig(t, repo, home)

		assertIsolatedConfig(t, repo)
		assertLinksToPlugins(t, repo, home)
		assertAbsent(t, filepath.Join(home, ".docker", "config.json"),
			"docker-config must write inside the repository, not into ~/.docker")
	})

	t.Run("without_cli_plugins", func(t *testing.T) {
		repo, home := dockerConfigFixture(t, false)
		makeDockerConfig(t, repo, home)

		assertIsolatedConfig(t, repo)
		assertAbsent(t, filepath.Join(repo, ".docker-isolated", "cli-plugins"),
			"with no ~/.docker/cli-plugins the symlink must be skipped, not left dangling")
	})

	t.Run("rerun", func(t *testing.T) {
		repo, home := dockerConfigFixture(t, true)
		makeDockerConfig(t, repo, home)
		makeDockerConfig(t, repo, home)

		assertIsolatedConfig(t, repo)
		assertLinksToPlugins(t, repo, home)
		assertAbsent(t, filepath.Join(home, ".docker", "cli-plugins", "cli-plugins"),
			"a second run must replace the symlink, not create one inside ~/.docker/cli-plugins")
	})
}

func TestAPIExitsOnBadConfig(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "api")
	if out, err := runCmd(t, ".", nil, "go", "build", "-o", bin, "./cmd/api"); err != nil {
		t.Fatalf("go build ./cmd/api: %v\n%s", err, out)
	}

	out, err := runCmd(t, ".", []string{}, bin)
	exitErr, ok := errors.AsType[*exec.ExitError](err)
	if !ok {
		t.Fatalf("api with an empty environment: err = %v, want exit status 1; output:\n%s", err, out)
	}
	if code := exitErr.ExitCode(); code != 1 {
		t.Errorf("api exit code = %d, want 1; output:\n%s", code, out)
	}
	for _, name := range requiredNames {
		if !strings.Contains(out, name) {
			t.Errorf("api output does not name %s; output:\n%s", name, out)
		}
	}
}
