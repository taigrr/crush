package app

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/taigrr/crush/internal/db"
	"github.com/taigrr/crush/internal/session"
)

// Two concurrent wakes of one workspace both build an app on the same
// pooled database. The losing build must not mark the winner's live turn
// as interrupted (SCH-3).
func TestSweepInterruptedSkipsLiveSharedConnection(t *testing.T) {
	dataDir := t.TempDir()
	t.Cleanup(db.ResetPool)

	winnerConn, err := db.Connect(t.Context(), dataDir)
	require.NoError(t, err)
	winner := session.NewService(db.New(winnerConn), winnerConn)
	sweepInterrupted(t.Context(), winnerConn, winner)

	live, err := winner.Create(t.Context(), "live")
	require.NoError(t, err)
	require.NoError(t, winner.SetStopReason(t.Context(), live.ID, session.StopReasonRunning))

	loserConn, err := db.Connect(t.Context(), dataDir)
	require.NoError(t, err)
	require.Same(t, winnerConn, loserConn, "same data dir shares the pooled connection")
	loser := session.NewService(db.New(loserConn), loserConn)
	sweepInterrupted(t.Context(), loserConn, loser)

	got, err := winner.Get(t.Context(), live.ID)
	require.NoError(t, err)
	require.Equal(t, session.StopReasonRunning, got.StopReason, "live turn must stay running")
}

// A fresh open of the data directory still sweeps markers left by a
// previous process.
func TestSweepInterruptedOnFreshOpen(t *testing.T) {
	dataDir := t.TempDir()
	t.Cleanup(db.ResetPool)

	conn, err := db.Connect(t.Context(), dataDir)
	require.NoError(t, err)
	sessions := session.NewService(db.New(conn), conn)
	sweepInterrupted(t.Context(), conn, sessions)
	stale, err := sessions.Create(t.Context(), "stale")
	require.NoError(t, err)
	require.NoError(t, sessions.SetStopReason(t.Context(), stale.ID, session.StopReasonRunning))
	require.NoError(t, db.Release(dataDir))

	conn, err = db.Connect(t.Context(), dataDir)
	require.NoError(t, err)
	sessions = session.NewService(db.New(conn), conn)
	sweepInterrupted(t.Context(), conn, sessions)
	got, err := sessions.Get(t.Context(), stale.ID)
	require.NoError(t, err)
	require.Equal(t, session.StopReasonInterrupted, got.StopReason)
}
