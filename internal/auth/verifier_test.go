// Acceptance tests for token verification: which tokens go-oidc accepts, what
// a verified token maps to, and which Reason a refusal is classified as for
// metrics (backend-harness ticket GCN-4).
//
// Everything runs on local httptest servers: authtest.Issuer for tokens the
// fake Keycloak signs, and small servers here for JWKS responses the issuer
// never produces (empty, non-200, no RSA signing key, one that hangs). Expired
// tokens carry a fixed past date; nothing waits for a token to expire.
package auth_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"

	"github.com/edwardrockkuma/go-clean-notes-api/internal/auth"
	"github.com/edwardrockkuma/go-clean-notes-api/internal/auth/authtest"
)

const audience = "notes-api"

// expiredAt is a fixed instant long past, so an expired token is expired by
// construction rather than by waiting.
var expiredAt = time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)

const (
	// verifyDeadline is the request context's deadline in Review Focus 5.
	verifyDeadline = 2 * time.Second
	// giveUp is how long a test waits for Verify before failing. It is
	// longer than verifyDeadline and much shorter than testClient's timeout,
	// so a Verify that ignores its context fails here instead of hanging.
	giveUp = 5 * time.Second
)

// testClient's timeout is far longer than any deadline in these tests, so a
// call that ends in time ended because of its context, not the client.
func testClient() *http.Client { return &http.Client{Timeout: 30 * time.Second} }

func newVerifier(t *testing.T, iss *authtest.Issuer) *auth.Verifier {
	t.Helper()
	v, err := auth.NewVerifier(t.Context(), iss.IssuerURL(), iss.JWKSURL(), audience, testClient())
	if err != nil {
		t.Fatalf("NewVerifier against a running issuer: %v", err)
	}
	if v == nil {
		t.Fatal("NewVerifier returned a nil Verifier and no error")
	}
	return v
}

func newRSAKey(t *testing.T) *rsa.PrivateKey {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate RSA key: %v", err)
	}
	return key
}

// rsaSigningKey is key's public half as Keycloak publishes a signing key.
func rsaSigningKey(key *rsa.PrivateKey, kid string) jose.JSONWebKey {
	return jose.JSONWebKey{Key: &key.PublicKey, KeyID: kid, Algorithm: string(jose.RS256), Use: "sig"}
}

// jwksOf is the JWKS document publishing keys.
func jwksOf(t *testing.T, keys ...jose.JSONWebKey) string {
	t.Helper()
	b, err := json.Marshal(jose.JSONWebKeySet{Keys: keys})
	if err != nil {
		t.Fatalf("marshal JWKS: %v", err)
	}
	return string(b)
}

// serveJWKS answers every request with status and body, and returns its URL.
func serveJWKS(t *testing.T, status int, body string) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

// hangingJWKS serves body until hang is called. From then on every request
// blocks until the test ends: an endpoint that accepts the connection and
// never answers.
func hangingJWKS(t *testing.T, body string) (url string, hang func()) {
	t.Helper()
	var hanging atomic.Bool
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if hanging.Load() {
			<-release
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}))
	// Cleanups run last-registered first: unblock the handlers, then close.
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(release) })
	return srv.URL, func() { hanging.Store(true) }
}

// claimsFor are the claims of a token that would be valid for iss, before
// anything signs them.
func claimsFor(issuerURL string) map[string]any {
	return map[string]any{
		"iss":                issuerURL,
		"sub":                "u-1",
		"aud":                audience,
		"exp":                time.Now().Add(time.Hour).Unix(),
		"preferred_username": "alice",
	}
}

// rs256Token signs claims with key, carrying kid in the header.
func rs256Token(t *testing.T, key *rsa.PrivateKey, kid string, claims map[string]any) string {
	t.Helper()
	opts := (&jose.SignerOptions{}).WithType("JWT").WithHeader(jose.HeaderKey("kid"), kid)
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: key}, opts)
	if err != nil {
		t.Fatalf("new RS256 signer: %v", err)
	}
	raw, err := jwt.Signed(signer).Claims(claims).Serialize()
	if err != nil {
		t.Fatalf("sign RS256 token: %v", err)
	}
	return raw
}

