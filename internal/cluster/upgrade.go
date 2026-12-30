package cluster

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"os"
	"slices"
	"sync"
	"time"
)

// UpgradeOutcome is how one member answered an upgrade request.
type UpgradeOutcome string

const (
	// UpgradeAcked means the member accepted the request.
	UpgradeAcked UpgradeOutcome = "acked"
	// UpgradeFailed means the member answered with an error.
	UpgradeFailed UpgradeOutcome = "failed"
	// UpgradeUnresponsive means the member accepted a TCP connection but
	// never answered the request.
	UpgradeUnresponsive UpgradeOutcome = "unresponsive"
	// UpgradeOffline means no endpoint of the member accepted a
	// connection.
	UpgradeOffline UpgradeOutcome = "offline"
)

// PingStatus classifies a member's reachability.
type PingStatus string

const (
	// PingOK means the member answered.
	PingOK PingStatus = "ok"
	// PingError means the member answered with an error status.
	PingError PingStatus = "error"
	// PingUnresponsive means TCP connected but the request timed out.
	PingUnresponsive PingStatus = "unresponsive"
	// PingOffline means no endpoint accepted a connection.
	PingOffline PingStatus = "offline"
)

const (
	upgradeAttempts       = 4
	upgradeAttemptTimeout = 10 * time.Second
	upgradeBackoffMin     = time.Second
	upgradeBackoffMax     = 8 * time.Second
	probeDialTimeout      = 2 * time.Second
)

// UpgradeResult is one member's answer to an upgrade broadcast.
type UpgradeResult struct {
	NodeID   string         `json:"node_id"`
	Name     string         `json:"name"`
	Outcome  UpgradeOutcome `json:"outcome"`
	Attempts int            `json:"attempts"`
	Error    string         `json:"error,omitempty"`
}

// UpgradeOptions tunes [Node.UpgradeMembers]. Zero values use defaults.
type UpgradeOptions struct {
	// Only restricts the request to these node IDs or names (empty: every
	// other member).
	Only           []string
	Attempts       int
	AttemptTimeout time.Duration
	BackoffMin     time.Duration
	BackoffMax     time.Duration
}

// VersionReject records a peer refused for running another release.
type VersionReject struct {
	NodeID        string    `json:"node_id,omitempty"`
	Name          string    `json:"name,omitempty"`
	RemoteAddr    string    `json:"remote_addr,omitempty"`
	RemoteVersion string    `json:"remote_version"`
	Error         string    `json:"error"`
	At            time.Time `json:"at"`
}

type rejectLog struct {
	mu   sync.Mutex
	byID map[string]VersionReject
}

// UpgradeMembers asks members to install version and waits for each to
// acknowledge, retrying with backoff up to a bound. It returns one result
// per targeted member, in member order.
func (n *Node) UpgradeMembers(ctx context.Context, version string, opts UpgradeOptions) []UpgradeResult {
	attempts := opts.Attempts
	if attempts <= 0 {
		attempts = upgradeAttempts
	}
	perTry := cmpDuration(opts.AttemptTimeout, upgradeAttemptTimeout)
	backMin := cmpDuration(opts.BackoffMin, upgradeBackoffMin)
	backMax := cmpDuration(opts.BackoffMax, upgradeBackoffMax)

	targets := n.otherMembers()
	if len(opts.Only) > 0 {
		targets = slices.DeleteFunc(targets, func(m Member) bool {
			return !slices.Contains(opts.Only, m.NodeID) && !slices.Contains(opts.Only, m.Name)
		})
	}
	results := make([]UpgradeResult, len(targets))
	var wg sync.WaitGroup
	for i, m := range targets {
		wg.Go(func() {
			results[i] = n.upgradeOne(ctx, m, version, attempts, perTry, backMin, backMax)
		})
	}
	wg.Wait()
	return results
}

