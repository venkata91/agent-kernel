# agent-kernel

[![CI](https://github.com/venkata91/agent-kernel/actions/workflows/ci.yml/badge.svg)](https://github.com/venkata91/agent-kernel/actions/workflows/ci.yml)
[![Go version](https://img.shields.io/github/go-mod/go-version/venkata91/agent-kernel)](go.mod)
[![License](https://img.shields.io/github/license/venkata91/agent-kernel)](LICENSE)

agent-kernel runs long-lived coding agents in the background and keeps track of them for you. You talk to it from the chat you already use (Claude Code or Copilot CLI): hand it a task on a repo, and a Claude Code worker does it in its own git worktree while you keep working. When the worker is done, the kernel runs the repo's checks, pushes the branch and opens a PR. Then it follows the PR: review comments, failing checks and conflicts go back to the same worker, and when you merge it the kernel cleans up. It never merges. It's one static Go binary, `ak`, with all state in one SQLite database, and it's inspired by [firstmate](https://github.com/kunchenguid/firstmate).

## Why

Running a few agent sessions in parallel by hand gets messy. You juggle terminals, check which one is waiting on you, and find out an hour later that one died at a login prompt. agent-kernel does that bookkeeping. Work lives in durable lanes that survive restarts, a supervisor that runs no LLM by default notices dead, stuck and idle workers, and anything that needs you shows up in your chat.

It's built as a kernel with applications on top. The kernel runs workers and tracks them. An application decides what the work is and what happens to the result. Software development is the only application so far.

### What it adds

| compared with | agent-kernel adds |
|---|---|
| firstmate | A supervisor that is a Go program, not a model session. firstmate's watcher costs nothing while it waits, but each wake is a model turn (see below). agent-kernel decides those events in code. One static binary and one SQLite database, driven from the Claude Code or Copilot CLI chat you already use. |
| plain Claude Code | Claude Code's background sessions (`claude agents`) also keep running after you close the terminal, and its supervisor can restart one that exits unexpectedly. agent-kernel adds a lane per task with its state in SQLite, nudges for idle workers and parking of stale ones, workers that keep running while no supervisor is up, for as long as it's down, and that the next supervisor adopts ([internals](docs/internals.md#liveness); Claude Code's stop unless a new supervisor connects within about a minute), and tests and lint that the kernel runs itself before it pushes and opens the PR ([checks](docs/checks-and-review.md)). |
| Copilot CLI | Copilot CLI's subagents run inside the session that started them and report back to it. Its local sessions stop when you quit it, and its `/delegate` hands a task to GitHub's cloud agent, which opens a PR. agent-kernel's lanes and supervisor keep going after you quit, and it keeps the work on your machine, with your tools, and runs the repo's checks before the PR. |

Where it's weaker:

- It stops at the PR. It doesn't iterate on review comments, which Claude Code's `/ship` and Copilot CLI's `/pr auto` do.
- Rules first. A case the rules don't cover goes to you, where firstmate's model would decide, unless the repo turns on the [judge lane](docs/design/judge-lane.md) ([#187](https://github.com/venkata91/agent-kernel/issues/187)), whose model decides some of them behind the kernel's rules.
- Claude-first. Workers are Claude Code unless a lane asks for `agy` or Copilot CLI, and the `agy` adapter has only run against a fake. Review lanes always run on Claude Code, and a judge runs on Claude Code or Copilot CLI, not `agy`.
- No credential boundary yet (see [Safety](#safety)).

### Cost compared with firstmate

firstmate's supervisor is a model session, so each supervision event costs a model turn. agent-kernel's supervisor is a Go program that makes no model calls unless a repo turns on the judge lane's model tiers. On one firstmate fleet over 18 days (2026-11-12 to 2026-11-30):

| | supervision turns | supervision dollars | share of fleet spend |
|---|---:|---:|---:|
| firstmate | 4,284 | $575 | 15% of $3,745 |
| agent-kernel (no judge model tiers) | 0 | $0 | 0% |

Workers, review and your own chat cost tokens either way. The trade-off is judgment: firstmate's model decides odd cases, agent-kernel's rules send them to you, unless a repo turns on the [#187](https://github.com/venkata91/agent-kernel/issues/187) judge lane. It spends model runs on those corner cases only. [docs/cost.md](docs/cost.md) has the per-model and per-PR numbers, the full spend breakdown, the token paths agent-kernel still has, and how to reproduce the measurement.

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
4. **Review the PR.** When the lane finishes you get a PR link. Review comments, red CI and conflicts on it go back to the worker, up to 5 rounds, and you hear only when it needs you. Merging is up to you.
5. **Clean up.** Once you merge the PR the kernel removes the worktree and branch and tells you. For a lane it doesn't follow, "the PR merged, clean it up" does it.

The first submit starts a supervisor in the background. It logs to `~/.agent-kernel/supervise.log`, keeps running after the assistant exits, and every chat session on the machine shares it. [docs/setup.md](docs/setup.md) covers what the plugin's launcher does, what `check_setup` checks, and setting up the MCP server without the plugin.

## Features

- **Durable lanes.** Each piece of work is a lane with a small state machine, stored in SQLite, so it survives restarts.
- **Supervision without an LLM.** One supervisor decides from hooks and process checks whether a worker is alive, stuck, waiting on you or finished. It relaunches dead workers and nudges idle ones.
- **Dev lanes and report lanes.** A dev lane ends in a PR, a pushed branch or a local branch. A report lane answers a question ("find out why X", "review this") with findings and no commit.
- **Checks before delivery.** The kernel runs the repo's tests and lint before it pushes, and can add a review by a fresh worker that sees only the task and the change.
- **A channel to you.** Through your assistant you see what needs you, answer worker questions, redirect or stop work, catch up on what you missed, and go away or quiet for a while.
- **A board in your tmux.** Opt in and every live worker shows as a read-only window in a tmux session named `ak` on your own tmux server ([the board](docs/internals.md#the-board)).
- **Memory.** Notes about you and about each repo reach later workers, and workers save what they learn.
- **Adapters and session backends.** Agents plug in behind an adapter and run in a session backend. Today that's three adapters (Claude Code, plus Google Antigravity's `agy` and GitHub Copilot CLI for lanes that ask for them) and two backends (tmux and Herdr Core).

## Documentation

- [Using it from chat](docs/usage.md): a sample session and everything you can ask for
- [Setup details](docs/setup.md) and [configuration](docs/configuration.md)
- [Worker login](docs/worker-login.md)
- [Attention, catch-up and away mode](docs/attention.md)
- [Repos](docs/repos.md)
- [Checks and review](docs/checks-and-review.md)
- [Memory](docs/memory.md)
- [The ak CLI](docs/cli.md)
- [Architecture](docs/architecture.md) and [internals](docs/internals.md)
- [Herdr Core instead of tmux](docs/hc-backend.md)
- [Sandbox design](docs/sandbox.md)
- [Known gaps](docs/known-gaps.md)
- [Cost compared with firstmate](docs/cost.md)

## Status

It's a v0 prototype.

| application | status |
|---|---|
| Software development: a task goes from worktree to tests, lint, optional review and an opened PR | built. The kernel follows the PR until it merges, sending reviews, red CI and conflicts back to the worker |
| Curated daily feed: interesting Slack discussions, design docs, PRs and ideas | planned, not built |
| Personal daily feed: journal articles, engineering blogs, X, LinkedIn, Reddit and Hacker News threads | planned, not built |
| Agent swarms: workers that coordinate through a shared discussion board (like Hugging Face's) to work on a long-horizon problem on their own | planned, not built |

The development app is compiled into the kernel today (`internal/devlane`, called from the supervisor). There's no separate application interface yet.

Other things that aren't there yet:

- Claude Code is the default agent, and only 2.1.332 is verified. The `agy` adapter has only run against a fake `agy`. For Copilot CLI workers only 1.0.123-2 is verified ([known gaps](docs/known-gaps.md)).
- The plugin needs Go. There are no prebuilt binaries.
- The reviewer isn't sandboxed. It runs as you and could find the first worker's session on disk.
- Check detection looks only at the top of the repo, so a monorepo needs its commands saved.
- The hc backend and the no-mistakes hand-off have had little or no live testing.
- No dashboard, phone channel or remote access. Away from the chat, only the notify command reaches you.

[docs/known-gaps.md](docs/known-gaps.md) has the full list.

## Safety

There isn't a credential boundary yet. Workers run as your OS user with all your credentials: git and SSH keys, the `gh` login, registry tokens and Claude Code's own login. They launch with `--dangerously-skip-permissions`. Nothing in v0 stops a worker from reading those, pushing somewhere else or writing to `ak.db`. The one rule the kernel enforces is on itself: it never merges. [docs/sandbox.md](docs/sandbox.md) has the plan for a sandbox.

The captain's chat runs as you too. Captain mode (`claude --agent agent-kernel:captain`) takes away its Edit, Write and Bash and its integrations' write tools ([captain mode](docs/design/captain-mode.md)). Don't put the captain's process in an OS box, or turn on Copilot CLI's sandbox in a captain: the supervisor it starts would be boxed with it and couldn't push or open PRs.

The kernel also adds a workspace trust entry for each lane worktree to `~/.claude.json` (or `$CLAUDE_CONFIG_DIR/.claude.json`), since nobody is there to answer Claude Code's trust dialog. The entries stay after cleanup.

## Contributing

Issues and PRs are welcome. CI runs these on every PR, and a PR should pass them:

```sh
CGO_ENABLED=0 go vet ./...
CGO_ENABLED=0 go test ./...                    # offline, fake claude and gh over real tmux
CGO_ENABLED=1 go test -race -timeout 20m ./... # race detector, needs a C compiler
gofmt -l .                                     # should print nothing
```

`go test ./cmd/ak -run EndToEnd` is the quickest demo. [docs/development.md](docs/development.md) covers what the tests cover, the live hc tests and trying real Claude Code against a scratch repo.

## License

agent-kernel is licensed under the Apache License 2.0. See [LICENSE](LICENSE).
