package cluster

import (
	"bytes"
	"cmp"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

// statusError is a non-2xx response from a peer.
type statusError struct {
	Status int
	Msg    string
}

func (e *statusError) Error() string {
	if e.Msg != "" {
		return e.Msg
	}
	return fmt.Sprintf("peer returned HTTP %d", e.Status)
}

// call performs one cluster RPC against addr and decodes a JSON
// response into out (when non-nil). The returned status is the HTTP
// status code of a successful (2xx) response.
func (n *Node) call(ctx context.Context, hc *http.Client, addr, method, path string, in, out any) (int, error) {
	return n.doCall(ctx, hc, addr, "", method, path, in, out)
}

func (n *Node) doCall(ctx context.Context, hc *http.Client, addr, wantID, method, path string, in, out any) (int, error) {
	var mismatch atomic.Pointer[wrongPeerError]
	if wantID != "" {
		ctx = context.WithValue(ctx, wantPeerKey{}, wantID)
		// A pooled connection skips the dialer's check: verify it as it
		// is handed out, before the request is written, and close it on
		// a mismatch so nothing reaches the wrong node.
		ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{GotConn: func(info httptrace.GotConnInfo) {
			tc, ok := info.Conn.(*tls.Conn)
			if !ok {
				return
			}
			state := tc.ConnectionState()
			var wp *wrongPeerError
			if err := n.checkPeer(&state, addr, wantID); errors.As(err, &wp) {
				mismatch.Store(wp)
				_ = info.Conn.Close()
			}
		}})
	}
	var body io.Reader
	if in != nil {
		data, err := json.Marshal(in)
		if err != nil {
			return 0, err
		}
		body = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, "https://"+addr+path, body)
	if err != nil {
		return 0, err
	}
	req.Header.Set(headerVersion, n.version)
	req.Header.Set(headerEpoch, strconv.FormatInt(n.epoch, 10))
	req.Header.Set(headerProtocol, strconv.Itoa(ProtocolVersion))
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	rsp, err := hc.Do(req)
	if wp := mismatch.Load(); wp != nil {
		if rsp != nil {
			_ = rsp.Body.Close()
		}
		return 0, &dialError{err: wp}
	}
	if err != nil {
		return 0, err
	}
	defer rsp.Body.Close()
	if wantID != "" {
		if err := n.checkPeer(rsp.TLS, addr, wantID); err != nil {
			return 0, err
		}
	}
	buf := respBufPool.Get().(*bytes.Buffer)
	defer putRespBuf(buf)
	if _, err := buf.ReadFrom(io.LimitReader(rsp.Body, 8<<20)); err != nil {
		return 0, err
	}
	data := buf.Bytes()
	if rsp.StatusCode < 200 || rsp.StatusCode > 299 {
		var eb errorBody
		_ = json.Unmarshal(data, &eb)
		if rsp.StatusCode == http.StatusForbidden && out != nil {
			// Denied joins carry a structured body.
			_ = json.Unmarshal(data, out)
		}
		msg := eb.Error
		if msg == "" {
			msg = eb.Message
		}
		return rsp.StatusCode, &statusError{Status: rsp.StatusCode, Msg: msg}
	}
	if out != nil && len(data) > 0 {
		if err := json.Unmarshal(data, out); err != nil {
			return rsp.StatusCode, fmt.Errorf("decode peer response: %w", err)
		}
	}
	return rsp.StatusCode, nil
}

// respBufPool recycles peer response buffers; decoded values never alias
// them because json.Unmarshal copies what it keeps.
var respBufPool = sync.Pool{New: func() any { return new(bytes.Buffer) }}

func putRespBuf(buf *bytes.Buffer) {
	if buf.Cap() > 1<<20 {
		return
	}
	buf.Reset()
	respBufPool.Put(buf)
}

// peerCallTimeout bounds an attempt of a member call while another
// candidate remains to be tried, so a stalled endpoint cannot use up the
// caller's whole budget. The last attempt runs under the caller's own
// deadline.
const peerCallTimeout = 8 * time.Second

