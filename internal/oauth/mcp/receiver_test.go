package mcpoauth

import (
	"context"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/stretchr/testify/require"
)

// newTestReceiver starts a callback receiver on an ephemeral port and
// returns it with its callback URL. openURL is invoked for every flow.
func newTestReceiver(t *testing.T, openURL func(string) error) (*callbackReceiver, string) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	r := newCallbackReceiver()
	r.handler = &Handler{openURL: openURL}
	go r.serve(listener)
	t.Cleanup(r.close)
	return r, "http://" + listener.Addr().String() + "/callback"
}

// redirect simulates the browser following the authorization server's
// redirect. Errors are ignored: it may race with the receiver shutting down
// after the flow already completed.
func redirect(cbURL, state string) {
	resp, err := http.Get(cbURL + "?code=c-" + state + "&state=" + state)
	if err == nil {
		_ = resp.Body.Close()
	}
}

// TestCallbackReceiver_LaterFlowGetsOwnRedirect reproduces OA-1 and OA-2:
// a redirect that arrives after its flow was cancelled must not be handed
// to the next flow on the same handler, and the next flow's own redirect
// must still be delivered.
func TestCallbackReceiver_LaterFlowGetsOwnRedirect(t *testing.T) {
	t.Parallel()

	var cbURL string
	var flow int
	r, u := newTestReceiver(t, func(string) error {
		flow++
		if flow == 2 {
			// The stale first-flow redirect arrives while flow 2 waits.
			redirect(cbURL, "s1")
			go redirect(cbURL, "s2")
		}
		return nil
	})
	cbURL = u

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := r.fetchAuthorizationCode(ctx, &auth.AuthorizationArgs{URL: "http://as/authorize?state=s1"})
	require.ErrorIs(t, err, context.Canceled)

	// Stale redirect for the cancelled first flow.
	redirect(cbURL, "s1")

	ctx2, cancel2 := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel2()
	res, err := r.fetchAuthorizationCode(ctx2, &auth.AuthorizationArgs{URL: "http://as/authorize?state=s2"})
	require.NoError(t, err, "second flow's redirect was dropped")
	require.Equal(t, "s2", res.State, "second flow received a stale redirect")
}

// TestCallbackReceiver_SecondFlowRedirectDelivered reproduces OA-2: after a
// first flow completed, the redirect of a second flow on the same handler
// must still reach it instead of being swallowed by a spent sync.Once.
func TestCallbackReceiver_SecondFlowRedirectDelivered(t *testing.T) {
	t.Parallel()

	var cbURL string
	var flow int
	r, u := newTestReceiver(t, func(string) error {
		flow++
		go redirect(cbURL, map[int]string{1: "s1", 2: "s2"}[flow])
		return nil
	})
	cbURL = u

	for _, want := range []string{"s1", "s2"} {
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		res, err := r.fetchAuthorizationCode(ctx, &auth.AuthorizationArgs{URL: "http://as/authorize?state=" + want})
		cancel()
		require.NoError(t, err, "redirect for flow %s was dropped", want)
		require.Equal(t, want, res.State)
	}
}

// TestCallbackReceiver_CloseBeforeServe reproduces OA-3: Close that runs
// before serve has installed its server must still release the listener.
func TestCallbackReceiver_CloseBeforeServe(t *testing.T) {
	t.Parallel()

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })

	r := newCallbackReceiver()
	r.close()

	done := make(chan struct{})
	go func() {
		r.serve(listener)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("serve kept the listener open after close")
	}
	_, err = net.Dial("tcp", listener.Addr().String())
	require.Error(t, err, "listener still accepting after close")
}
