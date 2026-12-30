---- MODULE WorkspaceUIOrder ----
(***************************************************************************)
(* As-is model of TUI commands that mutate the client workspace off the    *)
(* Update goroutine and report back by message. Bubble Tea runs each       *)
(* tea.Cmd in its own goroutine and delivers results in completion order.  *)
(*                                                                         *)
(* Part 1, cross-workspace switch from the session navigator:              *)
(*  Create(c)   ui/model/sessionsidebar_wiring.go:572-580 ->               *)
(*              workspace/client_workspace.go:1555-1565 CreateWorkspace    *)
(*  Write(c)    workspace/client_workspace.go:1567-1573 w.ws = created     *)
(*  Emit(c)     ui/model/sessionsidebar_wiring.go:578 workspaceSwitchedMsg *)
(*              {sessionID, yolo: PermissionSkipRequests() of the client's *)
(*              *current* workspace}                                       *)
(*  Handle      ui/model/update.go:559-575 setEditorPrompt(msg.yolo),      *)
(*              loadSession(msg.sessionID) against the current workspace   *)
(* Part 2, sessions dialog optimistic archive / unarchive:                 *)
(*  UIArchive/UIUnarchive  ui/dialog/sessions.go:904-915, 932-946          *)
(*  RpcArchive/RpcUnarchive ui/dialog/sessions.go:917-925, 962-970         *)
(*              (independent tea.Cmds, no ordering or reconciliation)      *)
(*                                                                         *)
(* Abstracted: session list contents, errors (both RPCs succeed), the      *)
(* subscribe loop (WorkspaceSubscribe), overview refresh.                  *)
(***************************************************************************)
EXTENDS Naturals, Sequences, FiniteSets

Cmds == {"c1", "c2"}
Target == [c \in Cmds |-> IF c = "c1" THEN "A" ELSE "B"]
Yolo == [w \in {"O", "A", "B"} |-> w = "B"]

VARIABLES
  ws,        \* client's cached workspace
  pc,        \* per switch cmd: "idle" | "created" | "written" | "sent"
  inbox,     \* messages in delivery order
  loaded,    \* workspace the UI loaded the last session from
  loadedFor, \* workspace that session belongs to
  yoloShown, \* editor yolo indicator
  \* part 2
  uiArchived, srvArchived, apc, upc

vars == <<ws, pc, inbox, loaded, loadedFor, yoloShown,
          uiArchived, srvArchived, apc, upc>>

Init ==
  /\ ws = "O" /\ pc = [c \in Cmds |-> "idle"] /\ inbox = <<>>
  /\ loaded = "O" /\ loadedFor = "O" /\ yoloShown = FALSE
  /\ uiArchived = FALSE /\ srvArchived = FALSE /\ apc = "idle" /\ upc = "idle"

P2 == <<uiArchived, srvArchived, apc, upc>>

Create(c) == pc[c] = "idle" /\ pc' = [pc EXCEPT ![c] = "created"]
             /\ UNCHANGED <<ws, inbox, loaded, loadedFor, yoloShown>> /\ UNCHANGED P2

Write(c) == pc[c] = "created" /\ ws' = Target[c]
            /\ pc' = [pc EXCEPT ![c] = "written"]
            /\ UNCHANGED <<inbox, loaded, loadedFor, yoloShown>> /\ UNCHANGED P2

Emit(c) == pc[c] = "written" /\ pc' = [pc EXCEPT ![c] = "sent"]
           /\ inbox' = Append(inbox, [sess |-> Target[c], yolo |-> Yolo[ws]])
           /\ UNCHANGED <<ws, loaded, loadedFor, yoloShown>> /\ UNCHANGED P2

\* Fixed (WS-4): switchWorkspaceCmd holds the UI's workspaceSwitcher mutex
\* across SwitchWorkspace (Create+Write) and stamps the result with the
\* next generation (sessionsidebar_wiring.go switchWorkspaceCmd), so each
\* switch is one atomic step; delivery order is still arbitrary.
Sent == {c \in Cmds : pc[c] = "sent"}
Switch(c) == pc[c] = "idle" /\ pc' = [pc EXCEPT ![c] = "sent"] /\ ws' = Target[c]
             /\ inbox' = Append(inbox, [sess |-> Target[c], yolo |-> Yolo[Target[c]],
                                         gen |-> Cardinality(Sent) + 1])
             /\ UNCHANGED <<loaded, loadedFor, yoloShown>> /\ UNCHANGED P2

\* handleWorkspaceSwitched drops a result whose gen is not the latest.
Handle == inbox # <<>> /\ inbox' = Tail(inbox)
          /\ (IF Head(inbox).gen = Cardinality(Sent)
                THEN loaded' = ws /\ loadedFor' = Head(inbox).sess
                     /\ yoloShown' = Head(inbox).yolo
                ELSE UNCHANGED <<loaded, loadedFor, yoloShown>>)
          /\ UNCHANGED <<ws, pc>> /\ UNCHANGED P2

UIArchive == apc = "idle" /\ ~uiArchived /\ uiArchived' = TRUE
             /\ apc' = "pending"
             /\ UNCHANGED <<srvArchived, upc, ws, pc, inbox, loaded, loadedFor, yoloShown>>
UIUnarchive == upc = "idle" /\ uiArchived /\ uiArchived' = FALSE
               /\ upc' = "pending"
               /\ UNCHANGED <<srvArchived, apc, ws, pc, inbox, loaded, loadedFor, yoloShown>>
\* Fixed (WS-5): each RPC runs under the dialog's archiveSync lock and
\* pushes the state the dialog last showed (archiveStateCmd), so the
\* server gets uiArchived whichever RPC lands last.
RpcArchive == apc = "pending" /\ srvArchived' = uiArchived /\ apc' = "done"
              /\ UNCHANGED <<uiArchived, upc, ws, pc, inbox, loaded, loadedFor, yoloShown>>
RpcUnarchive == upc = "pending" /\ srvArchived' = uiArchived /\ upc' = "done"
                /\ UNCHANGED <<uiArchived, apc, ws, pc, inbox, loaded, loadedFor, yoloShown>>

Next == \/ \E c \in Cmds : Switch(c)
        \/ Handle \/ UIArchive \/ UIUnarchive \/ RpcArchive \/ RpcUnarchive

Spec == Init /\ [][Next]_vars

Quiet == \A c \in Cmds : pc[c] = "sent" /\ inbox = <<>>

\* The loaded session belongs to the workspace the client is attached to.
SessionInAttachedWorkspace == Quiet => loaded = loadedFor
\* update.go:563-569: the indicator reflects the attached workspace.
YoloMatchesWorkspace == Quiet => yoloShown = Yolo[ws]
\* The dialog's optimistic list matches the server once RPCs land.
ArchiveViewMatches == (apc # "pending" /\ upc # "pending") => uiArchived = srvArchived
====
