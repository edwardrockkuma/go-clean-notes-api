package auth

import (
	"context"
	"net/http"
	"strings"
)

// Authenticate runs on every request. No Authorization header means an
// anonymous request, passed on unchanged. A header that does not carry a valid
// Bearer token is a 401: WWW-Authenticate is set to "Bearer", onFail is called
// with the Reason, then unauthorized writes the body. A valid token puts its
// User in the request context for the next handler.
//
// A header that is present but empty is a 401, not anonymous: sending it is a
// claim to be someone. onFail may be nil.
func Authenticate(v *Verifier, onFail func(context.Context, Reason), unauthorized http.HandlerFunc) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// Header.Get cannot tell a missing header from an empty one.
			vals, present := r.Header["Authorization"]
			if !present {
				next.ServeHTTP(w, r)
				return
			}
			fail := func(reason Reason) {
				if onFail != nil {
					onFail(r.Context(), reason)
				}
				refuse(w, r, unauthorized)
			}
			if len(vals) == 0 {
				fail(ReasonMalformed)
				return
			}
			raw, ok := strings.CutPrefix(vals[0], "Bearer ")
			if !ok {
				fail(ReasonMalformed)
				return
			}
			user, reason, err := v.Verify(r.Context(), raw)
			if err != nil {
				fail(reason)
				return
			}
			next.ServeHTTP(w, r.WithContext(WithUser(r.Context(), user)))
		})
	}
}

// RequireUser refuses an anonymous request with 401: WWW-Authenticate is set
// to "Bearer", then unauthorized writes the body. A request carrying a User is
// passed on. It reads the context, never the header.
func RequireUser(unauthorized http.HandlerFunc) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if _, ok := UserFrom(r.Context()); !ok {
				refuse(w, r, unauthorized)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// refuse sets WWW-Authenticate before unauthorized writes the status, since a
// header set after that is never sent.
func refuse(w http.ResponseWriter, r *http.Request, unauthorized http.HandlerFunc) {
	w.Header().Set("WWW-Authenticate", "Bearer")
	unauthorized(w, r)
}
