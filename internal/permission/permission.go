package permission

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/google/uuid"
	"github.com/taigrr/crush/internal/csync"
	"github.com/taigrr/crush/internal/pubsub"
)

// hookApprovalKey is the unexported context key used to mark a tool call as
// pre-approved by a PreToolUse hook. The value is the tool call ID so an
// approval can't be reused across calls that happen to share a context.
type hookApprovalKey struct{}

// WithHookApproval returns a context that marks the given tool call ID as
// pre-approved by a hook. When the permission service sees a matching
// request it short-circuits the normal prompt and grants immediately.
func WithHookApproval(ctx context.Context, toolCallID string) context.Context {
	return context.WithValue(ctx, hookApprovalKey{}, toolCallID)
}

// hookApproved reports whether the context carries a hook approval for the
// given tool call ID.
func hookApproved(ctx context.Context, toolCallID string) bool {
	if toolCallID == "" {
		return false
	}
	v, _ := ctx.Value(hookApprovalKey{}).(string)
	return v == toolCallID
}

type CreatePermissionRequest struct {
	SessionID   string `json:"session_id"`
	ToolCallID  string `json:"tool_call_id"`
	ToolName    string `json:"tool_name"`
	Description string `json:"description"`
	Action      string `json:"action"`
	Params      any    `json:"params"`
	Path        string `json:"path"`
}

type PermissionNotification struct {
	SessionID  string `json:"session_id"`
	ToolCallID string `json:"tool_call_id"`
	Granted    bool   `json:"granted"`
	Denied     bool   `json:"denied"`
}

type PermissionRequest struct {
	ID          string `json:"id"`
	SessionID   string `json:"session_id"`
	ToolCallID  string `json:"tool_call_id"`
	ToolName    string `json:"tool_name"`
	Description string `json:"description"`
	Action      string `json:"action"`
	Params      any    `json:"params"`
	Path        string `json:"path"`
}

// SessionPolicy controls how permission requests raised by one session
// are resolved, independently of the workspace-wide skip toggle.
type SessionPolicy string

const (
	// SessionPolicyPrompt is the default: requests are published and wait
	// for a client to answer. Set explicitly on a run (see [WithPolicy])
	// it also overrides the workspace-wide skip toggle, so a run whose
	// caller asked to decide every request is never auto-approved
	// because someone enabled yolo mode in the TUI.
	SessionPolicyPrompt SessionPolicy = "prompt"
	// SessionPolicyAllow approves every request for the session.
	SessionPolicyAllow SessionPolicy = "allow"
	// SessionPolicyDeny denies every request that is not pre-approved by
	// the allowed-tools list or a PreToolUse hook. It wins over the
	// workspace-wide skip toggle so an unattended run can never be
	// escalated by someone enabling yolo mode in the TUI.
	SessionPolicyDeny SessionPolicy = "deny"
)

// policyKey carries a run's permission policy on its context.
type policyKey struct{}

// WithPolicy returns a context whose permission requests follow policy.
// It is set per agent call, so a policy applies to exactly the turn
// (and the sub-agents it starts) that asked for it. An empty policy
// masks any policy inherited from a parent context, restoring the
// session's default behavior.
func WithPolicy(ctx context.Context, policy SessionPolicy) context.Context {
	return context.WithValue(ctx, policyKey{}, policy)
}

// PolicyFromContext returns the policy set by [WithPolicy], or "" when
// none applies.
func PolicyFromContext(ctx context.Context) SessionPolicy {
	p, _ := ctx.Value(policyKey{}).(SessionPolicy)
	return p
}

// EffectivePolicy returns the policy that governs a request from
// sessionID made under ctx. explicit is true when the policy came from
// the run (ctx) rather than the session's stored default.
//
// A session that auto-approves itself (an agentic fetch sub-agent) stays
// auto-approved under a delegated run: the caller already approved the
// tool call that started it. Only an explicit deny overrides that.
func EffectivePolicy(ctx context.Context, svc Service, sessionID string) (policy SessionPolicy, explicit bool) {
	stored := svc.SessionPolicy(sessionID)
	p := PolicyFromContext(ctx)
	switch {
	case p == "":
		return stored, false
	case p == SessionPolicyPrompt && stored == SessionPolicyAllow:
		return stored, false
	default:
		return p, true
	}
}