// hs256Token signs claims with a shared secret: the algorithm-confusion
// shape, which must never be accepted where RS256 is expected.
func hs256Token(t *testing.T, claims map[string]any) string {
	t.Helper()
	opts := (&jose.SignerOptions{}).WithType("JWT").WithHeader(jose.HeaderKey("kid"), authtest.KeyID)
	secret := []byte("0123456789abcdef0123456789abcdef")
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.HS256, Key: secret}, opts)
	if err != nil {
		t.Fatalf("new HS256 signer: %v", err)
	}
	raw, err := jwt.Signed(signer).Claims(claims).Serialize()
	if err != nil {
		t.Fatalf("sign HS256 token: %v", err)
	}
	return raw
}

// unsignedToken is an `alg: none` token. go-jose has no signer for it, so it
// is assembled by hand: header and payload, and an empty signature.
func unsignedToken(t *testing.T, claims map[string]any) string {
	t.Helper()
	payload, err := json.Marshal(claims)
	if err != nil {
		t.Fatalf("marshal claims: %v", err)
	}
	enc := base64.RawURLEncoding
	return enc.EncodeToString([]byte(`{"alg":"none","typ":"JWT"}`)) + "." + enc.EncodeToString(payload) + "."
}

func assertNoUser(t *testing.T, u auth.User) {
	t.Helper()
	if u.ID != "" || u.Username != "" || len(u.Roles) != 0 {
		t.Errorf("got user %+v alongside a refusal, want the zero User", u)
	}
}

// assertRefusedInTime runs Verify under a verifyDeadline context and fails
// the test if it has not returned within giveUp.
func assertRefusedInTime(t *testing.T, v *auth.Verifier, raw string, want auth.Reason) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), verifyDeadline)
	defer cancel()

	type result struct {
		user   auth.User
		reason auth.Reason
		err    error
	}
	done := make(chan result, 1)
	go func() {
		u, reason, err := v.Verify(ctx, raw)
		done <- result{u, reason, err}
	}()

	select {
	case res := <-done:
		if res.err == nil {
			t.Fatalf("Verify accepted the token (user %+v), want a refusal", res.user)
		}
		if res.reason != want {
			t.Errorf("got reason %q (err %v), want %q", res.reason, res.err, want)
		}
		assertNoUser(t, res.user)
	case <-time.After(giveUp):
		t.Fatalf("Verify had not returned %v after the start of a %v context: it does not honour the request context", giveUp, verifyDeadline)
	}
}

func TestNewVerifier_JWKSUnreachable(t *testing.T) {
	rsaKey := newRSAKey(t)
	ecKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate EC key: %v", err)
	}
	closed := httptest.NewServer(http.NotFoundHandler())
	closedURL := closed.URL + "/certs"
	closed.Close()

	refused := []struct {
		name, jwksURL string
	}{
		{"connection refused", closedURL},
		// The body is a usable key set: only the status is wrong.
		{"status 500", serveJWKS(t, http.StatusInternalServerError, jwksOf(t, rsaSigningKey(rsaKey, "k1")))},
		{"empty key set", serveJWKS(t, http.StatusOK, `{"keys":[]}`)},
		{"not JSON", serveJWKS(t, http.StatusOK, `<html>maintenance</html>`)},
		{"only an EC key", serveJWKS(t, http.StatusOK, jwksOf(t,
			jose.JSONWebKey{Key: &ecKey.PublicKey, KeyID: "ec", Algorithm: string(jose.ES256), Use: "sig"}))},
		// Keycloak publishes an RSA-OAEP key next to its signing key; on its
		// own it can verify nothing.
		{"only an RSA encryption key", serveJWKS(t, http.StatusOK, jwksOf(t,
			jose.JSONWebKey{Key: &rsaKey.PublicKey, KeyID: "enc", Algorithm: string(jose.RSA_OAEP), Use: "enc"}))},
	}
	for _, tc := range refused {
		t.Run(tc.name, func(t *testing.T) {
			v, err := auth.NewVerifier(t.Context(), "https://issuer.test/realms/notes", tc.jwksURL, audience, testClient())
			if err == nil {
				t.Fatal("got a Verifier, want an error")
			}
			if v != nil {
				t.Error("got a non-nil Verifier alongside the error")
			}
		})
	}

	// The check must not be stricter than Keycloak's real key sets.
	accepted := []struct {
		name, jwksURL string
	}{
		{"signing key among an encryption key and an EC key", serveJWKS(t, http.StatusOK, jwksOf(t,
			jose.JSONWebKey{Key: &rsaKey.PublicKey, KeyID: "enc", Algorithm: string(jose.RSA_OAEP), Use: "enc"},
			jose.JSONWebKey{Key: &ecKey.PublicKey, KeyID: "ec", Algorithm: string(jose.ES256), Use: "sig"},
			rsaSigningKey(rsaKey, "sig")))},
		{"RSA key with no alg or use", serveJWKS(t, http.StatusOK, jwksOf(t,
			jose.JSONWebKey{Key: &rsaKey.PublicKey, KeyID: "bare"}))},
	}
	for _, tc := range accepted {
		t.Run(tc.name, func(t *testing.T) {
			v, err := auth.NewVerifier(t.Context(), "https://issuer.test/realms/notes", tc.jwksURL, audience, testClient())
			if err != nil {
				t.Fatalf("got %v, want a Verifier", err)
			}
			if v == nil {
				t.Fatal("got a nil Verifier and no error")
			}
		})
	}
}

