---- MODULE UtilMarkdownLock ----
(***************************************************************************)
(* As-is model of the per-renderer mutex registry vs. cache invalidation.  *)
(*                                                                         *)
(* Action -> Go code:                                                      *)
(*  Fetch(g)      ui/common/markdown.go MarkdownRenderer: under mdCacheMu  *)
(*                returns cached renderer r (one renderer, epoch 0).       *)
(*  LockLookup(g) ui/common/markdown.go:130-139 LockMarkdownRenderer:      *)
(*                under rendererLocksMu return rendererLocks[r] or mint a  *)
(*                fresh mutex for r.                                       *)
(*  Acquire(g)    mu.Lock() by the caller (ui/chat/assistant.go:447,       *)
(*                user.go:152, tools.go:1199, streaming_markdown.go:65).   *)
(*  Release(g)    mu.Unlock() after Render.                                *)
(*  Invalidate    ui/common/markdown.go:91-102 (from ui/model/theme.go:23) *)
(*                clears mdCache and rendererLocks.                        *)
(*                                                                         *)
(* Abstracted: widths/quiet cache, renderer contents. Mutexes are minted   *)
(* ids 1..; only the old renderer r matters since that is the one two      *)
(* goroutines could share across an invalidation.                          *)
(***************************************************************************)
EXTENDS Naturals

CONSTANT Gs

VARIABLES pc, locks, nextMu, held, mine, inval

vars == <<pc, locks, nextMu, held, mine, inval>>
NoMu == 0

Init == pc = [g \in Gs |-> "idle"] /\ locks = NoMu /\ nextMu = 1
  /\ held = {} /\ mine = [g \in Gs |-> NoMu] /\ inval = FALSE

Fetch(g) == ~inval /\ pc[g] = "idle" /\ pc' = [pc EXCEPT ![g] = "lookup"]
  /\ UNCHANGED <<locks, nextMu, held, mine, inval>>
LockLookup(g) == pc[g] = "lookup"
  /\ (IF locks # NoMu
     THEN mine' = [mine EXCEPT ![g] = locks] /\ UNCHANGED <<locks, nextMu>>
     ELSE /\ locks' = nextMu /\ nextMu' = nextMu + 1
          /\ mine' = [mine EXCEPT ![g] = nextMu])
  /\ pc' = [pc EXCEPT ![g] = "acquire"] /\ UNCHANGED <<held, inval>>
Acquire(g) == pc[g] = "acquire" /\ mine[g] \notin held
  /\ held' = held \cup {mine[g]} /\ pc' = [pc EXCEPT ![g] = "render"]
  /\ UNCHANGED <<locks, nextMu, mine, inval>>
Release(g) == pc[g] = "render" /\ held' = held \ {mine[g]}
  /\ pc' = [pc EXCEPT ![g] = "done"] /\ UNCHANGED <<locks, nextMu, mine, inval>>
Invalidate == ~inval /\ inval' = TRUE /\ locks' = NoMu
  /\ UNCHANGED <<pc, nextMu, held, mine>>

Next == Invalidate \/ \E g \in Gs : Fetch(g) \/ LockLookup(g) \/ Acquire(g) \/ Release(g)
Spec == Init /\ [][Next]_vars

\* markdown.go:117-127: the mutex serializes Render calls on a shared
\* renderer; markdown.go:84-86 claims mid-Render holders stay safe.
NoConcurrentRender == \A g, h \in Gs : g # h => ~(pc[g] = "render" /\ pc[h] = "render")
====
