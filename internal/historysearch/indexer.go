package historysearch

import (
	"context"
	"log/slog"

	"github.com/taigrr/crush/internal/embedding"
	"github.com/taigrr/crush/internal/message"
)

// StartIndexer subscribes to message events synchronously and returns a
// function that embeds finished messages in the background under the
// active signature. Call it before anything can write messages and run
// the returned function in a goroutine; it blocks until ctx is cancelled.
// Subscribing first matters because pubsub has no replay: a message
// finished between startup and Subscribe would otherwise never be
// embedded without a manual backfill. The returned function is a no-op
// when the embedder is disabled.
//
// Embedding happens off the write path: failures are logged and never
// block message persistence. Already-embedded messages are skipped via
// HasVector, so the streaming UpdatedEvent storm collapses to a single
// embed once a message is finished.
func StartIndexer(ctx context.Context, messages message.Service, emb embedding.Service) func() {
	if emb == nil || !emb.Enabled() {
		return func() {}
	}
	events := messages.Subscribe(ctx)
	return func() {
		// Reconcile drops vectors left over from a previous embedder
		// (signature mismatch) so stale rows never pollute search. Events
		// published meanwhile wait in the subscription.
		if err := emb.Reconcile(ctx); err != nil {
			slog.Warn("Embedding reconcile failed", "error", err)
		}
		for {
			select {
			case <-ctx.Done():
				return
			case event, ok := <-events:
				if !ok {
					return
				}
				indexMessage(ctx, emb, event.Payload)
			}
		}
	}
}

// indexMessage embeds one message if it is a finished, embeddable role
// and not already embedded under the active signature.
func indexMessage(ctx context.Context, emb embedding.Service, m message.Message) {
	if !embeddableMessage(m) {
		return
	}
	body := MessageBody(m)
	if body == "" {
		return
	}
	has, err := emb.HasVector(ctx, embedding.SourceMessage, m.ID)
	if err != nil {
		slog.Debug("Embedding HasVector check failed", "message_id", m.ID, "error", err)
		return
	}
	if has {
		return
	}
	if err := emb.Embed(ctx, embedding.SourceMessage, m.ID, m.SessionID, body); err != nil {
		slog.Debug("Embedding message failed", "message_id", m.ID, "error", err)
	}
}