func (n *Node) upgradeOne(ctx context.Context, m Member, version string, attempts int, perTry, backMin, backMax time.Duration) UpgradeResult {
	res := UpgradeResult{NodeID: m.NodeID, Name: m.Name}
	backoff := backMin
retry:
	for res.Attempts < attempts {
		res.Attempts++
		cctx, cancel := context.WithTimeout(ctx, perTry)
		err := n.callMember(cctx, m, http.MethodPost, "/cluster/v1/upgrade", upgradeBody{Version: version}, nil)
		cancel()
		if err == nil {
			res.Outcome, res.Error = UpgradeAcked, ""
			return res
		}
		res.Error = err.Error()
		if IsPeerStatus(err) {
			// The member answered; retrying will not change its mind.
			res.Outcome = UpgradeFailed
			break
		}
		res.Outcome = UpgradeOutcome(n.classifyTransport(ctx, m, err))
		if res.Attempts >= attempts || ctx.Err() != nil {
			break
		}
		select {
		case <-ctx.Done():
			break retry
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, backMax)
	}
	slog.Warn("Cluster upgrade not acknowledged", "member", m.Name, "outcome", res.Outcome, "attempts", res.Attempts, "error", res.Error)
	return res
}

// Probe pings a member and classifies the result, distinguishing a node
// that accepts TCP but never answers from one that is offline.
func (n *Node) Probe(ctx context.Context, m Member) (NodeInfo, time.Duration, PingStatus, error) {
	res := n.PingMember(ctx, m)
	return res.Info, res.RTT, res.Status, res.Err
}

// classifyTransport decides whether a transport failure came from a
// hung node (TCP accepts, request times out) or an offline one.
func (n *Node) classifyTransport(ctx context.Context, m Member, err error) PingStatus {
	if !isTimeout(err) {
		return PingOffline
	}
	// The probe gets its own budget: the attempt that just failed has
	// usually used up the caller's deadline, and a dial under it would
	// report every hung member as offline.
	ctx = context.WithoutCancel(ctx)
	var dialer net.Dialer
	// Try every address callMember would, device-record hosts (VPN,
	// Tailscale) included, so a member reachable only there is not
	// reported offline.
	for _, c := range memberDialCandidates(m) {
		dctx, cancel := context.WithTimeout(ctx, probeDialTimeout)
		conn, derr := dialer.DialContext(dctx, "tcp", c.addr)
		cancel()
		if derr == nil {
			_ = conn.Close()
			return PingUnresponsive
		}
	}
	return PingOffline
}

func isTimeout(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, os.ErrDeadlineExceeded) {
		return true
	}
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

// recordVersionReject logs and remembers a peer refused for an
// incompatible release, so stragglers show up in [Node.Status].
func (n *Node) recordVersionReject(r *http.Request, remoteVersion string, err error) {
	rej := VersionReject{RemoteAddr: r.RemoteAddr, RemoteVersion: remoteVersion, Error: err.Error(), At: time.Now()}
	if peer, perr := peerFromState(r.TLS, n.trustedKeys()); perr == nil {
		rej.NodeID = peer.NodeID
		if st, serr := n.store.Snapshot(); serr == nil {
			if m, ok := st.Member(peer.NodeID); ok {
				rej.Name = m.Name
			}
		}
	}
	slog.Warn("Rejected cluster peer with incompatible version", "node", rej.Name, "node_id", rej.NodeID, "remote_addr", rej.RemoteAddr, "remote_version", remoteVersion, "local_version", n.version)
	key := rej.NodeID
	if key == "" {
		key = rej.RemoteAddr
	}
	n.rejects.mu.Lock()
	defer n.rejects.mu.Unlock()
	if n.rejects.byID == nil {
		n.rejects.byID = map[string]VersionReject{}
	}
	n.rejects.byID[key] = rej
}

// VersionRejects returns the most recent rejection per peer, newest
// first. A peer is dropped once it talks to this node compatibly.
func (n *Node) VersionRejects() []VersionReject {
	n.rejects.mu.Lock()
	defer n.rejects.mu.Unlock()
	var out []VersionReject
	for _, r := range n.rejects.byID {
		out = append(out, r)
	}
	slices.SortFunc(out, func(a, b VersionReject) int { return b.At.Compare(a.At) })
	return out
}

// clearVersionReject forgets a peer once it talks to us compatibly.
func (n *Node) clearVersionReject(nodeID string) {
	n.rejects.mu.Lock()
	defer n.rejects.mu.Unlock()
	delete(n.rejects.byID, nodeID)
}
