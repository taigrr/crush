package backend_test

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/taigrr/crush/internal/backend"
	"github.com/taigrr/crush/internal/proto"
)

// TestMoveRefusesPromptsWhileInFlight covers REP-3: a prompt accepted on
// the source after the move has started would write after the export and
// be lost when ownership flips to the destination.
func TestMoveRefusesPromptsWhileInFlight(t *testing.T) {
	p := newMovePair(t)
	inPreflight, release := make(chan struct{}), make(chan struct{})
	p.aToB.beforePreflight = func() {
		close(inPreflight)
		<-release
	}
	done := make(chan error, 1)
	go func() {
		_, err := p.move(t.Context())
		done <- err
	}()
	select {
	case <-inPreflight:
	case err := <-done:
		t.Fatalf("move ended before preflight: %v", err)
	}

	err := p.a.b.SendMessage(p.ws.ID, proto.AgentMessage{SessionID: p.session.ID, Prompt: "late write"})
	close(release)
	require.ErrorIs(t, err, backend.ErrSessionMoving, "a prompt during a move must be refused")
	require.NoError(t, <-done)
}
