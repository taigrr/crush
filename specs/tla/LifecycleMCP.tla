---- MODULE LifecycleMCP ----
(***************************************************************************)
(* MCP client session lifecycle for ONE server name, as-is.               *)
(*                                                                         *)
(* Action -> Go code (internal/agent/tools/mcp/init.go):                   *)
(*   Renewer r (getOrRenewClient, 487-580), one tool call per renewer:     *)
(*     RFast     492-497  sessions.Get + ping, no lock                     *)
(*     RLock     503-505  renewLock(name).Lock()                           *)
(*     RCheck    513-522  Get under lock; missing -> error; healthy->reuse *)
(*     RErr      528      updateState(StateError): sessions.Take + Close   *)
(*                        (626-628)                                        *)
(*     RNew      530      newSession -> a live session object (or fail)   *)
(*     RSet      577-578  sessions.Set(newSess) + StateConnected; unlock  *)
(*   Initializer i (initClient 299-366, reached from InitializeSingle 283, *)
(*   AuthenticateMCP 372, Initialize 221). Holds renewLock (MCP-1 fix):    *)
(*     IStart    321      updateState(StateStarting) (no map change)       *)
(*     INew      324      createSession -> live session (or fail->Error)   *)
(*     ISet      358-363  sessions.Set(session) + StateConnected           *)
(*   Disabler   DisableSingle 471-484: sessions.Take+Close, StateDisabled  *)
(*   Die        the server process dies (ping starts failing)             *)
(*   WaitForInit 267-280 / Initialize close(initDone) 259: InitDone        *)
(*                                                                         *)
(* Abstracted: tool/prompt/resource registries (only via state), OAuth     *)
(* NeedsAuth branches (modelled as failure), counts, events, timeouts.    *)
(* "live" = session object owns an open transport / child process.        *)
(***************************************************************************)
EXTENDS Naturals, FiniteSets

CONSTANTS Renewers, Inits, MaxSess

Sess == 1..MaxSess
None == 0

VARIABLES smap, live, healthy, state, lock, next, rpc, rs, ipc, is, dpc,
          initDone, waiter

vars == <<smap, live, healthy, state, lock, next, rpc, rs, ipc, is, dpc,
          initDone, waiter>>

Init ==
  /\ next = 2
  /\ smap = 1 /\ live = {1} /\ healthy = {1}
  /\ state = "Connected"
  /\ lock = None
  /\ rpc = [r \in Renewers |-> "fast"] /\ rs = [r \in Renewers |-> None]
  /\ ipc = [i \in Inits |-> "start"] /\ is = [i \in Inits |-> None]
  /\ dpc = "idle"
  /\ initDone = FALSE /\ waiter = "waiting"

Alloc(s) == next <= MaxSess /\ s = next /\ next' = next + 1

