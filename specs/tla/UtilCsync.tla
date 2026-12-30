---- MODULE UtilCsync ----
(***************************************************************************)
(* As-is model of the csync primitives on one key, Procs goroutines.       *)
(*                                                                         *)
(* Action -> Go code:                                                      *)
(*  Update(p)      csync/maps.go:112-122 Lock, read cur, fn, write, Unlock *)
(*                 (one atomic step; fn = "increment").                    *)
(*  Take(p)        csync/maps.go:98-104 Lock, read+delete, Unlock.         *)
(*  GosGet(p)      csync/maps.go:88 m.Get under RLock                      *)
(*  GosFn(p)       csync/maps.go:92 fn() runs with no lock (creates obj p) *)
(*  GosSet(p)      csync/maps.go:93 m.Set under Lock                       *)
(*  VSetMap(p)     csync/versionedmap.go:28 m.m.Set (map lock)             *)
(*  VSetVer(p)     csync/versionedmap.go:29 m.v.Add(1), after unlock       *)
(*  VRead          versionedmap.go:22,54 Get/Version (separate calls)      *)
(*                                                                         *)
(* Abstracted: RWMutex reader concurrency (all lock-held bodies are one    *)
(* step), JSON, Seq/Copy (snapshots under RLock), Slice/Value/LazySlice    *)
(* (single lock or WaitGroup, no multi-step claims), NewLazyMap (lock      *)
(* handed to the loader goroutine; readers block until load).              *)
(***************************************************************************)
EXTENDS Naturals, FiniteSets

CONSTANT Procs

VARIABLES
  cnt,      \* Map value used by Update (counter); "absent" never in Update
  updDone,  \* procs whose Update returned
  takeVal,  \* key present for Take ("v" | "absent")
  takers,   \* procs whose Take returned ok=true
  tpc,      \* Take done set
  gval,     \* GetOrSet key: "absent" or creator proc
  gpc,      \* p -> "idle" | "fn" | "set" | "done"
  ret,      \* p -> object returned by GetOrSet
  vmap,     \* VersionedMap: number of Sets visible in map
  vver,     \* VersionedMap: version counter
  vpc       \* p -> "idle" | "ver" | "done"

vars == <<cnt, updDone, takeVal, takers, tpc, gval, gpc, ret, vmap, vver, vpc>>
None == "none"

Init ==
  /\ cnt = 0 /\ updDone = {}
  /\ takeVal = "v" /\ takers = {} /\ tpc = {}
  /\ gval = "absent" /\ gpc = [p \in Procs |-> "idle"] /\ ret = [p \in Procs |-> None]
  /\ vmap = 0 /\ vver = 0 /\ vpc = [p \in Procs |-> "idle"]

Update(p) == p \notin updDone /\ cnt' = cnt + 1 /\ updDone' = updDone \cup {p}
  /\ UNCHANGED <<takeVal, takers, tpc, gval, gpc, ret, vmap, vver, vpc>>

Take(p) == p \notin tpc /\ tpc' = tpc \cup {p}
  /\ takers' = (IF takeVal = "v" THEN takers \cup {p} ELSE takers)
  /\ takeVal' = "absent"
  /\ UNCHANGED <<cnt, updDone, gval, gpc, ret, vmap, vver, vpc>>

GosGet(p) == gpc[p] = "idle"
  /\ (IF gval # "absent"
     THEN gpc' = [gpc EXCEPT ![p] = "done"] /\ ret' = [ret EXCEPT ![p] = gval]
     ELSE gpc' = [gpc EXCEPT ![p] = "fn"] /\ UNCHANGED ret)
  /\ UNCHANGED <<cnt, updDone, takeVal, takers, tpc, gval, vmap, vver, vpc>>

GosFn(p) == gpc[p] = "fn" /\ gpc' = [gpc EXCEPT ![p] = "set"]
  /\ UNCHANGED <<cnt, updDone, takeVal, takers, tpc, gval, ret, vmap, vver, vpc>>

GosSet(p) == gpc[p] = "set" /\ gval' = p
  /\ gpc' = [gpc EXCEPT ![p] = "done"] /\ ret' = [ret EXCEPT ![p] = p]
  /\ UNCHANGED <<cnt, updDone, takeVal, takers, tpc, vmap, vver, vpc>>

VSetMap(p) == vpc[p] = "idle" /\ vmap' = vmap + 1 /\ vpc' = [vpc EXCEPT ![p] = "ver"]
  /\ UNCHANGED <<cnt, updDone, takeVal, takers, tpc, gval, gpc, ret, vver>>

VSetVer(p) == vpc[p] = "ver" /\ vver' = vver + 1 /\ vpc' = [vpc EXCEPT ![p] = "done"]
  /\ UNCHANGED <<cnt, updDone, takeVal, takers, tpc, gval, gpc, ret, vmap>>

Next == \E p \in Procs : Update(p) \/ Take(p) \/ GosGet(p) \/ GosFn(p) \/ GosSet(p)
                         \/ VSetMap(p) \/ VSetVer(p)

Spec == Init /\ [][Next]_vars /\ WF_vars(Next)

TypeOK == cnt \in 0..Cardinality(Procs) /\ takers \subseteq Procs

\* maps.go:110-111 "never lose writes".
UpdateNoLostWrite == cnt = Cardinality(updDone)
\* maps.go:97 Take "gets an item and then deletes it": one winner.
TakeAtMostOnce == Cardinality(takers) <= 1
\* What exactly-once callers would need; maps.go:81-85 says it does NOT hold.
GetOrSetSingleValue ==
  \A p, q \in Procs : gpc[p] = "done" /\ gpc[q] = "done" => ret[p] = ret[q]
\* A reader seeing Version()=v sees at least v Sets (true) ...
VersionNotAhead == vver <= vmap
\* ... but map content can be newer than Version() (versionedmap.go:28-29).
VersionMatchesContent == vver = vmap
====
