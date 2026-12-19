# Architecture

Diagrams of agent-kernel as it is built today, using the parts of the FirstMate v2 design (RFC-001). Solid boxes and arrows exist in this repo. Dashed boxes and dashed arrows are RFC parts that don't exist yet. The first diagram is the whole system in a few boxes, the next two zoom in, and the table at the end says where each part lives in the code.

## Overview

Your chat and the workers run an LLM. The kernel is plain Go, and all state is in one SQLite file, `ak.db`. The [judge lane](design/judge-lane.md) makes it a hybrid: the kernel calls a model for corner cases its rules don't cover, always behind hard rules, tier floors, tripwires and fallbacks. Today it does so only for a repo that turns on the judge's model tiers. Their verdicts can send findings back, deliver past a review, ask for one more review, nudge or wait on a stuck worker, answer a worker question with one of its own options, and record side findings. After delivery they only recommend, and the kernel never merges.

```mermaid
---
config:
  look: classic
---
flowchart TB
  you(["You"])
  subgraph eph["Ephemeral: the only LLMs"]
    chat["Your chat<br/>+ ak skills"]
    workers["Worker lanes"]
  end
  subgraph kernel["Kernel: always on, no LLM"]
    mcp["ak mcp-captain<br/>or ak commands"]
    sup["ak supervise<br/>2s tick"]
    db[("ak.db")]
  end
  out["PR or branch"]

  you <-- "asks, answers" --> chat
  chat -- "MCP calls" --> mcp
  you -- "ak CLI" --> mcp
  mcp <-- "commands, state" --> db
  sup <-- "events, state" --> db
  workers -- "MCP calls, hooks" --> db
  sup -- "launch, nudge, stop" --> workers
  sup -- "deliver" --> out
  sup -- "AK_NOTIFY_CMD" --> you
```

- You talk to your own Claude Code or Copilot CLI chat. The plugin's skills tell it how to drive the kernel, so there's no separate manager session.
- `ak mcp-captain` (one per chat) writes your commands into `ak.db` as events and reads lanes and attention back. It also writes memory notes, presence and catch-up marks directly. Every tool is also an `ak` command, which does the same without a chat.
- `ak supervise` (one per `AK_HOME`) claims those events every 2 seconds and is the only writer of lane state.
- Workers report through their own MCP server and through Claude Code hooks. Both insert events that the supervisor acts on.

## A lane's run

```mermaid
---
config:
  look: classic
---
flowchart TB
  sup["ak supervise"]
  worker["Worker<br/>Claude Code in tmux or hc<br/>worktree, branch ak/LANE"]
  reviewer["Review lane LANE-rN<br/>optional"]
  wmcp["ak mcp<br/>per-run token"]
  hook["ak hook"]
  db[("ak.db<br/>events, timers,<br/>lanes, runs, effects")]
  devlane["devlane: worktrees,<br/>checks, push, PR"]
  out["PR, branch or<br/>no-mistakes gate"]

  sup -- "launch,<br/>nudge, stop" --> worker
  sup -- "launch" --> reviewer
  worker -- "progress,<br/>complete" --> wmcp
  reviewer -- "verdict" --> wmcp
  worker -- "busy, idle" --> hook
  wmcp -- "calls over<br/>ak.sock" --> sup
  hook -- "reports over<br/>ak.sock" --> sup
  sup <-- "events" --> db
  sup -- "deliver" --> devlane
  devlane -- "push" --> out
```

- Status comes from worker MCP calls and hooks, plus a pid check on each tick. The supervisor arms two kinds of timer per run: launch grace and idle checks.
- A worker that dies or goes silent is relaunched or parked as stale, as the Leases note below explains.
- When the worker completes, the supervisor runs the repo's checks, an optional review lane, then delivery. The kernel never merges. A report lane ends with its findings and delivers nothing.

## What isn't built yet

Every dashed box below is in the RFC and missing here. The solid boxes are the ones from the diagrams above that they would connect to.

