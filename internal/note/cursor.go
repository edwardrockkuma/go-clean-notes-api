package note

import (
	"encoding/base64"
	"fmt"
	"strings"
	"time"
	"uuid"
)

// errBadCursor is what DecodeCursor returns for anything it did not make. The
// message is fixed: it becomes a 400's detail, and neither the client's input
// nor the underlying parse error belongs there.
var errBadCursor = fmt.Errorf("bad cursor: %w", ErrInvalid)

// EncodeCursor turns c into the opaque string a client sends back as
// ?cursor=: created_at in RFC 3339 with nanoseconds, "|", the UUID, all in
// base64url without padding.
func EncodeCursor(c Cursor) string {
	raw := c.CreatedAt.Format(time.RFC3339Nano) + "|" + c.ID.String()
	return base64.RawURLEncoding.EncodeToString([]byte(raw))
}

// DecodeCursor reverses EncodeCursor. Anything that is not a cursor it made
// — bad base64, no "|", a bad time or UUID — is an error wrapping
// ErrInvalid, so the client gets 400 rather than 500.
func DecodeCursor(s string) (Cursor, error) {
	raw, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return Cursor{}, errBadCursor
	}
	at, id, found := strings.Cut(string(raw), "|")
	if !found {
		return Cursor{}, errBadCursor
	}
	createdAt, err := time.Parse(time.RFC3339Nano, at)
	if err != nil {
		return Cursor{}, errBadCursor
	}
	parsedID, err := uuid.Parse(id)
	if err != nil {
		return Cursor{}, errBadCursor
	}
	return Cursor{CreatedAt: createdAt, ID: parsedID}, nil
}
