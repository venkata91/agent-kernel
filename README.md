# agent-kernel

Model- and harness-agnostic agent kernel (v0 prototype)

v0 runs coding tasks on Claude Code without an LLM in the kernel. You submit a task against a git repo. The kernel gives it a worktree and branch, starts Claude Code in a private tmux session and watches it through hooks and process checks. When the worker reports it's done, the kernel pushes the branch and opens a PR. It never merges.

It's one static Go binary, `ak` (built with `CGO_ENABLED=0`), and all state sits in one SQLite database in WAL mode. It uses `modernc.org/sqlite` because that driver is pure Go, and the official MCP `go-sdk` for the worker and captain servers.

## Use it from Claude Code / Copilot CLI

You can run the kernel by chatting with your assistant instead of typing `ak` commands. `ak mcp-captain` is an MCP server on stdio whose tools are the captain commands. Each tool sends the same event the CLI sends and waits for the supervisor's verdict. It needs no token, since it acts for whoever runs it.

Put `ak` on PATH (it needs the same tools as the CLI, below), then add the server to your assistant:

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

For a home other than `~/.agent-kernel`, add `-e AK_HOME=...` to `claude mcp add` or `--env AK_HOME=...` to `copilot mcp add`.

Then just ask: "start a task on ~/src/app to fix the flaky retry test", "how are my tasks going?", "use v2", "the PR merged, clean it up". The tools:

- `submit_task` starts a lane and returns its id right away.
- `needs_attention` lists worker questions, blocked, stale and failed lanes, PRs ready for review and dead events, each with what to do next. The server instructions and the skill tell the model to call it when you ask how things are going and after it submits work. The server sends no MCP notifications, so that call is how questions reach you.
- `list_lanes`, `show_lane` (with the tmux command to watch a worker live) and `recent_events` only read.
- `answer_question`, `pause_lane`, `resume_lane`, `cancel_lane`, `retry_lane` and `redrive_event` work like the CLI commands.
- `cleanup_lane` and `discard_lane` are marked destructive, both in their MCP annotations and at the start of their descriptions.

If no supervisor holds the leader lock for `AK_HOME`, the first tool call starts one in the background, logging to `$AK_HOME/supervise.log`, and the result says so. It keeps running after the assistant exits. Several sessions can share a home: they find the running supervisor and never start a second one. With `ak mcp-captain -no-autostart`, commands stay queued until you run `ak supervise`.

On 2026-11-27 Claude Code 2.1.332 ran the whole flow this way in `claude -p`, against a scratch repo and `demo/fake-gh`. It submitted two tasks, relayed a worker's question about which license to name, passed the answer back and cleaned up both lanes after their PRs. Copilot CLI 1.0.116, in `copilot -p`, submitted a task to the same supervisor, reported its PR and cleaned it up.

## Run it

You need `git`, `tmux`, `claude` and a logged-in `gh` on PATH.

```sh
CGO_ENABLED=0 go build -o bin/ak ./cmd/ak
bin/ak version                     # ak and Claude Code versions, and whether that one is verified
bin/ak supervise &                 # the one leader per AK_HOME
bin/ak submit -repo ~/src/app "Fix the flaky retry test in pkg/client"
bin/ak status                      # lanes, activity, open questions, PR links
bin/ak show <lane>                 # runs, questions, audit trail, tmux attach command
bin/ak answer <lane> "use v2"      # answer a worker's question
bin/ak cleanup <lane>              # after the work has landed
```

The other captain commands are `pause`, `resume`, `cancel`, `retry`, `discard`, `redrive <event>` and `events`. Each one becomes a row in the event table and the CLI waits for the supervisor's verdict. If no supervisor is running, the command stays queued until one starts.

State lives in `AK_HOME` (default `~/.agent-kernel`): `ak.db`, `leader.lock`, `worktrees/<lane>` and `runs/<lane>/<n>` with each run's launch script, settings, MCP config and prompt. `AK_CLAUDE` and `AK_GH` point at other `claude` and `gh` binaries.

## Demo

`go test ./cmd/ak -run EndToEnd` is the offline version. It drives the real binary over tmux with `demo/fake-claude` standing in for the model and `demo/fake-gh` for GitHub.

