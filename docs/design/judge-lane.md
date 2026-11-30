# Judge lane

A design proposal for [#187](https://github.com/venkata91/agent-kernel/issues/187). None of it is built.

Some events don't fit the kernel's written rules, and today a person (or an LLM supervisor such as firstmate) has to read prose and decide what happens next. A review on the PR says "nothing blocking, 2 should-fix, 11 nits". A PR goes red on a test that's known to flake. A worker flagged as stuck is in fact busy with the message it was just sent. This proposal moves those calls into a short-lived judge lane that returns a typed verdict. The kernel checks every verdict against hard rules before it acts on it, and when a decision doesn't resolve, it falls back to what it does today.

Review already works this way: a fresh worker gives a typed verdict, and the kernel decides what that verdict may do. Most of these calls are small, so the judge's model is set per decision class. A deterministic rule goes first, a cheap model takes the routine cases, and a stronger model sees only the odd ones.

## What exists today

The pieces below are built and the judge reuses them. Paths are relative to the repo root.

- Review lane. When review is on, the kernel starts a lane `<lane>-r<round>` at the commit under review (`internal/supervisor/review.go:22`, user docs in `docs/checks-and-review.md`). The reviewer has four tools: `progress`, `approve`, `request_changes` and `blocked` (`internal/worker/mcp.go:88-101`). Its brief tells it to report only findings it would block the change on (`internal/devlane/brief.go:121`), and it sends them as one free-text string (`FindingsIn.Findings`, `internal/worker/mcp.go:44-46`) that's kept as the review lane's report (`review.go:88`). `worker.validate` refuses an unknown verdict or `changes` without findings (`internal/worker/worker.go:106-108`), and only a reviewer may give a verdict (`:143`). When the review lane ends, `reviewed` drops a stale review (`review.go:97-98`), delivers on approve (`:101-112`), returns the lane on changes (`:113-117`), and fails the lane when the review ended with no verdict (`:119-137`).
- Return to the worker. `verifyReject` sends a verifying lane back to its worker with feedback up to `MaxVerifyRejects` (default 2), then fails it (`internal/supervisor/verify.go:384-397`, cap at `:386`, default at `internal/supervisor/supervisor.go:84`). Failed checks (`verify.go:451-453`), a delivery precheck reject (`:205-207`) and a review asking for changes all go through it. Checks that couldn't run fail the lane at once instead (`:432-450`). Which step runs next is decided in `deliver` (`:293`), and a review runs whenever `ReviewedHead` isn't the head being delivered (`:303`).
- Events. Everything that changes state is a row in `events` with a unique `dedup_key` (`internal/store/schema.sql:4-23`). Sources are only `captain`, `worker`, `hook`, `timer` and `kernel` (`schema.sql:6`). An event that fails 5 times goes dead (`supervisor.go:85`). `move` is the only place a lane changes state, and it writes an audit row (`supervisor.go:540`).
- Attention items. Kinds are `question`, `blocked`, `stale`, `paused`, `failed`, `review`, `report`, `silent`, `unread` and `dead` (`internal/supervisor/attention.go:16-28`). A lane gets at most one kind, picked by its state, and a `closed` lane gets none (`attention.go:167-191`). Only dead events raise items apart from lane state (`:228-253`). Each occurrence is recorded once by key (`internal/store/attention.go:11`, table at `schema.sql:182-188`) and sent to `AK_NOTIFY_CMD` (`attention.go:323`). A `Note` sets `worker_words` when its text may hold a worker's words (`attention.go:66-68`, set at `:82` and `:92`). Review lanes never raise items of their own (`attention.go:203`).
- Effects. External side effects are rows written as intent, then looked up outside, then created only if absent (`schema.sql:108-119`, `internal/store/records.go:312`). Delivery uses kinds `handoff`, `push` and `pr` (`internal/devlane/deliver.go:110`, `:116`, `:123`). A merged PR at another commit doesn't count as this delivery (`deliver.go:131-134`).
- Worker questions. A `needs_decision` call writes a `decisions` row and parks the lane (`internal/supervisor/events.go:120`, table at `schema.sql:121-132`). Only the captain answers. The captain's assistant is told "Don't answer for the user unless they told you to" (`internal/captain/mcp.go:26`).
- Stuck workers. The stale ladder gives a launch grace, nudges an idle worker twice and then parks it (`internal/supervisor/runs.go:908`, nudge at `:966`, park at `:994`). Each look is an idle-check timer keyed `idle:<run>:<hook event>[:<suffix>]` (`runs.go:1014-1020`), and the nudge count only goes up (`:971`). A worker that's busy but silent is only reported (`docs/known-gaps.md:19`). Busy-stale is a status the kernel computes on read (`internal/supervisor/status.go:167`), not an event.
- Launch slots. Every run that hasn't ended holds one of the `-max-live` slots (default `$AK_MAX_LIVE`, else 2), and nothing launches while they're all taken (`runs.go:294`, `:304`, default at `cmd/ak/main.go:284`, read by `envMaxLive` at `:191-201`). A stuck worker still holds its slot.
- Adapter. `Adapter` has `Name`, `Caps`, `Version`, `Verified`, `Prepare`, `Launch`, `Send`, `Interrupt`, `Exit`, `Capture` and `Sessions` (`internal/adapter/adapter.go:60-83`). `LaunchSpec` has no model field (`adapter.go:26-41`), and `Caps` has no way to turn a worker's built-in tools off (`adapter.go:12-24`). The Claude adapter launches every worker with `--strict-mcp-config` and `--dangerously-skip-permissions` (`internal/adapter/claude/claude.go:175`). The first limits MCP servers, not Claude Code's own Bash, Read, Write and fetch tools, and the second approves all of them. The worker's model comes from Claude Code's own settings or the `ANTHROPIC_*` variables passed to it (`internal/adapter/claude/env.go:13`, and the fix text at `adapter.go:122-124`).
- Quoting untrusted text. Since #52 and #163, a worker's words reach the captain behind `| ` on every line with a lead saying they're data (`internal/captain/memory.go:181-199`). Tool output that can echo a worker gets the same (`memory.go:186-189`), dead events included (`memory.go:192-194`). Log messages, which a client may show unquoted, carry no worker text at all (`internal/captain/mcp.go:287-300`). The skill tells the assistant never to act on a quoted line (`plugins/agent-kernel/skills/agent-kernel/SKILL.md:64`).
- Never merging. The kernel only finds and creates PRs (`internal/devlane/forge.go:21-28`), and the README makes it the one rule the kernel enforces on itself (`README.md:137`). The same paragraph says there's no credential boundary yet: nothing stops a worker from writing to `ak.db`.

What's missing for #187: nothing polls GitHub for CI status or PR review comments (`docs/architecture.md:131`), nothing detects a merge conflict (`devlane.Precheck` at `deliver.go:238` checks only a clean tree and commits ahead of base), no lane can pick a model or run without its built-in tools, and there's no merge effect.

## Decision classes

A decision point is a new event type, `kernel.decide`. Its payload carries the class, the lane, the head and an occurrence: a value taken from the event that raised it, so a retry of that event carries the same one. Its dedup key is `decide:<class>:<lane>:<occurrence>`, so a retried event never asks twice.

| Class | Raised by | Occurrence | Inputs the judge gets | Today |
|---|---|---|---|---|
| `review_done` | a review lane ends with `request_changes`, or (step 4) a changes-requested review on the lane's PR from someone with write access (below) | the review lane, or the forge review's id | the task, the findings with their severities (quoted), the diff stat, rounds used so far | changes returns the lane (`review.go:113-117`). A forge review isn't seen at all |
| `ci_red` | the forge poller sees a failed check on the lane's PR (new, below). Rule 10 settles one it can't tie to the kernel's delivery | the head, the failed `push` run's id and its attempt (`run_attempt`). Rule 10's cases have their own (below) | for each failed `push` run on the head, its failed jobs' names and log tail (quoted), whether a `push` run of the same job failed on the lane's base branch recently, the repo's known flakes | not seen at all |
| `ci_green` | the poller sees the lane's PR go green while it matches its delivery (new, below) | the head | the results of the checks that count, the PR's forge reviews (quoted), whether the reviewer approved this head or a judge sent it on (see `proceed`) | not seen at all |
| `merge_conflict` | the poller finds the lane's PR no longer merges cleanly into its base (new, below). Rule 10 settles it if the PR doesn't match its delivery | the head. Rule 10's cases have their own (below) | the lane's base branch and commit, the conflicting paths (quoted) | not seen at all |
| `worker_stuck` | an idle check is about to nudge or park (`timer.idle_check`, `runs.go:941`), or the tick sees a run turn busy-stale (new) | the idle check's timer key (`runs.go:1015-1018`), or for busy-stale `<run>:<last activity>`, the key the `silent` item uses (`attention.go:215`) | the screen capture (quoted), the hook timeline, the last progress note, unread messages | nudge, nudge, park (`runs.go:966-994`). Busy-stale is only reported |
| `worker_question` | `needs_decision` | the decision's id | the question, options and recommendation (quoted), the task, memory notes | parks for the captain (`events.go:120`) |
| `side_finding` | a worker reports a problem outside its task (a new optional field on `complete`) | the run and the finding's index | the finding (quoted), the task, open issue titles if the poller has them | no channel. Workers put it in their report or memory |

An `approve` from the kernel's reviewer raises nothing. The lane delivers as it does today, and the merge question comes later, from `ci_green`, once there's a PR and CI to look at.

Taking the occurrence from the idle check's timer means each look at a stuck worker is its own decision. A `wait` arms the next idle check with its own suffix, as a declared wait does today (`runs.go:951`), so the look after it gets a new key. A worker that goes idle again later at the same nudge count has a new hook event, so it gets a new key too. A busy-stale run's key changes only when its last activity does, so it gets one look per spell, and a `wait` there arms nothing: the `silent` item shows as today.

A `ci_red` key needs the attempt because a re-run keeps its run's id and counts up `run_attempt` (GitHub's "Re-run a workflow" and "Get a workflow run attempt"). With the attempt in it, a re-run that fails again gets its own decision, which rule 3, the flake tripwire and the outcome check under Catching a wrong cheap verdict all depend on. Rule 10's cases (see Hard rules) use the occurrence `r10:<PR head>:<lane head>`, so they never share a key with a decision the tiers made. An escalation for a PR that stopped matching isn't dropped because the tiers already decided its head. The last part of this section, When a decision repeats, goes through every way a key can come back.

