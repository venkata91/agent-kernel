---
name: agent-kernel-catch-up
description: Catch the user up on their agent-kernel background work and walk them through what waits on them. Use when the user asks "where did I leave off", "what happened while I was away", "catch me up", "recap", "what's waiting on me", "what did I miss since yesterday", or says they are back.
---

# Catching up

Use `bearings` (the agent-kernel-bearings skill) for the whole current state: "status", "what's pending", "pending decisions" or "where are we". Use `catch_up` for what changed since the last look. Bearings is read-only and does not move this skill's last-seen mark.

`catch_up` answers "what happened since I last looked". It lists work that landed (PRs, pushed or local branches, reports, delivered lanes cleaned up), lanes that failed, were cancelled, discarded or stopped, every open worker question with its options and the worker's recommendation, anything else that needs the user (dead events included), what is running now and for how long, and the questions answered in that time, including any the kernel's judge answered. In a repo with a judge it also lists the judge's decisions and problems workers noticed outside their tasks. Each open item ends with a `next:` line.

By default it covers the time since this user's last catch-up and then moves their mark to now, so the next one starts there. The first catch-up looks back 24 hours. While away mode is on it covers the whole time away, starting earlier if a plain catch-up would: at the user's last catch-up if that came before they left, or 24 hours back if they never had one.

If the user says "I'm back" while away mode is on, call `set_mode` with `present` instead. It ends away mode and returns the same brief for the time away (see the agent-kernel-away skill).

## Steps

1. **Call `catch_up`.** Pass `since` when the user names a time: "since 9" is `09:00`, "the last 3 hours" is `3h`, "since Monday" is that date (`2026-11-23`), "this week" is `7d`. Pass `keep_mark: true` when they only want a peek and the next catch-up should still start from the old mark. A `since` later than their last catch-up never moves the mark, so nothing in between is skipped.
2. **Give a short brief.** A few lines, most important first: what landed, with each PR's full URL; what stopped and why; how many questions wait; what is still running and for how long; what was answered, and which answers came from the kernel's judge. Skip empty sections. Don't paste the tool output.
3. **Take the open questions one at a time.** Pick the order yourself (the one blocking the most work, or the oldest) and say it is your pick. For each, give the lane's task in a few words, the question, the options and the worker's recommendation, plus the judge's draft if it left one. Wait for the user's answer and pass it to `answer_question`. Then the next. If the user wants to skip one, leave it open and move on.
4. **Then the other items that need the user.** One at a time, follow each item's `next:` line: `cleanup_lane` once a PR merged, `retry_lane` or `resume_lane` for a stopped lane, `redrive_event` for a dead event once its cause is fixed. A lane may also list a memory note from its worker: show it and keep or drop it as the user says (the agent-kernel-memory skill covers it). Ask before anything that deletes work (`discard_lane`).
5. **Finish.** Say what is left open, if anything. If lanes are still running, call `wait_attention` so you can tell the user when one needs them.

Never answer a question for the user unless they tell you to. Say a PR merged only when the kernel's stored forge read reports it, never on a worker's word.
