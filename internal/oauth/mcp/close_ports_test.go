package mcpoauth

import (
	"fmt"
	"net"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestHandler_CloseReleasesCallbackPort checks that Close right after
// NewHandler frees the callback port even when the serve goroutine has not
// installed its server yet (OA-3). Before the fix the listener leaked, and
// repeated test runs exhausted all callback ports.
func TestHandler_CloseReleasesCallbackPort(t *testing.T) {
	for range 50 {
		h, err := NewHandler("test", "http://127.0.0.1:1/mcp", nil, nil, nil, false, 0)
		require.NoError(t, err)
		h.Close()
	}
	for _, p := range callbackPorts {
		l, err := net.Listen("tcp", fmt.Sprintf("localhost:%d", p))
		require.NoError(t, err, "callback port %d still bound after Close", p)
		_ = l.Close()
	}
}
