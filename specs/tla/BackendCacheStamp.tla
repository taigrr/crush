---- MODULE BackendCacheStamp ----
(***************************************************************************)
(* As-is model of the stamp-then-read caches: the detached-workspace peek *)
(* cache and the checkpoint gitignore cache. One cached key, concurrent   *)
(* loaders, and a writer changing the underlying files.                   *)
(*                                                                         *)
(* Action -> Go code:                                                      *)
(*  Start     backend/peek_cache.go:71-74,86-89 (get/overviews enter       *)
(*            guarded); checkpoint/ignorecache.go:171-176 readIgnorePatterns*)
(*  Stamp     peek_cache.go:103-111 dbStamp then hit when stamps match;    *)
(*            ignorecache.go:176-179 Load + e.fresh() (stats all match)    *)
(*  Read      peek_cache.go:113-120 peek(ctx, dataDir) reads the database  *)
(*            after the stamp; ignorecache.go:202-227 walk/readFile record *)
(*            each stat before (or at open of) the content they cover.     *)
(*  Store     peek_cache.go:121-128 put; ignorecache.go:189-190 Store      *)
(*  Fail      peek_cache.go:93-100 overviews on error returns the previous *)
(*            entry, flagged stale (staleSince set).                       *)
(*  Write     another process writes crush.db / a .gitignore changes: the  *)
(*            stamp (mtime, size, shm header / stat fingerprint) changes.  *)
(*                                                                         *)
(* Abstracted: the stamp is a perfect function of the version (the code    *)
(* claims this, peek_cache.go:52-56; coarse mtimes are out of scope);     *)
(* the stallGuard serialization of peek loads (BackendCacheStallGuard) is *)
(* dropped, which only adds interleavings (the ignore cache has none);    *)
(* LRU eviction; data contents beyond their version.                      *)
(***************************************************************************)
EXTENDS Naturals

CONSTANTS Loaders, MaxVer, NoVal

VARIABLES ver, cstamp, cdata, pc, st, dat, sv, ret, stale

vars == <<ver, cstamp, cdata, pc, st, dat, sv, ret, stale>>

TypeOK ==
  /\ ver \in 0..MaxVer
  /\ pc \in [Loaders -> {"idle", "stamp", "read", "store", "done"}]

Init ==
  /\ ver = 0 /\ cstamp = NoVal /\ cdata = NoVal
  /\ pc = [l \in Loaders |-> "idle"]
  /\ st = [l \in Loaders |-> 0] /\ dat = [l \in Loaders |-> 0]
  /\ sv = [l \in Loaders |-> 0] /\ ret = [l \in Loaders |-> NoVal]
  /\ stale = [l \in Loaders |-> FALSE]

Start(l) == pc[l] = "idle" /\ pc' = [pc EXCEPT ![l] = "stamp"] /\ sv' = [sv EXCEPT ![l] = ver]
            /\ UNCHANGED <<ver, cstamp, cdata, st, dat, ret, stale>>

Stamp(l) ==
  /\ pc[l] = "stamp" /\ st' = [st EXCEPT ![l] = ver]
  /\ IF cstamp = ver
     THEN pc' = [pc EXCEPT ![l] = "done"] /\ ret' = [ret EXCEPT ![l] = cdata]
     ELSE pc' = [pc EXCEPT ![l] = "read"] /\ UNCHANGED ret
  /\ UNCHANGED <<ver, cstamp, cdata, dat, sv, stale>>

Read(l) == pc[l] = "read" /\ dat' = [dat EXCEPT ![l] = ver] /\ pc' = [pc EXCEPT ![l] = "store"]
           /\ UNCHANGED <<ver, cstamp, cdata, st, sv, ret, stale>>

Store(l) ==
  /\ pc[l] = "store" /\ cstamp' = st[l] /\ cdata' = dat[l]
  /\ pc' = [pc EXCEPT ![l] = "done"] /\ ret' = [ret EXCEPT ![l] = dat[l]]
  /\ UNCHANGED <<ver, st, dat, sv, stale>>

Fail(l) ==
  /\ pc[l] = "read" /\ cdata # NoVal
  /\ pc' = [pc EXCEPT ![l] = "done"] /\ ret' = [ret EXCEPT ![l] = cdata]
  /\ stale' = [stale EXCEPT ![l] = TRUE]
  /\ UNCHANGED <<ver, cstamp, cdata, st, dat, sv>>

Write == ver < MaxVer /\ ver' = ver + 1 /\ UNCHANGED <<cstamp, cdata, pc, st, dat, sv, ret, stale>>

Next == Write \/ \E l \in Loaders : Start(l) \/ Stamp(l) \/ Read(l) \/ Store(l) \/ Fail(l)

Spec == Init /\ [][Next]_vars

\* A listing not flagged stale reflects every write before the call.
Fresh == \A l \in Loaders : pc[l] = "done" /\ ~stale[l] => ret[l] >= sv[l]

\* The cached data is never older than the stamp it is filed under.
EntrySound == cdata # NoVal => cdata >= cstamp
====
