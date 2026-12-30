---- MODULE UtilDiscoverPool ----
(***************************************************************************)
(* As-is model of sessionimport.discoverCandidates' worker pool.           *)
(*                                                                         *)
(* Action -> Go code (sessionimport/discover.go):                          *)
(*  Feed          :108-110 unbuffered jobs <- path (rendezvous with Recv)  *)
(*  Cancel        ctx.Done() fires (any time)                              *)
(*  FeedStop      :111-112 select picks ctx.Done, return; :107 close(jobs) *)
(*  FeedClose     :107 deferred close(jobs) after the loop                 *)
(*  WorkerProcess :99-102 h.discover + results <- (buffer len(paths),      *)
(*                never blocks); ok/fail nondeterministic                  *)
(*  WorkerExit    :98 range jobs ends on close; :97 wait.Done              *)
(*  Closer        :116-119 wait.Wait(); close(results)                     *)
(*  Collect/End   :121-124 range results                                   *)
(*                                                                         *)
(* Abstracted: GOMAXPROCS (W workers given), candidate contents, sort.     *)
(* Feed is modelled as an atomic hand-off to an idle worker; when ctx is   *)
(* done and a worker is ready the select may still pick the send (Go's     *)
(* random select), so both are enabled.                                    *)
(***************************************************************************)
EXTENDS Naturals, Sequences

CONSTANTS N, W

VARIABLES next, cancelled, jobsClosed, wpc, results, resClosed, collected, cdone

vars == <<next, cancelled, jobsClosed, wpc, results, resClosed, collected, cdone>>
Workers == 1..W

Init == next = 1 /\ cancelled = FALSE /\ jobsClosed = FALSE
  /\ wpc = [w \in Workers |-> "idle"] /\ results = 0 /\ resClosed = FALSE
  /\ collected = 0 /\ cdone = FALSE

Feed(w) == ~jobsClosed /\ next <= N /\ wpc[w] = "idle"
  /\ wpc' = [wpc EXCEPT ![w] = "busy"] /\ next' = next + 1
  /\ UNCHANGED <<cancelled, jobsClosed, results, resClosed, collected, cdone>>
Cancel == ~cancelled /\ cancelled' = TRUE
  /\ UNCHANGED <<next, jobsClosed, wpc, results, resClosed, collected, cdone>>
FeedStop == ~jobsClosed /\ cancelled /\ next <= N /\ jobsClosed' = TRUE
  /\ UNCHANGED <<next, cancelled, wpc, results, resClosed, collected, cdone>>
FeedClose == ~jobsClosed /\ next > N /\ jobsClosed' = TRUE
  /\ UNCHANGED <<next, cancelled, wpc, results, resClosed, collected, cdone>>
WorkerProcess(w) == wpc[w] = "busy" /\ wpc' = [wpc EXCEPT ![w] = "idle"]
  /\ \/ results' = results + 1
     \/ UNCHANGED results
  /\ UNCHANGED <<next, cancelled, jobsClosed, resClosed, collected, cdone>>
WorkerExit(w) == wpc[w] = "idle" /\ jobsClosed /\ wpc' = [wpc EXCEPT ![w] = "exited"]
  /\ UNCHANGED <<next, cancelled, jobsClosed, results, resClosed, collected, cdone>>
Closer == ~resClosed /\ \A w \in Workers : wpc[w] = "exited"
  /\ resClosed' = TRUE
  /\ UNCHANGED <<next, cancelled, jobsClosed, wpc, results, collected, cdone>>
Collect == collected < results /\ collected' = collected + 1
  /\ UNCHANGED <<next, cancelled, jobsClosed, wpc, results, resClosed, cdone>>
End == ~cdone /\ resClosed /\ collected = results /\ cdone' = TRUE
  /\ UNCHANGED <<next, cancelled, jobsClosed, wpc, results, resClosed, collected>>

Next == Cancel \/ Closer \/ FeedStop \/ FeedClose \/ Collect \/ End
  \/ \E w \in Workers : Feed(w) \/ WorkerProcess(w) \/ WorkerExit(w)

Spec == Init /\ [][Next]_vars /\ WF_vars(FeedStop \/ FeedClose \/ Collect \/ End \/ Closer
          \/ \E w \in Workers : Feed(w) \/ WorkerProcess(w) \/ WorkerExit(w))

TypeOK == results <= N /\ collected <= results
\* Buffer len(paths) means a worker send can never block.
ResultsFit == results <= N
\* No result is lost: when collection ends every produced result was read.
NoLostResult == cdone => collected = results
\* Uncancelled runs process every path.
AllProcessed == cdone /\ ~cancelled => next = N + 1
Terminates == <>cdone
====
