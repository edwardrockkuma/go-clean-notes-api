// Package config loads the API's settings from environment variables and
// validates them at startup.
package config

import (
	"cmp"
	"errors"
	"fmt"
	"time"
)

// Config holds every setting the API reads at startup. OpenTelemetry is
// configured by the SDK's own OTEL_* variables and is deliberately absent.
type Config struct {
	HTTPAddr        string
	DatabaseURL     string
	OIDCIssuerURL   string
	OIDCJWKSURL     string
	OIDCAudience    string
	RequestTimeout  time.Duration
	ShutdownTimeout time.Duration
}

// Load builds a Config from getenv, applying defaults and reporting every
// problem it finds in one error. It reads nothing but getenv.
func Load(getenv func(string) string) (Config, error) {
	var errs []error

	required := func(name string) string {
		v := getenv(name)
		if v == "" {
			errs = append(errs, fmt.Errorf("missing required environment variable %s", name))
		}
		return v
	}
	duration := func(name, fallback string) time.Duration {
		d, err := parseDuration(getenv, name, fallback)
		if err != nil {
			errs = append(errs, err)
		}
		return d
	}

	cfg := Config{
		HTTPAddr:        cmp.Or(getenv("HTTP_ADDR"), ":8080"),
		DatabaseURL:     required("DATABASE_URL"),
		OIDCIssuerURL:   required("OIDC_ISSUER_URL"),
		OIDCJWKSURL:     required("OIDC_JWKS_URL"),
		OIDCAudience:    cmp.Or(getenv("OIDC_AUDIENCE"), "notes-api"),
		RequestTimeout:  duration("REQUEST_TIMEOUT", "10s"),
		ShutdownTimeout: duration("SHUTDOWN_TIMEOUT", "20s"),
	}
	if err := errors.Join(errs...); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// parseDuration reads name from getenv, falling back to fallback when it is
// unset, and accepts only a positive duration. The fallback is applied to the
// string, never to the parsed value, so an explicit "0s" is still refused.
func parseDuration(getenv func(string) string, name, fallback string) (time.Duration, error) {
	d, err := time.ParseDuration(cmp.Or(getenv(name), fallback))
	if err != nil {
		return 0, fmt.Errorf("invalid %s: %w", name, err)
	}
	if d <= 0 {
		return 0, fmt.Errorf("invalid %s: must be positive, got %s", name, d)
	}
	return d, nil
}
