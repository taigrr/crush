---- MODULE WorkspaceStateCache ----
(***************************************************************************)
(* As-is model of one key of the client's render-path state cache.        *)
(*                                                                         *)
(* Action -> Go code (paths relative to internal/):                        *)
(*  Get         workspace/state_cache.go:41-64 (serve cached value; start  *)
(*              a background refresh when stale and none in flight)        *)
(*  Fetch       workspace/state_cache.go:66-67 fetch() reads the server    *)
(*  Apply       workspace/state_cache.go:68-84 store result, clear stale,  *)
(*              refreshing=false                                           *)
(*  ServerChange+Invalidate  an SSE event for a server-side change:        *)
(*              workspace/client_workspace.go:1672-1675 consumeEvents      *)
(*              calls cache.invalidate() (state_cache.go:101-107)          *)
(*  LocalSet    a local write: server updated, then setCachedState         *)
(*              (state_cache.go:92-99, client_workspace.go setters such    *)
(*              as PermissionSetSkipRequests)                              *)
(*  TTL         stateTTL expiry (state_cache.go:18), nondeterministic      *)
(*                                                                         *)
(* entry counts both set() replacements and invalidate() gen bumps.      *)
(* Abstracted: key scoping, notify/StateRefreshedMsg, first blocking       *)
(* fetch (entry starts populated), clear(). Server value is a counter.     *)
(***************************************************************************)
EXTENDS Naturals

CONSTANTS MaxVer, AllowSet, AllowEvent

VARIABLES
  server,     \* server's current version
  val,        \* cached value (version it reflects)
  stale,
  ttlExpired,
  refreshing,
  rpc,        \* refresh goroutine: "idle" | "started" | "fetched"
  got,        \* value fetched
  entry,      \* entry generation (set() replaces the *stateEntry)
  rEntry      \* generation the refresh will write to (looked up at Apply)

vars == <<server, val, stale, ttlExpired, refreshing, rpc, got, entry, rEntry>>

Init == server = 0 /\ val = 0 /\ stale = FALSE /\ ttlExpired = FALSE
        /\ refreshing = FALSE /\ rpc = "idle" /\ got = 0 /\ entry = 0
        /\ rEntry = 0

Get ==
  /\ (stale \/ ttlExpired) /\ ~refreshing /\ rpc = "idle"
  /\ refreshing' = TRUE /\ rpc' = "started" /\ rEntry' = entry
  /\ UNCHANGED <<server, val, stale, ttlExpired, got, entry>>

Fetch ==
  /\ rpc = "started" /\ got' = server /\ rpc' = "fetched"
  /\ UNCHANGED <<server, val, stale, ttlExpired, refreshing, entry, rEntry>>

\* Fixed (WS-3): refresh applies only if the entry it started on is still
\* there and no invalidate() bumped its gen since; otherwise it leaves the
\* entry as is (stale stays set, set()'s newer value stays).
Apply ==
  /\ rpc = "fetched"
  /\ IF rEntry = entry
       THEN val' = got /\ stale' = FALSE /\ ttlExpired' = FALSE
       ELSE UNCHANGED <<val, stale, ttlExpired>>
  /\ refreshing' = FALSE /\ rpc' = "idle"
  /\ UNCHANGED <<server, got, entry, rEntry>>

ServerChange ==
  /\ AllowEvent /\ server < MaxVer /\ server' = server + 1 /\ stale' = TRUE
  /\ entry' = entry + 1  \* invalidate() bumps gen
  /\ UNCHANGED <<val, ttlExpired, refreshing, rpc, got, rEntry>>

LocalSet ==
  /\ AllowSet /\ server < MaxVer
  /\ server' = server + 1 /\ val' = server + 1
  /\ stale' = FALSE /\ ttlExpired' = FALSE
  \* new *stateEntry: refreshing=false, so another refresh can start too.
  /\ refreshing' = FALSE /\ entry' = entry + 1
  /\ UNCHANGED <<rpc, got, rEntry>>

TTL ==
  /\ ~ttlExpired /\ ttlExpired' = TRUE
  /\ UNCHANGED <<server, val, stale, refreshing, rpc, got, entry, rEntry>>

Next == Get \/ Fetch \/ Apply \/ ServerChange \/ LocalSet \/ TTL

Spec == Init /\ [][Next]_vars

\* "Events mark everything stale immediately" (state_cache.go:16-17): a
\* value older than the server is never served as fresh until the TTL.
NoFreshStaleValue == (val # server) => (stale \/ ttlExpired \/ rpc # "idle")
====
