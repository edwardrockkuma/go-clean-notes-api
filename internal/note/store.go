package note

//go:generate go tool sqlc generate -f ../../sqlc.yaml

import (
	"context"
	"errors"
	"fmt"
	"math"
	"time"
	"uuid"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/edwardrockkuma/go-clean-notes-api/internal/note/notedb"
)

// Store reads and writes notes in PostgreSQL through the sqlc queries in
// notedb. It is the only place notedb and pgtype types are seen; everything
// it returns is a domain type.
type Store struct {
	q *notedb.Queries
}

// NewStore returns a Store backed by pool.
func NewStore(pool *pgxpool.Pool) *Store {
	return &Store{q: notedb.New(pool)}
}

// Insert stores n. A violated CHECK constraint comes back as an error that
// wraps the *pgconn.PgError.
func (s *Store) Insert(ctx context.Context, n Note) error {
	err := s.q.InsertNote(ctx, notedb.InsertNoteParams{
		ID:        pgUUID(n.ID),
		AuthorID:  n.AuthorID,
		Title:     n.Title,
		Body:      n.Body,
		CreatedAt: pgTime(n.CreatedAt),
		UpdatedAt: pgTime(n.UpdatedAt),
	})
	if err != nil {
		return fmt.Errorf("insert note: %w", err)
	}
	return nil
}

// GetVisible returns the note if viewer may see it (or all is set), and
// ErrNotFound otherwise, including when it does not exist.
func (s *Store) GetVisible(ctx context.Context, id uuid.UUID, viewer string, all bool) (Note, error) {
	row, err := s.q.GetVisibleNote(ctx, notedb.GetVisibleNoteParams{
		ID:       pgUUID(id),
		AllNotes: all,
		Viewer:   viewer,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return Note{}, ErrNotFound
	}
	if err != nil {
		return Note{}, fmt.Errorf("get note: %w", err)
	}
	return fromRow(row), nil
}

// ListVisible returns up to limit notes viewer may see (all of them when all
// is set), newest first, strictly after the cursor when after is not nil.
func (s *Store) ListVisible(ctx context.Context, viewer string, all bool, after *Cursor, limit int) ([]Note, error) {
	arg := notedb.ListVisibleNotesParams{
		AllNotes: all,
		Viewer:   viewer,
		RowLimit: int32(min(limit, math.MaxInt32)),
	}
	if after != nil {
		arg.AfterCreatedAt = pgTime(after.CreatedAt)
		arg.AfterID = pgUUID(after.ID)
	}
	rows, err := s.q.ListVisibleNotes(ctx, arg)
	if err != nil {
		return nil, fmt.Errorf("list notes: %w", err)
	}
	notes := make([]Note, 0, len(rows))
	for _, row := range rows {
		notes = append(notes, fromRow(row))
	}
	return notes, nil
}

// Update writes n's title, body and updated time. It returns ErrNotFound
// when no note has n.ID.
func (s *Store) Update(ctx context.Context, n Note) error {
	affected, err := s.q.UpdateNote(ctx, notedb.UpdateNoteParams{
		Title:     n.Title,
		Body:      n.Body,
		UpdatedAt: pgTime(n.UpdatedAt),
		ID:        pgUUID(n.ID),
	})
	if err != nil {
		return fmt.Errorf("update note: %w", err)
	}
	if affected == 0 {
		return ErrNotFound
	}
	return nil
}

// Delete removes the note; its shares go with it (ON DELETE CASCADE).
func (s *Store) Delete(ctx context.Context, id uuid.UUID) error {
	if err := s.q.DeleteNote(ctx, pgUUID(id)); err != nil {
		return fmt.Errorf("delete note: %w", err)
	}
	return nil
}

// AddShare shares the note with userID. Sharing twice is not an error and
// keeps the first share.
func (s *Store) AddShare(ctx context.Context, id uuid.UUID, userID string, at time.Time) error {
	err := s.q.AddShare(ctx, notedb.AddShareParams{
		NoteID:    pgUUID(id),
		UserID:    userID,
		CreatedAt: pgTime(at),
	})
	if err != nil {
		return fmt.Errorf("add share: %w", err)
	}
	return nil
}

// RemoveShare stops sharing the note with userID.
func (s *Store) RemoveShare(ctx context.Context, id uuid.UUID, userID string) error {
	err := s.q.RemoveShare(ctx, notedb.RemoveShareParams{
		NoteID: pgUUID(id),
		UserID: userID,
	})
	if err != nil {
		return fmt.Errorf("remove share: %w", err)
	}
	return nil
}

// ListShares returns who the note is shared with, ordered by user ID.
func (s *Store) ListShares(ctx context.Context, id uuid.UUID) ([]string, error) {
	users, err := s.q.ListShares(ctx, pgUUID(id))
	if err != nil {
		return nil, fmt.Errorf("list shares: %w", err)
	}
	return users, nil
}

// pgUUID and pgTime convert domain values to the pgtype values notedb takes.
// Both are always valid: the store never writes SQL NULL for these columns.
func pgUUID(id uuid.UUID) pgtype.UUID {
	return pgtype.UUID{Bytes: [16]byte(id), Valid: true}
}

func pgTime(t time.Time) pgtype.Timestamptz {
	return pgtype.Timestamptz{Time: t, Valid: true}
}

// fromRow converts a notedb row to a Note. SharedWith stays nil; filling it
// is the service's job.
func fromRow(r notedb.Note) Note {
	return Note{
		ID:        uuid.UUID(r.ID.Bytes),
		AuthorID:  r.AuthorID,
		Title:     r.Title,
		Body:      r.Body,
		CreatedAt: r.CreatedAt.Time,
		UpdatedAt: r.UpdatedAt.Time,
	}
}
