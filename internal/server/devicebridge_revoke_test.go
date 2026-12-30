package server

import (
	"encoding/json"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/nats-io/nats.go"
	"github.com/stretchr/testify/require"
)

// DB-1: a revocation (and its notice) landing between a request's
// revocation check and its reply must not let the reply follow the notice.
func TestDeviceBridgeNoReplyAfterRevokeNotice(t *testing.T) {
	t.Parallel()
	srv, c := initPhoneNode(t)
	ph := pairPhone(t, srv, c)
	b := srv.pairing.bridge.Load()
	b.local = http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{}`))
	})

	var mu sync.Mutex
	var order []string
	noticed := make(chan struct{})
	replied := make(chan struct{})
	b.published = func(kind string) {
		mu.Lock()
		order = append(order, kind)
		mu.Unlock()
		switch kind {
		case "control":
			close(noticed)
		case "reply":
			close(replied)
		}
	}
	b.replyChecked = func() {
		go func() {
			_, err := srv.pairing.reg.Revoke(ph.id, "n", time.Now())
			require.NoError(t, err)
		}()
		// Give the revocation notice the chance to overtake the reply. A
		// correct bridge holds it back until the reply is out.
		select {
		case <-noticed:
		case <-time.After(500 * time.Millisecond):
		}
	}

	data, err := json.Marshal(bridgeRequest{V: wireVersion, ID: uuid.NewString(), Method: "GET", Path: "/v1/workspaces"})
	require.NoError(t, err)
	b.onAPI(&nats.Msg{Subject: subjClientRoot + ph.id + "." + verbAPI + ".any", Reply: "_INBOX." + ph.id + ".x", Data: data})

	for _, ch := range []chan struct{}{replied, noticed} {
		select {
		case <-ch:
		case <-time.After(deviceWait):
			t.Fatal("reply or notice never sent")
		}
	}
	mu.Lock()
	defer mu.Unlock()
	require.Equal(t, []string{"reply", "control"}, order)
}

// DB-2: a request admitted just before a revocation gets a born-cancelled
// context; its handler must not run at all.
func TestDeviceBridgeNoHandlerForRevoked(t *testing.T) {
	t.Parallel()
	srv, c := initPhoneNode(t)
	ph := pairPhone(t, srv, c)
	b := srv.pairing.bridge.Load()
	ran := make(chan struct{}, 1)
	b.local = http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		ran <- struct{}{}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{}`))
	})

	d, ok := srv.pairing.reg.Get(ph.id)
	require.True(t, ok)
	_, err := srv.pairing.reg.Revoke(ph.id, "n", time.Now())
	require.NoError(t, err)
	ctx := b.work(ph.id)
	require.Error(t, ctx.Err())

	resp, done := b.execute(ctx, d, bridgeRequest{V: wireVersion, ID: uuid.NewString(), Method: "POST", Path: "/v1/workspaces/w/sessions", IdempotencyKey: "k", JSON: json.RawMessage(`{}`)})
	<-done
	require.NotNil(t, resp.Error)
	select {
	case <-ran:
		t.Fatal("handler ran for a revoked device")
	default:
	}
}
