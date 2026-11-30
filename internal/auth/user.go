// Package auth verifies Keycloak access tokens and carries the authenticated
// user through the request context.
package auth

import (
	"context"
	"slices"
)

// User is who a verified token says the caller is.
type User struct {
	ID       string
	Username string
	Roles    []string
}

// HasRole reports whether role is one of u.Roles, compared exactly.
func (u User) HasRole(role string) bool {
	return slices.Contains(u.Roles, role)
}

// userKey is the context key for the User. It is unexported so no other
// package can set or overwrite the value except through WithUser.
type userKey struct{}

// WithUser returns a copy of ctx carrying u.
func WithUser(ctx context.Context, u User) context.Context {
	return context.WithValue(ctx, userKey{}, u)
}

// UserFrom returns the User stored by WithUser, and false when there is none.
func UserFrom(ctx context.Context) (User, bool) {
	u, ok := ctx.Value(userKey{}).(User)
	return u, ok
}
