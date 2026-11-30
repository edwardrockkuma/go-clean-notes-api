package note

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"uuid"

	"github.com/edwardrockkuma/go-clean-notes-api/internal/auth"
	"github.com/edwardrockkuma/go-clean-notes-api/internal/note/noteapi"
	"github.com/edwardrockkuma/go-clean-notes-api/internal/platform/httpx"
)

// NoteService is what the HTTP handler needs from the business layer: the
// seven methods of *Service, with the same signatures. It is declared here,
// on the side that uses it (D1, D2). It cannot be called Service, because
// the implementation in service.go already has that name — the same clash
// D8 resolved for Storage.
type NoteService interface {
	Create(ctx context.Context, a Actor, title, body string) (Note, error)
	List(ctx context.Context, a Actor, all bool, after *Cursor, limit int) (notes []Note, next *Cursor, err error)
	Get(ctx context.Context, a Actor, id uuid.UUID) (Note, error)
	Update(ctx context.Context, a Actor, id uuid.UUID, title, body *string) (Note, error)
	Delete(ctx context.Context, a Actor, id uuid.UUID) error
	Share(ctx context.Context, a Actor, id uuid.UUID, userID string) error
	Unshare(ctx context.Context, a Actor, id uuid.UUID, userID string) error
}

// The business layer must keep satisfying NoteService.
var _ NoteService = (*Service)(nil)

// Metrics counts the business events the handler sees. Task 7 implements it.
type Metrics interface {
	NoteCreated(ctx context.Context)
	NoteShared(ctx context.Context)
}

// Handler implements the generated noteapi.StrictServerInterface over a
// Service: it takes the caller from the request context once, converts API
// types to domain types and back, and leaves every error to ErrorHandler.
type Handler struct {
	s NoteService
	m Metrics
}

var _ noteapi.StrictServerInterface = (*Handler)(nil)

// NewHandler returns a Handler over s, counting events on m.
func NewHandler(s NoteService, m Metrics) *Handler {
	return &Handler{s: s, m: m}
}

// adminRole is the token role that lets an actor list every note. The
// service never sees role names; turning a user into an Actor is the
// handler's job (spec §4.3).
const adminRole = "notes-admin"

// errNoUser means the route was mounted outside auth.RequireUser. That is a
// wiring mistake on the server, so it falls through to a 500, not a 401.
var errNoUser = errors.New("no authenticated user in request context")

// actorFrom takes the caller out of ctx — the one place the handler reads it.
func actorFrom(ctx context.Context) (Actor, error) {
	u, ok := auth.UserFrom(ctx)
	if !ok {
		return Actor{}, errNoUser
	}
	return Actor{ID: u.ID, Admin: u.HasRole(adminRole)}, nil
}

// toAPI converts a domain note to its API shape. SharedWith is set only when
// it has entries: omitzero drops a nil slice but writes [] for an empty one,
// and an author with no shares should look the same as anyone else.
func toAPI(n Note) noteapi.Note {
	out := noteapi.Note{
		Id:        noteapi.NoteID(n.ID),
		AuthorId:  n.AuthorID,
		Title:     n.Title,
		Body:      n.Body,
		CreatedAt: n.CreatedAt,
		UpdatedAt: n.UpdatedAt,
	}
	if len(n.SharedWith) > 0 {
		out.SharedWith = n.SharedWith
	}
	return out
}

// CreateNote handles POST /notes.
func (h *Handler) CreateNote(ctx context.Context, req noteapi.CreateNoteRequestObject) (noteapi.CreateNoteResponseObject, error) {
	a, err := actorFrom(ctx)
	if err != nil {
		return nil, err
	}
	n, err := h.s.Create(ctx, a, req.Body.Title, req.Body.Body)
	if err != nil {
		return nil, err
	}
	h.m.NoteCreated(ctx)
	return noteapi.CreateNote201JSONResponse{
		Body:    toAPI(n),
		Headers: noteapi.CreateNote201ResponseHeaders{Location: "/notes/" + n.ID.String()},
	}, nil
}

// ListNotes handles GET /notes.
func (h *Handler) ListNotes(ctx context.Context, req noteapi.ListNotesRequestObject) (noteapi.ListNotesResponseObject, error) {
	a, err := actorFrom(ctx)
	if err != nil {
		return nil, err
	}

	// The generated wrapper does not check the enum, and the validator only
	// arrives in Task 6: an unknown scope must not be read as "all", nor
	// quietly as "mine".
	var all bool
	if p := req.Params.Scope; p != nil {
		if *p != noteapi.All {
			return nil, fmt.Errorf("unknown scope %q: %w", *p, ErrInvalid)
		}
		all = true
	}

	// Range checking is the service's (it defaults and clamps) and the
	// validator's; 0 here means "not given".
	var limit int
	if req.Params.Limit != nil {
		limit = *req.Params.Limit
	}

	var after *Cursor
	if req.Params.Cursor != nil {
		c, err := DecodeCursor(*req.Params.Cursor)
		if err != nil {
			return nil, err
		}
		after = &c
	}

	notes, next, err := h.s.List(ctx, a, all, after, limit)
	if err != nil {
		return nil, err
	}

	// Never nil, so an empty page is "items": [] rather than null.
	items := make([]noteapi.Note, 0, len(notes))
	for _, n := range notes {
		items = append(items, toAPI(n))
	}
	page := noteapi.ListNotes200JSONResponse{Items: items}
	if next != nil {
		page.NextCursor = new(EncodeCursor(*next))
	}
	return page, nil
}

