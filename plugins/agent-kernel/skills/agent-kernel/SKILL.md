---
name: agent-kernel
description: Hand coding tasks and investigations to agent-kernel background workers and manage them from chat. Use when the user wants work done in the background or in parallel ("have a worker do X", "kick off a task", "run this in the background", "have a worker find out why X"), asks how their background tasks or lanes are going, answers a worker's question, or says a kernel PR or branch merged.
---

# agent-kernel

agent-kernel runs each task as a lane: its own git worktree and branch, a Claude Code worker in a private tmux session or Herdr Core terminal, and, when the worker finishes, a PR (or a pushed or local branch, by the lane's delivery). A report lane instead ends with the worker's findings and delivers nothing. The kernel never merges. You drive it with the `agent-kernel` MCP tools; the user never needs the `ak` CLI.

## Workflow

1. **Submit.** `submit_task` with `repo` (absolute path of a local checkout that has an `origin` remote) and `task`. Write the task as a full brief: goal, constraints, how to verify. The worker sees only this text and the repo. Set `kind` to `report` when the user wants an answer rather than a change: a question, an investigation, a review, "find out why". The worker reports findings and commits nothing; don't set `delivery` for it. Otherwise leave `kind` unset (a dev lane). Leave `delivery` unset for the usual PR. Set it to `push` when the user wants the branch pushed with no PR, or `local` when nothing should leave the machine (no push, no PR). The call returns a lane id at once and starts the kernel's supervisor if it isn't running.
2. **Watch.** After you submit work, or when the user steps away, call `wait_attention`. It blocks until a worker asks a question, a lane blocks or fails, or work is ready for review, then returns just those items, each once. Relay each one to the user, act on it, and call `wait_attention` again while lanes are still busy. When it returns "nothing new", say so briefly and wait again or stop, as the user prefers. `needs_attention` is the full list of what's open now; call it when the user asks how things are going. Don't loop on `needs_attention` or `list_lanes`.
3. **Questions.** A worker that needs a decision stops and waits. Show the user the question, options and the worker's recommendation, then pass their reply to `answer_question`. Answer on the user's behalf only when they've told you to.
4. **Steer.** When the user changes their mind about a lane's task ("also add tests", "use v2 instead"), pass it to `steer_lane` rather than cancelling and resubmitting. A running worker is told at once; any other lane gets it in its next run. `show_lane` says whether the worker has read it, and `needs_attention` flags a message the worker ignored.
5. **Review.** A `done` lane has a PR link, a pushed branch, or for `local` a branch in the repo with the `git merge` that lands it. The user reviews and merges it; you don't. A finished report shows up in `wait_attention` and `needs_attention` with its findings: relay them (`show_lane` has them in full). A dev lane can also end done with "no change needed" and the worker's reason, and nothing to merge; tell the user why.
6. **Clean up.** After the user says the work merged, or once you've relayed a report or a no-change reason, `cleanup_lane` removes the worktree. The kernel refuses if the work hasn't landed; a `local` lane lands only once its branch is merged into the base branch. A report lane needs no landing, but cleanup refuses if its worktree has changes or commits.

## Other tools

- `list_lanes`: every lane with state and next step. `show_lane`: one lane's runs, the last screen of a run the kernel stopped, questions, history, and the tmux or hc attach command for watching the worker live in a terminal.
- `pause_lane`, `resume_lane`, `cancel_lane`, `retry_lane`: follow the `next:` line in tool results.
- `discard_lane` deletes the worktree and branch even when the work never landed. Use it only when the user explicitly asks to throw the work away, and confirm first.
- `check_setup`: whether this machine can run lanes, with a fix for each failure. If `submit_task` refuses work or a lane fails with "worker not logged in", call it and follow the agent-kernel-setup skill.
- `recent_events`, `redrive_event`: debugging. A dead event shows up in `needs_attention` with its redrive id.

Every tool result ends with a `next:` line per lane. Prefer it over guessing at the lane state machine.
