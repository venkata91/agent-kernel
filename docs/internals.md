# Internals

## Overview

```
 captain CLI/MCP ─┐                                  ┌─> lane table (pure, no I/O)
 worker MCP/CLI ──┼─> events (SQLite) ─> supervisor ─┼─> adapter (Claude Code) ─> session backend (tmux, hc)
 Claude hooks ────┘                                  ├─> devlane: worktree, deliver (push, PR), landed check
                                                     └─> lanes, runs, timers, effects, decisions, audit
```

[Architecture](architecture.md) has diagrams of the whole system and a lane's run, with the RFC parts that aren't built yet marked.

## Lane states

A lane moves through these states:

```
queued ──launch──> running ──complete──> verifying ──verify_pass | no_change──> done
running ──report──> done              (a report lane: its findings, no delivery)
running ──needs_decision | blocked | stale_park──> parked ──answer | resume──> queued
running ──run_lost──> queued          (at most 2 relaunches, then failed)
verifying ──verify_reject──> queued   (at most 2, then failed)
```

plus pause, cancel, retry, cleanup and discard. In `verifying` the kernel checks the worktree is clean and has commits, runs the checks and any review, then delivers. A worker that dies is relaunched, an idle one is nudged and then parked, and one that can't log in fails the lane with that reason. A lane resumed after its worker reported `blocked` tells the next worker so, with the reason it gave.

## Events and the supervisor

