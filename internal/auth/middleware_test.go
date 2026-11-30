// Acceptance tests for the authenticate and require-user middlewares and the
// user they carry through the request context (backend-harness ticket GCN-4).
//
// Authenticate takes a concrete *auth.Verifier, so these tests use a real one
// against authtest.Issuer. The unauthorized handler writes a body of its own,
// so a test can tell that the middleware called it instead of answering by
// itself; headers are read from the recorder's Result, which holds what had
// been set when the status was written, so a WWW-Authenticate set after
// unauthorized ran does not count.
package auth_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/edwardrockkuma/go-clean-notes-api/internal/auth"
	"github.com/edwardrockkuma/go-clean-notes-api/internal/auth/authtest"
)

const unauthorizedBody = "written by the caller's unauthorized handler"

func unauthorized(w http.ResponseWriter, _ *http.Request) {
	w.WriteHeader(http.StatusUnauthorized)
	_, _ = io.WriteString(w, unauthorizedBody)
}

// probe records what a request through a middleware reached.
type probe struct {
	nextCalled bool
	user       auth.User
	hasUser    bool
	reasons    []auth.Reason
}

func (p *probe) next() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p.nextCalled = true
		p.user, p.hasUser = auth.UserFrom(r.Context())
		w.WriteHeader(http.StatusNoContent)
	})
}

func (p *probe) onFail(_ context.Context, r auth.Reason) {
	p.reasons = append(p.reasons, r)
}

func do(h http.Handler, r *http.Request) *http.Response {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	return rec.Result()
}

// withAuthorization is a request carrying exactly one Authorization header
// with value v, even when v is empty.
func withAuthorization(v string) *http.Request {
	r := httptest.NewRequest(http.MethodGet, "/notes", nil)
	r.Header["Authorization"] = []string{v}
	return r
}

func assertUnauthorized(t *testing.T, res *http.Response, p *probe) {
	t.Helper()
	if res.StatusCode != http.StatusUnauthorized {
		t.Errorf("got status %d, want 401", res.StatusCode)
	}
	if got := res.Header.Get("WWW-Authenticate"); got != "Bearer" {
		t.Errorf("got WWW-Authenticate %q when the status was written, want %q", got, "Bearer")
	}
	body, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	if string(body) != unauthorizedBody {
		t.Errorf("got body %q, want the unauthorized handler's %q", body, unauthorizedBody)
	}
	if p.nextCalled {
		t.Error("the next handler was called for an unauthorized request")
	}
}

func assertPassedWith(t *testing.T, res *http.Response, p *probe, want auth.User) {
	t.Helper()
	if !p.nextCalled {
		t.Fatalf("the next handler was not called (status %d)", res.StatusCode)
	}
	if res.StatusCode != http.StatusNoContent {
		t.Errorf("got status %d, want the next handler's 204", res.StatusCode)
	}
	if !p.hasUser {
		t.Fatal("UserFrom reported no user in the next handler")
	}
	if p.user.ID != want.ID || p.user.Username != want.Username || !slices.Equal(p.user.Roles, want.Roles) {
		t.Errorf("next handler got user %+v, want %+v", p.user, want)
	}
}

func TestAuthenticate_NoHeader(t *testing.T) {
	v := newVerifier(t, authtest.NewIssuer(t))
	p := &probe{}
	h := auth.Authenticate(v, p.onFail, unauthorized)(p.next())

	res := do(h, httptest.NewRequest(http.MethodGet, "/notes", nil))

	if !p.nextCalled {
		t.Fatalf("the next handler was not called for an anonymous request (status %d)", res.StatusCode)
	}
	if res.StatusCode != http.StatusNoContent {
		t.Errorf("got status %d, want the next handler's 204", res.StatusCode)
	}
	if p.hasUser {
		t.Errorf("UserFrom reported user %+v for an anonymous request", p.user)
	}
	if len(p.reasons) != 0 {
		t.Errorf("onFail was called with %v for an anonymous request", p.reasons)
	}
	if got := res.Header.Get("WWW-Authenticate"); got != "" {
		t.Errorf("got WWW-Authenticate %q on an anonymous request, want none", got)
	}
}

