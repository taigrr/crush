-- +goose Up
-- +goose StatementBegin

-- A message vector must not outlive its message (IDX-1). Deleting a
-- message, a session's messages, or a session drops the matching
-- vectors, and an indexer embed that lands after the delete is ignored
-- instead of storing an orphan row. Doing this in the database keeps it
-- atomic with the delete; Go-side cleanup would race the indexer.
DELETE FROM embeddings
WHERE source_type = 'message'
  AND source_id NOT IN (SELECT id FROM messages);
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TRIGGER IF NOT EXISTS delete_message_embeddings
AFTER DELETE ON messages
BEGIN
DELETE FROM embeddings WHERE source_type = 'message' AND source_id = OLD.id;
END;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TRIGGER IF NOT EXISTS delete_session_embeddings
AFTER DELETE ON sessions
BEGIN
DELETE FROM embeddings WHERE session_id = OLD.id;
END;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TRIGGER IF NOT EXISTS ignore_orphan_message_embedding
BEFORE INSERT ON embeddings
WHEN NEW.source_type = 'message'
  AND NOT EXISTS (SELECT 1 FROM messages WHERE id = NEW.source_id)
BEGIN
SELECT RAISE(IGNORE);
END;
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP TRIGGER IF EXISTS ignore_orphan_message_embedding;
DROP TRIGGER IF EXISTS delete_session_embeddings;
DROP TRIGGER IF EXISTS delete_message_embeddings;
-- +goose StatementEnd
