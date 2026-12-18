# Workspaces

**Status:** Proposed
**Author:** vsowrirajan
**Version:** 0.2 (2026-12-18). Revised after two reviews of PR #238. Added crash-safe moves, root ownership rules, per-run artifacts, the live leader check, immutable ids, and routing and handoffs between workspaces. Section 9 answers each finding.

## 1. Problem

A body of work in agent-kernel has no home. Its pieces are spread across the kernel's state, each keyed a different way.

- Repos are in a global registry, the `repos` table (`internal/store/schema.sql:326-335`, `docs/repos.md:3`). A managed clone goes to `$AK_HOME/repos/<name>` (`internal/captain/repos.go:28-29`).
- Worktrees are per lane, always at `$AK_HOME/worktrees/<lane>` (`internal/supervisor/captain.go:741`, `internal/supervisor/review.go:27`).
- Run files and logs are per lane and run, at `$AK_HOME/runs/<lane>/<inc>` (`internal/supervisor/runs.go:60-62`).
- Memory has two scopes, user and repo (`internal/memory/memory.go:24-28`, `docs/memory.md:5-6`). A repo note is keyed by the origin URL (`internal/memory/memory.go:270-296`).
- A report lane's findings live only in the `lanes.report` column (`internal/store/schema.sql:59`). Anything else a lane produces (a screenshot, an eval result, a log worth keeping) stays in a worktree that cleanup removes (`internal/devlane/git.go:476`).

So nobody can say "show me everything about the billing migration" or "archive the Q3 eval work". There's no place for a lesson that holds across three repos of one project but not across all of the user's work. When a lane is cleaned up, whatever it made that wasn't on its branch is gone. That is the same complaint Paloma users make: "my previous workspace is gone".

## 2. Requirements

- R1. A named workspace is the durable container for one body of work. Its repos, worktrees, lanes, memory notes, artifacts and data are all found from it, and its files live under one root, `$AK_HOME/workspaces/<name>` by default.
- R2. Workspaces can be listed, archived, unarchived and moved. Lanes being cleaned up never removes anything in a workspace except the lane's own worktree.
- R3. Memory gets a workspace scope between user and repo. The order is user > workspace > repo. A worker can only suggest a lesson. It reaches later briefs only after the user approves it, and the note keeps its provenance.
- R4. Artifacts (reports, logs, screenshots, eval results) are saved to the workspace whenever a run ends, with a row that says which lane and run made them.
- R5. Every lane has a workspace. It is named at submit, taken from the repo, or the default workspace. Nothing breaks for a user who never names one.
- R6. Upgrading changes no behavior. Existing lanes, repos, notes and paths stay where they are. A default lane's memory section is byte-identical to today's. The only change to its brief is one line that tells the worker about `AK_ARTIFACTS`.
- R7. The kernel never deletes user data on its own (`VISION.md:22-23`, `VISION.md:82`). Only an explicit user request removes a workspace's files, and then only the parts the kernel made.
- R8. Workspace is a kernel concept. The factory app and future apps (the feeds) use it through the kernel. The kernel's workspace code never runs git. Git work during a move or remove goes through a factory hook.
- R9. A move or a crash in the middle of one never strands a lane, a clone or a worktree.

Not in scope: agent swarms (`VISION.md:77`), sharing a workspace between users or machines, syncing workspaces to a remote, and nested workspaces.

## 3. Options

### Where the grouping lives

- **Tags on lanes.** A free-text label on each lane, like Paloma's session groups. It's cheap and fine for listing. But a tag has no root directory, no memory scope and no lifecycle, so it fails R1, R2 and R3.
- **One workspace per repo.** This reuses the registry. But a body of work often spans repos (a service, its client and its infra repo), and some work has no repo at all (a feed, an investigation). It fails R1 and R8.
- **A first-class workspace with its own table and root (recommended).** Lanes and notes point at it by id. Repos keep their global registry and get a home workspace. This is the only option that meets every requirement.

### How memory is scoped

- **Fold workspace notes into repo notes.** No new scope, but a lesson about the project then has to be copied into every repo and drifts.
- **Infinitary-style scoped knowledge.** Infinitary keeps knowledge at org, project and task levels and retrieves it by relevance. The layering is worth taking. Retrieval by a model is not: it would put a model call where a rule decides (`VISION.md:35`), and the brief's byte budgets already keep the set small.
- **A third scope with a fixed order (recommended).** User, then workspace, then repo. It's a rule, it's auditable, and it reuses the budgets, aging and review flow in `internal/memory/memory.go`.

### Where artifacts go

- **Leave them in the worktree.** That's today's behavior, and the cause of the complaint. It also can't be ignored by git reliably (see Artifacts below).
- **Keep them in the run dir.** Run dirs survive cleanup today, but they're keyed by lane and run, hold private kernel files (the token, the brief), and aren't something a user browses.
- **Save them into the workspace when each run ends (recommended).** Paloma treats artifacts as first-class outputs listed next to the session. We do the same, with a table row for each file so they can be listed and found after the lane is gone.

## 4. Design

### Layout

```
$AK_HOME/workspaces/<name>/
  .ak-workspace            marker the kernel writes, holding the workspace id
  repos/<repo>/            clones the kernel makes for repos added to this workspace
  worktrees/<lane>/        lane worktrees, removed by cleanup_lane as today
  artifacts/<lane>/<inc>/  files saved from a lane's runs, never removed by the kernel
  runs/<lane>/<inc>/       run dirs (phase 6)
  data/                    the user's own files for this work, never written by the kernel
```

The default workspace is named `default` and has id 0. Its root isn't stored. It is `$AK_HOME` itself, derived at runtime. So its repos, worktrees and runs are the paths used today, nothing moves on upgrade, and moving `$AK_HOME` keeps working. Its artifacts go in `$AK_HOME/artifacts`.

A workspace name follows the repo name rule (`internal/store/repos.go:33-37`): letters, digits, `.`, `_` and `-`, starting with a letter or digit, no slash. `default` is reserved.

### Roots

A root under `$AK_HOME` is stored relative to it (`workspaces/billing`), so moving `$AK_HOME` doesn't strand it. A root the user names elsewhere with `-root` is stored absolute and marked `adopted`.

