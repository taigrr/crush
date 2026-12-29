---- MODULE UISessionSwitch ----
(***************************************************************************)
(* TUI session switching while message events stream (internal/ui/model). *)
(*                                                                         *)
(* Action -> Go mapping                                                    *)
(*   Select(s)     UI.loadSession, ui/model/session.go:93-117. With a     *)
(*                 cached bundle it returns a cmd yielding loadSessionMsg *)
(*                 built from the cache (no bundle field, so no re-put);  *)
(*                 otherwise a cmd that calls fetchSession. Cmds run      *)
(*                 concurrently (tea.Batch), results arrive in any order. *)
(*   Fetch(r)      fetchSession -> Workspace.SessionBundle snapshot,       *)
(*                 ui/model/session.go:146-163 (runs off Update).          *)
(*   Apply(r)      update.go:177 -> handleLoadSession -> applySessionLoad, *)
(*                 ui/model/session_messages.go:46-93: m.session = msg,    *)
(*                 setSessionMessagesWith(snapshot), and for fetched       *)
(*                 results bundles.put(id, bundle) (line 66-68). No        *)
(*                 sequence/generation check against the latest Select.   *)
(*   Produce(s)    agent persists a new message; pubsub event queued      *)
(*                 (FIFO) toward the TUI.                                  *)
(*   Event         update.go:283-322: bundles.invalidate(sid); if sid ==   *)
(*                 m.session.ID appendSessionMessage, else treated as a    *)
(*                 child-session message (dropped for the visible chat).  *)
(*                                                                         *)
(* Abstracted: previews, child sessions, Updated/Deleted events (Created   *)
(* only), message content, errors from SessionBundle, worktrees, LSPs.    *)
(* Messages are modelled as ids 1..cnt[s] per session.                     *)
(***************************************************************************)
EXTENDS Naturals, Sequences, FiniteSets

CONSTANTS Sessions, MaxMsgs, MaxSel

NoCache == 99

VARIABLES cnt,      \* server: number of persisted messages per session
          shown,    \* m.session.ID ("none" before first load)
          chat,     \* set of message ids in the visible chat
          cache,    \* bundles cache: snapshot count or NoCache
          lastSel,  \* session the user selected most recently
          nsel,     \* number of selections made (bound)
          fetches,  \* outstanding fetch cmds: set of [id, s]
          results,  \* completed cmds awaiting Update: set of [id,s,snap,put]
          events,   \* FIFO of pubsub message events <<s, msgid>>
          inv       \* bundleCache.gens: invalidations per session

vars == <<cnt, shown, chat, cache, lastSel, nsel, fetches, results, events, inv>>

Init == /\ cnt = [s \in Sessions |-> 0]
        /\ shown = "none"
        /\ chat = {}
        /\ cache = [s \in Sessions |-> NoCache]
        /\ lastSel = "none"
        /\ nsel = 0
        /\ fetches = {}
        /\ results = {}
        /\ events = <<>>
        /\ inv = [s \in Sessions |-> 0]

Select(s) ==
  /\ nsel < MaxSel
  /\ nsel' = nsel + 1
  /\ lastSel' = s
  /\ IF cache[s] # NoCache
       THEN /\ results' = results \cup
                 {[id |-> nsel, s |-> s, snap |-> cache[s], put |-> FALSE, g |-> inv[s]]}
            /\ UNCHANGED fetches
       ELSE /\ fetches' = fetches \cup {[id |-> nsel, s |-> s, g |-> inv[s]]}
            /\ UNCHANGED results
  /\ UNCHANGED <<cnt, shown, chat, cache, events, inv>>

Fetch(f) ==
  /\ fetches' = fetches \ {f}
  /\ results' = results \cup
       {[id |-> f.id, s |-> f.s, snap |-> cnt[f.s], put |-> TRUE, g |-> f.g]}
  /\ UNCHANGED <<cnt, shown, chat, cache, lastSel, nsel, events, inv>>

\* loadSessionMsg carries seq; results of superseded loads are dropped
\* (UI-1 fix, session_messages.go handleLoadSession). A fetched bundle is
\* cached only if the session was not invalidated since the load started
\* (UI-3 fix, bundleCache.putIfFresh).
Apply(r) ==
  /\ results' = results \ {r}
  /\ IF r.id = nsel - 1
       THEN /\ shown' = r.s
            /\ chat' = 1..r.snap
            /\ cache' = IF r.put /\ r.g = inv[r.s] THEN [cache EXCEPT ![r.s] = r.snap] ELSE cache
            \* UI-2 fix: a snapshot invalidated in flight triggers a refetch
            \* (applySessionLoad -> loadSession), a new latest load.
            /\ IF r.g # inv[r.s]
                 THEN fetches' = fetches \cup {[id |-> nsel, s |-> r.s, g |-> inv[r.s]]}
                      /\ nsel' = nsel + 1
                 ELSE UNCHANGED <<fetches, nsel>>
       ELSE UNCHANGED <<shown, chat, cache, fetches, nsel>>
  /\ UNCHANGED <<cnt, lastSel, events, inv>>

TotalMsgs == LET F[S \in SUBSET Sessions] ==
                   IF S = {} THEN 0
                   ELSE LET x == CHOOSE x \in S : TRUE IN cnt[x] + F[S \ {x}]
             IN F[Sessions]

Produce(s) ==
  /\ TotalMsgs < MaxMsgs
  /\ cnt' = [cnt EXCEPT ![s] = @ + 1]
  /\ events' = Append(events, <<s, cnt[s] + 1>>)
  /\ UNCHANGED <<shown, chat, cache, lastSel, nsel, fetches, results, inv>>

Event ==
  /\ events # <<>>
  /\ LET e == Head(events) IN
       /\ cache' = [cache EXCEPT ![e[1]] = NoCache]
       /\ inv' = [inv EXCEPT ![e[1]] = @ + 1]
       /\ chat' = IF shown = e[1] THEN chat \cup {e[2]} ELSE chat
  /\ events' = Tail(events)
  /\ UNCHANGED <<cnt, shown, lastSel, nsel, fetches, results>>

Next == \/ \E s \in Sessions : Select(s) \/ Produce(s)
        \/ \E f \in fetches : Fetch(f)
        \/ \E r \in results : Apply(r)
        \/ Event

Spec == Init /\ [][Next]_vars

\* Nothing in flight: every cmd and event has been handled by Update.
Quiet == fetches = {} /\ results = {} /\ events = <<>>

\* The chat shows the session the user picked last (claimed by the
\* "switch to session" UX; loadSessionMsg carries no generation).
ShownIsLastSelected == Quiet => shown = lastSel

\* Once events drain, the visible chat has every persisted message.
ChatComplete == (Quiet /\ shown \in Sessions) => chat = 1..cnt[shown]

\* bundles cache is invalidated on every event (update.go:232,284), so a
\* cached bundle should never be older than the server.
CacheFresh == Quiet => \A s \in Sessions :
                 cache[s] = NoCache \/ cache[s] = cnt[s]
====
