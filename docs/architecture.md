# Architecture

One picture of agent-kernel as it is built today, laid out like the FirstMate v2 design (RFC-001). Solid boxes exist in this repo. Dashed boxes and dashed arrows are RFC parts that don't exist yet. The table under the diagram says where each box lives in the code.

```mermaid
flowchart TB
  captain(["You, the captain"])

  subgraph ephemeral["EPHEMERAL SESSIONS: the only place an LLM runs"]
    direction TB
    chat["Your assistant session<br/>Claude Code or Copilot CLI<br/>+ the agent-kernel plugin skills<br/>(it is the manager today)"]
    workers["Worker lanes x N<br/>Claude Code in a tmux or hc session<br/>own worktree and branch ak/LANE"]
    reviewer["Review lane LANE-rN<br/>fresh Claude Code, optional"]
    moreHarness["Codex, OpenCode, Copilot workers<br/>abstract model profiles"]:::planned
    manager["Separate manager session"]:::planned
  end

  subgraph kernel["KERNEL: always on, no LLM inside, restart-safe"]
    direction TB
    captainMcp["ak mcp-captain<br/>MCP server, one per chat"]
    supervisor["ak supervise, one per AK_HOME<br/>2s tick: timers, events, checks,<br/>poll runs, launch up to 2, attention"]
    workerMcp["ak mcp / ak worker<br/>worker MCP, per-run token"]
    hooks["ak hook<br/>Claude Code hooks"]
    devlane["devlane: worktree, checks,<br/>push, gh pr create"]
    notifier["AK_NOTIFY_CMD notifier"]
    scheduler["Scheduler: source pollers,<br/>digest windows, nightly refiner"]:::planned
    outbox["Outbox dispatcher, dashboard"]:::planned
    proxy["Credential proxy,<br/>permissions server"]:::planned
  end

  subgraph state["DURABLE STATE"]
    direction TB
    db[("ak.db, SQLite, source of truth<br/>events: the deduplicated inbox<br/>timers, lanes, runs, effects,<br/>decisions, messages, attention,<br/>audit, memory notes, presence")]
    files[("AK_HOME files<br/>repos.json, run logs, worktrees")]
    lance[("Markdown memory<br/>+ LanceDB index")]:::planned
  end

  sources["Event source packs<br/>GitHub, Slack, Outlook,<br/>HN, RSS, X, Reddit"]:::planned

  subgraph outputs["OUTPUTS"]
    direction TB
    delivered["PR, pushed branch, local branch<br/>or no-mistakes gate<br/>the kernel never merges"]
    findings["Report lane findings"]
    feed["Triaged feed items"]:::planned
  end

  captain -- "requests, answers, approvals" --> chat
  chat -- "digests (catch_up), questions,<br/>finished work" --> captain
  chat -- "MCP tool calls" --> captainMcp
  captainMcp -- "commands as events" --> db
  captainMcp -- "reads attention and lanes,<br/>writes notes and presence" --> db
  captainMcp -- "starts it if none runs" --> supervisor
  supervisor -- "claims events, writes state<br/>and the audit log" --> db
  supervisor -- "launch, nudge, steer, stop" --> workers
  supervisor -- "launch a review" --> reviewer
  workers -- "progress, needs_decision,<br/>complete, remember (MCP)" --> workerMcp
  reviewer -- "approve, request_changes" --> workerMcp
  workers -- "busy, idle, activity" --> hooks
  workerMcp -- "worker events" --> db
  hooks -- "hook events" --> db
  supervisor -- "verify and deliver" --> devlane
  devlane -- "worktrees, check logs" --> files
  devlane -- "branches and PRs" --> delivered
  supervisor -- "a report lane's findings" --> findings
  supervisor -- "each new attention item" --> notifier
  notifier -- "your command, e.g. a phone push" --> captain

  sources -. "polled events" .-> db
  scheduler -. "timers, digests" .-> db
  outbox -. "paced, batched messages" .-> captain
  proxy -. "scoped credentials" .-> workers
  manager -. "decomposes, verifies" .-> workers
  db -. "derived index" .-> lance
  supervisor -. "triage" .-> feed

  classDef planned stroke-dasharray: 6 4, stroke:#8c959f, color:#8c959f
```

