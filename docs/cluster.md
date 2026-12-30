# Crush Cluster — Design

Status: all six rollout phases implemented (see "Known limitations").

## Goals

- Any number of machines (1 to N) form a peer-to-peer cluster. There is no
  central server; every node can reach every other node.
- A single TUI sees and drives every session on every node: one unified
  inbox, alerts, sounds, and permission gates. Other nodes may be fully
  headless daemons.
- Any session ("job") can be moved to any node and back, any number of
  times. Moving is transparent: the session keeps its ID and history and
  just shows a new owner.
- Offline-capable: push a session to a node and close the laptop.
- One machine works with zero cluster setup.

## Decisions (from design review)

| Topic | Decision |
| --- | --- |
| Pairing | `crush cluster join <addr> <token>`; an existing node approves the request (TUI or `crush cluster approve`). |
| Discovery | Explicit address. mDNS is a nice-to-have, later. |
| Transport | Direct IP + port, TLS secured by the cluster key. Not SSH. |
| Addresses | Peers store a list of typed endpoints (`direct` today) so relays can be added later without config changes. |
| Writers | Single owner per session. Two nodes never write the same session concurrently. |
| Replication | Everything (sessions, messages, files, embeddings, credentials) replicates to every node. |
| Embeddings | Replicated, not recomputed (same model cluster-wide). |
| On-disk state | Bootstrap creates the empty directory skeleton of each project on every node and syncs crush DBs. Moving a job ships the working tree as-is (uncommitted changes, untracked files, main repo and managed worktrees), skipping regenerable dirs (`node_modules`, …), git-ignored files, and the live `.crush` DB files. Files the destination already has are reused, not resent. |
| Path conflicts | If the destination has diverging state, refuse and prompt. When both sides are clean, check out the same ref (possibly fetching from the source as a remote). Never risk data loss. |
| Source copy | Left in place, untouched. The session just shows its new owner node. |
| Remote control | When the TUI drives a remote session, every setting (API keys, provider, model) applies to the owning node. |
| Credentials | Synced across the cluster. |
| Scheduling | Free CPU/memory weighting with manual override. |
| Versions | Nodes on a different release refuse jobs. `crush upgrade` installs the latest GitHub release; `crush cluster upgrade` upgrades every node. Dev builds are not supported for clustering. |

## Rollout

1. Node identity, persistent daemon, cluster versioning, pairing.
2. NATS mesh: swarm + attention over NATS, unified inbox, remote control.
3. Cluster dashboard (last seen, ping, CPU, memory, disk, jobs, version).
4. Single-job move with on-disk state.
5. DB replication with single-owner sessions, credential sync.
6. Migrate-all scheduler.

## Phase 1 details

### Files

All cluster state lives in `<global data dir>/cluster/` (next to the
global `crush.json` data file):

- `node.json` — stable node identity: `id` (UUID), `name` (hostname).
- `node.key` — the node's ed25519 private key (PEM, 0600).
- `cluster.json` — membership: cluster ID, current key, key version,
  members, and pending join requests (0600).

### Trust model

- The cluster key is a 32-byte secret. A cluster CA keypair is derived
  from it deterministically (HKDF → ed25519 seed), so every node holding
  the key can verify certificates without shipping a CA around.
- Each node mints a leaf certificate for its own key, signed by the
  cluster CA, with the node ID as the subject. All node-to-node traffic is
  mutual TLS 1.3 over these certificates.
- Holding the key only lets a node *ask* to join. Membership is decided by
  approval: approved members are pinned by node ID **and** public key, and
  every cluster RPC except `join` requires a pinned member.
- `crush cluster rotate-key` creates a new key and distributes it to every
  member over the existing mTLS channel. Old join tokens stop working;
  pinned members keep working.

### Token

`crush cluster token` prints `crushc1_<base64url(cluster_id || key)>`.
Treat it like a password.

### Pairing flow

1. Node A: `crush cluster init` (once). Prints the join token.
2. Node B: `crush cluster join <A-addr> <token>`. B stores the key, sends
   a signed join request, and waits.
3. Node A shows the pending request in the TUI (or
   `crush cluster pending`); the user approves (`crush cluster approve
   <node>`).
