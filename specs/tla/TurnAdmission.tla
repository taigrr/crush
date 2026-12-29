---- MODULE TurnAdmission ----
\* Models sessionAgent.Run admission for one session
\* (internal/agent/run.go, internal/agent/queue.go).
\*  - Accepted path: busy check + activeRequests.Set atomic under dispatchMu.
\*  - In-process path: Fixed=FALSE is the pre-fix code (busy check under
\*    dispatchMu, activeRequests.Set later outside it). Fixed=TRUE is the
\*    current code: check and register under one hold of dispatchMu.
\*  - releaseActiveOnce deletes activeRequests[session] unconditionally.
\*  - Cancel cancels whatever cancel func is registered.
EXTENDS Naturals, FiniteSets
CONSTANTS Procs, Accepted, Fixed \* Fixed: register inside enqueueIfActive
VARIABLES pc, active, canceled

vars == <<pc, active, canceled>>
None == "none"

Init == /\ pc = [p \in Procs |-> "start"]
        /\ active = None
        /\ canceled = {}

\* Accepted: check and register under dispatchMu.
AcceptedEnter(p) ==
    /\ p \in Accepted /\ pc[p] = "start"
    /\ IF active = None
         THEN /\ active' = p /\ pc' = [pc EXCEPT ![p] = "running"]
         ELSE /\ pc' = [pc EXCEPT ![p] = "queued"] /\ UNCHANGED active
    /\ UNCHANGED canceled

\* In-process: enqueueIfActive under dispatchMu.
InprocCheck(p) ==
    /\ p \notin Accepted /\ pc[p] = "start"
    /\ IF active # None
         THEN pc' = [pc EXCEPT ![p] = "queued"] /\ UNCHANGED active
       ELSE IF Fixed
         THEN pc' = [pc EXCEPT ![p] = "preparing"] /\ active' = p
         ELSE pc' = [pc EXCEPT ![p] = "preparing"] /\ UNCHANGED active
    /\ UNCHANGED canceled

\* run.go:392, no lock held: overwrites any registration.
InprocRegister(p) ==
    /\ pc[p] = "preparing"
    /\ active' = IF Fixed THEN active ELSE p
    /\ pc' = [pc EXCEPT ![p] = "running"]
    /\ UNCHANGED canceled

\* releaseActiveOnce -> clearActiveRequest: unconditional Del.
Release(p) ==
    /\ pc[p] = "running"
    /\ active' = None
    /\ pc' = [pc EXCEPT ![p] = "done"]
    /\ UNCHANGED canceled

Cancel ==
    /\ active # None
    /\ canceled' = canceled \cup {active}
    /\ UNCHANGED <<pc, active>>

Next == Cancel \/ \E p \in Procs :
          AcceptedEnter(p) \/ InprocCheck(p) \/ InprocRegister(p) \/ Release(p)

Spec == Init /\ [][Next]_vars

Running == {p \in Procs : pc[p] = "running"}

\* At most one turn streams per session.
SingleTurn == Cardinality(Running) <= 1

\* A streaming turn is always the registered one, so Cancel/IsBusy see it.
RunningIsRegistered == \A p \in Running : active = p

\* With the fix, a preparing turn is already visible to Cancel/IsBusy.
PreparingIsRegistered ==
    Fixed => \A p \in Procs : pc[p] = "preparing" => active = p
====
