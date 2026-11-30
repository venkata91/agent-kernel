# Known gaps

## Agent and setup

- Claude Code is the default adapter, and only 2.1.332 is verified. Before launching, the kernel runs `claude --version` (or `$AK_CLAUDE --version`) once per launch pass and refuses any other version unless `AK_ALLOW_UNVERIFIED=1`. A launcher that upgrades Claude Code or runs a different `claude` after that check isn't caught, and that includes one that does it while an earlier lane in the same pass is launching.
- The `agy` adapter is built from firstmate's notes on agy 1.2.0 and 1.2.1 and has only run against a fake `agy`, so newer agy needs `AK_ALLOW_UNVERIFIED=1`. The adapter uses no hooks: liveness comes from its status row, read every 5 seconds, so a turn shorter than that can go unseen. agy 1.4.x reads hooks from `.agents/hooks.json`, and using them is issue #95. A relaunch starts fresh from the brief because resume was never verified. There's no login check: a worker stuck at a sign-in screen shows no status row and launch grace ends it. The worker reports through `ak worker`, not MCP, and the lane can't pick a model.
- The plugin needs Go to build `ak`. There are no prebuilt binaries.
- After the launcher hands a session over to the real server, the client keeps the stub's short MCP instructions, which send it to the agent-kernel skill for the rest.
- Claude Code times out a tool call after `MCP_TOOL_TIMEOUT` milliseconds, and progress messages don't extend it. If yours is shorter than `wait_attention`'s timeout, the call fails instead of returning "nothing new". Raise it or have the model pass a smaller `timeout_seconds`.
- While a setup check fails and no supervisor runs, nothing starts one, so `cancel_lane`, `cleanup_lane` and `discard_lane` stay queued too until the check passes.
- A supervisor from an older `ak` keeps running without newer features until you restart it. One from before checks existed delivers lanes without the checks or review saved for their repo (`repo_checks` says so, and a lane with settings of its own is refused). One from before memory launches workers without notes or `remember`, and one from before away mode still sends `silent` items.

## Workers

- On tmux a TUI can drop an Enter that arrives with pasted text, so the backend waits 300 ms first. A nudge that doesn't land just leads to the next one and then a park.
- The kernel finds a run's leftover processes by the `AK_TOKEN` in `/proc/<pid>/environ`, and that misses some. A process that rewrites its title over its environment loses the token (Perl's `$0`, postgres, nginx, setproctitle in gunicorn or celery), and so does one that clears it (`env -i`). The kernel can't read another user's processes (anything run through `sudo`), and it doesn't reach what a worker starts through a daemon or service manager (a Docker container, `systemd-run`). If such a process has left the worktree, it outlives the run and the relaunch. There is no cgroup per run, and on macOS, which has no `/proc`, the kernel ends only the harness's process group.
- A daemon a worker happens to start, such as gpg-agent for a signed commit or a Gradle or Bazel server, carries the run's token and is killed when the run ends, even if something else uses it by then.
- A lane doesn't relaunch while any process works in its worktree, including your own shell there, or a server a check left running after it detached. It waits with no limit. The captain sees the processes in the lane's activity, and after 2 minutes gets a `silent` item naming them.
- `busy-stale` only reports. Nothing stops or nudges a worker that is busy but silent.
- If the kernel can't kill a session, the supervisor won't start. That covers a session left by a failed launch and one no run owns. The captain sees `supervisor: NOT running and could not start one`, and every queued command waits until someone kills the session by hand.
- If a repo's `CLAUDE.md` imports files from outside it, Claude Code asks for approval and nobody answers. The launch grace check should stop the run. Not tested live.
- The idle login check matches the screen captured from a logged-out Claude Code 2.1.332, but hasn't run against a live one.
- `check_setup` with `live: true` (and `ak doctor -live`) waits up to 90 seconds for its test prompt. A proxy that hangs on a bad key shows up as unknown, not failed.

## Checks and review

- The reviewer isn't sandboxed. It's told only the task and the change, but it runs as you and could find the first worker's session on disk.
- Check detection looks only at the top of the repo. A monorepo whose tests live in subdirectories needs its commands saved with `repo_checks`.
- Detected checks use the supervisor's environment. A plain `pytest` sees only the packages installed for it, and a missing dependency fails the check as if the worker broke it. Save a command that sets up the environment (`tox`, say).
- The no-mistakes hand-off has only run against a bare repo standing in for the gate.

## Everything else

- Each hook is a separate `ak` process start, and the tick is single-threaded. Deliveries run off it and stop at `ak supervise -deliver-timeout` (default 5m), but it still blocks on a cleanup's landed check (same limit) and on the fetch when a lane's worktree is made (no limit).
- The kernel's own git calls on a lane (status, fetch, reset, making the worktree, the delivery push) run none of your hooks, from `.git/hooks`, `core.hooksPath` or hooks defined in config, and don't recurse into submodules, since a worker can write any of those (#100). git 2.54 runs hooks defined in config but can't turn them off by event, so on 2.54 the kernel lists their names before each call and turns each off. A worker that adds one between that list and the call still gets it run. git 2.55 and later have no such gap. So a `pre-push` secret scanner or policy hook doesn't check a delivery push, a `post-checkout` hook doesn't run when the kernel makes a worktree, and your `push.recurseSubmodules=check` doesn't stop a push whose submodule commit is on no remote. In place of git-lfs's `pre-push` hook, when the pushed commit's `.gitattributes` uses Git LFS, the kernel runs `git lfs push` before its push. If `git-lfs` isn't on the supervisor's PATH but git config sets LFS up (as `git lfs install` does), the push fails, since a worker with git-lfs on its own PATH could have stored objects the push would leave out. Its fetch doesn't start git's auto maintenance either, so that runs on your own git commands. Edits inside a checked-out submodule don't count as uncommitted when a lane is checked before delivery, because finding them means running git inside it. A moved submodule HEAD does count.
- A supervisor killed with SIGKILL leaves its delivery's `git` and `gh` calls running, since each runs in its own process group. Nothing stops them, and one that hangs stays until someone kills it. The next supervisor's delivery takes a PR one of them opened as its own.
- Kernel git calls turn off every filter and merge driver in your git config, since git runs them in the lane worktree and a worker can plant the code they load (nbstripout's `python -m`, npx). So a filter like nbstripout doesn't apply to the kernel's `status`, `reset` or `worktree add`. The landed check merges with `git merge-file`, so it can see a lockfile conflict that npm-merge-driver would have merged and say the lane hasn't landed. git-lfs filters still run, so lanes get their LFS files. A diff driver isn't turned off, because the kernel runs no `git diff`.
- No outbox, attention budget, dashboard, phone channel or remote access.
- The race detector isn't part of the default `go test ./...`, since it needs cgo. Run it by hand ([development.md](development.md)).

The hc backend and memory have gaps of their own, listed in [hc-backend.md](hc-backend.md#gaps) and [memory.md](memory.md#gaps).