4. A pins B, returns the full member list; B pins every member. A tells
   the other members about B, retrying members it cannot reach with
   backoff for up to 10 minutes.
5. Membership anti-entropy: every member pulls each peer's member list
   (`GET /cluster/v1/members`, member-authenticated) when its listener
   starts and every 30 seconds, and merges members it lacks with the
   same rules as an announcement: self is skipped, a pinned key is never
   replaced, and device records are accepted only from their own member.
   A member that missed the announcement (or can never reach B at all)
   learns B from any third member. Leaves are recorded as departures
   (`departed` in `cluster.json`, kept 30 days) and gossiped too, so a
   peer that missed a leave never brings the member back; a member
   record joined after the departure is a rejoin.
6. Paired devices get `crush.client.v1.<dev>.members` (`{"v":1,
   "type":"members","at":...,"members":[...]}`, members shaped like the
   pairing poll's) whenever the members or their device endpoints
   change.

A session-overview delta only reports a node in `reset_nodes` as gone
when this member knows it left, or has completed a gossip round since
start; a node merely not yet learned is reported in `stale_nodes` and
keeps its cursor position.

### Daemon

- `crush server --persistent` never auto-exits when its last workspace
  closes. The cluster listener starts automatically when the node belongs
  to a cluster.
- `crush cluster install-service` writes and loads a launchd agent
  (macOS) or a systemd user unit (Linux) that runs
  `crush server --persistent` with restart-on-exit.

### Ports

The cluster listener defaults to TCP `7731` (`--cluster-addr` overrides
it). The local client socket is unchanged.

### Versions

`proto.VersionInfo` carries a `protocol` number. Nodes compare
`version` + `protocol` on join and on every cluster RPC; mismatches are
rejected with an upgrade hint. Each rejection is logged and the most
recent one per peer is listed under "Rejected for version mismatch" in
`crush cluster status` (and `version_rejects` in its JSON) until that
peer talks to the node on a matching release, so an upgrade straggler is
visible instead of silently cut off.

## Commands

| Command | Purpose |
| --- | --- |
| `crush cluster init` | Create a cluster; prints the join token. |
| `crush cluster join <addr[:port]> <token>` | Request to join via any member; waits for approval. |
| `crush cluster status` | Members, versions, last seen, pending requests. |
| `crush cluster approve <request\|name>` / `deny` | Decide a pending request (the TUI also prompts). |
| `crush cluster token` | Print the current join token. |
| `crush cluster rotate-key` | New key; old tokens stop working. |
| `crush cluster ping` | Reachability, RTT, version, and answering endpoint of each member (`--json`). Status is `ok`, `error` (the member answered with an error), `reachable but unresponsive` (TCP connects but the request times out, e.g. a memory-starved node), `offline` (nothing accepts the connection), or `IDENTITY MISMATCH` (one of the member's addresses answered as another node). |
| `crush cluster refresh-endpoints` | Re-detect this node's addresses now and push them to every member. |
| `crush cluster name <name>` | Rename this node. |
| `crush cluster leave` | Leave the cluster. |
| `crush cluster upgrade [version]` | Upgrade this node, then ask every member to upgrade to one release. Each member must acknowledge; transport failures are retried with backoff (4 attempts, 10s each). The command prints each member's result (`acked`, `failed`, `unresponsive`, `offline`), waits until members report the release (`--no-wait`, `--timeout`), and exits non-zero naming any member that did not ack. `--only a,b` re-targets just those members (the command prints the exact invocation for stragglers); `--json` prints per-member results. |
| `crush cluster install-service` / `uninstall-service` | Manage the launchd/systemd daemon. |
| `crush upgrade [version]` | `go install` a release over the running binary (same directory) and restart the local daemon. |
| `crush debug goroutines\|logs\|transfers [--node name]` | Inspect this server or another member: full goroutine dump, log tail (`-n`, `--level`, `--grep`), and moves being sent or received with their current step. |
| `crush cluster top` | Live dashboard of every node. |
| `crush session move <session> <node>` | Move a session and its files (`--on-conflict=backup\|keep`, `--no-resume`, `--gc`). |
| `crush cluster migrate` | Move every running job off this machine (`--all`, `--to`, `--strategy`, `--yes`). |
| `crush run --balance` | Start a new job on the least loaded online node (see Phase 7). |

`--advertise host:port` on `init`/`join` overrides auto-detected
addresses (useful to pin the WireGuard IP). Explicit endpoints are
authoritative: they are recorded as pinned (`self_endpoints_pinned` in
`cluster.json`) and never re-detected. Nodes that joined before pinning
was recorded are treated as pinned when their stored endpoints contain a
hostname or a loopback address, which detection never produces.

### Roaming

A node's addresses change (DHCP, a new Wi-Fi, a laptop moving between
networks). Every node re-detects its own direct endpoints every 15s
(Go has no portable interface-change notification, and listing the
interfaces is cheap) and, when they changed, stores them under a new
`endpoints_version` (wall-clock nanoseconds, strictly increasing) and
pushes its own member record to every member.

- **Authentication.** A known member's endpoints change only when the
  member itself sends a higher `endpoints_version` over its own
  mTLS-authenticated connection (an announcement it POSTs, or a gossip
  pull answered by it). Records relayed by any other member never
  rewrite them, whatever version they claim. A rejoining member is
  unknown again (its departure drops the record), so the approver's
  announcement installs its endpoints.
- **Gossip** applies the same rule instead of always keeping the stored
  endpoints, so a member that missed the push learns the new set on its
  next pull from the roamed node. The set is persisted in `cluster.json`.
- **Compatibility.** `endpoints_version` is optional JSON; a record
  without it is version 0 and never replaces a versioned set. Older
  (v0.95.47) nodes ignore the field and accept a pushed record as before,
  so a mixed cluster converges.

Every member call (gossip, announcements, broadcasts including
`upgrade`, ping) picks its endpoint with the same parallel probe as the
API proxy: every candidate is dialed at once, the fastest node that
proves to be the member (certificate node ID) wins and is cached, so a
dead address costs at most the 2s dial timeout, not the call's budget;
the verified probe connection is handed to the request, so choosing
costs no extra handshake. Every request also checks the answering
certificate before anything is written, on fresh and pooled connections
alike: an endpoint that answers as another node (a stale LAN address now
held by another member, or by the caller itself) never receives the
request, is an error rather than a success, and is evicted from the
cache. Only such never-sent failures are retried, once, on the remaining
candidates, so no request runs twice; an attempt followed by another has
its own timeout. `crush cluster ping` shows
the endpoint that answered and reports `IDENTITY MISMATCH` (JSON
`wrong_peer`) when a stale address reached the wrong node.

### Known phase 1 limitations

- The TUI approval prompt only appears for requests that arrive while a
  TUI is attached; older requests show in `crush cluster status`.
- Denials are remembered until the server restarts.
- A member that misses one rotation (offline, or approved while the
  rotation was being broadcast) keeps the old key. Peers that hold it as
  `prev_key` notice when that member rejects their certificate, reach it
  presenting a certificate for the old key, and push the current key
  (during gossip, and when a later `rotate-key` is broadcast). A member
  that misses two rotations in a row shares no key with the others and
  must rejoin.
- Two `rotate-key` runs started at once on different nodes pick the same
  key version; every node keeps the larger of the two keys (the `/rotate`
  answer carries the receiver's key, so the losing issuer adopts the
  winner).
- `crush cluster upgrade` restarts remote nodes by exiting; nodes not
  running under `install-service` stay down until started again.

## Phase 2: mesh and unified control

- Every node embeds a NATS server (`--mesh-addr`, default `:7732`) and
  routes to every member over mutual TLS. Route certificates must belong
  to a **pinned member**, so a leaked join token cannot read mesh
  traffic. The NATS client port is loopback-only and token-protected;
  Crush talks to it in-process.
- Routes are one hop, so two members only exchange mesh traffic if one
  can dial the other. Each member gets one route at a time. A node first
  dials the member's first advertised mesh address. While the member has
  no route, the node probes every candidate address together and moves
  the route to the first one that accepts a connection. The candidates
  are each advertised mesh endpoint, then each direct and device host at
  the mesh port. A member whose first address is on a network this node
  cannot reach is still routed over its others, the same way member
  calls pick an endpoint.
- Subjects: `crush.attention` (permission/question/busy/idle/join events),
  `crush.swarm.lookup` (scatter-gather address resolution),
  `crush.swarm.send.<node>` (delivery), `crush.heartbeat`,
  `crush.ping.<node>`, `crush.repl.changed`, `crush.creds`.
- Each node exposes its full local API to members at `/node/v1/api/*`
  over the cluster listener; the local server proxies
  `/v1/nodes/<node-id>/<path>` to it. The TUI drives a remote session by
  retargeting its client at that prefix, so every action — prompts,
  permissions, API keys, provider/model changes — applies on the owning
  node. Approved members can fully control each other.
- The sidebar lists sessions from every node (`@node` prefix on remote
  workspaces), `n` cycles a per-machine filter, `/` search matches node
  names, and the header shows `@node` while a remote session is open.
- Swarm: lookups fall back to the cluster when no local session matches;
  sends to remote sessions are stamped with the trusted sender identity
  on the sender's node, then delivered by the owner.

## Phase 3: dashboard

`Cluster Dashboard` in the command palette (or `crush cluster top`) shows
each node's online state, last seen, mesh RTT, CPU (with load), memory,
disk, uptime, workspace/session counts, and running jobs, refreshed
every 2 seconds from 5-second heartbeats. A node is offline after three
missed beats.

## Phase 4: moving a job

`m` on a sidebar row, `Move Session to Another Machine` in the palette,
or `crush session move <session> <node>`:

1. A running turn is paused (cancelled at a step boundary). New prompts
   to the session are refused on the source until the move ends.
2. The destination runs a **preflight**: same schema version, not
   already the owner, and a plan for the files:
   - `fresh` — nothing there (or only the mirrored skeleton/replica DB):
     ship everything, including `.git`, Crush's snapshot repo, and
     managed worktrees.
   - `overlay` — a clean checkout at the same commit: ship working files
     only.
   - otherwise **refuse**. The TUI then offers *back up and replace*
     (rename the destination aside) or *conversation only* (keep their
     files).
3. The bundle streams source → destination over the cluster listener:
   `manifest.json`, typed DB rows for the session tree, then the tree.
   It is staged beside the destination and moved into place only after
   it fully arrives. Paths are traversal-checked, symlinks are created
   last and writes never follow symlinks.
4. Ownership flips in two steps so two nodes never own the session at
   once. The destination imports it still owned by the source (a
   read-only replica). The source then sets `owner_node` to the
   destination, keeps its copy as a replica, and sends a **claim**
   (`POST /v1/transfer/claim`, retried). Only then does the destination
   clear `owner_node` and resume the paused turn. The TUI follows the
   session. If the claim never lands, the session stays read-only
   everywhere (no owner) instead of having two.

Skipped directories: `node_modules`, `.venv`, `venv`, `__pycache__`,
`.pytest_cache`, `.mypy_cache`, `.ruff_cache`, `.next`, `.turbo`,
`.gradle`, `.parcel-cache`, and the live `crush.db*`, locks, and logs.

Git-ignored paths (per `git ls-files --ignored --exclude-standard`, which
includes your global excludes file) are skipped too, except the Crush
data dir, which always travels minus its live DB. Ignored files such as
`.env` therefore stay behind; recreate them on the destination.

When the destination already has a tree (overlay or backup plans), its
preflight answer lists the sizes and SHA-256 hashes of its largest files.
The sender replaces matching files with reuse markers and the receiver
copies its own verified copy into the staged tree, so re-moves and moves
back to a machine send only what changed. A file that changed in the
meantime fails the import (nothing is touched); just retry.

Pick "clean up, then move" in the move dialog (or `--gc`) to
garbage-collect the `.crush/git` snapshot repository first.

## Phase 5: replication

- `sessions.owner_node` records the single writer (`NULL` = this node).
  Writes (`SendMessage`) to a session owned elsewhere are refused.
- Owners serve only rows they own from `_changelog`
  (`/v1/replication/changes`), full snapshots on first contact or after a
  changelog gap. Peers pull on `crush.repl.changed` and every 30 s.
- Embeddings are append-only and not in `_changelog`, so they replicate
  continuously by rowid cursor, paged 2000 at a time; deleting a message
  drops its embeddings on replicas too.
- `replica.Apply` only writes rows whose session is owned by the
  sending peer, uses upserts (never `REPLACE`, which would cascade
  deletes), and restores trigger-maintained counters afterwards. A node
  never overwrites a session it owns. Identical rows are skipped, and
  replicated writes are removed from the receiver's `_changelog`, so
  applying a peer's rows never announces a local change.
- Session rows only move forward: a row older (`updated_at`) than the
  local copy is skipped, and a row that changes the owner must be
  strictly newer. Moves bump `updated_at` on import and on claim, so a
  batch the old owner served before a move cannot take a replica back.
  With clock skew between nodes larger than a move, replicas keep the
  old owner's (read-only) copy until the new owner writes past it.
- Drift healing is diff based: every 10 minutes a replica compares
  per-session digests (`/v1/replication/digest`) with the owner and
  re-fetches only the sessions that differ (`/v1/replication/repair`).
  Repair batches never move replication cursors.
- Replicas live in each project's own `.crush/crush.db` at the same
  path; the first full snapshot also mirrors the directory skeleton.
- If an owner is unreachable, its sessions still appear (read-only,
  labelled `@node offline`) from the local replica.
- The global data config (API keys, OAuth tokens) syncs across nodes,
  newest write wins, over the mesh only. A node that starts or joins asks
  every peer to announce, so a fresh install gets credentials within
  seconds of approval. The user config (`~/.config/crush/crush.json`:
  custom providers, MCP, LSP) is not synced.

## Phase 6: migrate all

`Migrate All Jobs to Cluster` (palette) or `crush cluster migrate`
plans moves for every running job (`a`/`--all` adds idle sessions),
keeping each project's sessions together on one node. Placement prefers
spare CPU/memory (`capacity`) or round-robins (`even`); `--to` limits
targets. The plan is shown before anything moves; failures are reported
per session.

## Phase 7: autobalance (opt-in)

With autobalance on, each new `crush run` job is placed on the least
loaded online node. Enable it with any of (highest precedence first):

- `crush run --balance` (or `--balance=false` to turn it off for one run),
- `CRUSH_CLUSTER_AUTOBALANCE=1` (any `strconv.ParseBool` value),
- `"cluster": {"autobalance": true}` in `crush.json`.

In practice the job starts on the local node as usual: the session is
created here, then, before the first turn, the CLI reads the cluster
dashboard (the same heartbeat stats `crush cluster migrate --strategy
capacity` uses) and calls `cluster.PickBalanceTarget`:

- Score: half the migrate `FreeScore` (spare CPU and memory, penalised
  per running job), half the 1-minute load average per core. Platforms
  without a load average use `FreeScore` alone.
- The job moves only when an online peer scores at least
  `cluster.autobalance_margin` (default `0.15`, on a 0–1 scale) above
  this node, so nearly equal nodes do not trade jobs back and forth.
  Ties go to the lower RTT, then the lower node ID.
- A project that already has a job running on some online node goes to
  that node (or stays here), keeping a project's sessions together as
  migrate does.
- Offline nodes, nodes without stats, and nodes with no AI provider
  configured are skipped. With no usable peer the job runs locally.

The move uses `session move` (with nothing to resume yet), after which
the CLI opens the workspace on the destination through the node proxy
and sends the prompt there; output streams back as usual. Each decision
is printed to stderr as an `autobalance:` line.

If the move fails (for example the destination cannot create the exact
project path, such as `/Volumes/Store1` on a machine without that
volume), the job runs locally and the error is reported. The transfer
preflight now probes that the project path can be created and written
on the destination, so such moves are refused before anything is sent;
ownership only changes after the destination accepts the session, so a
failed send leaves the source the only owner (the destination keeps a
read-only replica). Autobalance does not apply to
`--session`, `--continue`, or `--isolated` runs, nor to the TUI.

## Git branch sync

Every node keeps every other node's branches for each git workspace, so a
session can start on any node and see the others' work. Only refs and
objects move; working trees, indexes, and local branches are never
touched after a workspace is first created. Code lives in
`internal/gitsync` and `internal/backend/gitsync.go`.

- **What syncs**: registry workspaces whose root is the top level of a
  full (non-shallow) main checkout. The home directory, plain folders,
  subdirectories of a repo, and linked worktrees are skipped. Tags are not
  synced; they come from `origin`.
- **Paths**: roots travel relative to the sender's home and are mapped
  under the receiver's, so `/Users/me/code/proj` on macOS is
  `/home/me/code/proj` on Linux. A peer may only write under this node's
  home or into a workspace already registered here, and only bootstraps
  under home.
- **Single writer per ref**: node A's `refs/heads/*` appear on every
  other node as `refs/remotes/crush-<A>/*`. Combining work is an explicit
  `git merge crush-<A>/main` on whichever node wants it.
- **Signed snapshots**: each snapshot (origin, repository, version, and
  every branch and object ID) is signed with the origin node's ed25519
  key and checked against its member record, so a relaying node cannot
  forge or freeze another node's branches. The relayer itself is
  authenticated by its mTLS certificate (`cluster.CallerMember`). Branch
  names follow `git check-ref-format`, object IDs must be hex, and refs
  are written with `update-ref -z`, so no field can inject a ref command.
- **Versions and relaying**: a node bumps its own version only when its
  branches change. A receiver applies a snapshot only when it is newer
  than what it holds and replaces the whole namespace atomically, so
  deletions propagate and the result does not depend on relay order. If
  a peer reports a newer version of this node's own snapshot (a lost
  state file or a clock that went back), the node re-signs above it.
  State lives in `.git/crush-sync.json`; an unreadable file is kept as
  `crush-sync.json.corrupt`.