The live demo ran once on 2026-11-27 against Claude Code 2.1.332. It used a scratch repo with a local bare `origin`, and `demo/fake-gh` because a real PR needs a GitHub repo:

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

What happened, going by each lane's audit trail:

- `greet.sh` went from submit to PR in 11 seconds, with one run.
- A task that had to ask first (`CONTRIBUTING.md`) called `needs_decision`. The kernel stopped the session and parked the lane. After `ak answer`, the next run resumed the same Claude Code conversation with `--resume` and delivered.
- `kill -9` on Claude Code mid-task: the kernel marked the run lost within a second, relaunched it 30 seconds later with a new token and the same conversation, and the lane delivered. The dead run's token then got exit 3 (stale) from `ak worker progress`.
- `ak cleanup` passed the landed check on all four lanes and removed their worktrees.

The live run also found a bug the fakes couldn't. Started from inside a Claude Code session, workers inherited `CLAUDE_CODE_CHILD_SESSION`, and Claude Code turns transcript saving off when it sees that. So every `--resume` failed with "No conversation found" and one lane burned its relaunch budget. The launch script now unsets the parent session's variables. The kernel also resumes only a run that took a prompt, so a failed resume falls back to a fresh session.

## Architecture

```
 captain CLI/MCP ─┐                                  ┌─> lane table (pure, no I/O)
 worker MCP/CLI ──┼─> events (SQLite) ─> supervisor ─┼─> adapter (Claude Code) ─> session backend (tmux)
 Claude hooks ────┘                                  ├─> devlane: worktree, deliver (push, PR), landed check
                                                     └─> lanes, runs, timers, effects, decisions, audit
```

Everything outside the supervisor only inserts events, each with a dedup key. The supervisor is the only writer of lanes, runs, timers, effects and decisions. It holds an `flock` leader lock and re-checks it every tick.

A tick fires due timers, then drains events. Each event is claimed with a 600 second visibility timeout and acked in the same transaction as the state change it causes. A failing event backs off (2^attempts seconds, capped at 300) and goes dead after 5 attempts, and `ak redrive` puts it back. Then the tick polls live runs for exits and launches queued lanes up to `-max-live` (default 2).

Pushes and PRs are effect rows. The kernel looks for an existing branch head or PR before it creates one, so a retried delivery never opens a second PR.

Each run gets an incarnation number and a fresh token. Worker and hook calls carry the token, and a call from an ended or replaced run is refused when it's written and again when it's consumed.

The adapter interface has capability flags (hook liveness, resume, interrupt, trust prep) and sits on a separate session backend. v0 has only the Claude Code adapter, a stub for tests, and tmux.

| package | what it does |
| --- | --- |
| `internal/store` | SQLite schema and queries: events, timers, lanes, runs, effects, decisions, audit |
| `internal/lane` | the transition table |
| `internal/lock` | leader lock |
| `internal/supervisor` | event handling, launches, stale ladder, reconcile, captain commands |
| `internal/adapter/claude` | launch script, hook mapping, workspace trust, version check |
| `internal/session` | tmux on a socket private to `AK_HOME` |
| `internal/worker` | worker protocol, as a CLI and an MCP server |
| `internal/devlane` | worktrees, the brief, delivery, landed check, `gh` |
| `internal/captain` | captain MCP server: tools, verdict wait, supervisor autostart |
| `cmd/ak` | the CLI |

### Lane states

```
queued ──launch──> running ──complete──> verifying ──verify_pass──> done
queued ──launch_refused──> failed
running ──needs_decision | blocked | stale_park──> parked ──answer | resume──> queued
queued | running ──pause──> parked
running ──fail──> failed
running ──run_lost──> queued          (at most 2 relaunches, then run_lost_final ──> failed)
verifying ──verify_reject──> queued   (at most 2, then verify_reject_final ──> failed)
queued | running | parked | verifying ──cancel──> cancelled
failed | cancelled ──retry──> queued
done | failed | cancelled ──cleanup | discard──> closed
```

`internal/lane/lane.go` has the full table, including which actor may fire each event. Anything not in it is rejected, and the tests walk every row and every rejected pair.

