package historysearch

import (
	"database/sql"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/taigrr/crush/internal/db"
	"github.com/taigrr/crush/internal/message"
	"github.com/taigrr/crush/internal/session"
)

func upsertTestVector(t *testing.T, q *db.Queries, msgID, sessionID string) {
	t.Helper()
	require.NoError(t, q.UpsertEmbedding(t.Context(), db.UpsertEmbeddingParams{
		SourceType: "message",
		SourceID:   msgID,
		ChunkIdx:   0,
		Signature:  "sig",
		Dim:        1,
		Vec:        []byte{0, 0, 0, 0},
		SessionID:  sql.NullString{String: sessionID, Valid: true},
		CreatedAt:  1,
	}))
}

// TestNoOrphanVector reproduces IDX-1: vectors must not outlive their
// message, whether the message, its session's messages, or the session
// is deleted, and an in-flight indexer embed that lands after the delete
// must not resurrect a vector for the deleted message.
func TestNoOrphanVector(t *testing.T) {
	t.Cleanup(db.ResetPool)
	ctx := t.Context()

	conn, err := db.Connect(ctx, db.TempDataDir(t))
	require.NoError(t, err)
	q := db.New(conn)
	sessions := session.NewService(q, conn)
	messages := message.NewService(q)

	sess, err := sessions.Create(ctx, "s")
	require.NoError(t, err)
	newMsg := func() message.Message {
		m, err := messages.Create(ctx, sess.ID, message.CreateMessageParams{
			Role:  message.User,
			Parts: []message.ContentPart{message.TextContent{Text: "hi"}},
		})
		require.NoError(t, err)
		return m
	}

	// Single message delete removes its vector.
	m1 := newMsg()
	upsertTestVector(t, q, m1.ID, sess.ID)
	require.NoError(t, messages.Delete(ctx, m1.ID))
	total, err := q.CountEmbeddingsTotal(ctx)
	require.NoError(t, err)
	require.Zero(t, total, "message delete left an orphan vector")

	// Indexer event in flight: the embed lands after the delete.
	upsertTestVector(t, q, m1.ID, sess.ID)
	total, err = q.CountEmbeddingsTotal(ctx)
	require.NoError(t, err)
	require.Zero(t, total, "late embed resurrected a vector for a deleted message")

	// Session-wide message delete and session delete.
	m2 := newMsg()
	upsertTestVector(t, q, m2.ID, sess.ID)
	require.NoError(t, messages.DeleteSessionMessages(ctx, sess.ID))
	total, err = q.CountEmbeddingsTotal(ctx)
	require.NoError(t, err)
	require.Zero(t, total, "session message delete left an orphan vector")

	m3 := newMsg()
	upsertTestVector(t, q, m3.ID, sess.ID)
	require.NoError(t, sessions.Delete(ctx, sess.ID))
	total, err = q.CountEmbeddingsTotal(ctx)
	require.NoError(t, err)
	require.Zero(t, total, "session delete left an orphan vector")
}
