---- MODULE CheckpointEdit ----
(***************************************************************************)
(* Edit tool read-modify-write vs concurrent writers, as-is.               *)
(*                                                                         *)
(* Actions -> Go:                                                          *)
(*   EditRead(e)    agent/tools/edit.go:220 (also :352, multiedit.go) reads *)
(*                  the file and computes newContent from it.              *)
(*   EditAwait(e)   edit.go:239-266 permissions.Request blocks (user may   *)
(*                  take minutes); no lock on the file is held.            *)
(*   EditWrite(e)   edit.go:273 os.WriteFile(newContent) without checking  *)
(*                  that the file is unchanged since EditRead (filetracker *)
(*                  LastReadTime at :227 is only a note, second precision, *)
(*                  filetracker/service.go:43-52).                         *)
(*   OtherWrite     another session's edit/write tool, a bash command, a   *)
(*                  checkpoint restore (checkpoint/repo.go:680) or the     *)
(*                  user's editor writing the same file.                   *)
(*                                                                         *)
(* Abstracted: file content is the set of applied change ids; an edit's    *)
(* new content is its read content plus its own change.                    *)
(***************************************************************************)
EXTENDS FiniteSets

CONSTANTS Editors, Others,
  CheckUnchanged  \* CKPT-4 fix: checkpoint.WriteFileIfUnchanged.

VARIABLES file, pc, readAs, applied

vars == <<file, pc, readAs, applied>>

Init ==
  /\ file = {}
  /\ pc = [e \in Editors |-> "idle"]
  /\ readAs = [e \in Editors |-> {}]
  /\ applied = {}   \* changes reported as successfully written

EditRead(e) ==
  /\ pc[e] = "idle"
  /\ readAs' = [readAs EXCEPT ![e] = file]
  /\ pc' = [pc EXCEPT ![e] = "await"]
  /\ UNCHANGED <<file, applied>>

EditWrite(e) ==
  /\ pc[e] = "await"
  /\ CheckUnchanged => file = readAs[e]
  /\ file' = readAs[e] \cup {e}
  /\ applied' = applied \cup {e}
  /\ pc' = [pc EXCEPT ![e] = "done"]
  /\ UNCHANGED readAs

OtherWrite(o) ==
  /\ o \notin applied
  /\ file' = file \cup {o}
  /\ applied' = applied \cup {o}
  /\ UNCHANGED <<pc, readAs>>

\* WriteFileIfUnchanged saw a different file: ErrFileChanged, nothing written.
EditReject(e) ==
  /\ CheckUnchanged /\ pc[e] = "await" /\ file # readAs[e]
  /\ pc' = [pc EXCEPT ![e] = "done"]
  /\ UNCHANGED <<file, readAs, applied>>

Next == \/ \E e \in Editors : EditRead(e) \/ EditWrite(e) \/ EditReject(e)
        \/ \E o \in Others : OtherWrite(o)

Spec == Init /\ [][Next]_vars

\* A change reported as written stays in the file until something
\* deliberately reverts it: no silent lost update.
NoLostUpdate == applied \subseteq file
====
