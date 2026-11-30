// Package notetest provides an in-memory note.Storage for tests that must not
// need a database: the service's unit tests and the router tests.
package notetest

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"
	"uuid"

	"github.com/edwardrockkuma/go-clean-notes-api/internal/note"
)

// MemStore is an in-memory note.Storage that follows the same rules as the
// SQL in internal/note/queries.sql. It is safe for concurrent use.
//
// Where it deliberately differs from PostgreSQL:
//   - The table's CHECK constraints (title length, body size) are not
//     modelled: the service refuses such input before it reaches storage,
//     and copying the rule here would let the service tests pass on the
//     double's rule instead of the service's.
//   - ListShares orders user IDs bytewise; PostgreSQL uses the database
//     collation. The two agree for lower-case ASCII and UUID-shaped IDs,
//     and may not for mixed case.
//   - Times are kept exactly as given; PostgreSQL keeps microseconds. The
//     service truncates to microseconds before storing, so values that come
//     through it agree.
type MemStore struct {
	mu    sync.Mutex
	notes map[uuid.UUID]note.Note
	// shares maps a note to the users it is shared with and when it was
	// first shared with each.
	shares map[uuid.UUID]map[string]time.Time
}

var _ note.Storage = (*MemStore)(nil)

// NewMemStore returns an empty MemStore.
func NewMemStore() *MemStore {
	return &MemStore{
		notes:  make(map[uuid.UUID]note.Note),
		shares: make(map[uuid.UUID]map[string]time.Time),
	}
}

// visible is the SQL's "can see" rule (queries.sql:12-15): everything with
// all, otherwise the author or someone it is shared with. Callers hold mu.
func (m *MemStore) visible(n note.Note, viewer string, all bool) bool {
	if all || n.AuthorID == viewer {
		return true
	}
	_, ok := m.shares[n.ID][viewer]
	return ok
}

// before is the SQL's cursor condition (queries.sql:27-28):
// (created_at, id) < (c.created_at, c.id).
func before(n note.Note, c note.Cursor) bool {
	if !n.CreatedAt.Equal(c.CreatedAt) {
		return n.CreatedAt.Before(c.CreatedAt)
	}
	return n.ID.Compare(c.ID) < 0
}

// Insert stores n's columns. Like the SQL store it never reads SharedWith,
// and an existing ID is a primary-key violation.
func (m *MemStore) Insert(_ context.Context, n note.Note) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.notes[n.ID]; ok {
		return fmt.Errorf("insert note %s: duplicate primary key", n.ID)
	}
	n.SharedWith = nil
	m.notes[n.ID] = n
	return nil
}

// GetVisible returns the note if viewer may see it, without SharedWith.
func (m *MemStore) GetVisible(_ context.Context, id uuid.UUID, viewer string, all bool) (note.Note, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	n, ok := m.notes[id]
	if !ok || !m.visible(n, viewer, all) {
		return note.Note{}, note.ErrNotFound
	}
	return n, nil
}

// ListVisible returns up to limit notes viewer may see, ordered by
// created_at DESC, id DESC, strictly after the cursor when one is given.
func (m *MemStore) ListVisible(_ context.Context, viewer string, all bool, after *note.Cursor, limit int) ([]note.Note, error) {
	if limit < 0 {
		return nil, fmt.Errorf("list notes: LIMIT must not be negative, got %d", limit)
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	var out []note.Note
	for n := range maps.Values(m.notes) {
		if !m.visible(n, viewer, all) {
			continue
		}
		if after != nil && !before(n, *after) {
			continue
		}
		out = append(out, n)
	}
	slices.SortFunc(out, func(a, b note.Note) int {
		if c := b.CreatedAt.Compare(a.CreatedAt); c != 0 {
			return c
		}
		return b.ID.Compare(a.ID)
	})
	return out[:min(limit, len(out))], nil
}

// Update writes the title, body and updated_at of an existing note; the
// author and created_at stay as stored.
func (m *MemStore) Update(_ context.Context, n note.Note) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	stored, ok := m.notes[n.ID]
	if !ok {
		return note.ErrNotFound
	}
	stored.Title, stored.Body, stored.UpdatedAt = n.Title, n.Body, n.UpdatedAt
	m.notes[n.ID] = stored
	return nil
}

// Delete removes a note and, like ON DELETE CASCADE, its shares. A missing
// note is not an error.
func (m *MemStore) Delete(_ context.Context, id uuid.UUID) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.notes, id)
	delete(m.shares, id)
	return nil
}

// AddShare shares a note with userID. Sharing again keeps the first time
// (ON CONFLICT DO NOTHING); a missing note fails like the foreign key does.
func (m *MemStore) AddShare(_ context.Context, id uuid.UUID, userID string, at time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.notes[id]; !ok {
		return fmt.Errorf("share note %s: foreign key violation, no such note", id)
	}
	users := m.shares[id]
	if users == nil {
		users = make(map[string]time.Time)
		m.shares[id] = users
	}
	if _, ok := users[userID]; !ok {
		users[userID] = at
	}
	return nil
}

// RemoveShare stops sharing a note with userID; a share that does not exist
// is not an error.
func (m *MemStore) RemoveShare(_ context.Context, id uuid.UUID, userID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.shares[id], userID)
	return nil
}

// ListShares returns the users a note is shared with, ordered by user ID,
// in a new slice; nil when there are none, as the SQL store returns.
func (m *MemStore) ListShares(_ context.Context, id uuid.UUID) ([]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	users := m.shares[id]
	if len(users) == 0 {
		return nil, nil
	}
	return slices.Sorted(maps.Keys(users)), nil
}
