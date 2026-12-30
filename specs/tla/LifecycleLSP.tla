---- MODULE LifecycleLSP ----
\* Covers: lsp/client.go lsp/manager.go
(***************************************************************************)
(* LSP client lifecycle for ONE server name, with LSP-1/LSP-2 fixes.     *)
(*                                                                         *)
(* Action -> Go code (internal/lsp):                                       *)
(*   Check2(p)     manager.go:193-199  second "already running?" check    *)
(*   NewClient(p)  manager.go:201-211  New(): state Stopped (client.go:87)*)
(*                 and a live powernap process/transport                  *)
(*   Check3(p)     manager.go:214-221  third check, Close own on conflict *)
(*   SetMap(p)     manager.go:222      s.clients.Set(name, client)        *)
(*   MarkStart(p)  manager.go:233      serverState.Store(StateStarting)   *)
(*   InitOk/Fail   manager.go:238-243  Initialize; on error Close +       *)
(*                 s.clients.Del(name) (unconditional delete by name)     *)
(*   Ready(p)      manager.go:245-250  WaitForServerReady -> Ready/Error  *)
(*   RClose..RDone client.go:220-273  Client.Restart (lsp_restart.go:53): *)
(*                 Close, Store Stopped, createPowernapClient, Starting,  *)
(*                 Initialize, Ready/Error.  Same *Client stays in map.   *)
(*                                                                         *)
(* Abstracted: first check (161-168; subsumed by Check2), auto-LSP /      *)
(* unavailable / handles() filters (assumed to pass), callbacks, file     *)
(* reopen, diagnostics, timeouts (modelled as nondeterministic failure),  *)
(* KillAll/StopAll.  StateWarn/StateDisabled folded into Ready.           *)
(* "alive" = the client owns a running server process.                    *)
(***************************************************************************)
EXTENDS Naturals, FiniteSets

CONSTANTS Procs, MaxClients

Clients == 1..MaxClients
NoClient == 0
Accepted == {"Ready", "Starting"}  \* manager.go:163,195,216

VARIABLES mapc, cstate, alive, next, pc, mine, rpc, rc, gen, pgen, retired

\* gen/pgen model Client.generation (fixed LSP-2): RStart bumps it, a
\* startup only publishes its outcome if its captured generation is current.
vars == <<mapc, cstate, alive, next, pc, mine, rpc, rc, gen, pgen, retired>>

TypeOK ==
  /\ mapc \in Clients \cup {NoClient}
  /\ cstate \in [Clients -> {"None", "Stopped", "Starting", "Ready", "Error"}]
  /\ alive \in [Clients -> BOOLEAN]
  /\ pc \in [Procs -> {"check2", "new", "check3", "set", "mark", "init", "ready", "done"}]

Init ==
  /\ mapc = NoClient
  /\ cstate = [c \in Clients |-> "None"]
  /\ alive = [c \in Clients |-> FALSE]
  /\ next = 1
  /\ pc = [p \in Procs |-> "check2"]
  /\ mine = [p \in Procs |-> NoClient]
  /\ rpc = "idle"
  /\ rc = NoClient
  /\ gen = [c \in Clients |-> 0]
  /\ pgen = [p \in Procs |-> 0]
  /\ retired = [c \in Clients |-> FALSE]

InMapAccepted == mapc # NoClient /\ cstate[mapc] \in Accepted

Check2(p) == pc[p] = "check2"
  /\ pc' = [pc EXCEPT ![p] = IF InMapAccepted THEN "done" ELSE "new"]
  /\ UNCHANGED <<retired, gen, pgen, mapc, cstate, alive, next, mine, rpc, rc>>

NewClient(p) == pc[p] = "new" /\ next <= MaxClients
  /\ cstate' = [cstate EXCEPT ![next] = "Stopped"]
  /\ alive' = [alive EXCEPT ![next] = TRUE]
  /\ mine' = [mine EXCEPT ![p] = next]
  /\ next' = next + 1
  /\ pc' = [pc EXCEPT ![p] = "check3"]
  /\ UNCHANGED <<retired, gen, pgen, mapc, rpc, rc>>

\* Fixed (LSP-1): the check, StateStarting, and the map store happen in one
\* csync.Map.Update (manager.go launch), so Check3/SetMap/MarkStart are atomic.
Check3Lose(p) == pc[p] = "check3" /\ InMapAccepted
  /\ alive' = [alive EXCEPT ![mine[p]] = FALSE]
  /\ pc' = [pc EXCEPT ![p] = "done"]
  /\ UNCHANGED <<retired, gen, pgen, mapc, cstate, next, mine, rpc, rc>>

