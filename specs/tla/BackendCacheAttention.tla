---- MODULE BackendCacheAttention ----
(***************************************************************************)
(* As-is model of the cross-workspace attention channel for one session:   *)
(* the forwarder goroutine, the agent's busy/idle events and a TUI client. *)
(*                                                                         *)
(* Action -> Go code:                                                      *)
(*  TurnStart  backend/agent.go:123 publishAttention(Busy)                 *)
(*  Request    permission/permission.go:400-404 "opened" notification      *)
(*             (ignored by the forwarder) then :458 Publish(request) onto  *)
(*             the request broker -> subscription permReqs                 *)
(*  Grant      permission.go Grant -> notificationBroker Granted -> permNotifs*)
(*  TurnEnd    backend/agent.go:124 deferred publishAttention(Idle)        *)
(*  FwdReq     backend/attention.go:68-74 permReqs -> BlockedPermission    *)
(*  FwdNotif   backend/attention.go:75-85 permNotifs (granted/denied)      *)
(*             -> Resolved, after first forwarding every queued request    *)
(*             (drainPermReqs), so Resolved never overtakes its Blocked.    *)
(*  Client     ui/model/attention.go:20-55 Blocked sets attentionPending,  *)
(*             Resolved/Idle clears it.                                    *)
(*  Read       the user opens the session: nothing in ui/model clears      *)
(*             attentionPending on view (attention.go, dialogs.go:492-510).*)
(*                                                                         *)
(* Abstracted: questions (same shape, attention.go:86-100), sounds,       *)
(* cluster forwarding (backend/cluster.go:80-90), workspace ids, broker   *)
(* buffer overflow. Subscription and attention channels are FIFO.          *)
(***************************************************************************)
EXTENDS Naturals, Sequences

CONSTANTS MaxTurns

VARIABLES turn, turns, reqQ, notifQ, out, pending, read

vars == <<turn, turns, reqQ, notifQ, out, pending, read>>

TypeOK ==
  /\ turn \in {"idle", "busy", "asked", "granted"}
  /\ pending \in BOOLEAN

Init ==
  /\ turn = "idle" /\ turns = 0
  /\ reqQ = <<>> /\ notifQ = <<>> /\ out = <<>>
  /\ pending = FALSE /\ read = FALSE

TurnStart ==
  /\ turn = "idle" /\ turns < MaxTurns
  /\ turn' = "busy" /\ turns' = turns + 1 /\ out' = Append(out, "busy") /\ read' = FALSE
  /\ UNCHANGED <<reqQ, notifQ, pending>>

Request ==
  /\ turn = "busy" /\ turn' = "asked" /\ reqQ' = Append(reqQ, "blocked")
  /\ UNCHANGED <<turns, notifQ, out, pending, read>>

Grant ==
  /\ turn = "asked" /\ turn' = "granted" /\ notifQ' = Append(notifQ, "resolved")
  /\ UNCHANGED <<turns, reqQ, out, pending, read>>

TurnEnd ==
  /\ turn \in {"busy", "granted"} /\ turn' = "idle" /\ out' = Append(out, "idle")
  /\ UNCHANGED <<turns, reqQ, notifQ, pending, read>>

FwdReq ==
  /\ reqQ # <<>> /\ out' = Append(out, Head(reqQ)) /\ reqQ' = Tail(reqQ)
  /\ UNCHANGED <<turn, turns, notifQ, pending, read>>

\* Fix for BC-3: queued requests are forwarded before a resolution.
FwdNotif ==
  /\ notifQ # <<>> /\ out' = Append(out \o reqQ, Head(notifQ)) /\ notifQ' = Tail(notifQ)
  /\ reqQ' = <<>>
  /\ UNCHANGED <<turn, turns, pending, read>>

Client ==
  /\ out # <<>> /\ out' = Tail(out)
  /\ pending' = CASE Head(out) = "blocked" -> TRUE
                  [] Head(out) \in {"resolved", "idle"} -> FALSE
                  [] OTHER -> pending
  /\ UNCHANGED <<turn, turns, reqQ, notifQ, read>>

Read == ~read /\ read' = TRUE /\ UNCHANGED <<turn, turns, reqQ, notifQ, out, pending>>

Next == TurnStart \/ Request \/ Grant \/ TurnEnd \/ FwdReq \/ FwdNotif \/ Client \/ Read

Spec == Init /\ [][Next]_vars

Quiet == turn = "idle" /\ reqQ = <<>> /\ notifQ = <<>> /\ out = <<>>

\* Once nothing is pending and every event is delivered, no red dot.
NoStickyAttention == Quiet => ~pending

\* Attention never sticks after the session is read.
ReadClears == Quiet /\ read => ~pending
====