### Liveness

The kernel never asks the model whether it's alive. It reads Claude Code hooks (`UserPromptSubmit`, `PostToolUse`, `Stop`, `StopFailure`, `SessionEnd`) and checks the process by pid plus start time.

- No hook within 120 seconds of launch: save the screen to `grace-capture.txt` in the run dir, stop the session, treat the run as lost.
- Idle for 60 seconds after a `Stop` without a report: nudge, up to twice. Then stop the session and park the lane as stale. A worker expecting a long silent stretch can report progress with `wait_minutes` (120 at most) to push this back.
- Process gone: the run is lost. The kernel relaunches only after the exit is confirmed, waiting 30 then 60 seconds, and fails the lane after 2 relaunches.
- Busy for 30 minutes with no hook shows as `busy-stale` in `ak status`. Nothing acts on it in v0.

On start, the supervisor reconciles with tmux. It adopts runs that are alive and current, stops orphans, turns dead runs into exit events and kills sessions no run owns.

### Worker protocol

Five calls: `progress`, `needs_decision`, `blocked`, `complete` and `fail`. They're served over MCP (`ak mcp`) and as `ak worker <call>`, and every one needs the run's token from `AK_TOKEN`. A stale token gets an error telling the worker to stop, and the CLI exits 3. Every call except `progress` ends the run. The kernel stops the session and keeps the worktree.

### Cancel and cleanup

`cancel` stops the session and keeps the worktree and branch. `cleanup` removes them only once the landed check passes: a clean tree whose HEAD is on origin, in a merged PR, or already in the base branch by content. `discard` removes them anyway.

## Credential boundary

Workers run as your OS user with all your ambient credentials: git and SSH keys, the `gh` login, package registry tokens and Claude Code's own login. They launch with `--dangerously-skip-permissions`, so Claude Code won't prompt for anything. Nothing in v0 stops a worker from reading those credentials, pushing somewhere else or writing to `ak.db` directly. Tokens and the worker protocol keep a replaced run from changing kernel state by mistake. They aren't a security boundary. The only rule the kernel enforces is on itself: it never merges.

The kernel also adds a workspace trust entry for each lane worktree to `~/.claude.json` (or `$CLAUDE_CONFIG_DIR/.claude.json`). Claude Code's trust dialog can't be answered by a program and defaults to exit, so trust has to be on record before launch. It refuses to trust anything but the top of a linked git worktree, which is what each lane gets.

## Known gaps

- One adapter (Claude Code) and one lane type (dev). Only Claude Code 2.1.332 is verified, and other versions are refused unless you pass `-allow-unverified`.
- Nudges are typed into tmux, and a TUI can drop an Enter that arrives with pasted text. The backend waits 300 ms before Enter. That hasn't been checked against a real idle session, and a nudge that doesn't land just leads to the next one and then a park.
- If a repo's `CLAUDE.md` imports files from outside it, Claude Code asks for approval and the kernel doesn't answer. The run should get no hooks and be stopped by the launch grace check. Not tested live.
- `busy-stale` is display only.
- No credential isolation, as above. Trust entries stay in `~/.claude.json` after cleanup.
- Each hook is a separate `ak` process start.
- The tick is single-threaded and blocks on git and `gh` calls.
- No outbox, attention budget, dashboard, memory or remote access.
- Tests have never run under the race detector, which needs cgo.

## Tests

`go test ./...` covers the store (dedup, claims, backoff, dead events and redrive, timers), the lane table, the leader lock, the landed check against local bare repos, the Claude Code adapter launching a fake `claude` in real tmux, and supervisor integration over a stub adapter. That last part runs the happy path, crash and relaunch with stale tokens, decisions, idle nudges and park, declared waits, launch grace, verify rejects, delivery retry and redrive, pause, cancel, cleanup and discard, refused launches, leadership and reconcile. `internal/captain` drives every captain tool against a real store and supervisor over the stub adapter. `cmd/ak` adds the end-to-end test of the real binary, and a smoke test that speaks JSON-RPC to `ak mcp-captain` over stdio and checks that it starts one supervisor and only one.