## What each box is

| Box | Status | Where |
|---|---|---|
| Your assistant session | built | The plugin's skills under `plugins/agent-kernel/skills/` tell your own Claude Code or Copilot CLI chat how to drive the kernel. There's no separate manager session, so your chat decomposes work and relays results. |
| Worker lanes | built | `internal/adapter/claude` launches Claude Code. `internal/session` runs it in tmux (default) or [hc](hc-backend.md). Each lane gets `$AK_HOME/worktrees/<lane>` on branch `ak/<lane>` (`internal/devlane/git.go`). |
| Review lane | built, opt-in | `internal/supervisor/review.go` starts a fresh worker that sees only the task and the change. See [checks and review](checks-and-review.md). |
| Codex, OpenCode, Copilot workers and model profiles | planned | Claude Code is the only worker adapter (`internal/adapter/claude`). The adapter interface in `internal/adapter/adapter.go` has no model or profile field. Copilot CLI works only as the captain's chat. |
| `ak mcp-captain` | built | `internal/captain/mcp.go`. One stdio process per chat. It has no socket to the supervisor. It writes commands into `events` and reads the rest from `ak.db`. |
| `ak supervise` | built | `internal/supervisor`. One per `AK_HOME`, held by a file lock and a leader epoch (`internal/lock`, the `leader` table). It's the only writer of lane state. The tick is `Supervisor.Tick` in `supervisor.go`. The first command that needs a supervisor starts one (`internal/captain/leader.go`). It never calls a model. |
| Worker MCP | built | `internal/worker`. Each run has its own token. A worker gets `progress`, `needs_decision`, `blocked`, `complete`, `fail`, `remember` and `read_messages`. A reviewer gets `progress`, `approve`, `request_changes` and `blocked`. |
| Hooks | built | `ak hook`, run by Claude Code hooks, inserts busy, idle and activity events (`internal/adapter/claude/claude.go`). Liveness comes from hooks and pid checks, never from asking the model. |
| devlane | built | `internal/devlane`. It's compiled into the kernel rather than being a separate app. It makes worktrees, runs the checks, pushes and opens PRs with `gh` (`forge.go`). Side effects are recorded in `effects` so a restart doesn't repeat them. |
| Notifier | built | `internal/supervisor/notify.go` runs `AK_NOTIFY_CMD` once per new attention item. See [notifications](attention.md#notifications). |
| Scheduler | partly built | `timers` holds per-run liveness timers only (launch grace and idle checks in `internal/supervisor/runs.go`). Source pollers, digest windows and a nightly refiner don't exist. |
| Outbox dispatcher, dashboard | planned | `effects` is an outbox for git and `gh` side effects only. There's no message outbox, pacing, attention budget or dashboard ([known gaps](known-gaps.md)). `ak status` is the closest thing to a status page. |
| Credential proxy, permissions server | planned | Workers run as you, with your credentials and `--dangerously-skip-permissions`. See Safety in the [README](../README.md#safety). |
| `ak.db` | built | `internal/store/schema.sql`. `events` is the inbox, deduplicated by `dedup_key`. Memory notes live in the `memory` table, not in Markdown. |
| AK_HOME files | built | `repos.json` (saved repo checks), per-run logs, `supervise.log` and the lane worktrees. |
| Markdown memory, LanceDB index | planned | Notes are rows in SQLite. There's no vector index. |
| Event source packs | planned | Events come only from your commands, workers, hooks, timers and the kernel itself (the `source` column in `schema.sql`). Nothing polls GitHub, not even for CI or review comments on a lane's PR. |
| Triaged feed items | planned | The feed apps in the README's roadmap aren't built. |

Two things the RFC has that work differently here:

- Leases. A dead worker is caught by a pid check or a hook going quiet, turned into an event and relaunched at most twice (`internal/supervisor/reconcile.go`, [internals](internals.md)). There are no run leases or heartbeats.
- Scraping. Status comes from worker MCP calls and hooks. The kernel still captures the terminal pane at launch grace and on exit for the run's logs, and to spot a logged-out Claude Code.
