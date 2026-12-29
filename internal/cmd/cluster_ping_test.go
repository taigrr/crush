package cmd

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/taigrr/crush/internal/proto"
)

func TestPrintPingShowsEndpointAndMismatch(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	printPing(&buf, []proto.ClusterPingResult{
		{Name: "mini1", RTTMillis: 3, Version: "v1", Endpoint: "192.168.2.241:7731"},
		{Name: "mini3", Endpoint: "192.168.9.240:7731", WrongPeer: "mini2", Error: "endpoint answered as another node"},
	})
	out := buf.String()
	require.Contains(t, out, "192.168.2.241:7731")
	require.Contains(t, out, "IDENTITY MISMATCH: 192.168.9.240:7731 answered as mini2")
}
