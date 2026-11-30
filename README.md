# agent-kernel

[![CI](https://github.com/venkata91/agent-kernel/actions/workflows/ci.yml/badge.svg)](https://github.com/venkata91/agent-kernel/actions/workflows/ci.yml)
[![Go version](https://img.shields.io/github/go-mod/go-version/venkata91/agent-kernel)](go.mod)
[![License](https://img.shields.io/github/license/venkata91/agent-kernel)](LICENSE)

agent-kernel runs long-lived coding agents in the background and keeps track of them for you. You talk to it from the chat you already use (Claude Code or Copilot CLI): hand it a task on a repo, and a Claude Code worker does it in its own git worktree while you keep working. When the worker is done, the kernel runs the repo's checks, pushes the branch and opens a PR. It never merges. It's one static Go binary, `ak`, with all state in one SQLite database, and it's inspired by [firstmate](https://github.com/kunchenguid/firstmate).

## Why

Running a few agent sessions in parallel by hand gets messy. You juggle terminals, check which one is waiting on you, and find out an hour later that one died at a login prompt. agent-kernel does that bookkeeping. Work lives in durable lanes that survive restarts, a supervisor with no LLM in it notices dead, stuck and idle workers, and anything that needs you shows up in your chat.

It's built as a kernel with applications on top. The kernel runs workers and tracks them. An application decides what the work is and what happens to the result. Software development is the only application so far.

### Cost compared with firstmate

firstmate's supervisor is a model session, so each supervision event costs a model turn. agent-kernel's supervisor is a Go program that ticks every 2 seconds (`cmd/ak/main.go:267`) and makes no model calls, so supervision costs no tokens.

We measured one firstmate fleet from its Claude Code transcripts over 18 days, from 2026-11-12 00:00 to 2026-11-30 00:00 UTC (432 hours). A supervision turn is a model turn firstmate takes for a monitoring event (a scheduled wake or a worker notification), not for a message from you.[^method] Each call is priced by its own model at Anthropic's [API prices](https://platform.claude.com/docs/en/about-claude/pricing), read 2026-11-30.

| supervision turns | turns | median | p90 | mean | total |
|---|---:|---:|---:|---:|---:|
| firstmate turns on Sonnet 5.5 (wake sessions) | 3,340 | $0.027 | $0.12 | $0.051 | $171 |
| firstmate turns on Opus 5.5 (main session notifications) | 944 | $0.28 | $0.85 | $0.43 | $404 |
| firstmate, all | 4,284 | $0.039 | $0.37 | $0.13 | $575 |
| agent-kernel | 0 | $0 | $0 | $0 | $0 |

That's about 10 supervision turns and $1.33 an hour, around the clock. The fleet merged 100 PRs in the window (every merged PR whose head branch the fleet pushed, in any repo), which comes to 43 supervision turns and $5.75 per merged PR. Supervision turns make a median of 3 model calls and 152k tokens. Cache reads are 91% of their prompt tokens. Cache writes are 64% of the supervision dollars, cache reads 27% and output 9%. These are one operator's numbers, from one fleet with one model mix, in this window.

Supervision is one part of the fleet's spend. In the same window, counting the supervisor's sessions, every worker worktree session and every no-mistakes review session:

| | dollars | share |
|---|---:|---:|
| firstmate supervision | $575 | 15% |
| firstmate turns answering you | $499 | 13% |
| workers, with their subagents | $2,296 | 61% |
| no-mistakes review pipeline | $374 | 10% |
| total | $3,745 | |

Other Claude Code sessions on the machine are left out. They cost $593 in the window, nearly all of it in sessions the operator started by hand outside the fleet.

agent-kernel removes only the first row, about 15% of this fleet's spend. Workers, review and your own chat cost tokens either way.

The per-PR figure moves with model and caching. Priced on the same tokens (computed, not measured), supervision would cost $7.45 per PR all on Opus 5.5, $3.73 all on Sonnet 5.5 and $0.73 all on Haiku 5.5. With each call's own model it would cost $10.47 at an 80% cache-read share, $4.28 at 95% (the rest of each prompt priced as 5-minute cache writes) and $34.89 with no caching.

agent-kernel still spends tokens on workers, on nudges to idle workers (each one is a worker turn), on the optional reviewer (a second Claude Code session per round, `internal/supervisor/review.go:22`), on `check_setup`'s live login test (one prompt, `internal/adapter/claude/login.go:315`) and on your chat with it. The supervisor's own login check runs `claude auth status`, which sends no prompt (`internal/supervisor/login.go:35`, `internal/adapter/claude/login.go:107`). No package in this repo imports `net/http`, and both MCP servers talk over stdio. `TestSupervisionSendsNoPrompt` (`cmd/ak/e2e_test.go`) runs one lane through a fake `claude` that logs its arguments: a worker question, a supervisor restart, the answer and a PR. The kernel starts `claude` for 2 worker runs and for login and version checks, and never sends a prompt of its own (no `-p`).

The spend buys firstmate something. A model looks at each odd case and decides with judgment. agent-kernel's rules handle only the cases they were written for and send the rest to you. [#187](https://github.com/venkata91/agent-kernel/issues/187) plans a middle ground: a judge lane where a model decides the cases the rules don't cover, while the kernel keeps enforcing the rules. That lane would spend tokens on those cases only.

[^method]: A turn starts at a prompt in the transcript (not a tool result or a meta entry) and runs to the next one. It's a supervision turn when Claude Code marks it as a task notification, or its prompt starts with `<task-notification>` or contains `FIRSTMATE SUPERVISION WAKE`. A compaction summary continues the turn it interrupted. Any other turn answers you. A turn that started before the window counts with only its calls inside it, so turn counts at the edges are slightly off. Calls are deduplicated by message id. The per-turn rows split turns by the model of each turn's first call, which here matches the split between wake sessions and the main session. The supervisor transcripts had no subagent calls, and worker subagent calls are in the workers row. All cache writes were 5-minute writes. For the wake sessions the total matches the cost Claude Code recorded exactly. For the main session Claude Code recorded about 11% more than its transcript shows, probably from background calls that write no transcript entry, so its rows are a floor. To reproduce, run `go run ./scripts/supervision-cost -since 2026-11-12 -until 2026-11-30 -prs 100 -- DIR...` on the supervisor's transcript directories, and add `-as work` for the worker worktree and no-mistakes directories. It prints aggregates only.

## Install

You need:

- `git` 2.38 or newer, `tmux`, and Claude Code
- Go 1.26 or newer, since the plugin builds `ak` from source
- a logged-in `gh` if you want PRs
- a Unix system. It uses Unix-only calls, so it doesn't build on Windows.

Workers are verified only against Claude Code 2.1.332. Yours is probably newer, since Claude Code updates itself, so add `export AK_ALLOW_UNVERIFIED=1` to the shell profile that starts your assistant. Without it, setup fails, and a submit is refused (or, with a supervisor already running, its lane fails at launch).

Then install the plugin:

```sh
# Claude Code
claude plugin marketplace add venkata91/agent-kernel
claude plugin install agent-kernel@agent-kernel

# Copilot CLI
copilot plugin marketplace add venkata91/agent-kernel
copilot plugin install agent-kernel@agent-kernel
```

## Quick start

Start a session and ask for something. You don't run any `ak` commands.

1. **Pick a repo.** It needs an `origin` remote. Each lane starts from `origin/<base>` (origin's default branch, or `main`), so push anything the worker should see.
2. **Ask for a task.** "Using agent-kernel, start a task on ~/src/app to fix the flaky retry test." The first time, the plugin builds `ak`, which can take a minute or two. Until it's done the assistant only has a `check_setup` tool, and the setup skill has it fix what's missing. It asks you before it installs anything, clones a repo, stops a process or spends a model call on a live login check.
3. **Follow along.** "How are my tasks going?" or "tell me when it's done". If the worker asks you something, answer in plain words.
4. **Review the PR.** When the lane finishes you get a PR link. Merging is up to you.
5. **Clean up.** "The PR merged, clean it up" removes the worktree and branch.

The first submit starts a supervisor in the background. It logs to `~/.agent-kernel/supervise.log`, keeps running after the assistant exits, and every chat session on the machine shares it. [docs/setup.md](docs/setup.md) covers what the plugin's launcher does, what `check_setup` checks, and setting up the MCP server without the plugin.

## Features

- **Durable lanes.** Each piece of work is a lane with a small state machine, stored in SQLite, so it survives restarts.
- **Supervision without an LLM.** One supervisor decides from hooks and process checks whether a worker is alive, stuck, waiting on you or finished. It relaunches dead workers and nudges idle ones.
- **Dev lanes and report lanes.** A dev lane ends in a PR, a pushed branch or a local branch. A report lane answers a question ("find out why X", "review this") with findings and no commit.
- **Checks before delivery.** The kernel runs the repo's tests and lint before it pushes, and can add a review by a fresh worker that sees only the task and the change.
- **A channel to you.** Through your assistant you see what needs you, answer worker questions, redirect or stop work, catch up on what you missed, and go away or quiet for a while.
- **Memory.** Notes about you and about each repo reach later workers, and workers save what they learn.
- **Adapters and session backends.** Agents plug in behind an adapter and run in a session backend. Today that's two adapters (Claude Code, and Google Antigravity's `agy` for lanes that ask for it) and two backends (tmux and Herdr Core).

## Documentation

- [Using it from chat](docs/usage.md): a sample session and everything you can ask for
- [Setup details](docs/setup.md) and [configuration](docs/configuration.md)
- [Worker login](docs/worker-login.md)
- [Attention, catch-up and away mode](docs/attention.md)
- [Checks and review](docs/checks-and-review.md)
- [Memory](docs/memory.md)
- [The ak CLI](docs/cli.md)
- [Architecture](docs/architecture.md) and [internals](docs/internals.md)
- [Herdr Core instead of tmux](docs/hc-backend.md)
- [Sandbox design](docs/sandbox.md)
- [Known gaps](docs/known-gaps.md)

## Status

It's a v0 prototype.

| application | status |
|---|---|
| Software development: a task goes from worktree to tests, lint, optional review and an opened PR | built. It stops at the PR. Iterating on PR review comments until it merges isn't built |
| Curated daily feed: interesting Slack discussions, design docs, PRs and ideas | planned, not built |
| Personal daily feed: journal articles, engineering blogs, X, LinkedIn, Reddit and Hacker News threads | planned, not built |
| Agent swarms: workers that coordinate through a shared discussion board (like Hugging Face's) to work on a long-horizon problem on their own | planned, not built |

The development app is compiled into the kernel today (`internal/devlane`, called from the supervisor). There's no separate application interface yet.

Other things that aren't there yet:

- Claude Code is the default agent, and only 2.1.332 is verified. The `agy` adapter has only run against a fake `agy`.
- The plugin needs Go. There are no prebuilt binaries.
- The reviewer isn't sandboxed. It runs as you and could find the first worker's session on disk.
- Check detection looks only at the top of the repo, so a monorepo needs its commands saved.
- The hc backend and the no-mistakes hand-off have had little or no live testing.
- No dashboard, phone channel or remote access. Away from the chat, only the notify command reaches you.

[docs/known-gaps.md](docs/known-gaps.md) has the full list.

## Safety

There isn't a credential boundary yet. Workers run as your OS user with all your credentials: git and SSH keys, the `gh` login, registry tokens and Claude Code's own login. They launch with `--dangerously-skip-permissions`. Nothing in v0 stops a worker from reading those, pushing somewhere else or writing to `ak.db`. The one rule the kernel enforces is on itself: it never merges. [docs/sandbox.md](docs/sandbox.md) has the plan for a sandbox.

The kernel also adds a workspace trust entry for each lane worktree to `~/.claude.json` (or `$CLAUDE_CONFIG_DIR/.claude.json`), since nobody is there to answer Claude Code's trust dialog. The entries stay after cleanup.

## Contributing

Issues and PRs are welcome. CI runs these on every PR, and a PR should pass them:

```sh
CGO_ENABLED=0 go vet ./...
CGO_ENABLED=0 go test ./...        # offline, fake claude and gh over real tmux
CGO_ENABLED=1 go test -race ./...  # race detector, needs a C compiler
gofmt -l .                         # should print nothing
```

`go test ./cmd/ak -run EndToEnd` is the quickest demo. [docs/development.md](docs/development.md) covers what the tests cover, the live hc tests and trying real Claude Code against a scratch repo.

## License

agent-kernel is licensed under the Apache License 2.0. See [LICENSE](LICENSE).