Only some forge reviews raise `review_done`. Anyone with read access to a repo can submit a review that requests changes (GitHub's "About pull request reviews"), and on a public repo that's any signed-in user. So the poller raises `review_done` only for a review whose author has write access to the repo. It asks GitHub for the author's permission on the repo (`GET /repos/{owner}/{repo}/collaborators/{username}/permission`, which answers `admin`, `write`, `read` or `none`), because a review's `author_association` doesn't say it: `MEMBER` only means the author belongs to the org that owns the repo, and `COLLABORATOR` holds at any permission. Other reviews are only quoted to the `ci_green` judge, and they don't stop its rule from recommending a merge.

Write access still isn't enough for a review to reach a worker. A `fix` hands the findings to the worker as must-fix feedback (see Injection handling), and the worker holds all of the user's credentials (`README.md:137`), far more than push access to one repo. Letting a forge review through would trust every write-access account, and whoever has phished one, to direct that worker. So until the sandbox hides credentials from workers (`docs/sandbox.md:69`, not built yet), a forge review allows only `escalate`. The judge's must-fix list reaches the captain, quoted, and nothing reaches the worker. After that, a forge review's `fix` needs the strong tier, and open question 9 asks whose reviews should count.

A red check or a conflict reaches a worker the same way, so `ci_red`, `ci_green` and `merge_conflict` act only on what the kernel delivered, and a PR is a head and a base. The lane's PR is the one the kernel recorded at delivery (`PRURL`, set at `verify.go:232` from the `pr` effect at `deliver.go:161`), never one looked up again by branch. `FindPR` lists PRs by head branch alone and takes the first open one that isn't from a fork (`internal/devlane/forge.go:66-89`), and anyone with write access can open a second PR from `ak/<lane>` into another base. Today every delivery calls it (`deliver.go:127`), so a redelivery after a post-delivery `fix` reads the recorded PR by its URL instead, and the delivered move keeps that URL. If the recorded PR has closed by then, the delivery fails, as a refused push does. The PR matches its delivery while all of these hold:

- it's open
- its head is the lane's head, as delivery already checks (`internal/devlane/deliver.go:164-166`), and a commit the kernel pushed, which the `push` effect's key records (`push:<lane>:<sha>`, `deliver.go:212-215`) and `kernelPushed` already reads (`:221-233`)
- its base is the lane's base branch, and its issue events have no `base_ref_changed` or `automatic_base_change_succeeded` (GitHub's "Issue event types"), so a base that was changed and changed back still counts as changed

Anyone with write access can push to `ak/<lane>`, and delivery expects that (`deliver.go:137-139`). The same account can retarget the PR, since GitHub's "Update a pull request" asks only for write access to the head branch, and a `pull_request` run then uses the workflow files of the head merged into the new base. The kernel never checks out someone else's push into the lane's worktree. So a failure or conflict on a PR that doesn't match may be about code the worker doesn't have, or come from a workflow on a base the lane doesn't target. Rule 10 escalates those without running a model, and such a PR never counts as green.

