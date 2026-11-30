// Acceptance tests for loading configuration from the environment
// (backend-harness ticket GCN-1).
package config_test

import (
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/edwardrockkuma/go-clean-notes-api/internal/platform/config"
)

var requiredNames = []string{"DATABASE_URL", "OIDC_ISSUER_URL", "OIDC_JWKS_URL"}

const (
	databaseURL = "postgres://notes:secret@db:5432/notes"
	issuerURL   = "http://keycloak:8080/realms/notes"
	jwksURL     = "http://keycloak:8080/realms/notes/protocol/openid-connect/certs"
)

// fakeEnv answers getenv from vars; a key that is absent reads as "".
func fakeEnv(vars map[string]string) func(string) string {
	return func(key string) string { return vars[key] }
}

func requiredOnly() map[string]string {
	return map[string]string{
		"DATABASE_URL":    databaseURL,
		"OIDC_ISSUER_URL": issuerURL,
		"OIDC_JWKS_URL":   jwksURL,
	}
}

// with returns a copy of base with extra applied on top.
func with(base, extra map[string]string) map[string]string {
	merged := maps.Clone(base)
	maps.Copy(merged, extra)
	return merged
}

func TestLoad_Defaults(t *testing.T) {
	t.Run("only_required", func(t *testing.T) {
		env := with(requiredOnly(), map[string]string{
			"OTEL_EXPORTER_OTLP_ENDPOINT": "http://collector:4318",
		})

		got, err := config.Load(fakeEnv(env))
		if err != nil {
			t.Fatalf("Load() error = %v, want nil", err)
		}
		want := config.Config{
			HTTPAddr:        ":8080",
			DatabaseURL:     databaseURL,
			OIDCIssuerURL:   issuerURL,
			OIDCJWKSURL:     jwksURL,
			OIDCAudience:    "notes-api",
			RequestTimeout:  10 * time.Second,
			ShutdownTimeout: 20 * time.Second,
		}
		if got != want {
			t.Errorf("Load() = %+v\nwant     %+v", got, want)
		}
	})

	t.Run("all_set", func(t *testing.T) {
		env := with(requiredOnly(), map[string]string{
			"HTTP_ADDR":        "127.0.0.1:9090",
			"OIDC_AUDIENCE":    "notes-api-staging",
			"REQUEST_TIMEOUT":  "3s",
			"SHUTDOWN_TIMEOUT": "45s",
		})

		got, err := config.Load(fakeEnv(env))
		if err != nil {
			t.Fatalf("Load() error = %v, want nil", err)
		}
		want := config.Config{
			HTTPAddr:        "127.0.0.1:9090",
			DatabaseURL:     databaseURL,
			OIDCIssuerURL:   issuerURL,
			OIDCJWKSURL:     jwksURL,
			OIDCAudience:    "notes-api-staging",
			RequestTimeout:  3 * time.Second,
			ShutdownTimeout: 45 * time.Second,
		}
		if got != want {
			t.Errorf("Load() = %+v\nwant     %+v", got, want)
		}
	})

	t.Run("no_otel_field", func(t *testing.T) {
		typ := reflect.TypeFor[config.Config]()
		var got []string
		for i := range typ.NumField() {
			got = append(got, typ.Field(i).Name)
		}
		want := []string{
			"HTTPAddr", "DatabaseURL", "OIDCIssuerURL", "OIDCJWKSURL",
			"OIDCAudience", "RequestTimeout", "ShutdownTimeout",
		}
		slices.Sort(got)
		slices.Sort(want)
		if !slices.Equal(got, want) {
			t.Errorf("Config fields = %v, want exactly %v", got, want)
		}
	})
}

func TestLoad_MissingRequired(t *testing.T) {
	t.Run("all_three", func(t *testing.T) {
		_, err := config.Load(fakeEnv(map[string]string{}))
		if err == nil {
			t.Fatal("Load() with no required variables returned nil error")
		}
		for _, name := range requiredNames {
			if !strings.Contains(err.Error(), name) {
				t.Errorf("Load() error %q does not name %s", err, name)
			}
		}
	})

	for _, missing := range requiredNames {
		t.Run("only_"+missing, func(t *testing.T) {
			env := requiredOnly()
			delete(env, missing)

			_, err := config.Load(fakeEnv(env))
			if err == nil {
				t.Fatalf("Load() without %s returned nil error", missing)
			}
			msg := err.Error()
			if !strings.Contains(msg, missing) {
				t.Errorf("Load() error %q does not name %s", msg, missing)
			}
			for _, other := range requiredNames {
				if other != missing && strings.Contains(msg, other) {
					t.Errorf("Load() error %q names %s, which is set", msg, other)
				}
			}
		})
	}
}

func TestLoad_BadDuration(t *testing.T) {
	for _, name := range []string{"REQUEST_TIMEOUT", "SHUTDOWN_TIMEOUT"} {
		t.Run(name, func(t *testing.T) {
			env := with(requiredOnly(), map[string]string{name: "abc"})

			_, err := config.Load(fakeEnv(env))
			if err == nil {
				t.Fatalf("Load() with %s=abc returned nil error", name)
			}
			if !strings.Contains(err.Error(), name) {
				t.Errorf("Load() error %q does not name %s", err, name)
			}
		})
	}
}

func TestLoad_NonPositiveDuration(t *testing.T) {
	cases := []struct {
		name, key, value string
	}{
		{"SHUTDOWN_TIMEOUT_zero", "SHUTDOWN_TIMEOUT", "0s"},
		{"SHUTDOWN_TIMEOUT_negative", "SHUTDOWN_TIMEOUT", "-5s"},
		{"REQUEST_TIMEOUT_zero", "REQUEST_TIMEOUT", "0s"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := with(requiredOnly(), map[string]string{tc.key: tc.value})

			_, err := config.Load(fakeEnv(env))
			if err == nil {
				t.Fatalf("Load() with %s=%s returned nil error", tc.key, tc.value)
			}
			if !strings.Contains(err.Error(), tc.key) {
				t.Errorf("Load() error %q does not name %s", err, tc.key)
			}
		})
	}
}
