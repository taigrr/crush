---- MODULE ClusterKeyRotation ----
(***************************************************************************)
(* Cluster key rotation and mTLS trust, as the Go code is today.           *)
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
(* No other path distributes keys: gossip (gossip.go:112-170) carries     *)
(* only members and departures, and broadcastRetry is not used for        *)
(* /rotate. Abstracted: cert expiry, cluster IDs, NATS routes (they use    *)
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
  /\ rot = [n \in Nodes |-> [pc |-> "idle", k |-> 0, v |-> 0, targets |-> {}]]
  /\ joinPC = IF Joiner = NoNode THEN "none" ELSE "out"
  /\ nextKey = 1

RotStart(r) ==
  /\ r \in members /\ hasState[r] /\ rot[r].pc = "idle"
  /\ nextKey <= MaxRot
  /\ Serial => \A n \in Nodes : rot[n].pc = "idle"
  /\ rot' = [rot EXCEPT ![r] = [pc |-> "bcast", k |-> nextKey,
                                v |-> ver[r] + 1, targets |-> members \ {r}]]
  /\ nextKey' = nextKey + 1
  /\ UNCHANGED <<key, prev, ver, hasState, online, members, joinPC>>

RotSend(r, t) ==
  /\ rot[r].pc = "bcast" /\ t \in rot[r].targets
  /\ Link(r, t)
  /\ IF rot[r].v > ver[t]
       THEN /\ prev' = [prev EXCEPT ![t] = key[t]]
            /\ key' = [key EXCEPT ![t] = rot[r].k]
            /\ ver' = [ver EXCEPT ![t] = rot[r].v]
       ELSE UNCHANGED <<key, prev, ver>>
  /\ rot' = [rot EXCEPT ![r].targets = @ \ {t}]
  /\ UNCHANGED <<hasState, online, members, joinPC, nextKey>>

RotFail(r, t) ==
  /\ rot[r].pc = "bcast" /\ t \in rot[r].targets
  /\ ~Link(r, t)
  /\ rot' = [rot EXCEPT ![r].targets = @ \ {t}]
  /\ UNCHANGED <<key, prev, ver, hasState, online, members, joinPC, nextKey>>

RotCommit(r) ==
  /\ rot[r].pc = "bcast" /\ rot[r].targets = {}
  /\ prev' = [prev EXCEPT ![r] = key[r]]
  /\ key' = [key EXCEPT ![r] = rot[r].k]
  /\ ver' = [ver EXCEPT ![r] = rot[r].v]
  /\ rot' = [rot EXCEPT ![r] = [pc |-> "idle", k |-> 0, v |-> 0, targets |-> {}]]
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

GoOffline(n) == AllowOffline /\ online[n] /\ online' = [online EXCEPT ![n] = FALSE]
                /\ UNCHANGED <<key, prev, ver, hasState, members, rot, joinPC, nextKey>>
GoOnline(n) == ~online[n] /\ online' = [online EXCEPT ![n] = TRUE]
               /\ UNCHANGED <<key, prev, ver, hasState, members, rot, joinPC, nextKey>>

Next ==
  \/ \E r \in Nodes : RotStart(r) \/ RotCommit(r)
  \/ \E r, t \in Nodes : RotSend(r, t) \/ RotFail(r, t)
  \/ JoinRequest \/ Approve \/ JoinComplete
  \/ \E n \in Nodes : GoOffline(n) \/ GoOnline(n)

Spec == Init /\ [][Next]_vars

TypeOK == joinPC \in {"none", "out", "pending", "approved", "done"}

\* Quiescent: nothing in flight, everyone back online, join not mid-way.
Quiescent ==
  /\ \A n \in Nodes : rot[n].pc = "idle" /\ online[n]
  /\ joinPC \in {"none", "out", "done"}

\* docs/cluster.md: "pinned members keep working"; unreachable members
\* "keep the old key (still trusted as prev_key)". Since no other path
\* redistributes keys, a quiescent partition is permanent.
MembersConnected ==
  Quiescent => \A a, b \in members : a # b => Link(a, b)

\* All members agree on the key once quiescent.
KeyAgreement ==
  Quiescent => \A a, b \in members : key[a] = key[b]
====