func TestNewVerifier_InvalidArguments(t *testing.T) {
	iss := authtest.NewIssuer(t)
	cases := []struct {
		name                         string
		issuerURL, jwksURL, audience string
		hc                           *http.Client
	}{
		{"nil HTTP client", iss.IssuerURL(), iss.JWKSURL(), audience, nil},
		{"empty issuer URL", "", iss.JWKSURL(), audience, testClient()},
		{"empty JWKS URL", iss.IssuerURL(), "", audience, testClient()},
		{"empty audience", iss.IssuerURL(), iss.JWKSURL(), "", testClient()},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			v, err := auth.NewVerifier(t.Context(), tc.issuerURL, tc.jwksURL, tc.audience, tc.hc)
			if err == nil {
				t.Fatal("got a Verifier, want an error")
			}
			if v != nil {
				t.Error("got a non-nil Verifier alongside the error")
			}
		})
	}
}

// countingTransport counts the requests that went through it.
type countingTransport struct{ n atomic.Int32 }

func (c *countingTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	c.n.Add(1)
	return http.DefaultTransport.RoundTrip(r)
}

func TestNewVerifier_UsesGivenClient(t *testing.T) {
	iss := authtest.NewIssuer(t)
	ct := &countingTransport{}
	hc := &http.Client{Transport: ct, Timeout: 30 * time.Second}

	v, err := auth.NewVerifier(t.Context(), iss.IssuerURL(), iss.JWKSURL(), audience, hc)
	if err != nil {
		t.Fatalf("NewVerifier: %v", err)
	}
	afterNew := ct.n.Load()
	if afterNew == 0 {
		t.Error("NewVerifier fetched the JWKS without the given client, or not at all")
	}

	// A kid nobody has seen makes any key set go back to the JWKS, whatever
	// it has cached. The token is refused; only the fetch matters here.
	_, _, _ = v.Verify(t.Context(), iss.Token(t, authtest.TokenOpts{KID: "rotated-key", SignWithOtherKey: true}))
	if ct.n.Load() == afterNew {
		t.Error("Verify fetched the JWKS without the given client (go-oidc falls back to http.DefaultClient unless the client is in its context)")
	}
}

func TestVerify_Valid(t *testing.T) {
	iss := authtest.NewIssuer(t)
	v := newVerifier(t, iss)

	cases := []struct {
		name string
		opts authtest.TokenOpts
		want auth.User
	}{
		{
			"subject username and realm roles",
			authtest.TokenOpts{Subject: "8f1c2d-sub", Username: "alice", Roles: []string{"user", "admin"}},
			auth.User{ID: "8f1c2d-sub", Username: "alice", Roles: []string{"user", "admin"}},
		},
		{
			"no realm_access claim",
			authtest.TokenOpts{Subject: "5be0a1-sub", Username: "bob"},
			auth.User{ID: "5be0a1-sub", Username: "bob"},
		},
		{
			// Keycloak access tokens often name several audiences.
			"our audience among others",
			authtest.TokenOpts{Subject: "c3d9e7-sub", Username: "carol", Audience: []string{"account", audience}},
			auth.User{ID: "c3d9e7-sub", Username: "carol"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			u, reason, err := v.Verify(t.Context(), iss.Token(t, tc.opts))
			if err != nil {
				t.Fatalf("got %v (reason %q), want success", err, reason)
			}
			if reason != "" {
				t.Errorf("got reason %q on success, want empty", reason)
			}
			if u.ID != tc.want.ID || u.Username != tc.want.Username || !slices.Equal(u.Roles, tc.want.Roles) {
				t.Errorf("got %+v, want %+v", u, tc.want)
			}
		})
	}
}

