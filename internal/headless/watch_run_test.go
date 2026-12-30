package headless

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/taigrr/crush/internal/proto"
	"github.com/taigrr/crush/internal/pubsub"
)

func userMsg(id, text string) proto.Message {
	return proto.Message{ID: id, SessionID: "S", Role: proto.User, Parts: []proto.ContentPart{proto.TextContent{Text: text}}}
}

func ourRC(runID string) pubsub.Event[proto.RunComplete] {
	return pubsub.Event[proto.RunComplete]{Payload: proto.RunComplete{SessionID: "S", RunID: runID, MessageID: "m", Text: "ok"}}
}

// MCPS-1: our turn ended and a foreign turn is asking for permission. Our
// own user message arrives late (unordered brokers), ahead of our ready
// RunComplete. The run completed, so it must not be reported as blocked.
func TestWatch_RunCompleteBeatsForeignBlock(t *testing.T) {
	t.Parallel()

	c := newFakeWatchClient()
	c.pending = proto.PendingPrompts{Permissions: []proto.PermissionRequest{{ID: "p", SessionID: "S", Description: "foreign"}}}
	c.events <- pubsub.Event[proto.Message]{Payload: userMsg("u", "hi")}
	c.events <- ourRC("R")
	tr := NewTracker("S", "R", nil)
	tr.AwaitUserPrompt("hi")
	out := Watch(t.Context(), c, WatchRequest{WorkspaceID: "ws", SessionID: "S", Tracker: tr, Events: c.events, StopOnBlock: true})
	require.Equal(t, StatusCompleted, out.Status)
}

// MCPS-2: Ctrl+C and our RunComplete are both ready. The run finished, so
// the watcher must report it rather than an interruption (which would make
// the caller cancel whatever turn runs next).
func TestWatch_RunCompleteBeatsCancel(t *testing.T) {
	t.Parallel()

	for range 50 {
		c := newFakeWatchClient()
		c.events <- ourRC("R")
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		out := Watch(ctx, c, WatchRequest{WorkspaceID: "ws", SessionID: "S", Tracker: NewTracker("S", "R", nil), Events: c.events})
		require.Equal(t, StatusCompleted, out.Status)
		require.False(t, out.Interrupted)
	}
}

// MCPS-3: the deadline and our RunComplete are both ready. A title event
// handled first holds the loop until the deadline has fired.
func TestWatch_RunCompleteBeatsDeadline(t *testing.T) {
	t.Parallel()

	for range 20 {
		c := newFakeWatchClient()
		c.events <- pubsub.Event[proto.Session]{Payload: proto.Session{ID: "S", Title: "t"}}
		c.events <- ourRC("R")
		out := Watch(t.Context(), c, WatchRequest{
			WorkspaceID: "ws", SessionID: "S", Tracker: NewTracker("S", "R", nil), Events: c.events,
			Timeout: time.Millisecond,
			OnTitle: func(string) { time.Sleep(10 * time.Millisecond) },
		})
		require.Equal(t, StatusCompleted, out.Status)
	}
}

// MCPS-4: the send call failed after the server accepted the prompt and our
// turn is running. Exit 1 would leave a live run behind; follow it instead.
func TestWatch_SendErrorAfterAcceptFollowsRun(t *testing.T) {
	t.Parallel()

	c := newFakeWatchClient()
	c.setBusy(true)
	sendErr := make(chan error, 1)
	sendErr <- errors.New("transport reset")
	tr := NewTracker("S", "R", nil)
	tr.AwaitUserPrompt("hi")
	c.afterBusy = func(f *fakeWatchClient) {
		f.events <- pubsub.Event[proto.Message]{Payload: userMsg("u", "hi")}
		f.events <- ourRC("R")
	}
	out := Watch(t.Context(), c, WatchRequest{WorkspaceID: "ws", SessionID: "S", Tracker: tr, Events: c.events, SendErr: sendErr})
	require.Equal(t, StatusCompleted, out.Status)
}

// A send error when nothing is running still fails right away.
func TestWatch_SendErrorIdleFails(t *testing.T) {
	t.Parallel()

	c := newFakeWatchClient()
	sendErr := make(chan error, 1)
	sendErr <- errors.New("refused")
	tr := NewTracker("S", "R", nil)
	tr.AwaitUserPrompt("hi")
	out := Watch(t.Context(), c, WatchRequest{WorkspaceID: "ws", SessionID: "S", Tracker: tr, Events: c.events, SendErr: sendErr})
	require.Equal(t, StatusError, out.Status)
	require.Equal(t, ExitFailure, out.ExitCode)
}
