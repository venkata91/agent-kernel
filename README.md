# agent-kernel

agent-kernel runs coding tasks in the background with Claude Code and hands you back a PR. You give it a task and a git repo. It makes a worktree and branch, starts Claude Code there in a private tmux session (or a Herdr Core terminal) and watches it. When the worker says it's done, the kernel pushes the branch and opens a PR. It never merges. If you don't want a PR, a lane can just push its branch, or keep everything on your machine and leave the branch for you to merge.

There's no LLM in the kernel itself. Whether a worker is alive, stuck, waiting on you or finished comes from Claude Code hooks, process checks and a small state machine, not from asking a model. The design keeps the agent behind an adapter so other models and agent CLIs can plug in later, but v0 ships only the Claude Code one.

This is a v0 prototype. It's one static Go binary, `ak`, with all state in one SQLite database.

## Try it from Claude Code or Copilot CLI

The easiest way in is to chat with the assistant you already use. `ak mcp-captain` is an MCP server on stdio that exposes the kernel's commands as tools. It acts as whoever runs it, so it needs no token.

You need Go to build, plus `git`, `tmux`, `claude` and a logged-in `gh` on PATH. Build `ak` onto your PATH and add the server:

```sh
CGO_ENABLED=0 go build -o ~/.local/bin/ak ./cmd/ak

# Claude Code: the plugin brings the server and a short workflow skill
claude --plugin-dir plugins/agent-kernel
# or install the plugin from this repo's marketplace
claude plugin marketplace add venkata91/agent-kernel && claude plugin install agent-kernel@agent-kernel
# or add only the server
claude mcp add agent-kernel -- ak mcp-captain

# Copilot CLI loads the same plugin
copilot --plugin-dir plugins/agent-kernel
# or add only the server (to ~/.copilot/mcp-config.json)
copilot mcp add agent-kernel -- ak mcp-captain
```

Then just ask. "Start a task on ~/src/app to fix the flaky retry test." "Have a worker find out why the cache misses." "How are my tasks going?" "Use v2." "The PR merged, clean it up."

The first tool call starts a supervisor in the background if none is running, logging to `$AK_HOME/supervise.log`. It keeps running after the assistant exits, and several chat sessions share it. Pass `-no-autostart` to `ak mcp-captain` if you'd rather run `ak supervise` yourself. State lives in `AK_HOME` (default `~/.agent-kernel`). To use another home, add `-e AK_HOME=...` to `claude mcp add` or `--env AK_HOME=...` to `copilot mcp add`.

