# Workspaces

**Status:** Proposed
**Author:** vsowrirajan
**Version:** 0.1 (2026-12-17)

## 1. Problem

A body of work in agent-kernel has no home. Its pieces are spread across the kernel's state, each keyed a different way.

- Repos are in a global registry, the `repos` table (`internal/store/schema.sql:326-335`, `docs/repos.md:3`). A managed clone goes to `$AK_HOME/repos/<name>` (`internal/captain/repos.go:28-29`).
- Worktrees are per lane, always at `$AK_HOME/worktrees/<lane>` (`internal/supervisor/captain.go:741`, `internal/supervisor/review.go:27`).
- Run files and logs are per lane and run, at `$AK_HOME/runs/<lane>/<inc>` (`internal/supervisor/runs.go:60-62`).
- Memory has two scopes, user and repo (`internal/memory/memory.go:24-28`, `docs/memory.md:5-6`). A repo note is keyed by the origin URL (`internal/memory/memory.go:270-296`).
- A report lane's findings live only in the `lanes.report` column (`internal/store/schema.sql:59`). Anything else a report produces (a screenshot, an eval result, a log worth keeping) stays in a worktree that cleanup removes (`internal/devlane/git.go:476`).

So nobody can say "show me everything about the billing migration" or "archive the Q3 eval work". There's no place for a lesson that holds across three repos of one project but not across all of the user's work. When a lane is cleaned up, whatever it made that wasn't on its branch is gone. That is the same complaint Paloma users make: "my previous workspace is gone".

## 2. Requirements

- R1. A named workspace is the durable container for one body of work. Its repos, worktrees, lanes, memory notes, artifacts and data are all found from it, and its files live under one root, `$AK_HOME/workspaces/<name>` by default.
- R2. Workspaces can be listed, archived, unarchived and moved. Lanes being cleaned up never removes anything in a workspace except the lane's own worktree.
- R3. Memory gets a workspace scope between user and repo. The order is user > workspace > repo. A worker can only suggest a lesson. It reaches later briefs only after the user approves it, and the note keeps its provenance.
- R4. Artifacts (reports, logs, screenshots, eval results) are saved to the workspace when a lane completes, with a row that says which lane and run made them.
- R5. Every lane has a workspace. It is named at submit, taken from the repo, or the default workspace. Nothing breaks for a user who never names one.
- R6. Upgrading changes no behavior. Existing lanes, repos, notes and paths stay exactly where they are, and a default lane's brief is byte-identical to today's.
- R7. The kernel never deletes user data on its own (`VISION.md:22-23`, `VISION.md:82`). Only an explicit user request removes a workspace's files.
- R8. Workspace is a kernel concept. The factory app and future apps (the feeds) use it through the kernel. It does not depend on git.

Not in scope: agent swarms (`VISION.md:77`), sharing a workspace between users or machines, syncing workspaces to a remote, and nested workspaces.

## 3. Options

### Where the grouping lives

- **Tags on lanes.** A free-text label on each lane, like Paloma's session groups. It's cheap and fine for listing. But a tag has no root directory, no memory scope and no lifecycle, so it fails R1, R2 and R3.
- **One workspace per repo.** This reuses the registry. But a body of work often spans repos (a service, its client and its infra repo), and some work has no repo at all (a feed, an investigation). It fails R1 and R8.
- **A first-class workspace with its own table and root (recommended).** Lanes and notes point at it by name. Repos keep their global registry and get a home workspace. This is the only option that meets every requirement.

### How memory is scoped

- **Fold workspace notes into repo notes.** No new scope, but a lesson about the project then has to be copied into every repo and drifts.
- **Infinitary-style scoped knowledge.** Infinitary keeps knowledge at org, project and task levels and retrieves it by relevance. The layering is worth taking. Retrieval by a model is not: it would put a model call where a rule decides (`VISION.md:35`), and the brief's byte budgets already keep the set small.
- **A third scope with a fixed order (recommended).** User, then workspace, then repo. It's a rule, it's auditable, and it reuses the budgets, aging and review flow in `internal/memory/memory.go`.

### Where artifacts go

- **Leave them in the worktree.** That's today's behavior, and the cause of the complaint.
- **Keep them in the run dir.** Run dirs survive cleanup today, but they're keyed by lane and run, hold private kernel files (the token, the brief), and aren't something a user browses.
- **Copy them into the workspace on complete (recommended).** Paloma treats artifacts as first-class outputs listed next to the session. We do the same, with a table row for each file so they can be listed and found after the lane is gone.

