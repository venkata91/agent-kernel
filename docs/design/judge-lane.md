# Judge lane

A design proposal for [#187](https://github.com/venkata91/agent-kernel/issues/187). None of it is built.

Some events don't fit the kernel's written rules, and today a person (or an LLM supervisor such as firstmate) has to read prose and decide what happens next. A reviewer writes "nothing blocking, 2 should-fix, 11 nits". A PR goes red on a test that's known to flake. A worker flagged as stuck is in fact busy with the message it was just sent. This proposal moves those calls into a short-lived judge lane that returns a typed verdict. The kernel checks every verdict against hard rules before it acts on it.

Review already works this way: a fresh worker gives a typed verdict, and the kernel decides what that verdict may do. Most of these calls are small, so the judge's model is set per decision class. A deterministic rule goes first, a cheap model takes the routine cases, and a stronger model sees only the odd ones.

## What exists today

The pieces below are built and the judge reuses them. Paths are relative to the repo root.

- Review lane. When review is on, the kernel starts a lane `<lane>-r<round>` at the commit under review (`internal/supervisor/review.go:22`, user docs in `docs/checks-and-review.md`). The reviewer has four tools: `progress`, `approve`, `request_changes` and `blocked` (`internal/worker/mcp.go:88-101`). Its brief tells it to report only findings it would block the change on (`internal/devlane/brief.go:121`). `worker.validate` refuses an unknown verdict or `changes` without findings (`internal/worker/worker.go:106-108`), and only a reviewer may give a verdict (`:143`). When the review lane ends, `reviewed` drops a stale review (`review.go:97-98`), delivers on approve (`:101-112`), returns the lane on changes (`:113-117`), and fails the lane when the review ended with no verdict (`:119-137`).
- Return to the worker. `verifyReject` sends a verifying lane back to its worker with feedback up to `MaxVerifyRejects` (default 2), then fails it (`internal/supervisor/verify.go:384-399`, cap at `:386`, default at `internal/supervisor/supervisor.go:84`). Failed checks (`verify.go:451-453`), a delivery precheck reject (`:205-207`) and a review asking for changes all go through it. Checks that couldn't run fail the lane at once instead (`:432-450`). Which step runs next is decided in `deliver` (`:293`), and a review runs whenever `ReviewedHead` isn't the head being delivered (`:303`).
- Events. Everything that changes state is a row in `events` with a unique `dedup_key` (`internal/store/schema.sql:4-23`). Sources are only `captain`, `worker`, `hook`, `timer` and `kernel` (`schema.sql:6`). An event that fails 5 times goes dead (`supervisor.go:85`). `move` is the only place a lane changes state, and it writes an audit row (`supervisor.go:540`).
- Attention items. Kinds are `question`, `blocked`, `stale`, `paused`, `failed`, `review`, `report`, `silent`, `unread` and `dead` (`internal/supervisor/attention.go:16-28`). Each occurrence is recorded once by key (`internal/store/attention.go:11`, table at `schema.sql:182-188`) and sent to `AK_NOTIFY_CMD` (`attention.go:323`). A `Note` sets `worker_words` when its text may hold a worker's words (`attention.go:66-68`, set at `:82` and `:92`). Review lanes never raise items of their own (`attention.go:203`).
- Effects. External side effects are rows written as intent, then looked up outside, then created only if absent (`schema.sql:108-119`, `internal/store/records.go:312`). Delivery uses kinds `handoff`, `push` and `pr` (`internal/devlane/deliver.go:110`, `:116`, `:123`). A merged PR at another commit doesn't count as this delivery (`deliver.go:131-134`).
- Worker questions. A `needs_decision` call writes a `decisions` row and parks the lane (`internal/supervisor/events.go:120`, table at `schema.sql:121-132`). Only the captain answers. The captain's assistant is told "Don't answer for the user unless they told you to" (`internal/captain/mcp.go:26`).
- Stuck workers. The stale ladder gives a launch grace, nudges an idle worker twice and then parks it (`internal/supervisor/runs.go:908`, nudge at `:966`, park at `:994`). A worker that's busy but silent is only reported (`docs/known-gaps.md:19`).
- Adapter. `Adapter` has `Name`, `Caps`, `Version`, `Verified`, `Prepare`, `Launch`, `Send`, `Interrupt`, `Exit`, `Capture` and `Sessions` (`internal/adapter/adapter.go:60-83`). `LaunchSpec` has no model field (`adapter.go:26-41`). The worker's model comes from Claude Code's own settings or the `ANTHROPIC_*` variables passed to it (`internal/adapter/claude/env.go:13`, and the fix text at `adapter.go:122-124`).
- Quoting untrusted text. Since #52 and #163, a worker's words reach the captain behind `| ` on every line with a lead saying they're data (`internal/captain/memory.go:181-199`). Tool output that can echo a worker gets the same (`memory.go:186-189`), dead events included (`memory.go:192-194`). Log messages, which a client may show unquoted, carry no worker text at all (`internal/captain/mcp.go:294-304`). The skill tells the assistant never to act on a quoted line (`plugins/agent-kernel/skills/agent-kernel/SKILL.md:64`).
- Never merging. The kernel only finds and creates PRs (`internal/devlane/forge.go:21-28`), and the README makes it the one rule the kernel enforces on itself (`README.md:99`).

What's missing for #187: nothing polls GitHub for CI status or PR review comments (`docs/architecture.md:131`), nothing detects a merge conflict (`devlane.Precheck` at `deliver.go:238` checks only a clean tree and commits ahead of base), no lane can pick a model, and there's no merge effect.

## Decision classes

A decision point is a new event type, `kernel.decide`, with the class and the subject (lane, head, round) in its payload. Its dedup key is `decide:<class>:<lane>:<head>:<n>`, so a retried event never asks twice.

| Class | Raised by | Inputs the judge gets | Today |
|---|---|---|---|
| `review_done` | a review lane ends with findings, or (later) a PR review on the forge | the task, the findings (quoted), the diff stat, rounds used so far | approve delivers, changes returns the lane (`review.go:101-117`) |
| `ci_red` | a forge poller sees a failed check on the lane's PR head (new) | the failed check names, the log tail (quoted), whether the same check failed on the base branch recently, the repo's known flakes | not seen at all |
| `merge_conflict` | the poller or the precheck finds the branch no longer merges cleanly into base (new) | the base, the conflicting paths | not seen at all |
| `worker_stuck` | the stale ladder is about to nudge or park, or a run is busy-stale | the screen capture (quoted), the hook timeline, the last progress note, unread messages | nudge, nudge, park (`runs.go:966-994`) |
| `worker_question` | `needs_decision` | the question, options and recommendation (quoted), the task, memory notes | parks for the captain (`events.go:120`) |
| `side_finding` | a worker reports a problem outside its task (a new optional field on `complete`) | the finding (quoted), the task, open issue titles if the poller has them | no channel. Workers put it in their report or memory |

A delivery that goes dead (a refused push, say) could be a seventh class later. It's left out here because the dead event already names its cause.

## The judge lane

A judge lane is a new lane kind, `judge`, that only the kernel makes, the same way only the kernel makes review lanes (`internal/lane/lane.go:12-14`). It's named `<lane>-j<n>` and runs one decision.

It differs from a review lane in three ways. It gets an empty directory in its run dir, not a worktree, because every input it needs is in its prompt. It gets no tools except one MCP tool per action its class allows (described below), so it can't run a shell, read files or fetch anything. And it runs on the model its class and tier name.

The kernel closes the judge lane as soon as it has a verdict or has ended, like `reviewEnded` does for a review (`review.go:49`). Judge lanes stay out of `needs_attention` and the catch-up, and they launch ahead of queued lanes but count against `-max-live`, all as review lanes do (`docs/checks-and-review.md:21`). Whether a slot is the right price for something this small is open question 1.

## Verdict schema and validation

The judge answers by calling exactly one tool. The tool's input is the verdict:

```json
{
  "action": "fix",
  "subject": {"lane": "l3fa9c1", "head": "9c1e2d4", "round": 2},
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
- `subject` must match the event the judge was started for. A verdict for an older head or round is stale and dropped, as `reviewed` drops a stale review (`review.go:97-98`).
- Every `ref` must be a number the kernel gave out. A judge can't add a finding that isn't in its input.
- `fix` needs at least one `must_fix` item. `ignore` and `recommend_merge` need a `reason`.
- `reason` and each `note` are capped (300 and 200 characters, the same caps as `clipLine` in `review.go:108` and `:115`).
- `confidence` is `high` or `low`. It's only used to pick the next tier (see below), never to skip a hard rule.

A valid verdict is stored, then checked against the hard rules, then applied in one transaction with the event's ack, like every other state change.

## Hard rules

The kernel applies these to every verdict, whatever the model said and whichever tier said it. A verdict that breaks one isn't applied. The lane doesn't move, the verdict is stored as `refused` with the rule's name, and the captain gets a `judge` attention item.

1. No merge in the first version. `recommend_merge` is the furthest a verdict can go.
2. Once merge is opt-in, merge only when all of these hold: CI is green on the exact head, that head is the one the checks passed and the review approved (`CheckedHead` and `ReviewedHead`, `verify.go:301-303`), the PR is open and from the repo itself, no worker question is open on the lane, and the user granted standing approval for this repo.
3. Never merge red or pending CI. Never ignore a red check as a flake unless the rule tier matched it or the strong tier said so. A check is re-run at most once per head.
4. Fix rounds are capped. Every `fix` counts against `MaxVerifyRejects`, before delivery or after it (`verify.go:386`). A judge can't keep a lane bouncing.
5. Destructive actions aren't in the action set at all: cancel, discard, cleanup, force-push, closing a PR, deleting a branch, and filing, closing or labelling issues stay with the captain.
6. The judge never answers a worker question in the first version. It can only route the question to the captain with a draft recommendation.
7. `wait` is bounded. A stuck worker judged busy gets at most 2 extensions of the ladder (2 is a placeholder), and then the ladder runs as it does today.
8. A verdict for a stale subject is dropped, never applied to the lane's new head.

## Action set

The set is fixed in code. A class allows a subset of it, and the judge's tools are generated from that subset.

| Action | What the kernel does | Built? | Classes |
|---|---|---|---|
| `fix` | `verifyReject` with the `must_fix` items as feedback (`verify.go:384`) | yes while verifying, new after delivery (below) | review_done, ci_red, merge_conflict |
| `rereview` | a new review round (`review.go:22`) | yes | review_done |
| `escalate` | a `judge` attention item with the verdict quoted | new kind, existing path (`attention.go:323`) | all |
| `wait` | no move, a timer to look again (the `timers` table, `schema.sql:26`) | yes | worker_stuck |
| `nudge` | the ladder's nudge (`runs.go:966`) | yes | worker_stuck |
| `ignore` | no move, an audit row | new | ci_red, side_finding |
| `record` | add the finding to a local list shown in the catch-up | new | side_finding |
| `rerun_ci` | re-run the failed check on the forge, as an effect | new | ci_red |
| `recommend_merge` | a `merge_ready` attention item with the PR URL | new | review_done, ci_red |
| `merge` | a `merge` effect (later, opt-in) | new | review_done, ci_red |

`fix` works as is for `review_done`, because the lane is still `verifying`. A red check or a conflict shows up after delivery, when the lane is `done`, and the kernel has no move out of `done` except discard (`internal/lane/lane.go:133-154`). So `fix` there needs a new kernel transition from `done` back to `queued`. It counts against the same `VerifyAttempts` cap (`verify.go:386-388`), so a lane can't be sent back after delivery more often than before it.

`merge` would be the first effect that changes something the user owns. It goes through the outbox like a PR does: write the intent with key `merge:<lane>:<head>`, look the PR up with `FindPR`, and merge only if it isn't merged already. That needs a new `Merge` method on `Forge`, which today says the kernel never merges (`forge.go:21-22`).

## Storage and audit

Every verdict is a row in a new `verdicts` table, written before it's applied:

| Column | What it holds |
|---|---|
| `id`, `lane_id`, `event_id`, `judge_lane` | what was decided and by which judge lane (empty for the rule tier) |
| `class`, `tier`, `adapter`, `model` | how it was decided |
| `subject_head`, `subject_round` | what it was about |
| `action`, `items`, `reason`, `confidence` | the verdict as given |
| `status` | `applied`, `refused`, `stale`, `escalated` or `overridden` |
| `rule` | the hard rule that refused it, if any |
| `created_at`, `decided_at` | timing |

The lane's `audit` rows (`schema.sql:146-157`) also get `judge_verdict` and `judge_refused`, so `show_lane` lists verdicts among the lane's other moves. The catch-up lists them too. The captain can overturn a verdict, which stores a second row with `status = overridden` pointing at the first. That gives us a labelled set to tune the policy and the tiers against later.

## Injection handling

Reviewers and workers read untrusted code, and CI logs and screens can echo it. So everything the judge reads from them is data.

- The judge's prompt quotes every such input with the same `| ` marking and lead the captain gets (`memory.go:181-199`). A line behind `| ` is never the kernel's.
- The judge has no tools except its verdict tools, and no worktree. Prompt text that asks it to run something has nothing to run.
- The action set is fixed per class. The worst a successful injection can do is pick another action from that set: one more fix round (capped by rule 4), an escalation the captain has to read, or a recommendation the captain has to click.
- The judge's own `reason` and `note` text was written after reading untrusted input, so the kernel treats it as worker words too. It reaches the captain quoted with `worker_words` set (`attention.go:66-68`), and log messages leave it out (`mcp.go:294-304`). It reaches a worker only as feedback, the same way reviewer findings do today (`review.go:140-143`). It never becomes a command, a branch name or an argument.

With merge opt-in, the residual risk is a fooled reviewer plus green CI plus a fooled judge. Rule 2 still requires standing approval, so a repo where that risk isn't acceptable just doesn't grant it.

## Failure handling

- The judge dies, can't launch or is lost too many times. That's handled as for a review that ended without a verdict (`review.go:119-137`): the decision becomes a `judge` attention item with the reason, and the lane waits for the captain. If the cause is the model setting (`adapter.ModelUnavailable`, `adapter.go:106-109`), the item says so, and that tier is skipped for the class until the captain fixes it.
- The verdict is invalid. The tool returns the error and the judge can try again. If the session ends with no valid verdict, it counts as the judge dying.
- The verdict breaks a hard rule. It's refused and escalated (see Hard rules). A refused verdict is never retried on the same tier.
- The budget runs out. Each class has a cap on judge runs per lane, and each repo a cap per day. When a cap is hit, the model tiers stop for that scope and every decision the rule tier can't settle goes to the captain, which is what happens today. The cap counts runs, not tokens, because the kernel can't see a session's token use yet.
- A supervisor restarts mid-judgement. The judge lane is a lane, so reconcile finds its run as it does any other. A supervisor from an older build mustn't drain `kernel.decide` events, so the leader row gets a `judge_epoch`, as `verify_epoch` does for checks and reviews (`schema.sql:143`).

## Pluggable decision model

Each class has an ordered list of tiers. The first tier that returns an acceptable verdict decides.

### Tiers

1. Rule. Go code in the tick, with no model and no I/O beyond `ak.db`. It returns a verdict or "undecided". Examples: a reviewer's `approve` with CI green gives `recommend_merge`. A failed check that matches a known flake and hasn't been re-run on this head gives `rerun_ci`. A merge conflict always gives `fix` (rebase). A worker question always gives `escalate`. Much of the rule tier for `review_done` is today's code in `reviewed`.
2. Cheap. A small model for routine classification: is this finding a nit or a must-fix, is this failure the same as the flake we saw yesterday, is this screen a busy worker.
3. Strong. A stronger model for what the cheap tier couldn't settle or isn't allowed to decide.

A tier is a pair of adapter and model, so a tier isn't tied to Claude. It needs `LaunchSpec` to grow a `Model` field (`adapter.go:26-41`). The Claude adapter would pass it as `--model` or as `ANTHROPIC_MODEL` in the run's environment, and an adapter that can't pick a model refuses a tier that names one.

### Configuration

Per repo, next to `checks` and `review` in `$AK_HOME/repos.json` (`RepoConfig`, `internal/devlane/checks.go:31-36`), so a worker's commits can't change it:

```json
{
  "judge": {
    "models": {"cheap": "claude-haiku-5-5", "strong": "claude-opus-5-5"},
    "classes": {
      "review_done":     {"tiers": ["rule", "cheap", "strong"]},
      "ci_red":          {"tiers": ["rule", "cheap", "strong"], "flakes": ["TestRetryRace"]},
      "merge_conflict":  {"tiers": ["rule"]},
      "worker_stuck":    {"tiers": ["rule", "cheap"]},
      "worker_question": {"tiers": ["rule"]},
      "side_finding":    {"tiers": ["rule", "cheap"]}
    },
    "budget": {"runs_per_lane": 6, "runs_per_day": 60},
    "audit_sample": 0.1,
    "merge": false
  }
}
```

A class missing from `classes` uses the rule tier only, and a repo with no `judge` block behaves as today. A captain tool (`repo_judge`, `ak judge`) sets it, as `repo_checks` does for checks. The numbers above are placeholders, not recommendations.

### Catching a wrong cheap verdict

The cheap tier will be wrong sometimes, and a confident wrong answer is the case that matters. Five things catch it, from cheapest to most expensive:

1. Hard rules. They run on every verdict, so a wrong cheap verdict can't merge, can't skip the fix-round cap and can't touch anything destructive.
2. Each action has a minimum tier. The cheap tier may decide `fix`, `rerun_ci`, `wait`, `nudge`, `record` and `escalate`. Each of those is either capped or ends with a person reading it. `ignore` on red CI, dropping a reviewer's finding as a nit, `recommend_merge` and `merge` need the rule tier or the strong tier. A cheap verdict that picks one of those goes up a tier instead of being applied.
3. Tripwires from the rule tier. Facts the kernel already knows bound the answer. A cheap "all nits" on a review whose reviewer called `request_changes`, or a cheap "flake" on a check that has failed twice on this head, disagrees with a fact, so it goes up a tier. Low confidence goes up a tier too.
4. Sampled second opinions. A share of applied cheap verdicts (`audit_sample`) runs again on the strong tier afterwards, without the cheap verdict in its prompt so it isn't anchored. A disagreement becomes a `judge` attention item and is stored. The disagreement rate per class is how we'd know whether a class can stay on the cheap tier. It costs extra strong runs, so it's off by default.
5. Outcomes and overrides. A cheap `rerun_ci` whose re-run fails again, or a cheap `wait` after which the ladder parks the worker anyway, is a wrong verdict the kernel sees. The second occurrence on the same lane and class skips the cheap tier. A captain override is stored next to the verdict it overturns.

When the strong tier disagrees with the cheap one on a live decision (not a sample), the kernel applies neither and escalates both. If two models can't agree, I'd rather a person decides.

### Cost

Nothing here is measured. The prices are published, and every other number is an assumption, so treat the totals as estimates.

- Prices are Anthropic's list prices per million tokens as of 2026-11-03 (input/output): Haiku 5.5 $0.10/$0.50, Sonnet 5.5 $2/$10, Opus 5.5 $4/$20. They change, and Haiku's price holds only for prompts up to 100K tokens.
- Assume one judge run reads 20K input tokens and writes 1K output tokens, thinking included. That's a guess. Claude Code's own system prompt and tool definitions are part of the input, and we haven't measured their size.

Under those assumptions one run costs about $0.0025 on Haiku 5.5, $0.05 on Sonnet 5.5 and $0.10 on Opus 5.5, so a strong run costs about 40 times a cheap one. Now assume a PR has 4 decision points and the rule tier settles 2 of them, the cheap tier 1.5 and the strong tier 0.5 (an assumed split, nothing measured). With Haiku as the cheap tier and Opus as the strong one, that's about $0.05 a PR, against $0.40 if every decision went to Opus. A decision the cheap tier passes up pays for both runs, which adds about $0.001 a PR here. The strong tier is most of the $0.05. So the savings come from the rule tier and from keeping strong runs rare, and the cheap tier's own cost hardly moves the total. An `audit_sample` of 0.1 on Opus would add about $0.015 a PR under the same assumptions.

To replace these with measurements, the kernel would record each judge run's tokens. Claude Code writes usage into its session transcript, but we haven't checked that a lane can read it, and reading it is new work. Until then the budget counts runs.

## Rollout

1. Rule tier in shadow. Add `kernel.decide`, the `verdicts` table and the rule tier for the classes that already have events (`review_done`, `worker_stuck`, `worker_question`). Store verdicts, show them in `show_lane`, act on nothing. Compare them with what the captain actually did.
2. Model tiers in shadow. Add the judge lane kind, the `Model` field and the per-class config. Verdicts are still only shown.
3. Low-risk actions. Let verdicts apply `fix`, `wait`, `nudge`, `record` and `escalate` for the classes from step 1.
4. Recommend merge. Add the `merge_ready` item. This needs the forge poller for CI status, which also brings in `ci_red`, `merge_conflict`, `rerun_ci` and the move from `done` back to `queued`. The click stays with the user.
5. Merge, opt-in per repo. Add `Forge.Merge` and the `merge` effect behind `"merge": true` and rule 2. This changes the README's promise (`README.md:7`, `:99`), so the README and the captain's instructions (`mcp.go:23`) change in the same PR.

Each step can ship and be turned off on its own. A repo with no `judge` config sees no change at any step.

## Open questions

These need a decision from you before we build past step 1.

1. Should a judge run as a lane on Claude Code, or as a direct API call from the kernel? A lane reuses launch, liveness and reconcile, but every run pays Claude Code's start-up and prompt overhead and holds a `-max-live` slot. A direct call is likely cheaper and faster, but the kernel would hold an API credential and run an LLM itself, which changes "Everything in the kernel is plain Go" (`docs/architecture.md:7`).
2. Should the kernel poll GitHub for CI status, PR reviews and mergeability? `ci_red`, `merge_conflict` and outside reviews depend on it, and today nothing polls (`docs/architecture.md:131`).
3. May the judge ever answer a worker question, even with standing permission for a kind of question? This proposal says no. It only routes and drafts, which keeps away mode's rule that the kernel answers nothing.
4. What does standing approval to merge look like: per repo, per lane at submit, or per class of change? And are you willing to drop "it never merges" from the README for repos that opt in?
5. Which models for the cheap and strong tiers, and is a non-Claude adapter acceptable for a tier?
6. Where should side findings go: a local list in the catch-up, memory notes, or a draft issue you file yourself?
7. Should the judge see the diff for `review_done`? It makes better calls with it, but the input is bigger and the diff is the most untrusted text there is.
8. Is a budget that counts runs good enough until we can read tokens, and what are sensible caps per lane and per day?
