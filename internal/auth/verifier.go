package auth

import (
	"context"
	"crypto/rsa"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
)

// Reason says why a token was refused. It is a metrics label, so the set is
// closed and small (spec §8.2, plus bad_issuer: decisions D7).
type Reason string

const (
	ReasonExpired      Reason = "expired"
	ReasonBadSignature Reason = "bad_signature"
	ReasonBadAudience  Reason = "bad_audience"
	ReasonBadIssuer    Reason = "bad_issuer"
	ReasonMalformed    Reason = "malformed"
)

// Verifier checks Keycloak access tokens against a fixed issuer, JWKS URL and
// audience. Whether a token is accepted is decided by go-oidc alone; the
// Reason is only a classification of the refusal.
type Verifier struct {
	oidc     *oidc.IDTokenVerifier
	issuer   string
	audience string
}

// errNoSubject refuses a token go-oidc accepted but that names nobody:
// go-oidc does not look at sub.
var errNoSubject = errors.New("auth: token has no subject")

// NewVerifier fetches the JWKS once before returning, and fails when it cannot
// be fetched, the response is not 200, or it holds no RSA signing key.
// go-oidc's RemoteKeySet fetches lazily, so it cannot be what fails startup.
//
// hc is required: go-oidc would otherwise fall back to http.DefaultClient,
// which has no timeout. Every later JWKS fetch goes through hc as well.
//
// The startup fetch does not fill go-oidc's key cache (it is unexported), so
// the first Verify fetches the JWKS again (decisions D6).
func NewVerifier(ctx context.Context, issuerURL, jwksURL, audience string, hc *http.Client) (*Verifier, error) {
	var errs []error
	if hc == nil {
		errs = append(errs, errors.New("auth: HTTP client is nil"))
	}
	if issuerURL == "" {
		errs = append(errs, errors.New("auth: issuer URL is empty"))
	}
	if jwksURL == "" {
		errs = append(errs, errors.New("auth: JWKS URL is empty"))
	}
	if audience == "" {
		errs = append(errs, errors.New("auth: audience is empty"))
	}
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}

	if err := checkJWKS(ctx, hc, jwksURL); err != nil {
		return nil, err
	}

	// go-oidc takes its HTTP client from the context, not from a parameter;
	// without ClientContext every fetch would use http.DefaultClient.
	keys := oidc.NewRemoteKeySet(oidc.ClientContext(ctx, hc), jwksURL)
	// Every field is written out, so no check rests on a package default.
	cfg := &oidc.Config{
		ClientID:                   audience,
		SupportedSigningAlgs:       []string{oidc.RS256},
		SkipClientIDCheck:          false,
		SkipExpiryCheck:            false,
		SkipIssuerCheck:            false,
		InsecureSkipSignatureCheck: false, // true would also allow alg "none"
		Now:                        time.Now,
	}
	return &Verifier{
		oidc:     oidc.NewVerifier(issuerURL, keys, cfg),
		issuer:   issuerURL,
		audience: audience,
	}, nil
}

// checkJWKS fetches jwksURL with hc and fails unless it answers 200 with at
// least one RSA key usable for RS256 signatures. Keys go-jose cannot parse are
// skipped, as go-oidc itself skips them.
func checkJWKS(ctx context.Context, hc *http.Client, jwksURL string) (err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, jwksURL, nil)
	if err != nil {
		return fmt.Errorf("auth: JWKS request: %w", err)
	}
	resp, err := hc.Do(req)
	if err != nil {
		return fmt.Errorf("auth: fetch JWKS: %w", err)
	}
	defer func() { err = errors.Join(err, resp.Body.Close()) }()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("auth: fetch JWKS: status %d", resp.StatusCode)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("auth: read JWKS: %w", err)
	}
	var doc struct {
		Keys []jsontext.Value `json:"keys"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return fmt.Errorf("auth: decode JWKS: %w", err)
	}

	usable := 0
	for _, raw := range doc.Keys {
		var k jose.JSONWebKey
		if k.UnmarshalJSON(raw) != nil {
			continue
		}
		if isRSASigningKey(k) {
			usable++
		}
	}
	if usable == 0 {
		return fmt.Errorf("auth: JWKS at %s has no RSA signing key", jwksURL)
	}
	return nil
}

// isRSASigningKey reports whether k can verify an RS256 signature. alg and use
// are both optional (RFC 7517), so their absence counts as usable; an
// encryption key does not.
func isRSASigningKey(k jose.JSONWebKey) bool {
	if _, ok := k.Key.(*rsa.PublicKey); !ok {
		return false
	}
	return k.Use != "enc" && (k.Algorithm == "" || k.Algorithm == string(jose.RS256))
}

// tokenClaims are the claims a verified token maps to a User from.
type tokenClaims struct {
	PreferredUsername string `json:"preferred_username"`
	RealmAccess       struct {
		Roles []string `json:"roles"`
	} `json:"realm_access"`
}

// Verify returns the token's User, or a Reason and an error. On success the
// Reason is empty.
//
// ctx is the request's: it bounds how long Verify waits for a JWKS fetch.
func (v *Verifier) Verify(ctx context.Context, raw string) (User, Reason, error) {
	tok, err := v.oidc.Verify(ctx, raw)
	if err != nil {
		return User{}, v.classify(raw, err), fmt.Errorf("auth: verify token: %w", err)
	}
	var c tokenClaims
	if err := tok.Claims(&c); err != nil {
		return User{}, ReasonMalformed, fmt.Errorf("auth: decode claims: %w", err)
	}
	if tok.Subject == "" {
		return User{}, ReasonMalformed, errNoSubject
	}
	return User{ID: tok.Subject, Username: c.PreferredUsername, Roles: c.RealmAccess.Roles}, "", nil
}

// classify names why go-oidc refused raw. It runs only after go-oidc said no
// and decides only the label, never acceptance. The iss and aud it reads are
// unverified, so a forged token with a wrong iss is labelled bad_issuer
// (decisions D7).
func (v *Verifier) classify(raw string, err error) Reason {
	tok, perr := jwt.ParseSigned(raw, []jose.SignatureAlgorithm{jose.RS256})
	if perr != nil {
		return ReasonMalformed
	}
	if _, ok := errors.AsType[*oidc.TokenExpiredError](err); ok {
		return ReasonExpired
	}
	var c jwt.Claims
	if tok.UnsafeClaimsWithoutVerification(&c) != nil {
		return ReasonMalformed
	}
	if c.Issuer != v.issuer {
		return ReasonBadIssuer
	}
	if !slices.Contains(c.Audience, v.audience) {
		return ReasonBadAudience
	}
	// Includes a JWKS that could not be fetched: go-oidc wraps that with %v,
	// so it cannot be told apart from a signature that does not match.
	return ReasonBadSignature
}