func TestVerify_Reasons(t *testing.T) {
	iss := authtest.NewIssuer(t)
	v := newVerifier(t, iss)

	cases := []struct {
		name string
		raw  string
		want auth.Reason
	}{
		{"expired", iss.Token(t, authtest.TokenOpts{Expiry: expiredAt}), "expired"},
		{"signed with another key", iss.Token(t, authtest.TokenOpts{SignWithOtherKey: true}), "bad_signature"},
		// Our audience is present but not first: the classifier must look
		// at all of aud, so this is a signature problem, not an audience one.
		{"another key with our audience second",iss.Token(t, authtest.TokenOpts{
			SignWithOtherKey: true, Audience: []string{"account", audience},
		}), "bad_signature"},
		{"audience is other", iss.Token(t, authtest.TokenOpts{Audience: []string{"other"}}), "bad_audience"},
		{"issuer does not match", iss.Token(t, authtest.TokenOpts{Issuer: "https://evil.test/realms/notes"}), "bad_issuer"},
		{"not a JWT", "not-a-jwt", "malformed"},
		{"HS256 signed", hs256Token(t, claimsFor(iss.IssuerURL())), "malformed"},
		{"alg none", unsignedToken(t, claimsFor(iss.IssuerURL())), "malformed"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			u, reason, err := v.Verify(t.Context(), tc.raw)
			if err == nil {
				t.Fatalf("accepted the token (user %+v), want a refusal", u)
			}
			if reason != tc.want {
				t.Errorf("got reason %q (err %v), want %q", reason, err, tc.want)
			}
			assertNoUser(t, u)
		})
	}
}

func TestVerify_EmptySubject(t *testing.T) {
	// authtest always fills sub, so this test signs its own tokens.
	const issuerURL = "https://issuer.test/realms/notes"
	key := newRSAKey(t)
	jwksURL := serveJWKS(t, http.StatusOK, jwksOf(t, rsaSigningKey(key, "local")))
	v, err := auth.NewVerifier(t.Context(), issuerURL, jwksURL, audience, testClient())
	if err != nil {
		t.Fatalf("NewVerifier: %v", err)
	}

	cases := []struct {
		name   string
		claims func() map[string]any
	}{
		{"sub is an empty string", func() map[string]any {
			c := claimsFor(issuerURL)
			c["sub"] = ""
			return c
		}},
		{"no sub claim", func() map[string]any {
			c := claimsFor(issuerURL)
			delete(c, "sub")
			return c
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			u, reason, err := v.Verify(t.Context(), rs256Token(t, key, "local", tc.claims()))
			if err == nil {
				t.Fatalf("accepted a token with no subject (user %+v), want a refusal", u)
			}
			if reason != "malformed" {
				t.Errorf("got reason %q (err %v), want %q", reason, err, "malformed")
			}
			assertNoUser(t, u)
		})
	}
}

func TestVerify_UnknownKIDWhileJWKSDown(t *testing.T) {
	t.Run("issuer closed", func(t *testing.T) {
		iss := authtest.NewIssuer(t)
		v := newVerifier(t, iss)
		// One token verified while the issuer is up, so the endpoint is known
		// to work and go-oidc has the published key cached.
		if _, reason, err := v.Verify(t.Context(), iss.Token(t, authtest.TokenOpts{})); err != nil {
			t.Fatalf("Verify while the issuer is up: %v (reason %q), want success", err, reason)
		}
		iss.Close()
		// The key was rotated: a kid the cache has never seen, so go-oidc
		// goes back to the JWKS, which is gone.
		raw := iss.Token(t, authtest.TokenOpts{KID: "rotated-key", SignWithOtherKey: true})
		assertRefusedInTime(t, v, raw, "bad_signature")
	})

	t.Run("JWKS endpoint hangs", func(t *testing.T) {
		iss := authtest.NewIssuer(t) // signs the token; its own JWKS is not used
		jwksURL, hang := hangingJWKS(t, jwksOf(t, rsaSigningKey(newRSAKey(t), "startup-key")))
		v, err := auth.NewVerifier(t.Context(), iss.IssuerURL(), jwksURL, audience, testClient())
		if err != nil {
			t.Fatalf("NewVerifier while the endpoint answers: %v", err)
		}
		hang()
		raw := iss.Token(t, authtest.TokenOpts{KID: "rotated-key"})
		assertRefusedInTime(t, v, raw, "bad_signature")
	})
}