The plugin also has an `agent-kernel-setup` skill, so you can just ask your assistant to set agent-kernel up. It finds or builds `ak`, registers the server, calls `check_setup` and works through whatever fails, asking you only for things like a login or stopping a running supervisor. How workers get their Claude login is under [Worker login](#worker-login).

The tools:

- `submit_task` starts a lane (one task, one worktree) and returns its id right away. Its `kind` is `dev` (the default) or `report`, and its `delivery` option is `pr`, `push` or `local`, same as `ak submit -kind` and `-deliver` below.
- `needs_attention` lists worker questions, blocked, stale and failed lanes, work ready for review, finished reports, unread steer messages and dead events, each with a next step.
- `wait_attention` blocks until one of those turns up that this chat session hasn't been shown yet, then returns just the new ones. The first call returns whatever is already open. It gives up after `timeout_seconds` (default 600, at most 1800). The skill tells the model to call it after submitting work or when you step away, and to relay what it returns. The server also sends each new item as an MCP log message, but only to clients that set a log level, so don't count on seeing those.
- `list_lanes`, `show_lane`, `recent_events` and `check_setup` only read. `show_lane` includes the command to watch a worker live.
- `steer_lane` sends a worker new instructions while it runs, without stopping it. See [Steering a worker](#steering-a-worker).
- `answer_question`, `pause_lane`, `resume_lane`, `cancel_lane`, `retry_lane` and `redrive_event` work like the CLI commands below.
- `cleanup_lane` and `discard_lane` are marked destructive in their MCP annotations and their descriptions.

On 2026-11-27 we ran the whole flow this way with Claude Code 2.1.332 (`claude -p`) against a scratch repo and `demo/fake-gh`. It submitted two tasks, relayed a worker's question about which license to name, passed the answer back and cleaned up both lanes after their PRs. Copilot CLI 1.0.116 (`copilot -p`) submitted a task to the same supervisor, reported its PR and cleaned it up.

## Use the CLI

Everything the tools do is also a command:

```sh
CGO_ENABLED=0 go build -o bin/ak ./cmd/ak
bin/ak version                     # ak and Claude Code versions, and whether that one is verified
bin/ak doctor                      # can this machine run lanes, and would a worker be logged in?
bin/ak supervise &                 # the one supervisor per AK_HOME
bin/ak submit -repo ~/src/app "Fix the flaky retry test in pkg/client"
bin/ak status                      # lanes, activity, open questions, PR links
bin/ak show <lane>                 # runs, questions, audit trail, attach command
bin/ak attention -wait             # block until something new needs you
bin/ak answer <lane> "use v2"      # answer a worker's question
bin/ak steer <lane> "add tests"    # new instructions for a worker ("-" reads stdin)
bin/ak cleanup <lane>              # after the work has landed
```

The rest are `pause`, `resume`, `cancel`, `retry`, `discard`, `redrive <event>` and `events`. Each command is written to the database as an event and the CLI waits for the supervisor's verdict. With no supervisor running it just stays queued.

`ak attention` lists what needs you now. `ak attention -wait` blocks until something new does, or until `-timeout` (default 10m). Each answer ends with a cursor; pass it as `-since` next time so you only hear about newer items. `-json` prints the cursor and the items.

To hear about items without asking, give the supervisor a command with `-notify-cmd` or `AK_NOTIFY_CMD`. It runs through `/bin/sh` once per new item, with the item as one line of JSON on stdin:

```json
{"id":3,"kind":"question","lane":"l3fa9c1","title":"Fix the flaky retry test","repo":"/home/you/src/app","text":"Which API?"}
```

`kind` is `question`, `blocked`, `stale`, `failed`, `review` (a PR in `pr_url`, or a pushed or local branch in `text`), `silent` (a busy worker gone quiet), `report` (a report's findings, or a dev lane's reason that no change was needed, in `text`), `unread` (a worker that didn't read a steer message) or `dead` (with `event`). Commands run one at a time, off the supervisor's tick. One that runs past `-notify-timeout` (default 10s) is killed, and a failure is only logged. Each item is sent at most once: if the command fails, or the supervisor stops before it runs, the item isn't sent again. `ak attention` still lists it.

`AK_HOME` holds `ak.db`, `leader.lock`, `worktrees/<lane>` and `runs/<lane>/<n>` (each run's launch script, settings, MCP config and prompt). `AK_CLAUDE` and `AK_GH` point at other `claude` and `gh` binaries. `AK_CLAUDE` can also name a launcher, see [Worker login](#worker-login).

`ak submit -deliver` picks what happens to the branch when the worker's done. `pr` is the default: push it and open a PR. `push` pushes it and opens nothing. `local` pushes nothing at all. The kernel still checks the branch is clean and has commits, then marks the lane done and leaves the branch in your repo. `ak show` says where it is and the `git merge` that lands it. `ak status` has a DELIVERY column.

Not every task should end in a commit. `ak submit -kind report` asks a question instead: the worker investigates and calls `complete` with its findings, and is told not to commit. Nothing is pushed or opened. The lane goes straight to done, the findings are kept in the database, `ak show` prints them in full and `ak attention` lists them as a `report` item. Cleanup removes a report lane's worktree with no landed check, but refuses if the worker left changes or commits there. A dev lane can also end with nothing to deliver: a worker that finds the task already done calls `complete` with `no_change` and says why. The kernel checks the branch really has no changes or commits, then marks the lane done with that reason and delivers nothing.

`cancel` stops the worker and keeps the worktree and branch. `cleanup` removes them only once the work has landed: a clean tree whose HEAD is on origin, in a merged PR, or already in the base branch by content. A `local` lane only counts as landed once its work is in the base branch, locally or on origin, by ancestry or content. `discard` removes them anyway.

## Herdr Core instead of tmux

`ak supervise -session-backend hc` (or `AK_SESSION_BACKEND=hc`) starts new runs as Herdr Core terminals. You need `hc` on PATH or `AK_HC` pointing at it. We built and tested against hc 0.1.15. tmux is still the default. For the chat path, pass the same flag to `ak mcp-captain`. It only matters when that call starts the supervisor, since a running one keeps its backend.

The kernel uses a core session of its own, named `ak-` plus 8 hex digits from a hash of `AK_HOME` (the same name as its tmux socket). It never touches your own hc core. Every hc call pins `HC_SESSION` and drops the other inherited `HC_*` variables, the session name `default` is refused, and the kernel only lists, types into or kills terminals labelled with its own `ak.home`. The core keeps running after the supervisor exits, so workers survive a restart the same way they do on tmux. `AK_HC_SESSION` and `AK_HC_SOCKET` move the terminals onto another core.

If reaching that core needs environment of its own, such as a lab core's XDG dirs, put it in `AK_HC_ENV` (`NAME=VALUE` entries separated by commas or newlines) instead of exporting it into the supervisor's shell. The kernel adds it to its hc calls only, so the supervisor, its `claude --version` checks and tmux workers never see it. Workers on hc do inherit the core's environment: hc starts a core on first contact with the caller's environment, `AK_HC_ENV` included, and a core someone else started keeps theirs. The launch script unsets the login and multiplexer variables and turns off Claude Code's autoupdater, but anything else in the core's environment, XDG dirs included, reaches the worker.

Each run records which backend it started on. If you restart the supervisor on the other backend, old runs are adopted or stopped through the backend that launched them and new ones start on the new backend.

To watch a worker, `ak show <lane>` prints the attach command:

```sh
env -u HC_TERMINAL_ID -u HC_TERMINAL_SOCKET -u HC_SCOPE -u HC_SOCKET HC_SESSION=ak-1a2b3c4d hc attach ak-<lane>-<n>
```

Anything you type goes to Claude Code. Detach with ctrl+\, or add `--observe` after `attach` to watch without typing. With the same `HC_SESSION`, `hc ls` lists the kernel's terminals and `hc read <name>` prints a screen. Terminals also carry `herdr.space` and `herdr.tab` labels, so the Herdr app should show the kernel as one space with a tab per run. We haven't tried that.

## How it works

```
 captain CLI/MCP ─┐                                  ┌─> lane table (pure, no I/O)
 worker MCP/CLI ──┼─> events (SQLite) ─> supervisor ─┼─> adapter (Claude Code) ─> session backend (tmux, hc)
 Claude hooks ────┘                                  ├─> devlane: worktree, deliver (push, PR), landed check
                                                     └─> lanes, runs, timers, effects, decisions, audit
```

Only the supervisor changes state. Everything else (your commands, worker reports, Claude Code hooks) just inserts an event with a dedup key. The supervisor holds an `flock` leader lock, and each tick it fires due timers, drains events, polls live runs and launches queued lanes up to `-max-live` (default 2). An event is acked in the same transaction as the state change it causes. A failing one backs off and goes dead after 5 attempts, and `ak redrive` puts it back. A dead event goes into its lane's audit trail, and `ak status`, `ak show` and `needs_attention` show it on the lane with the redrive command. Such a lane isn't counted as busy. Pushes and PRs are effect rows that check for an existing branch head or PR first, so a retried delivery never opens a second PR.

A lane moves through these states:

```
queued ──launch──> running ──complete──> verifying ──verify_pass | no_change──> done
running ──report──> done              (a report lane: its findings, no delivery)
running ──needs_decision | blocked | stale_park──> parked ──answer | resume──> queued
running ──run_lost──> queued          (at most 2 relaunches, then failed)
verifying ──verify_reject──> queued   (at most 2, then failed)
```

plus pause, cancel, retry, cleanup and discard. `internal/lane/lane.go` has the full table, with which actor may fire each event. Anything not in it is rejected. `verifying` is where the kernel checks the worktree is clean and has commits, then delivers it the way the lane asked (PR, push, or nothing).

Workers talk back through five calls: `progress`, `needs_decision`, `blocked`, `complete` and `fail`, served over MCP (`ak mcp`) and as `ak worker <call>`. A sixth, `read_messages` (`ak worker read`), fetches the captain's messages. Each run gets a fresh token in `AK_TOKEN`, and a call from an ended or replaced run is refused (the CLI exits 3). Every call except `progress` ends the run and keeps the worktree. On a report lane `complete` must carry the findings, and `complete` with `no_change` must say why.

The kernel never asks the model if it's alive. It reads Claude Code hooks and checks the process by pid plus start time:

- No hook within 120 seconds of launch: save the screen to `grace-capture.txt` in the run dir. If it shows a login prompt the lane fails with that reason, otherwise the run is lost.
- A `StopFailure` hook saying the worker can't authenticate fails the lane.
- Idle 60 seconds after a `Stop` without a report: nudge, up to twice, then park the lane as stale. Before each nudge the kernel reads the bottom of the screen, and a login error there fails the lane instead. A worker expecting a long silent stretch can report progress with `wait_minutes` (120 at most).
- Process gone: relaunch after 30 then 60 seconds, resuming the same Claude Code conversation when the dead run had taken a prompt, and fail the lane after 2 relaunches.
- Busy 30 minutes with no hook shows as `busy-stale` in `ak status`. Nothing acts on it.

Whenever the kernel ends a session the worker didn't report on (stale park, a failed login, pause, cancel), it first saves the screen to `exit-capture.txt` in the run dir. `ak show` and `show_lane` print the last 15 lines of the newest saved screen, this one or `grace-capture.txt`, with its path.

### Steering a worker

`ak steer` and `steer_lane` store the message as a row and leave the run alone. The kernel never pastes the message into the worker's terminal. It types one line telling the worker to call `read_messages`, and the worker gets the text from that call, which also acknowledges it. A worker that hasn't read it after 2 minutes is told again, up to 3 times. After that the message shows as unread in `ak status` and `needs_attention`, and pausing and resuming the lane hands it over in the prompt.

A lane that isn't running (queued, parked, paused, failed, cancelled) gets its unread messages in the next run's prompt. `ak show` and `show_lane` list every message with how it was delivered and whether it was read. Done and closed lanes refuse new messages, since no worker will run there again.

On 2026-11-28 a real Claude Code 2.1.332 worker on tmux was steered six seconds into a `sleep 45` it had been told to run. It read the message four seconds later and added the file the message asked for before it committed.

On start, the supervisor reconciles with the session backend. It adopts live runs, stops orphans and turns dead runs into exit events.

| package | what it does |
| --- | --- |
| `internal/store` | SQLite schema and queries |
| `internal/lane` | the transition table |
| `internal/lock` | leader lock |
| `internal/supervisor` | event handling, launches, liveness, reconcile, captain commands |
| `internal/adapter/claude` | launch script, hook mapping, workspace trust, version check |
| `internal/session` | tmux and hc backends, each private to `AK_HOME` |
| `internal/worker` | worker protocol, as a CLI and an MCP server |
| `internal/devlane` | worktrees, the task brief, delivery, landed check, `gh` |
| `internal/captain` | captain MCP server and supervisor autostart |
| `cmd/ak` | the CLI |

## Tests and the demo

`go test ./...` runs offline. It covers the store, the lane table, the lock, the landed check against local bare repos, the Claude Code adapter launching a fake `claude` in real tmux, and the supervisor over a stub adapter (crash and relaunch, decisions, nudges, each delivery mode, delivery retry, cancel, cleanup, reconcile and more). `internal/captain` drives every captain tool. `internal/adapter/claude` also tests the login checks, including output from a launcher, and runs the env pipe through bash. `cmd/ak` runs the real binary end to end over tmux with `demo/fake-claude` and `demo/fake-gh` (once directly and once through a stand-in for maigent-claude), runs login failures and `ak doctor` the same way, and smoke-tests `ak mcp-captain` over stdio. `go test ./cmd/ak -run EndToEnd` is the quickest demo.

The hc backend is tested against a fake `hc`. `TestHcLive` and `TestEndToEndHc` need a real core and skip unless `AK_HC_LIVE_SESSION` and `AK_HC_LIVE_SOCKET` name one. Use a throwaway core with its own XDG dirs, never one you work in.

To try real Claude Code without a GitHub repo, use a scratch repo with a local bare origin and `demo/fake-gh`:

```sh
D=$(mktemp -d)
git init -q --bare -b main $D/origin.git
git init -q -b main $D/repo && echo '# greeter' > $D/repo/README.md
git -C $D/repo add . && git -C $D/repo commit -qm init
git -C $D/repo remote add origin $D/origin.git
git -C $D/repo push -q -u origin main && git -C $D/repo remote set-head origin main
export AK_HOME=$D/home AK_GH=$PWD/demo/fake-gh FAKE_GH_DIR=$D/gh
bin/ak supervise > $D/supervise.log 2>&1 &
bin/ak submit -repo $D/repo "Add a POSIX shell script greet.sh that prints 'Hello, NAME!' ..."
```

We ran this once on 2026-11-27 with Claude Code 2.1.332. Going by the audit trails:

- `greet.sh` went from submit to PR in 11 seconds, in one run.
- A task that had to ask first called `needs_decision`. After `ak answer`, the next run resumed the same conversation with `--resume` and delivered.
- After a `kill -9` on Claude Code mid-task, the kernel marked the run lost within a second and relaunched it 30 seconds later, and the lane delivered. The dead run's token then got exit 3 from `ak worker progress`.
- `ak cleanup` passed the landed check on all four lanes.

That run also caught a bug the fakes couldn't. Started from inside a Claude Code session, workers inherited `CLAUDE_CODE_CHILD_SESSION`, which turns off transcript saving, so every `--resume` failed. The launch script now unsets the parent session's variables.

The hc backend had its own live run the same day on hc 0.1.15. A run started on hc, the supervisor was restarted on tmux, and the new one adopted the hc run, ended its terminal when the worker reported `complete` and delivered the PR.

## Worker login

Workers log in to Claude the way you do, from environment variables or Claude Code's stored login. The supervisor passes each new worker the login variables from its own environment, and that's the only way they get there.

The list is `ANTHROPIC_*`, `CLAUDE_CODE_USE_*` (Bedrock, Vertex, Foundry), `CLAUDE_CODE_OAUTH_TOKEN`, `CLAUDE_CONFIG_DIR`, the AWS and Google Cloud variables, and the proxy ones (`HTTPS_PROXY` and friends, `NODE_EXTRA_CA_CERTS`). `DefaultPassEnv` in `internal/adapter/claude/env.go` has all of it. If your login needs something else, a proxy port say, add it with `AK_PASS_ENV` (comma separated, `PREFIX_*` allowed). At start the supervisor logs the names it will pass, never the values.

The values never touch disk. A tmux server or hc core keeps the environment of whoever started it, which may be an older supervisor or a shell with some other login, so the launch script first unsets every name on the list. Then it reads the login from a FIFO in the run dir (`env.pipe`, mode 0600) that the supervisor writes once the session opens it. Nothing else in the run dir holds a value, and neither do `ak.db`, the audit trail or the logs.

The supervisor resolves `AK_CLAUDE` (default `claude`) to an absolute path when it starts and refuses to start if it can't, so every launch runs that file whatever `PATH` the session has. Workers run with `DISABLE_AUTOUPDATER=1`, so Claude Code never updates itself inside a lane.

### Launchers such as maigent-claude

`AK_CLAUDE` can name a launcher that sets things up and then runs `exec claude "$@"`. `maigent-claude` is one. It makes sure the local maigent proxy is up, points Claude Code at it with the proxy's key and execs `claude`, so with `AK_CLAUDE=maigent-claude` workers log in through it and nothing has to be copied from your shell. Through a launcher:

- the kernel skips the launcher's own output lines when it reads `claude --version` and `claude auth status`
- each step execs, so the pid and start time the kernel tracks belong to Claude Code
- hooks, workspace trust and `--resume` relaunches work as they do with plain `claude`

`ak doctor` and `check_setup` suggest `AK_CLAUDE=maigent-claude` when it's on PATH and `AK_CLAUDE` isn't set. maigent-claude may upgrade Claude Code in place first, and a worker that comes up on a version outside the verified range is refused like any other.

On 2026-11-28 two real workers on this kernel's dev box ran through maigent-claude, from a supervisor with no `ANTHROPIC_*` or `MAIGENT_*` variables. One committed the file it was asked for and was done 7.4 seconds after submit. The other asked the captain a question first. After the answer, its relaunch picked up the same conversation with `--resume`, and the pid the kernel tracked for it was Claude Code's own. No key or token value turned up in any file either check wrote.

### When a worker can't log in

The lane fails at once with `worker not logged in: <why>`, which `ak status`, `ak show`, `needs_attention` and the notify command all show. The kernel doesn't nudge it or relaunch it. It looks in five places:

- Before each launch it runs `claude auth status` with the environment a worker would get. No login means no launch.
- Claude Code asks once whether to use an `ANTHROPIC_API_KEY` it hasn't seen, and a worker can't answer. So before launch the kernel looks for an answer in `customApiKeyResponses` in `~/.claude.json`, keyed by the key's last 20 characters as Claude Code stores it. Through maigent-claude it checks the launcher's key instead. With no answer on record the launch is refused, and the fix is to run `claude` (or the launcher) once in a terminal and answer.
- A key or token the API rejects makes Claude Code send `StopFailure` with `authentication_failed`, which fails the lane.
- A worker still stuck at a login prompt when the launch grace check fires fails with what the screen said.
- Claude Code fires its hooks even when it only shows `Not logged in`, so a worker can look like one that went idle. The idle check reads the last 8 lines of the screen before it nudges, and a login error there fails the lane.

`submit_task` won't queue a task when it would start a supervisor whose workers can't log in. With a supervisor already running it queues the task, but warns if that supervisor's own login check failed.

### Checking setup

`ak doctor` checks `ak` on PATH, the home, `git`, `gh`, `tmux` or `hc`, the Claude Code version (and launcher), the supervisor and whether a worker would be logged in. Each failure comes with a fix. `ak doctor -live` also sends Claude one tiny prompt, which proves the key works and costs one small model call. The captain server runs the same checks as `check_setup`, in its own environment, which is the one a supervisor it starts would get.

## Credential boundary

There isn't one yet. Workers run as your OS user with all your ambient credentials: git and SSH keys, the `gh` login, package registry tokens and Claude Code's own login. They launch with `--dangerously-skip-permissions`, so Claude Code won't prompt for anything. Nothing in v0 stops a worker from reading those credentials, pushing somewhere else or writing to `ak.db`. Run tokens keep a replaced run from changing kernel state by mistake, but they aren't security. The one rule the kernel enforces is on itself: it never merges.

Login variables get no more protection. A worker can read its own, and so can anything else running as you. The FIFO keeps them off disk and out of the kernel's records, nothing more. And a tmux server or hc core that a supervisor started keeps that supervisor's environment, login included, for as long as it runs. The launch script clears those names before it reads the pipe, but the server process still has them.

The kernel also adds a workspace trust entry for each lane worktree to `~/.claude.json` (or `$CLAUDE_CONFIG_DIR/.claude.json`), because Claude Code's trust dialog can't be answered by a program. It only trusts the top of a linked git worktree, and the entries stay after cleanup.

## Known gaps

- One adapter (Claude Code) and one lane type (dev). Only Claude Code 2.1.332 is verified, and other versions are refused unless you pass `-allow-unverified` (or set `AK_ALLOW_UNVERIFIED=1`).
- Nudges haven't been checked against a real idle Claude Code on either backend. On tmux a TUI can drop an Enter that arrives with pasted text, so the backend waits 300 ms first. On hc, newlines in a nudge become " - ". A nudge that doesn't land just leads to the next one and then a park.
- After switching backends, a stray session on the old one stays until a supervisor runs there again. Runs themselves are handled on either.
- Nothing stops the kernel's hc core. It idles after the last run until you stop it (`HC_SESSION=ak-… hc server stop`) or reboot, and it keeps the environment of whichever supervisor started it.
- Two kernel homes sharing one hc core through `AK_HC_SESSION` can collide on terminal names, and the second launch fails with `name_taken`.
- If a repo's `CLAUDE.md` imports files from outside it, Claude Code asks for approval and nobody answers. The launch grace check should stop the run. Not tested live.
- The API key check reads `customApiKeyResponses` from `~/.claude.json`, which Claude Code doesn't document. It matches 2.1.332.
- For a launcher other than maigent-claude the kernel can't see which key it sets. A worker stuck at the API key question is only caught by the launch grace check, 120 seconds in.
- Login pass-through on hc has only run against the fake `hc` in the tests, not a real core.
- The idle login check matches the screen captured from a logged-out Claude Code 2.1.332, but hasn't run against a live one.
- Copilot CLI passing `AK_CLAUDE` or login variables to the server it starts hasn't been checked.
- `ak doctor -live` waits up to 90 seconds for its test prompt. A proxy that hangs on a bad key shows up as unknown, not failed.
- `busy-stale` is display only.
- The steer doorbell has reached a real Claude Code only on tmux. On hc it has only reached the fake `hc` in the tests.
- Claude Code times out a tool call after `MCP_TOOL_TIMEOUT` milliseconds, and progress messages don't extend it. If yours is shorter than `wait_attention`'s timeout, the call fails instead of returning "nothing new". Raise it or have the model pass a smaller `timeout_seconds`.
- Each hook is a separate `ak` process start, and the tick is single-threaded and blocks on git and `gh` calls.
- No outbox, attention budget, dashboard, memory or remote access.
- Tests have never run under the race detector, which needs cgo.
