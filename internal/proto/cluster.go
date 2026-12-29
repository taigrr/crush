package proto

import "github.com/taigrr/crush/internal/cluster"

// ClusterInitRequest creates a new cluster on the server.
type ClusterInitRequest struct {
	// Endpoints overrides the auto-detected advertised addresses.
	Endpoints []cluster.Endpoint `json:"endpoints,omitempty"`
}

// ClusterJoinRequest asks the server to join an existing cluster.
type ClusterJoinRequest struct {
	// Addr is a member's cluster address (host or host:port).
	Addr  string `json:"addr"`
	Token string `json:"token"`
	// Endpoints overrides the auto-detected advertised addresses.
	Endpoints []cluster.Endpoint `json:"endpoints,omitempty"`
	// TimeoutSeconds bounds the wait for approval (default 10 minutes).
	TimeoutSeconds int `json:"timeout_seconds,omitempty"`
}

// ClusterRefRequest names a node, join request, or new node name.
type ClusterRefRequest struct {
	Ref string `json:"ref"`
}

// ClusterUpgradeRequest asks every member to install a release.
type ClusterUpgradeRequest struct {
	// Version is the release tag; empty means latest.
	Version string `json:"version,omitempty"`
	// Only re-targets these node IDs or names (empty: every member).
	Only []string `json:"only,omitempty"`
}

// ClusterUpgradeResponse reports each member's answer to an upgrade.
type ClusterUpgradeResponse struct {
	Results []cluster.UpgradeResult `json:"results"`
}

// ClusterTokenResponse carries a join token and per-member errors from
// a broadcast operation.
type ClusterTokenResponse struct {
	Token  string   `json:"token,omitempty"`
	Errors []string `json:"errors,omitempty"`
}

// ClusterPingResult is one member's reachability.
type ClusterPingResult struct {
	NodeID    string `json:"node_id"`
	Name      string `json:"name"`
	RTTMillis int64  `json:"rtt_ms"`
	Version   string `json:"version,omitempty"`
	// Status is ok, error, unresponsive (TCP connects but the request
	// times out), or offline.
	Status cluster.PingStatus `json:"status,omitempty"`
	Error  string             `json:"error,omitempty"`
	// Endpoint is the address that answered (or was tried last).
	Endpoint string `json:"endpoint,omitempty"`
	// WrongPeer names the node that answered at one of the member's
	// addresses in its place: a stale address now held by another node.
	WrongPeer string `json:"wrong_peer,omitempty"`
}

// ClusterRefreshEndpointsResponse is the outcome of re-detecting and
// re-advertising this node's endpoints.
type ClusterRefreshEndpointsResponse struct {
	Endpoints []string `json:"endpoints"`
	Version   int64    `json:"version"`
	Changed   bool     `json:"changed"`
	Pinned    bool     `json:"pinned,omitempty"`
	Errors    []string `json:"errors,omitempty"`
}