// ParseSessionPolicy validates s. The empty string maps to
// [SessionPolicyPrompt].
func ParseSessionPolicy(s string) (SessionPolicy, error) {
	switch SessionPolicy(s) {
	case "", SessionPolicyPrompt:
		return SessionPolicyPrompt, nil
	case SessionPolicyAllow, SessionPolicyDeny:
		return SessionPolicy(s), nil
	default:
		return "", fmt.Errorf("invalid session permission policy %q", s)
	}
}

type Service interface {
	pubsub.Subscriber[PermissionRequest]
	// GrantPersistent grants a permission request and remembers the grant
	// for the session. It returns true if this call actually resolved the
	// pending request; false if the request had already been resolved
	// (e.g., by another concurrent caller) or is unknown.
	GrantPersistent(permission PermissionRequest) bool
	// Grant grants a permission request. It returns true if this call
	// actually resolved the pending request; false if the request had
	// already been resolved or is unknown.
	Grant(permission PermissionRequest) bool
	// Deny denies a permission request. It returns true if this call
	// actually resolved the pending request; false if the request had
	// already been resolved or is unknown.
	Deny(permission PermissionRequest) bool
	// CancelAll resolves every still-pending request as denied,
	// publishing a resolution notification for each. Called on workspace
	// teardown so no agent goroutine is left blocked in Request and no
	// client is left showing a zombie prompt for a session that no
	// longer exists.
	CancelAll()
	Request(ctx context.Context, opts CreatePermissionRequest) (bool, error)
	// AutoApproveSession is shorthand for setting [SessionPolicyAllow].
	AutoApproveSession(sessionID string)
	// SetSessionPolicy sets how requests for sessionID are resolved.
	// [SessionPolicyPrompt] clears any override.
	SetSessionPolicy(sessionID string, policy SessionPolicy)
	// SessionPolicy returns the policy for sessionID.
	SessionPolicy(sessionID string) SessionPolicy
	// PendingRequests returns the still-unanswered requests raised by
	// sessionID, or by every session when sessionID is empty.
	PendingRequests(sessionID string) []PermissionRequest
	SetSkipRequests(skip bool)
	SkipRequests() bool
	// SetSysadminMode toggles ephemeral sysadmin mode. When enabled, the
	// bash tool's sysadmin command filter becomes a no-op so commands
	// like curl, ssh, sudo, etc. are allowed.
	SetSysadminMode(enabled bool)
	SysadminMode() bool
	// RepublishPending re-emits the request event for every still-pending
	// request in the given session. A client that just switched to (or
	// re-attached to) a workspace was not subscribed when the request was
	// first published; republishing lets its prompt surface on switch
	// (switch-to-grant) instead of staying invisibly blocked.
	RepublishPending(sessionID string)
	SubscribeNotifications(ctx context.Context) <-chan pubsub.Event[PermissionNotification]
}

// PermissionKey is a composite key for session permission lookups.
type PermissionKey struct {
	SessionID string
	ToolName  string
	Action    string
	Path      string
}