// GetNote handles GET /notes/{id}.
func (h *Handler) GetNote(ctx context.Context, req noteapi.GetNoteRequestObject) (noteapi.GetNoteResponseObject, error) {
	a, err := actorFrom(ctx)
	if err != nil {
		return nil, err
	}
	n, err := h.s.Get(ctx, a, uuid.UUID(req.Id))
	if err != nil {
		return nil, err
	}
	return noteapi.GetNote200JSONResponse(toAPI(n)), nil
}

// UpdateNote handles PATCH /notes/{id}.
func (h *Handler) UpdateNote(ctx context.Context, req noteapi.UpdateNoteRequestObject) (noteapi.UpdateNoteResponseObject, error) {
	a, err := actorFrom(ctx)
	if err != nil {
		return nil, err
	}
	n, err := h.s.Update(ctx, a, uuid.UUID(req.Id), req.Body.Title, req.Body.Body)
	if err != nil {
		return nil, err
	}
	return noteapi.UpdateNote200JSONResponse(toAPI(n)), nil
}

// DeleteNote handles DELETE /notes/{id}.
func (h *Handler) DeleteNote(ctx context.Context, req noteapi.DeleteNoteRequestObject) (noteapi.DeleteNoteResponseObject, error) {
	a, err := actorFrom(ctx)
	if err != nil {
		return nil, err
	}
	if err := h.s.Delete(ctx, a, uuid.UUID(req.Id)); err != nil {
		return nil, err
	}
	return noteapi.DeleteNote204Response{}, nil
}

// ShareNote handles PUT /notes/{id}/shares/{userId}. A repeated share is
// idempotent in the service and indistinguishable here, so it is counted
// too: the metric is successful share requests, not new share rows (D10).
func (h *Handler) ShareNote(ctx context.Context, req noteapi.ShareNoteRequestObject) (noteapi.ShareNoteResponseObject, error) {
	a, err := actorFrom(ctx)
	if err != nil {
		return nil, err
	}
	if err := h.s.Share(ctx, a, uuid.UUID(req.Id), req.UserId); err != nil {
		return nil, err
	}
	h.m.NoteShared(ctx)
	return noteapi.ShareNote204Response{}, nil
}

// UnshareNote handles DELETE /notes/{id}/shares/{userId}.
func (h *Handler) UnshareNote(ctx context.Context, req noteapi.UnshareNoteRequestObject) (noteapi.UnshareNoteResponseObject, error) {
	a, err := actorFrom(ctx)
	if err != nil {
		return nil, err
	}
	if err := h.s.Unshare(ctx, a, uuid.UUID(req.Id), req.UserId); err != nil {
		return nil, err
	}
	return noteapi.UnshareNote204Response{}, nil
}

// ErrorHandler is the strict server's ResponseErrorHandlerFunc: it maps
// domain errors to Problem Details per spec §7 — ErrNotFound 404,
// ErrForbidden 403, ErrInvalid 400 — and anything else to a 500 whose body
// says only "internal error", after logging the full error.
//
// 404 and 403 use fixed details: what wraps them ("authorize: …") is for the
// log, not the client. A validation message is written for the client, so a
// 400 carries it.
func (h *Handler) ErrorHandler(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, ErrNotFound):
		httpx.WriteProblem(w, r, http.StatusNotFound, "note not found")
	case errors.Is(err, ErrForbidden):
		httpx.WriteProblem(w, r, http.StatusForbidden, "forbidden")
	case errors.Is(err, ErrInvalid):
		httpx.WriteProblem(w, r, http.StatusBadRequest, err.Error())
	default:
		slog.ErrorContext(r.Context(), "internal error", "error", err, "method", r.Method, "path", r.URL.Path)
		httpx.WriteProblem(w, r, http.StatusInternalServerError, "internal error")
	}
}

// RequestErrorHandler is the strict server's RequestErrorHandlerFunc: a
// request body it could not decode is the client's fault, so it answers 400
// through ErrorHandler instead of the 500 an unknown error would get.
func (h *Handler) RequestErrorHandler(w http.ResponseWriter, r *http.Request, err error) {
	h.ErrorHandler(w, r, fmt.Errorf("%w: %w", ErrInvalid, err))
}
