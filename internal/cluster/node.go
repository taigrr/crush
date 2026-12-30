package cluster

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"log"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// DefaultPort is the default TCP port for the cluster listener.
const DefaultPort = 7731

// Node is the cluster runtime of one Crush server: its identity, its
// membership store, and the mTLS listener peers talk to.
type Node struct {
	id      *Identity
	store   *Store
	version string

	certMu   sync.Mutex
	cert     cachedCert
	prevCert cachedCert
	client   *clientChain

	deniedMu sync.Mutex
	denied   map[string]bool
	// joinDecided is closed (under deniedMu) when a join is approved or
	// denied, waking long-polling join requests.
	joinDecided chan struct{}

	seenMu sync.Mutex
	seen   map[string]time.Time

	// epoch identifies this process (start time, unix nanos) on every
	// request it sends; see headerEpoch.
	epoch int64
	// releaseMu serializes recording members' releases. peerEpochs is the
	// newest process epoch heard from each member.
	releaseMu  sync.Mutex
	peerEpochs map[string]int64

	// deviceSeq numbers this node's device endpoint advertisements.
	deviceSeq deviceSeq

	apiMu sync.Mutex
	api   http.Handler

	endpoints endpointCache
	// predialed holds probe connections for the next request to use.
	predialed predialPool
	// endpointsClock numbers this node's endpoint advertisements.
	endpointsClock endpointsVersionClock
	// detectHook, when set (tests only), replaces interface detection.
	detectHook atomic.Pointer[detectFunc]
	// endpointWatchInterval is the pause between endpoint re-detections
	// (negative: never, a seam for tests).
	endpointWatchInterval time.Duration
	// probeHook, when set (tests only), replaces network RTT probes;
	// probeRounds numbers the probe rounds it sees.
	probeHook   atomic.Pointer[probeFunc]
	probeRounds atomic.Uint64
	proxyOnce   sync.Once
	proxyRT     http.RoundTripper

	// peerClient is the shared client for cluster RPCs, rebuilt when the
	// trust generation (cluster and key version) changes.
	peerMu     sync.Mutex
	peerClient *http.Client
	peerGen    string

	srvMu    sync.Mutex
	srv      *http.Server
	listenOn string
	// life is canceled when the listener stops; background work (gossip,
	// broadcast retries) runs under it.
	life     context.Context
	stopLife context.CancelFunc

	// gossipInterval is the pause between membership gossip rounds
	// (negative: no gossip, a seam for tests).
	gossipInterval time.Duration
	// broadcastRetryFor bounds how long failed announcements are retried.
	broadcastRetryFor time.Duration
	// gossipSynced is set once a gossip round reached a peer (or there
	// was no peer to reach).
	gossipSynced atomic.Bool
	// rotateHook, when set (tests only), runs in RotateKey after the new
	// key is distributed and before this node switches to it.
	rotateHook func()
	// rotateStartHook, when set (tests only), runs in RotateKey after the
	// new key version is chosen and before it is distributed.
	rotateStartHook func()
	// rejects remembers peers refused for running another release.
	rejects rejectLog

	// OnUpgrade is invoked when a member asks this node to upgrade. It
	// should install that release (empty means latest) and restart
	// the process.
	OnUpgrade func(version string) error
	// OnJoinRequest is invoked when a new join request is recorded.
	OnJoinRequest func(JoinRequest)
}

// NewNode loads (or creates) the identity and membership in dir.
// version is this build's release version.
func NewNode(dir, version string) (*Node, error) {
	id, err := LoadOrCreateIdentity(dir)
	if err != nil {
		return nil, err
	}
	store, err := OpenStore(dir)
	if err != nil {
		return nil, err
	}
	return &Node{
		id: id, store: store, version: version, denied: map[string]bool{}, seen: map[string]time.Time{},
		epoch: time.Now().UnixNano(), peerEpochs: map[string]int64{},
		gossipInterval: defaultGossipInterval, broadcastRetryFor: defaultBroadcastRetryFor,
	}, nil
}

// Identity returns this node's identity.
func (n *Node) Identity() *Identity { return n.id }

// Store returns the membership store.
func (n *Node) Store() *Store { return n.store }

// Version returns this node's release version.
func (n *Node) Version() string { return n.version }

// currentCert returns this node's certificate for the current cluster
// key, re-minting it after a rotation.
func (n *Node) currentCert() (*tls.Certificate, error) {
	st, err := n.store.Snapshot()
	if err != nil {
		return nil, err
	}
	return n.certFor(&n.cert, st.ClusterID, st.Key)
}

// prevKey returns the previous cluster key, if any.
func (n *Node) prevKey() []byte {
	st, err := n.store.Snapshot()
	if err != nil {
		return nil
	}
	return st.PrevKey
}

// serverCert picks the certificate for a TLS handshake: the one for the
// previous key when the client names that key (see keyServerName), else
// the current one.
func (n *Node) serverCert(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
	st, err := n.store.Snapshot()
	if err != nil {
		return nil, err
	}
	if hello != nil && len(st.PrevKey) > 0 && hello.ServerName == keyServerName(st.PrevKey) {
		return n.certFor(&n.prevCert, st.ClusterID, st.PrevKey)
	}
	return n.certFor(&n.cert, st.ClusterID, st.Key)
}

// cachedCert is a node certificate and the cluster key it was minted for.
type cachedCert struct {
	clusterID string
	key       []byte
	cert      *tls.Certificate
}

