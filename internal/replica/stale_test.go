package replica

import (
	"context"
	"database/sql"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/taigrr/crush/internal/db"
)

func sessionAt(t *testing.T, conn *sql.DB, id, title string, updatedAt int64) {
	t.Helper()
	exec(t, conn, `INSERT INTO sessions (id, title, message_count, prompt_tokens, completion_tokens, cost, updated_at, created_at) VALUES (?,?,0,0,0,0,?,?)
		ON CONFLICT(id) DO UPDATE SET title = excluded.title, updated_at = excluded.updated_at`, id, title, updatedAt, updatedAt)
}

func titleOwner(t *testing.T, conn *sql.DB, id string) (title, owner string) {
	t.Helper()
	require.NoError(t, conn.QueryRow(`SELECT title, owner_node FROM sessions WHERE id = ?`, id).Scan(&title, &owner))
	return title, owner
}

// TestApplyIgnoresStaleRows covers REP-4: a batch served before a newer
// one (an in-flight pull that lands after a move's import) must not
// roll the replica back.
func TestApplyIgnoresStaleRows(t *testing.T) {
	t.Cleanup(db.ResetPool)
	ctx := context.Background()
	a, b := open(t), open(t)

	sessionAt(t, a, "s1", "old", 100)
	stale, err := Serve(ctx, a, "nodeA", -1, 0, true)
	require.NoError(t, err)
	sessionAt(t, a, "s1", "new", 200)
	fresh, err := Serve(ctx, a, "nodeA", -1, 0, true)
	require.NoError(t, err)

	_, err = Apply(ctx, b, "nodeA", roundTrip(t, fresh))
	require.NoError(t, err)
	_, err = Apply(ctx, b, "nodeA", roundTrip(t, stale))
	require.NoError(t, err)
	title, _ := titleOwner(t, b, "s1")
	require.Equal(t, "new", title, "a stale batch rolled the replica back")
}

// TestApplyIgnoresStaleBatchFromOldOwner covers REP-5: a batch the old
// owner served before a move must not repoint the replica back to it
// after the new owner's row has been applied.
func TestApplyIgnoresStaleBatchFromOldOwner(t *testing.T) {
	t.Cleanup(db.ResetPool)
	ctx := context.Background()
	a, c, laptop := open(t), open(t), open(t)

	sessionAt(t, a, "s1", "on a", 100)
	stale, err := Serve(ctx, a, "nodeA", -1, 0, true)
	require.NoError(t, err)

	// The session moves to c, which claims it later than a's last write.
	sessionAt(t, c, "s1", "on c", 200)
	fresh, err := Serve(ctx, c, "nodeC", -1, 0, true)
	require.NoError(t, err)
	_, err = Apply(ctx, laptop, "nodeC", roundTrip(t, fresh))
	require.NoError(t, err)

	_, err = Apply(ctx, laptop, "nodeA", roundTrip(t, stale))
	require.NoError(t, err)
	title, owner := titleOwner(t, laptop, "s1")
	require.Equal(t, "nodeC", owner, "a stale batch from the old owner took the replica back")
	require.Equal(t, "on c", title)

	// Same timestamp: the old owner still cannot take the replica back.
	sessionAt(t, a, "s1", "on a", 200)
	stale, err = Serve(ctx, a, "nodeA", -1, 0, true)
	require.NoError(t, err)
	_, err = Apply(ctx, laptop, "nodeA", roundTrip(t, stale))
	require.NoError(t, err)
	_, owner = titleOwner(t, laptop, "s1")
	require.Equal(t, "nodeC", owner)
}
