---
name: agent-kernel-away
description: 'Switch agent-kernel between present, away and quiet modes from chat. Use when the user says "I''m going afk", "stepping away", "back in an hour", "I''ll be away", "quiet mode", "fewer interruptions", "only tell me what matters", "I''m back", or "normal mode", or when an agent-kernel tool result has a "mode: away" or "mode: quiet" line.'
---

# Away and quiet modes

The mode lives in the kernel's store, so it survives supervisor restarts and every assistant session sees it. `set_mode` sets it, and with no mode it reports the current one. Neither mode changes approval rules or the tools you and workers have.

## "I'm going afk"

Call `set_mode` with `mode: away` in the same turn. Pass the user's whole mandate verbatim as `instructions`, including requests to retry a flaky lane, redrive deliveries after an outage, or handle a named PR. Do not turn the words into clauses, categories or grants. Never add words they didn't give, and don't ask for some if they gave none. Pass an optional `expected_return` in RFC 3339 when they gave a return time. It's context, not a timer.

The record stands as soon as the tool succeeds. Read it back in plain sentences, saying what you understand the user wants done. Name anything you won't do while away: discarding work, anything their notes require approval for, or an action your tools or existing approval rules don't allow. The read-back is informational. Don't ask for confirmation or wait for a reply.

New away words replace the mandate. Call `set_mode away` again with them, without switching to present first. Old words stay archived for the return brief, and the original entry time stays unchanged. Calling away without new words leaves the mandate alone.

Then tell the user, from the tool result, what away means:

- Worker questions keep their lanes parked until the user answers. The one exception is a repo whose judge config gives `worker_question` a model tier: there the kernel's judge may answer with one of the worker's own options when it's confident and the question trips none of the kernel's safety keywords. Anything else waits for the user, with the judge's draft.
- Lanes keep running and delivering PRs while a supervisor runs. `set_mode` starts one if none is running and setup checks pass; if the result says none is running, tell the user nothing runs until one starts.
- The supervisor's notify command (`AK_NOTIFY_CMD`), if one is set, still runs for worker questions, failures and finished work. A worker that has gone silent is held for the catch-up. Without a notify command nothing reaches the user outside this chat.
- Coming back gives a catch-up for the whole time away.

If the result says the running supervisor is an older build, tell the user that its notify command still sends silent workers until the supervisor restarts, and ask before restarting it. The agent-kernel-setup skill says how to stop a running supervisor, and the next agent-kernel call starts a new one.

While away, call `wait_attention` and keep calling it while lanes run. Read the current mandate on each wake. Act only where its words clearly cover the case, never by analogy. Everything else waits for the user, including anything you're unsure of. The results of `needs_attention`, `wait_attention`, `list_lanes` and `catch_up` repeat the mandate in their `mode: away` line.

Log each action with the exact sentence it relied on. Pass that quote as `mandate` to `answer_question`, `retry_lane`, `steer_lane`, `redrive_event` or `cleanup_lane`. Answers still need the user's words to answer that exact question. Cleanup still has its existing safety checks. The kernel saves the action and its command together and reports the command's actual status, so a queued or refused command is never reported as completed.

Before an action with a limit such as "once", read `catch_up` with `keep_mark: true` to check earlier actions. A restarted session must not spend that permission again.

For any action without a `mandate` field, including an action outside the kernel, call `record_away_action` immediately afterward with `action` describing what happened and its actual outcome, plus `mandate` quoting the covering sentence. For a merge, include the PR and merged head. A mandate doesn't bypass any merge gate or approval requirement, and the log doesn't grant authority. If your tools can't do it, it waits.

## "Quiet mode"

Call `set_mode` with `mode: quiet`. The user stays at the keyboard. From now on tell them only about worker questions, failures (failed, blocked or stale lanes, a steer the worker never read, dead events) and finished work (PRs, branches, reports), and skip routine progress such as "still running". The kernel keeps a silent worker out of the notify command and `wait_attention`. It waits in `needs_attention` and the catch-up.

## "I'm back"

Call `set_mode` with `mode: present`. Leaving away mode returns the brief for the time away. Relay its first sections in order: actions and the mandate sentence each relied on, what waited for the user and why, then the mandate words (including replaced versions). Then follow the agent-kernel-catch-up skill from step 2 for the remaining status and open questions. Mention any answer the kernel's judge gave. Leaving quiet mode returns no brief.

If the user sends a new message after the one that set away mode, they are back: call `set_mode` with `present` before anything else, unless they're explicitly refreshing away mode or replacing its mandate. An automatic worker wake is not the user's return.