type permissionService struct {
	*pubsub.Broker[PermissionRequest]

	notificationBroker *pubsub.Broker[PermissionNotification]
	workingDir         string
	sessionPermissions *csync.Map[PermissionKey, bool]
	pendingRequests    *csync.Map[string, pendingPermission]
	sessionPolicies    map[string]SessionPolicy
	sessionPoliciesMu  sync.RWMutex
	skip               atomic.Bool
	sysadmin           atomic.Bool
	allowedTools       []string

	// perSessionMu serializes permission requests within a single
	// session WITHOUT blocking other sessions. A workspace runs many
	// sessions concurrently (e.g. swarm-dispatched background turns); a
	// single workspace-wide mutex held across the blocking wait in
	// Request would wedge every other session's prompt behind one
	// in-flight request (head-of-line blocking) — in client/server mode
	// this manifested as a silent stall when a background session hit a
	// prompt. Keyed by session ID.
	//
	// Bound: one entry per distinct session ID for the lifetime of the
	// process. It is never pruned — there is no session-teardown hook on
	// this service, and deleting a mutex on request resolution would
	// race a concurrent Request about to lock it. This matches the
	// existing per-session maps here (sessionPermissions,
	// sessionPolicies), is bounded by the total number of sessions,
	// and each entry is a tiny channel, so the footprint is
	// negligible.
	perSessionMu *csync.Map[string, chan struct{}]
	// perSessionMuCreate serializes creation of per-session mutexes so
	// two concurrent Request calls for the same session cannot create
	// (and then lock) two different mutex instances — which would defeat
	// the serialization. It guards only the tiny create-if-absent step,
	// never held across a request wait.
	perSessionMuCreate sync.Mutex

	// beforeWait, if set, runs just before Request blocks on its select.
	// Test seam only.
	beforeWait func(req PermissionRequest)
}

// pendingPermission is the in-flight state for a published request.
// The full request is stored (not just the channel) so a resolution
// notification is always built from the trusted, server-minted request
// and CancelAll can publish a correct notification for each pending
// entry at teardown.
type pendingPermission struct {
	req    PermissionRequest
	respCh chan bool
}

// sessionLock returns the 1-slot semaphore guarding requests for a
// session; a channel rather than a sync.Mutex so acquisition can be
// abandoned when the turn's ctx is cancelled (PERM-3). It is created on first use; creation is serialized by
// perSessionMuCreate so every caller for a session observes the same
// instance.
func (s *permissionService) sessionLock(sessionID string) chan struct{} {
	s.perSessionMuCreate.Lock()
	defer s.perSessionMuCreate.Unlock()
	if mu, ok := s.perSessionMu.Get(sessionID); ok {
		return mu
	}
	mu := make(chan struct{}, 1)
	s.perSessionMu.Set(sessionID, mu)
	return mu
}

// resolve atomically removes the pending request entry for the given
// permission and, if it was still pending, publishes exactly one
// PermissionNotification and forwards the outcome to the waiter on
// respCh. It returns true if this call resolved the request, false if
// it had already been resolved (e.g., by another concurrent caller) or
// the request ID is unknown.
//
// If onResolve is non-nil it runs after the pending entry has been
// taken but before the notification is published or the waiter is
// unblocked. This lets GrantPersistent record the session permission
// only when it actually wins the race, so a losing GrantPersistent
// that lost to a Deny does not leak an auto-approve entry.
//
// All three public resolution methods (Grant, GrantPersistent, Deny)
// route through this helper so multi-subscriber UIs can race safely:
// the first caller wins, the rest become no-ops.
func (s *permissionService) resolve(permission PermissionRequest, granted, denied bool, onResolve func(stored PermissionRequest)) bool {
	p, ok := s.pendingRequests.Take(permission.ID)
	if !ok {
		return false
	}

	if onResolve != nil {
		onResolve(p.req)
	}

	// Build the notification from the STORED request so routing
	// (SessionID/ToolCallID) is always the trusted server-minted value,
	// not caller-supplied fields.
	s.notificationBroker.Publish(pubsub.CreatedEvent, PermissionNotification{
		SessionID:  p.req.SessionID,
		ToolCallID: p.req.ToolCallID,
		Granted:    granted,
		Denied:     denied,
	})

	// respCh is buffered (cap 1) and only ever has at most one sender
	// per request because Take removes the entry under the map lock,
	// so this send never blocks.
	p.respCh <- granted
	return true
}

// CancelAll resolves every still-pending request as denied. Each entry
// is resolved through the same atomic Take path as Grant/Deny, so a
// concurrent real resolution races safely (first wins). Used on
// workspace teardown to unblock waiting agent goroutines and clear
// zombie prompts.
func (s *permissionService) CancelAll() {
	for id := range s.pendingRequests.Seq2() {
		s.resolve(PermissionRequest{ID: id}, false, true, nil)
	}
}