`add_workspace` and `move_workspace` check the target before anything is written:

- It must be absent or an empty directory. An existing project directory is refused.
- It is resolved through symlinks (`filepath.EvalSymlinks` on the nearest existing parent), and every check runs on the resolved path.
- It may not be inside or contain another workspace's root (live, archived or mid-move), `$AK_HOME`, a registered repo's path or a lane's worktree. The one exception is the layout itself: `$AK_HOME/workspaces/<name>` may sit inside `$AK_HOME`.

The kernel writes `.ak-workspace` with the id when it makes the root. Before it deletes anything under a root it checks again: the stored root resolves to the same place, and the marker holds this workspace's id.

### Data model

New tables and columns all go into `schema.sql` and the `added` list (`internal/store/store.go:160`), which is how every column since the first release has been added.

```sql
CREATE TABLE IF NOT EXISTS workspaces (
  id          INTEGER PRIMARY KEY,           -- immutable. 0 is default
  name        TEXT    NOT NULL,
  root        TEXT    NOT NULL DEFAULT '',   -- '' for default. Relative to $AK_HOME when under it
  adopted     INTEGER NOT NULL DEFAULT 0,    -- the user picked a root outside $AK_HOME/workspaces
  scope       TEXT    NOT NULL DEFAULT '',   -- the user's words for what belongs here
  status      TEXT    NOT NULL DEFAULT 'active', -- active | archived | removed
  moving_to   TEXT    NOT NULL DEFAULT '',   -- set before a move's rename, cleared after
  repair      INTEGER NOT NULL DEFAULT 0,    -- a move committed, git repair still owed
  moved_from  TEXT    NOT NULL DEFAULT '',   -- the last root, for the audit
  disk_bytes  INTEGER NOT NULL DEFAULT 0,    -- last measured size
  disk_at     INTEGER NOT NULL DEFAULT 0,
  created_at  INTEGER NOT NULL,
  archived_at INTEGER NOT NULL DEFAULT 0,
  removed_at  INTEGER NOT NULL DEFAULT 0
)
CREATE UNIQUE INDEX IF NOT EXISTS workspaces_name ON workspaces(name) WHERE status != 'removed'

CREATE TABLE IF NOT EXISTS artifacts (
  id           INTEGER PRIMARY KEY,
  workspace_id INTEGER NOT NULL,
  lane_id      TEXT    NOT NULL,
  run_id       INTEGER NOT NULL,
  name         TEXT    NOT NULL,   -- path under artifacts/<lane>/<inc>, in worker/ or kernel/
  source       TEXT    NOT NULL,   -- the worker's original name, when cleaning changed it
  kind         TEXT    NOT NULL,   -- report | log | image | eval | file
  bytes        INTEGER NOT NULL,
  sha256       TEXT    NOT NULL,
  status       TEXT    NOT NULL DEFAULT 'saved', -- saved | missing
  created_at   INTEGER NOT NULL,
  UNIQUE (run_id, name)
)
```

| table | new column | meaning |
|---|---|---|
| `lanes` | `workspace_id INTEGER NOT NULL DEFAULT 0` | the lane's workspace, fixed at submit. 0 is `default` |
| `repos` | `workspace_id INTEGER NOT NULL DEFAULT 0` | the repo's home workspace, used when a submit names none |
| `memory` | `workspace_id INTEGER NOT NULL DEFAULT 0` | the workspace of a `workspace` scope note |
| `memory` | `run_id INTEGER NOT NULL DEFAULT 0` | the run whose worker wrote it, next to the `lane_id` it has today (`internal/store/schema.sql:308`) |
| `memory` | `promoted_from INTEGER NOT NULL DEFAULT 0` | the note this one was promoted from |
| `runs` | `layout TEXT NOT NULL DEFAULT ''` | where the run dir is. `''` is `$AK_HOME/runs`, the legacy layout (phase 6) |
| `leader` | `workspace_epoch INTEGER NOT NULL DEFAULT 0` | the leader understands workspaces |

Workspaces have immutable ids, and history points at ids, never names. A removed workspace stays as a tombstone row with its old root. Its name is free again, and a new workspace of that name gets a new id, so it never inherits the old one's lanes, notes or artifacts.

How things attach:

- **Lanes** point at one workspace. A review or judge lane takes its parent's. The lane's `worktree` path is still stored per lane (`internal/store/schema.sql:48`), so changing where new worktrees go never touches old lanes.
- **Repos** stay in one global registry, since a repo name must stay unique for `submit -repo NAME` (`docs/repos.md:28`). Each has one home workspace. A workspace's repos are those whose home it is, plus any repo one of its lanes ran on. The list is non-exclusive. No join table is needed.
- **Memory notes** of scope `workspace` carry the workspace id. User and repo notes ignore the column.
- **Artifacts** belong to a lane, a run and the lane's workspace.

Store code goes in a new `internal/store/workspaces.go`, next to `repos.go`, with `InsertWorkspace`, `GetWorkspace`, `WorkspaceByName`, `ListWorkspaces`, `SetWorkspaceStatus`, `WorkspaceRoot` (which resolves `''` and relative roots against `$AK_HOME`) and `RootWork`. `RootWork` returns the lanes that aren't closed, and the pending, claimed and dead submits, whose `lanes.repo`, `lanes.worktree` or payload `$.repo` is under a root. It uses the path-prefix match `RepoWork` uses for submits (`internal/store/repos.go:285-286`), for lanes too.

### How a lane picks its workspace

The captain resolves it at submit, in this order:

1. **Explicit.** `submit_task` and `ak submit -workspace NAME`. An unknown name is refused, and so is an archived one, with the fix (`unarchive_workspace`).
2. **From the repo.** The repo's home workspace. If the home is archived the submit is refused with the fix: `unarchive_workspace`, name another workspace, or `add_repo -workspace` to change the home.
3. **Default.** Otherwise `default`.

The captain writes the resolved id into the submit payload. The supervisor uses it as written and checks only that the workspace is still active. So a repo home change after a submit doesn't reroute queued work, and the submit receipt stays true. A payload from an older client has no workspace field. The supervisor resolves that one from the repo's home when it takes it, since that client couldn't.

