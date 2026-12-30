---- MODULE DeviceBridgeGate ----
\* Device listener gate, gated HTTP listener and device port
\* advertisement, as-is.
\*
\* Action map (paths relative to internal/):
\*   Kick            listenerGate.Kick (buffered 1, drop when full),
\*                   server/gate.go:57-64; callers pairing.go kickGate
\*   Wake            run select on kick/timer, server/gate.go:67-80
\*   Reconcile       reconcile: Start when wanted and not Running, Stop
\*                   when unwanted and Running; failed Start arms retry,
\*                   server/gate.go:94-110
\*   Start           httpListener.start (backoff, bind, spawn serve),
\*                   server/gate.go:169-215
\*   Crash           serve goroutine exits unexpectedly: clear if owned,
\*                   failedAt, onDown(kick), onChange(markAdvertise),
\*                   server/gate.go:191-212
\*   BackoffExpires  time.Since(failedAt) >= backoff, server/gate.go:181
\*   Stop            httpListener.Stop, server/gate.go:236-258
\*   GateExit        ctx done -> deferred Stop of every listener,
\*                   server/gate.go:68-72
\*   AdvWake/AdvRun  advertiseLoop dirty/retry, deviceRecord reads Addr,
\*                   AdvertiseDevice (may fail -> retry),
\*                   server/deviceports.go:43-88,122-133
\*   SetWant         offer created/expired or device paired (want()).
\*
\* Abstracted: one listener (client; the ws listener in wsproxy.go
\* follows the same contract), addresses are just bound/idle, interface
\* rescans, the store/push split of AdvertiseDevice (any failure retries),
\* timers fire nondeterministically, graceful drain of old servers.
EXTENDS Integers

CONSTANTS MaxEvents

VARIABLES want, kick, gpc, gateUp, hs, serving, failed, retryArmed,
          dirty, stored, advRetry, events

vars == <<want, kick, gpc, gateUp, hs, serving, failed, retryArmed,
          dirty, stored, advRetry, events>>

Bound == hs

Init == /\ want \in BOOLEAN /\ kick = TRUE /\ gpc = "wait" /\ gateUp = TRUE
        /\ hs = FALSE /\ serving = FALSE /\ failed = FALSE
        /\ retryArmed = FALSE /\ dirty = FALSE /\ stored = FALSE
        /\ advRetry = FALSE /\ events = 0

Budget == events < MaxEvents
Tick == events' = events + 1

SetWant == /\ Budget /\ gateUp /\ want' = ~want /\ kick' = TRUE /\ Tick
           /\ UNCHANGED <<gpc, gateUp, hs, serving, failed, retryArmed,
                dirty, stored, advRetry>>

Wake == /\ gateUp /\ gpc = "wait" /\ (kick \/ retryArmed)
        /\ gpc' = "recon"
        /\ IF kick THEN kick' = FALSE /\ UNCHANGED retryArmed
                   ELSE retryArmed' = FALSE /\ UNCHANGED kick
        /\ UNCHANGED <<want, gateUp, hs, serving, failed, dirty, stored,
             advRetry, events>>

Reconcile ==
  /\ gateUp /\ gpc = "recon" /\ gpc' = "wait"
  /\ CASE want /\ ~hs /\ failed ->          \* errBackoff
            retryArmed' = TRUE /\ UNCHANGED <<hs, serving, dirty>>
       [] want /\ ~hs /\ ~failed ->         \* bind ok (bind errors elided)
            hs' = TRUE /\ serving' = TRUE /\ dirty' = TRUE
            /\ UNCHANGED retryArmed
       [] ~want /\ hs ->                    \* Stop
            hs' = FALSE /\ serving' = FALSE /\ dirty' = TRUE
            /\ UNCHANGED retryArmed
       [] OTHER -> UNCHANGED <<hs, serving, dirty, retryArmed>>
  /\ UNCHANGED <<want, kick, gateUp, failed, stored, advRetry, events>>

Crash == /\ Budget /\ serving /\ hs
         /\ hs' = FALSE /\ serving' = FALSE /\ failed' = TRUE
         /\ kick' = TRUE /\ dirty' = TRUE /\ Tick
         /\ UNCHANGED <<want, gpc, gateUp, retryArmed, stored, advRetry>>

BackoffExpires == /\ failed /\ failed' = FALSE
                  /\ UNCHANGED <<want, kick, gpc, gateUp, hs, serving,
                       retryArmed, dirty, stored, advRetry, events>>

GateExit == /\ Budget /\ gateUp /\ gpc = "wait" /\ gateUp' = FALSE /\ Tick
            /\ IF hs THEN hs' = FALSE /\ serving' = FALSE /\ dirty' = TRUE
                     ELSE UNCHANGED <<hs, serving, dirty>>
            /\ UNCHANGED <<want, kick, gpc, failed, retryArmed, stored,
                 advRetry>>

\* advertiseLoop: one iteration reads the current record and stores it,
\* or fails and arms its retry timer.
AdvRun == /\ dirty \/ advRetry
          /\ dirty' = FALSE /\ advRetry' = FALSE
          /\ stored' = Bound
          /\ UNCHANGED <<want, kick, gpc, gateUp, hs, serving, failed,
               retryArmed, events>>

AdvFail == /\ Budget /\ (dirty \/ advRetry)
           /\ dirty' = FALSE /\ advRetry' = TRUE /\ Tick
           /\ UNCHANGED <<want, kick, gpc, gateUp, hs, serving, failed,
                retryArmed, stored>>

Next == SetWant \/ Wake \/ Reconcile \/ Crash \/ BackoffExpires
        \/ GateExit \/ AdvRun \/ AdvFail

Spec == Init /\ [][Next]_vars
        /\ WF_vars(Wake) /\ WF_vars(Reconcile) /\ WF_vars(BackoffExpires)
        /\ WF_vars(AdvRun)

TypeOK == events \in 0..MaxEvents /\ gpc \in {"wait", "recon"}

\* gate.go:41 "a listener is never bound twice or left bound".
NotLeftBound == ~gateUp => ~hs
ServerMatchesHandle == serving = hs

\* While the gate runs, the listener converges to want().
GateConverges == <>[](gateUp => hs = want)

\* The stored advertisement eventually matches the listener
\* (deviceports.go:29-33 markAdvertise coalescing loses no change).
AdvertConverges == <>[](stored = Bound)
====
