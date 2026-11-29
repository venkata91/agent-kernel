# agent-kernel

A small kernel for running long-lived agent workers in the background, with applications built on top of it.

You talk to it from the chat you already use (Claude Code or Copilot CLI). The kernel runs the workers and keeps track of them. An application decides what the work is and what happens to the result.

It's inspired by [firstmate](https://github.com/kunchenguid/firstmate).

It's a v0 prototype: one static Go binary, `ak`, with all state in one SQLite database.

## The kernel

Running a few agent sessions in parallel by hand gets messy. You juggle terminals, check which one is waiting on you, and find out an hour later that one died at a login prompt. The kernel does that bookkeeping:

- **Durable lanes.** Each piece of work is a lane with a small state machine, stored in SQLite, so it survives restarts.
- **Supervision without an LLM.** One supervisor decides from hooks and process checks whether a worker is alive, stuck, waiting on you or finished. It relaunches dead workers and nudges idle ones.
- **A worker protocol.** Workers report back through a few calls (`progress`, `needs_decision`, `blocked`, `complete`, `fail`) and read your messages while they run.
- **A channel to you.** Through your assistant you see what needs you, answer worker questions, redirect or stop work, catch up on what you missed, and go away or quiet for a while.
- **Memory.** Notes about you and about each repo reach later workers, and workers save what they learn.
- **Adapters and session backends.** Agents plug in behind an adapter and run in a session backend. Today that's one adapter (Claude Code) and two backends (tmux and Herdr Core).

## Applications

