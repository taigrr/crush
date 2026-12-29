package app

import (
	"context"
	"sync"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/stretchr/testify/require"
	"github.com/taigrr/crush/internal/pubsub"
)

type finalMessage struct{}

type runComplete struct{}

// TestRunCompleteFollowsFinalMessage reproduces PS-1: the final message
// update is published upstream before RunComplete, yet a subscriber of
// app.events must never observe RunComplete first.
func TestRunCompleteFollowsFinalMessage(t *testing.T) {
	t.Parallel()

	for range 500 {
		ctx, cancel := context.WithCancel(t.Context())
		app := &App{
			events:          pubsub.NewBroker[tea.Msg](),
			serviceEventsWG: &sync.WaitGroup{},
		}
		messages := pubsub.NewBroker[finalMessage]()
		runs := pubsub.NewBroker[runComplete]()
		out := app.events.Subscribe(ctx)

		wireRunFanIns(ctx, app, messages.Subscribe, runs.Subscribe)

		messages.Publish(pubsub.UpdatedEvent, finalMessage{})
		runs.PublishMustDeliver(ctx, pubsub.UpdatedEvent, runComplete{})

		require.IsType(t, pubsub.Event[finalMessage]{}, (<-out).Payload)
		require.IsType(t, pubsub.Event[runComplete]{}, (<-out).Payload)

		cancel()
		app.serviceEventsWG.Wait()
		app.events.Shutdown()
	}
}

func wireRunFanIns(
	ctx context.Context,
	app *App,
	messages func(context.Context) <-chan pubsub.Event[finalMessage],
	runs func(context.Context) <-chan pubsub.Event[runComplete],
) {
	subscribeOrderedRunCompletions(ctx, app, messages, runs)
}
