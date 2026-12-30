---- MODULE PairingCreds ----
(***************************************************************************)
(* Cluster credential sync (provider keys / OAuth tokens), PAIR-1 fixed.  *)
(* Peer A has announced its file (content "p", mtime 2). Node B receives  *)
(* it while B's own config writer may edit the file locally (content "e", *)
(* mtime 3, newer than the peer's). B's poll loop announces local edits.  *)
(*                                                                         *)
(* Action -> Go code (paths relative to internal/):                       *)
(*   RecvRead    server/credsync.go:157-166 receive: c.read(), compare    *)
(*               sum and !incoming.After(mod) on the file as read         *)
(*   LocalEdit   config writer (out of scope) rewrites the data config    *)
(*               between receive's read and its write                     *)
(*   RecvWrite   server/credsync.go:167-176 writeAtomic0600 + Chtimes,    *)
(*               after re-checking the file is unchanged     *)
(*   AnnounceB   server/credsync.go:98-113 announce(false) on the 5s tick *)
(*               (loop 118-137): publish only when sum/mtime changed      *)
(*   RecvA       server/credsync.go:149-176 on A: adopt when newer        *)
(* Abstracted: hashes (content id = sum), JSON validation, request/force  *)
(* announces (they only add publishes), write and Chtimes as one step,    *)
(* ReloadAllConfigs, size limits, one edit and one peer message.          *)
(***************************************************************************)
EXTENDS Naturals

VARIABLES fileB, mtB, lastSumB, lastModB, fileA, mtA, pc, edited, toA

vars == <<fileB, mtB, lastSumB, lastModB, fileA, mtA, pc, edited, toA>>

Init == /\ fileB = "o" /\ mtB = 1 /\ lastSumB = "o" /\ lastModB = 1
        /\ fileA = "p" /\ mtA = 2
        /\ pc = "msg" /\ edited = FALSE /\ toA = <<>>

\* B's receive goroutine reads its file and decides to adopt the peer's.
RecvRead == /\ pc = "msg"
            /\ IF fileB # "p" /\ 2 > mtB THEN pc' = "write" ELSE pc' = "done"
            /\ UNCHANGED <<fileB, mtB, lastSumB, lastModB, fileA, mtA, edited, toA>>

\* Fixed: writeAtomic0600's precondition re-reads the file just before the
\* rename and aborts if it changed since RecvRead (modelled atomically; the
\* residual stat-to-rename window is not modelled).
RecvWrite == /\ pc = "write"
             /\ IF fileB = "o" /\ mtB = 1
                  THEN fileB' = "p" /\ mtB' = 2 /\ lastSumB' = "p" /\ lastModB' = 2
                  ELSE UNCHANGED <<fileB, mtB, lastSumB, lastModB>>
             /\ pc' = "done"
             /\ UNCHANGED <<fileA, mtA, edited, toA>>

LocalEdit == /\ ~edited
             /\ edited' = TRUE /\ fileB' = "e" /\ mtB' = 3
             /\ UNCHANGED <<lastSumB, lastModB, fileA, mtA, pc, toA>>

AnnounceB == /\ (fileB # lastSumB \/ mtB # lastModB)
             /\ lastSumB' = fileB /\ lastModB' = mtB
             /\ toA' = <<fileB, mtB>>
             /\ UNCHANGED <<fileB, mtB, fileA, mtA, pc, edited>>

RecvA == /\ toA # <<>>
         /\ IF toA[1] # fileA /\ toA[2] > mtA
              THEN fileA' = toA[1] /\ mtA' = toA[2]
              ELSE UNCHANGED <<fileA, mtA>>
         /\ toA' = <<>>
         /\ UNCHANGED <<fileB, mtB, lastSumB, lastModB, pc, edited>>

Next == RecvRead \/ RecvWrite \/ LocalEdit \/ AnnounceB \/ RecvA

Spec == Init /\ [][Next]_vars /\ WF_vars(RecvRead) /\ WF_vars(RecvWrite)
        /\ WF_vars(AnnounceB) /\ WF_vars(RecvA)

\* "Newest write wins" (credsync.go:29-31): the local edit (mtime 3) is
\* newer than the peer's file (mtime 2), so once B's receive has finished
\* the edit must still be on B's disk.
NewestWins == (edited /\ pc = "done") => fileB = "e"

\* The cluster converges on the newest write.
Converges == <>[](edited => (fileA = "e" /\ fileB = "e"))
====
