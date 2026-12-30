---- MODULE OAuthCallback ----
(***************************************************************************)
(* MCP OAuth callback receiver: one Handler, its callback HTTP server and  *)
(* the successive authorization flows (fetchAuthorizationCode calls) the   *)
(* SDK runs on it, plus Handler.Close.                                     *)
(*                                                                         *)
(* Action -> Go code:                                                      *)
(*   ServeSet      go receiver.serve(listener); serve sets r.server under  *)
(*                 r.mu unless close already ran (then it closes the       *)
(*                 listener and returns), then Serve(listener)             *)
(*                 (oauth/mcp/handler.go:142, 363-394)                     *)
(*   Close         Handler.Close / NewHandler error path -> receiver.close:*)
(*                 sets r.closed and closes r.server if non-nil            *)
(*                 (oauth/mcp/handler.go:236-240, 350-352, 430-436)        *)
(*   Callback(f)   browser redirect for flow f hits "/": deliver hands it  *)
(*                 to the pending flow only if that flow is f (state       *)
(*                 match) and has not had a redirect yet; else dropped     *)
(*                 (oauth/mcp/handler.go callbackReceiver.deliver)         *)
(*   Start(f)      Handler.Authorize -> inner.Authorize -> fetcher opens   *)
(*                 the browser and selects (oauth/mcp/handler.go:283-293,  *)
(*                 397-416)                                                *)
(*   Recv(f)       select case <-pending.ch                                *)
(*   Cancel(f)     select case <-ctx.Done(); the flow's pending channel is *)
(*                 discarded with it                                       *)
(*                                                                         *)
(* Abstractions: the error callback and errChan are folded into Callback   *)
(* (same once, same cap-1 buffer); Serve accept errors are omitted. A      *)
(* result is the id of the flow whose redirect produced it. Flows on one   *)
(* handler run one after another (the SDK calls Authorize per 401).        *)
(***************************************************************************)
EXTENDS Naturals, Sequences
CONSTANT F
Flows == 1..F
VARIABLES srv, listener, closed, once, authQ, fst, result, cbSent
vars == <<srv, listener, closed, once, authQ, fst, result, cbSent>>

Init == srv = "none" /\ listener = "open" /\ closed = FALSE /\ once = FALSE
     /\ authQ = <<>> /\ fst = [f \in Flows |-> "idle"]
     /\ result = [f \in Flows |-> 0] /\ cbSent = [f \in Flows |-> FALSE]

ServeSet == srv = "none"
         /\ srv' = (IF closed THEN "closed" ELSE "set")
         /\ listener' = (IF closed THEN "closed" ELSE listener)
         /\ UNCHANGED <<closed, once, authQ, fst, result, cbSent>>

Close == ~closed /\ closed' = TRUE
      /\ srv' = (IF srv = "set" THEN "closed" ELSE srv)
      /\ listener' = (IF srv = "set" THEN "closed" ELSE listener)
      /\ UNCHANGED <<once, authQ, fst, result, cbSent>>

Callback(f) == fst[f] # "idle" /\ ~cbSent[f] /\ srv = "set" /\ listener = "open"
      /\ cbSent' = [cbSent EXCEPT ![f] = TRUE]
      /\ authQ' = (IF fst[f] = "wait" /\ authQ = <<>> THEN Append(authQ, f)
                   ELSE authQ)
      /\ UNCHANGED <<srv, listener, closed, once, fst, result>>

Start(f) == fst[f] = "idle" /\ ~closed
      /\ (IF f = 1 THEN TRUE ELSE fst[f-1] \in {"got", "cancel"})
      /\ fst' = [fst EXCEPT ![f] = "wait"]
      /\ UNCHANGED <<srv, listener, closed, once, authQ, result, cbSent>>

Recv(f) == fst[f] = "wait" /\ authQ # <<>>
      /\ result' = [result EXCEPT ![f] = Head(authQ)] /\ authQ' = Tail(authQ)
      /\ fst' = [fst EXCEPT ![f] = "got"]
      /\ UNCHANGED <<srv, listener, closed, once, cbSent>>

Cancel(f) == fst[f] = "wait" /\ fst' = [fst EXCEPT ![f] = "cancel"]
      /\ authQ' = <<>>
      /\ UNCHANGED <<srv, listener, closed, once, result, cbSent>>

Next == ServeSet \/ Close \/ \E f \in Flows :
          Callback(f) \/ Start(f) \/ Recv(f) \/ Cancel(f)

Spec == Init /\ [][Next]_vars /\ WF_vars(ServeSet)
        /\ \A f \in Flows : WF_vars(Recv(f))

TypeOK == srv \in {"none", "set", "closed"} /\ once \in BOOLEAN
          /\ Len(authQ) <= 1

\* A flow receives the code of its own redirect, never a stale one.
OwnResult == \A f \in Flows : fst[f] = "got" => result[f] = f

\* After Close the callback listener is released.
CloseReleasesListener == closed /\ srv # "none" => listener = "closed"

\* A redirect delivered to a waiting flow ends it.
CallbackDelivered == \A f \in Flows :
    (fst[f] = "wait" /\ cbSent[f]) ~> (fst[f] # "wait")
====
