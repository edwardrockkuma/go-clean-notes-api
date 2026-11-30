// Package authtest is a fake Keycloak for tests: an httptest server publishing
// a JWKS for an RSA key generated per Issuer, and a Token method that signs
// access tokens with it.
//
// It is an ordinary package rather than a _test.go file because the router
// tests in internal/server need it too (decisions D2 gives the same reason
// for notetest).
package authtest

import (
	"cmp"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
)

const (
	// DefaultAudience is the aud a TokenOpts with no Audience gets.
	DefaultAudience = "notes-api"
	// DefaultSubject is the sub a TokenOpts with no Subject gets.
	DefaultSubject = "test-user"
	// KeyID is the kid of the key the JWKS publishes, and the kid a
	// TokenOpts with no KID gets.
	KeyID = "test-key"

	realmPath = "/realms/notes"
	jwksPath  = realmPath + "/protocol/openid-connect/certs"
)

// TokenOpts describes the token Token signs. Every zero value means a valid
// token from this Issuer: Subject DefaultSubject, Audience [DefaultAudience],
// Issuer IssuerURL(), Expiry one hour from now, KID KeyID. A zero Username
// leaves preferred_username out; nil Roles leaves realm_access out.
type TokenOpts struct {
	Subject  string
	Username string
	Roles    []string
	Audience []string
	Issuer   string
	Expiry   time.Time
	// SignWithOtherKey signs with a second RSA key the JWKS never
	// publishes. The header still carries KID (or KeyID).
	SignWithOtherKey bool
	KID              string
}

// Issuer is a running fake identity provider.
type Issuer struct {
	srv      *httptest.Server
	key      *rsa.PrivateKey
	otherKey *rsa.PrivateKey
}

// NewIssuer starts an Issuer and closes it when t ends.
func NewIssuer(t *testing.T) *Issuer {
	t.Helper()
	iss := &Issuer{key: newKey(t), otherKey: newKey(t)}

	set := jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{
		Key:       &iss.key.PublicKey,
		KeyID:     KeyID,
		Algorithm: string(jose.RS256),
		Use:       "sig",
	}}}
	body, err := json.Marshal(set)
	if err != nil {
		t.Fatalf("authtest: marshal JWKS: %v", err)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET "+jwksPath, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(body)
	})
	iss.srv = httptest.NewServer(mux)
	t.Cleanup(iss.Close)
	return iss
}

func newKey(t *testing.T) *rsa.PrivateKey {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("authtest: generate RSA key: %v", err)
	}
	return key
}

// IssuerURL is the iss this Issuer's tokens carry by default.
func (i *Issuer) IssuerURL() string { return i.srv.URL + realmPath }

// JWKSURL is where the public key is published.
func (i *Issuer) JWKSURL() string { return i.srv.URL + jwksPath }

// Close stops the server, so the JWKS can no longer be fetched. It is safe to
// call more than once.
func (i *Issuer) Close() { i.srv.Close() }

// Token signs an RS256 access token described by o.
func (i *Issuer) Token(t *testing.T, o TokenOpts) string {
	t.Helper()
	key := i.key
	if o.SignWithOtherKey {
		key = i.otherKey
	}
	opts := (&jose.SignerOptions{}).
		WithType("JWT").
		WithHeader(jose.HeaderKey("kid"), cmp.Or(o.KID, KeyID))
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: key}, opts)
	if err != nil {
		t.Fatalf("authtest: new signer: %v", err)
	}

	aud := o.Audience
	if len(aud) == 0 {
		aud = []string{DefaultAudience}
	}
	now := time.Now()
	claims := jwt.Claims{
		Issuer:   cmp.Or(o.Issuer, i.IssuerURL()),
		Subject:  cmp.Or(o.Subject, DefaultSubject),
		Audience: jwt.Audience(aud),
		Expiry:   jwt.NewNumericDate(cmp.Or(o.Expiry, now.Add(time.Hour))),
		IssuedAt: jwt.NewNumericDate(now),
	}
	extra := map[string]any{}
	if o.Username != "" {
		extra["preferred_username"] = o.Username
	}
	if o.Roles != nil {
		extra["realm_access"] = map[string]any{"roles": o.Roles}
	}

	raw, err := jwt.Signed(signer).Claims(claims).Claims(extra).Serialize()
	if err != nil {
		t.Fatalf("authtest: sign token: %v", err)
	}
	return raw
}
