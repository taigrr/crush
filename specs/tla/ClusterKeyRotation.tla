---- MODULE ClusterKeyRotation ----
\* Covers: cluster/ops.go cluster/rpc.go cluster/state.go
(***************************************************************************)
(* Cluster key rotation and mTLS trust, with the CL-1 key push.             *)
(*                                                                         *)
(* Every node mints its leaf cert from its own current key (Key) and       *)
(* trusts certs signed under {Key, PrevKey}. Node-to-node traffic is      *)
(* mutual TLS, so a call a->b needs b's key trusted by a AND a's key       *)
(* trusted by b.                                                           *)
(*                                                                         *)
(* Action -> Go code:                                                      *)
(*   RotStart(r)   ops.go:244-256   RotateKey: new key, body.KeyVersion =  *)
(*                                  st.KeyVersion+1; targets snapshot      *)
(*                                  (broadcastTargets, ops.go:304-306)     *)
(*   RotSend(r,t)  ops.go:260,310-325 broadcast POST /rotate over mTLS;    *)
(*                 rpc.go:377-401   handleRotate: apply iff version newer, *)
(*                                  PrevKey=Key, Key=body.Key              *)
(*   RotFail(r,t)  ops.go:316-321   call failed (offline / TLS rejected);  *)
(*                                  error returned, never retried          *)
(*   RotCommit(r)  ops.go:261-266   local switch, unconditional overwrite  *)
(*   JoinRequest   ops.go:79-138, rpc.go:199-208 join poll; server checks  *)
(*                                  the client cert against cur.Key only   *)
(*   Approve(a)    ops.go:186-215   member added (announcement modelled as *)
(*                                  instant global membership)            *)
(*   JoinComplete  rpc.go:296-322   writeJoinDecision returns st.Key,      *)
(*                 ops.go:143-166   completeJoin: Key=rsp.Key, no PrevKey  *)
(*   GoOffline/GoOnline            node unreachable for a while            *)
(*                                                                         *)
(*   CatchUp(a,b)  gossip.go pushKey: when a's gossip call to member b is *)
(*                 rejected at the TLS layer, a calls b again presenting *)
(*                 a cert for PrevKey and POSTs its current key; b        *)
(*                 serves its own current cert, which a must trust.      *)
(*                 (fix for CL-1)                                         *)
(*                                                                         *)
(* broadcastRetry is not used for /rotate. Abstracted: cert expiry, cluster IDs, NATS routes (they use    *)
(* the same trustedKeys, mesh.go:430), leave, HTTP timeouts, the token    *)
(* string (joiner's token carries key 0).                                  *)
(***************************************************************************)
EXTENDS Naturals, FiniteSets

CONSTANTS Founders, Joiner, NoNode, MaxRot, AllowOffline, Serial

Nodes == Founders \cup (IF Joiner = NoNode THEN {} ELSE {Joiner})
None == 100

VARIABLES key, prev, ver, hasState, online, members, rot, joinPC, nextKey

vars == <<key, prev, ver, hasState, online, members, rot, joinPC, nextKey>>

Trust(a) == {key[a]} \cup (IF prev[a] = None THEN {} ELSE {prev[a]})
Link(a, b) == hasState[a] /\ hasState[b] /\ online[a] /\ online[b]
              /\ key[b] \in Trust(a) /\ key[a] \in Trust(b)

Init ==
  /\ key = [n \in Nodes |-> 0]
  /\ prev = [n \in Nodes |-> None]
  /\ ver = [n \in Nodes |-> IF n \in Founders THEN 1 ELSE 0]
  /\ hasState = [n \in Nodes |-> n \in Founders]
  /\ online = [n \in Nodes |-> TRUE]
  /\ members = Founders
  /\ rot = [n \in Nodes |-> [pc |-> "idle", k |-> 0, v |-> 0, o |-> None, targets |-> {}]]
  /\ joinPC = IF Joiner = NoNode THEN "none" ELSE "out"
  /\ nextKey = 1

RotStart(r) ==
  /\ r \in members /\ hasState[r] /\ rot[r].pc = "idle"
  /\ nextKey <= MaxRot
  /\ Serial => \A n \in Nodes : rot[n].pc = "idle"
  /\ rot' = [rot EXCEPT ![r] = [pc |-> "bcast", k |-> nextKey,
                                v |-> ver[r] + 1, o |-> key[r],
                                targets |-> members \ {r}]]
  /\ nextKey' = nextKey + 1
  /\ UNCHANGED <<key, prev, ver, hasState, online, members, joinPC>>

\* ops.go sendRotate: a /rotate call rejected at the TLS layer is retried
\* presenting a cert for the key the rotation replaces (o), then PrevKey.
\* a presents a cert for older key k and names it in SNI; b serves its
\* PrevKey cert when that is k, else its current one.
AsKeyLink(a, b, k) == hasState[a] /\ hasState[b] /\ online[a] /\ online[b]
                      /\ k # None /\ k \in Trust(b)
                      /\ (key[b] \in Trust(a) \cup {k} \/ prev[b] = k)
PrevLink(a, b) == AsKeyLink(a, b, prev[a])
RotLink(r, t) == Link(r, t) \/ AsKeyLink(r, t, rot[r].o) \/ PrevLink(r, t)

\* state.go adoptKey: newer version wins; on a version tie the larger key
\* wins and PrevKey is left alone (it is the key both rotations replaced).
Wins(k, v, n) == v > ver[n] \/ (v = ver[n] /\ k > key[n])

RotSend(r, t) ==
  /\ rot[r].pc = "bcast" /\ t \in rot[r].targets
  /\ RotLink(r, t)
  /\ IF Wins(rot[r].k, rot[r].v, t)
       THEN /\ prev' = [prev EXCEPT ![t] = IF rot[r].v > ver[t] THEN key[t] ELSE @]
            /\ key' = [key EXCEPT ![t] = rot[r].k]
            /\ ver' = [ver EXCEPT ![t] = rot[r].v]
       \* rpc.go handleRotate replies with t's key; r adopts it if it wins.
       ELSE IF Wins(key[t], ver[t], r)
       THEN /\ prev' = [prev EXCEPT ![r] = IF ver[t] > ver[r] THEN key[r] ELSE @]
            /\ key' = [key EXCEPT ![r] = key[t]]
            /\ ver' = [ver EXCEPT ![r] = ver[t]]
       ELSE UNCHANGED <<key, prev, ver>>
  /\ rot' = [rot EXCEPT ![r].targets = @ \ {t}]
  /\ UNCHANGED <<hasState, online, members, joinPC, nextKey>>

RotFail(r, t) ==
  /\ rot[r].pc = "bcast" /\ t \in rot[r].targets
  /\ ~RotLink(r, t)
  /\ rot' = [rot EXCEPT ![r].targets = @ \ {t}]
  /\ UNCHANGED <<key, prev, ver, hasState, online, members, joinPC, nextKey>>

RotCommit(r) ==
  /\ rot[r].pc = "bcast" /\ rot[r].targets = {}
  \* state.go adoptKey: a key pushed back to r mid-broadcast already won.
  /\ IF Wins(rot[r].k, rot[r].v, r)
       THEN /\ prev' = [prev EXCEPT ![r] = IF rot[r].v > ver[r] THEN key[r] ELSE @]
            /\ key' = [key EXCEPT ![r] = rot[r].k]
            /\ ver' = [ver EXCEPT ![r] = rot[r].v]
       ELSE UNCHANGED <<key, prev, ver>>
  /\ rot' = [rot EXCEPT ![r] = [pc |-> "idle", k |-> 0, v |-> 0, o |-> None, targets |-> {}]]
  /\ UNCHANGED <<hasState, online, members, joinPC, nextKey>>

\* The inviter is a fixed founder; the joiner's token carries key 0.
Inviter == CHOOSE f \in Founders : TRUE

JoinRequest ==
  /\ joinPC = "out" /\ online[Inviter] /\ key[Inviter] = 0
  /\ joinPC' = "pending"
  /\ UNCHANGED <<key, prev, ver, hasState, online, members, rot, nextKey>>

Approve ==
  /\ joinPC = "pending"
  /\ joinPC' = "approved"
  /\ members' = members \cup {Joiner}
  /\ UNCHANGED <<key, prev, ver, hasState, online, rot, nextKey>>

JoinComplete ==
  /\ joinPC = "approved" /\ online[Inviter] /\ key[Inviter] = 0
  /\ joinPC' = "done"
  /\ hasState' = [hasState EXCEPT ![Joiner] = TRUE]
  /\ key' = [key EXCEPT ![Joiner] = key[Inviter]]
  /\ prev' = [prev EXCEPT ![Joiner] = None]
  /\ ver' = [ver EXCEPT ![Joiner] = ver[Inviter]]
  /\ UNCHANGED <<online, members, rot, nextKey>>

\* gossip.go pushKey: b serves key[b], a presents prev[a].
CatchUpOK(a, b) ==
  /\ hasState[a] /\ hasState[b] /\ online[a] /\ online[b]
  /\ a \in members /\ b \in members /\ a # b
  /\ ~Link(a, b) /\ Wins(key[a], ver[a], b) /\ PrevLink(a, b)

CatchUp(a, b) ==
  /\ CatchUpOK(a, b)
  /\ prev' = [prev EXCEPT ![b] = IF ver[a] > ver[b] THEN key[b] ELSE @]
  /\ key' = [key EXCEPT ![b] = key[a]]
  /\ ver' = [ver EXCEPT ![b] = ver[a]]
  /\ UNCHANGED <<hasState, online, members, rot, joinPC, nextKey>>

GoOffline(n) == AllowOffline /\ online[n] /\ online' = [online EXCEPT ![n] = FALSE]
                /\ UNCHANGED <<key, prev, ver, hasState, members, rot, joinPC, nextKey>>
GoOnline(n) == ~online[n] /\ online' = [online EXCEPT ![n] = TRUE]
               /\ UNCHANGED <<key, prev, ver, hasState, members, rot, joinPC, nextKey>>

Next ==
  \/ \E r \in Nodes : RotStart(r) \/ RotCommit(r)
  \/ \E r, t \in Nodes : RotSend(r, t) \/ RotFail(r, t)
  \/ \E a, b \in Nodes : CatchUp(a, b)
  \/ JoinRequest \/ Approve \/ JoinComplete
  \/ \E n \in Nodes : GoOffline(n) \/ GoOnline(n)

Spec == Init /\ [][Next]_vars

TypeOK == joinPC \in {"none", "out", "pending", "approved", "done"}

\* Quiescent: nothing in flight, everyone back online, join not mid-way.
Quiescent ==
  /\ \A n \in Nodes : rot[n].pc = "idle" /\ online[n]
  /\ joinPC \in {"none", "out", "done"}
  /\ \A a, b \in Nodes : ~CatchUpOK(a, b)

\* docs/cluster.md: "pinned members keep working"; unreachable members
\* "keep the old key (still trusted as prev_key)". Since no other path
\* redistributes keys, a quiescent partition is permanent.
MembersConnected ==
  Quiescent => \A a, b \in members : a # b => Link(a, b)

\* All members agree on the key once quiescent.
KeyAgreement ==
  Quiescent => \A a, b \in members : key[a] = key[b]
====
