# agent-kernel

Hand a coding task to a background Claude Code worker from the chat you already use, and get a PR back.

You tell Claude Code or Copilot CLI what you want done and in which repo. agent-kernel gives the task its own git worktree and branch, starts a Claude Code worker there in a private tmux session and watches it. When the worker says it's done, the kernel runs the repo's tests and lint, then pushes the branch and opens a PR. It never merges. You can keep asking how things are going, answer a worker's questions, change its task or throw the work away, all in plain words. It also keeps notes between tasks. What a worker learns about a repo reaches later workers on that repo, and a preference you state once reaches all of them.

It's a v0 prototype: one static Go binary, `ak`, with all state in one SQLite database.

## Why

Running a few Claude Code sessions in parallel by hand gets messy. You juggle worktrees and terminals, check which one is waiting on you, and find out an hour later that one died at a login prompt.

agent-kernel does that bookkeeping. Each task is a lane with a small state machine, and the kernel decides whether a worker is alive, stuck, waiting on you or finished from Claude Code hooks and process checks. There's no LLM in the kernel itself. The agent sits behind an adapter so other agent CLIs can plug in later, but v0 ships only the Claude Code one.

## Quickstart

You need `git`, `tmux` and Claude Code on the machine, plus a logged-in `gh` if you want PRs. You also need Go 1.26 or newer, because the plugin builds `ak` from source the first time it runs and again whenever the plugin's source changes.

Workers run Claude Code 2.1.332, the only version the kernel is verified against. Claude Code updates itself, so yours is likely newer. In that case add `export AK_ALLOW_UNVERIFIED=1` to the shell profile that starts your assistant, or `check_setup` fails and submits are refused. The setup skill walks you through it.

Install the plugin in whichever assistant you use:

```sh
# Claude Code
claude plugin marketplace add venkata91/agent-kernel
claude plugin install agent-kernel@agent-kernel

# Copilot CLI
copilot plugin marketplace add venkata91/agent-kernel
copilot plugin install agent-kernel@agent-kernel
```

From a clone, `claude --plugin-dir plugins/agent-kernel` or `copilot --plugin-dir plugins/agent-kernel` loads the same plugin without installing it.

Then start a session and ask for something:

> Start a task on ~/src/app to fix the flaky retry test.

You don't run any `ak` commands. The plugin's MCP server is a launcher script that finds an `ak` binary or builds one, and while it builds, the assistant sees a single `check_setup` tool that says what's going on. The first build downloads Go modules and can take a minute or two. When it finishes, the launcher hands the session over to the real server and tells the client its tool list changed, so the full tool set shows up mid-session in both Claude Code and Copilot CLI. (With bash older than 4, like macOS's `/bin/bash`, the hand-over waits for the assistant's next call to `check_setup`.)

`check_setup` says what's missing, with a fix for each problem. Until `ak` is built that's whatever stops the build (no Go, no source to build from, a failed build, an `AK_HOME` it can't write to, or an `AK_BIN` that isn't an executable). After that it checks git, tmux, Claude Code and its version, whether a worker would be logged in, and `gh` for PR lanes. The plugin's setup skill has the assistant fix what it can, and it asks you before it installs anything, clones a repo, stops a process or spends a model call on a live login check. No tool starts the supervisor while a check it needs is failing, and a submit in that state is refused with nothing queued. A `gh` that isn't logged in is only a warning, since `gh`'s own check can fail while PRs still work.