Die == (\E s \in healthy : healthy' = healthy \ {s})
  /\ UNCHANGED <<smap, live, state, lock, next, rpc, rs, ipc, is, dpc, initDone, waiter>>

RFast(r) == rpc[r] = "fast"
  /\ rpc' = [rpc EXCEPT ![r] = IF smap # None /\ smap \in healthy THEN "done" ELSE "lock"]
  /\ UNCHANGED <<smap, live, healthy, state, lock, next, rs, ipc, is, dpc, initDone, waiter>>

RLock(r) == rpc[r] = "lock" /\ lock = None
  /\ lock' = r /\ rpc' = [rpc EXCEPT ![r] = "check"]
  /\ UNCHANGED <<smap, live, healthy, state, next, rs, ipc, is, dpc, initDone, waiter>>

Unlock(r) == lock' = None

RCheck(r) == rpc[r] = "check"
  /\ rpc' = [rpc EXCEPT ![r] = IF smap = None \/ smap \in healthy THEN "done" ELSE "err"]
  /\ lock' = (IF smap = None \/ smap \in healthy THEN None ELSE lock)
  /\ UNCHANGED <<smap, live, healthy, state, next, rs, ipc, is, dpc, initDone, waiter>>

\* updateState(StateError) takes and closes whatever is in the map.
ErrTake == /\ smap' = None
           /\ live' = (IF smap # None THEN live \ {smap} ELSE live)
           /\ state' = "Error"

RErr(r) == rpc[r] = "err" /\ ErrTake
  /\ rpc' = [rpc EXCEPT ![r] = "new"]
  /\ UNCHANGED <<healthy, lock, next, rs, ipc, is, dpc, initDone, waiter>>

RNew(r) == rpc[r] = "new"
  /\ ( (\E s \in Sess : (Alloc(s)
          /\ live' = live \cup {s} /\ healthy' = healthy \cup {s}
          /\ rs' = [rs EXCEPT ![r] = s] /\ rpc' = [rpc EXCEPT ![r] = "set"]
          /\ UNCHANGED lock))
     \/ (rpc' = [rpc EXCEPT ![r] = "done"] /\ Unlock(r)
          /\ UNCHANGED <<live, healthy, rs, next>>) )
  /\ UNCHANGED <<smap, state, ipc, is, dpc, initDone, waiter>>

RSet(r) == rpc[r] = "set"
  /\ smap' = rs[r] /\ state' = "Connected"
  /\ rpc' = [rpc EXCEPT ![r] = "done"] /\ Unlock(r)
  /\ UNCHANGED <<live, healthy, next, rs, ipc, is, dpc, initDone, waiter>>

\* Fixed (MCP-1): initClient holds renewLock(name) from Starting to the end
\* and closes the session it replaces in the map.
IStart(i) == ipc[i] = "start" /\ lock = None
  /\ lock' = i
  /\ state' = "Starting" /\ ipc' = [ipc EXCEPT ![i] = "new"]
  /\ UNCHANGED <<smap, live, healthy, next, rpc, rs, is, dpc, initDone, waiter>>

INew(i) == ipc[i] = "new"
  /\ ( (\E s \in Sess : (Alloc(s)
          /\ live' = live \cup {s} /\ healthy' = healthy \cup {s}
          /\ is' = [is EXCEPT ![i] = s] /\ ipc' = [ipc EXCEPT ![i] = "set"]
          /\ UNCHANGED <<smap, state, lock>>))
     \/ (ErrTake /\ ipc' = [ipc EXCEPT ![i] = "done"]   \* createSession 656/698
          /\ lock' = None
          /\ UNCHANGED <<healthy, is, next>>) )
  /\ UNCHANGED <<rpc, rs, dpc, initDone, waiter>>

ISet(i) == ipc[i] = "set"
  /\ smap' = is[i] /\ state' = "Connected"
  /\ live' = (IF smap # None /\ smap # is[i] THEN live \ {smap} ELSE live)
  /\ ipc' = [ipc EXCEPT ![i] = "done"]
  /\ lock' = None
  /\ UNCHANGED <<healthy, next, rpc, rs, is, dpc, initDone, waiter>>

Disable == dpc = "idle"
  /\ smap' = None
  /\ live' = (IF smap # None THEN live \ {smap} ELSE live)
  /\ state' = "Disabled" /\ dpc' = "done"
  /\ UNCHANGED <<healthy, lock, next, rpc, rs, ipc, is, initDone, waiter>>

\* Initialize's wg.Wait over initClient goroutines, then close(initDone).
InitFinish == ~initDone /\ \A i \in Inits : ipc[i] = "done"
  /\ initDone' = TRUE
  /\ UNCHANGED <<smap, live, healthy, state, lock, next, rpc, rs, ipc, is, dpc, waiter>>

WaitRelease == waiter = "waiting" /\ initDone /\ waiter' = "released"
  /\ UNCHANGED <<smap, live, healthy, state, lock, next, rpc, rs, ipc, is, dpc, initDone>>

Done == /\ \A r \in Renewers : rpc[r] = "done"
        /\ \A i \in Inits : ipc[i] = "done"
        /\ waiter = "released"
        /\ UNCHANGED vars

Next ==
  \/ Die \/ Disable \/ InitFinish \/ WaitRelease \/ Done
  \/ \E r \in Renewers : RFast(r) \/ RLock(r) \/ RCheck(r) \/ RErr(r) \/ RNew(r) \/ RSet(r)
  \/ \E i \in Inits : IStart(i) \/ INew(i) \/ ISet(i)

Fair == /\ \A r \in Renewers : WF_vars(RFast(r) \/ RLock(r) \/ RCheck(r) \/ RErr(r) \/ RNew(r) \/ RSet(r))
        /\ \A i \in Inits : WF_vars(IStart(i) \/ INew(i) \/ ISet(i))
        /\ WF_vars(InitFinish) /\ WF_vars(WaitRelease)

Spec == Init /\ [][Next]_vars /\ Fair

(* Claimed at 499-502: renewals must not "overwrite and leak a live       *)
(* replacement".  Every live session is the mapped one or privately held  *)
(* by an in-flight creator before its Set.                               *)
NoLeakedSession ==
  \A s \in live :
     \/ s = smap
     \/ \E r \in Renewers : rs[r] = s /\ rpc[r] = "set"
     \/ \E i \in Inits : is[i] = s /\ ipc[i] = "set"

(* A disabled server keeps no session (DisableSingle doc, 470).          *)
DisabledHasNoSession == state = "Disabled" => smap = None

(* Reported state matches the session map.                               *)
ConnectedMatchesMap == state = "Connected" => smap # None

(* WaitForInit callers are released.                                     *)
WaitersReleased == <>(waiter = "released")
====