// certFor returns slot's certificate, re-minting it when the cluster or
// key changed. Keys are compared by value: two rotations can share a
// key version.
func (n *Node) certFor(slot *cachedCert, clusterID string, key []byte) (*tls.Certificate, error) {
	n.certMu.Lock()
	defer n.certMu.Unlock()
	if slot.cert != nil && slot.clusterID == clusterID && bytes.Equal(slot.key, key) {
		return slot.cert, nil
	}
	c, err := IssueNodeCert(clusterID, key, n.id)
	if err != nil {
		return nil, err
	}
	*slot = cachedCert{clusterID: clusterID, key: bytes.Clone(key), cert: &c}
	return slot.cert, nil
}

func (n *Node) trustedKeys() [][]byte {
	st, err := n.store.Snapshot()
	if err != nil {
		return nil
	}
	return st.trustedKeys()
}

// httpClient returns an mTLS client for talking to members.
// It is shared so keep-alive connections are reused across calls (a new
// TCP and TLS handshake per call is slow over a high-latency tunnel), and
// rebuilt after a key rotation so pooled connections never outlive the
// trust they were verified under.
func (n *Node) httpClient() *http.Client {
	gen := n.trustGeneration()
	n.peerMu.Lock()
	defer n.peerMu.Unlock()
	if n.peerClient != nil && n.peerGen == gen {
		return n.peerClient
	}
	if n.peerClient != nil {
		n.peerClient.CloseIdleConnections()
	}
	_, clientTLS := tlsConfigs(n.currentCert, n.trustedKeys)
	n.peerClient, n.peerGen = newPeerHTTPClient(clientTLS), gen
	n.peerClient.Transport.(*http.Transport).DialTLSContext = n.peerDialTLS(clientTLS)
	return n.peerClient
}

// trustGeneration identifies the cluster key generation peers are
// verified against.
func (n *Node) trustGeneration() string {
	st, err := n.store.Snapshot()
	if err != nil {
		return ""
	}
	return st.ClusterID + ":" + strconv.Itoa(st.KeyVersion) + ":" + keyServerName(st.Key)
}

func newPeerHTTPClient(cfg *tls.Config) *http.Client {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.TLSClientConfig = cfg
	tr.ForceAttemptHTTP2 = true
	return &http.Client{Transport: tr, Timeout: 30 * time.Second}
}

// Listening returns the address the cluster listener is bound to, or ""
// when it is not running.
func (n *Node) Listening() string {
	n.srvMu.Lock()
	defer n.srvMu.Unlock()
	return n.listenOn
}

// Start begins serving cluster RPCs on addr in the background. It is a
// no-op when already listening or when the node is not in a cluster.
func (n *Node) Start(addr string) error {
	if !n.store.InCluster() {
		return nil
	}
	n.srvMu.Lock()
	defer n.srvMu.Unlock()
	if n.srv != nil {
		return nil
	}
	ln, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", addr)
	if err != nil {
		return err
	}
	serverTLS, _ := tlsConfigs(n.currentCert, n.trustedKeys)
	serverTLS.GetCertificate = n.serverCert
	srv := &http.Server{
		Handler:           n.Handler(),
		TLSConfig:         serverTLS,
		ReadHeaderTimeout: 10 * time.Second,
		// Reachability probes (plain TCP connect+close) surface as TLS
		// handshake EOFs; keep them out of the log.
		ErrorLog: log.New(handshakeFilter{}, "", 0),
	}
	n.srv = srv
	n.listenOn = ln.Addr().String()
	n.life, n.stopLife = context.WithCancel(context.Background())
	go n.gossipLoop(n.life, n.gossipInterval)
	go n.endpointWatchLoop(n.life, n.endpointWatchInterval)
	go func() {
		if err := srv.ServeTLS(ln, "", ""); err != nil && !errors.Is(err, http.ErrServerClosed) {
			slog.Error("Cluster listener stopped", "error", err)
		}
	}()
	slog.Info("Cluster listener started", "addr", n.listenOn, "node", n.id.Name)
	return nil
}

// Stop shuts the cluster listener down.
func (n *Node) Stop(ctx context.Context) error {
	n.srvMu.Lock()
	srv := n.srv
	n.srv, n.listenOn = nil, ""
	if n.stopLife != nil {
		n.stopLife()
		n.life, n.stopLife = nil, nil
	}
	n.srvMu.Unlock()
	if srv == nil {
		return nil
	}
	n.notifyJoinDecided()
	return srv.Shutdown(ctx)
}

// LocalEndpoints returns direct endpoints at port for this host's
// advertisable addresses, best first (see OrderAdvertisedAddrs): loopback,
// link-local, and down interfaces are skipped; tunnel and point-to-point
// addresses are kept last.
func LocalEndpoints(port int) []Endpoint {
	ifs, err := systemInterfaces()
	if err != nil {
		return nil
	}
	return localEndpointsFrom(ifs, port)
}

// handshakeFilter forwards http.Server errors to slog, dropping the
// handshake noise caused by endpoint reachability probes.
type handshakeFilter struct{}

func (handshakeFilter) Write(p []byte) (int, error) {
	msg := strings.TrimSpace(string(p))
	if strings.Contains(msg, "TLS handshake error") && strings.HasSuffix(msg, "EOF") {
		return len(p), nil
	}
	slog.Debug("Cluster listener", "msg", msg)
	return len(p), nil
}