Only the supervisor changes state. Everything else (your commands, worker reports, Claude Code hooks) inserts an event with a dedup key. Worker reports and hooks reach the supervisor over a socket in the run dir, and it inserts their events ([the broker](sandbox.md#the-akdb-broker)). The supervisor holds an `flock` leader lock. Each tick (every 2 seconds by default) it fires due timers, drains events, polls live runs, reads delivered PRs in repos that turn that on, and launches queued lanes up to `-max-live` (default `AK_MAX_LIVE`, else 2).

An event is acked in the same transaction as the state change it causes. A failing one backs off and goes dead after 5 attempts, and redrive puts it back. A dead event shows on its lane with the redrive command. If the lane can't move until it's redriven (a dead delivery, say), it stops counting as busy. Pushes and PRs are effect rows that look for an existing branch head or PR first, so a retried delivery never opens a second PR for the same commit. A merged PR counts only if its head is the commit being delivered, so commits after a merge get a new PR. PRs from forks are ignored, since `gh pr list --head` matches a fork's branch of the same name. If a worker rewrites a commit the kernel already pushed (an amend or a rebase), the kernel force-pushes the lane's `ak/<id>` branch with a lease on its own earlier push. A head on origin that the kernel didn't push (someone else's commit on the branch, say) is never overwritten, and the delivery goes dead until you fix the branch and redrive it. A lane records origin's fetch and push URLs at submit, and the `no-mistakes` remote's push URL on a no-mistakes lane, and pushes to those, since a worker can change a remote in the config its worktree shares. A lane can't follow a change to them. If they no longer match, launch fails the lane until you set them back and retry it, delivery goes dead until you set them back and redrive it, and cleanup refuses until you set them back and clean it up again, or discard the lane.

`internal/lane/lane.go` has the full transition table, including which actor may fire each event, and rejects anything not in it. A report lane ends straight in `done` with the worker's findings stored in the database. A worker that finds a dev task already done calls `complete` with `no_change`, and the kernel confirms the branch really has no changes or commits before it accepts that.

## The worker protocol

Workers talk back through five calls: `progress`, `needs_decision`, `blocked`, `complete` (which may list up to 5 `side_findings`, problems outside the task) and `fail`, served over MCP (`ak mcp`) and as `ak worker <call>`. Every one except `progress` ends the run and keeps the worktree. Two more don't end it: `read_messages` fetches messages from you, and `remember` saves a note ([memory](memory.md)). A reviewer's calls are only `progress`, `approve`, `request_changes` and `blocked`. A judge's are its answer tools, one per action it may take plus `undecided`, and each ends the run. Each run gets a fresh token in `AK_TOKEN`, and a call from an ended or replaced run is refused (the CLI exits 3). The token isn't security, it only keeps a replaced run from changing state by mistake.

## Liveness

The kernel reads Claude Code hooks and checks the worker process by pid plus start time:

- A worker process that dies is noticed within a poll interval. The kernel saves its screen to `exit-capture.txt`, and the `run_lost` audit row ends with the screen's last 5 non-blank lines, which the captain sees quoted. Both backends keep a dead harness's session, and its screen, until the kernel kills it: hc keeps finished terminals, and the kernel starts tmux sessions with `remain-on-exit` on. It relaunches the worker after 30 seconds, then 60, resuming the same Claude Code conversation if the dead run had taken a prompt. After 2 relaunches the lane fails.
- No hook within 120 seconds of launch: the kernel saves the screen to `grace-capture.txt` in the run dir. If it shows a login prompt the lane fails with that reason. Otherwise the run counts as lost.
- Idle 60 seconds after a `Stop` with no report: the kernel nudges it, up to twice, then parks the lane as stale. A repo's [judge](checks-and-review.md#the-judge) may look first and wait, at most twice per run. If the screen shows cloud credentials that didn't load, the park reason says so ([worker login](worker-login.md)). A worker expecting a long silent stretch can call `progress` with `wait_minutes` (120 at most). A judge run's first nudge comes after 5 seconds, not 60: Claude Code sends a judge its prompt before the ak MCP server connects, so its first turn often ends without the tools to answer with.
- Busy 30 minutes with no hook shows as `busy-stale` in `ak status` and becomes a `silent` attention item. The kernel doesn't stop or nudge the worker, unless its repo's [judge](checks-and-review.md#the-judge) says to nudge.
- A launch that fails and leaves a session the kernel can't kill keeps its run unended, so the lane doesn't relaunch beside it. It holds a slot, shows as `session survives a failed launch` and becomes a `silent` item whose guidance says so. The kernel tries the kill again once a minute, and once it works the run ends as the launch failure and spends a relaunch.

Ending a run also ends what the worker started, as far as the kernel can find it. Closing the pane doesn't reach what a worker ran, because Claude Code starts each Bash tool shell in a session of its own, and `setsid` or `nohup` get out of reach the same way. The run's processes inherit its `AK_TOKEN`, and that is how the kernel finds them: after the harness exits it reads `/proc/<pid>/environ` and sends each process with the token SIGTERM, then SIGKILL. A process that clears or rewrites its environment loses the token, and the kernel then misses it (see known gaps). Before relaunching a lane it does the same for all of the lane's earlier runs, then looks for any other process whose working directory is in the worktree. It leaves that one alone, since it may be yours, but waits for it to end and tries again after the relaunch backoff (30 seconds by default). The audit log names the processes (`relaunch_wait`), and `ak status` shows them as the lane's activity. After 2 minutes the lane becomes a `silent` item whose guidance names them. Every tick checks them again, even while every worker slot is busy. The wait ends at the first tick after they have all ended. A change in which processes hold it is recorded at most once per backoff, so a build or dev server that keeps starting processes doesn't add an audit row every tick.

Whenever the kernel ends a session the worker didn't report on (a stale park, a failed login, pause, cancel), it first saves the screen to `exit-capture.txt`. `ak show` and `show_lane` print the last 15 lines of the newest saved screen, with its path.

On start, the supervisor reconciles with the session backend. It adopts live runs, stops orphans and turns dead runs into exit events. A run it finds that never started (the last supervisor died mid-launch) requeues its lane without spending a relaunch, up to 3 in a row since the lane last had a live worker, and the next launch resumes the conversation from before it. A failed launch whose session outlived the kill isn't one of these. It ends as that launch failure, spends a relaunch, and the next launch starts fresh.

## Steering a worker

`steer_lane` and `ak steer` store the message as a row and leave the run alone. The kernel never pastes the message into the worker's terminal. It types one line telling the worker to call `read_messages`, which returns the text and marks it read. A worker that hasn't read it is told again 2 minutes later, 3 times in all. After that the message shows as unread in `ak status` and `needs_attention`, and pausing and resuming the lane hands it over in the prompt.

A lane that isn't running gets its unread messages in the next run's prompt. Done and closed lanes refuse new messages.

## The board

Workers run on the kernel's private tmux server (`tmux -L ak-<hash of AK_HOME>`), so the kernel never touches your own tmux sessions, and `ak show` gives the command to attach to one worker. The board is an opt-in view of all of them at once. With it on (`ak board on`, or `set_board` from chat), the supervisor keeps a session named `ak` on your own tmux server with one window per live worker, review lanes included, named `<lane>-<short title>`. Each window runs a read-only nested attach, `env -u TMUX tmux -L <private socket> attach -r -t '=<session>'`, so a stray key can't type into a worker. To take a worker over, use the attach command from `ak show`.

The tick works out which windows the board should show, from the runs that are live on tmux. When that changes, and once a minute anyway, it hands the list to a goroutine that makes the tmux calls, so the board never holds up a lane. That goroutine adds missing windows, then removes the ones whose run ended or was replaced by a relaunch. A new supervisor does the same on its first tick, which reconciles a board the last one left. Each tmux call has a 5 second limit, and a supervisor that stops cancels the one in flight. A failure is logged with its reason (`ak board` shows the latest) and retried a minute later.

This crosses into your tmux server, which the private server avoided, so the board is careful there:

- It touches only the `ak` session, and only one it made. It marks that session with the user option `@ak-board`, and the attach pane in each window it makes through the pane's start command, which carries `AK_BOARD=<private socket name>/<random id>/<lane>/<session>`. tmux fixes a pane's start command when it makes the pane, before any hook of yours runs, so a pane a creation hook adds is never mistaken for the board's. The board acts on those marks, not names. A session named `ak` without the mark is yours and the board leaves it alone. Windows you add to the board's session stay, and so do panes you split off a board window or a hook adds: the board removes only its own attach pane, and tmux closes the window once no pane is left. Kernels with different `AK_HOME`s share the session, and each removes only its own panes.
- It checks its marks in the same tmux command that acts on them: a window is added only if the `ak` session still carries `@ak-board`, and a pane is killed only if it still has the start command the board listed (both with `if-shell -F`). So a session named `ak` that replaced the board's gets nothing, and a reused pane id, as after your server restarts, kills nothing.
- It never starts your tmux server: every call passes `tmux -N`. If none is running it waits, and the board fills in within a minute of one starting. A server it started would carry the supervisor's environment, which may be a chat front end's, and keep running when the kernel is done with it.
- While a window shows a worker, the worker's screen takes that window's size, as it does for any attach.
- Off, the default, it makes no tmux calls at all. Switching it off removes its windows if a supervisor is running. If that fails, the supervisor retries, waiting from 2 seconds and doubling up to 5 minutes, until it succeeds, and `ak board` shows the latest failure meanwhile. Switching it off records the removal as owed, so if no supervisor is running then, or it stops first, the next one removes the windows. With the hc backend it does nothing, and `ak board` says why.

`AK_BOARD_SOCKET` points the board at another tmux server (`tmux -L <name>`). Tests use it so they never touch yours.

## Code map

| package | what it does |
| --- | --- |
| `internal/store` | SQLite schema and queries |
| `internal/lane` | the transition table |
| `internal/lock` | leader lock |
| `internal/supervisor` | event handling, launches, liveness, reconcile, checks and review, captain commands |
| `internal/adapter/claude` | launch script, hook mapping, workspace trust, version check |
| `internal/adapter/agy` | the same for agy, plus reading busy and idle off its screen |
| `internal/adapter/copilot` | the same for Copilot CLI, whose hooks load as a plugin from the run dir |
| `internal/adapter/term` | session plumbing the adapters share: the env FIFO, exit, trust checks |
| `internal/session` | tmux and hc backends, each private to `AK_HOME`, and the board on your tmux server |
| `internal/worker` | worker protocol, as a CLI and an MCP server |
| `internal/devlane` | worktrees, the task brief, check detection and running, delivery, landed check, `gh` |
| `internal/memory` | notes kept between tasks: scopes, tiers, budgets, aging and the brief's Memory section |
| `internal/captain` | captain MCP server, setup checks and supervisor autostart |
| `cmd/ak` | the CLI |
| `plugins/agent-kernel` | the Claude Code and Copilot CLI plugin: launcher and skills |