A lane in a named workspace on a repo whose home is elsewhere is allowed. It doesn't change the repo's home. The submit result says which workspace the lane went to and why ("from the repo's home"), so the captain can tell the user.

The supervisor sets the worktree to `<root>/worktrees/<lane>` in place of `$AK_HOME/worktrees/<lane>` (`internal/supervisor/captain.go:741`). For `default` that's the same path as today.

### Older supervisors

An older `ak` supervisor would put a named workspace's lanes in `$AK_HOME/worktrees`, give their workers no workspace notes and save no artifacts. Two checks stop it, the same pair that protects repo accounts.

- **A live check at submit.** When a submit resolves to a workspace other than `default`, or `add_repo` sets a home, the captain reads the current leader. If it is alive and lacks `workspace_epoch`, the call is refused with "not submitted, nothing was queued", the way an account is checked today (`internal/supervisor/registry.go:146-150`). This covers an old supervisor that is already running when the first named lane is submitted.
- **A guard at leadership.** A `leader_workspace` trigger, like `leader_account` (`internal/store/store.go:357-366`), refuses leadership to a supervisor without `workspace_epoch` while any of these exist: a lane that isn't closed with `workspace_id != 0`, a pending, claimed or dead submit whose payload names a workspace, or a repo with a home workspace. Closed lanes don't count, as with `leader_skills` (`internal/store/store.go:368-375`). A homed repo counts on its own, since an old supervisor would misfile the next submit on it.

### Memory scope order

There are three scopes. The brief lists them in this order, and the brief's header says that where notes disagree, the earlier one wins.

| scope | applies to | budget | tier default | who writes it |
|---|---|---|---|---|
| user | every lane | 3000 | pinned | the user |
| workspace | lanes in one workspace | 4000, plus 2000 unreviewed | aging | the user, or a worker's suggestion the user confirmed |
| repo | lanes on one repo | 6000, plus 2000 unreviewed | aging | the user, or a worker's suggestion the user confirmed |

`default` has no workspace notes. A note for all work is a user note, so a third global scope would only confuse. That's also what keeps a default lane's memory section identical to today's.

Code changes:

- `internal/memory/memory.go:24-28` gets `Workspace = "workspace"`. `Budget` (`internal/memory/memory.go:89-97`) returns 4000 for it, and 2000 for its unreviewed notes. `Add`, `find`, `fit` and `Curate` (`internal/memory/memory.go:377`, `:481`, `:564`, `:651`) key a scope by `(scope, workspace_id, repo)` in place of `(scope, repo)`.
- `Reinforce` (`internal/memory/memory.go:731-745`) takes the lane's workspace and skips a workspace note of any other workspace, the way it skips another repo's note today. `memory_used` is worker input, so a lane in one workspace must not keep another's notes alive.
- `memory.Load` (`internal/memory/brief.go:20-31`) takes the workspace too and fills a new `Set.Workspace` list. `Section` (`internal/memory/brief.go:54`) counts workspace notes in its empty check, so a lane whose only notes are workspace notes still gets a section. It writes "From the user", then "About this workspace (name)", then "About this repo" (`internal/memory/brief.go:80-81`). `widest` and `line` (`internal/memory/brief.go:90`, `:101-106`) give workspace notes the same stale label repo notes get.
- The 16 KB cap on the section stays. When notes don't fit, repo notes drop before workspace notes, and workspace notes before user notes.
- The index `memory_scope` (`internal/store/schema.sql:317`) gains the workspace column.

### A worker's suggested lesson

Today a worker's `remember` always writes an unreviewed repo note (`internal/supervisor/memory.go:62-73`). That stays the default. `remember` gains `scope`, which takes `repo` or `workspace`. A worker in `default` can't pick `workspace`, and is told to use `repo`.

The flow is the one `docs/memory.md:18-20` already describes, with one more scope:

1. The note is saved as `unreviewed`, with `source = worker`, `lane_id` and now `run_id`. It stays out of every brief.
2. The captain shows it quoted, under the lane, and asks the user.
3. `confirm_memory` makes it active in the scope the worker picked. The user can also confirm it into another scope with `confirm_memory scope=workspace` or `scope=user`. That is a promotion.
4. Rejecting it archives it, as today.

A promotion never edits a note in place. It writes a new active note in the new scope, sets its `promoted_from`, and archives the old one with `replaced_by` pointing at the new one. The new note keeps the old `source`, `lane_id` and `run_id`. So `list_memory` can always say "suggested by lane l1234 run 2, confirmed by you on 2026-12-20". An audit row records the confirm, with ids only, since audit rows are printed unquoted (`internal/supervisor/memory.go:83-85`).

The user can promote any live note with `promote_memory` (`ak memory promote [-scope S] [-workspace W] [-keep] ID`), for example a repo note that turned out to hold for the whole workspace.

- Into workspace scope, the workspace comes from the note's lane. A note with no lane (one the user wrote) has none, so `-workspace` is required for it. `default` is refused.
- A repo note is used by every workspace that has lanes on the repo. Promoting it into one workspace ends that coverage elsewhere, so the result says so. `-keep` keeps the original as well.
- Workers can never promote, confirm or write user notes. That rule is unchanged.

Archived workspaces' notes don't age while archived, since `Curate` skips them. What happens to the clock on unarchive is a follow-up (Q4). The preferred fix skips the archived interval in `Expired` and leaves `reinforced_at` as it was.

### Artifacts and how report lanes save them

Each run gets `AK_ARTIFACTS`, a directory inside its own run dir, `<run dir>/artifacts`. Run dirs are already fresh for each incarnation (`internal/supervisor/runs.go:60-65`), so nothing from run 1 can be counted as run 2's. Every brief, default lanes included, gets one line saying a worker may write files worth keeping there.

There is no fallback in the worktree. A `.ak-artifacts/` there would show up in `git status`, since git reads `info/exclude` from the common git dir and not from a linked worktree's admin dir. It would then either be committed or make `Dirty` refuse to land the lane (`internal/devlane/git.go:642`, `:754`). Writing the common `info/exclude` would edit the user's own checkout. So the sandbox has to bind `<run dir>/artifacts` writable, while the rest of the run dir stays read-only as `docs/sandbox.md:71` says. Phase 4 updates `docs/sandbox.md` to list it. Until the sandbox lands, workers run unsandboxed and can write there already.