// callMember calls m at the endpoint the parallel, identity-checked probe
// picks (see [Node.probeEndpoints]), cached across calls. The answering
// node's identity is verified during the TLS handshake, before any
// request is sent, so a stale address now held by another node never
// sees the request. A failure to connect (including an answer from the
// wrong node) evicts that endpoint and the call is retried once on the
// remaining candidates; a request that may have reached the member is
// never re-sent. Attempts that can be followed by another get their own
// timeout.
func (n *Node) callMember(ctx context.Context, m Member, method, path string, in, out any) error {
	_, err := n.callMemberAt(ctx, m, method, path, in, out)
	return err
}

// callMemberWith is [Node.callMember] over the given client. The probe
// and endpoint cache dial with this node's current certificate, which a
// member that missed a key rotation rejects; a caller-supplied client
// (e.g. one presenting a previous-key certificate) therefore tries each
// candidate directly, still verifying the answering node's identity.
func (n *Node) callMemberWith(ctx context.Context, hc *http.Client, m Member, method, path string, in, out any) error {
	candidates := memberDialCandidates(m)
	if len(candidates) == 0 {
		return fmt.Errorf("member %s has no known endpoints", m.Name)
	}
	var errs []error
	for i, c := range candidates {
		actx, cancel := ctx, context.CancelFunc(func() {})
		if i < len(candidates)-1 {
			actx, cancel = context.WithTimeout(ctx, peerCallTimeout)
		}
		_, err := n.callAs(actx, hc, c.addr, m.NodeID, method, path, in, out)
		cancel()
		if err == nil {
			return nil
		}
		if IsPeerStatus(err) {
			return fmt.Errorf("%s: %w", m.Name, err)
		}
		errs = append(errs, fmt.Errorf("%s: %w", c.addr, err))
		if ctx.Err() != nil || !notSent(err) {
			break
		}
	}
	return fmt.Errorf("member %s unreachable: %w", m.Name, errors.Join(errs...))
}

// callMemberAt is callMember that also returns the endpoint used for
// the last attempt.
func (n *Node) callMemberAt(ctx context.Context, m Member, method, path string, in, out any) (string, error) {
	return n.callMemberAtWith(ctx, n.httpClient(), m, method, path, in, out)
}

// callMemberAtWith is [Node.callMemberAt] over the given client.
func (n *Node) callMemberAtWith(ctx context.Context, hc *http.Client, m Member, method, path string, in, out any) (string, error) {
	candidates := memberDialCandidates(m)
	if len(candidates) == 0 {
		return "", fmt.Errorf("member %s has no known endpoints", m.Name)
	}
	var (
		errs []error
		addr string
	)
	for attempt := 0; attempt < 2 && len(candidates) > 0; attempt++ {
		var err error
		addr, err = n.resolveCandidates(ctx, m, candidates)
		if err != nil {
			if len(errs) == 0 {
				return "", err
			}
			errs = append(errs, err)
			break
		}
		actx, cancel := ctx, context.CancelFunc(func() {})
		if attempt == 0 && len(candidates) > 1 {
			actx, cancel = context.WithTimeout(ctx, peerCallTimeout)
		}
		_, err = n.callAs(actx, hc, addr, m.NodeID, method, path, in, out)
		cancel()
		if err == nil {
			return addr, nil
		}
		if IsPeerStatus(err) {
			// The right node answered; other endpoints reach it too.
			return addr, fmt.Errorf("%s: %w", m.Name, err)
		}
		n.endpoints.forget(m.NodeID)
		errs = append(errs, fmt.Errorf("%s: %w", addr, err))
		if ctx.Err() != nil || !notSent(err) {
			break
		}
		candidates = slices.DeleteFunc(slices.Clone(candidates), func(c dialCandidate) bool { return c.addr == addr })
	}
	return addr, fmt.Errorf("member %s unreachable: %w", m.Name, errors.Join(errs...))
}