## 4. Design

### Layout

```
$AK_HOME/workspaces/<name>/
  repos/<repo>/          clones the kernel makes for repos added to this workspace
  worktrees/<lane>/      lane worktrees, removed by cleanup_lane as today
  artifacts/<lane>/<inc>/ files saved from a lane's runs, never removed by the kernel
  runs/<lane>/<inc>/     run dirs (phase 6)
  data/                  the user's own files for this work, never written by the kernel
```

The default workspace is named `default` and its root is `$AK_HOME` itself. So its repos, worktrees and runs are the paths used today, and nothing moves on upgrade. Its artifacts go in `$AK_HOME/artifacts`.

A workspace name follows the repo name rule (`internal/store/repos.go:33-37`): letters, digits, `.`, `_` and `-`, starting with a letter or digit, no slash. `default` is reserved.

### Data model

One new table, one for artifacts, and new columns. All of them go into `schema.sql` and the `added` list (`internal/store/store.go:160`), which is how every column since the first release has been added.

```sql
CREATE TABLE IF NOT EXISTS workspaces (
  name        TEXT    PRIMARY KEY,
  root        TEXT    NOT NULL UNIQUE,         -- absolute path
  title       TEXT    NOT NULL DEFAULT '',     -- the user's words for it
  status      TEXT    NOT NULL DEFAULT 'active', -- active | archived
  created_at  INTEGER NOT NULL,
  archived_at INTEGER NOT NULL DEFAULT 0,
  moved_from  TEXT    NOT NULL DEFAULT ''      -- the last root, for the audit and for repair
)

CREATE TABLE IF NOT EXISTS artifacts (
  id         INTEGER PRIMARY KEY,
  workspace  TEXT    NOT NULL,
  lane_id    TEXT    NOT NULL,
  run_id     INTEGER NOT NULL,
  name       TEXT    NOT NULL,   -- the file's path under artifacts/<lane>/<inc>
  kind       TEXT    NOT NULL,   -- report | log | image | eval | file
  bytes      INTEGER NOT NULL,
  sha256     TEXT    NOT NULL,
  status     TEXT    NOT NULL DEFAULT 'saved', -- saved | missing
  created_at INTEGER NOT NULL,
  UNIQUE (run_id, name)
)
```

| table | new column | meaning |
|---|---|---|
| `lanes` | `workspace TEXT NOT NULL DEFAULT ''` | the lane's workspace, fixed at submit. `''` is `default` |
| `repos` | `workspace TEXT NOT NULL DEFAULT ''` | the repo's home workspace, used when a submit names none |
| `memory` | `workspace TEXT NOT NULL DEFAULT ''` | the workspace of a `workspace` scope note |
| `memory` | `run_id INTEGER NOT NULL DEFAULT 0` | the run whose worker wrote it, next to the `lane_id` it has today (`internal/store/schema.sql:308`) |
| `memory` | `promoted_from INTEGER NOT NULL DEFAULT 0` | the note this one was promoted from |
| `leader` | `workspace_epoch INTEGER NOT NULL DEFAULT 0` | the leader understands workspaces |

How things attach:

- **Lanes** point at one workspace by name. A review or judge lane takes its parent's. The lane's `worktree` path is still stored per lane (`internal/store/schema.sql:48`), so changing where new worktrees go never touches old lanes.
- **Repos** stay in one global registry, since a repo name must stay unique for `submit -repo NAME` (`docs/repos.md:28`). Each has one home workspace. A workspace's repos are those whose home it is, plus any repo one of its lanes ran on. No join table is needed.
- **Memory notes** of scope `workspace` carry the workspace name. User and repo notes ignore the column.
- **Artifacts** belong to a lane, a run and the lane's workspace.

Store code goes in a new `internal/store/workspaces.go`, next to `repos.go`, with `InsertWorkspace`, `GetWorkspace`, `ListWorkspaces`, `SetWorkspaceStatus`, `MoveWorkspace` and `WorkspaceWork` (the open lanes and queued submits, like `RepoWork` at `internal/store/repos.go:275`).

### How a lane picks its workspace

At submit, in this order:

1. **Explicit.** `submit_task` and `ak submit -workspace NAME`. An unknown name is refused, and so is an archived one, with the fix (`unarchive_workspace`).
2. **From the repo.** The repo's home workspace, when the registry has one.
3. **Default.** Otherwise `default`.