**When.** Artifacts are saved at every run end, not only on `complete`. `needs_decision`, `blocked`, `fail` (`internal/supervisor/events.go:107-113`), a crash relaunch, a grace timeout and a cancel all end a run. Each path ends in `endRun` (`internal/supervisor/runs.go:253`). `endRun` writes an `artifacts` effect intent keyed by the run id, in the same transaction. After the commit the supervisor runs the effect (`internal/app/effect.go:11-21`), off the event loop, like worktree prep. An intent left by a crash is picked up on restart.

**How.** The effect never holds the database while it copies:

1. `Find` checks for rows with this run id. If they're there, it's done.
2. `Do` copies outside any transaction into `<root>/artifacts/<lane>/<inc>.partial/`, then renames it to `<inc>/`. A crash leaves only a `.partial` dir, which the retry replaces. The session has already exited, so the source doesn't change between tries.
3. One short transaction inserts the rows.
4. After the commit, the run dir's copy is removed. When both are on one filesystem the copy is a hard link, so there is never a second copy at all. The run dir is the kernel's scratch, so this is the kernel cleaning its own state (`VISION.md:23`).

**Names.** Worker files go under `worker/` and the kernel's own under `kernel/`, so they can't clash. A report lane's findings are saved by the kernel as `kernel/report.md`, from `lanes.report`, on the report's `complete`. It doesn't count against the worker's quota. `lanes.report` stays the source of truth for `show_lane`.

The rules for worker files are the kernel's, since they are worker data (`VISION.md:45-49`):

- Regular files only. Symlinks, devices and anything resolving outside the directory are skipped.
- At most 200 files and 100 MB per run, set in config. Over that, the rest are skipped.
- Names are cleaned the way memory text is cleaned (`internal/memory/memory.go:199-235`). Control and invisible characters are dropped.
- Two files that clean to the same name keep the first in sorted order. Each later one gets `-2`, `-3` before its extension. The row keeps the original in `source`. The order is fixed, so every retry gives the same names.
- The kind comes from the extension, never from what the worker says.
- Every skip and rename is listed in the lane's audit, by name only.

A worker can name files with `complete`'s new `artifacts` field to add a one-line caption. It's optional. Anything in `AK_ARTIFACTS` is saved either way.

**Sizes.** Artifact rows hold their bytes, so artifact totals are a sum over rows. A workspace's full disk use (clones, worktrees) is measured by the supervisor once a day and by `ak workspace du NAME` on demand, and saved in `disk_bytes` and `disk_at`. `list_workspaces` shows the saved value and its age. It never walks a tree.

Logs: the kernel's own run logs stay in the run dir. `ak artifacts save-logs LANE` copies a run's logs into `kernel/logs/` of its artifacts when the user wants to keep them with the work.

### Data

`<root>/data` is the user's. The kernel creates it empty and never writes to it. A worker gets its path as `AK_WORKSPACE_DATA`. Under the sandbox it is bound read-only. An app may ask the kernel to save its own files there through the same effect path as artifacts, under `data/<app>/`.

### Captain tools, worker tools and CLI

| MCP tool | CLI | what it does |
|---|---|---|
| `list_workspaces` | `ak workspace list [-archived] [-removed]` | each workspace with its scope, root, repos, open lanes, notes, artifacts and last measured size |
| `show_workspace` | `ak workspace show NAME` | one workspace in full, its lanes newest first, closed ones included |
| `add_workspace` | `ak workspace add [-root DIR] [-scope TEXT] NAME` | make one. The root defaults to `$AK_HOME/workspaces/NAME` |
| `archive_workspace` | `ak workspace archive [-force] NAME` | stop new work in it. Files and notes stay |
| `unarchive_workspace` | `ak workspace unarchive NAME` | bring it back |
| `move_workspace` | `ak workspace move NAME DIR` | move its root |
| `remove_workspace` | `ak workspace remove [-delete-files] NAME` | DESTRUCTIVE. Only when the user asks |
| none | `ak workspace repair NAME` | finish or roll back a move a crash cut short, when no supervisor runs |
| none | `ak workspace du NAME` | measure its disk use now |
| `list_artifacts` | `ak artifacts list [-workspace W] [-lane L]` | artifacts with their paths, newest first |
| `promote_memory` | `ak memory promote [-scope S] [-workspace W] [-keep] ID` | move a live note to another scope |

Changed tools:

- `submit_task` and `ak submit` take `workspace`.
- `add_repo` and `ak repo add` take `workspace`, which sets the home. Calling `add_repo` again changes it, as it does for delivery and base (`docs/repos.md:20`). `-workspace default` clears it. A managed clone made for a repo with a home goes to `<root>/repos/<name>`. Existing clones stay where they are.
- `list_lanes`, `list_repos` and `list_memory` take a `workspace` filter. `add_memory` takes `workspace` as a scope. `confirm_memory` takes `scope`.
- Worker `remember` takes `scope`. Worker `complete` takes `artifacts`.
- `ak mcp-captain`'s instructions name each workspace with its scope in one line, so routing fits inside the 4096-byte limit (`docs/memory.md:12`).

### Archive, move and remove

All three refuse while `RootWork` finds anything for the root: a lane that isn't closed, or a pending, claimed or dead submit, in any workspace, whose repo or worktree is under the root. That covers a lane in workspace B that runs on a clone inside A's root. All three also refuse while the workspace has its own lanes that aren't closed or submits queued. `default` refuses all three.

**Archive** sets `status = archived`. An archived workspace takes no submits and is hidden from `list_workspaces` unless asked. Nothing on disk changes. `-force` lets the workspace's own open lanes run to the end and withdraws its open handoffs (section 5). It never stops or discards a lane. `RootWork` from other workspaces still refuses, since that doesn't depend on this workspace.

**Move** renames the root to a new directory on the same filesystem. Across filesystems it is refused with advice to copy it and `add_workspace -root` the copy. The target must pass the root checks above. The steps:

1. In one transaction: check the refusals, then set `moving_to` to the resolved target. From here submits that resolve to this workspace, or to a repo path under its root, are refused with "a move is in progress".
2. Rename the root.
3. In one transaction: the kernel sets `root`, `moved_from`, clears `moving_to` and sets `repair = 1`. The factory's `WorkspaceMoved` hook, in the same transaction, rewrites every stored path that starts with the old root: `repos.path` for clones inside it, and `lanes.repo` and `lanes.worktree` for every lane in any workspace. Artifact rows hold relative names, so they need nothing.
4. The factory's `RepairMoved` hook runs `git -C <lane.repo> worktree repair <lane.worktree>` for each lane whose repo or worktree moved, including lanes whose clone is outside the root. Plain `git worktree repair` with no path doesn't fix a worktree that moved together with its clone. Then the kernel clears `repair`.

**Recovery.** `store.Open` never runs git or renames anything. A plain `ak` command that opens the store only sees `moving_to` or `repair` and says "workspace billing has a move to finish". The repair is run by the supervisor at startup, as the one leader, or by `ak workspace repair NAME`, which refuses while a supervisor leads. It decides from what is on disk:

| `moving_to` set, and | then |
|---|---|
| old root present, target absent or empty | roll back: clear `moving_to` |
| old root absent, target holds a marker with this id | roll forward: steps 3 and 4 |
| both present and not empty, or neither | refuse, raise an attention item and leave both for the user |

With `repair = 1` and no `moving_to`, it runs step 4 again. `git worktree repair` is safe to repeat.

**Remove** is the only path that deletes, and only when the user asks. It's refused unless the workspace is archived. It's also refused while any repo has it as home, with the fix: `add_repo -workspace` another workspace, or `default`. Without `-delete-files` it marks the row `removed`, archives its notes with the reason "workspace removed", and leaves every file. Lanes and artifact rows keep the id as history.

With `-delete-files` it first checks the marker and the resolved root again. Then it deletes only what the kernel made: `worktrees/`, `runs/`, `artifacts/`, `data/` and clones in `repos/` that the registry marks as managed. The factory's `RemoveCheck` hook runs the clone checks `remove_repo` runs (`internal/devlane/registry.go:48-64`) on each clone first, and the whole remove is refused with the list if any would lose work. Anything else in the root is left, and the result names it. The root itself goes only if it's then empty. An adopted root is never deleted by default: its kernel-made subdirs go only with `-delete-files -adopted`, and the root stays.

### Cleanup and retention

The kernel cleans only its own scratch state (`VISION.md:23`). With workspaces that stays as it is:

| what | removed by the kernel? | when |
|---|---|---|
| a lane's worktree and branch | yes | `cleanup_lane`, a merged PR, `discard_lane`, as today (`internal/devlane/git.go:476`) |
| a review lane's worktree | yes | as today |
| a run's `artifacts/` source | yes | once the workspace copy commits. It is the kernel's scratch |
| artifacts in the workspace | never | only `remove_workspace -delete-files` |
| `data/` | never | only `remove_workspace -delete-files` |
| run dirs and logs | never | as today |
| memory notes | never deleted | archived by aging, budgets or the user, as today (`docs/memory.md:34`) |
| workspace rows | never | a removed workspace stays as a tombstone |

Since artifacts are saved at every run end, a lane's cleanup can't lose them. That answers "the previous workspace is gone". Since nothing ages out, disk use grows. `list_workspaces` shows each workspace's measured size, and the catch-up mentions any workspace over a size the user sets. It's the user's call what to remove.

### The kernel and app split

Workspace is a kernel concept, like lanes and memory (`docs/design/kernel-app-split.md`, R4). The kernel's workspace code doesn't run git, and a feed app can use it with no repo at all.