// resolveCandidates returns the cached endpoint for m when it is one of
// candidates, otherwise probes them all in parallel.
func (n *Node) resolveCandidates(ctx context.Context, m Member, candidates []dialCandidate) (string, error) {
	if cached, ok := n.endpoints.get(m.NodeID); ok &&
		slices.ContainsFunc(candidates, func(c dialCandidate) bool { return c.addr == cached.addr }) {
		_ = n.maybeReprobe(m, cached, candidates)
		return cached.addr, nil
	}
	pctx, cancel := context.WithTimeout(ctx, peerDialTimeout)
	defer cancel()
	return n.probeEndpointsWithin(pctx, m, candidates, 0)
}

// callAs is [Node.call] that also verifies the node answering at addr is
// wantID: an address that once reached a member may now reach another
// member, or this node itself.
func (n *Node) callAs(ctx context.Context, hc *http.Client, addr, wantID, method, path string, in, out any) (int, error) {
	return n.doCall(ctx, hc, addr, wantID, method, path, in, out)
}

// otherMembers returns every member except this node.
func (n *Node) otherMembers() []Member {
	st, err := n.store.Snapshot()
	if err != nil {
		return nil
	}
	var out []Member
	for _, m := range st.Members {
		if m.NodeID != n.id.ID {
			out = append(out, m)
		}
	}
	return out
}

// IsPeerStatus reports whether err is a well-formed non-2xx response
// from a peer, as opposed to a transport or decoding failure.
func IsPeerStatus(err error) bool {
	var se *statusError
	return errors.As(err, &se)
}

// PeerStatusCode returns the HTTP status of a peer's non-2xx response,
// or 0 when err is not one.
func PeerStatusCode(err error) int {
	var se *statusError
	if errors.As(err, &se) {
		return se.Status
	}
	return 0
}

// wrongPeerError is an endpoint that answered as another node.
type wrongPeerError struct {
	Addr string
	Got  PeerInfo
}

func (e *wrongPeerError) Error() string {
	return fmt.Sprintf("%s: %v (%s)", e.Addr, errWrongPeer, e.Got.Name)
}

func (e *wrongPeerError) Unwrap() error { return errWrongPeer }

// checkPeer verifies that the TLS peer of a response is wantID.
func (n *Node) checkPeer(state *tls.ConnectionState, addr, wantID string) error {
	peer, err := peerFromState(state, n.trustedKeys())
	if err != nil {
		return err
	}
	if peer.NodeID != wantID {
		return &wrongPeerError{Addr: addr, Got: peer}
	}
	return nil
}

// WrongPeerName returns the name of the node that answered in place of
// the intended member, or "" when err is not an identity mismatch.
func WrongPeerName(err error) string {
	var wp *wrongPeerError
	if errors.As(err, &wp) {
		return cmp.Or(wp.Got.Name, wp.Got.NodeID)
	}
	return ""
}

// wantPeerKey carries the node ID a request must reach; the peer
// transport's TLS dialer checks it before any request bytes are sent.
type wantPeerKey struct{}

// dialError is a failure to establish a connection: nothing was sent, so
// retrying elsewhere cannot run the request twice.
type dialError struct{ err error }

func (e *dialError) Error() string { return e.err.Error() }
func (e *dialError) Unwrap() error { return e.err }

// notSent reports whether err shows the request never left this node.
func notSent(err error) bool {
	var de *dialError
	return errors.As(err, &de)
}

// peerDialTLS returns a DialTLSContext for cfg that verifies the peer is
// the node the request's context names (when it names one).
func (n *Node) peerDialTLS(cfg *tls.Config) func(ctx context.Context, network, addr string) (net.Conn, error) {
	cfg = cfg.Clone()
	if len(cfg.NextProtos) == 0 {
		cfg.NextProtos = peerNextProtos
	}
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		var conn net.Conn
		if pre := n.predialed.take(addr); pre != nil {
			conn = pre
		} else {
			td := tls.Dialer{NetDialer: &net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}, Config: cfg}
			var err error
			if conn, err = td.DialContext(ctx, network, addr); err != nil {
				return nil, &dialError{err: err}
			}
		}
		if want, _ := ctx.Value(wantPeerKey{}).(string); want != "" {
			state := conn.(*tls.Conn).ConnectionState()
			if err := n.checkPeer(&state, addr, want); err != nil {
				_ = conn.Close()
				return nil, &dialError{err: err}
			}
		}
		return conn, nil
	}
}