A lane in a named workspace on a repo whose home is elsewhere is allowed. It doesn't change the repo's home. The submit result says which workspace the lane went to and why ("from the repo's home"), so the captain can tell the user.

The supervisor resolves it again when it takes the submit, as it does for a repo's base and delivery (`docs/repos.md:35`). It sets the worktree to `<root>/worktrees/<lane>` in place of `$AK_HOME/worktrees/<lane>` (`internal/supervisor/captain.go:741`). For `default` that's the same path as today.

An older `ak` supervisor would put a named workspace's lanes in `$AK_HOME/worktrees`, give their workers no workspace notes and save no artifacts. The leader guard pattern already handles this for accounts and skills (`internal/store/store.go:206-210`, `internal/store/store.go:357-375`). A `leader_workspace` trigger refuses leadership to a supervisor without `workspace_epoch` while any lane or queued submit names a workspace other than `default`.

### Memory scope order

There are three scopes. The brief lists them in this order, and the brief's header says that where notes disagree, the earlier one wins.

| scope | applies to | budget | tier default | who writes it |
|---|---|---|---|---|
| user | every lane | 3000 | pinned | the user |
| workspace | lanes in one workspace | 4000 | aging | the user, or a worker's suggestion the user confirmed |
| repo | lanes on one repo | 6000, plus 2000 unreviewed | aging | the user, or a worker's suggestion the user confirmed |

`default` has no workspace notes. A note for all work is a user note, so a third global scope would only confuse. That's also what keeps a default lane's brief identical to today's.

Code changes:

- `internal/memory/memory.go:24-28` gets `Workspace = "workspace"`. `Budget` (`internal/memory/memory.go:89-97`) returns 4000 for it, and 2000 for its unreviewed notes. `Add`, `find`, `fit` and `Curate` (`internal/memory/memory.go:377`, `:481`, `:564`, `:651`) key a scope by `(scope, workspace, repo)` in place of `(scope, repo)`.
- `memory.Load` (`internal/memory/brief.go:20-31`) takes the workspace too and fills a new `Set.Workspace` list. `Section` (`internal/memory/brief.go:54`, `:80-81`) writes "From the user", then "About this workspace (name)", then "About this repo". The 16 KB cap on the section stays. When notes don't fit, repo notes drop before workspace notes, and workspace notes before user notes.
- The index `memory_scope` (`internal/store/schema.sql:317`) gains the workspace column.

### A worker's suggested lesson

Today a worker's `remember` always writes an unreviewed repo note (`internal/supervisor/memory.go:62-73`). That stays the default. `remember` gains `scope`, which takes `repo` or `workspace`. A worker in `default` can't pick `workspace`, and is told to use `repo`.

The flow is the one `docs/memory.md:18-20` already describes, with one more scope:

1. The note is saved as `unreviewed`, with `source = worker`, `lane_id` and now `run_id`. It stays out of every brief.
2. The captain shows it quoted, under the lane, and asks the user.
3. `confirm_memory` makes it active in the scope the worker picked. The user can also confirm it into another scope with `confirm_memory scope=workspace` or `scope=user`. That is a promotion.
4. Rejecting it archives it, as today.

A promotion never edits a note in place. It writes a new active note in the new scope, sets its `promoted_from`, and archives the old one with `replaced_by` pointing at the new one. The new note keeps the old `source`, `lane_id` and `run_id`. So `list_memory` can always say "suggested by lane l1234 run 2, confirmed by you on 2026-12-20". An audit row records the confirm, with ids only (`internal/supervisor/memory.go:83-85` shows why: audit rows are printed unquoted).

The user can promote any live note the same way with `promote_memory` (`ak memory promote ID -scope S`), for example a repo note that turned out to hold for the whole workspace. Workers can never promote, confirm or write user notes. That rule is unchanged.

### Artifacts and how report lanes save them

Each run gets `AK_ARTIFACTS`, a directory inside its run dir, `<run dir>/artifacts`. A worker writes files there. A worker that can't write outside its worktree under the sandbox gets `.ak-artifacts/` in the worktree in its place, which git ignores through the worktree's `info/exclude`.

When the worker calls `complete`, the supervisor saves them through an effect row with `Find` and `Do` (`internal/app/effect.go:11-21`, `internal/store/schema.sql:108-119`), so a crash can't half-save or double-save:

1. `Find` checks for rows with this run id. If they're there, it's done.
2. `Do` copies each regular file to `<root>/artifacts/<lane>/<inc>/`, then inserts its row, in one transaction with the step.

The rules for what it copies are the kernel's, since the files are worker data (`VISION.md:45-49`):

- Regular files only. Symlinks, devices and anything resolving outside the directory are skipped and listed in the lane's audit.
- At most 200 files and 100 MB per run, set in config. Over that, the rest are skipped and the lane says so.
- Names are cleaned the way memory text is cleaned (`internal/memory/memory.go:199-235`). Control and invisible characters are dropped.
- The kind comes from the extension, never from what the worker says.
- Files are copied, never moved, so a retry finds the source still there.

A report lane also gets its findings saved as `report.md` by the kernel, from `lanes.report`, so every report shows up in `list_artifacts` with no work by the worker. The column stays the source of truth for `show_lane`.

A worker can name files with `complete`'s new `artifacts` field to pick a kind or add a one-line caption. It's optional. Anything in `AK_ARTIFACTS` is saved either way.

Logs: the kernel's own run logs stay in the run dir. `ak artifacts save-logs LANE` copies a run's logs into the workspace's artifacts when the user wants to keep them with the work.

### Data

`<root>/data` is the user's. The kernel creates it empty and never writes to it. A worker gets its path as `AK_WORKSPACE_DATA`. Where the sandbox supports it, it's mounted read-only (`docs/sandbox.md`). An app may ask the kernel to save its own files there through the same effect path as artifacts, under `data/<app>/`.

### Captain tools, worker tools and CLI

| MCP tool | CLI | what it does |
|---|---|---|
| `list_workspaces` | `ak workspace list [-archived]` | each workspace with its root, repos, open lanes, notes, artifacts and disk use |
| `show_workspace` | `ak workspace show NAME` | one workspace in full, its lanes newest first, closed ones included |
| `add_workspace` | `ak workspace add [-root DIR] [-title T] NAME` | make one. The root defaults to `$AK_HOME/workspaces/NAME` |
| `archive_workspace` | `ak workspace archive NAME` | stop new work in it. Files and notes stay |
| `unarchive_workspace` | `ak workspace unarchive NAME` | bring it back |
| `move_workspace` | `ak workspace move NAME DIR` | move its root |
| `remove_workspace` | `ak workspace remove [-delete-files] NAME` | DESTRUCTIVE. Only when the user asks |
| `list_artifacts` | `ak artifacts list [-workspace W] [-lane L]` | artifacts with their paths, newest first |
| `promote_memory` | `ak memory promote [-scope S] ID` | move a live note to a wider scope |

Changed tools:

- `submit_task` and `ak submit` take `workspace`.
- `add_repo` and `ak repo add` take `workspace`, which sets the home. Calling `add_repo` again changes it, as it does for delivery and base (`docs/repos.md:20`). A managed clone made for a repo with a home goes to `<root>/repos/<name>`. Existing clones stay where they are.
- `list_lanes`, `list_repos` and `list_memory` take a `workspace` filter. `add_memory` takes `workspace` as a scope. `confirm_memory` takes `scope`.
- Worker `remember` takes `scope`. Worker `complete` takes `artifacts`.
- `ak mcp-captain`'s instructions name the workspaces that have open lanes, in one line, so the routing stays inside the 4096-byte limit (`docs/memory.md:12`).

### Archive, move and remove

**Archive** sets `status = archived`. It's refused while any lane in the workspace isn't closed, or a submit for it is queued, the same rule as `remove_repo` (`docs/repos.md:24`). An archived workspace takes no submits and is hidden from `list_workspaces` unless asked. Its notes stop aging, since `Curate` skips them. On unarchive their clock counts from that day. Nothing on disk changes.

**Move** renames the root to a new directory on the same filesystem. It's refused while any lane isn't closed, and refused across filesystems with advice to copy it and `add_workspace -root` the copy. After the rename, in one transaction, it rewrites the paths that start with the old root: `workspaces.root`, `repos.path` for clones inside it, and `lanes.worktree` for closed lanes. It then runs `git worktree repair` in each moved clone. A crash between the rename and the commit is found on the next open, since `moved_from` is set first and the old root is gone. `default` can't be moved, since its root is `$AK_HOME`.