- **Traffic**: every 30 seconds a node lists its branches locally and
  contacts a peer only when something looks pending (or its cached
  summary is over 30 minutes old). Peers are handled in parallel, and
  bundles leave out commits the peer already holds. An idle cluster sends
  nothing. One update is capped at 8 GiB.
- **gc**: synced refs are real refs, so gc keeps what they point to. If an
  incremental bundle assumes a commit the receiver no longer has, the
  receiver rejects it before touching any ref and the sender retries with
  a full bundle. Crush never runs gc itself.
- **Bootstrap**: when a peer has nothing at the root (or only the empty
  skeleton and data directory session replication creates), the owner
  sends a full bundle; the peer verifies it, runs `git init`, records the
  source's `origin` URL if it is an https, http, ssh, or git URL, and
  checks out the source's current branch. Sessions and messages keep
  flowing through replication, independent of git sync.

## Testing

`task test:cluster` runs a two-container harness (`test/cluster/`) that
pairs nodes, moves a session with its files, checks single ownership,
replicates an edit back, and moves the session home.

## Known limitations

- A paused turn resumes with a new prompt; a tool call that was mid-way
  is not replayed.
- Sessions of the same project owned by different nodes live in separate
  working copies; merging their file changes is a git task.
- Join prompts only reach TUIs connected when the request arrives.

## Event stream wire format

TUIs subscribe to a workspace's events over SSE. Clients ask for
`wire=2`; servers that predate it keep sending wire 1 (full events),
which wire 2 clients still decode.

- **Deltas:** a streamed message is sent in full when it first appears,
  after any change that is not a pure append (a finished tool call, a
  new part), and every 1000 deltas; otherwise only appended text is
  sent (`message_delta`, with each field's prior length so a diverged
  client drops the delta and waits for the next full message).
- **Frames:** clients of remote nodes add `frame_ms=50`, merging
  per-message updates into at most one per frame. Other events flush
  pending updates first, so ordering is preserved.
- **Compression:** wire 2 streams are gzipped when the request accepts
  it. Go's transport asks for gzip on the cluster hop and decompresses
  transparently; the local unix-socket client disables it.

For a typical 8.5 KB answer streamed token by token, wire 1 sends 7.9 MB;
wire 2 sends 284 KB, 70 KB with frames, and 11 KB with frames and gzip
(`CRUSH_WIRE_REPORT=1 go test ./internal/server -run TestWireFormatReport -v`).
