---- MODULE LifecycleHooks ----
\* Covers: hooks/runner.go
(***************************************************************************)
(* Hook runner: parallel execution, timeout/abandon, dedup, aggregation.  *)
(*                                                                         *)
(* Action -> Go code (internal/hooks):                                     *)
(*   Spawn        runner.go:145-150  one goroutine per deduped hook        *)
(*   Dedup        runner.go:124-135  dedupeHooks by command string         *)
(*   ShellExit(h) runner.go:210-223  runShell returns (exit 0/2/49/other)  *)
(*   Timeout(h)   runner.go:225      ctx deadline fires                    *)
(*   Yield(h)     runner.go:227      interpreter yields within grace       *)
(*   Abandon(h)   runner.go:229-237  grace elapses -> DecisionNone         *)
(*   Classify     runner.go:241-295  exit -> Decision/Halt                 *)
(*   Aggregate    runner.go:151-153 + hooks.go:145-209 aggregate()         *)
(*                                                                         *)
(* Abstracted: stdout JSON parsing (exit 0 -> nondet allow/none/deny),    *)
(* reasons/context/updated_input merging, env/payload, matchers.          *)
(* A hung shell that never returns is modelled: Abandon still fires.      *)
(***************************************************************************)
EXTENDS Naturals, FiniteSets, Sequences

HookCmd == <<"a", "b", "a">>

\* HookCmd: config-order sequence of command names (with duplicates).
Deduped == LET F[i \in 0..Len(HookCmd)] ==
                 IF i = 0 THEN <<>>
                 ELSE IF \E j \in 1..Len(F[i-1]) : F[i-1][j] = HookCmd[i]
                      THEN F[i-1] ELSE Append(F[i-1], HookCmd[i])
           IN F[Len(HookCmd)]

Idx == 1..2  \* = 1..Len(Deduped); literal so temporal quantifiers have a constant bound
ASSUME Len(Deduped) = 2

VARIABLES hpc, res, intended, agg, halt, aggDone

vars == <<hpc, res, intended, agg, halt, aggDone>>

Decisions == {"none", "allow", "deny"}

Init ==
  /\ hpc = [h \in Idx |-> "running"]
  /\ res = [h \in Idx |-> "none"]
  /\ intended = [h \in Idx |-> "none"]
  /\ agg = "none" /\ halt = FALSE /\ aggDone = FALSE

\* Outcome the shell would produce: exit2 deny, exit49 deny+halt, exit0 json.
Outcomes == {"exit0none", "exit0allow", "exit0deny", "exit2", "exit49", "other"}
Dec(o) == CASE o \in {"exit2", "exit49", "exit0deny"} -> "deny"
            [] o = "exit0allow" -> "allow"
            [] OTHER -> "none"

ShellExit(h) == hpc[h] \in {"running", "timedout"}
  /\ (\E o \in Outcomes :
       (/\ res' = [res EXCEPT ![h] = IF hpc[h] = "timedout" THEN "none" ELSE o]
        /\ intended' = [intended EXCEPT ![h] = o]))
  /\ hpc' = [hpc EXCEPT ![h] = "done"]
  /\ UNCHANGED <<agg, halt, aggDone>>
  \* A shell that returns after ctx cancel returns an interrupt error
  \* (runner.go:241-248) -> DecisionNone.

Timeout(h) == hpc[h] = "running"
  /\ hpc' = [hpc EXCEPT ![h] = "timedout"]
  /\ UNCHANGED <<res, intended, agg, halt, aggDone>>

Abandon(h) == hpc[h] = "timedout"
  /\ hpc' = [hpc EXCEPT ![h] = "done"]
  /\ res' = [res EXCEPT ![h] = "none"]
  /\ UNCHANGED <<intended, agg, halt, aggDone>>

Fold(seq, f(_,_), init) ==
  LET G[i \in 0..Len(seq)] == IF i = 0 THEN init ELSE f(G[i-1], seq[i])
  IN G[Len(seq)]

Combine(a, d) == IF d = "deny" THEN "deny"
                 ELSE IF d = "allow" /\ a # "deny" THEN "allow" ELSE a

Aggregate == ~aggDone /\ \A h \in Idx : hpc[h] = "done"
  /\ agg' = Fold([h \in Idx |-> Dec(res[h])], Combine, "none")
  /\ halt' = (\E h \in Idx : res[h] = "exit49")
  /\ aggDone' = TRUE
  /\ UNCHANGED <<hpc, res, intended>>

Next == Aggregate \/ (aggDone /\ UNCHANGED vars)
        \/ \E h \in Idx : ShellExit(h) \/ Timeout(h) \/ Abandon(h)

\* Timeout fires eventually; abandon fires after grace even if shell hangs.
Spec == Init /\ [][Next]_vars /\ WF_vars(Aggregate)
        /\ \A h \in Idx : WF_vars(Timeout(h)) /\ WF_vars(Abandon(h))

\* Deny wins: any completed deny result => aggregate deny.
DenyWins == aggDone => ((\E h \in Idx : Dec(res[h]) = "deny") <=> agg = "deny")
\* Deterministic: result is independent of completion order (it is a pure
\* function of res, checked by comparing against an order-free definition).
Deterministic == aggDone =>
  agg = IF \E h \in Idx : Dec(res[h]) = "deny" THEN "deny"
        ELSE IF \E h \in Idx : Dec(res[h]) = "allow" THEN "allow" ELSE "none"
HaltImpliesDeny == halt => agg = "deny"
DedupUnique == \A i, j \in Idx : i # j => Deduped[i] # Deduped[j]
\* Timed-out hooks never hang the tool call.
Terminates == <>aggDone
\* HOOK-1: intended fail-open, documented in docs/hooks/README.md (Timeouts)
\* and the crush-hooks skill. TimedOutDenyBlocks states the opposite and is
\* violated by design; LifecycleHooksFailOpen.cfg checks FailOpen instead.
\* A hook "answered" if its result is what its shell intended (it beat the
\* timeout). Only answered hooks can deny; timed-out ones count as none.
Answered(h) == res[h] = intended[h]
FailOpen == aggDone =>
  /\ (agg = "deny" <=> \E h \in Idx : Answered(h) /\ Dec(intended[h]) = "deny")
  /\ \A h \in Idx : ~Answered(h) => Dec(res[h]) = "none"
TimedOutDenyBlocks == aggDone =>
  ((\E h \in Idx : Dec(intended[h]) = "deny") => agg = "deny")
====
