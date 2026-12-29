---- MODULE AuthRefresh ----
(***************************************************************************)
(* OAuth token refresh racing other refreshes and config reload.          *)
(*                                                                         *)
(* Action -> Go code:                                                      *)
(*   Enter(p)     coordinator.refreshTokenIfExpired / retryAfterUnauthorized*)
(*                -> ConfigStore.RefreshOAuthToken reads providerConfig    *)
(*                from Config() (agent/coordinator.go:2067-2105,           *)
(*                config/store.go:450-460)                                 *)
(*   Start(p)     take the per-provider refreshMu; return ok if another    *)
(*                refresh changed the in-memory token meanwhile (AUTH-1    *)
(*                fix, config/store.go:466-478)                            *)
(*   Pre(p)       precheckRefresh under lockConfig (s.mu + flock):         *)
(*                adopt unexpired saved token, or take expired saved one   *)
(*                as the exchange input (config/store.go:491-512)          *)
(*   Exch(p)      provider RefreshToken without lock; refresh tokens       *)
(*                rotate, so the old one stops working                     *)
(*                (config/store.go:465-479, oauth/openai/oauth.go:91,      *)
(*                oauth/grok/oauth.go:102)                                 *)
(*   Finish(p)    finishRefresh under lockConfig: adopt newer saved token, *)
(*                else return refreshErr, else write + applyToken          *)
(*                (config/store.go:516-539, 568-582), then                 *)
(*                reloadAfterWrite -> autoReload, skipped when reloadMu is *)
(*                held (store.go:265-272, 955-971)                         *)
(*   RRead        reloadFromDiskLocked: lookupConfigs/loadFromConfigPaths  *)
(*                reads disk, no s.mu (store.go:838-870)                   *)
(*   RStore       s.config.Store(cfg) before setup (store.go:900-907)      *)
(*   RDone/RRollback  configureSelectedModels ok, or failure ->            *)
(*                s.config.Store(oldConfig) (store.go:909-930)             *)
(*   Backend.ReloadConfig / reload_config tool call ReloadFromDisk          *)
(*   (backend/config.go:46-58, agent/tools/reload_config.go:36).            *)
(*                                                                         *)
(* CFG-1 fix: Pre and Finish (incl. its reload) hold reloadMu, so they    *)
(* cannot run while a reload is between RRead and RDone/RRollback.        *)
(*                                                                         *)
(* Abstractions: a token is an integer k carrying refresh token k; token 0 *)
(* is the expired starting token, every issued token is unexpired. Server  *)
(* accepts only the latest refresh token (rotation). mem is the token in   *)
(* the current Config() pointer; applyToken sets it on whatever pointer is *)
(* current. No network/lock errors, one refresh per proc, one reload.      *)
(* sameToken compares both access+refresh, modelled as integer equality.   *)
(***************************************************************************)
EXTENDS Integers
CONSTANTS Procs, EnableReload

VARIABLES disk, mem, server, pc, snap, onDisk, res, rpc, rread, rold, entry, held

vars == <<disk, mem, server, pc, snap, onDisk, res, rpc, rread, rold, entry, held>>

Expired(t) == t = 0

Init == disk = 0 /\ mem = 0 /\ server = 0
     /\ pc = [p \in Procs |-> "idle"] /\ snap = [p \in Procs |-> 0]
     /\ onDisk = [p \in Procs |-> FALSE] /\ res = [p \in Procs |-> -1]
     /\ rpc = (IF EnableReload THEN "idle" ELSE "done")
     /\ rread = 0 /\ rold = 0
     /\ entry = [p \in Procs |-> 0] /\ held = FALSE

R == <<rpc, rread, rold>>

L == <<entry, held>>

Enter(p) == pc[p] = "idle" /\ pc' = [pc EXCEPT ![p] = "wait"]
         /\ entry' = [entry EXCEPT ![p] = mem]
         /\ UNCHANGED <<disk, mem, server, snap, onDisk, res, held>> /\ UNCHANGED R