```mermaid
---
config:
  look: classic
---
flowchart LR
  sources["Source packs:<br/>GitHub, Slack..."]:::planned
  sched["Scheduler: pollers,<br/>digests, refiner"]:::planned
  dash["Outbox, dashboard"]:::planned
  db[("ak.db")]
  lance[("LanceDB<br/>memory")]:::planned
  you(["You"])
  proxy["Credential proxy"]:::planned
  manager["Manager session"]:::planned
  more["Codex, OpenCode<br/>workers"]:::planned
  workers["Worker lanes"]
  feed["Triaged feed"]:::planned

  sources -. "events" .-> db
  sched -. "events" .-> db
  dash -. "taps" .-> db
  db -. "index" .-> lance
  dash -. "paced<br/>messages" .-> you
  proxy -. "scoped<br/>credentials" .-> workers
  manager -. "split, verify" .-> workers
  more -. "same<br/>lane kind" .-> workers
  db -. "triage" .-> feed

  classDef planned stroke-dasharray: 6 4, stroke:#8c959f, color:#8c959f
```

## Where each part lives

| Box | Status | Where |
|---|---|---|
| Your assistant chat | built | The plugin's skills under `plugins/agent-kernel/skills/` tell your own Claude Code or Copilot CLI chat how to drive the kernel. There's no separate manager session, so your chat decomposes work and relays results. The plugin's SessionStart hook adds the routing rule and your notes to each session, and its captain agent (`claude --agent agent-kernel:captain`) delegates by default with no Edit, Write or Bash ([captain mode](design/captain-mode.md)). |
| Worker lanes | built | `internal/adapter/claude` launches Claude Code. `internal/adapter/agy` launches Google Antigravity's `agy`, and `internal/adapter/copilot` launches GitHub Copilot CLI, for a lane submitted with that harness. `internal/session` runs it in tmux (default) or [hc](hc-backend.md). Each lane gets `$AK_HOME/worktrees/<lane>` on branch `ak/<lane>` (`internal/supervisor/captain.go`). |
| Review lane | built, opt-in | `internal/supervisor/review.go` starts a fresh worker that sees only the task and the change. See [checks and review](checks-and-review.md). |
| Codex, OpenCode workers and model profiles | planned | Claude Code, agy and Copilot CLI (`internal/adapter/claude`, `agy`, `copilot`) are the only worker adapters. The adapter interface in `internal/adapter/adapter.go` names a model (`LaunchSpec.Model`) only for a judge lane, and has no profiles. A judge runs on Claude Code or Copilot CLI, not on agy. |
| `ak mcp-captain`, `ak` commands | built | `internal/captain`, served over stdio by `mcp.go`, one process per chat. It has no socket to the supervisor. It writes commands into `events`, writes memory notes, presence and catch-up marks directly, and reads the rest from `ak.db`. The same service answers `ak` commands ([cli](cli.md)). |
| `ak supervise` | built | `internal/supervisor`. One per `AK_HOME`, held by a file lock and a leader epoch (`internal/lock`, the `leader` table). It's the only writer of lane state. The tick is `Supervisor.Tick` in `supervisor.go`: timers, finished deliveries, events, checks, polling runs, reading delivered PRs, launching up to 2, attention. A push or PR runs in the background, and a later tick picks up its result (`verify.go`). The first command that needs a supervisor starts one (`internal/captain/leader.go`). It calls a model only through a judge lane, for a repo whose `judge` block lists a model tier, and the kernel acts on a verdict only after checking it against hard rules ([checks and review](checks-and-review.md#the-judge)). The forge poller never calls a model. |
| Worker MCP | built | `internal/worker`. Each run has its own token. `ak mcp` and `ak worker` relay each call to the supervisor over `ak.sock` in the run dir (`relay.go`), and the supervisor writes it (`broker.go`). A worker gets `progress`, `needs_decision`, `blocked`, `complete`, `fail`, `remember` and `read_messages`. A reviewer gets `progress`, `approve`, `request_changes` and `blocked`. A judge gets only its answer tools. A Copilot CLI worker also gets your own MCP servers next to the ak server, approved by `--yolo` ([known gaps](known-gaps.md#agent-and-setup)). A Copilot CLI judge starts them too, but `--available-tools` hides their tools from it. |
| Hooks | built | `ak hook`, run by Claude Code or Copilot CLI hooks, relays busy, idle, activity, exiting and fatal reports the same way, and the supervisor inserts them as events (`hook` in `cmd/ak/main.go`, mapped from each harness's hook names by `HookKind` in `internal/adapter/claude/claude.go` and `internal/adapter/copilot/copilot.go`). A Copilot worker gets its hooks from a plugin the adapter writes into the run dir and loads with `--plugin-dir`, so nothing in your Copilot config changes. The agy adapter uses no hooks (it targets agy 1.2.x, and the `.agents/hooks.json` that agy 1.4.x reads is issue #95), so the supervisor reads busy and idle off its status row instead (`pollScreen` in `internal/supervisor/runs.go`). |
| devlane | built | `internal/devlane`. It's compiled into the kernel rather than being a separate app. It makes worktrees, runs the checks, pushes and opens PRs with `gh` (`forge.go`), and reads a delivered PR's CI, mergeability and reviews (`prstatus.go`). Side effects are recorded in `effects` so a restart doesn't repeat them. |
| Notifier | built | `internal/supervisor/notify.go` runs `AK_NOTIFY_CMD` once per new attention item. See [notifications](attention.md#notifications). |
| Scheduler | partly built | `timers` holds per-run liveness timers only (launch grace and idle checks in `internal/supervisor/runs.go`). The forge poller (`internal/supervisor/forge.go`) keeps its own schedule in `forge_prs`. Other source pollers, digest windows and a nightly refiner don't exist. |
| Outbox dispatcher, dashboard | planned | `effects` is an outbox for git and `gh` side effects only. There's no message outbox, pacing, attention budget or dashboard ([known gaps](known-gaps.md)). `ak status` is the closest thing to a status page. |
| Credential proxy, permissions server | planned | Workers run as you, with your credentials and `--dangerously-skip-permissions`. See Safety in the [README](../README.md#safety). |
| `ak.db` | built | `internal/store/schema.sql`: events, timers, lanes, runs, effects, decisions, messages, attention, audit, memory notes, presence, seen (catch-up marks), verdicts, forge_prs (the last read of each delivered PR), leader and meta. `events` is the inbox, deduplicated by `dedup_key`. Memory notes live in the `memory` table, not in Markdown. |
| AK_HOME files | built | Kernel-managed repo clones under `repos/`, run dirs with logs and screen captures, `supervise.log` and the lane worktrees. devlane, the supervisor and the captain service all write here. |
| Markdown memory, LanceDB index | planned | Notes are rows in SQLite. There's no vector index. |
| Event source packs | partly built | Events come only from your commands, workers, hooks, timers and the kernel itself (the `source` column in `schema.sql`). The one source that reads the outside world is the forge poller, off unless a repo turns it on: it reads a delivered lane's PR for CI, conflicts and reviews, and raises attention items (`internal/supervisor/forge.go`, [checks and review](checks-and-review.md#reading-the-pr-after-delivery)). It only reads. |
| Triaged feed | planned | The feed apps in [apps](#apps) aren't built. |

Three things work differently from the RFC:

- Leases. There are no run leases or heartbeats. A worker whose process dies (a pid check on each tick), or that sends no hook within the launch grace, is relaunched at most twice. One that goes idle without reporting is nudged twice, then parked as stale. See `internal/supervisor/runs.go` and [internals](internals.md#liveness).
- Scraping. Status comes from worker MCP calls and hooks. The kernel still captures the terminal pane at launch grace, at each idle check and on exit, for the run's logs and to spot a logged-out Claude Code. A nudge types a reminder into the session asking the worker to report.
- Single writer. The supervisor is the only writer of lane state, but the captain service writes memory notes, presence and catch-up marks itself.

## Apps

agent-kernel is a kernel with apps on top. The kernel runs workers and tracks them. An app decides what the work is and what happens to the result. The development app is compiled into the kernel today (`internal/devlane`, called from the supervisor), and there's no separate app interface yet ([kernel and app split](design/kernel-app-split.md)).

| App | Status |
|---|---|
| Software development: a task goes from worktree to tests, lint, optional review and an opened PR | Built. The kernel follows the PR until it merges, sending reviews, red CI and conflicts back to the worker. |
| Curated daily feed: interesting Slack discussions, design docs, PRs and ideas | Planned, not built |
| Personal daily feed: journal articles, engineering blogs, X, LinkedIn, Reddit and Hacker News threads | Planned, not built |

## Compared with other tools

| Compared with | agent-kernel adds |
|---|---|
| firstmate | A supervisor that's a Go program, not a model session. firstmate's watcher costs nothing while it waits, but each wake is a model turn ([cost](cost.md)). agent-kernel decides those events in code. It's one static binary and one SQLite database, driven from the Claude Code or Copilot CLI chat you already use. Both follow explicitly enrolled PRs. firstmate's observers never write to the forge. agent-kernel posts and resolves review-thread replies deterministically after a verified push. |
| plain Claude Code | Claude Code's background sessions (`claude agents`) also keep running after you close the terminal, and its supervisor can restart one that exits unexpectedly. But they stop unless a new supervisor connects within about a minute. agent-kernel's workers keep running for as long as no supervisor is up, and the next supervisor adopts them ([liveness](internals.md#liveness)). It also adds a lane per task with its state in SQLite, nudges for idle workers, parking of stale ones, and tests and lint that the kernel runs itself before it pushes and opens the PR ([checks](checks-and-review.md)). Claude Code's `/ship` iterates on review comments too. agent-kernel does it from outside the session by following the PR ([following a PR](internals.md#following-a-pr)). |
| Copilot CLI | Copilot CLI's subagents run inside the session that started them and report back to it. Its local sessions stop when you quit it. Its `/delegate` hands a task to GitHub's cloud agent, which opens a PR. agent-kernel's lanes and supervisor keep going after you quit. The work stays on your machine, with your tools, and the repo's checks run before the PR. Copilot CLI's `/pr auto` iterates on review comments too, as agent-kernel's PR following does. |
| Infinitary | A desktop and mobile app with a task board and decision cards, where a model first mate runs tasks on your own Macs and Linux machines. agent-kernel has no desktop or mobile app, only your chat, `ak status` and the tmux [board](internals.md#the-board), and no remote workers yet. Its supervisor is code, and its state is one SQLite file you can query. |
| super-board | A Claude Code skills package that uses a GitHub Projects board and can merge through a gate. agent-kernel keeps the board-like state in its own database, runs the gates itself and never merges. |
| Cloud agents (Copilot coding agent, Codex, Devin, Cursor) | They run in a hosted sandbox and open a PR, and some follow CI and review. agent-kernel runs on your machine with your tools and checks, and doesn't need a hosted service. It doesn't give you their sandbox yet ([safety](../README.md#safety)). |

Where it's weaker:

- Rules first. A case the rules don't cover goes to you, where firstmate's model would decide. The exception is a repo that turns on the [judge lane](design/judge-lane.md) ([#187](https://github.com/venkata91/agent-kernel/issues/187)), whose model decides some of them behind the kernel's rules.
- Claude-first. Workers are Claude Code unless a lane asks for `agy` or Copilot CLI, and the `agy` adapter has only run against a fake. Review lanes always run on Claude Code. A judge runs on Claude Code or Copilot CLI, not `agy`.
- No credential boundary yet (see [safety](../README.md#safety)).
