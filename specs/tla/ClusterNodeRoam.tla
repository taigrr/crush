---- MODULE ClusterNodeRoam ----
(***************************************************************************)
(* As-is model of endpoint re-advertisement and versioned merging for one  *)
(* roaming member s, a relaying member t and an observer o, plus the      *)
(* release-version bookkeeping o keeps for s.                              *)
(*                                                                         *)
(* Action -> Go code (paths relative to internal/):                        *)
(*  Roam        interface change seen by cluster/roam.go:172-194           *)
(*              detectSelf (modelled as s's live address set changing)     *)
(*  Refresh     cluster/roam.go:117-153 inside store.Update: detect,       *)
(*              bump EndpointsVersion via endpointsVersionClock.next       *)
(*              (cluster/roam.go:31-37, floor = stored version), store     *)
(*  Broadcast   cluster/roam.go:163-164 after the Update returns; each     *)
(*              push is an in-flight message, delivered in any order       *)
(*  Legacy      an s that predates versions announces with version 0       *)
(*              (cluster/roam.go:49-52 second disjunct)                    *)
(*  Pin         cluster/roam.go:83-100 SetEndpointsPinned; pinned sets     *)
(*              are never re-detected (cluster/roam.go:133-137)            *)
(*  RecvT/RecvO cluster/rpc.go:355-380 (members push) and                  *)
(*              cluster/gossip.go:140-170 (gossip) under store.Update:     *)
(*              mergeEndpoints cluster/roam.go:48-56 for known members,    *)
(*              introducedVersion cluster/roam.go:62-67 for new ones       *)
(*  Relay       t gossips its (possibly stale) record of s to o            *)
(*  Upgrade     s restarts (new process) on another release            *)
(*  Touch       cluster/rpc.go touch: any authenticated request from s     *)
(*              carries its release and process-epoch headers; o drops a   *)
(*              request whose epoch is older than the newest it has heard  *)
(*              from s, all under releaseMu (fixed on branch fix/node-3).  *)
(*              Release r here stands for the r-th process of s, so the    *)
(*              epoch order is the release order; a deliberate downgrade   *)
(*              (newer process, older release) is covered by the Go test   *)
(*              TestTouchRecordsDowngrade rather than this model.          *)
(*              gossipVersion cluster/rpc.go:156-161 only fills an empty   *)
(*              version from a relayer.                                    *)
(*                                                                         *)
(* Abstracted: wall-clock part of the version clock (versions are small   *)
(* naturals), NATS endpoints, devices, departures, key conflicts, LastSeen.*)
(* Store updates are atomic (one mutex + file write), so each Recv is one *)
(* step. Touch is split in two steps (Snapshot / Update) as in the code.  *)
(***************************************************************************)
EXTENDS Naturals, FiniteSets

CONSTANTS Addrs, MaxVer, Releases

VARIABLES
  live,      \* s's current interface addresses (SUBSET Addrs)
  sVer, sEps,\* s's own stored record
  pinned,
  adv,       \* adv[v] = endpoint set s advertised under version v (0 = legacy)
  msgs,      \* in-flight records about s: [from, to, ver, eps]
  tRec, oRec,\* t's and o's stored records of s: [ver, eps] or none
  sRel,      \* s's running release (1..Releases)
  oRel,      \* o's recorded release for s (0 = unknown)
  touchQ,    \* in-flight request headers from s (set of releases)
  touchPc,   \* o's touch: 0 idle, else release being applied
  relSetter  \* who last raised oRel: "none" | "s" | "relay"

vars == <<live, sVer, sEps, pinned, adv, msgs, tRec, oRec, sRel, oRel, touchQ, touchPc, relSetter>>

Init ==
  /\ live \in (SUBSET Addrs) \ {{}}
  /\ sVer = 0 /\ sEps = live /\ pinned = FALSE
  /\ adv = [v \in 0..MaxVer |-> IF v = 0 THEN live ELSE {}]
  /\ msgs = {}
  /\ tRec = [ver |-> 0, eps |-> live]
  /\ oRec = [ver |-> 0, eps |-> live]
  /\ sRel = 1 /\ oRel \in {0, 1} /\ touchQ = {} /\ touchPc = 0 /\ relSetter = "none"

Others == <<live, pinned, sRel, oRel, touchQ, touchPc, relSetter>>

Roam == /\ \E l \in (SUBSET Addrs) \ {{}} : l # live /\ live' = l
        /\ UNCHANGED <<sVer, sEps, pinned, adv, msgs, tRec, oRec, sRel, oRel, touchQ, touchPc, relSetter>>

Refresh(force) ==
  /\ sVer < MaxVer
  /\ LET next == IF pinned THEN sEps ELSE live IN
       /\ (next # sEps \/ force)
       /\ sVer' = sVer + 1 /\ sEps' = next
       /\ adv' = [adv EXCEPT ![sVer + 1] = next]
  /\ UNCHANGED <<msgs, tRec, oRec>> /\ UNCHANGED Others

Broadcast ==
  /\ msgs' = msgs \cup {[from |-> "s", to |-> d, ver |-> sVer, eps |-> sEps] : d \in {"t", "o"}}
  /\ UNCHANGED <<live, sVer, sEps, pinned, adv, tRec, oRec, sRel, oRel, touchQ, touchPc, relSetter>>

Pin == /\ ~pinned /\ pinned' = TRUE
       /\ UNCHANGED <<live, sVer, sEps, adv, msgs, tRec, oRec, sRel, oRel, touchQ, touchPc, relSetter>>

Merge(rec, m) ==
  IF m.from = "s" /\ m.eps # {} /\ (m.ver > rec.ver \/ (m.ver = 0 /\ rec.ver = 0))
    THEN [ver |-> m.ver, eps |-> m.eps] ELSE rec

RecvT == \E m \in msgs : m.to = "t" /\ msgs' = msgs \ {m} /\ tRec' = Merge(tRec, m)
         /\ UNCHANGED <<live, sVer, sEps, pinned, adv, oRec>> /\ UNCHANGED <<sRel, oRel, touchQ, touchPc, relSetter>>

RecvO == \E m \in msgs : m.to = "o" /\ msgs' = msgs \ {m} /\ oRec' = Merge(oRec, m)
         /\ UNCHANGED <<live, sVer, sEps, pinned, adv, tRec>> /\ UNCHANGED <<sRel, oRel, touchQ, touchPc, relSetter>>

Relay == /\ msgs' = msgs \cup {[from |-> "t", to |-> "o", ver |-> tRec.ver, eps |-> tRec.eps]}
         /\ UNCHANGED <<live, sVer, sEps, pinned, adv, tRec, oRec, sRel, oRel, touchQ, touchPc, relSetter>>

\* Release bookkeeping.
Upgrade == /\ sRel < Releases /\ sRel' = sRel + 1
           /\ UNCHANGED <<live, sVer, sEps, pinned, adv, msgs, tRec, oRec, oRel, touchQ, touchPc, relSetter>>
SendReq == /\ touchQ' = touchQ \cup {sRel}
           /\ UNCHANGED <<live, sVer, sEps, pinned, adv, msgs, tRec, oRec, sRel, oRel, touchPc, relSetter>>
TouchSnap == /\ touchPc = 0 /\ \E r \in touchQ :
                /\ touchQ' = touchQ \ {r} /\ r > oRel /\ touchPc' = r
             /\ UNCHANGED <<live, sVer, sEps, pinned, adv, msgs, tRec, oRec, sRel, oRel, relSetter>>
TouchApply == /\ touchPc # 0 /\ oRel' = (IF touchPc > oRel THEN touchPc ELSE oRel) /\ touchPc' = 0
              /\ relSetter' = IF touchPc > oRel THEN "s" ELSE relSetter
              /\ UNCHANGED <<live, sVer, sEps, pinned, adv, msgs, tRec, oRec, sRel, touchQ>>
\* A relayed record only fills an unknown release (gossipVersion).
RelayRel == /\ oRel = 0 /\ oRel' = sRel /\ relSetter' = "relay"
            /\ UNCHANGED <<live, sVer, sEps, pinned, adv, msgs, tRec, oRec, sRel, touchQ, touchPc>>

Next == Roam \/ Refresh(FALSE) \/ Refresh(TRUE) \/ Broadcast \/ Pin \/ RecvT \/ RecvO \/ Relay
        \/ Upgrade \/ SendReq \/ TouchSnap \/ TouchApply \/ RelayRel

Spec == Init /\ [][Next]_vars

TypeOK == /\ sVer \in 0..MaxVer /\ oRec.ver \in 0..MaxVer /\ tRec.ver \in 0..MaxVer
          /\ oRel \in 0..Releases /\ relSetter \in {"none", "s", "relay"}

\* Stored endpoints are exactly what s advertised under that version.
StoredMatchesAdvert == oRec.eps = adv[oRec.ver] /\ tRec.eps = adv[tRec.ver]
\* Never ahead of what s produced.
NotAheadOfSelf == oRec.ver <= sVer /\ tRec.ver <= sVer
\* roam.go:40-43: a stale endpoint set never overwrites a newer one.
NoStaleOverwrite == [][oRec'.ver >= oRec.ver /\ tRec'.ver >= tRec.ver
                       /\ (oRec'.ver = oRec.ver /\ oRec.ver > 0 => oRec' = oRec)]_vars
\* Only s itself raises its recorded release.
OnlySelfRaises == [][oRel' > oRel /\ oRel > 0 => relSetter' = "s"]_vars
\* Stronger, not claimed in comments: recorded release never goes back.
ReleaseMonotonic == [][oRel' >= oRel]_vars

Bound == Cardinality(msgs) <= 2 /\ Cardinality(touchQ) <= 2
====
