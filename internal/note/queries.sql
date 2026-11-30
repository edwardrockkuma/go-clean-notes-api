-- name: InsertNote :exec
INSERT INTO notes (id, author_id, title, body, created_at, updated_at)
VALUES (@id, @author_id, @title, @body, @created_at, @updated_at);

-- name: GetVisibleNote :one
-- Visibility is decided here, in one statement, never in Go: with all_notes
-- set, nothing is filtered; otherwise the viewer must be the author or appear
-- in note_shares for that note.
SELECT n.id, n.author_id, n.title, n.body, n.created_at, n.updated_at
FROM notes n
WHERE n.id = @id
  AND (@all_notes::boolean
       OR n.author_id = @viewer::text
       OR EXISTS (SELECT 1 FROM note_shares s
                  WHERE s.note_id = n.id AND s.user_id = @viewer::text));

-- name: ListVisibleNotes :many
-- Newest first. A NULL cursor means the first page; otherwise the row
-- comparison keeps notes strictly after the cursor in that order. The
-- visibility group is parenthesised as a whole so the cursor applies to it.
SELECT n.id, n.author_id, n.title, n.body, n.created_at, n.updated_at
FROM notes n
WHERE (@all_notes::boolean
       OR n.author_id = @viewer::text
       OR EXISTS (SELECT 1 FROM note_shares s
                  WHERE s.note_id = n.id AND s.user_id = @viewer::text))
  AND (sqlc.narg(after_created_at)::timestamptz IS NULL
       OR (n.created_at, n.id) < (sqlc.narg(after_created_at)::timestamptz, sqlc.narg(after_id)::uuid))
ORDER BY n.created_at DESC, n.id DESC
LIMIT @row_limit::integer;

-- name: UpdateNote :execrows
-- Only the editable columns: author_id and created_at never change.
UPDATE notes
SET title = @title, body = @body, updated_at = @updated_at
WHERE id = @id;

-- name: DeleteNote :exec
DELETE FROM notes WHERE id = @id;

-- name: AddShare :exec
INSERT INTO note_shares (note_id, user_id, created_at)
VALUES (@note_id, @user_id, @created_at)
ON CONFLICT DO NOTHING;

-- name: RemoveShare :exec
DELETE FROM note_shares WHERE note_id = @note_id AND user_id = @user_id;

-- name: ListShares :many
SELECT user_id FROM note_shares WHERE note_id = @note_id ORDER BY user_id;
