---- MODULE OAuthSavingToken ----
(***************************************************************************)
(* Concurrent Token() calls on the MCP savingTokenSource that persists    *)
(* refreshed tokens.                                                       *)
(*                                                                         *)
(* Action -> Go code:                                                      *)
(*   Fetch(p)   tok, err := s.src.Token(): the wrapped oauth2 reuse source *)
(*              returns the current token, refreshing it first when it     *)
(*              expired (oauth/mcp/savingtokensource.go:51, built at       *)
(*              oauth/mcp/handler.go:159-164, 219-222)                     *)
(*   Compare(p) under s.mu: changed := fields differ; record tok as last  *)
(*              (oauth/mcp/savingtokensource.go:56-69)                    *)
(*   Save(p)    s.saver -> Handler.persist sets cachedToken and calls     *)
(*              onTokenRefresh, still under s.mu (Fetch..Save is one      *)
(*              critical section)                                          *)
(*              (oauth/mcp/savingtokensource.go:70-72,                    *)
(*              oauth/mcp/handler.go:320-347)                              *)
(*                                                                         *)
(* Abstractions: a token is its version k (higher = newer). src.Token is  *)
(* atomic (the reuse source holds its own mutex). persist is one atomic    *)
(* write of disk/cachedToken. Errors omitted; one call per proc.          *)
(***************************************************************************)
EXTENDS Naturals
CONSTANTS Procs, MaxVer
VARIABLES srcVer, last, pc, got, chg, disk, saves
vars == <<srcVer, last, pc, got, chg, disk, saves>>

Init == srcVer = 0 /\ last = 0 /\ disk = 0
     /\ pc = [p \in Procs |-> "fetch"] /\ got = [p \in Procs |-> 0]
     /\ chg = [p \in Procs |-> FALSE] /\ saves = [k \in 0..MaxVer |-> 0]

\* The fixed code holds s.mu from src.Token through the save, so a call may
\* only start while no other call is between Fetch and Save.
Busy == \E q \in Procs : pc[q] \in {"cmp", "save"}

Fetch(p) == pc[p] = "fetch" /\ ~Busy
     /\ \E v \in {srcVer, srcVer + 1} : v <= MaxVer /\ srcVer' = v
                                          /\ got' = [got EXCEPT ![p] = v]
     /\ pc' = [pc EXCEPT ![p] = "cmp"]
     /\ UNCHANGED <<last, chg, disk, saves>>

Compare(p) == pc[p] = "cmp"
     /\ chg' = [chg EXCEPT ![p] = (last # got[p])]
     /\ last' = got[p]
     /\ pc' = [pc EXCEPT ![p] = "save"]
     /\ UNCHANGED <<srcVer, got, disk, saves>>

Save(p) == pc[p] = "save"
     /\ disk' = (IF chg[p] THEN got[p] ELSE disk)
     /\ saves' = (IF chg[p] THEN [saves EXCEPT ![got[p]] = @ + 1] ELSE saves)
     /\ pc' = [pc EXCEPT ![p] = "done"]
     /\ UNCHANGED <<srcVer, last, got, chg>>

Next == \E p \in Procs : Fetch(p) \/ Compare(p) \/ Save(p)
Spec == Init /\ [][Next]_vars

\* Each refreshed token is written exactly once (at most once here).
SavedOnce == \A k \in 0..MaxVer : saves[k] <= 1

\* Once every call returned, disk holds the newest token the source issued.
NoOlderOverwrite == (\A p \in Procs : pc[p] = "done") => disk = srcVer

\* The in-memory "last seen" token never moves backwards.
LastMonotone == [][last' >= last]_last
====
