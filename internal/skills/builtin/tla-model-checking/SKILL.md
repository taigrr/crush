---
name: tla-model-checking
description:
  Use when the user asks to write, check, debug or explain a TLA+ specification
  (.tla/.cfg files), mentions TLA+, TLC or model checking, wants a concurrent or
  distributed design formally verified with TLA+, or wants a recorded trace
  checked against a spec. Not for verifying ordinary code.
---

# TLA+ Model Checking

Crush has a built-in TLA+ model checker: the `tla` tool (goat, TLC-compatible).
It explores every reachable state of a *finite model* of a design and reports
the first property that fails, with a shortest counterexample.

## When (and when not)

- Use it when the user is working with TLA+ or explicitly wants a design
  formally checked. Typical subjects: locks, queues, leader election, two-phase
  commit, replication, caches, retries, failover, schedulers.
- Do not reach for it to test or review ordinary code. If a design question
  would benefit from a model, *suggest* writing one and wait for the user.
- A passing check means "no violation for these constants". Say so; never
  claim the system is proven correct in general.

## Workflow

1. **Understand the design**: list the processes, shared state and atomic steps
   with the user before writing anything.
2. **Write the spec and config** with the write tool (`Name.tla`, `Name.cfg`
   in the same directory).
3. **`tla` action `validate`**: fixes parse/semantic/config errors quickly,
   and lists variables, actions, invariants and properties.
4. **`tla` action `check` with tiny constants** (2 processes, values 0..2).
   Grow them only after it passes and runs fast.
5. **Read the counterexample**: map each `State n: <Action ...>` step back to
   the design. Decide with the user whether it is a real bug or a modelling
   mistake (missing guard, overly strong invariant, missing fairness).
6. Fix the spec (or the design) and re-check. Report what was checked:
   constants, invariants, properties, state count.

## Spec skeleton

```tla
---- MODULE Lock ----
EXTENDS Naturals, FiniteSets
CONSTANT Procs
VARIABLES holder, waiting

vars == <<holder, waiting>>

TypeOK == holder \in Procs \cup {"none"} /\ waiting \subseteq Procs

Init == holder = "none" /\ waiting = {}

Request(p) == p \notin waiting /\ holder # p
              /\ waiting' = waiting \cup {p} /\ UNCHANGED holder

Acquire(p) == holder = "none" /\ p \in waiting
              /\ holder' = p /\ waiting' = waiting \ {p}

Release(p) == holder = p /\ holder' = "none" /\ UNCHANGED waiting

Next == \E p \in Procs : Request(p) \/ Acquire(p) \/ Release(p)

Spec == Init /\ [][Next]_vars
        /\ \A p \in Procs : SF_vars(Acquire(p)) /\ WF_vars(Release(p))

Mutex == holder \in Procs \cup {"none"}
NoStarvation == \A p \in Procs : p \in waiting ~> holder = p
====
```

```
SPECIFICATION Spec
CONSTANT Procs = {p1, p2}
INVARIANT TypeOK Mutex
PROPERTY NoStarvation
```

Config keywords: `INIT`/`NEXT` or `SPECIFICATION`, `CONSTANT(S)` (`N = 3`,
model values `{p1, p2}`), `INVARIANT(S)`, `PROPERTY`/`PROPERTIES`,
`CONSTRAINT` (bound infinite models), `SYMMETRY`, `VIEW`, `CHECK_DEADLOCK FALSE`.

With only `WF_vars(Acquire(p))`, `NoStarvation` fails: another process can
re-acquire forever while `p` is only intermittently enabled, so it needs strong
fairness, and a holder that never releases needs `WF_vars(Release(p))`. Missing
fairness is the most common cause of liveness counterexamples.

## Keeping models small

- State count grows exponentially with processes and value ranges. Start
  minimal; the tool stops at `max_states` (default 1,000,000) and
  `timeout_seconds` (default 60). Either one means nothing was proven.
- Bound counters and queues: `CONSTRAINT Len(queue) <= 3 /\ clock <= 5`.
- Use model values for identities and `SYMMETRY Perms` with
  `Perms == Permutations(Procs)` (EXTENDS TLC) when processes are
  interchangeable. Symmetry is unsound for liveness; use it for invariants only.
- Avoid enumerating infinite sets (`Nat`, `Int`, `STRING`, `SUBSET Nat`) in
  `Init`, `\E`/`\A` or `CHOOSE`; use finite ranges.

## Reading results

| Status | Meaning | Next step |
|---|---|---|
| `ok` | no violation in this model | report the scope; maybe grow constants |
| `invariant` / `invariant-init` | an invariant fails (in an initial state) | read the trace's last state |
| `deadlock` | a reachable state has no successor | add the missing step, or `no_deadlock` if termination is intended |
| `liveness` | a `PROPERTY` fails; the trace ends in a loop ("Back to state k") | check fairness (`WF_vars`/`SF_vars`) and the property |
| `action-property` | a `[][A]_v` property fails on a step | inspect the last step |
| `error` | evaluation error (message has the location) | fix the expression |
| `setup-error` | parse, semantic or config error | use `validate` |
| `state-limit` | stopped at `max_states` | shrink the model |

## Trace conformance

`tla` action `conform` with `trace` (JSON Lines of
`{"action": "Name", "state": {"var": "TLA+ value", ...}}`) checks whether a
recorded run of the real system is a behaviour of the spec. `hidden: N`
tolerates unlogged steps; `stutter: true` allows snapshots without an action.
Use it to compare an implementation's logs with its design.

## Limits

- Specs run sandboxed: `IOExec*`, file writes (`IOSerialize`, `Serialize`,
  `JsonSerialize`, `CSVWrite`) and `IOEnv` are unavailable.
- Integers are 32-bit, as in TLC. PlusCal is not translated; write TLA+.
- Checks run concurrently up to a per-process limit (half the cores, at least
  4); more wait for a slot. Each check also uses half the cores, so run a
  few at a time rather than dozens.