// RepublishPending re-emits the request event for every still-pending
// request in the given session so a newly-subscribed client surfaces it.
func (s *permissionService) RepublishPending(sessionID string) {
	for _, p := range s.pendingRequests.Seq2() {
		if p.req.SessionID == sessionID {
			s.Publish(pubsub.CreatedEvent, p.req)
		}
	}
}

func (s *permissionService) GrantPersistent(permission PermissionRequest) bool {
	// Record the persistent grant only if this call wins the
	// pending-request race. Otherwise a losing GrantPersistent that
	// lost to a Deny would still leave an auto-approve entry behind,
	// silently flipping later denied calls to allowed.
	// The key is built from the stored, server-minted request so a client
	// cannot widen the grant by supplying different routing fields.
	return s.resolve(permission, true, false, func(stored PermissionRequest) {
		s.sessionPermissions.Set(PermissionKey{
			SessionID: stored.SessionID,
			ToolName:  stored.ToolName,
			Action:    stored.Action,
			Path:      stored.Path,
		}, true)
	})
}

func (s *permissionService) Grant(permission PermissionRequest) bool {
	return s.resolve(permission, true, false, nil)
}

func (s *permissionService) Deny(permission PermissionRequest) bool {
	return s.resolve(permission, false, true, nil)
}

func (s *permissionService) Request(ctx context.Context, opts CreatePermissionRequest) (bool, error) {
	policy, explicit := EffectivePolicy(ctx, s, opts.SessionID)
	skipIgnored := policy == SessionPolicyDeny || (explicit && policy == SessionPolicyPrompt)
	if s.skip.Load() && !skipIgnored {
		return true, nil
	}

	// Check if the tool/action combination is in the allowlist
	commandKey := opts.ToolName + ":" + opts.Action
	if slices.Contains(s.allowedTools, commandKey) || slices.Contains(s.allowedTools, opts.ToolName) {
		return true, nil
	}

	// A PreToolUse hook that returned decision=allow stamps the context
	// with the tool call ID. Treat that as a pre-approval and skip the
	// prompt entirely. We still publish a granted notification so the UI
	// and audit subscribers see the outcome.
	if hookApproved(ctx, opts.ToolCallID) {
		s.notificationBroker.Publish(pubsub.CreatedEvent, PermissionNotification{
			SessionID:  opts.SessionID,
			ToolCallID: opts.ToolCallID,
			Granted:    true,
		})
		return true, nil
	}

	if policy == SessionPolicyDeny {
		s.notificationBroker.Publish(pubsub.CreatedEvent, PermissionNotification{
			SessionID:  opts.SessionID,
			ToolCallID: opts.ToolCallID,
			Denied:     true,
		})
		return false, nil
	}

	// Serialize requests within this session only. Different sessions
	// proceed concurrently so a background session's prompt never blocks
	// behind another session's in-flight request.
	mu := s.sessionLock(opts.SessionID)
	select {
	case mu <- struct{}{}:
	case <-ctx.Done():
		return false, ctx.Err()
	}
	defer func() { <-mu }()

	// tell the UI that a permission was requested
	s.notificationBroker.Publish(pubsub.CreatedEvent, PermissionNotification{
		SessionID:  opts.SessionID,
		ToolCallID: opts.ToolCallID,
	})

	if policy == SessionPolicyAllow {
		s.notificationBroker.Publish(pubsub.CreatedEvent, PermissionNotification{
			SessionID:  opts.SessionID,
			ToolCallID: opts.ToolCallID,
			Granted:    true,
		})
		return true, nil
	}

	fileInfo, err := os.Stat(opts.Path)
	dir := opts.Path
	if err == nil {
		if fileInfo.IsDir() {
			dir = opts.Path
		} else {
			dir = filepath.Dir(opts.Path)
		}
	}

	if dir == "." {
		dir = s.workingDir
	}
	permission := PermissionRequest{
		ID:          uuid.New().String(),
		Path:        dir,
		SessionID:   opts.SessionID,
		ToolCallID:  opts.ToolCallID,
		ToolName:    opts.ToolName,
		Description: opts.Description,
		Action:      opts.Action,
		Params:      opts.Params,
	}

	if _, ok := s.sessionPermissions.Get(PermissionKey{
		SessionID: permission.SessionID,
		ToolName:  permission.ToolName,
		Action:    permission.Action,
		Path:      permission.Path,
	}); ok {
		s.notificationBroker.Publish(pubsub.CreatedEvent, PermissionNotification{
			SessionID:  opts.SessionID,
			ToolCallID: opts.ToolCallID,
			Granted:    true,
		})
		return true, nil
	}

	respCh := make(chan bool, 1)
	s.pendingRequests.Set(permission.ID, pendingPermission{req: permission, respCh: respCh})
	defer s.pendingRequests.Del(permission.ID)

	// Publish the request
	s.Publish(pubsub.CreatedEvent, permission)

	if s.beforeWait != nil {
		s.beforeWait(permission)
	}

	select {
	case <-ctx.Done():
		// The run was cancelled (or otherwise torn down) while the
		// prompt was still pending. Resolve the request as denied so
		// any open permission dialog on clients viewing this session
		// is dismissed; without this the dialog would hang open until
		// manually closed, making the cancel appear to do nothing.
		// resolve is a no-op if a concurrent Grant/Deny already won.
		if !s.resolve(permission, false, true, nil) {
			// A concurrent Grant/Deny won the race and already told
			// clients the outcome; honour it so the tool result
			// matches what was announced.
			return <-respCh, nil
		}
		return false, ctx.Err()
	case granted := <-respCh:
		return granted, nil
	}
}

