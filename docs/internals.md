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
verifying ──follow──> following       (a pr lane whose PR the kernel follows)
following ──follow_up──> queued       (a fix round: review comments, red CI or a conflict, or a steer)
following ──follow_stop──> parked     (rounds used up, or someone else pushed; resume or follow picks it up)
following ──pr_merged──> done ──cleanup──> closed   (the kernel runs the cleanup)
following ──pr_closed | unfollow──> done
done ──follow──> following            (ak follow on a lane delivered before, or with following off)
```

plus pause, cancel, retry, cleanup and discard. In `verifying` the kernel checks the worktree is clean and has commits, runs the checks and any review, then delivers. A worker that dies is relaunched, an idle one is nudged and then parked, and one that can't log in fails the lane with that reason. A lane resumed after its worker reported `blocked` tells the next worker so, with the reason it gave.

## Events and the supervisor

Only the supervisor changes state. Everything else (your commands, worker reports, Claude Code hooks) inserts an event with a dedup key. Worker reports and hooks reach the supervisor over a socket in the run dir, and it inserts their events ([the broker](sandbox.md#the-akdb-broker)). The supervisor holds an `flock` leader lock. Each tick (every 2 seconds by default) it fires due timers, drains events, polls live runs, reads delivered PRs in repos that turn that on and every PR the kernel follows, and launches queued lanes up to `-max-live` (default `AK_MAX_LIVE`, else 20). A lane's worktree is made off the tick, since fetching and checking out a big repo can take most of a minute. The lane holds its slot while that runs and launches on a later tick, so 20 lanes on one repo don't stall event handling. The kernel runs one fetch at a time in each repo, linked checkouts included, because parallel fetches that update the same `origin/<base>` fail once origin has moved. Making a worktree stops at `ak supervise -prep-timeout` (default 10m), so a hung fetch can't hold up the repo's other lanes. The lane then fails with a reason that says so, and a retry makes the worktree again.

An event is acked in the same transaction as the state change it causes. A failing one backs off and goes dead after 5 attempts, and redrive puts it back. A dead event shows on its lane with the redrive command. If the lane can't move until it's redriven (a dead delivery, say), it stops counting as busy. Pushes and PRs are effect rows that look for an existing branch head or PR first, so a retried delivery never opens a second PR for the same commit. A merged PR counts only if its head is the commit being delivered, so commits after a merge get a new PR. PRs from forks are ignored, since `gh pr list --head` matches a fork's branch of the same name. If a worker rewrites a commit the kernel already pushed (an amend or a rebase), the kernel force-pushes the lane's `ak/<id>` branch with a lease on its own earlier push. A head on origin that the kernel didn't push (someone else's commit on the branch, say) is never overwritten, and the delivery goes dead until you fix the branch and redrive it. A lane records origin's fetch and push URLs at submit, and the `no-mistakes` remote's push URL on a no-mistakes lane, and pushes to those, since a worker can change a remote in the config its worktree shares. An origin change is accepted only when both origins are on github.com and `gh api repos/OWNER/REPO --jq .id` verifies each changed fetch or push URL as the same repository, using the repo's configured gh account. GitHub redirects old names after a rename. The kernel saves the lane's new URLs and a history line naming the old and new origins. A different id, failed lookup, non-GitHub origin or changed `no-mistakes` remote keeps the refusal: launch fails until you restore the remote and retry, delivery goes dead until you restore it and redrive, and cleanup refuses until you restore it and clean up again, or discard the lane.

The forge check has a 30-second deadline, or the delivery timeout if shorter. Results are cached for 30 seconds per lane and URL pair, with the account and handoff URL included, so repeated checks don't call a stalled forge on every tick.

Learning a verified rename also moves the repo's confirmed, unreviewed and archived notes to the new origin key in the same transaction as the lane update. Re-registering a checkout with `ak repo add -path DIR -account NEW` makes the same forge check and moves notes with the registry update. Only the old key and the literal new key merge. If the new key was an alias, its target's notes stay where they were. Duplicates prefer active notes over unreviewed notes, then archived notes. Within a status, the newest creation, reinforcement or archive timestamp wins, then highest id on a tie. The merged note keeps the higher reinforcement count and latest reinforcement time. Its correction and replacement references can't point at itself.

Repo and PR aliases record the GitHub repo id. Registering or submitting a repo at an aliased name checks that id and removes aliases for a different repo that has taken the name. Both CLI and MCP submissions use their configured gh binary for that check. A 404 or 410 during submission leaves aliases unchanged and doesn't block the lane. Older lanes keep bindings to their own notes and PRs, even after those name aliases expire. Deduplicated note ids still resolve for older briefs. Re-registration resolves the new name first and leaves registration unchanged on any error there, including 404. Only after the new name resolves can an old-name 404 or 410 allow registration to change without moving notes. Transport or authentication errors leave registration unchanged for a retry. Other origin changes never move notes.

An existing PR can return a renamed URL too. Delivery, PR polling and cleanup rewrite that URL only when its PR number is unchanged and the configured account verifies both GitHub repo ids. The lane URL, forge poll record, PR/reply effects, aliases and rename history change together. Only stale snapshots of an already-rewritten lane use its PR aliases. A new lane or PR at a reused name keeps its own URL. Following, attention and merge-ready verdicts stay attached to the same PR across a restart. Delivery and cleanup refuse a different repo, different PR number or failed identity lookup. A successful PR read still counts if the rename can't be verified, including on GitHub Enterprise. The kernel keeps the recorded URL and logs why it didn't rewrite it, once per lane and URL pair until the supervisor restarts.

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

## Following a PR

A `pr` lane whose PR the kernel opened goes to `following`, not `done`, unless following is off for the lane (`submit_task` `follow: off`, `ak submit -follow off`) or, when the lane doesn't say, for its repo (`repo_checks` `follow: off`, `ak checks -follow off`). It doesn't count against `-max-live`. `push`, `local`, `no-mistakes` and report lanes end in `done` as before. The kernel never merges and the worker never pushes.

The forge poller reads a followed PR every 3 minutes (`ak supervise -follow-every`), with the same `gh api` calls, the same limit of 2 reads at once, the same backoff after a failed read and the same pause on a rate limit as [reading the PR](checks-and-review.md#reading-the-pr-after-delivery). It also reads the PR's conversation comments, and, for a new failed workflow run, the end of its failed jobs' log (`gh run view --log-failed`, at most 3 runs and 3000 bytes each). A followed lane gets no judge verdicts or `merge_ready` items. Each read can start a fix round with:

- reviews that request changes or say something, and conversation comments, from anyone, the PR's author included. The kernel's own replies are skipped: comments with its reply marker posted by the login gh posts as (`gh api user`, read once per supervisor run and host). The marker in anyone else's comment doesn't make it the kernel's;
- checks that fail on the head the kernel delivered. A failure on any other head is ignored;
- a conflict with the base on the delivered head.

A round takes at most 30 comments, reviews' inline comments and conversation comments together, oldest reviews first; the rest wait for the next round, which starts as soon as this one is pushed, and only what a round handed over counts as handled. Reads keep every comment for this, though what's saved for `ak status` keeps 30 per review and the newest 30 conversation comments. The round sets the lane's `follow_round` and brief and moves it to `queued`. Its next launch resumes the same worker conversation when the harness can, like a relaunch, with a "Follow-up on" section in the prompt quoting the comments, check names and logs as data. The worker may change code in the worktree for the PR and nothing else, asks with `needs_decision` when it can't settle something alone, and reports either `complete` with a commit or `complete` with `no_change` and a reason. A fix goes through the checks and any review, then the kernel pushes it, force-with-lease on its own earlier push after a rebase. A `no_change` is accepted only while the worktree is clean and at the delivered head. Either way the lane goes back to `following`. For a review round the worker's summary is posted on the PR as a comment marked as an automated agent's reply. Anyone's comment can start a round, so before posting, the kernel redacts what looks like a secret in the summary: GitHub and other common token formats, bearer tokens, the values of settings named like `AK_TOKEN` or `*_SECRET`, private key blocks, long random-looking strings, and the values of the supervisor's own environment variables whose names hold `TOKEN`, `SECRET`, `KEY` or `PASSWORD`. That's best-effort, not a guarantee. The kernel resolves no threads.

A repo allows 5 rounds per PR by default (`repo_checks` `follow_rounds`, `ak checks -follow-rounds`). When a read would start one more, the lane parks with reason `follow` and an attention item. So does a PR head the kernel didn't push, seen on two reads in a row. A parked lane is still read for a merge or close but nothing else: every 5 minutes, like a delivered PR, rather than every 3, and without fetching failed runs' logs. `resume_lane`, `follow_lane` or `steer_lane` starts it following again with a fresh count, and the round acts on what waited.

When the PR merges, the lane goes to `done`, an attention item says so, and a `kernel.cleanup` event runs the captain's cleanup with its usual guards. If a guard refuses, the lane stays `done` with the reason and a `cleanup_refused` item. A PR closed without merging leaves the lane `done` with its worktree and a `pr_closed` item. A round never opens a new PR: before it pushes, the kernel reads the PR the lane follows, and if it merged or closed while the round ran, the round ends the same way without pushing, its commits left in the worktree. The same holds for any lane that has a PR, so a lane parked on its PR, cancelled and retried delivers to that PR or not at all. If the PR goes away between that read and the push, delivery finds no PR for the branch and fails instead of opening one, and its retry reads the close. `follow_lane` (`ak follow LANE`) starts following a lane already `done` with a PR, treating what the PR already shows as seen, and `-off` stops. That includes a lane whose PR was closed, for when it's reopened: the next read follows it on if it's open, or ends following again if it's still closed. A merged PR can't be followed again.

Idempotency: each read is saved in the same transaction as what it causes, the lane's move and its `follow_seen` (the review and comment ids, the failing check keys per head, the heads that conflicted). A supervisor killed before that transaction reads the PR again; one killed after it has the round recorded and launches it once. A reply is an effect row: the next read posts it unless the PR already has a comment from the kernel's login with its lane-and-round marker (read from the whole comment, and from a merged or closed PR's comments too) (rounds numbered over the lane's life, so a fresh round count never reuses one), then marks it done, so a crash after posting doesn't post twice. The cleanup is an event with a dedup key per lane and PR.

## Steering a worker

`steer_lane` and `ak steer` store the message as a row and leave the run alone. The kernel never pastes the message into the worker's terminal. It types one line telling the worker to call `read_messages`, which returns the text and marks it read. A worker that hasn't read it is told again 2 minutes later, 3 times in all. After that the message shows as unread in `ak status` and `needs_attention`, and pausing and resuming the lane hands it over in the prompt.

A lane that isn't running gets its unread messages in the next run's prompt. Done and closed lanes refuse new messages. A message to a `following` lane, or one parked on its PR, starts a fix round with it, which doesn't count against the round limit.

## The board

Workers run on the kernel's private tmux server (`tmux -L ak-<hash of AK_HOME>`), so the kernel never touches your own tmux sessions, and `ak show` gives the command to attach to one worker. The board is an opt-in view of all of them at once. With it on (`ak board on`, or `set_board` from chat), the supervisor keeps a session named `ak` on your own tmux server with one window per live worker, review lanes included, named `<lane>-<short title>`. Each window runs a read-only nested attach, `env -u TMUX tmux -L <private socket> attach -r -t '=<session>'`, so a stray key can't type into a worker. To take a worker over, use the attach command from `ak show`.

The tick works out which windows the board should show, from the runs that are live on tmux. When that changes, and once a minute anyway, it hands the list to a goroutine that makes the tmux calls, so the board never holds up a lane. That goroutine adds missing windows, then removes the ones whose run ended or was replaced by a relaunch. A new supervisor does the same on its first tick, which reconciles a board the last one left. Each tmux call has a 5 second limit, and a supervisor that stops cancels the one in flight. A failure is logged with its reason (`ak board` shows the latest) and retried a minute later.

This crosses into your tmux server, which the private server avoided, so the board is careful there:

- It touches only the `ak` session, and only one it made. It marks that session with the user option `@ak-board`, and the attach pane in each window it makes through the pane's start command, which carries `AK_BOARD=<private socket name>/<random id>/<lane>/<session>`. tmux fixes a pane's start command when it makes the pane, before any hook of yours runs, so a pane a creation hook adds is never mistaken for the board's. The board acts on those marks, not names. A session named `ak` without the mark is yours and the board leaves it alone. Windows you add to the board's session stay, and so do panes you split off a board window or a hook adds: the board removes only its own attach pane, and tmux closes the window once no pane is left. Kernels with different `AK_HOME`s share the session, and each removes only its own panes.
- It checks its marks in the same tmux command that acts on them: a window is added only if the `ak` session still carries `@ak-board`, and a pane is killed only if it still has the start command the board listed (both with `if-shell -F`). So a session named `ak` that replaced the board's gets nothing, and a reused pane id, as after your server restarts, kills nothing.
- It never starts your tmux server: every call passes `tmux -N`. If none is running it waits, and the board fills in within a minute of one starting. A server it started would carry the supervisor's environment, which may be a chat front end's, and keep running when the kernel is done with it.
- While a window shows a worker, the worker's screen takes that window's size, as it does for any attach.
- Off, the default, it makes no tmux calls at all. Switching it off removes its windows if a supervisor is running. If that fails, the supervisor retries, waiting from 2 seconds and doubling up to 5 minutes, until it succeeds, and `ak board` shows the latest failure meanwhile. Switching it off records the removal as owed, so if no supervisor is running then, or it stops first, the next one removes the windows. With the hc backend the tmux board does nothing, and `ak board` says why. The Herdr board below shows hc runs.

`AK_BOARD_SOCKET` points the board at another tmux server (`tmux -L <name>`). Tests use it so they never touch yours.

### On Herdr

If you live in the Herdr app, put the board there instead: `ak board on -target herdr`, `set_board` with target `herdr` from chat, or `AK_BOARD_TARGET=herdr` so a plain `ak board on` picks it. The board then shows on one target only, and moving it to the other removes what it showed on the first. The store keeps the Herdr board as a setting of its own (`board=herdr`, where the tmux board is `board=on`), so a supervisor from before the Herdr board reads it as off and never shows it in tmux. `ak board` then says the supervisor is an older build. The supervisor keeps one viewer terminal per live worker, review lanes included, in your own hc core: the `default` session plain `hc` reaches from your shell, whose socket is `~/.local/state/herdr-core/default/default.sock` (under `$XDG_RUNTIME_DIR` when that is set). It never puts viewers in the kernel's private core, and makes no hc call if `AK_BOARD_HC_SOCKET` points there, by its path or through an alias such as a symlink.

Each viewer is started with `hc run --bg --no-parent --outlive-parent --rm --no-notify --name ak-<lane> --cwd ~` and runs a read-only attach of the worker. For a run on tmux that is `env -u TMUX tmux -S <private socket path> attach -r -t '=<session>'`. For a run on hc it is `hc attach --observe --history 10000 <session>` with `HC_SESSION` and `HC_SOCKET` pinned to the kernel's core and your terminal's hc routing variables dropped. hc runs a viewer in your core's environment, not the supervisor's, so the viewer gets each socket's path as the supervisor finds it. A name would be looked up through your core's `TMUX_TMPDIR` or `XDG_RUNTIME_DIR`, which may differ. The viewer carries these labels:

- `herdr.space=agent-kernel` and `herdr.tab=<lane>-<short title>`, so Herdr shows every worker as a tab in one space, the way firstmate labels its workers.
- `ak.home=<hash of AK_HOME>` and `ak.view=<lane>`, which mark it as this kernel's viewer, and `ak.run=<session>`, the run it shows.

Only viewers of runs on hc scroll back. `--history` writes the run's past output (main screen only) into the Herdr tab's own scrollback when the viewer starts, 10000 lines unless `AK_BOARD_HISTORY` says otherwise, and from then on the tab keeps what the run prints. A read-only `tmux attach -r` client can't enter copy mode, so a viewer of a run on tmux shows only the current screen, and so do the tmux board's windows. For workers you can scroll through in Herdr, run the supervisor with `AK_SESSION_BACKEND=hc` and use the Herdr board. `ak board` says the same.

It reconciles like the tmux board, off the tick in its own goroutine. On a change, and once a minute anyway, it lists the terminals labelled `ak.home=<hash>` in space `agent-kernel` and reads each one's labels with `hc get`, since `hc ls` prints none. It removes the viewers whose run ended or was replaced by a relaunch, then adds the missing ones. Removing first frees the name `ak-<lane>` for the relaunched run's viewer. `hc run --bg` returns once a viewer starts, so a second after adding viewers the board lists them again. A viewer whose attach ended at once, say because `tmux` isn't on your core's `PATH`, isn't counted as shown, and `ak board` names its lane. A new supervisor does the same on its first tick, so it reconciles what the last one left. Each hc call has a 5 second limit. A failure is logged with its reason (`ak board` shows the target and the latest status) and retried a minute later, and a removal owed after switching off is retried with the same backoff as the tmux board's.

It is careful in your core the same way:

- It never kills or touches a terminal without its own labels. A terminal is a viewer only if `hc get` shows it live with `ak.home` set to this kernel home and an `ak.view` label, and the labels are read again right before the kill. Your own terminals, and viewers of kernels with other `AK_HOME`s, stay. A terminal of yours named `ak-<lane>` keeps that name, and `ak board` says it is in the way.
- It doesn't start your hc core. hc starts a core on first contact, so the board checks the core's socket answers before every hc call. If nothing is there, or nothing listens, the board waits and fills in within a minute of the core starting. hc has no way to refuse to start a core, so if you stop your core in the instant between that check and the call, the call starts it again. Any other error reaching the socket, such as a timeout, is a failure: removing viewers after switching off stays owed and is retried.
- A viewer never starts the kernel's core either. A viewer of a run on hc is added only while the kernel's core answers, since its `hc attach` would start one.
- A viewer ends with its attach, as when the worker's session goes, and `--rm` removes it then.

`AK_BOARD_HC_SOCKET` points the Herdr board at another core's socket. `ak board` shows the core and scrollback the supervisor uses. The tests use a fake `hc` (`internal/hcfake`) so they never touch yours.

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
| `internal/session` | tmux and hc backends, each private to `AK_HOME`, and the board on your tmux server or your hc core |
| `internal/worker` | worker protocol, as a CLI and an MCP server |
| `internal/devlane` | worktrees, the task brief, check detection and running, delivery, landed check, `gh` |
| `internal/memory` | notes kept between tasks: scopes, tiers, budgets, aging and the brief's Memory section |
| `internal/captain` | captain MCP server, setup checks and supervisor autostart |
| `cmd/ak` | the CLI |
| `plugins/agent-kernel` | the Claude Code and Copilot CLI plugin: launcher and skills |