Start(p) == pc[p] = "wait" /\ ~held /\
   (IF mem # entry[p] THEN
        pc' = [pc EXCEPT ![p] = "ok"] /\ UNCHANGED <<snap, held>>
   ELSE /\ pc' = [pc EXCEPT ![p] = "pre"] /\ held' = TRUE
        /\ snap' = [snap EXCEPT ![p] = mem])
   /\ UNCHANGED <<disk, mem, server, onDisk, res, entry>> /\ UNCHANGED R

Pre(p) == pc[p] = "pre" /\ rpc \in {"idle", "done"} /\
   (IF disk = snap[p] THEN
        /\ onDisk' = [onDisk EXCEPT ![p] = TRUE]
        /\ pc' = [pc EXCEPT ![p] = "exch"] /\ UNCHANGED <<mem, snap, held>>
   ELSE IF ~Expired(disk) THEN
        /\ mem' = disk /\ pc' = [pc EXCEPT ![p] = "ok"]
        /\ UNCHANGED <<onDisk, snap>> /\ held' = FALSE
   ELSE /\ snap' = [snap EXCEPT ![p] = disk]
        /\ onDisk' = [onDisk EXCEPT ![p] = TRUE]
        /\ pc' = [pc EXCEPT ![p] = "exch"] /\ UNCHANGED <<mem, held>>)
   /\ UNCHANGED <<disk, server, res, entry>> /\ UNCHANGED R

Exch(p) == pc[p] = "exch" /\ pc' = [pc EXCEPT ![p] = "fin"]
   /\ (IF snap[p] = server
        THEN server' = server + 1 /\ res' = [res EXCEPT ![p] = server + 1]
        ELSE UNCHANGED server /\ res' = [res EXCEPT ![p] = -1])
   /\ UNCHANGED <<disk, mem, snap, onDisk>> /\ UNCHANGED R /\ UNCHANGED L

Finish(p) == pc[p] = "fin" /\ rpc \in {"idle", "done"} /\
   (IF disk # snap[p] /\ ~Expired(disk) THEN
        mem' = disk /\ pc' = [pc EXCEPT ![p] = "ok"] /\ UNCHANGED disk
   ELSE IF res[p] = -1 THEN
        pc' = [pc EXCEPT ![p] = "err"] /\ UNCHANGED <<disk, mem>>
   ELSE /\ disk' = res[p] /\ pc' = [pc EXCEPT ![p] = "ok"]
        \* applyToken, then autoReload re-reads disk unless reload running
        /\ mem' = res[p])
   /\ held' = FALSE
   /\ UNCHANGED <<server, snap, onDisk, res, entry>> /\ UNCHANGED R

RRead == rpc = "idle" /\ rpc' = "read" /\ rread' = disk
      /\ UNCHANGED <<disk, mem, server, pc, snap, onDisk, res, rold>> /\ UNCHANGED L
RStore == rpc = "read" /\ rpc' = "stored" /\ rold' = mem /\ mem' = rread
      /\ UNCHANGED <<disk, server, pc, snap, onDisk, res, rread>> /\ UNCHANGED L
RDone == rpc = "stored" /\ rpc' = "done"
      /\ UNCHANGED <<disk, mem, server, pc, snap, onDisk, res, rread, rold>> /\ UNCHANGED L
RRollback == rpc = "stored" /\ rpc' = "done" /\ mem' = rold
      /\ UNCHANGED <<disk, server, pc, snap, onDisk, res, rread, rold>> /\ UNCHANGED L

Next == (\E p \in Procs : Enter(p) \/ Start(p) \/ Pre(p) \/ Exch(p) \/ Finish(p))
     \/ RRead \/ RStore \/ RDone \/ RRollback

Spec == Init /\ [][Next]_vars

Quiescent == (\A p \in Procs : pc[p] \in {"ok", "err"}) /\ rpc = "done"

\* RefreshOAuthToken's doc: check saved credentials before and after the
\* exchange so a concurrent refresh is adopted, never failed.
NoSpuriousError == \A p \in Procs : pc[p] # "err"

\* ReloadFromDisk claims to update in-memory config atomically; after all
\* writers and the reload settle, memory should hold the saved token.
QuiescentMemMatchesDisk == Quiescent => mem = disk

\* The in-memory refresh token must still be usable at rest.
QuiescentMemUsable == Quiescent => mem = server
====
