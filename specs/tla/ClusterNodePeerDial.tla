---- MODULE ClusterNodePeerDial ----
(***************************************************************************)
(* As-is model of how a cluster RPC picks a connection, with addresses     *)
(* that roam between nodes, and the identity checks on every path.         *)
(*                                                                         *)
(* Action -> Go code (paths relative to internal/):                        *)
(*  Roam       an address now reaches another node (or nobody)             *)
(*  Probe      cluster/peerdial.go:331-356 probeEndpoint: TLS dial, check  *)
(*             peer.NodeID == m, then predialed.put(addr) keyed by ADDRESS *)
(*             only (cluster/peerdial.go:372-390); success caches the      *)
(*             endpoint for m (cluster/peerdial.go:268-279)                *)
(*  Expire     predial TTL timer (cluster/peerdial.go:382-389)             *)
(*  Pick       cluster/peer.go:236-246 resolveCandidates: cached endpoint  *)
(*             (possibly stale after Roam) or any candidate                *)
(*  GetConn    cluster/peer.go:340-364 peerDialTLS: take a predialed conn  *)
(*             or dial; then checkPeer against wantPeerKey; or a pooled    *)
(*             keep-alive conn with the httptrace GotConn check            *)
(*             (cluster/peer.go:41-59) which closes it before the write   *)
(*  Send       hc.Do writes the request on the verified conn; response     *)
(*             TLS is checked again (cluster/peer.go:86-90)                *)
(*  Forget     cluster/peer.go:225 endpoints.forget on transport error     *)
(*  Rotate     cluster/node.go:201-215 httpClient: a new trust generation  *)
(*             builds a new client and closes idle pooled conns            *)
(*                                                                         *)
(* Abstracted: TLS itself (a conn is labelled with the node that completed *)
(* its handshake), RTT/hysteresis (cluster/peerdial.go:282-305), the       *)
(* parallel collect loop (one candidate answering per Probe step), HTTP/2  *)
(* stream multiplexing. Requests without wantID (call, peer.go:37-39) are  *)
(* not used for member RPCs and are out of scope.                          *)
(***************************************************************************)
EXTENDS Naturals, FiniteSets

CONSTANTS Nodes, Addrs, Check

NoNode == "nobody"

VARIABLES owner, predial, pool, cache, req, sent

vars == <<owner, predial, pool, cache, req, sent>>

\* req: idle, or [want, addr, conn] with conn = NoNode before GetConn.
Idle == [want |-> NoNode, addr |-> NoNode, conn |-> NoNode, st |-> "idle"]

TypeOK ==
  /\ owner \in [Addrs -> Nodes \cup {NoNode}]
  /\ predial \in [Addrs -> Nodes \cup {NoNode}]
  /\ pool \subseteq (Addrs \X Nodes)
  /\ cache \in [Nodes -> Addrs \cup {NoNode}]

Init ==
  /\ owner \in [Addrs -> Nodes \cup {NoNode}]
  /\ predial = [a \in Addrs |-> NoNode]
  /\ pool = {}
  /\ cache = [m \in Nodes |-> NoNode]
  /\ req = Idle
  /\ sent = {}

Roam == \E a \in Addrs, x \in Nodes \cup {NoNode} :
          /\ owner[a] # x /\ owner' = [owner EXCEPT ![a] = x]
          /\ UNCHANGED <<predial, pool, cache, req, sent>>

Probe == \E m \in Nodes, a \in Addrs :
  /\ owner[a] = m
  /\ predial' = [predial EXCEPT ![a] = m]
  /\ cache' = [cache EXCEPT ![m] = a]
  /\ UNCHANGED <<owner, pool, req, sent>>

Expire == \E a \in Addrs : predial[a] # NoNode /\ predial' = [predial EXCEPT ![a] = NoNode]
          /\ UNCHANGED <<owner, pool, cache, req, sent>>

Pick == /\ req.st = "idle"
        /\ \E m \in Nodes, a \in Addrs :
             /\ (cache[m] # NoNode => a = cache[m])
             /\ req' = [want |-> m, addr |-> a, conn |-> NoNode, st |-> "picked"]
        /\ UNCHANGED <<owner, predial, pool, cache, sent>>

Verified(c) == ~Check \/ c = req.want

Fail == /\ req' = Idle /\ cache' = [cache EXCEPT ![req.want] = NoNode]

\* Pooled keep-alive conn checked in GotConn.
UsePooled == /\ req.st = "picked"
             /\ \E c \in Nodes : <<req.addr, c>> \in pool /\
                  IF Verified(c)
                    THEN /\ req' = [req EXCEPT !.conn = c, !.st = "conn"] /\ UNCHANGED <<pool, cache>>
                    ELSE /\ Fail /\ pool' = pool \ {<<req.addr, c>>}
             /\ UNCHANGED <<owner, predial, sent>>

\* peerDialTLS: predialed conn if any, else a fresh dial to the current owner.
Dial == /\ req.st = "picked"
        /\ LET c == IF predial[req.addr] # NoNode THEN predial[req.addr] ELSE owner[req.addr] IN
             /\ predial' = [predial EXCEPT ![req.addr] = NoNode]
             /\ IF c = NoNode THEN Fail /\ UNCHANGED pool
                ELSE IF Verified(c)
                  THEN /\ req' = [req EXCEPT !.conn = c, !.st = "conn"]
                       /\ pool' = pool \cup {<<req.addr, c>>} /\ UNCHANGED cache
                  ELSE Fail /\ UNCHANGED pool
        /\ UNCHANGED <<owner, sent>>

Send == /\ req.st = "conn"
        /\ sent' = sent \cup {<<req.want, req.conn>>}
        /\ req' = Idle
        /\ UNCHANGED <<owner, predial, pool, cache>>

Rotate == pool # {} /\ pool' = {} /\ UNCHANGED <<owner, predial, cache, req, sent>>

Next == Roam \/ Probe \/ Expire \/ Pick \/ UsePooled \/ Dial \/ Send \/ Rotate

Spec == Init /\ [][Next]_vars

\* A request is never sent to the wrong peer.
NeverWrongPeer == \A s \in sent : s[1] = s[2]
====