The first submit starts a supervisor in the background, and so does any other tool that lists or changes lanes (`show_lane`, `recent_events` and `check_setup` don't). It logs to `~/.agent-kernel/supervise.log`, keeps running after the assistant exits, and every chat session on the machine shares it.

## What a session looks like

This is trimmed from a real Copilot CLI 1.0.118 session on 2026-11-28, against a scratch repo with `demo/fake-gh` standing in for GitHub. It used a fresh `AK_HOME`, so the plugin had no `ak` yet and built one.

> **You:** Using agent-kernel, start a background task on /tmp/aksmoke.gPwW/repo: add a file FAREWELL.txt containing the line bye. Then wait until the work is ready and tell me the result.
>
> **Copilot:** Only the agent-kernel setup check tool is available, so I'm loading the setup skill first.
>
> **Copilot:** Setup is all green and the full tool set appeared. Loading the agent-kernel skill to submit the task.
>
> **Copilot:** Lane `lb68830` queued. Waiting for it to finish.
>
> **Copilot:** The background task is finished. Lane `lb68830` added `FAREWELL.txt` containing the line `bye` on branch `ak/lb68830`, and opened a PR for review: https://example.invalid/pull/2 ... agent-kernel never merges, so merging is up to you.
>
> **You:** I don't want that change after all. Throw that lane's work away, yes, I confirm.
>
> **Copilot:** I discarded lane `lb68830` and closed it. Its local worktree and local branch `ak/lb68830` are deleted. That doesn't reach anything already on the remote: the pushed branch `ak/lb68830` and the PR at https://example.invalid/pull/2 are probably still there ...

The same day a Claude Code 2.1.332 session (`claude -p --plugin-dir`) went through the same cold build, submitted a task, relayed the PR, cleaned up the lane, then ran a report lane and passed on its findings. On 2026-11-27, with the server added by hand, Claude Code relayed a worker's question about which license to name and passed the answer back, and Copilot CLI 1.0.116 submitted a task to the same supervisor and cleaned it up after its PR.

## What you can ask for

The plugin's skill maps what people usually say to a tool:

| You say | The assistant calls |
|---|---|
| "start a task on ~/src/app to ...", "have a worker fix X" | `submit_task`, a dev lane that ends in a PR |
| "find out why X", "review this", any question with no change wanted | `submit_task` with `kind: report`, which ends with findings and no commit |
| "no PR, just push it", "keep it local" | `submit_task` with `delivery: push` or `local` |
| "make sure tests pass before you open the PR" | `submit_task` as usual, since checks run whenever the kernel finds some. It says which ones, and `checks` names them when it finds none |
| "skip checks for this one" | `submit_task` with `skip_checks`, or `set_lane_checks` once it's submitted |
| "also review it" | `submit_task` or `set_lane_checks` with `review: on` |
| "always run `make ci` in this repo", "review everything in this repo" | `repo_checks` |
| "ship it through no-mistakes" | `submit_task` with `delivery: no-mistakes` |
| "how are my tasks going?", "anything need me?" | `needs_attention` |
| "tell me when it's done" | `wait_attention`, again after each result |
| "catch me up", "what did I miss?" | `catch_up` |
| "I'm going afk", "quiet mode", "I'm back" | `set_mode` with `away`, `quiet` or `present` |
| an answer to a worker's question | `answer_question` |
| "also add tests", "use v2 instead" | `steer_lane`, which reaches a running worker without stopping it |
| "pause that", "carry on" | `pause_lane`, `resume_lane` |
| "stop it", "try it again" | `cancel_lane`, `retry_lane` |
| "the PR merged, clean it up" | `cleanup_lane` |
| "throw it away" | `discard_lane`, after confirming with you |
| "is agent-kernel set up?" | `check_setup` |
| "remember that the tests need Docker", "forget that" | `add_memory`, `forget_memory` (see [Memory](#memory)) |
| "what do you know about ~/src/app?" | `list_memory` |

- `wait_attention` blocks until a worker asks something, a lane blocks, goes stale, goes silent or fails, a message goes unread, an event goes dead, or work is ready. The first call returns every open item the supervisor has recorded, and later calls only items this chat session hasn't been shown. `needs_attention` lists everything open, a paused lane included. `wait_attention` gives up after `timeout_seconds` (default 600, at most 1800).
- `list_lanes`, `show_lane` and `recent_events` only read lane state (`list_lanes`, like `needs_attention`, does start a supervisor if none is running). `show_lane` prints the `tmux attach` command if you want to watch a worker live.
- `redrive_event` retries an event that failed 5 times, once you've fixed the cause (say `gh` can open PRs again). `needs_attention` lists those with their ids.
- `cleanup_lane` and `discard_lane` are marked destructive in their MCP annotations.
- A result that describes an open lane ends with a `next:` line saying what can be done about it now.

### Catching up, away mode and quiet mode

`catch_up` tells you what happened since your last catch-up. It lists the work that landed (PRs, pushed and local branches, reports, delivered lanes cleaned up), the lanes that failed, were cancelled or discarded, blocked, went stale or were paused, and every open worker question with its options and the worker's recommendation. It also lists anything else that needs you, dead events included, what is running now and for how long, and the questions answered in that time. Each item that needs you ends with its next step, and a lane shows any notes its workers saved that wait on you. The assistant gives you a short brief and then takes the open questions one at a time.

The kernel keeps a last-seen mark for each user (the OS user name) in `ak.db`, and each catch-up moves it to now. Your first one looks back 24 hours. Name a time to look back to ("what happened since 9?"), and the assistant passes it as `since`: `3h`, `2d`, `09:00`, `2026-11-27 18:00` or RFC 3339. If that time is later than your last catch-up, the mark stays where it was, so the next plain catch-up still covers what came in between. While you're away, a catch-up covers the whole time away, and starts earlier if a plain catch-up would: at your last catch-up if that came before you left, or 24 hours back if you've never had one.

Away and quiet are modes stored in `ak.db`, so they survive a supervisor restart. Neither changes what a worker or the assistant may do.

- **Away** ("I'm going afk"). Worker questions keep their lanes parked until you answer, and the kernel answers nothing. If you say how to answer a particular question ("if it asks which license, say MIT"), the assistant records your words as they are, and it may answer a question with them only when they answer that exact question. The kernel never reads them. Lanes keep running and delivering, and the notify command still runs for questions, failures and finished work. Saying you're back ends away mode and gives you the catch-up for the whole time away.
- **Quiet** ("quiet mode"). You stay at the keyboard, and the assistant tells you only about worker questions, failures and finished work, not routine progress.

The kernel's part in both modes is small. It holds back one kind of item, `silent` (a busy worker with no hooks for a while). `needs_attention` and the catch-up still list it, but the notify command and `wait_attention` skip it, and ending the mode doesn't make the notify command send it late. Every other kind goes out as before. The rest of quiet mode is the assistant following the skill. There's no phone channel: away from the chat, only the notify command reaches you, and only if you set one. A supervisor from an older build doesn't know these modes and still sends `silent` items. `set_mode` says so when that's the one running, and restarting it fixes that.

Cleanup and discard are easy to mix up. `cleanup_lane` removes the worktree and branch once the work has landed, and for a PR lane that means pushed, not merged (the exact check is under [CLI](#cli)). `discard_lane` removes the worktree and the local branch whether anything landed or not. A pushed branch or open PR stays, and it's yours to close. `cleanup_lane` works only on done, failed and cancelled lanes, and `discard_lane` on those and on queued and parked ones. Cancel a running lane first.

## Memory

Workers start every task knowing nothing, so the kernel keeps notes for them. The second task on a repo shouldn't have to work out again how to run its tests. Notes live in `ak.db` under `AK_HOME` and never go into your repo. A repo's own `AGENTS.md` or `CLAUDE.md` stays its owner's.

There are two kinds:

- User notes apply to every repo. They hold your preferences and standing rules, like "write prose like ~/write-like-me.md".
- Repo notes apply to one repo: how to build and test it, gotchas, conventions, decisions you made, and how you want work on it submitted (say, "use local delivery here"). A repo is known by its origin URL minus the scheme, credentials, port and `.git`. So `git@github.com:o/r.git` and `https://github.com/o/r` are both `github.com/o/r`, and every clone and worktree of it shares the notes.

Every worker's brief has a Memory section with your notes and its repo's, each with an id. A worker that relied on a note and found it true passes the id as `memory_used` when it completes, and that counts as confirming the note. The section is capped at 16 KB, though the budgets below keep it far smaller. A review lane's worker is the exception: it judges the change against the task alone, so it gets no notes and can't save any.

The assistant follows your notes too. `ak mcp-captain` lists yours in its MCP instructions when it starts. Before the first submit on a repo in a conversation, the instructions and skills have the assistant read that repo's notes with `list_memory`, so a note like "use local delivery for ~/src/app" decides how it submits there.

### Where notes come from

You add them in chat ("remember that the tests need Docker running", "from now on keep work on ~/src/app local") or with `ak memory add`. Yours count at once.

Workers add them with `remember`, a call that doesn't end the run, when they learn something a later task would otherwise have to work out again. A worker's note goes into memory straight away, marked unreviewed, instead of waiting for your approval. You're usually away while workers run, and a note held for review would miss the very next task. The next worker on that repo sees it under a heading of its own, with the lane that wrote it, and is told to check it before relying on it and never to let it override the task. Unreviewed notes also have a budget of their own, so they can't push out notes you approved.

Wherever the lane is listed (`needs_attention`, `wait_attention`, `list_lanes`, `catch_up`, `ak attention` and `ak catchup`, where `-json` puts it in `unreviewed_memory`) the note shows under it until you decide, and `show_lane` and `ak show` list every note the lane's workers saved. The assistant asks you about it along with the lane's result. Confirm it and it becomes one of the repo's notes. Reject it and it's archived. One nobody confirms is archived after 14 days unless later workers keep using it. A worker can flag one of the repo's notes as wrong by passing that note's id as `corrects`, and confirming the correction archives the old note. It can't write user notes or pin anything, and `ak memory` refuses to change notes inside a worker's run. That guards against a worker's mistake, not a hostile one: a worker runs with your permissions and could write to `AK_HOME` directly. A note of yours that doesn't hold on some repo is for the worker to say in its own note, and for you to revise.

### How notes age

| tier | default for | archived after |
|---|---|---|
| pinned | user notes | never |
| aging | repo notes | 90 days without being confirmed or used, and flagged "check it still holds" in briefs and listings from day 30 |
| perishable | notes given an `until`, like "until PR 42 lands" | 7 days without being confirmed or used |

Confirming a note, saving its text again or a worker reporting it as used all reset its clock.

Each scope has a byte budget for note text: 3000 for your notes, 6000 per repo, and another 2000 for a repo's unreviewed notes. One note can be at most 1000 bytes, and its `until` 200. When a scope goes over, the kernel archives the notes confirmed or used least recently, never pinned ones. The change that went over lists them (for a worker's note, in the lane's audit trail), and `list_memory` with `archived` shows them later. If pinned notes alone fill it, the new note is refused until you merge or forget some.

Nothing is deleted. Forgotten, replaced and aged-out notes are archived with the reason. `list_memory` with `archived` shows the latest 30, with the scope each was in. Saving one's text again in that scope makes it a live note again, under a new id.

Saving text that matches a live note in the same scope confirms that note rather than adding a copy. Matching ignores case, spacing, quotes and trailing punctuation, nothing more. Two notes that say the same thing in other words are the model's job. The memory skill has the assistant spot them and merge them with `revise_memory` once you agree, because the kernel itself never calls a model.

The kernel refuses a note or `until` that looks like it holds a token or private key (GitHub, `sk-` style and AWS keys, Slack tokens, PEM private keys), since every later brief would carry it. It drops control characters other than newline and tab, because notes get printed in terminals, and keeps an `until` on one line.

Aging and the budgets are applied whenever a worker launches and whenever you change notes. A listing shows notes as they'd stand after that, without changing anything. None of it needs a supervisor.

### Tools and commands

| tool | command | what it does |
|---|---|---|
| `list_memory` | `ak memory list [-repo DIR\|KEY] [-archived]` | your notes and a line per repo, or one repo's notes in full |
| `add_memory` | `ak memory add [-repo DIR\|KEY] [-tier T] [-until TEXT] TEXT` | save a note about you, or with a repo, about that repo |
| `confirm_memory` | `ak memory confirm [-tier T] ID...` | keep a worker's note, or say a note still holds. `pinned` stops it aging |
| `forget_memory` | `ak memory forget [-reason TEXT] ID...` | archive notes |
| `revise_memory` | `ak memory revise [-tier T] [-until TEXT] ID[,ID...] TEXT` | replace notes with one, to correct one or merge several |

A repo is a checkout's path or a key that `list_memory` shows. A change reaches workers launched after it, not ones already running. `submit_task` says how many notes the new worker will get.

On 2026-11-28 we tried this with Claude Code 2.1.332 on a scratch repo whose `./test.sh` fails unless `./tools/gen-version.sh` has run. We told the assistant that we always want local delivery on that repo, and it saved a pinned repo note. In a new conversation we asked for a `-l` flag without naming a delivery mode. The assistant called `list_memory` first and submitted with `delivery: local`. The worker read `test.sh` and `tools/gen-version.sh` to find the missing step and saved it with `remember`. The assistant showed us the note with the lane's result and confirmed it when we said to keep it. Two tasks later, the worker adding a `-b` flag had the note in its brief. It ran `./tools/gen-version.sh && ./test.sh` without opening `gen-version.sh` and reported the note as used. It took 5 tool calls and 10 seconds from launch to `complete`, where the first worker took 8 calls and 18 seconds.

## How it works

```
 captain CLI/MCP ─┐                                  ┌─> lane table (pure, no I/O)
 worker MCP/CLI ──┼─> events (SQLite) ─> supervisor ─┼─> adapter (Claude Code) ─> session backend (tmux, hc)
 Claude hooks ────┘                                  ├─> devlane: worktree, deliver (push, PR), landed check
                                                     └─> lanes, runs, timers, effects, decisions, audit
```

Only the supervisor changes state. Everything else (your commands, worker reports, Claude Code hooks) inserts an event with a dedup key. The supervisor holds an `flock` leader lock. Each tick (every 2 seconds by default) it fires due timers, drains events, polls live runs and launches queued lanes up to `-max-live` (default 2).

An event is acked in the same transaction as the state change it causes. A failing one backs off and goes dead after 5 attempts, and redrive puts it back. A dead event shows on its lane with the redrive command. If the lane can't move until it's redriven (a dead delivery, say), it stops counting as busy. A dead event the lane doesn't wait on leaves it busy. Pushes and PRs are effect rows that look for an existing branch head or PR first, so a retried delivery never opens a second PR.

A lane moves through these states:

```
queued ──launch──> running ──complete──> verifying ──verify_pass | no_change──> done
running ──report──> done              (a report lane: its findings, no delivery)
running ──needs_decision | blocked | stale_park──> parked ──answer | resume──> queued
running ──run_lost──> queued          (at most 2 relaunches, then failed)
verifying ──verify_reject──> queued   (at most 2, then failed)
```

plus pause, cancel, retry, cleanup and discard. `internal/lane/lane.go` has the full table, including which actor may fire each event, and rejects anything not in it. In `verifying` the kernel checks the worktree is clean and has commits, runs the repo's checks and, if the lane asked for one, a review (both below), then delivers it the way the lane asked.

A report lane ends straight in `done` with the worker's findings stored in the database, and nothing is pushed. A dev lane can end with nothing to deliver too. A worker that finds the task already done calls `complete` with `no_change` and says why, and the kernel confirms the branch really has no changes or commits before it accepts that.

### Checks before delivery

A dev lane's work has to pass the repo's checks before the kernel pushes it. When the worker reports `complete`, the kernel runs each check command in the lane's worktree with `/bin/sh` and stops at the first failure. The commands come from the first of these that's set:

1. The lane's own, from `submit_task` (`checks`, or `skip_checks` for none) or `set_lane_checks`.
2. The repo's, saved with `repo_checks` or `ak checks`. They live in `$AK_HOME/repos.json`, keyed by the repo's path, so a worker's commits can't change them. A worker runs as you, though, so it could still edit that file.
3. What the kernel finds at the top of the worktree. A Makefile with `test` or `lint` targets gives `make test` and `make lint`, and nothing else is looked at. Without one, a `go.mod` gives `go vet ./...` and `go test ./...`, `package.json` gives its `test` and `lint` scripts (run with npm, pnpm, yarn or bun, going by the lockfile), and ruff config gives `ruff check .`. Pytest config gives `uv run pytest -q` next to a `uv.lock`, `poetry run pytest -q` next to a `poetry.lock`, and plain `pytest -q` otherwise. A stack whose tool isn't on the supervisor's PATH is skipped with a note saying so.

So a new user gets checks wherever the kernel finds some, and none where it doesn't. `submit_task` says which checks the lane will run, as found in the repo checkout with the caller's PATH (the supervisor looks again in the worktree when the lane verifies), so if you asked for passing tests and it found nothing, the assistant asks you for the command.

All the checks of one verification get 15 minutes together. Change that per repo, up to a day, with `timeout_minutes` on `repo_checks` or `ak checks -timeout`. Each command runs in a process group of its own. When it ends, anything it left running in that group is killed, and at the limit the whole group is. A supervisor that starts after a crash kills any checks the old one left running, then runs them again on the commit the worker reported. Commands run with `CI=true` and `NO_COLOR=1`, and their output goes to `checks.log` in the run dir, whose path `ak show` and `show_lane` print. Afterwards the kernel resets the worktree to the commit it checked, so build output the repo doesn't ignore never reaches the delivery. Checks run off the supervisor's tick, so a slow test suite doesn't hold up other lanes. A commit that passed isn't checked again with the same commands, but it is if the commands changed.

The checks run the worker's tree. A detected `make test` is the worker's Makefile, and so is a saved one. That gives the worker no new power (it already runs anything it likes as you), but a worker could weaken the check it's meant to pass, which a review is more likely to catch.

### Review by a fresh worker

Review is off unless you ask for it, per lane or for every lane of a repo, because each round costs a second Claude Code session and a worker slot. With it on, once the checks pass the kernel starts a review lane `<lane>-r<round>`: a new session in a new worktree at the commit under review. Its prompt has the task and the git commands that show the change, and nothing from the first worker's session or its report. It can run the tests or read anything in the repo, and it answers with `approve` or `request_changes`, which replace `complete` and `needs_decision` for a reviewer. The kernel then closes the review lane and removes its worktree and branch.

Review lanes launch ahead of queued lanes, since a finished lane is waiting on them, but they count against `-max-live`. They show in `ak status` and stay out of `needs_attention` and the catch-up. Commands to a review lane are refused. To stop one, turn the review off on the lane it reviews, or cancel that lane.

### When verification fails

A failed check or a request for changes sends the lane back to its worker (`verify_reject`) with the evidence: the failed command, its exit code and up to the last 60 lines of its output, or the reviewer's findings. The worker fixes it and reports `complete` again, and its new commit is checked and reviewed from scratch. After 2 returns the next failure fails the lane. Its reason (the failed command and the log path, or what the reviewer asked for) shows in `ak status`, `needs_attention` and the notify command, and `ak show` and `show_lane` print the full feedback.

Two failures aren't the worker's to fix, so they fail the lane at once without counting as a return. One is checks that couldn't run: the setup failed, or a command exited 127 and the program it starts with isn't on the supervisor's PATH (a mistyped saved command, or a tool that isn't installed). A script in the repo that's missing or can't execute is the worker's to fix, like any other failure. The other is a review that ended without a verdict: the reviewer stopped without approving or asking for changes (it called `blocked` or `fail`, or sat idle until it was parked), or its run couldn't launch or was lost too many times. Fix the cause and retry the lane.

`set_lane_checks` (`ak lane-checks`) changes a lane's checks or review until the lane is done. Checks running at that moment stop and start again with the new setting, and turning review off stops a running review.

### Handing off to no-mistakes

`delivery: no-mistakes` (`ak submit -deliver no-mistakes`) is for a repo already set up with `no-mistakes init`. The kernel's checks and review run as usual. Then, instead of pushing to origin, the kernel pushes the lane's branch to the repo's `no-mistakes` remote, the gate that `init` adds, and the lane is done. The no-mistakes pipeline takes it from there: it reviews and tests the branch, pushes it and opens the PR, stopping wherever it asks for your approval.

The kernel never runs the `no-mistakes` command and doesn't follow the pipeline. `no-mistakes axi status` in the lane's worktree shows how it's going. A submit is refused unless `no-mistakes` is on PATH and the repo has that remote. `cleanup_lane` passes once the branch is on origin, so after the pipeline pushes it. If the pipeline changed the branch, run `no-mistakes sync` in the worktree first.

### Workers

Workers talk back through five calls: `progress`, `needs_decision`, `blocked`, `complete` and `fail`. They're served over MCP (`ak mcp`) and as `ak worker <call>`. A sixth, `read_messages`, fetches messages from you, and a seventh, `remember`, saves a note for later tasks on the repo (see [Memory](#memory)). Each run gets a fresh token in `AK_TOKEN`, and a call from an ended or replaced run is refused (the CLI exits 3). Of the five, every call except `progress` ends the run and keeps the worktree. `read_messages` and `remember` don't end it either.

### Liveness

The kernel reads Claude Code hooks and checks the worker process by pid plus start time:

- A worker process that dies is noticed within a poll interval (2s by default). The kernel relaunches it after 30 seconds, then 60, resuming the same Claude Code conversation if the dead run had taken a prompt. After 2 relaunches the lane fails.
- No hook within 120 seconds of launch: the kernel saves the screen to `grace-capture.txt` in the run dir. If it shows a login prompt the lane fails with that reason. Otherwise the run counts as lost.
- A `StopFailure` hook saying the worker can't authenticate fails the lane.
- Idle 60 seconds after a `Stop` with no report: the kernel nudges it, up to twice, then parks the lane as stale. Before each nudge it reads the bottom of the screen, and a login error there fails the lane instead. A worker expecting a long silent stretch can call `progress` with `wait_minutes` (120 at most).
- Busy 30 minutes with no hook shows as `busy-stale` in `ak status` and becomes a `silent` attention item. The kernel doesn't stop the worker.

Whenever the kernel ends a session the worker didn't report on (a stale park, a failed login, pause, cancel), it first saves the screen to `exit-capture.txt`. `ak show` and `show_lane` print the last 15 lines of the newest saved screen, with its path.

On start, the supervisor reconciles with the session backend. It adopts live runs, stops orphans and turns dead runs into exit events.

### Steering a worker

`steer_lane` and `ak steer` store the message as a row and leave the run alone. The kernel never pastes the message into the worker's terminal. It types one line telling the worker to call `read_messages`, and the worker gets the text from that call, which also marks it read. A worker that hasn't read it is told again 2 minutes later, 3 times in all. After that the message shows as unread in `ak status` and `needs_attention`, and pausing and resuming the lane hands it over in the prompt.

A lane that isn't running (queued, parked, paused, failed, cancelled) gets its unread messages in the next run's prompt. `ak show` and `show_lane` list every message with how it was delivered and whether it was read. Done and closed lanes refuse new messages, since no worker will run there again.

On 2026-11-28 a real Claude Code 2.1.332 worker on tmux was steered six seconds into a `sleep 45` it had been told to run. It read the message four seconds later and added the file the message asked for before it committed.

### Code map

| package | what it does |
| --- | --- |
| `internal/store` | SQLite schema and queries |
| `internal/lane` | the transition table |
| `internal/lock` | leader lock |
| `internal/supervisor` | event handling, launches, liveness, reconcile, checks and review, captain commands |
| `internal/adapter/claude` | launch script, hook mapping, workspace trust, version check |
| `internal/session` | tmux and hc backends, each private to `AK_HOME` |
| `internal/worker` | worker protocol, as a CLI and an MCP server |
| `internal/devlane` | worktrees, the task brief, check detection and running, delivery, landed check, `gh` |
| `internal/memory` | notes kept between tasks: scopes, tiers, budgets, aging and the brief's Memory section |
| `internal/captain` | captain MCP server, setup checks and supervisor autostart |
| `cmd/ak` | the CLI |
| `plugins/agent-kernel` | the Claude Code and Copilot CLI plugin: launcher and skills |

## The plugin and the MCP server

The tools come from `ak mcp-captain`, an MCP server on stdio. It acts as whoever runs it, so it needs no token.

The plugin's launcher (`plugins/agent-kernel/scripts/ak-mcp`) builds `ak` from `AK_SRC`, the checkout the plugin sits in, or the marketplace clone that Claude Code or Copilot CLI keeps. It looks for `ak` in this order: `AK_BIN`, the build it keeps in `$AK_HOME/bin`, `ak` on PATH, then a new build. An `ak` on PATH serves only until the plugin has built its own, and if the launcher finds the source but no Go, `check_setup` warns. When the source changes, the launcher builds a new `ak` in the background, and the next session runs it. A supervisor that's already running keeps the build it started with, for its workers and hooks too, until you restart it. The launcher keeps the five newest builds, so a supervisor that outlives more rebuilds than that loses its binary. If a rebuild fails, or the source changed and there's no Go to rebuild it, `check_setup` warns and names the fix.

The plugin also brings five skills. `agent-kernel` tells the model how to drive lanes. `agent-kernel-catch-up` has it brief you and walk you through open questions one at a time. `agent-kernel-away` maps "I'm going afk", "quiet mode" and "I'm back" to `set_mode`. `agent-kernel-memory` covers saving, reviewing and tidying notes, and whether a rule is yours or a repo's. `agent-kernel-setup` has it run `check_setup`, explain each failure in a sentence and fix what it can. Some steps need your yes first: installing Go, cloning the source, stopping a running supervisor, or a live login check (`check_setup` with `live: true`, which costs one small model call).

Without the plugin, build `ak` and register the server yourself:

```sh
CGO_ENABLED=0 go build -o ~/.local/bin/ak ./cmd/ak
claude mcp add -s user agent-kernel -- ak mcp-captain
copilot mcp add agent-kernel -- ak mcp-captain
```

To use another home, add `-e AK_HOME=...` to `claude mcp add` or `--env AK_HOME=...` to `copilot mcp add`.

The supervisor that `ak mcp-captain` starts runs outside the assistant's process tree, because Copilot CLI kills an MCP server's child processes when it exits. On 2026-11-28 a supervisor started from `copilot -p` 1.0.118 was still running after Copilot exited. Pass `-no-autostart` to `ak mcp-captain` if you'd rather run `ak supervise` yourself.

The server also sends each new attention item as an MCP log message, but only to clients that set a log level, so don't count on seeing those.

## CLI

Everything the tools do is also a command. The plugin doesn't need any of them, but they're handy in scripts:

```sh
CGO_ENABLED=0 go build -o bin/ak ./cmd/ak
bin/ak version                     # ak and Claude Code versions, and whether that one is verified
bin/ak doctor                      # the same checks as check_setup
bin/ak supervise &                 # the one supervisor per AK_HOME
bin/ak submit -repo ~/src/app "Fix the flaky retry test in pkg/client"
bin/ak status                      # lanes, activity, open questions, PR links
bin/ak show <lane>                 # runs, questions, findings, audit trail, attach command
bin/ak attention -wait             # block until something new needs you
bin/ak answer <lane> "use v2"      # answer a worker's question
bin/ak steer <lane> "add tests"    # new instructions for a worker ("-" reads stdin)
bin/ak cleanup <lane>              # after the work has landed
bin/ak catchup                     # what happened since your last catch-up
bin/ak mode away -note "if it asks which license, say MIT"
bin/ak mode present                # back, with the catch-up for the time away
bin/ak checks -repo ~/src/app      # the checks this repo's lanes run, and whether they're reviewed
bin/ak checks -repo ~/src/app -set 'make ci' -review on
bin/ak lane-checks <lane> -off     # no checks for this one lane
bin/ak memory add "Write commit subjects in the imperative"   # a note every later brief carries
```

The rest are `pause`, `resume`, `cancel`, `retry`, `discard`, `redrive <event>` and `events`. Each command is written to the database as an event, and the CLI waits for the supervisor's verdict. With no supervisor running it stays queued. `catchup` and `mode` are the exceptions: they write to the database directly and need no supervisor.

`ak catchup -since 3h` looks back from a time you name, `-keep-mark` leaves your mark where it was, and `-json` prints the brief as JSON. `ak mode` with no mode prints the current one, and `-note` records away instructions.

`ak submit -kind report` asks a question instead of asking for a change. `ak submit -deliver` picks what happens to a dev lane's branch: `pr` (the default) pushes it and opens a PR, `push` pushes it and opens nothing, `local` pushes nothing and leaves the branch in your repo, and `no-mistakes` hands it to the repo's no-mistakes gate. `ak show` says where a local branch is and prints the `git merge` that lands it. `ak status` has a DELIVERY column.

`ak submit -check CMD` (repeatable) sets the lane's own checks, `-no-checks` runs none, and `-review` or `-no-review` overrides the repo's review setting. `ak checks` shows a repo's settings, with what detection finds right now, and changes them with `-set CMD` (repeatable), `-off`, `-auto` (back to detection), `-timeout MIN` and `-review on|off`. `ak lane-checks <lane>` takes `-set`, `-off`, `-auto` and `-review on|off|repo`.

`ak attention` lists what needs you now. `ak attention -wait` blocks until something new does, or until `-timeout` (default 10m). Each answer ends with a cursor (plain `ak attention` gives none while no supervisor runs, since nothing new gets recorded). Pass it as `-since` next time to hear only about newer items. `-json` always prints the cursor and the items.

`ak cleanup` passes only on a clean tree. For `pr` and `push` lanes it fetches origin and then passes when the branch's head is reachable from an origin branch, or is in a merged PR's head, or its content is already in origin's base branch. Right after delivery the pushed branch is on origin, so a delivered lane passes at once. A `local` lane passes only once its work is in the base branch, locally or on origin, by ancestry or content. A report lane skips the landed check but is refused if the worker left changes or commits in its worktree. If the worktree is already gone (removed by hand, say), cleanup closes the lane and keeps the branch, since nothing is left to check it against. `cancel` stops the worker and keeps the worktree and branch, if the lane had got that far. A lane cancelled before its first launch has neither.

## Configuration

State lives in `AK_HOME` (default `~/.agent-kernel`): `ak.db` (lanes, events and memory notes), `leader.lock`, `supervise.log`, `repos.json` (each repo's check and review settings), `worktrees/<lane>`, `runs/<lane>/<n>` (each run's launch script, settings, MCP config, prompt and `checks.log`) and the plugin's `bin/`.

| Variable | What it does |
|---|---|
| `AK_HOME` | state directory |
| `AK_CLAUDE` | the `claude` binary, or a launcher like `maigent-claude` (see [Worker login](#worker-login)) |
| `AK_GH` | the `gh` binary |
| `AK_PASS_ENV` | extra variable names to pass to workers, comma separated, `PREFIX_*` allowed |
| `AK_SESSION_BACKEND` | `tmux` (default) or `hc` |
| `AK_NOTIFY_CMD` | a command to run for each new attention item |
| `AK_ALLOW_UNVERIFIED` | `1` launches Claude Code versions outside the verified range |
| `AK_BIN`, `AK_SRC`, `AK_GO` | the plugin's `ak` binary, the source it builds from, and the `go` it builds with |
| `AK_LAUNCH_WAIT` | seconds the plugin waits for a first build before it serves `check_setup` alone (default 5) |
| `AK_HC`, `AK_HC_SESSION`, `AK_HC_SOCKET`, `AK_HC_ENV` | the hc backend, below |

`ak supervise` takes the matching flags (`-claude`, `-gh`, `-pass-env`, `-session-backend`, `-notify-cmd`, `-allow-unverified`), plus `-interval` (default 2s) and `-max-live` (default 2). A supervisor that `ak mcp-captain` starts gets the front end's environment, so set these where you start Claude Code or Copilot CLI.

### Notifications

To hear about items without asking, give the supervisor a command with `-notify-cmd` or `AK_NOTIFY_CMD`. It runs through `/bin/sh` once per new item, with the item as one line of JSON on stdin:

```json
{"id":3,"kind":"question","lane":"l3fa9c1","title":"Fix the flaky retry test","repo":"/home/you/src/app","text":"Which API?"}
```

`kind` is `question`, `blocked`, `stale`, `failed`, `review` (a PR in `pr_url`, or a pushed or local branch in `text`), `silent` (a busy worker with no hooks for a while), `report` (findings, or a dev lane's no-change reason, in `text`), `unread` (a worker that didn't read a steer message) or `dead` (with `event`). Commands run one at a time, off the supervisor's tick. One that runs past `-notify-timeout` (default 10s) is killed, and a failure is only logged. Each item is sent at most once, even if the command fails or the supervisor stops first. `ak attention` still lists it. In away and quiet mode a `silent` item isn't sent at all (see [Catching up, away mode and quiet mode](#catching-up-away-mode-and-quiet-mode)).

### Herdr Core instead of tmux

`AK_SESSION_BACKEND=hc` (or `ak supervise -session-backend hc`) starts new runs as Herdr Core terminals. You need `hc` on PATH or `AK_HC` pointing at it. We built and tested against hc 0.1.15. tmux stays the default. `ak mcp-captain` takes the same flag, but it only matters when that call starts the supervisor, since a running one keeps its backend.

The kernel uses a core session of its own, named `ak-` plus 8 hex digits from a hash of `AK_HOME` (the same name as its tmux socket), and never touches your own hc core. Every hc call pins `HC_SESSION` and drops the inherited hc routing variables (`HC_SOCKET`, `HC_TERMINAL_ID`, `HC_TERMINAL_SOCKET`, `HC_SCOPE`). The session name `default` is refused, and the kernel only lists, types into or kills terminals labelled with its own `ak.home`. The core keeps running after the supervisor exits, so workers survive a restart the same way they do on tmux. `AK_HC_SESSION` and `AK_HC_SOCKET` move the terminals onto another core.

If reaching that core needs environment of its own, like a lab core's XDG dirs, put it in `AK_HC_ENV` (`NAME=VALUE` entries separated by commas or newlines) instead of exporting it into the supervisor's shell. The kernel adds it to its hc calls only. Workers on hc do inherit the core's environment, though. hc starts a core on first contact with the caller's environment, `AK_HC_ENV` included, and a core someone else started keeps theirs. The launch script unsets the login and multiplexer variables and turns off Claude Code's autoupdater, but anything else in the core's environment reaches the worker.

Each run records which backend it started on. Restart the supervisor on the other backend and old runs are adopted or stopped through the backend that launched them, while new ones start on the new one. In a live run on 2026-11-27 a run started on hc, the supervisor was restarted on tmux, and the new one adopted the hc run, ended its terminal when the worker reported `complete` and delivered the PR.

`ak show <lane>` prints the attach command:

```sh
env -u HC_TERMINAL_ID -u HC_TERMINAL_SOCKET -u HC_SCOPE -u HC_SOCKET HC_SESSION=ak-1a2b3c4d hc attach ak-<lane>-<n>
```

Anything you type goes to Claude Code. Detach with ctrl+\, or add `--observe` after `attach` to watch without typing. With the same `HC_SESSION`, `hc ls` lists the kernel's terminals and `hc read <name>` prints a screen. Terminals carry `herdr.space` and `herdr.tab` labels, so the Herdr app should show the kernel as one space with a tab per run. We haven't tried that.

## Worker login

Workers log in to Claude the way you do, from environment variables or Claude Code's stored login. The supervisor passes each new worker the login variables from its own environment, and that's the only way they get there. With the plugin, the supervisor's environment is your assistant's.

The list is `ANTHROPIC_*`, `CLAUDE_CODE_USE_*` (Bedrock, Vertex, Foundry), `CLAUDE_CODE_OAUTH_TOKEN`, `CLAUDE_CONFIG_DIR`, the AWS and Google Cloud variables, and the proxy ones (`HTTPS_PROXY` and friends, `NODE_EXTRA_CA_CERTS`). `DefaultPassEnv` in `internal/adapter/claude/env.go` has all of it. At start the supervisor logs the names it will pass, never the values.

The values never touch disk. A tmux server or hc core keeps the environment of whoever started it, which may be an older supervisor or a shell with some other login, so the launch script first unsets every name on the list. Then it reads the login from a FIFO in the run dir (`env.pipe`, mode 0600) that the supervisor writes once the session opens it. Nothing else in the run dir holds a value, and neither do `ak.db`, the audit trail or the logs.

The supervisor resolves `AK_CLAUDE` (default `claude`) to an absolute path when it starts and refuses to start if it can't. Workers run with `DISABLE_AUTOUPDATER=1`, so Claude Code never updates itself inside a lane.

Git's repository variables (what `git rev-parse --local-env-vars` lists, like `GIT_DIR` and `GIT_INDEX_FILE`) never reach the kernel's `git` and `gh` calls or a worker, and `AK_PASS_ENV` can't put them back. A git hook or `git rebase -x` that starts `ak` sets them for some other repo. The list includes `GIT_CONFIG_COUNT` and `GIT_CONFIG_PARAMETERS`, so git config passed in the environment (a `core.hooksPath` or a credential helper, say) is dropped too. Put it in a git config file instead.

### Launchers such as maigent-claude

`AK_CLAUDE` can name a launcher that sets things up and then runs `exec claude "$@"`. `maigent-claude` is one. It makes sure the local maigent proxy is up, points Claude Code at it with the proxy's key and execs `claude`. With `AK_CLAUDE=maigent-claude`, workers log in through it and nothing has to be copied from your shell. The kernel skips the launcher's output when it reads `claude --version` and `claude auth status`. Each step execs, so the pid the kernel tracks is Claude Code's, and hooks, workspace trust and `--resume` relaunches work as they do with plain `claude`.

`check_setup` and `ak doctor` suggest `AK_CLAUDE=maigent-claude` when it's on PATH and `AK_CLAUDE` isn't set. The version check runs `maigent-claude --version`. If maigent-claude upgrades Claude Code after that, at the worker's own launch, the kernel doesn't see it.

On 2026-11-28 two real workers ran through maigent-claude, from a supervisor with no `ANTHROPIC_*` or `MAIGENT_*` variables. One committed the file it was asked for and was done 7.4 seconds after submit. The other asked a question first, and after the answer its relaunch picked up the same conversation. No key or token value turned up in any file either run wrote. The same day, Copilot CLI 1.0.118 passed `AK_CLAUDE` and the login variables through to the server it started, and `check_setup` showed Claude Code running through the launcher.

### When a worker can't log in

The lane fails at once with `worker not logged in: <why>`, which `ak status`, `ak show`, `needs_attention` and the notify command all show. The kernel doesn't nudge or relaunch it. It catches this in five places:

- Before each launch it runs `claude auth status` with the environment a worker would get. No login, no launch.
- Claude Code asks once whether to use an `ANTHROPIC_API_KEY` it hasn't seen, and a worker can't answer. So before launch the kernel looks for an answer in `customApiKeyResponses` in `~/.claude.json`, keyed by the key's last 20 characters. Through maigent-claude it checks the launcher's key instead. With no answer on record the launch is refused, and the fix is to run `claude` (or the launcher) once in a terminal and answer.
- A key the API rejects makes Claude Code send `StopFailure` with `authentication_failed`, which fails the lane.
- A worker still at a login prompt when the launch grace check fires fails with what the screen said.
- Claude Code fires its hooks even when it only shows `Not logged in`, so a worker can look idle. The idle check reads the last 8 lines of the screen before it nudges, and a login error there fails the lane.

`submit_task` won't queue a task when it would start a supervisor whose workers can't log in. With a supervisor already running it queues the task and warns about each failing check. For the login it uses the check that supervisor recorded, or this session's own check if the supervisor recorded none.

## Safety and the credential boundary

There isn't a credential boundary yet. Workers run as your OS user with all your ambient credentials: git and SSH keys, the `gh` login, package registry tokens and Claude Code's own login. They launch with `--dangerously-skip-permissions`, so Claude Code won't prompt for anything. Nothing in v0 stops a worker from reading those credentials, pushing somewhere else or writing to `ak.db`. Run tokens keep a replaced run from changing kernel state by mistake, but they aren't security. The one rule the kernel enforces is on itself: it never merges.

Login variables get no more protection. A worker can read its own, and so can anything else running as you. The FIFO keeps them off disk and out of the kernel's records, nothing more. A tmux server or hc core that a supervisor started also keeps that supervisor's environment, login included, for as long as it runs. The launch script clears those names before it reads the pipe, but the server process still has them.

The kernel adds a workspace trust entry for each lane worktree to `~/.claude.json` (or `$CLAUDE_CONFIG_DIR/.claude.json`), because a program can't answer Claude Code's trust dialog. It only trusts the top of a linked git worktree, and the entries stay after cleanup.

## Known gaps

- One adapter, Claude Code. Only 2.1.332 is verified. Before each launch the kernel runs `claude --version` (or `$AK_CLAUDE --version`) and refuses any other version, and `check_setup` fails, unless you set `AK_ALLOW_UNVERIFIED=1`. A launcher that upgrades Claude Code or runs a different `claude` after that check isn't caught.
- Nudges landed in a real idle Claude Code's TUI on tmux. On hc they were sent to a real core, but we haven't confirmed they land. On tmux a TUI can drop an Enter that arrives with pasted text, so the backend waits 300 ms first. On hc, newlines in a nudge become " - ". A nudge that doesn't land just leads to the next one and then a park.
- The steer doorbell has reached a real Claude Code only on tmux.
- After switching backends, a stray session on the old one stays until a supervisor runs there again. Runs themselves are handled on either.
- Nothing stops the kernel's hc core. It idles after the last run until you stop it (`HC_SESSION=ak-… hc server stop`) or reboot, and it keeps the environment of whichever supervisor started it.
- Two kernel homes sharing one hc core through `AK_HC_SESSION` can collide on terminal names, and the second launch fails with `name_taken`.
- Login pass-through on hc has only run against the fake `hc` in the tests.
- If a repo's `CLAUDE.md` imports files from outside it, Claude Code asks for approval and nobody answers. The launch grace check should stop the run. Not tested live.
- The API key check reads `customApiKeyResponses` from `~/.claude.json`, which Claude Code doesn't document. It matches 2.1.332.
- For a launcher other than maigent-claude the kernel can't see which key it sets. A worker stuck at the API key question is only caught by the launch grace check, 120 seconds in.
- The idle login check matches the screen captured from a logged-out Claude Code 2.1.332, but hasn't run against a live one.
- `check_setup` with `live: true` (and `ak doctor -live`) waits up to 90 seconds for its test prompt. A proxy that hangs on a bad key shows up as unknown, not failed.
- `busy-stale` only reports. Nothing stops or nudges a worker that is busy but silent.
- Claude Code times out a tool call after `MCP_TOOL_TIMEOUT` milliseconds, and progress messages don't extend it. If yours is shorter than `wait_attention`'s timeout, the call fails instead of returning "nothing new". Raise it or have the model pass a smaller `timeout_seconds`.
- After the launcher hands a session over to the real server, the client keeps the stub's short MCP instructions, which send it to the agent-kernel skill for the rest.
- While a setup check fails and no supervisor runs, nothing starts one, so `cancel_lane`, `cleanup_lane` and `discard_lane` stay queued too until the check passes.
- The plugin needs Go to build `ak`. There are no prebuilt binaries yet.
- Each hook is a separate `ak` process start, and the tick is single-threaded and blocks on git and `gh` calls.
- No outbox, attention budget, dashboard or remote access.
- Memory only spots duplicates whose text matches once case, spacing, quotes and trailing punctuation are ignored. Merging notes that say the same thing in other words needs the assistant and your yes.
- Repo notes follow the origin URL. Point a repo at a new origin and its notes stay under the old key, where `list_memory` still shows them.
- The MCP instructions list your notes as they were when the server started. A session that began while the plugin was still building `ak` keeps the stub's instructions, which don't have them, until the assistant calls `list_memory`.
- A supervisor started before your `ak` had memory keeps launching workers without notes or `remember` until you restart it. Likewise, a session that starts on an older build has no memory tools until the next session.
- Following a note at submit time is up to the assistant. The kernel doesn't read notes, so a model that skips `list_memory` submits with the defaults.
- Tests have never run under the race detector, which needs cgo.
- The reviewer isn't sandboxed. It's told only the task and the change, but it runs as you and could find the first worker's session on disk.
- Check detection looks only at the top of the repo. A monorepo whose tests live in subdirectories needs its commands saved with `repo_checks`.
- Detected checks use the supervisor's environment. A plain `pytest` sees only the packages installed for it, and a missing dependency fails the check as if the worker broke it. Save a command that sets up the environment (`tox`, say) with `repo_checks`.
- A process a check starts in a session of its own (`setsid`, or a daemon that detaches) escapes the kill and outlives the check.
- A supervisor started by an ak from before checks existed delivers lanes without the checks or review saved for their repo. `repo_checks` and `ak checks` say so when you change those settings while one runs, and a lane with settings of its own is refused. Restart the supervisor with the current ak.
- The no-mistakes hand-off has only run against a bare repo standing in for the gate, never a real no-mistakes daemon. The advice about `no-mistakes axi status` and `sync` comes from no-mistakes' help text.

## Development

`go test ./...` runs offline. It covers:

- the store, the lane table, the lock, and the landed check against local bare repos
- the Claude Code adapter launching a fake `claude` in real tmux, its login checks (including a launcher's output) and the env pipe through bash
- the supervisor over a stub adapter: crash and relaunch, decisions, nudges, each delivery mode, delivery retry, cancel, cleanup, reconcile and more
- check detection for each stack, the time limit and the worktree reset, and verification end to end: failing checks, review rounds, the failure bound, settings changed mid-check, and no-mistakes delivery with a fake `no-mistakes` on PATH that must never run
- every captain tool, setup check and the submit preflight in `internal/captain`
- memory rules in `internal/memory` (repo keys, dedup, budgets, aging, corrections and merges), and in the supervisor a worker's note reaching the next lane's brief and being confirmed
- in `cmd/ak`, the real binary end to end over tmux with `demo/fake-claude` and `demo/fake-gh` (once directly and once through a stand-in for maigent-claude), login failures, `ak doctor`, `ak mcp-captain` over stdio, and the plugin launcher (finding, building and handing over, with a fake `go`)

`go test ./cmd/ak -run EndToEnd` is the quickest demo. Commits should pass `CGO_ENABLED=0 go vet ./...` and `go test ./...`.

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

Export the same three variables before you start Claude Code or Copilot CLI with the plugin, and the chat path runs against that scratch repo too.

We ran this with Claude Code 2.1.332 on 2026-11-27. Going by the audit trails:

- `greet.sh` went from submit to PR in 11 seconds, in one run.
- A task that had to ask first called `needs_decision`. After `ak answer`, the next run resumed the same conversation with `--resume` and delivered.
- After a `kill -9` on Claude Code mid-task, the kernel marked the run lost within a second and relaunched it 30 seconds later, and the lane delivered. The dead run's token then got exit 3 from `ak worker progress`.
- `ak cleanup` passed the landed check on all four lanes.

That run also caught a bug the fakes couldn't. Started from inside a Claude Code session, workers inherited `CLAUDE_CODE_CHILD_SESSION`, which turns off transcript saving, so every `--resume` failed. The launch script now unsets the parent session's variables.