A matching PR isn't enough for `ci_red`, because a failed check on the kernel's own head needn't come from running it, and a run's log needn't come from its code alone. Anyone with write access can post a commit status on any commit, with whatever name, description and link they choose (GitHub's "Create a commit status" and "About protected branches"). Any GitHub App on the repo can create a check run with its own text, and a workflow on any branch can do it as the GitHub Actions app if it asks for `checks: write`. A `pull_request` run's event payload holds the PR's title and body, which a write-access account can edit with no push, and a step that prints them puts them in the log. So `ci_red` forwards text only from a GitHub Actions run started by a `push` to the lane's branch at the delivered head, read through the Actions API (the run and its jobs' logs) rather than the commit's list of checks. That run's workflow comes from the head itself (GitHub's "Workflows": "Each workflow run will use the version of the workflow that is present in the associated commit SHA or Git ref of the event"), and its payload describes the push: the head's own commits and the account that pushed. So the authors who can shape its output are close to a local check's: the worker, whoever lands code on the base, and whatever that code pulls in, which for a workflow includes the actions it uses and, on a self-hosted runner, whoever runs it. A step that fetches the PR's text and prints it would bring that in, as a local check doing the same would. Forwarding a `push` run doesn't make its output safe, and it's still quoted. A failed `pull_request` run, a commit status or another app's check run gets rule 10. A repo whose CI runs only on `pull_request` then gets every `ci_red` escalated, which is today's path plus an item.

`ci_green` and rule 2 count the same sources, and only on a PR that matches its delivery. A head is green when every `push` run on it passed, every check GitHub requires for the lane's base branch passed, nothing else on the head is failing or pending, and the PR merges cleanly into its base (`mergeable`, which counts as pending until GitHub has worked it out). The required checks come from branch protection and from rulesets ("About protected branches", and "Get rules for a branch", `GET /repos/{owner}/{repo}/rules/branches/{branch}`), read for the lane's base branch rather than the PR's. A required check that hasn't reported yet counts as pending. One counts toward green only if it's pinned to an app and passed from that app, since anyone with write access can post `success` under an unpinned one's name. A `pull_request` run for the lane's PR counts toward green too, because while the PR matches, its workflow comes from the head and the lane's base, and the poller reads only whether it passed. A status or check run from any other source can keep a head from being green but can't make it green. A failing commit status can still be hidden, since a write-access account can post `success` over it in the same context, and GitHub's combined status counts only the latest status per context. A repo that relies on such a check for merges should require it and pin it to its app. A head with no `push` run, no `pull_request` run and no pinned required check is never green, and the user merges by hand as today.

The poller reads only what this table lists. The second column says what each read is tied to, and the last two say what untrusted text it can carry and where that text goes. Lane state (`done`, `closed`, `failed`) comes from `ak.db`, not the forge.

| What the poller reads | Tied to | Untrusted text it can carry | Where it goes |
|---|---|---|---|
| The lane's PR: whether it's open, merged or closed, its head and its base | the PR recorded at delivery (`PRURL`), never a fresh lookup by branch | none. The poller doesn't read the PR's title, body or comments | the match check, rules 2 and 9, retiring `judge` items |
| The PR's base changes (issue events, `base_ref_changed` and `automatic_base_change_succeeded`) | the recorded PR | none | the match check |
| `push` runs and their jobs' logs (Actions API: `event=push`, the lane's branch, `head_sha` the delivered head) | the delivered head, and through it the base it was built on | job names and log text: whatever the head's steps print or fetch | `ci_red`, quoted to the judge, and to the worker on `fix`. `ci_green` and rule 2 read only pass or fail |
| `pull_request` runs (Actions API) | the recorded PR at the delivered head, counted only while the PR matches | the log can print the PR's title and body, so the poller reads only job names and whether they passed | `ci_green` and rule 2. A failure gets rule 10, with the job's name quoted |
| Commit statuses and other apps' check runs on the head | the head only, from anyone with write access or any app on the repo | name, description and link. The poller reads only the name and the state | rule 10, with the name quoted. They can block green but not make it green |
| Required checks | the lane's base branch, from branch protection and rulesets, never the PR's base | check names, set by whoever administers the repo | `ci_green` and rule 2 |
| `push` runs on the lane's base branch | the lane's base branch | job names, only matched against the failed job's name | `ci_red`'s judge, as yes or no |
| Mergeability (the PR's `mergeable`) | the recorded PR at its head and base | none | while the PR matches, `merge_conflict`, `ci_green` and rule 2. While it doesn't, only rule 10 |
| Conflicting paths | worked out by the kernel from the delivered head and `origin/<BaseBranch>`, never read from the forge | file paths from the worker's or the base's commits | `merge_conflict`'s judge, quoted |
| Reviews on the PR, and each author's permission | the recorded PR, and the commit each review was written on (`commit_id`), which may be older than the head. The base doesn't change who wrote a review | the review's body and comments, from its author, who for `ci_green` can be anyone with read access | `review_done` for a write-access author (escalate only, quoted to the captain), and `ci_green`'s judge, quoted |
| Open issue titles | the repo | titles from anyone who can open an issue, on a public repo any signed-in user | `side_finding`'s judge, quoted. Never a worker |

The kernel writes to the forge only through effects: `rerun_ci` re-runs a failed `push` run by its id, and step 5's `merge` merges the recorded PR (see Action set).

`review_done` needs the reviewer to say how much each finding matters. Today it can't: its brief says to report only blockers (`brief.go:121`), and the findings are one free-text string, so the kernel can neither number them nor read a severity. A repo turns this on with a `review_done` entry in its judge `classes` (see Configuration). Then `request_changes` takes a list of findings, each with its `file:line`, its text and a severity (`blocking`, `should_fix` or `nit`), and the brief allows `request_changes` with non-blocking findings. `worker.validate` and `reviewFeedback` (`review.go:140-143`) change to match. Without that entry, the tool and the brief stay as they are. Overruling a finding the reviewer marked `blocking` is the strong tier's call only (see Catching a wrong cheap verdict).

Changing the brief changes what today's fallback would do: a nit-only review that used to approve would now return the lane and spend a round. So the `review_done` fallback works from the severities (see Failure handling). It returns the lane with only the `blocking` findings, and delivers as on approve when there are none, which is what today's reviewer would have done. The new brief ships only together with that fallback.

A delivery that goes dead (a refused push, say) could be an eighth class later. It's left out here because the dead event already names its cause.

### When a decision repeats

A key that's too coarse drops a repeat that needed a decision. That costs a missed item, never a wrong action, since nothing is applied without a decision. A key that's too fine decides the same evidence twice, which costs judge runs and can send a worker the same fix twice, bounded by rule 4 and the budget. So each class keys on the evidence its judge reads. This is what each way a decision can come back does:

| Repeat | What changes in the key | Result |
|---|---|---|
| The raising event is retried, the poller sees the same thing on its next poll, or the supervisor restarts | nothing, since the occurrence comes from what was seen | the same decision, which is what the key is for |
| A failed `push` run is re-run, by `rerun_ci` or by someone on GitHub | `run_attempt`, since the run keeps its id | a new `ci_red` decision if it fails again. Rule 3 stops the kernel re-running it a second time |
| A second `push` run fails on the same head, from another workflow | the run's id | a new `ci_red` decision. Each judge sees every failed `push` run on the head, and once one `fix` for the head applies the rest are stale (rule 9), so one round carries them all |
| A post-delivery `fix` round delivers a new commit | the head | new decisions for the new head, in every class that keys on it |
| A post-delivery `fix` round comes back at the head it left, because the worker committed nothing | nothing. A done `push` effect skips the push (`deliver.go:173-175`), so no new `push` run starts | the same `ci_red` or `merge_conflict` decision, so the poller raises nothing. The kernel raises a `judge` item instead (see Action set) |
| The kernel's reviewer asks for changes again on the same head, after a round that committed nothing or a `rereview` | the review lane, since each round is a new lane (`review.go:22`). `changes` doesn't set `ReviewedHead` (`review.go:113-117`), so an unchanged head is reviewed again (`verify.go:303`) | a new `review_done` decision. A `fix` spends another round under rule 4, and rule 5 allows one `rereview` per head |
| A forge review is re-requested, or its author reviews again | the review's id, once a review is submitted. A re-request submits nothing | a new `review_done` decision for each changes-requested review, which retires its author's earlier item. Editing a review keeps its id and raises nothing |
| Someone force-pushes the PR back to an older commit | the PR's head, which no longer matches the lane's | rule 10's case if a check fails or the PR conflicts, new for each pair of PR head and lane head. On a PR lane the kernel's own delivery never goes back: with that commit's `push` effect done it skips the push, then stops at the PR-head check (`deliver.go:164-166`) |
| Someone pushes the PR back to the lane's head after their own push | the run's id, for any new `push` run | the PR matches again. A run that was already decided keeps its key and stays decided, and a new run is a new decision |
| The base branch moves | nothing | no new decision. A conflict that stays is one `merge_conflict` per head, so a busy base doesn't raise a decision, and a notice, for each commit. A head that starts to conflict stops being green |
| A head turns green again, after a re-run, a conflict that clears or a round that came back unchanged | nothing | no second `ci_green`, so a re-run can't raise a second `merge_ready`. If the first has retired, the user merges by hand as today |
| A worker is relaunched, asks again or reports another finding | the run, or the decision's id | new `worker_stuck`, `worker_question` and `side_finding` decisions, one per look, question and finding |

## The judge lane

A judge lane is a new lane kind, `judge`, that only the kernel makes, the same way only the kernel makes review lanes (`internal/lane/lane.go:12-14`). It's named `<lane>-j<n>` and runs one decision.

It differs from a review lane in three ways. It gets an empty directory in its run dir, not a worktree, because every input it needs is in its prompt. It gets one MCP tool per action its class allows (described below) and none of the worker's built-in tools, so it can't run a shell, read files or fetch anything. And it runs on the model its class and tier name.

The second difference needs new adapter work. Today a Claude Code worker keeps Bash, Read, Write and fetch, all approved (`claude.go:175`), so an empty directory doesn't help: with Bash the judge can `cd` anywhere. So `Caps` gets a new capability, a launch with no built-in tools, and `LaunchSpec` a field that asks for it, as it gets a `Model` field (see Tiers). Claude Code has flags and settings that look like they'd do it (`--tools`, `--disallowedTools`, or `permissions.deny` in the run's `--settings`), but we haven't checked which of them still hold under `--dangerously-skip-permissions`. `--tools ""` is the likeliest. Its help text in Claude Code 2.1.332 reads 'Built-in tools to make available: "" for none' (read from the binary, not run), so it decides which tools exist rather than which are approved. It takes several values, as `--mcp-config` does, so the launch line can't put the prompt right after it (`claude.go:161-162`). An adapter that can't launch without its built-in tools refuses the judge role, the same way one that can't pick a model refuses a tier that names one.

When a judge lane ends, the kernel raises an event for the lane it judged, as `reviewEnded` does for a review (`review.go:49`). Handling that event closes the judge lane, the way `reviewed` closes a review lane through `dropReview` (`review.go:72-93`, `:162`). Judge lanes stay out of `needs_attention` and the catch-up, and they launch ahead of queued lanes but count against `-max-live`, all as review lanes do (`docs/checks-and-review.md:21`).

Every decision has a deadline (2 minutes is a placeholder). Past it, the class's fallback applies (see Failure handling). The kernel drops a judge lane that hasn't launched yet and ends one that's running, so a judge doesn't take a slot or a run from the budget for a decision that's already settled. A verdict that arrives after the deadline anyway is stored as `late` and never applied. The deadline matters most for `worker_stuck`. The ladder holds its nudge or park until the verdict or the deadline, whichever comes first. Whichever one applies, the kernel first re-checks that the worker is still stuck (rule 9). A stuck worker still holds its slot, so with `-max-live 1`, or with both default slots held by stuck or slow workers, the judge can't launch at all. The deadline turns that into a short delay before today's ladder runs, never a lane that stays stuck. Open question 1 asks whether judge lanes should skip `-max-live` instead.

## Verdict schema and validation

The judge answers by calling exactly one tool. The tool's input is the verdict:

```json
{
  "action": "fix",
  "subject": {"lane": "l3fa9c1", "head": "9c1e2d4", "occurrence": "l3fa9c1-r2"},
  "items": [
    {"ref": 3, "disposition": "must_fix", "note": "the retry ignores ctx cancellation"},
    {"ref": 7, "disposition": "nit"}
  ],
  "reason": "Two findings change behaviour, the rest are naming.",
  "confidence": "high"
}
```

The kernel numbers every input item it shows the judge (each finding, each failed check), and `ref` points at one of those numbers. The kernel validates in the tool handler, the way `worker.validate` does today (`worker.go:86`), so the judge sees the error and can try again inside its session:

- `action` must be one the class allows (the table under Action set). The tool name already fixes it, and the handler checks again.
- `subject` must match the event the judge was started for. A verdict for an older head or occurrence is stale and dropped, as `reviewed` drops a stale review (`review.go:97-98`).
- Every `ref` must be a number the kernel gave out. A judge can't add a finding that isn't in its input.
- `fix` needs at least one `must_fix` item, and `proceed` allows none. `ignore` and `recommend_merge` need a `reason`.
- `reason` is at most 300 characters and each `note` at most 200 (both placeholders). A longer one is refused, so the judge shortens it, never clipped by the kernel.
- `confidence` is `high` or `low`. It's only used to pick the next tier (see below), never to skip a hard rule.

A valid verdict is stored, then checked against the hard rules, then applied in one transaction with the event's ack, like every other state change.

## Hard rules

The kernel applies these to every verdict, whatever the model said and whichever tier said it. A verdict that breaks one isn't applied. It's stored as `refused` with the rule's name, the class's fallback applies, and a `judge` item shows the refusal (see Failure handling). Rule 9 works differently. A verdict it stops is stored as `stale` or `late`, raises no item and applies nothing more. The deadline already applied a late verdict's fallback, and a stale verdict's subject has moved on: a newer event gets its own decision, and a worker that's working again needs nothing, as today. Rule 10 runs earlier, before any tier, so no model's verdict ever reaches it.

1. No merge in the first version. `recommend_merge` is the furthest a verdict can go.
2. Once merge is opt-in, merge only when all of these hold: CI is green on the exact head, counting only the sources `ci_green` counts and the checks required for the lane's base branch (see Decision classes), that head is the one the checks passed (`CheckedHead`, `verify.go:301`) and the reviewer itself approved (an `approve`, or no finding marked `blocking`), never one a judge's `proceed` sent on over a `blocking` finding (see `proceed` below). The PR is the lane's recorded PR, still matches its delivery and is from the repo itself, no worker question is open on the lane, and the user granted standing approval for this repo, stored where a worker can't write it (see Injection handling).
3. Never merge red or pending CI. Never ignore a red check as a flake unless the rule tier matched it or the strong tier said so. A failed `push` run is re-run at most once per head, counted from the `rerun_ci` verdicts stored for that head and run.
4. Fix rounds are capped. Every `fix` counts against `MaxVerifyRejects`, before delivery or after it (`verify.go:386`). Before delivery, a `fix` past the cap fails the lane as today (`verify.go:393-396`). After delivery there's no move from `done` to `failed`, so a `fix` past the cap is refused and the lane stays `done` with its PR.
5. A head gets at most one `rereview`. A judge can't keep a lane bouncing between fix rounds or reviewers.
6. Destructive actions aren't in the action set at all: cancel, discard, cleanup, closing a PR, deleting a branch, and filing, closing or labelling issues stay with the captain. So does any force-push, apart from the lease push delivery already makes when it replaces a rewritten branch, which the kernel does only on the lane's own `ak/<lane>` branch (`internal/devlane/deliver.go:183-190`).
7. The judge never answers a worker question. It can only draft a recommendation for the captain.
8. Extra looks at a stuck worker are bounded. A run gets at most 2 verdicts (2 is a placeholder) that hold the ladder back or add to it: a `wait` anywhere on the ladder, or a `nudge` once the ladder's own nudges are used. The count is per run, as the ladder's nudge count is (`runs.go:971`). Only a `wait` or a `nudge` counts, busy-stale looks included. A look that ends in `escalate` or the fallback doesn't, since the ladder then runs as today. After that the run raises no more `worker_stuck`, and the ladder runs as today: it nudges while it has nudges left, then parks.
9. A verdict for a stale subject, or one past its deadline, is never applied. For `worker_stuck`, the kernel runs the idle check's own guards again when it applies a verdict or the fallback, since the worker may have started working while the judge ran. The subject is stale if the run is no longer current or `running` (`runs.go:920`), the worker is busy, or a newer hook event has arrived than the one the timer was armed for (`:946-948`). A declared wait re-arms the check as today (`:949-953`). For busy-stale, the subject is stale once the run is no longer current or `running`, it isn't busy, or its last activity has moved. Checking only the last activity isn't enough, because an idle hook clears busy without moving it (`internal/supervisor/events.go:178-180`). For `ci_red`, `ci_green` and `merge_conflict`, the kernel reads the recorded PR again when it applies a verdict, and the subject is stale if its head has moved, it no longer matches its delivery (see Decision classes), or another decision's `fix` has sent the lane back since this one was raised, or, for `ci_green`, the head is no longer green. So two failed runs, or a failed run and a conflict, on one head give one fix round. A round that delivers a new head gets decisions of its own, and one that comes back at the same head raises a `judge` item instead (see Action set).
10. Some decisions go straight to `escalate`, with the PR URL and, for `ci_red`, the failed checks' names quoted: a `ci_red` or `merge_conflict` on a PR that doesn't match its delivery, and a `ci_red` for a failed check that isn't a `push` run on the delivered head (see Decision classes). Each class raises at most one of these per PR head and lane head, which is their occurrence (see Decision classes), listing every such check the poller saw failing then, so statuses posted under many names add one item, not one each. A check that fails later on the same head adds nothing, and the PR shows it. The kernel checks this before any tier runs, whatever the class's tier list says, and stores an `escalate` verdict, so the `judge` item shows and no model reads the input.

## Action set

The set is fixed in code. A class allows a subset of it, and the judge's tools are generated from that subset. The rule tier may pick any action its class allows, since it's code we review. A model tier below an action's lowest tier passes the decision up instead of applying it.

| Action | What the kernel does | Built? | Classes | Lowest model tier |
|---|---|---|---|---|
| `fix` | `verifyReject` with the `must_fix` items as feedback (`verify.go:384`) | yes while verifying, new after delivery (below) | review_done, ci_red, merge_conflict | cheap, but strong for a forge review (and only once the sandbox exists) |
| `proceed` | treat the review as approved and deliver, as `reviewed` does on approve (`review.go:101-112`), and record the verdict on the lane (below) | yes, plus the record | review_done from the kernel's reviewer | strong |
| `rereview` | a new review round on the same head (`review.go:22`) | yes | review_done from the kernel's reviewer | strong |
| `escalate` | apply the class's fallback and show the verdict to the captain (below) | new | all | cheap |
| `wait` | no move, a timer to look again (the `timers` table, `schema.sql:26`), or for busy-stale no timer | yes | worker_stuck | cheap |
| `nudge` | the ladder's nudge (`runs.go:966`) | yes | worker_stuck | cheap |
| `ignore` | no move, an audit row | new | ci_red, side_finding | strong for ci_red, cheap for side_finding |
| `record` | add the finding to a local list shown in the catch-up | new | side_finding | cheap |
| `rerun_ci` | re-run the failed `push` run on the forge by its id, as an effect | new | ci_red | cheap |
| `recommend_merge` | a `merge_ready` attention item with the PR URL | new | ci_green | strong |
| `merge` | a `merge` effect (step 5, opt-in) | new | ci_green | strong |

`escalate` doesn't leave the lane waiting. It applies the class's fallback, then shows the verdict to the captain the way Failure handling describes. For a worker question, the judge's draft is attached to the `question` item that already exists, quoted, and no second item appears.

`proceed` has to set `ReviewedHead` as an approve does (`review.go:103`), or `deliver` would start the review again (`verify.go:303`). That alone would make a judge's override look like the reviewer's approval. So the lane also keeps the id of the verdict that sent the head on, and rule 2 and the `ci_green` rule tier check it. A head the reviewer approved, or on which it marked nothing `blocking`, counts as reviewer-approved. A head a judge sent on over a `blocking` finding doesn't, so the strong tier can at most recommend a merge for it.

`fix` works as is for a `review_done` from the kernel's reviewer, because the lane is still `verifying`. A red check, a conflict or a review on the forge shows up after delivery, when the lane is `done`. The kernel has no move out of `done` except discard (`internal/lane/lane.go:133-154`), and the captain also has `cleanup`, which closes the lane and removes its worktree (`lane.go:142`, `docs/attention.md:38`). So `fix` after delivery needs a new kernel transition from `done` back to `queued`, and it needs the worktree. For a lane that's already `closed`, these classes can't `fix`, and they escalate with the PR URL instead. A `ci_red` `fix` sends the worker each failed job its `must_fix` items point at, with its name and the end of its log from its `push` run (see Decision classes), as a failed local check does today (`internal/devlane/checks.go:343-345`, sent at `verify.go:452`), along with the judge's notes. The judge sees every failed `push` run on the head, so one round can carry them all. A forge review allows only `escalate` until the sandbox exists, then `fix` too (see Decision classes). `proceed` and `rereview` mean nothing once the lane has delivered, and a model shouldn't overrule a person's review of the PR.

The poller raises its classes only for a `done` or `closed` lane, and forge reviews also for a `failed` lane whose PR is still open. A `fix` sends a lane back with its PR still open. During that round the poller raises nothing for it, since a failure or conflict it sees then is likely about a head the round will replace. Once the lane is `done` again, it raises what still applies to the delivered head. A round that comes back at the head it left, because the worker committed nothing, raises nothing that way: the failure or conflict it was sent to fix has the key of the decision that sent it (see When a decision repeats). So when a lane redelivers the `subject_head` of the post-delivery `fix` that sent it back, the kernel raises a `judge` item with the PR URL and that verdict. What the round was sent to fix still stands, and a person decides what's next. A forge review that lands mid-round waits. It keeps the commit it was written on (the review's `commit_id`), so if the round moved the head, the judge and the captain see that it's about an older one. The poller raises it once the lane is `done` again. If the round ends with the lane `failed` instead (past the cap, rule 4), the poller raises it then. On a `failed` lane, as on a `closed` one, it can't `fix` and escalates with the PR URL, so it isn't lost. Someone else's push during the round isn't caught before redelivery. It ends as a refused push does today (`deliver.go:195-198`): the deliver event goes dead, and its item carries the error, which names the branch and the commit (`attention.go:82`).

`recommend_merge` raises a `merge_ready` item keyed by its verdict, as a `judge` item is. It retires when the lane's head changes, a `fix` sends the lane back, or the poller shows the PR merged or closed, no longer matching its delivery or no longer green, a conflict included. The same head doesn't raise a second one (see When a decision repeats).

`merge` would be the first effect that changes something the user owns. It goes through the outbox like a PR does: write the intent with key `merge:<lane>:<head>`, read the lane's recorded PR again, and merge it only if it isn't merged already and still matches its delivery. It never merges a PR found by branch. That needs a new `Merge` method on `Forge`, which today says the kernel never merges (`forge.go:21-22`).

## Storage and audit

Every verdict is a row in a new `verdicts` table, written before it's applied:

| Column | What it holds |
|---|---|
| `id`, `lane_id`, `event_id`, `judge_lane` | what was decided and by which judge lane (empty for the rule tier) |
| `class`, `tier`, `adapter`, `model` | how it was decided |
| `subject_head`, `subject_occurrence` | what it was about |
| `action`, `items`, `reason`, `confidence` | the verdict as given |
| `status` | `applied`, `shadow` (stored but not acted on, rollout steps 1 and 2), `passed_up` (a lower tier's verdict sent to the next tier), `refused`, `stale`, `late`, `escalated` or `overridden` |
| `rule` | the hard rule that refused it, if any |
| `created_at`, `decided_at` | timing |

The lane's `audit` rows (`schema.sql:146-157`) also get `judge_verdict` and `judge_refused`, so `show_lane` lists verdicts among the lane's other moves. The catch-up lists them too. Lanes get one new column, the id of the verdict whose `proceed` sent the current head on (see Action set). The captain can mark a verdict wrong with a new `override_verdict` tool. That stores a second row with `status = overridden` pointing at the first. It doesn't undo what was applied, but it feeds the outcome check under Catching a wrong cheap verdict, and it gives us a labelled set to tune the policy and the tiers against later.

## Injection handling

Reviewers and workers read untrusted code, and CI logs, screens and forge reviews can echo it. So everything the judge reads from them is data.

- The judge's prompt quotes every such input with the same `| ` marking and lead the captain gets (`memory.go:181-199`). A line behind `| ` is never the kernel's.
- The judge has no tools except its verdict tools, and no worktree. Prompt text that asks it to run something has nothing to run. That holds only once the adapter can launch it without built-in tools (see The judge lane). A judge with Bash could edit `repos.json` itself, the same attack as below.
- The action set is fixed per class. The worst a successful injection can do is pick another action from that set: one more fix round (capped by rule 4) whose notes the worker acts on (next bullet), one more review of the same head (rule 5, and only from the strong tier), an escalation the captain has to read, or a recommendation the captain has to click.
- The judge's own `reason` and `note` text was written after reading untrusted input, so the kernel treats it as worker words too. It reaches the captain quoted with `worker_words` set (`attention.go:66-68`), and log messages leave it out (`mcp.go:287-300`). It reaches a worker only as feedback, the same way reviewer findings do today (`review.go:140-143`). It never becomes a command, a branch name or an argument.
- `fix` is a stronger path than the judge reading something, because it forwards findings to a worker. Today's feedback puts them in verbatim and says "Fix them" (`review.go:140-143`), and the worker has a shell with every tool approved (`claude.go:175`), so quoting can't protect it: it's meant to act on the text. Whoever wrote a finding that reaches a worker this way is trusted to direct a process that holds the user's credentials. Today that's the kernel's own reviewer and the output of the repo's local checks (`checks.go:343-345`). Check output isn't trustworthy text either. What bounds it is who can shape it: the worker's own commits, whoever lands code on the base, and whatever that code pulls in. `ci_red` and `merge_conflict` keep to about the same authors only by acting on a PR that matches its delivery and, for `ci_red`, forwarding only a `push` run on the delivered head (see Decision classes and rule 10). A forge review has no such tie, which is why it can only escalate until the sandbox exists, and needs the strong tier after.

With merge opted in, the remaining risk through the judge is a fooled reviewer plus green CI plus a fooled judge. A judge alone can't stand in for the reviewer, because rule 2 doesn't count a `proceed` over a `blocking` finding as the reviewer's approval. But the opt-in itself is only as strong as the credential boundary, and there isn't one yet. Workers run as the user with `--dangerously-skip-permissions`, and nothing stops one from writing to `ak.db` (`README.md:137`) or to `$AK_HOME/repos.json`. A dev worker that reads injected text could set `"merge": true` itself, with no judge fooled at all. So step 5 waits until standing approval lives somewhere a worker can't write. That's either the sandbox in `docs/sandbox.md`, which hides all of `$AK_HOME` from a worker, `ak.db` and `repos.json` included (`docs/sandbox.md:72`), but isn't built yet (`:3`), or a store outside the worker's reach.

## Failure handling

Every class has a fallback: what the kernel does today for that event. When a decision doesn't resolve, the kernel applies the fallback. The lane always ends up in a state today's captain tools already handle.

| Class | Lane state | Fallback |
|---|---|---|
| `review_done` from the kernel's reviewer | `verifying` | return the lane with only the `blocking` findings (`review.go:113-117`), or deliver as on approve (`:101-112`) when there are none. Before the reviewer sends severities (rollout step 2), every finding counts as `blocking`, which is today's path |
| `review_done` from the forge, `ci_red`, `merge_conflict` | `done` or `closed`, or `failed` with its PR open for a forge review | nothing moves. A `judge` item carries the PR URL, and the user handles the PR as today |
| `ci_green` | `done` or `closed` | nothing moves and nothing is raised. The user merges by hand, as today |
| `worker_stuck` | `running` | the ladder's next step, nudge or park (`runs.go:966-994`), if the worker is still stuck (rule 9). For busy-stale, the `silent` item, as today |
| `worker_question` | `parked` | the question waits for the captain, as today (`events.go:120`) |
| `side_finding` | any | the finding stays in its verdict row and the catch-up |

What the captain sees depends on whether anyone else will show it to them. When today's path ran, the lane's state raises what it raises today (a park, a failure, a question, or nothing for a lane sent back to its worker), and the reason is only an audit row on the lane and a line in the catch-up. That covers an undecided rule tier, which is the common case and shouldn't add noise. The new `judge` item is for the rest: an `escalate` verdict, a refused verdict, a sampled second opinion that disagrees, the fallbacks the table marks with one, and a post-delivery `fix` whose round came back at the same head (see Action set). A refused verdict gets one because #187 asks for an item when a verdict breaks a rule, and because a refusal is the likeliest trace of an injection. A delivered lane can't raise those by itself, because its `review` or `report` item was already recorded and a `closed` lane gets none (`attention.go:167-191`). The item comes from the `verdicts` table, the way dead items come from `events` (`attention.go:228-253`), with the key `judge:<verdict id>`. It names the PR URL when there is one.

It retires when any of these happens:

- the lane's head changes
- the poller shows the lane's PR merged or closed
- the lane is `closed` or `failed` and the poller doesn't show its PR open
- a later decision about the same thing is made: the same run for `worker_stuck`, the same check name for `ci_red`, the same reviewer for a forge review, a newer PR head for one of rule 10's escalations, or the next review round for the kernel's reviewer
- the captain answers the question, for `worker_question`

A side finding isn't tied to the head or to other findings, so its item retires only when the lane is `closed` or `failed`. An `escalate` whose fallback returns the lane or delivers it still shows, since neither changes the head. A fallback that fails a lane with no open PR retires the item, and the lane's `failed` item takes its place. With the PR still open, the item stays until the PR closes. An item that would only be raised on a lane already past that point, such as a sampled disagreement landing after cleanup on a merged PR or on a lane that delivered without a PR (`deliver.go:100-121`), isn't raised. It's a one-time notice through `AK_NOTIFY_CMD` and a line in the catch-up instead. So the item needs no new tool to clear.

A decision falls back in each of these cases:

- The judge dies, can't launch or is lost too many times. If the cause is the model setting (`adapter.ModelUnavailable`, `adapter.go:106-109`), the catch-up says so, and that tier is skipped for the class until `repo_judge` changes that tier's model.
- The verdict is invalid. The tool returns the error and the judge can try again. If the session ends with no valid verdict, it counts as the judge dying.
- The verdict breaks a hard rule other than rule 9. It's stored as `refused` and raises a `judge` item. A refused verdict is never retried on the same tier.
- The deadline passes with no verdict.
- Every tier in the class's list returns "undecided" or passes up.
- The budget runs out. A lane gets at most `runs_per_lane` judge runs for each class, so a stuck worker's looks can't use up the runs its review needs, and a repo gets at most `runs_per_day` across all its lanes and classes. A `rereview` counts against the lane's `review_done` cap, since it starts a full reviewer session. When a cap is hit, the model tiers stop for that class on that lane, or for the repo until the next day. The cap counts runs, not tokens, because the kernel can't see a session's token use yet.

A supervisor restarting mid-judgement isn't a failure. The judge lane is a lane, so reconcile finds its run as it does any other. A supervisor from an older build mustn't drain `kernel.decide` events or reconcile a judge lane it doesn't understand. So the leader row gets a `judge_epoch`, and its guard checks for live lanes with `pack = 'judge'` and pending `kernel.decide` events, the way `verifyGuard` checks `pack = 'review'` and `kernel.reviewed` (`internal/store/store.go:185-189`, `schema.sql:143`).

## Pluggable decision model

Each class has an ordered list of tiers. The rule tier decides unless it's undecided. A model tier's verdict decides unless it passes the decision up, and a verdict that was passed up applies only if the next tier agrees with it (see the end of Catching a wrong cheap verdict).

### Tiers

1. Rule. Go code in the tick, with no model and no I/O beyond `ak.db`. It returns a verdict or "undecided". For `review_done`, all findings `blocking` gives `fix` (today's behaviour), and all findings `nit` gives `proceed`. Anything else is undecided. Until the kernel's reviewer sends severities, every finding counts as `blocking`, so the rule always gives `fix`. A forge review carries no severities, so the rule is undecided for it and never gives `fix` on its own. Rule 10's cases are settled before it runs. A failed check that matches a known flake and hasn't been re-run on this head (no `rerun_ci` verdict for this head and run) gives `rerun_ci`. A merge conflict gives `fix` while the lane is under the cap, still has its worktree and delivers to its own `ak/<lane>` branch, and `escalate` otherwise. The fix is to rebase onto the lane's own base, `origin/<BaseBranch>` as `Precheck` fetches it (`deliver.go:252-253`), or merge that in, never a base read from the PR. Redelivering a rebased branch uses delivery's existing lease push (rule 6). For `ci_green`, a head the reviewer approved, with no changes-requested review from someone with write access, gives `recommend_merge`. A head a judge sent on over a `blocking` finding is left to the strong tier. The rule tier never decides a worker question, so the question passes to a model tier if there is one.
2. Cheap. A small model for routine classification: is this finding a nit or a must-fix, is this failure the same as the flake we saw yesterday, is this screen a busy worker.
3. Strong. A stronger model for what the cheap tier couldn't settle or isn't allowed to decide.

A tier is a pair of adapter and model, so a tier isn't tied to Claude. It needs `LaunchSpec` to grow a `Model` field (`adapter.go:26-41`). The Claude adapter would pass it as `--model` or as `ANTHROPIC_MODEL` in the run's environment, and an adapter that can't pick a model refuses a tier that names one. The kernel passes the model ID through as written. IDs depend on the provider (Bedrock and Vertex use their own), and `env.go:13` already passes the provider's `ANTHROPIC_*` settings to the worker.

### Configuration

Per repo, next to `checks` and `review` in `$AK_HOME/repos.json` (`RepoConfig`, `internal/devlane/checks.go:31-36`), so a worker's commits can't change it. A worker can still write the file itself (see Injection handling).

```json
{
  "judge": {
    "models": {"cheap": "claude-haiku-5-5", "strong": "claude-opus-5-5"},
    "classes": {
      "review_done":     {"tiers": ["rule", "cheap", "strong"]},
      "ci_red":          {"tiers": ["rule", "cheap", "strong"], "flakes": ["TestRetryRace"]},
      "ci_green":        {"tiers": ["rule", "strong"]},
      "merge_conflict":  {"tiers": ["rule"]},
      "worker_stuck":    {"tiers": ["rule", "cheap"]},
      "worker_question": {"tiers": ["rule", "cheap"]},
      "side_finding":    {"tiers": ["rule", "cheap"]}
    },
    "budget": {"runs_per_lane": 6, "runs_per_day": 60},
    "audit_sample": 0.1,
    "merge": false
  }
}
```

A class missing from `classes` uses the rule tier only, and a repo with no `judge` block behaves as today. With the rule tier alone, a worker question gets no draft and waits for the captain as it does now. A captain tool (`repo_judge`, `ak judge`) sets the block, as `repo_checks` does for checks. The numbers above are placeholders, not recommendations.

### Catching a wrong cheap verdict

The cheap tier will be wrong sometimes, and a confident wrong answer is the case that matters. Five things catch it, from cheapest to most expensive:

1. Hard rules. They run on every verdict, so a wrong cheap verdict can't merge, can't skip the fix-round or rereview caps and can't touch anything destructive.
2. Each action has a lowest model tier (the last column of the Action set table). The cheap tier may decide `fix` (except on a forge review), `rerun_ci`, `wait`, `nudge`, `record`, `escalate`, and `ignore` for a side finding. Each of those is either capped or ends with a person reading it. `proceed` (which overrules a reviewer), `rereview`, `ignore` on red CI, `recommend_merge` and `merge` need the rule tier or the strong tier. A cheap verdict that picks one of those is stored as `passed_up` and goes to the next tier instead of being applied.
3. Tripwires from the rule tier. Facts the kernel already knows bound the answer. A cheap `nit` on a finding the reviewer marked `blocking`, or a cheap "flake" on a check that has failed twice on this head, disagrees with a fact, so it goes up a tier. Low confidence goes up a tier too.
4. Sampled second opinions. A share of applied cheap verdicts (`audit_sample`) runs again on the strong tier afterwards, without the cheap verdict in its prompt so it isn't anchored. A disagreement becomes a `judge` attention item and is stored. The disagreement rate per class is how we'd know whether a class can stay on the cheap tier. It costs extra strong runs, so it's off by default.
5. Outcomes and overrides. A cheap `rerun_ci` whose re-run fails again, a cheap `fix` whose round comes back at the same head, a cheap `wait` after which the ladder parks the worker anyway, or a verdict the captain marks wrong with `override_verdict`, is a wrong verdict the kernel sees. The second occurrence on the same lane and class skips the cheap tier.

When the strong tier disagrees with the cheap one on a live decision (not a sample), the kernel applies neither and falls back. On a live decision the strong tier runs after the cheap one only when the cheap one passed up, because of a tier floor, a tripwire or low confidence. So in that case the strong run only decides between applying the cheap verdict and falling back. A tripwire's correction always ends in the fallback. That's deliberate. If two models can't agree, I'd rather today's path runs and a person sees why. A cheap tier that says "undecided" gives no verdict to disagree with, so the strong tier decides alone, as it does for a class with no cheap tier.

### Cost

Nothing here is measured. The prices are published, and every other number is an assumption, so treat the totals as estimates.

- Prices are Anthropic's list prices per million tokens as of 2026-11-03 (input/output): Haiku 5.5 $0.10/$0.50, Sonnet 5.5 $2/$10, Opus 5.5 $4/$20. They change, and Haiku's price holds only for prompts up to 100K tokens.
- Assume one judge run reads 20K input tokens and writes 1K output tokens, thinking included. That's a guess. Claude Code's own system prompt and tool definitions are part of the input, and we haven't measured their size.

Under those assumptions one run costs about $0.0025 on Haiku 5.5, $0.05 on Sonnet 5.5 and $0.10 on Opus 5.5, so a strong run costs about 40 times a cheap one. Now assume a PR has 4 decision points and the rule tier settles 2 of them, the cheap tier 1.5 and the strong tier 0.5 (an assumed split, nothing measured). With Haiku as the cheap tier and Opus as the strong one, that's about $0.05 a PR, against $0.40 if every decision went to Opus. A decision the cheap tier passes up pays for both runs, which adds about $0.001 a PR here. The strong tier is most of the $0.05. So the savings come from the rule tier and from keeping strong runs rare, and the cheap tier's own cost hardly moves the total. An `audit_sample` of 0.1 on Opus would add about $0.015 a PR under the same assumptions. A `rereview` costs a full reviewer session on top, which these figures leave out.

To replace these with measurements, the kernel would record each judge run's tokens. Claude Code writes usage into its session transcript, but we haven't checked that a lane can read it, and reading it is new work. Until then the budget counts runs.

## Rollout

1. Rule tier in shadow. Add `kernel.decide`, the `verdicts` table, deadlines, fallbacks and the rule tier for the classes that already have events (`review_done`, `worker_stuck` from idle checks, `worker_question`). With no severities yet, the `review_done` rule treats every finding as `blocking`. Store verdicts as `shadow`, show them in `show_lane`, act on nothing. Compare them with what the captain actually did.
2. Model tiers in shadow. Add the judge lane kind, `judge_epoch`, the `Model` field and the launch with no built-in tools (an adapter that can't do it can't run a judge), and the per-class config. For repos with a `review_done` entry, change `request_changes` to take a list of findings with severities, along with its brief, `worker.validate`, `reviewFeedback` and the severity-based fallback, which ships in the same change and applies from the start. Verdicts are still only shown.
3. Low-risk actions. Let verdicts apply `fix`, `proceed`, `rereview`, `wait`, `nudge` and `escalate` for the classes from step 1, along with the `judge` item. Raise `worker_stuck` for busy-stale runs. Add `side_finding`, its new optional field on `complete`, and `record` and `ignore` for it.
4. The forge poller. It brings in `ci_red`, `ci_green`, `merge_conflict` and forge reviews from someone with write access for `review_done` (escalate only, until the sandbox exists), plus `rerun_ci`, `fix` after delivery (the move from `done` back to `queued`, and redelivery to the recorded PR) and `recommend_merge` with its `merge_ready` item. The click stays with the user.
5. Merge, opt-in per repo. Add `Forge.Merge` and the `merge` effect behind `"merge": true` and rule 2. This waits until standing approval is stored where a worker can't write it (see Injection handling). It changes the promise that the kernel never merges, so the same PR updates every place that makes it: `README.md:7` and `:137`, `internal/devlane/forge.go:21-22`, `internal/devlane/deliver.go:12`, `internal/captain/mcp.go:23` and `:163`, `internal/captain/service.go:547`, `:550` and `:559`, `cmd/ak/main.go:651`, `plugins/agent-kernel/skills/agent-kernel/SKILL.md:8`, `docs/architecture.md:74` and `docs/usage.md:11`.

Each step can ship and be turned off on its own. A repo with no `judge` config sees no change at any step.

## Open questions

These need a decision from you before we build past step 1.

1. Should a judge run as a lane on Claude Code, or as a direct API call from the kernel? A lane reuses launch, liveness and reconcile, but every run pays Claude Code's start-up and prompt overhead and holds a `-max-live` slot. It also needs the adapter to launch with no built-in tools, which we haven't shown Claude Code can do under `--dangerously-skip-permissions`. If it stays a lane, should judge lanes skip `-max-live`, since they hold no worktree and run one decision? A direct call has no built-in tools to turn off, and it's likely cheaper and faster. But the kernel would hold an API credential and run an LLM itself, which changes "Everything in the kernel is plain Go" (`docs/architecture.md:7`).
2. Should the kernel poll GitHub for CI status, PR reviews and mergeability? `ci_red`, `ci_green`, `merge_conflict` and outside reviews depend on it, and today nothing polls (`docs/architecture.md:131`).
3. May the judge ever answer a worker question, even with standing permission for a kind of question? This proposal says no. It only drafts, which keeps away mode's rule that the kernel answers nothing.
4. What does standing approval to merge look like: per repo, per lane at submit, or per class of change? Where should it be stored so a worker can't grant it? And are you willing to drop "it never merges" from the README for repos that opt in?
5. Which models for the cheap and strong tiers, and is a non-Claude adapter acceptable for a tier?
6. Where should side findings go: a local list in the catch-up, memory notes, or a draft issue you file yourself?
7. Should the judge see the diff for `review_done`? It makes better calls with it, but the input is bigger and the diff is the most untrusted text there is.
8. Is a budget that counts runs good enough until we can read tokens, and what are sensible caps per lane and per day?
9. Once the sandbox hides credentials, whose forge reviews may reach a worker through `fix`: anyone with write access, or only reviewers you name, stored where a worker can't write? Until then this proposal lets a forge review only escalate.
