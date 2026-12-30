Model-check a TLA+ specification with the built-in goat checker (TLC-compatible). It explores every reachable state of a finite model and reports invariant violations, deadlocks and liveness failures, with a counterexample trace.

<when_to_use>
Use ONLY when one of these is true:
- the user asks to write, check, debug or explain a TLA+ spec (.tla/.cfg files), or mentions TLA+, TLC, PlusCal or model checking;
- the user asks to formally verify a concurrent or distributed design (a protocol, lock, queue, leader election, cache coherence, retry or failover logic) and agrees to, or asks for, a TLA+ model;
- the user asks whether a recorded execution trace conforms to an existing spec (action conform).
Do NOT use for: ordinary code, unit testing, reviewing or debugging programs, or "is this code correct" questions. A spec checks a model of a design, not the code itself. Never write a TLA+ spec on your own initiative; suggest it and let the user decide.
Before the first use in a session, load the tla-model-checking skill for the workflow.
</when_to_use>

<usage>
- spec: path of the root .tla module; config: its .cfg (default: same name). Other modules it EXTENDS or INSTANCEs are read from the same directory. Write the files first with the write tool.
- action: check (default), validate (parse and bind the config, quick), parse (list definitions), conform (with trace).
- Start with small constants. Checks stop at max_states (default 1,000,000) and timeout_seconds (default 60); both mean nothing was proven.
- Several checks can run at once; each check runs single-threaded and, past one check per core, a check waits for a free slot. The wait counts against the caller, not timeout_seconds.
</usage>

<limits>
- Specs run sandboxed: IOExec, file-writing operators (IOSerialize, Serialize, JsonSerialize, CSVWrite) and IOEnv are unavailable.
- Integers are 32-bit, as in TLC. PlusCal is not translated: translate it first, or write TLA+ directly.
- "No error" holds only for the configured constants and bounds, not in general.
</limits>