**Remove** is the only path that deletes, and only when the user asks. It's refused unless the workspace is archived and has no lanes that aren't closed. Without `-delete-files` it drops the row, archives its notes with the reason "workspace removed", and leaves every file. Lanes keep the name as history. With `-delete-files` it also deletes the root, but first runs the clone checks `remove_repo` runs (`internal/devlane/registry.go:48-64`) on every clone inside it, and refuses with the list if any would lose work. `default` can't be removed.

### Cleanup and retention

The kernel cleans only its own scratch state (`VISION.md:23`). With workspaces that stays as it is:

| what | removed by the kernel? | when |
|---|---|---|
| a lane's worktree and branch | yes | `cleanup_lane`, a merged PR, `discard_lane`, as today (`internal/devlane/git.go:476`) |
| a review lane's worktree | yes | as today |
| artifacts | never | only `remove_workspace -delete-files` |
| `data/` | never | only `remove_workspace -delete-files` |
| run dirs and logs | never | as today |
| memory notes | never deleted | archived by aging, budgets or the user, as today (`docs/memory.md:34`) |
| workspace rows | never on its own | only `remove_workspace` |

Since artifacts are saved at `complete`, a lane's cleanup can't lose them. That answers "the previous workspace is gone". Since nothing ages out, disk use grows. `list_workspaces` shows each workspace's size, and the catch-up mentions any workspace over a size the user sets. It's the user's call what to remove.

### The kernel and app split

Workspace is a kernel concept, like lanes and memory (`docs/design/kernel-app-split.md`, R4). It doesn't depend on git, and a feed app can use it with no repo at all.