- **The kernel owns** the `workspaces` and `artifacts` tables, `lanes.workspace_id`, the workspace memory scope, `AK_ARTIFACTS` and `AK_WORKSPACE_DATA`, artifact saving, root checks, the rename in a move, the deletes in a remove, handoffs, and the captain tools above.
- **The factory app owns** `repos.workspace_id` (it moves with `repos` into the factory's tables in split phase 4), the rule that picks a workspace from a repo, clones under `<root>/repos`, worktrees under `<root>/worktrees`, and three hooks: `WorkspaceMoved(tx, old, new)` rewrites its stored paths, `RepairMoved(ctx, ws)` runs `git worktree repair`, and `RemoveCheck(ctx, ws)` runs the clone checks. The kernel calls them and never runs git itself.
- The `Kernel` service interface (`internal/app/app.go:177-194`) gains `Workspace(id int64) (WorkspaceInfo, error)`, so an app's `Acquire` can read the root. `Acquire` and `Release` (`internal/app/app.go:153-154`, `:167-169`) call the lane's working dir its "workspace" today. Those comments change to "working dir", so the word means one thing.
- Submit resolution has a hook: the app's `Submit` returns a suggested workspace, and the kernel applies explicit > app's suggestion > `default`. For the factory the suggestion is the repo's home. For a feed it could be the feed's own workspace.

### The dashboard

The dashboard (`docs/design/dashboard.md`, being written in parallel) is a consumer. It reads the same store calls behind `list_workspaces`, `show_workspace`, `list_artifacts` and the handoff list, and groups lanes by workspace. This design doesn't depend on it.

### Ideas weighed from other tools

- **Infinitary's scoped knowledge.** We take the layered scopes and the fixed order. We leave out retrieval by a model, for the reason in Options.
- **Paloma's artifacts.** We take artifacts as first-class outputs with a row each, listed per lane and workspace.
- **Paloma's "previous workspace is gone".** Our answer is that a workspace is never removed by the kernel, and artifacts are saved out of the run before any cleanup.
- **Paloma's session groups.** A workspace is the group. We don't add a second, lighter grouping. A tag on a lane can come later if people want one inside a workspace.
- **firstmate's second mates.** A scope sentence per workspace, a captain session bound to one, and handoffs between them. Section 5.

## 5. Routing and handoffs between workspaces

This borrows from firstmate's second mates. There, each persistent second mate has a `scope:` sentence and a non-exclusive project list. Intake routes by scope and the nature of the work, not by the clone list. A mate's replies come back through a durable channel, and the parent never reads the mate's chat. We take those ideas and keep the kernel's part deterministic.

### Scope

Each workspace has a `scope`, the user's own sentence for what belongs there. For example "MAI data pipelines work" next to "OSS Apache Spark and Celeborn". `list_workspaces` and the MCP instructions show it next to the repo list. The repo list stays non-exclusive: two workspaces can both use a repo. Routing goes by the scope and the nature of the work.

### Binding a session

A captain session can bind to one workspace, with `bind_workspace` or `ak mcp-captain -workspace NAME`. An unbound session works as today and sees everything. A bound one:

- submits into its workspace by default (an explicit `workspace` and a repo's home still come first, as below),
- filters `list_lanes`, `needs_attention` and `wait_attention` to its workspace, plus handoffs addressed to it,
- still gets a `catch_up` across all workspaces.

The binding lives in the MCP server process and is recorded in `captain_sessions` with a heartbeat, so the kernel and other sessions can tell whether a workspace has a live session.

### What the kernel enforces and what stays judgment

| | the kernel enforces | the captain decides |
|---|---|---|
| routing | a submit on a repo homed in another workspace goes there, and the result says "went to workspace X (the repo's home), which has its own session" | which workspace's scope a request fits, when no repo decides it |
| handoff | a durable item in the target's inbox with a correlation id, delivery to that workspace's sessions, the reply back to the sender's workspace, quoting | whether to hand off, and what to write |
| no fit | nothing | keep it in the current workspace, or offer `add_workspace` |
| memory | user notes stay global, workspace notes stay with their workspace, a handoff carries no notes | nothing |
| teardown | archive and remove refuse while handoffs to or from the workspace are open, unless forced | whether to force |

### Handoffs

When a bound session gets a request that belongs to another workspace, it hands it off instead of working on it in place.

```sql
CREATE TABLE IF NOT EXISTS handoffs (
  id           INTEGER PRIMARY KEY,
  corr         TEXT    NOT NULL UNIQUE,  -- correlation id, h-<random>, shown to both sides
  from_ws      INTEGER NOT NULL,
  to_ws        INTEGER NOT NULL,
  from_session TEXT    NOT NULL DEFAULT '',
  text         TEXT    NOT NULL,         -- the request, secret-checked
  status       TEXT    NOT NULL DEFAULT 'open', -- open | taken | answered | withdrawn
  taken_by     TEXT    NOT NULL DEFAULT '',
  reply        TEXT    NOT NULL DEFAULT '',
  created_at   INTEGER NOT NULL,
  updated_at   INTEGER NOT NULL
)

CREATE TABLE IF NOT EXISTS captain_sessions (
  id           TEXT    PRIMARY KEY,      -- random, per MCP server process
  workspace_id INTEGER NOT NULL,
  pid          INTEGER NOT NULL,
  pid_start    TEXT    NOT NULL,
  bound_at     INTEGER NOT NULL,
  seen_at      INTEGER NOT NULL
)
```

`attention` (`internal/store/schema.sql:262-268`) gains `workspace_id INTEGER NOT NULL DEFAULT 0`, so an inbox can be filtered by workspace.

The flow:

1. The sender calls `handoff(workspace, text)`. In one transaction the kernel inserts the row and an attention item, kind `handoff`, key `handoff:<id>`, in the target workspace. The text goes through the same secret check as a task (`docs/memory.md:40`).
2. A session bound to the target gets it from `wait_attention`, with the correlation id. If none is bound, it waits in the inbox, and `catch_up` and an unbound session show it.
3. That session calls `take_handoff(id)`, then works on it, usually by submitting lanes in its own workspace.
4. It calls `reply_handoff(id, text)`. The kernel records the reply and raises a `handoff_reply` attention item in the sender's workspace with the same correlation id.
5. The sender's `wait_attention` returns the reply, quoted. The sender never reads the other session's chat. Text crossing sessions is treated as data, the same as worker text (`VISION.md:43-49`).

`withdraw_handoff(id)` cancels one that isn't answered. `list_handoffs` shows a workspace's open handoffs in both directions.

### Teardown and bearings

`archive_workspace` and `remove_workspace` refuse while handoffs to or from the workspace are open or taken. `archive_workspace -force` withdraws them and tells the other side. Removing still needs every lane closed, since forcing must never discard work.

`catch_up` groups what happened by workspace, across all of them, for bound and unbound sessions alike. `list_workspaces` is the bearings view: each workspace with its scope, open lanes, open handoffs, whether a session is bound, and what needs the user.

## 6. Phases

| Phase | Work | Files | Tests | Days |
|---|---|---|---|---|
| 1 | Store. The `workspaces` and `artifacts` tables, the new columns, the `default` row with id 0 inserted on open, root checks, `RootWork`, the `leader_workspace` guard | `internal/store/schema.sql`, `internal/store/store.go`, new `internal/store/workspaces.go`, new `internal/store/artifacts.go` | new `internal/store/workspaces_test.go`: a saved pre-workspace `ak.db` opens with a `default` row and every lane reads 0. Roots that exist with files, sit under a symlink alias of another root, contain `$AK_HOME` or nest in another root are refused. A removed name can be reused with a new id that sees none of the old history. The guard refuses an old leader for an open named lane, a dead submit naming a workspace and a homed repo, and not for a closed named lane. `RootWork` finds a lane of workspace B on a clone under A's root | 3 |
| 2 | Submit and tools. Resolution at submit, the id in the payload, the live leader check, worktree under the root, review and judge lanes follow the parent, `add_workspace`, `list_workspaces`, `show_workspace`, the `workspace` arguments | `internal/captain/service.go`, new `internal/captain/workspaces.go`, `internal/captain/mcp.go`, `internal/supervisor/captain.go`, `internal/supervisor/review.go`, `internal/supervisor/judge.go`, `cmd/ak/main.go`, new `cmd/ak/workspace.go` | new `internal/captain/workspaces_test.go`: explicit, from repo and default each pick right. An archived workspace or archived home is refused. A home change after submit leaves the queued submit's workspace as it was. `internal/captain` test with both startup orders: an old supervisor already running refuses the first named submit, and a named submit queued first makes an old supervisor's leadership fail. `cmd/ak/e2e_test.go`: a lane in a named workspace gets its worktree under the root and lands. A default lane's worktree path is unchanged | 3 |
| 3 | Memory. The workspace scope, budgets, brief order, `Reinforce`, `Section` and stale labels for the scope, worker `remember` scope, `confirm_memory scope`, `promote_memory` with `-workspace` and `-keep`, provenance | `internal/memory/memory.go`, `internal/memory/brief.go`, `internal/supervisor/memory.go`, `internal/supervisor/events.go`, `internal/worker/worker.go`, `internal/captain/memory.go`, `cmd/ak/main.go` | `internal/memory/memory_test.go`: a default lane's memory section is byte-identical to a golden from before the change. The order is user, workspace, repo, and repo notes drop first. A lane with only workspace notes gets a section. A worker's workspace note is in no brief until confirmed. A worker can't reinforce another workspace's note. A promotion keeps `lane_id` and `run_id` and sets `promoted_from`. Promoting a lane-less note without `-workspace`, or into `default`, is refused. A worker can't promote | 3 |
| 4 | Artifacts. `AK_ARTIFACTS` and its brief line, the save effect at every run end, copy outside the transaction, hard link or remove the source, `worker/` and `kernel/` names, clash suffixes, `kernel/report.md`, `list_artifacts`, `save-logs`, `du`, the sandbox bind | new `internal/artifact/artifact.go`, `internal/supervisor/runs.go`, `internal/supervisor/events.go`, `internal/devlane/brief.go`, `internal/worker/worker.go`, `internal/captain/mcp.go`, `cmd/ak/main.go`, `docs/sandbox.md` | new `internal/artifact/artifact_test.go`: a symlink, a device and a path escaping the dir are skipped. The caps hold. Two names that clean the same get `-2`, the same on every retry. A worker's `report.md` and the kernel's both survive. `internal/supervisor` tests: a lane that asks `needs_decision` then completes has both runs' files. A lane that ends in `fail` keeps its files. Killed after the copy and before the rows, the retry saves each file once and leaves no `.partial`. The run dir's copy is gone after the commit. `cmd/ak/e2e_test.go`: a report lane's `kernel/report.md` is still listed after `cleanup_lane` | 4 |
| 5 | Archive, unarchive, move, remove, recovery, the factory hooks, and the size line in catch-up | `internal/store/workspaces.go`, `internal/captain/workspaces.go`, `internal/app/app.go`, new `internal/apps/factory/workspace.go` (or `internal/devlane/workspace.go` before split phase 3), `internal/memory/memory.go` (`Curate` skips archived), `internal/supervisor/supervisor.go`, `cmd/ak/workspace.go` | `internal/captain/workspaces_test.go`: each is refused while `RootWork` finds a lane or a pending, claimed or dead submit, including a lane of another workspace on a clone under the root. Move rewrites `repos.path`, `lanes.repo` and `lanes.worktree`, and after it `git worktree list` in each clone shows every worktree at its new path, not prunable, including a clone outside the root. A crash after step 1 rolls back, after step 2 rolls forward, and after step 3 repairs. Both roots present refuses. A plain `ak status` during a cut-short move runs no git. Remove refuses while a repo is homed there. Remove without `-delete-files` leaves every file. With it, unknown files in the root stay, a clone with unpushed commits refuses, and an adopted root keeps its root. `default` refuses all four | 4 |
| 6 | Run dirs under the root. A per-run `layout` so old runs still resolve. One resolver used by writers, recovery and readers | `internal/supervisor/runs.go:60-65` (`RunDir`, and `LastScreen` at `:133-139`), `internal/supervisor/verify.go:88-90` (`LastCheckLog`), `internal/supervisor/supervisor.go:311`, `internal/adapter/term/term.go:248-270` (`RunWorkDir` trusts a judge's work dir only under `$AK_HOME/runs`), `internal/adapter/claude/trust.go:60`, `internal/adapter/copilot/copilot.go:242`, `cmd/ak/main.go:803,820`, `internal/captain/service.go:957,971` | `internal/supervisor` tests: a lane with run 1 in the legacy layout and run 2 under its root shows both screens and the newest checks log. A check pid left in a named workspace's run dir is found on restart. A judge lane in a named workspace launches and its work dir is trusted. Default lanes' run dirs are unchanged | 2 |
| 7 | Docs and plugin | new `docs/workspaces.md`, `docs/memory.md`, `docs/repos.md`, `docs/cli.md`, `docs/sandbox.md`, the captain skill | the skill text matches the tools (`internal/captain/skills_test.go`) | 1 |
| 8 | Routing and handoffs. `scope`, `captain_sessions`, `bind_workspace`, `handoffs`, `attention.workspace_id`, the handoff tools, filtered inboxes, `catch_up` by workspace | `internal/store/schema.sql`, `internal/store/store.go`, new `internal/store/handoffs.go`, `internal/store/attention.go`, new `internal/captain/handoff.go`, `internal/captain/service.go` (`WaitAttention` at `:865`), `internal/captain/catchup.go`, `internal/captain/mcp.go`, `cmd/ak/main.go`, the captain skill | new `internal/store/handoffs_test.go`: a handoff and its reply survive a reopen, keep one correlation id, and move open, taken, answered. new `internal/captain/handoff_test.go`: a session bound to B gets A's handoff from `wait_attention` and a session bound to C doesn't. The reply reaches A's session with the correlation id, quoted. A submit from a session bound to A on a repo homed in B goes to B and says so. Archive refuses with an open handoff, and `-force` withdraws it and tells the sender. A handoff with a token in it is refused. `catch_up` from a bound session lists every workspace | 3 |

That's about 23 days. Phase 1 can start now. It touches `internal/store` only, so it doesn't wait on the split. Phases 2 and 4 touch submit and run ends, so they land after any split phase in flight and rebase on it. Phase 8 starts only after phases 1 to 5 ship.

## 7. Risks

- **Moving a root breaks git links.** A worktree's `.git` file and its clone's `worktrees/` hold absolute paths. Mitigation: move only with `RootWork` empty, rewrite every stored path, run `git worktree repair` with each worktree's path, record the target before the rename, and refuse across filesystems.
- **Deleting what isn't ours.** Mitigation: roots must start absent or empty, symlinks are resolved, nesting is refused, the marker is checked before any delete, only kernel-made subdirs go, and adopted roots stay.
- **A third scope makes briefs bigger.** Mitigation: its own budget, the existing 16 KB cap, and a fixed drop order.
- **Disk grows without bound**, since nothing ages out. Mitigation: measured sizes in `list_workspaces` and a catch-up line past the user's threshold. Removing stays the user's call.
- **Worker files reach the user's disk.** Mitigation: the copy rules above, the caps, and no execution of anything saved. Files are shown by path, and a file's name or content never shapes the kernel's advice.
- **"Workspace" already means the working dir** in `internal/app/app.go`. Mitigation: rename those comments in phase 2, before the word shows up in tools.
- **An older `ak` on the same `ak.db`.** Mitigation: the live check at submit, the `leader_workspace` guard, and every new column defaulting to today's behavior.
- **Handoffs turn into chat between models.** Mitigation: a handoff is one request and one reply, quoted as data, with the user's session on each side. The kernel never acts on handoff text.

## 8. Open questions

- Q1. Should a workspace be renamable? With immutable ids it's one column, so it could be allowed any time.
- Q2. Should repo notes follow a repo into a workspace? This design keeps repo notes global, since a repo's build and test facts hold in any workspace.
- Q3. `docs/design/kernel-app-split.md` Q1 asks whether memory should stay keyed by repo. A workspace scope is the generic "subject" key that question asks for. Repo scope could then become a factory scope.
- Q4. Follow-up: unarchive and aging. Notes don't age while archived, but on unarchive they'd age from their real `reinforced_at`. The preferred fix is to record archived intervals and skip them in `Expired`, rather than rewrite `reinforced_at` and lose the real date.

## 9. Review response notes

Two reviews of v0.1 (astra and opus) were checked against the code at this branch's head. Every finding held. None were dropped.

| Finding | Verified at | Resolution |
|---|---|---|
| astra 1, opus B3: a crash mid-move loses the target | v0.1 set only `moved_from` | `moving_to` written before the rename, a recovery table, repair by the supervisor or `ak workspace repair`, never by a plain open |
| astra 2, opus B4: a move strands other workspaces' lanes, `lanes.repo` not rewritten | `internal/supervisor/captain.go:714,740`, `internal/supervisor/prep.go:71`, `internal/store/repos.go:275-290` | `RootWork` with a prefix match over lanes and pending, claimed and dead submits in every workspace. `lanes.repo` rewritten with `repos.path` |
| astra 3, opus N5: a custom root isn't proof of ownership | v0.1 allowed any unique path | absent or empty roots, symlinks resolved, no nesting, a marker file, only kernel-made subdirs deleted, adopted roots kept |
| astra 4, opus B6: the guard misses a running old supervisor and repo-homed submits | `internal/store/store.go:357-375`, `internal/supervisor/registry.go:146-150` | a live leader check at submit and `add_repo`, a trigger that counts homed repos, and a test of both startup orders |
| astra 5, opus B1: artifacts shared across runs, or lost on runs that don't complete | `internal/supervisor/events.go:105-124`, `internal/supervisor/runs.go:60-65` | a fresh per-run dir and a save effect from `endRun` on every run end |
| opus B2: `.ak-artifacts/` isn't ignored in a linked worktree | `internal/devlane/git.go:642`, `:754`. Opus tested it on git 2.56.1 | no worktree fallback. The sandbox binds `<run dir>/artifacts` writable |
| opus B5: `git worktree repair` with no path fixes nothing | opus tested it on git 2.56.1 | `git -C <lane.repo> worktree repair <worktree>` per lane, clones outside the root included, in the phase 5 test |
| astra 6, opus N6: removal orphans history and repo homes | `internal/supervisor/registry.go:34,60` | immutable ids, tombstones, and remove refused while a repo is homed there |
| astra 7, opus N4: phase 6 loses earlier runs and judge trust | `internal/supervisor/runs.go:133-139`, `internal/supervisor/verify.go:88-90`, `internal/adapter/term/term.go:248-270` | a per-run `layout` column, one resolver, the full file list, and a judge-lane test |
| astra 8, opus N2: artifact name clashes | `internal/app/effect.go:41-50` | `worker/` and `kernel/` namespaces, fixed-order suffixes, both tested |
| opus N1: R6 vs the brief | `internal/devlane/brief.go:49-56` | R6 narrowed to the memory section. Every brief gets the `AK_ARTIFACTS` line |
| opus N3: `Reinforce` and `Section` ignore the new scope | `internal/memory/memory.go:744`, `internal/memory/brief.go:55`, `:103` | both scoped, stale labels too, and a cross-workspace reinforce test |
| opus N7, astra trade-off: `promote_memory` can't name a workspace | `internal/store/schema.sql:307-308` | `-workspace`, required with no lane, `default` refused, and `-keep` for repo-wide coverage |
| opus N8: copy cost, double storage, size walks | `internal/supervisor/events.go:108-110` | copy outside the transaction, rows inside, hard link or remove the source, and sizes from rows or a daily measure |
| trade-off: should a home change reroute queued work | | no. The workspace is resolved at submit and written into the payload |
| trade-off: the kernel still runs git in a move | | factory hooks `WorkspaceMoved`, `RepairMoved` and `RemoveCheck`. The kernel core stays git-free (R8) |
| trade-off: the guard over closed lanes | `internal/store/store.go:371` | open lanes, pending, claimed and dead submits, and homed repos. Not closed lanes |
| trade-off: an absolute root for `default` | | derived from `$AK_HOME` at runtime. Named roots under `$AK_HOME` stored relative |
| trade-off: resetting the clock on unarchive | | a follow-up (Q4). Skip the archived interval, keep `reinforced_at` |

One detail in the findings was refined rather than taken as written. `RepoWork` matches lanes by exact path and only submits by prefix (`internal/store/repos.go:280`, `:285-286`). `RootWork` uses the prefix match for both, since a lane's worktree can be under a root its repo isn't.
