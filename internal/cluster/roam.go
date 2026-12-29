package cluster

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"sync"
	"time"
)

// defaultEndpointWatchInterval is how often this node re-detects its own
// addresses. Go has no portable interface-change notification (netlink
// on Linux, routing sockets on the BSDs and macOS, NotifyIpInterfaceChange
// on Windows), so the interfaces are polled instead: listing them is a
// cheap syscall, and a roamed node is otherwise unreachable only at its
// old address while its others keep working.
const defaultEndpointWatchInterval = 15 * time.Second

// endpointsVersionClock hands out strictly increasing endpoint versions
// (wall-clock nanoseconds, bumped past the last one), so a node that
// restarts still advertises above what it advertised before.
type endpointsVersionClock struct {
	mu   sync.Mutex
	last int64
}

func (c *endpointsVersionClock) next(floor int64) int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	v := max(time.Now().UnixNano(), c.last+1, floor+1)
	c.last = v
	return v
}

// mergeEndpoints picks the endpoints to keep for a known member when a
// record for it arrives from sender. Endpoints change only when the
// member itself, over its own mTLS-authenticated connection, sends a
// higher EndpointsVersion; any other member relaying a record (or an
// older member that sends no version over a versioned set) cannot
// rewrite them. Two unversioned records behave as before versions: the
// member's own announcement wins. A member
// that left and rejoins is unknown again (its departure drops the
// record), so the approver's announcement installs its endpoints.
func mergeEndpoints(memberID, senderID string, stored, incoming Member) ([]Endpoint, int64) {
	if memberID == senderID && len(incoming.Endpoints) > 0 &&
		(incoming.EndpointsVersion > stored.EndpointsVersion ||
			// An older member announcing itself, as before versions.
			incoming.EndpointsVersion == 0 && stored.EndpointsVersion == 0) {
		return slices.Clone(incoming.Endpoints), incoming.EndpointsVersion
	}
	return slices.Clone(stored.Endpoints), stored.EndpointsVersion
}

// introducedVersion is the endpoint version to store for a member first
// learned from sender: a version is only trusted from the member itself,
// so no introducer can pin a member's endpoints above versions it will
// ever advertise.
func introducedVersion(memberID, senderID string, v int64) int64 {
	if memberID == senderID {
		return v
	}
	return 0
}

// detectFunc lists this node's direct endpoints at port.
type detectFunc func(port int) []Endpoint

// detect lists this node's direct endpoints with the test hook when set,
// otherwise from the system interfaces.
func (n *Node) detect(port int) []Endpoint {
	if fn := n.detectHook.Load(); fn != nil {
		return (*fn)(port)
	}
	return LocalEndpoints(port)
}

// SetEndpointsPinned records whether this node's endpoints were given
// explicitly. Pinned endpoints are authoritative and never re-detected.
func (n *Node) SetEndpointsPinned(pinned bool) error {
	err := n.store.Update(func(st *State) error {
		if st.SelfEndpointsPinned == pinned && pinned {
			return errNoChange
		}
		st.SelfEndpointsPinned = pinned
		if i := slices.IndexFunc(st.Members, func(m Member) bool { return m.NodeID == n.id.ID }); i >= 0 && !pinned {
			// A version marks the set as no longer a legacy one, so
			// legacyPinned does not apply to it.
			st.Members[i].EndpointsVersion = n.endpointsClock.next(st.Members[i].EndpointsVersion)
		}
		return nil
	})
	if errors.Is(err, errNoChange) {
		return nil
	}
	return err
}

// EndpointRefresh is the outcome of [Node.RefreshEndpoints].
type EndpointRefresh struct {
	Endpoints []Endpoint `json:"endpoints"`
	Version   int64      `json:"version"`
	Changed   bool       `json:"changed"`
	Pinned    bool       `json:"pinned,omitempty"`
	// Errors lists members the advertisement did not reach (gossip and
	// the next refresh repair them).
	Errors []error `json:"-"`
}