\* Fixed (LSP-2): a replaced (non-accepted) client is retired and stopped.
Check3Win(p) == pc[p] = "check3" /\ ~InMapAccepted
  /\ mapc' = mine[p]
  /\ cstate' = [cstate EXCEPT ![mine[p]] = "Starting"]
  /\ pc' = [pc EXCEPT ![p] = "init"]
  /\ pgen' = [pgen EXCEPT ![p] = gen[mine[p]]]
  /\ retired' = (IF mapc # NoClient THEN [retired EXCEPT ![mapc] = TRUE] ELSE retired)
  /\ alive' = (IF mapc # NoClient THEN [alive EXCEPT ![mapc] = FALSE] ELSE alive)
  /\ gen' = (IF mapc # NoClient THEN [gen EXCEPT ![mapc] = @ + 1] ELSE gen)
  /\ UNCHANGED <<next, mine, rpc, rc>>

Check3(p) == Check3Lose(p) \/ Check3Win(p)

InitOk(p) == pc[p] = "init"
  /\ pc' = [pc EXCEPT ![p] = "ready"]
  /\ UNCHANGED <<retired, gen, pgen, mapc, cstate, alive, next, mine, rpc, rc>>

Current(p) == pgen[p] = gen[mine[p]]

InitFail(p) == pc[p] = "init"
  /\ alive' = (IF Current(p) THEN [alive EXCEPT ![mine[p]] = FALSE] ELSE alive)
  /\ mapc' = (IF Current(p) /\ mapc = mine[p] THEN NoClient ELSE mapc)
  /\ pc' = [pc EXCEPT ![p] = "done"]
  /\ UNCHANGED <<retired, gen, pgen, cstate, next, mine, rpc, rc>>

Ready(p) == pc[p] = "ready"
  /\ \E st \in {"Ready", "Error"} :
       cstate' = (IF Current(p) THEN [cstate EXCEPT ![mine[p]] = st] ELSE cstate)
  /\ pc' = [pc EXCEPT ![p] = "done"]
  /\ UNCHANGED <<retired, gen, pgen, mapc, alive, next, mine, rpc, rc>>

\* lsp_restart tool: one restart of whatever client is in the map.
RStart == rpc = "idle" /\ mapc # NoClient
  /\ rc' = mapc /\ rpc' = "close"
  /\ gen' = [gen EXCEPT ![mapc] = @ + 1]
  /\ UNCHANGED <<retired, pgen, mapc, cstate, alive, next, pc, mine>>
RClose == rpc = "close"
  /\ alive' = [alive EXCEPT ![rc] = FALSE]
  /\ cstate' = [cstate EXCEPT ![rc] = "Starting"]
  /\ rpc' = "create"
  /\ UNCHANGED <<retired, gen, pgen, mapc, next, pc, mine, rc>>
\* Restart bails out (and closes again) if the client was retired.
RCreate == rpc = "create"
  /\ alive' = [alive EXCEPT ![rc] = ~retired[rc]]
  /\ rpc' = (IF retired[rc] THEN "done" ELSE "init")
  /\ UNCHANGED <<retired, gen, pgen, mapc, cstate, next, pc, mine, rc>>
RInit == rpc = "init"
  /\ \E s \in {"Ready", "Error"} : cstate' = [cstate EXCEPT ![rc] = s]
  /\ rpc' = "done"
  /\ UNCHANGED <<retired, gen, pgen, mapc, alive, next, pc, mine, rc>>

Next ==
  \/ \E p \in Procs : Check2(p) \/ NewClient(p) \/ Check3(p)
        \/ InitOk(p) \/ InitFail(p) \/ Ready(p)
  \/ RStart \/ RClose \/ RCreate \/ RInit
  \/ ((\A p \in Procs : pc[p] = "done") /\ rpc \in {"idle", "done"} /\ UNCHANGED vars)

Spec == Init /\ [][Next]_vars

(* Claimed: "If another goroutine raced us, prefer the already-stored      *)
(* client" (manager.go:212) => at most one live client per server name.  *)
(* Transient unstarted duplicates (New() then Close at 217) are by design, *)
(* so only count clients that were promoted to Starting/Ready.           *)
AtMostOneLive ==
  Cardinality({c \in Clients : alive[c] /\ cstate[c] \in {"Starting", "Ready"}}) <= 1

(* No live server process that nobody can reach: every live client is     *)
(* the one in the map, or still privately held before SetMap.            *)
NoLeakedClient ==
  \A c \in Clients : alive[c] =>
     \/ c = mapc
     \/ \E p \in Procs : mine[p] = c /\ pc[p] = "check3"

(* A client in the map that a Starting/Ready state claims is running.     *)
MapClientAlive == (mapc # NoClient /\ cstate[mapc] = "Ready") => alive[mapc]
====
