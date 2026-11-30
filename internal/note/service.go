package note

import (
	"cmp"
	"context"
	"fmt"
	"time"
	"unicode/utf8"
	"uuid"
)

// Storage is what the service needs from persistence: the eight methods of
// the PostgreSQL Store, with the same signatures. It is declared here, on the
// side that uses it (D2). It cannot be called Store, because the PostgreSQL
// implementation in store.go already has that name (D8).
type Storage interface {
	Insert(ctx context.Context, n Note) error
	GetVisible(ctx context.Context, id uuid.UUID, viewer string, all bool) (Note, error)
	ListVisible(ctx context.Context, viewer string, all bool, after *Cursor, limit int) ([]Note, error)
	Update(ctx context.Context, n Note) error
	Delete(ctx context.Context, id uuid.UUID) error
	AddShare(ctx context.Context, id uuid.UUID, userID string, at time.Time) error
	RemoveShare(ctx context.Context, id uuid.UUID, userID string) error
	ListShares(ctx context.Context, id uuid.UUID) ([]string, error)
}

// The PostgreSQL store must keep satisfying Storage.
var _ Storage = (*Store)(nil)

// Service holds the notes business rules: who may read and change what,
// input limits, and pagination.
type Service struct {
	s   Storage
	now func() time.Time
}

// NewService returns a Service over s, taking the current time from now.
func NewService(s Storage, now func() time.Time) *Service {
	return &Service{s: s, now: now}
}

// timestamp reads the clock once per operation, cut to the microseconds
// PostgreSQL's timestamptz keeps, so the value returned equals the value a
// later read gives back.
func (svc *Service) timestamp() time.Time {
	return svc.now().Truncate(time.Microsecond)
}

// validTitle counts characters (runes), as the table's char_length does.
func validTitle(title string) error {
	if n := utf8.RuneCountInString(title); n < 1 || n > MaxTitleRunes {
		return fmt.Errorf("title must be 1 to %d characters: %w", MaxTitleRunes, ErrInvalid)
	}
	return nil
}

// validBody counts bytes, as the table's octet_length does: a body of CJK
// text reaches the limit in a third of the characters.
func validBody(body string) error {
	if len(body) > MaxBodyBytes {
		return fmt.Errorf("body must be at most %d bytes: %w", MaxBodyBytes, ErrInvalid)
	}
	return nil
}

// Create stores a new note written by a.
func (svc *Service) Create(ctx context.Context, a Actor, title, body string) (Note, error) {
	if err := validTitle(title); err != nil {
		return Note{}, err
	}
	if err := validBody(body); err != nil {
		return Note{}, err
	}
	t := svc.timestamp()
	n := Note{ID: uuid.NewV7(), AuthorID: a.ID, Title: title, Body: body, CreatedAt: t, UpdatedAt: t}
	if err := svc.s.Insert(ctx, n); err != nil {
		return Note{}, err
	}
	return n, nil
}

// List returns one page of the notes a may see, newest first, and the cursor
// of the next page (nil on the last page). all asks for every note and is
// for admins only; without it an admin sees what any reader would.
func (svc *Service) List(ctx context.Context, a Actor, all bool, after *Cursor, limit int) (notes []Note, next *Cursor, err error) {
	if all && !a.Admin {
		return nil, nil, ErrForbidden
	}
	// Zero or negative means the default; above the maximum is clamped.
	limit = min(cmp.Or(max(limit, 0), DefaultLimit), MaxLimit)

	// One more than asked for says whether another page exists.
	rows, err := svc.s.ListVisible(ctx, a.ID, all, after, limit+1)
	if err != nil {
		return nil, nil, err
	}
	if len(rows) > limit {
		rows = rows[:limit]
		// The cursor is the last note returned, not the extra one: the next
		// page starts strictly after it.
		last := rows[limit-1]
		next = &Cursor{CreatedAt: last.CreatedAt, ID: last.ID}
	}
	return rows, next, nil
}

// Get returns the note if a may read it. Only the author is told who it is
// shared with; anyone else gets a nil SharedWith.
func (svc *Service) Get(ctx context.Context, a Actor, id uuid.UUID) (Note, error) {
	n, err := svc.s.GetVisible(ctx, id, a.ID, a.Admin)
	if err != nil {
		return Note{}, err
	}
	if n.AuthorID == a.ID {
		if n.SharedWith, err = svc.s.ListShares(ctx, id); err != nil {
			return Note{}, err
		}
	}
	return n, nil
}

// authorize is the first step of every change: a note a cannot see is not
// found, and one a can see but did not write is forbidden — admin included,
// who may read every note but change none (D5). Only then is input checked
// and data touched.
func (svc *Service) authorize(ctx context.Context, a Actor, id uuid.UUID) (Note, error) {
	n, err := svc.s.GetVisible(ctx, id, a.ID, a.Admin)
	if err != nil {
		return Note{}, err
	}
	if n.AuthorID != a.ID {
		return Note{}, ErrForbidden
	}
	return n, nil
}

// Update changes the title, the body, or both, of a note a wrote. What is
// not given stays as it was.
func (svc *Service) Update(ctx context.Context, a Actor, id uuid.UUID, title, body *string) (Note, error) {
	n, err := svc.authorize(ctx, a, id)
	if err != nil {
		return Note{}, err
	}
	if title == nil && body == nil {
		return Note{}, fmt.Errorf("nothing to update: %w", ErrInvalid)
	}
	if title != nil {
		if err := validTitle(*title); err != nil {
			return Note{}, err
		}
		n.Title = *title
	}
	if body != nil {
		if err := validBody(*body); err != nil {
			return Note{}, err
		}
		n.Body = *body
	}
	n.UpdatedAt = svc.timestamp()
	n.SharedWith = nil
	// Storage writes title, body and updated_at, so the unchanged field goes
	// down with its old value.
	if err := svc.s.Update(ctx, n); err != nil {
		return Note{}, err
	}
	return n, nil
}

// Delete removes a note a wrote.
func (svc *Service) Delete(ctx context.Context, a Actor, id uuid.UUID) error {
	if _, err := svc.authorize(ctx, a, id); err != nil {
		return err
	}
	return svc.s.Delete(ctx, id)
}

// Share lets userID read a note a wrote. Sharing again is not an error.
func (svc *Service) Share(ctx context.Context, a Actor, id uuid.UUID, userID string) error {
	if _, err := svc.authorize(ctx, a, id); err != nil {
		return err
	}
	if userID == "" {
		return fmt.Errorf("user id is empty: %w", ErrInvalid)
	}
	// Past authorize, a is the author.
	if userID == a.ID {
		return fmt.Errorf("cannot share a note with its author: %w", ErrInvalid)
	}
	return svc.s.AddShare(ctx, id, userID, svc.timestamp())
}

// Unshare stops sharing a note a wrote with userID. A share that does not
// exist is not an error.
func (svc *Service) Unshare(ctx context.Context, a Actor, id uuid.UUID, userID string) error {
	if _, err := svc.authorize(ctx, a, id); err != nil {
		return err
	}
	if userID == "" {
		return fmt.Errorf("user id is empty: %w", ErrInvalid)
	}
	return svc.s.RemoveShare(ctx, id, userID)
}