// RefreshEndpoints re-detects this node's addresses and, when they
// changed (or force is set), stores them under a new endpoint version and
// pushes this node's record to every other member. Explicitly configured
// endpoints are kept as they are, but force still re-pushes them.
func (n *Node) RefreshEndpoints(ctx context.Context, force bool) (EndpointRefresh, error) {
	var (
		self Member
		res  EndpointRefresh
	)
	err := n.store.Update(func(st *State) error {
		i := slices.IndexFunc(st.Members, func(m Member) bool { return m.NodeID == n.id.ID })
		if i < 0 {
			return ErrNotInCluster
		}
		cur := st.Members[i]
		if !st.SelfEndpointsPinned && legacyPinned(cur) {
			// Joined before pinning was recorded with endpoints that
			// detection never yields: they were given with --advertise.
			st.SelfEndpointsPinned = true
		}
		res.Pinned = st.SelfEndpointsPinned
		next := cur.Endpoints
		if !res.Pinned {
			next = n.detectSelf(cur.Endpoints)
		}
		res.Changed = !slices.Equal(next, cur.Endpoints)
		if !res.Changed && !force {
			res.Endpoints, res.Version = cur.Endpoints, cur.EndpointsVersion
			return errNoChange
		}
		cur.Endpoints = next
		cur.EndpointsVersion = n.endpointsClock.next(cur.EndpointsVersion)
		cur.Version = n.version
		st.Members[i] = cur
		self = cur
		self.Endpoints = slices.Clone(cur.Endpoints)
		self.PublicKey = slices.Clone(cur.PublicKey)
		self.Device = cur.Device.Clone()
		res.Endpoints, res.Version = self.Endpoints, self.EndpointsVersion
		return nil
	})
	if errors.Is(err, errNoChange) {
		return res, nil
	}
	if err != nil {
		return res, err
	}
	if res.Changed {
		slog.Info("Cluster endpoints changed; re-advertising", "endpoints", EndpointAddrsOf(res.Endpoints), "version", res.Version)
	}
	self.LastSeen = time.Time{}
	res.Errors = n.broadcast(ctx, "/cluster/v1/members", membersBody{Members: []Member{self}}, "")
	return res, nil
}

// detectSelf re-detects this node's endpoints, keeping the ports in use
// (the cluster port and, when advertised, the mesh route port). It keeps
// cur when nothing usable is detected, so a node briefly without a
// network never advertises an empty set.
func (n *Node) detectSelf(cur []Endpoint) []Endpoint {
	port := portOfAddrs(directAddrs(cur))
	if port == 0 {
		port = portOfAddrs([]string{n.Listening()})
	}
	if port == 0 {
		return cur
	}
	eps := n.detect(port)
	if len(eps) == 0 {
		return cur
	}
	var nats []string
	for _, e := range cur {
		if e.Kind == EndpointNATS {
			nats = append(nats, e.Addr)
		}
	}
	if meshPort := portOfAddrs(nats); meshPort != 0 {
		eps = WithMeshEndpoints(eps, meshPort)
	}
	return eps
}

func directAddrs(eps []Endpoint) []string {
	var out []string
	for _, e := range eps {
		if e.Kind == EndpointDirect {
			out = append(out, e.Addr)
		}
	}
	return out
}

func portOfAddrs(addrs []string) int {
	p, _ := strconv.Atoi(clusterPort(addrs))
	return p
}

// EndpointAddrsOf lists the addresses of eps.
func EndpointAddrsOf(eps []Endpoint) []string {
	out := make([]string, len(eps))
	for i, e := range eps {
		out[i] = e.Addr
	}
	return out
}

// endpointWatchLoop re-detects this node's endpoints every interval
// until ctx ends, advertising them whenever they change.
func (n *Node) endpointWatchLoop(ctx context.Context, interval time.Duration) {
	if interval < 0 {
		return
	}
	interval = cmpDuration(interval, defaultEndpointWatchInterval)
	for {
		if _, err := n.RefreshEndpoints(ctx, false); err != nil && ctx.Err() == nil {
			slog.Debug("Cluster endpoint refresh failed", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(interval):
		}
	}
}

// legacyPinned reports whether self, never re-advertised (a node that
// joined before endpoint versions existed), carries endpoints that
// detection never produces (a hostname, or a loopback address) and so
// must have been configured with --advertise.
func legacyPinned(self Member) bool {
	if self.EndpointsVersion != 0 {
		return false
	}
	for _, addr := range directAddrs(self.Endpoints) {
		host, _, err := net.SplitHostPort(addr)
		if err != nil {
			continue
		}
		ip, err := netip.ParseAddr(host)
		if err != nil || ip.IsLoopback() {
			return true
		}
	}
	return false
}
