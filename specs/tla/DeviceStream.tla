---- MODULE DeviceStream ----
\* One device event stream (internal/server/devicestream.go), as-is.
\*
\* Action map:
\*   Emit          runStream loop body, devicestream.go:542-574
\*                 (waitCredit 607-631, remember 496-511, sent++ 571)
\*   Ack(q, c)     onAck, devicestream.go:392-415
\*   Resume(a, c)  openStream resume path -> resume, releaseLocked
\*   Heartbeat     watch tick (skipped once reason is set, DEV-3 fix)
\*   WatchEnd      watch revoked/idle -> end, devicestream.go:646-648,660-663
\*   CreditTimeout waitCredit expiry -> end, devicestream.go:620-624
\*   Unsub         onUnsub -> end(closed), devicestream.go:376-378
\*   EOF           handler finished (pw.Close), scanner loop exits 541
\*   Finish        deferred finish (end frame), devicestream.go:578-602
\*   CloseStream   spawn wrapper defer closeStream -> end -> cancel,
\*                 devicestream.go:318-321,417-436
\*
\* Abstracted: NATS is a reliable ordered log `pub` (loss is modelled only
\* by the device asking to resume); timers fire nondeterministically; the
\* byte bound of the ring (maxRingBytes) is ignored; session filtering,
\* frame encoding errors and multiple streams/devices are omitted.
\* Real defaults: ring=512, maxStreamCredit=1024 (constants scaled down).
EXTENDS Integers, Sequences, FiniteSets

CONSTANTS Ring, MaxCredit, MaxSeq

VARIABLES sent, acked, credit, ring, reason, phase, ctxDone, pub, replay

vars == <<sent, acked, credit, ring, reason, phase, ctxDone, pub, replay>>

Credits == 1..MaxCredit
Reasons == {"", "closed", "idle", "credit", "eof"}

TypeOK == /\ sent \in 0..MaxSeq /\ acked \in 0..sent /\ credit \in Credits
          /\ ring \subseteq 0..MaxSeq /\ reason \in Reasons
          /\ phase \in {"loop", "eof", "finished", "closed"}
          /\ ctxDone \in BOOLEAN /\ replay \in 0..MaxSeq

Init == /\ sent = 0 /\ acked = 0 /\ credit \in Credits /\ ring = {}
        /\ reason = "" /\ phase = "loop" /\ ctxDone = FALSE
        /\ pub = <<>> /\ replay = 0

Keep(r) == IF Cardinality(r) > Ring
           THEN {q \in r : q > (CHOOSE m \in r : \A n \in r : m <= n)}
           ELSE r

\* end(reason): first reason wins, then cancel.
EndWith(r) == /\ reason' = IF reason = "" THEN r ELSE reason
              /\ ctxDone' = TRUE

\* waitCredit window: credit capped at the ring size (DEV-1 fix).
Window == IF credit < Ring THEN credit ELSE Ring

Emit == /\ phase = "loop" /\ reason = "" /\ ~ctxDone
        /\ sent < MaxSeq /\ sent - acked < Window
        /\ ring' = Keep(ring \cup {sent})
        /\ pub' = Append(pub, <<"ev", sent>>)
        /\ sent' = sent + 1
        /\ UNCHANGED <<acked, credit, reason, phase, ctxDone, replay>>

Ack(q, c) == /\ phase # "closed"
             /\ acked' = IF q >= acked /\ q < sent THEN q + 1 ELSE acked
             /\ credit' = c
             /\ replay' = 0
             /\ UNCHANGED <<sent, ring, reason, phase, ctxDone, pub>>

\* A resume publishes buffered frames only as far as the new window
\* (releaseLocked, DEV-2 fix); acks release the rest.
ReplayN(a, c) == LET n == Cardinality({q \in ring : q > a})
                     w == IF c < Ring THEN c ELSE Ring
                 IN IF n < w THEN n ELSE w
ReplaySeq(a, c) == [i \in 1..ReplayN(a, c) |-> <<"ev", a + i>>]

Resume(a, c) == /\ phase # "closed" /\ reason = ""
                /\ a >= -1 /\ a < sent
                /\ a + 1 >= sent - Cardinality(ring)
                /\ pub' = pub \o ReplaySeq(a, c)
                /\ replay' = ReplayN(a, c)
                /\ acked' = IF acked > a + 1 THEN acked ELSE a + 1
                /\ credit' = c
                /\ UNCHANGED <<sent, ring, reason, phase, ctxDone>>

Heartbeat == /\ ~ctxDone /\ reason = ""
             /\ pub' = Append(pub, <<"hb", 0>>)
             /\ UNCHANGED <<sent, acked, credit, ring, reason, phase, ctxDone, replay>>

WatchEnd == /\ ~ctxDone /\ EndWith("idle")
            /\ UNCHANGED <<sent, acked, credit, ring, phase, pub, replay>>

CreditTimeout == /\ phase = "loop" /\ sent - acked >= Window /\ reason = ""
                 /\ EndWith("credit")
                 /\ UNCHANGED <<sent, acked, credit, ring, phase, pub, replay>>

Unsub == /\ phase # "closed" /\ EndWith("closed")
         /\ UNCHANGED <<sent, acked, credit, ring, phase, pub, replay>>

EOF == /\ phase = "loop" /\ phase' = "eof"
       /\ UNCHANGED <<sent, acked, credit, ring, reason, ctxDone, pub, replay>>

Finish == /\ phase = "eof" \/ (phase = "loop" /\ (reason # "" \/ ctxDone))
          /\ phase' = "finished"
          /\ reason' = IF reason = "" THEN "eof" ELSE reason
          /\ pub' = Append(pub, <<"end", 0>>)
          /\ UNCHANGED <<sent, acked, credit, ring, ctxDone, replay>>

CloseStream == /\ phase = "finished" /\ phase' = "closed"
               /\ EndWith("closed")
               /\ UNCHANGED <<sent, acked, credit, ring, pub, replay>>

Next == \/ Emit \/ Heartbeat \/ WatchEnd \/ CreditTimeout \/ Unsub
        \/ EOF \/ Finish \/ CloseStream
        \/ \E q \in 0..MaxSeq, c \in Credits : Ack(q, c)
        \/ \E a \in -1..MaxSeq, c \in Credits : Resume(a, c)

Spec == Init /\ [][Next]_vars

\* "the last tune.ring frames are kept so a device that lost some can
\* resume": every frame sent but not yet acknowledged is resumable.
UnackedResumable == \A q \in acked..(sent - 1) : q \in ring

\* "always ends with an end frame": nothing follows the end frame.
EndIsLast == \A i \in 1..Len(pub) : pub[i][1] = "end" => i = Len(pub)

\* Credit bounds unacknowledged frames; a resume replays frames "treated
\* as unacked", so a replay must fit the credit granted with it.
ReplayWithinCredit == replay <= credit

Bound == Len(pub) <= 6
====