| application | status |
|---|---|
| Software development: a task goes from worktree to tests, lint, optional review and an opened PR | built, and what the rest of this README covers. It stops at the PR. Iterating on PR review comments until it merges isn't built |
| Curated daily feed: interesting Slack discussions, design docs, PRs and ideas | planned, not built |
| Personal daily feed: journal articles, engineering blogs, X, LinkedIn, Reddit and Hacker News threads | planned, not built |
| Agent swarms: workers that coordinate through a shared discussion board (like Hugging Face's) to work on a long-horizon problem on their own | planned, not built |

With the development app, you name a repo and what you want done. The lane gets its own git worktree and branch and a Claude Code worker in a private tmux session. When the worker says it's done, the kernel runs the repo's checks, pushes the branch and opens a PR. It never merges. It can also take a question instead of a change and come back with findings.

That app is compiled into the kernel today (`internal/devlane`, called from the supervisor). There's no separate application interface yet.

## Quickstart

You need `git` 2.38 or newer, `tmux`, Claude Code and Go 1.26 or newer (the plugin builds `ak` from source), plus a logged-in `gh` if you want PRs. It uses Unix-only calls, so it doesn't build on Windows.

The repo you hand it needs an `origin` remote. Each lane starts from `origin/<base>` (origin's default branch, or `main`), so push anything the worker should see.

Workers are verified only against Claude Code 2.1.332. Yours is probably newer, since Claude Code updates itself, so add `export AK_ALLOW_UNVERIFIED=1` to the shell profile that starts your assistant. Without it, setup fails, and a submit is refused (or, with a supervisor already running, its lane fails at launch).

Install the plugin:

```sh
# Claude Code
claude plugin marketplace add venkata91/agent-kernel
claude plugin install agent-kernel@agent-kernel

# Copilot CLI
copilot plugin marketplace add venkata91/agent-kernel
copilot plugin install agent-kernel@agent-kernel
```

Then start a session and ask for something. You don't run any `ak` commands.

The first time, the plugin builds `ak`, which can take a minute or two. Until it's done the assistant only has a `check_setup` tool, and the setup skill has it fix what's missing. It asks you before it installs anything, clones a repo, stops a process or spends a model call on a live login check. The first submit starts a supervisor in the background. It logs to `~/.agent-kernel/supervise.log`, keeps running after the assistant exits, and every chat session on the machine shares it.

[docs/setup.md](docs/setup.md) covers what the plugin's launcher does, what `check_setup` checks, and setting up the MCP server without the plugin.

## What a session looks like

Trimmed from a real Copilot CLI session against a scratch repo:

> **You:** Using agent-kernel, start a background task on /tmp/aksmoke.gPwW/repo: add a file FAREWELL.txt containing the line bye. Then wait until the work is ready and tell me the result.
>
> **Copilot:** Lane `lb68830` queued. Waiting for it to finish.
>
> **Copilot:** The background task is finished. Lane `lb68830` added `FAREWELL.txt` containing the line `bye` on branch `ak/lb68830`, and opened a PR for review: https://example.invalid/pull/2 ... agent-kernel never merges, so merging is up to you.
>
> **You:** I don't want that change after all. Throw that lane's work away, yes, I confirm.
>
> **Copilot:** I discarded lane `lb68830` and closed it. Its local worktree and local branch `ak/lb68830` are deleted. That doesn't reach anything already on the remote: the pushed branch `ak/lb68830` and the PR at https://example.invalid/pull/2 are probably still there ...

## What you can ask for

Say it in plain words. The plugin's skills map it to a tool.

- **Tasks.** "Start a task on ~/src/app to fix X" gives a dev lane that ends in a PR. "Find out why X" or "review this" gives a report lane that ends with findings and no commit. "No PR, just push it" or "keep it local" changes the delivery, and "ship it through no-mistakes" hands the branch to a repo's [no-mistakes](docs/checks-and-review.md#handing-off-to-no-mistakes) gate.
- **Making it the default.** By default the assistant does reviews and fixes itself unless you ask for a worker. Say "send dev work and reviews to agent-kernel from now on" and it saves that as a user note. From then on, "review PR #12" or "fix X in ~/src/app" on a repo you have checked out goes to a lane unless you say "do it inline". "Forget that" turns it off.
- **Following along.** "How are my tasks going?", "anything need me?" or "tell me when it's done". Answer a worker's question in plain words, change its task while it runs ("also add tests"), pause, resume, cancel or retry it.
- **Finishing up.** "The PR merged, clean it up" removes the worktree and branch once the work has landed. "Throw it away" discards the work whether it landed or not, after confirming with you. A pushed branch or open PR stays, and it's yours to close.
- **Catching up.** "Catch me up" or "what did I miss since 9?" gives a short brief of what landed, what failed and what's waiting on you, then takes open questions one at a time.
- **Away and quiet.** "I'm going afk" keeps lanes running and holds worker questions until you're back. You can leave answers for particular questions ("if it asks which license, say MIT"). "Quiet mode" means the assistant tells you only about questions, failures and finished work. "I'm back" ends either.
- **Checks before delivery.** The kernel runs the repo's tests and lint before it pushes, using commands it finds (a Makefile, `go.mod`, `package.json`, ruff or pytest config) or ones you've saved ("always run `make ci` in this repo"). "Skip checks for this one" turns them off. "Also review it" adds a review by a fresh worker that sees only the task and the change.
- **Memory.** Notes carry over between tasks. "Remember that the tests need Docker" saves a note for that repo, and "write prose like ~/write-like-me.md" can be one for every repo. Workers save what they learn about a repo, and the assistant asks you whether to keep each one.

More detail: [catch-up, away mode and notifications](docs/attention.md), [checks and review](docs/checks-and-review.md), [memory](docs/memory.md). Every tool is also an `ak` command, see [docs/cli.md](docs/cli.md).

## How it works

```
 captain CLI/MCP ─┐                                  ┌─> lane table (pure, no I/O)
 worker MCP/CLI ──┼─> events (SQLite) ─> supervisor ─┼─> adapter (Claude Code) ─> session backend (tmux, hc)
 Claude hooks ────┘                                  ├─> devlane: worktree, deliver (push, PR), landed check
                                                     └─> lanes, runs, timers, effects, decisions, audit
```

[docs/architecture.md](docs/architecture.md) has diagrams of the whole system and a lane's run, with the RFC parts that aren't built yet marked.

Only the supervisor changes state. Your commands, worker reports and Claude Code hooks all insert events, and the supervisor (one per `AK_HOME`, held by a lock) handles them every 2 seconds. It launches queued lanes up to 2 at a time by default.

A lane moves through these states:

```
queued ──launch──> running ──complete──> verifying ──verify_pass | no_change──> done
running ──report──> done              (a report lane: its findings, no delivery)
running ──needs_decision | blocked | stale_park──> parked ──answer | resume──> queued
running ──run_lost──> queued          (at most 2 relaunches, then failed)
verifying ──verify_reject──> queued   (at most 2, then failed)
```

plus pause, cancel, retry, cleanup and discard. In `verifying` the kernel checks the worktree is clean and has commits, runs the checks and any review, then delivers. A worker that dies is relaunched, an idle one is nudged and then parked, and one that can't log in fails the lane with that reason. [docs/internals.md](docs/internals.md) covers events, liveness, steering, the worker protocol and the code map.

## Configuration

State lives in `AK_HOME` (default `~/.agent-kernel`). With the plugin, the supervisor gets your assistant's environment, so set these where you start Claude Code or Copilot CLI.

| Variable | What it does |
|---|---|
| `AK_HOME` | state directory |
| `AK_ALLOW_UNVERIFIED` | `1` launches Claude Code versions other than 2.1.332 |
| `AK_CLAUDE` | the `claude` binary, or a launcher like `maigent-claude` ([worker login](docs/worker-login.md)) |
| `AK_GH` | the `gh` binary |
| `AK_PASS_ENV` | extra variable names to pass to workers, comma separated, names ending in `*` match a prefix |
| `AK_NOTIFY_CMD` | a command to run for each new attention item ([notifications](docs/attention.md#notifications)) |
| `AK_SESSION_BACKEND` | `tmux` (default) or `hc` ([Herdr Core](docs/hc-backend.md)) |
| `AK_BIN`, `AK_SRC`, `AK_GO`, `AK_LAUNCH_WAIT` | the plugin's launcher ([setup](docs/setup.md)) |

Workers log in the way you do. The supervisor passes them its own login variables (`ANTHROPIC_*`, cloud provider and proxy ones) through a FIFO, so the values never touch disk. See [docs/worker-login.md](docs/worker-login.md).

## Safety

There isn't a credential boundary yet. Workers run as your OS user with all your credentials: git and SSH keys, the `gh` login, registry tokens and Claude Code's own login. They launch with `--dangerously-skip-permissions`. Nothing in v0 stops a worker from reading those, pushing somewhere else or writing to `ak.db`. The one rule the kernel enforces is on itself: it never merges.

The kernel also adds a workspace trust entry for each lane worktree to `~/.claude.json` (or `$CLAUDE_CONFIG_DIR/.claude.json`), since nobody is there to answer Claude Code's trust dialog. The entries stay after cleanup.

## Known gaps

- One agent, Claude Code, and only 2.1.332 is verified.
- The plugin needs Go. There are no prebuilt binaries.
- The reviewer isn't sandboxed. It runs as you and could find the first worker's session on disk.
- Check detection looks only at the top of the repo, so a monorepo needs its commands saved.
- The hc backend and the no-mistakes hand-off have had little or no live testing.
- No dashboard, phone channel or remote access. Away from the chat, only the notify command reaches you.

[docs/known-gaps.md](docs/known-gaps.md) has the full list.

## Development

```sh
CGO_ENABLED=0 go vet ./...
go test ./...                      # offline, fake claude and gh over real tmux
go test ./cmd/ak -run EndToEnd     # the quickest demo
CGO_ENABLED=1 go test -race ./...  # race detector; needs a C compiler
```

Commits should pass the first two. [docs/development.md](docs/development.md) covers what the tests cover, the live hc tests and trying real Claude Code against a scratch repo.