- **The kernel owns** the `workspaces` and `artifacts` tables, `lanes.workspace`, the workspace memory scope, `AK_ARTIFACTS` and `AK_WORKSPACE_DATA`, artifact saving, archive, move and remove, and the captain tools above.
- **The factory app owns** `repos.workspace` (it moves with `repos` into the factory's tables in split phase 4), the rule that picks a workspace from a repo, clones under `<root>/repos`, and worktrees under `<root>/worktrees`.
- The `Kernel` service interface (`internal/app/app.go:177-194`) gains `Workspace(name string) (WorkspaceInfo, error)`, so an app's `Acquire` can read the root. `Acquire` and `Release` (`internal/app/app.go:153-154`, `:167-169`) call the lane's working dir its "workspace" today. Those comments change to "working dir", so the word means one thing.
- Submit resolution has a hook: the app's `Submit` returns a suggested workspace, and the kernel applies explicit > app's suggestion > `default`. For the factory the suggestion is the repo's home. For a feed it could be the feed's own workspace.

### The dashboard

The dashboard (`docs/design/dashboard.md`, being written in parallel) is a consumer. It reads the same store calls behind `list_workspaces`, `show_workspace` and `list_artifacts`, and groups lanes by workspace. This design doesn't depend on it.

### Ideas weighed from other tools

- **Infinitary's scoped knowledge.** We take the layered scopes and the fixed order. We leave out retrieval by a model, for the reason in Options.
- **Paloma's artifacts.** We take artifacts as first-class outputs with a row each, listed per lane and workspace.
- **Paloma's "previous workspace is gone".** Our answer is that a workspace is never removed by the kernel, and artifacts are copied out of the worktree before cleanup can touch it.
- **Paloma's session groups.** A workspace is the group. We don't add a second, lighter grouping. A tag on a lane can come later if people want one inside a workspace.

## 5. Phases

| Phase | Work | Files | Tests | Days |
|---|---|---|---|---|
| 1 | Store. The `workspaces` and `artifacts` tables, the new columns, the `default` row inserted on open, store calls, the `leader_workspace` guard | `internal/store/schema.sql`, `internal/store/store.go`, new `internal/store/workspaces.go`, new `internal/store/artifacts.go` | new `internal/store/workspaces_test.go`: a saved pre-workspace `ak.db` opens with a `default` row and every lane reads `''`. The guard refuses an old leader only when a lane names a workspace. `internal/store/store_test.go`: opening twice adds nothing twice | 2 |
| 2 | Submit and tools. Resolution order, worktree under the root, review lanes follow the parent, `add_workspace`, `list_workspaces`, `show_workspace`, the `workspace` arguments | `internal/captain/service.go`, new `internal/captain/workspaces.go`, `internal/captain/mcp.go`, `internal/supervisor/captain.go`, `internal/supervisor/review.go`, `cmd/ak/main.go`, new `cmd/ak/workspace.go` | new `internal/captain/workspaces_test.go`: explicit, from repo and default each pick right, an archived one is refused. `cmd/ak/e2e_test.go`: a lane in a named workspace gets its worktree under the root and lands. A default lane's worktree path is unchanged | 3 |
| 3 | Memory. The workspace scope, budgets, brief order, worker `remember` scope, `confirm_memory scope`, `promote_memory`, provenance | `internal/memory/memory.go`, `internal/memory/brief.go`, `internal/supervisor/memory.go`, `internal/worker/worker.go`, `internal/captain/memory.go`, `cmd/ak/main.go` | `internal/memory/memory_test.go`: a default lane's brief is byte-identical to a golden from before the change. The order is user, workspace, repo, and repo notes drop first. A worker's workspace note is in no brief until confirmed. A promotion keeps `lane_id` and `run_id` and sets `promoted_from`. A worker can't promote | 3 |
| 4 | Artifacts. `AK_ARTIFACTS`, the save effect, the copy rules, `report.md` for report lanes, `list_artifacts`, `save-logs` | new `internal/artifact/artifact.go`, `internal/supervisor/runs.go`, `internal/supervisor/verify.go`, `internal/worker/worker.go`, `internal/captain/mcp.go`, `cmd/ak/main.go` | new `internal/artifact/artifact_test.go`: a symlink, a device and a path escaping the dir are skipped. The caps hold. `internal/supervisor` crash test: killed after the copy and before the row, the retry saves each file once. `cmd/ak/e2e_test.go`: a report lane's `report.md` is still listed after `cleanup_lane` | 3 |
| 5 | Archive, unarchive, move, remove, and the size line in catch-up | `internal/store/workspaces.go`, `internal/captain/workspaces.go`, `internal/memory/memory.go` (`Curate` skips archived), `cmd/ak/workspace.go` | `internal/captain/workspaces_test.go`: each is refused with an open lane or a queued submit. Move rewrites paths and `git worktree repair` leaves clones working. A crash mid-move is repaired on open. Remove without `-delete-files` leaves every file. With it, a clone with unpushed commits refuses. `default` refuses all four | 3 |
| 6 | Run dirs under the root. `RunDir` takes the lane's root in place of `$AK_HOME`. Startup scans each root for stray check processes | `internal/supervisor/runs.go:60-65`, `internal/supervisor/supervisor.go:311`, `internal/supervisor/verify.go:90` | `internal/supervisor` test: a check pid left in a named workspace's run dir is found on restart. Default lanes' run dirs are unchanged | 1 |
| 7 | Docs and plugin | new `docs/workspaces.md`, `docs/memory.md`, `docs/repos.md`, `docs/cli.md`, the captain skill | the skill text matches the tools | 1 |

That's about 16 days. Phase 1 can start now. It touches `internal/store` only, so it doesn't wait on the split. Phases 2 and 4 touch submit and complete, so they land after any split phase in flight and rebase on it.

## 6. Risks

- **Moving a root breaks git links.** A worktree's `.git` file and its clone's `worktrees/` hold absolute paths. Mitigation: move only with every lane closed, run `git worktree repair`, and refuse across filesystems.
- **A third scope makes briefs bigger.** Mitigation: its own 4000-byte budget, the existing 16 KB cap, and a fixed drop order.
- **Disk grows without bound**, since nothing ages out. Mitigation: sizes in `list_workspaces` and a catch-up line past the user's threshold. Removing stays the user's call.
- **Worker files reach the user's disk.** Mitigation: the copy rules above, the caps, and no execution of anything saved. Files are shown by path, and a file's name or content never shapes the kernel's advice.
- **"Workspace" already means the working dir** in `internal/app/app.go`. Mitigation: rename those comments in phase 2, before the word shows up in tools.
- **An older `ak` on the same `ak.db`.** Mitigation: the `leader_workspace` guard, and every new column defaulting to today's behavior.

## 7. Open questions

- Q1. Should a workspace be renamable? It's the key in three tables. Rename could be allowed while archived, in one transaction.
- Q2. Should repo notes follow a repo into a workspace? This design keeps repo notes global, since a repo's build and test facts hold in any workspace.
- Q3. `docs/design/kernel-app-split.md` Q1 asks whether memory should stay keyed by repo. A workspace scope is the generic "subject" key that question asks for. Repo scope could then become a factory scope.