func (s *permissionService) AutoApproveSession(sessionID string) {
	s.SetSessionPolicy(sessionID, SessionPolicyAllow)
}

func (s *permissionService) SetSessionPolicy(sessionID string, policy SessionPolicy) {
	s.sessionPoliciesMu.Lock()
	defer s.sessionPoliciesMu.Unlock()
	if policy == SessionPolicyPrompt || policy == "" {
		delete(s.sessionPolicies, sessionID)
		return
	}
	s.sessionPolicies[sessionID] = policy
}

func (s *permissionService) SessionPolicy(sessionID string) SessionPolicy {
	s.sessionPoliciesMu.RLock()
	defer s.sessionPoliciesMu.RUnlock()
	if policy, ok := s.sessionPolicies[sessionID]; ok {
		return policy
	}
	return SessionPolicyPrompt
}

func (s *permissionService) PendingRequests(sessionID string) []PermissionRequest {
	var out []PermissionRequest
	for _, p := range s.pendingRequests.Seq2() {
		if sessionID == "" || p.req.SessionID == sessionID {
			out = append(out, p.req)
		}
	}
	slices.SortFunc(out, func(a, b PermissionRequest) int {
		return strings.Compare(a.ID, b.ID)
	})
	return out
}

func (s *permissionService) SubscribeNotifications(ctx context.Context) <-chan pubsub.Event[PermissionNotification] {
	return s.notificationBroker.Subscribe(ctx)
}

func (s *permissionService) SetSkipRequests(skip bool) {
	s.skip.Store(skip)
}

func (s *permissionService) SkipRequests() bool {
	return s.skip.Load()
}

func (s *permissionService) SetSysadminMode(enabled bool) {
	s.sysadmin.Store(enabled)
}

func (s *permissionService) SysadminMode() bool {
	return s.sysadmin.Load()
}

func NewPermissionService(workingDir string, skip bool, allowedTools []string) Service {
	svc := &permissionService{
		Broker:             pubsub.NewBroker[PermissionRequest](),
		notificationBroker: pubsub.NewBroker[PermissionNotification](),
		workingDir:         workingDir,
		sessionPermissions: csync.NewMap[PermissionKey, bool](),
		sessionPolicies:    make(map[string]SessionPolicy),
		allowedTools:       allowedTools,
		pendingRequests:    csync.NewMap[string, pendingPermission](),
		perSessionMu:       csync.NewMap[string, chan struct{}](),
	}
	svc.skip.Store(skip)
	return svc
}
