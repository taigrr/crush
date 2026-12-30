---- MODULE ClusterMesh ----
\* Covers: cluster/mesh.go
(***************************************************************************)
(* NATS mesh route selection and reconciliation, as implemented.           *)
(*                                                                         *)
(*   routeURLs     cluster/mesh.go:375 one nats-route URL per other member *)
(*   MeshAddr      cluster/mesh.go:398 FIRST nats endpoint, else first     *)
(*                 direct host at DefaultRoutePort. WithMeshEndpoints      *)
(*                 (mesh.go:481) adds one nats endpoint per direct host,   *)
(*                 in direct order, so the pick is the first advertised    *)
(*                 host. Nothing probes the alternatives.                  *)
(*   Reconcile     cluster/mesh.go:217, fired by store.Watch (mesh.go:175) *)
(*                 on any state change, incl. roaming re-advertisement     *)
(*                 (cluster/roam.go:117 RefreshEndpoints). ReloadOptions   *)
(*                 closes only routes WE solicited whose URL was removed   *)
(*                 (nats-server reload.go routesOption.Apply).             *)
(*   redialMissing cluster/mesh.go:320 probes MeshAddr only, then          *)
(*                 resolicit (mesh.go:339) re-adds the same URL. Its only  *)
(*                 effect is an earlier dial of the same address, so it is *)
(*                 folded into Solicit below.                              *)
(*   one hop       Cluster.NoAdvertise (mesh.go:132): no implicit routes;  *)
(*                 a pair talks only over a direct route between them.     *)
(*   both sides    each node solicits every member it lists; NATS keeps   *)
(*                 one connection per pair.                                *)
(*   TLS           meshTLSConfig (mesh.go:425) accepts a peer only while   *)
(*                 it is a member in the verifier's own state, and only    *)
(*                 at handshake time.                                      *)
(*   online        server/telemetry.go:154 Online = LastSeen recent;       *)
(*                 LastSeen comes from peer RPC (cluster/rpc.go:165) whose *)
(*                 dialer tries every candidate (cluster/peerdial.go:47,   *)
(*                 218), so Online follows reachability on ANY address.    *)
(*                 Callers: cluster/peer.go:193 callMemberAtWith,          *)
(*                 cluster/gossip.go:84 gossipRound; the swarm create gate *)
(*                 backend/cluster_swarm.go:116 trusts Online, then sends  *)
(*                 over the mesh. memberDialCandidates also adds device    *)
(*                 hosts (peerdial.go:75); MeshAddr never does, so FixPick *)
(*                 must probe that same candidate list.                    *)
(*                                                                         *)
(* FixPick: routes are chosen by probing every advertised address in      *)
(* order (as peerdial does). FixLeave: Reconcile also closes any route    *)
(* (solicited or accepted) whose remote is no longer a member.            *)
(***************************************************************************)
EXTENDS Naturals, Sequences, FiniteSets

CONSTANTS Scenario, FixPick, FixLeave

Nodes == {"L", "M"}

\* Advertised host order per node (first = what MeshAddr picks).
Adv0 == CASE Scenario = "field" -> [n \in Nodes |-> IF n = "L" THEN <<"l9", "l2">> ELSE <<"m1">>]
          [] Scenario = "roam"  -> [n \in Nodes |-> IF n = "L" THEN <<"l2">> ELSE <<"m1">>]
          [] OTHER              -> [n \in Nodes |-> IF n = "L" THEN <<"l1">> ELSE <<"m1">>]

\* Roaming re-advertisement for L (roam.go): a new interface comes first.
RoamTo == <<"l9", "l2">>

\* Reach: <<from, addr>> means `from` can open TCP to addr. Per pair: the
\* field case has l9 (192.168.9.33) unreachable from mini5 while l2
\* (192.168.2.15) works, and the laptop cannot reach mini5's address.
Reach == CASE Scenario = "field" -> {<<"M", "l2">>}
           [] Scenario = "roam"  -> {<<"M", "l2">>}
           [] OTHER              -> {<<"M", "l1">>, <<"L", "m1">>}

Leaver == "L"

VARIABLES view, adv, cfg, conns, roamed, left, drops

vars == <<view, adv, cfg, conns, roamed, left, drops>>

Range(s) == {s[i] : i \in DOMAIN s}

Owner(a) == IF \E m \in Nodes : a \in Range(adv[m])
            THEN CHOOSE m \in Nodes : a \in Range(adv[m]) ELSE "none"

\* MeshAddr (current) or probe-every-candidate (FixPick).
Pick(n, m) ==
    LET ok == {i \in DOMAIN adv[m] : <<n, adv[m][i]>> \in Reach}
    IN IF FixPick /\ ok # {}
       THEN adv[m][CHOOSE i \in ok : \A j \in ok : i <= j]
       ELSE adv[m][1]

Desired(n) == {<<m, Pick(n, m)>> : m \in view[n] \ {n}}

Routed(n, m) == \E c \in conns : {c[1], c[2]} = {n, m}

Mutual(n, m) == n \in view[m] /\ m \in view[n]

CanReach(n, m) == (\E a \in Range(adv[m]) : <<n, a>> \in Reach)
                  \/ (\E a \in Range(adv[n]) : <<m, a>> \in Reach)

TypeOK == /\ view \in [Nodes -> SUBSET Nodes]
          /\ cfg \in [Nodes -> SUBSET (Nodes \X {"l1", "l2", "l9", "m1"})]
          /\ conns \subseteq (Nodes \X Nodes \X {"l1", "l2", "l9", "m1"})
          /\ drops \in 0..1

Init == /\ view = [n \in Nodes |-> Nodes]
        /\ adv = Adv0
        /\ cfg = [n \in Nodes |-> {<<m, Pick(n, m)>> : m \in Nodes \ {n}}]
        /\ conns = {}
        /\ roamed = FALSE /\ left = FALSE /\ drops = 0

Stale(n) == {c \in conns : n \in {c[1], c[2]} /\
               \E o \in {c[1], c[2]} \ {n} : o \notin view[n]}

Reconcile(n) ==
    /\ cfg[n] # Desired(n) \/ (FixLeave /\ Stale(n) # {})
    /\ LET removed == cfg[n] \ Desired(n)
           kept == {c \in conns : ~(c[1] = n /\ <<c[2], c[3]>> \in removed)}
       IN conns' = IF FixLeave THEN kept \ Stale(n) ELSE kept
    /\ cfg' = [cfg EXCEPT ![n] = Desired(n)]
    /\ UNCHANGED <<view, adv, roamed, left, drops>>

\* NATS route solicit / reconnect, and redialMissing + resolicit.
Solicit(n, m, a) ==
    /\ <<m, a>> \in cfg[n]
    /\ ~Routed(n, m)
    /\ <<n, a>> \in Reach
    /\ Owner(a) = m
    /\ Mutual(n, m)
    /\ conns' = conns \cup {<<n, m, a>>}
    /\ UNCHANGED <<view, adv, cfg, roamed, left, drops>>

Drop(c) ==
    /\ c \in conns /\ drops < 1
    /\ conns' = conns \ {c} /\ drops' = drops + 1
    /\ UNCHANGED <<view, adv, cfg, roamed, left>>

\* roam.go RefreshEndpoints: L re-advertises; TCP to vanished hosts dies.
Roam ==
    /\ Scenario = "roam" /\ ~roamed
    /\ adv' = [adv EXCEPT !["L"] = RoamTo]
    /\ conns' = {c \in conns : c[3] \in Range(RoamTo) \cup Range(adv["M"])}
    /\ roamed' = TRUE
    /\ UNCHANGED <<view, cfg, left, drops>>

\* Removal (ops.go leave/kick) while the leaver is partitioned: everyone
\* else drops it from state; its own state is unchanged.
Leave ==
    /\ Scenario = "leave" /\ ~left
    /\ view' = [n \in Nodes |-> IF n = Leaver THEN view[n] ELSE view[n] \ {Leaver}]
    /\ left' = TRUE
    /\ UNCHANGED <<adv, cfg, conns, roamed, drops>>

Next == \/ \E n \in Nodes : Reconcile(n)
        \/ \E n, m \in Nodes : \E a \in {"l1", "l2", "l9", "m1"} : Solicit(n, m, a)
        \/ \E c \in conns : Drop(c)
        \/ Roam \/ Leave

Spec == Init /\ [][Next]_vars
        /\ \A n \in Nodes : WF_vars(Reconcile(n))
        /\ \A n, m \in Nodes : \A a \in {"l1", "l2", "l9", "m1"} : WF_vars(Solicit(n, m, a))
        /\ WF_vars(Roam) /\ WF_vars(Leave)

Want(n, m) == n # m /\ Mutual(n, m) /\ CanReach(n, m)

\* Two members that can reach each other on some advertised address pair
\* end up with a route.
MeshMatchesMembership == \A n, m \in Nodes : <>[](Want(n, m) => Routed(n, m))

\* A member removed from state loses its route.
NoStaleRouteAfterLeave ==
    \A n, m \in Nodes : n # m => <>[](~Mutual(n, m) => ~Routed(n, m))

\* Cluster "online" (any-address peer RPC) agrees with mesh reachability,
\* or the disagreement is surfaced. Nothing surfaces RoutedPeers outside
\* the swarm failure path (server/mesh.go:174), so Shown is FALSE.
Online(n, m) == Want(n, m)
Shown(n, m) == FALSE
OnlineIsMeshReachable ==
    \A n, m \in Nodes : <>[](Online(n, m) => Routed(n, m) \/ Shown(n, m))
====