func TestAuthenticate_Invalid(t *testing.T) {
	iss := authtest.NewIssuer(t)
	v := newVerifier(t, iss)

	cases := []struct {
		name          string
		authorization string
		want          auth.Reason
	}{
		{"expired token", "Bearer " + iss.Token(t, authtest.TokenOpts{Expiry: expiredAt}), "expired"},
		{"bad signature", "Bearer " + iss.Token(t, authtest.TokenOpts{SignWithOtherKey: true}), "bad_signature"},
		{"Basic scheme", "Basic dXNlcjpwYXNz", "malformed"},
		// Sending the header at all is a claim to be someone.
		{"empty header", "", "malformed"},
		{"Bearer with no token", "Bearer ", "malformed"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := &probe{}
			h := auth.Authenticate(v, p.onFail, unauthorized)(p.next())

			res := do(h, withAuthorization(tc.authorization))

			assertUnauthorized(t, res, p)
			if !slices.Equal(p.reasons, []auth.Reason{tc.want}) {
				t.Errorf("onFail got %v, want exactly [%s]", p.reasons, tc.want)
			}
		})
	}

	t.Run("nil onFail", func(t *testing.T) {
		p := &probe{}
		h := auth.Authenticate(v, nil, unauthorized)(p.next())

		res := do(h, withAuthorization("Bearer "+iss.Token(t, authtest.TokenOpts{Expiry: expiredAt})))

		assertUnauthorized(t, res, p)
	})
}

func TestAuthenticate_Valid(t *testing.T) {
	iss := authtest.NewIssuer(t)
	v := newVerifier(t, iss)
	p := &probe{}
	h := auth.Authenticate(v, p.onFail, unauthorized)(p.next())
	raw := iss.Token(t, authtest.TokenOpts{Subject: "7a6b5c-sub", Username: "alice", Roles: []string{"user"}})

	res := do(h, withAuthorization("Bearer "+raw))

	assertPassedWith(t, res, p, auth.User{ID: "7a6b5c-sub", Username: "alice", Roles: []string{"user"}})
	if len(p.reasons) != 0 {
		t.Errorf("onFail was called with %v for a valid token", p.reasons)
	}
	if got := res.Header.Get("WWW-Authenticate"); got != "" {
		t.Errorf("got WWW-Authenticate %q on an accepted request, want none", got)
	}
}

func TestRequireUser(t *testing.T) {
	t.Run("anonymous", func(t *testing.T) {
		p := &probe{}
		h := auth.RequireUser(unauthorized)(p.next())

		res := do(h, httptest.NewRequest(http.MethodGet, "/notes", nil))

		assertUnauthorized(t, res, p)
	})

	t.Run("with a user", func(t *testing.T) {
		p := &probe{}
		h := auth.RequireUser(unauthorized)(p.next())
		want := auth.User{ID: "7a6b5c-sub", Username: "alice", Roles: []string{"admin"}}
		r := httptest.NewRequest(http.MethodGet, "/notes", nil)
		r = r.WithContext(auth.WithUser(r.Context(), want))

		res := do(h, r)

		assertPassedWith(t, res, p, want)
		if got := res.Header.Get("WWW-Authenticate"); got != "" {
			t.Errorf("got WWW-Authenticate %q on an accepted request, want none", got)
		}
	})
}

func TestUser_HasRole(t *testing.T) {
	u := auth.User{ID: "u-1", Roles: []string{"user", "admin"}}
	cases := []struct {
		role string
		want bool
	}{
		{"admin", true},
		{"user", true},
		{"Admin", false},
		{"auditor", false},
		{"", false},
	}
	for _, tc := range cases {
		if got := u.HasRole(tc.role); got != tc.want {
			t.Errorf("HasRole(%q) with roles %v = %v, want %v", tc.role, u.Roles, got, tc.want)
		}
	}
	if (auth.User{ID: "u-2"}).HasRole("user") {
		t.Error("HasRole(\"user\") on a user with no roles = true, want false")
	}
}

func TestUser_Context(t *testing.T) {
	if u, ok := auth.UserFrom(t.Context()); ok {
		t.Errorf("UserFrom on a context with no user = %+v, true; want false", u)
	}

	want := auth.User{ID: "u-1", Username: "alice", Roles: []string{"admin"}}
	got, ok := auth.UserFrom(auth.WithUser(t.Context(), want))
	if !ok {
		t.Fatal("UserFrom after WithUser reported no user")
	}
	if got.ID != want.ID || got.Username != want.Username || !slices.Equal(got.Roles, want.Roles) {
		t.Errorf("UserFrom after WithUser = %+v, want %+v", got, want)
	}
}
