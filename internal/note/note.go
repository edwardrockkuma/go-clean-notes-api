// Package note holds the notes feature: domain types and errors (this file),
// the PostgreSQL store, and later the service and HTTP handler.
//
// This file imports the standard library only; database and API types are
// converted at the edges, in store.go and handler.go.
package note

import (
	"errors"
	"time"
	"uuid"
)

// Limits shared by the service's validation and the table's CHECK
// constraints. Title is counted in characters (runes), body in bytes.
const (
	MaxTitleRunes = 200
	MaxBodyBytes  = 102400
	MaxLimit      = 100
	DefaultLimit  = 20
)

// Domain errors. Callers match them with errors.Is; details are added by
// wrapping with %w.
var (
	ErrNotFound  = errors.New("note not found")
	ErrForbidden = errors.New("forbidden")
	ErrInvalid   = errors.New("invalid note")
)

// Note is a note as the rest of the application sees it.
type Note struct {
	ID        uuid.UUID
	AuthorID  string
	Title     string
	Body      string
	CreatedAt time.Time
	UpdatedAt time.Time
	// SharedWith is filled only when the author reads the note.
	SharedWith []string
}

// Cursor marks a position in the newest-first listing: the next page holds
// the notes strictly after (CreatedAt, ID) in that order.
type Cursor struct {
	CreatedAt time.Time
	ID        uuid.UUID
}

// Actor is who performs an operation.
type Actor struct {
	ID    string
	Admin bool
}
