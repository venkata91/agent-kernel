# agent-kernel

[![CI](https://github.com/venkata91/agent-kernel/actions/workflows/ci.yml/badge.svg)](https://github.com/venkata91/agent-kernel/actions/workflows/ci.yml)
[![Go version](https://img.shields.io/github/go-mod/go-version/venkata91/agent-kernel)](go.mod)
[![License](https://img.shields.io/github/license/venkata91/agent-kernel)](LICENSE)

agent-kernel runs coding agents in the background and keeps track of them for you. It's for a developer who works in Claude Code or Copilot CLI and wants several tasks going at once without babysitting terminals. You ask for a task in that chat, and a worker does it in its own git worktree. The kernel runs the repo's checks, opens a PR and follows it until you merge. It never merges for you.

It's one static Go binary, `ak`, with all state in one SQLite database. It's inspired by [firstmate](https://github.com/kunchenguid/firstmate).

## Why agent-kernel

- **The supervisor is code, not a model.** A worker exiting, going idle, finishing or hitting red CI is handled by rules in Go, with no model call by default. firstmate's model supervisor took 4,284 turns and $575 over 18 days on one fleet, about 15% of its spend ([cost](docs/cost.md)).
- **State survives restarts.** Lanes, events and side effects live in SQLite, so they outlive a crash or a reboot. Kill the supervisor, and the next one adopts the workers still running. A retried delivery never opens a second PR for the same commit.
- **The repo's own gates.** The kernel runs the repo's tests and lint itself before it delivers the branch or PR, and can add a review by a fresh worker.
- **It follows the PR, and never merges.** Review comments, red CI and conflicts go back to the worker. You make the merge.
- **You stay in your chat.** You drive it from Claude Code or Copilot CLI in plain words. A worker's question reaches you there, and only what needs you interrupts you.
- **Many workers, more than one harness.** 20 lanes run at once by default, on Claude Code or Copilot CLI. Set `AK_HARNESS=copilot` to default workers and reviews to Copilot CLI. Pick a model and reasoning effort per lane, with separate reviewer settings and repo defaults too ([configuration](docs/configuration.md)).
- **It's yours.** One binary on your machine, with your tools and logins. There's no hosted service.
- **A base for more apps.** Lanes, workers, events, attention, memory and notifications are generic. The software factory is the first app. The goal is that the next ones, like the daily feeds, use the same parts instead of writing their own supervisor.

## A kernel with apps on top

The kernel is a set of primitives: lanes, workers, events, attention, memory and notifications. An app decides what the work is and what happens to the result. The software factory, which takes a task to a PR and follows it to merge, is the only app so far. It's still compiled into the kernel ([split design](docs/design/kernel-app-split.md)), and once you pin a skills pack, its Claude Code and Copilot CLI dev workers load it from [venkata91/software-factory-skills](https://github.com/venkata91/software-factory-skills) ([skills](docs/skills.md)). Until then, workers run on your own Claude Code or Copilot CLI setup.

## Install

You need a Unix system (it doesn't build on Windows), `git` 2.38 or newer, `tmux`, Claude Code, and Go 1.26 or newer, since the plugin builds `ak` from source. For PRs you also need a logged-in `gh`. Then install the plugin:

```sh
# Claude Code
claude plugin marketplace add venkata91/agent-kernel
claude plugin install agent-kernel@agent-kernel

# Copilot CLI
copilot plugin marketplace add venkata91/agent-kernel
copilot plugin install agent-kernel@agent-kernel
```

Workers are verified only on Claude Code 2.1.332, 2.1.349 and 2.1.351. Claude Code updates itself, so yours is probably newer. If it is, add `export AK_ALLOW_UNVERIFIED=1` to the shell profile that starts your assistant. Without it, `check_setup` fails and `submit_task` refuses the task with nothing queued. If a supervisor is already running, its own setting decides, the one it started with. `check_setup` and `submit_task` read that setting from the supervisor, along with the Claude Code it launches and the version it last read. `submit_task` warns only when that supervisor would refuse the worker. To change the setting, restart the supervisor from a shell that has it. `ak submit` from a shell runs none of these checks.

## Start

You don't run any `ak` commands. Open a chat and ask:

> Using agent-kernel, start a task on ~/src/app to fix the flaky retry test.

The repo needs an `origin` remote. A dev lane starts from `origin/<base>` (origin's default branch, or `main`), so push anything the worker should see. A report lane on a PR ("review PR 12") starts at the PR's head.

The first time, the plugin builds `ak`, which can take a minute or two. Until then your assistant has only a `check_setup` tool, and the setup skill fixes what's missing. It asks before it installs anything, clones a repo, stops a process or spends a model call on a live login check.

The first submit starts a supervisor in the background. It logs to `~/.agent-kernel/supervise.log` and keeps running after the assistant exits. After that, ask "how are my tasks going?" or "tell me when it's done". [Usage](docs/usage.md) has a sample session, and [setup](docs/setup.md) covers running without the plugin.

## How a task flows

1. **Submit.** Your chat turns the request into a lane. A lane lives in SQLite, so it survives restarts.
2. **Lane.** The kernel makes a worktree for it on branch `ak/<lane>`.
3. **Worker.** A Claude Code worker runs in tmux, or Copilot CLI or `agy` if the lane asks for one. The supervisor relaunches a worker that dies and nudges one that goes idle. A worker's question shows up in your chat, and you answer in plain words.
4. **Checks.** When the worker says it's done, the kernel runs the repo's tests and lint itself ([checks and review](docs/checks-and-review.md)).
5. **Review.** If you turn it on, a fresh worker reviews the change. Its prompt holds only the task and the change. It isn't sandboxed, though. It runs as you in a full worktree and could find the first worker's session on disk.
6. **Deliver.** The kernel pushes the branch and opens a PR. A lane can also end in a pushed or local branch. A report lane ("find out why X", "review PR 12") ends with findings and no commit.
7. **Follow the PR.** Review comments, red CI and conflicts go back to the same worker, up to 5 rounds by default, and you hear only when it needs you. Once you merge, the kernel removes the worktree and branch and tells you ([following a PR](docs/internals.md#following-a-pr)).

## Status

It's a v0 prototype. [Known gaps](docs/known-gaps.md) lists what's missing, like prebuilt binaries. [Architecture](docs/architecture.md#compared-with-other-tools) compares agent-kernel with firstmate, Infinitary, super-board, Claude Code, Copilot CLI and the cloud agents.

## Safety

There isn't a credential boundary yet. Workers run as your OS user with all your credentials: git and SSH keys, the `gh` login, registry tokens and Claude Code's own login. Claude Code and `agy` workers launch with `--dangerously-skip-permissions`, and Copilot CLI workers with `--yolo`. Nothing in v0 stops a worker from reading those, pushing somewhere else or writing to `ak.db`. The one rule the kernel enforces on itself is that it never merges. [Sandbox](docs/sandbox.md) has the plan.

The captain's chat runs as you too. [Captain mode](docs/design/captain-mode.md) (`claude --agent agent-kernel:captain`) takes away its Edit, Write and Bash and its integrations' write tools. Don't put the captain's process in an OS box, or turn on Copilot CLI's sandbox in a captain. The supervisor it starts would be boxed with it and couldn't push or open PRs.

## Documentation

- Using it: [chat](docs/usage.md), [setup](docs/setup.md), [configuration](docs/configuration.md), [worker login](docs/worker-login.md), [attention and away mode](docs/attention.md), [the ak CLI](docs/cli.md)
- Lanes: [repos](docs/repos.md), [checks and review](docs/checks-and-review.md), [memory](docs/memory.md), [worker skills](docs/skills.md)
- Inside: [architecture](docs/architecture.md), [internals](docs/internals.md), [Herdr Core](docs/hc-backend.md), [sandbox design](docs/sandbox.md)

## Contributing

Issues and PRs are welcome. [Development](docs/development.md) has the commands CI runs on every PR. `go test ./cmd/ak -run EndToEnd` is the quickest demo.

## License

agent-kernel is licensed under the Apache License 2.0. See [LICENSE](LICENSE).
