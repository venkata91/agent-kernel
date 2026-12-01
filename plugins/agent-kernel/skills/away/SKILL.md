---
name: agent-kernel-away
description: 'Switch agent-kernel between present, away and quiet modes from chat. Use when the user says "I''m going afk", "stepping away", "back in an hour", "I''ll be away", "quiet mode", "fewer interruptions", "only tell me what matters", "I''m back", or "normal mode", or when an agent-kernel tool result has a "mode: away" or "mode: quiet" line.'
---

# Away and quiet modes

The mode lives in the kernel's store, so it survives supervisor restarts and every assistant session sees it. `set_mode` sets it, and with no mode it reports the current one. Neither mode changes what workers may do or what you may do.

## "I'm going afk"

Call `set_mode` with `mode: away`. If the user said how to answer a particular question while they're gone ("if it asks about the test framework, use pytest"), pass their words verbatim as `instructions`. Never write instructions they didn't give, and don't ask for some if they gave none.

Then tell the user, from the tool result, what away means:

- Worker questions keep their lanes parked until the user answers. The one exception is a repo whose judge config gives `worker_question` a model tier: there the kernel's judge may answer with one of the worker's own options when it's confident and the question trips none of the kernel's safety keywords. Anything else waits for the user, with the judge's draft.
- Lanes keep running and delivering PRs while a supervisor runs. `set_mode` starts one if none is running and setup checks pass; if the result says none is running, tell the user nothing runs until one starts.
- The supervisor's notify command (`AK_NOTIFY_CMD`), if one is set, still runs for worker questions, failures and finished work. A worker that has gone silent is held for the catch-up. Without a notify command nothing reaches the user outside this chat.
- Coming back gives a catch-up for the whole time away.

If the result says the running supervisor is an older build, tell the user that its notify command still sends silent workers until the supervisor restarts, and ask before restarting it. The agent-kernel-setup skill says how to stop a running supervisor, and the next agent-kernel call starts a new one.

If they gave instructions, say back in one sentence what you read them as covering, and that any other question waits.

While away, call `wait_attention` and keep calling it while lanes run. For each worker question, answer it with `answer_question` only when the user's recorded instructions answer that exact question, and pass their answer as they gave it. Anything you're unsure of waits. While away, the results of `needs_attention`, `wait_attention`, `list_lanes` and `catch_up` carry a `mode: away` line that repeats the instructions.

## "Quiet mode"

Call `set_mode` with `mode: quiet`. The user stays at the keyboard. From now on tell them only about worker questions, failures (failed, blocked or stale lanes, a steer the worker never read, dead events) and finished work (PRs, branches, reports), and skip routine progress such as "still running". The kernel keeps a silent worker out of the notify command and `wait_attention`. It waits in `needs_attention` and the catch-up.

## "I'm back"

Call `set_mode` with `mode: present`. Leaving away mode returns the catch-up for the time away. Follow the agent-kernel-catch-up skill from step 2: a short brief, then the open questions one at a time. Mention any question you answered from their instructions and what you answered, and any the kernel's judge answered. Leaving quiet mode returns no brief.

If the user sends a new message after the one that set away mode, they are back: call `set_mode` with `present` before anything else. If they only meant to look in, they can go away again.
