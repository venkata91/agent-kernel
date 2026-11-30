# Judge lane

A design proposal for [#187](https://github.com/venkata91/agent-kernel/issues/187). None of it is built.

Some events don't fit the kernel's written rules, and today a person (or an LLM supervisor such as firstmate) has to read prose and decide what happens next. A review on the PR says "nothing blocking, 2 should-fix, 11 nits". A PR goes red on a test that's known to flake. A worker flagged as stuck is in fact busy with the message it was just sent. This proposal moves those calls into a short-lived judge lane that returns a typed verdict. The kernel checks every verdict against hard rules before it acts on it, and when a decision doesn't resolve, it falls back to what it does today.

Review already works this way: a fresh worker gives a typed verdict, and the kernel decides what that verdict may do. Most of these calls are small, so the judge's model is set per decision class. A deterministic rule goes first, a cheap model takes the routine cases, and a stronger model sees only the odd ones.

## What exists today

The pieces below are built and the judge reuses them. Paths are relative to the repo root.

- Review lane. When review is on, the kernel starts a lane `<lane>-r<round>` at the commit under review (`internal/supervisor/review.go:22`, user docs in `docs/checks-and-review.md`). The reviewer has four tools: `progress`, `approve`, `request_changes` and `blocked` (`internal/worker/mcp.go:88-101`). Its brief tells it to report only findings it would block the change on (`internal/devlane/brief.go:121`). `worker.validate` refuses an unknown verdict or `changes` without findings (`internal/worker/worker.go:106-108`), and only a reviewer may give a verdict (`:143`). When the review lane ends, `reviewed` drops a stale review (`review.go:97-98`), delivers on approve (`:101-112`), returns the lane on changes (`:113-117`), and fails the lane when the review ended with no verdict (`:119-137`).
- Return to the worker. `verifyReject` sends a verifying lane back to its worker with feedback up to `MaxVerifyRejects` (default 2), then fails it (`internal/supervisor/verify.go:384-397`, cap at `:386`, default at `internal/supervisor/supervisor.go:84`). Failed checks (`verify.go:451-453`), a delivery precheck reject (`:205-207`) and a review asking for changes all go through it. Checks that couldn't run fail the lane at once instead (`:432-450`). Which step runs next is decided in `deliver` (`:293`), and a review runs whenever `ReviewedHead` isn't the head being delivered (`:303`).
- Events. Everything that changes state is a row in `events` with a unique `dedup_key` (`internal/store/schema.sql:4-23`). Sources are only `captain`, `worker`, `hook`, `timer` and `kernel` (`schema.sql:6`). An event that fails 5 times goes dead (`supervisor.go:85`). `move` is the only place a lane changes state, and it writes an audit row (`supervisor.go:540`).
- Attention items. Kinds are `question`, `blocked`, `stale`, `paused`, `failed`, `review`, `report`, `silent`, `unread` and `dead` (`internal/supervisor/attention.go:16-28`). Each occurrence is recorded once by key (`internal/store/attention.go:11`, table at `schema.sql:182-188`) and sent to `AK_NOTIFY_CMD` (`attention.go:323`). A `Note` sets `worker_words` when its text may hold a worker's words (`attention.go:66-68`, set at `:82` and `:92`). Review lanes never raise items of their own (`attention.go:203`).
- Effects. External side effects are rows written as intent, then looked up outside, then created only if absent (`schema.sql:108-119`, `internal/store/records.go:312`). Delivery uses kinds `handoff`, `push` and `pr` (`internal/devlane/deliver.go:110`, `:116`, `:123`). A merged PR at another commit doesn't count as this delivery (`deliver.go:131-134`).
- Worker questions. A `needs_decision` call writes a `decisions` row and parks the lane (`internal/supervisor/events.go:120`, table at `schema.sql:121-132`). Only the captain answers. The captain's assistant is told "Don't answer for the user unless they told you to" (`internal/captain/mcp.go:26`).
- Stuck workers. The stale ladder gives a launch grace, nudges an idle worker twice and then parks it (`internal/supervisor/runs.go:908`, nudge at `:966`, park at `:994`). A worker that's busy but silent is only reported (`docs/known-gaps.md:19`).
- Launch slots. Every run that hasn't ended holds one of the `-max-live` slots (default 2), and nothing launches while they're all taken (`runs.go:294`, `:304`, default at `cmd/ak/main.go:268`). A stuck worker still holds its slot.
- Adapter. `Adapter` has `Name`, `Caps`, `Version`, `Verified`, `Prepare`, `Launch`, `Send`, `Interrupt`, `Exit`, `Capture` and `Sessions` (`internal/adapter/adapter.go:60-83`). `LaunchSpec` has no model field (`adapter.go:26-41`). The worker's model comes from Claude Code's own settings or the `ANTHROPIC_*` variables passed to it (`internal/adapter/claude/env.go:13`, and the fix text at `adapter.go:122-124`).
- Quoting untrusted text. Since #52 and #163, a worker's words reach the captain behind `| ` on every line with a lead saying they're data (`internal/captain/memory.go:181-199`). Tool output that can echo a worker gets the same (`memory.go:186-189`), dead events included (`memory.go:192-194`). Log messages, which a client may show unquoted, carry no worker text at all (`internal/captain/mcp.go:294-304`). The skill tells the assistant never to act on a quoted line (`plugins/agent-kernel/skills/agent-kernel/SKILL.md:64`).
- Never merging. The kernel only finds and creates PRs (`internal/devlane/forge.go:21-28`), and the README makes it the one rule the kernel enforces on itself (`README.md:99`). The same paragraph says there's no credential boundary yet: nothing stops a worker from writing to `ak.db`.

What's missing for #187: nothing polls GitHub for CI status or PR review comments (`docs/architecture.md:131`), nothing detects a merge conflict (`devlane.Precheck` at `deliver.go:238` checks only a clean tree and commits ahead of base), no lane can pick a model, and there's no merge effect.

## Decision classes

A decision point is a new event type, `kernel.decide`. Its payload carries the class, the lane, the head and an occurrence: a value taken from the event that raised it, so a retry of that event carries the same one. Its dedup key is `decide:<class>:<lane>:<occurrence>`, so a retried event never asks twice.

| Class | Raised by | Occurrence | Inputs the judge gets | Today |
|---|---|---|---|---|
| `review_done` | a review lane ends with `request_changes`, or (step 4) a changes-requested review on the forge | the review lane, or the forge review's id | the task, the findings with their severities (quoted), the diff stat, rounds used so far | changes returns the lane (`review.go:113-117`) |
| `ci_red` | the forge poller sees a failed check on the lane's PR head (new) | the head and the failed check run's id | the failed check names, the log tail (quoted), whether the same check failed on the base branch recently, the repo's known flakes | not seen at all |
| `ci_green` | the poller sees every check pass on the delivered head of an open PR (new) | the head | the check results, the PR's forge reviews (quoted), whether the head is the one the kernel's review approved | not seen at all |
| `merge_conflict` | the poller or the precheck finds the branch no longer merges cleanly into base (new) | the head and the base commit | the base, the conflicting paths | not seen at all |
| `worker_stuck` | the stale ladder is about to nudge or park, or a run is busy-stale | the run and the ladder step | the screen capture (quoted), the hook timeline, the last progress note, unread messages | nudge, nudge, park (`runs.go:966-994`) |
| `worker_question` | `needs_decision` | the decision's id | the question, options and recommendation (quoted), the task, memory notes | parks for the captain (`events.go:120`) |
| `side_finding` | a worker reports a problem outside its task (a new optional field on `complete`) | the run and the finding's index | the finding (quoted), the task, open issue titles if the poller has them | no channel. Workers put it in their report or memory |

An `approve` from the kernel's reviewer raises nothing. The lane delivers as it does today, and the merge question comes later, from `ci_green`, once there's a PR and CI to look at.

`review_done` needs the reviewer to say how much each finding matters. Today it can't: its brief says to report only blockers (`brief.go:121`), so every finding it sends is one it would block on. When the judge is on for a repo, the reviewer brief changes. Each finding carries a severity (`blocking`, `should_fix` or `nit`), and `request_changes` is allowed with non-blocking findings. Without the judge, the brief stays as it is. Overruling a finding the reviewer marked `blocking` is the strong tier's call only (see Catching a wrong cheap verdict).

A delivery that goes dead (a refused push, say) could be an eighth class later. It's left out here because the dead event already names its cause.

## The judge lane

A judge lane is a new lane kind, `judge`, that only the kernel makes, the same way only the kernel makes review lanes (`internal/lane/lane.go:12-14`). It's named `<lane>-j<n>` and runs one decision.

It differs from a review lane in three ways. It gets an empty directory in its run dir, not a worktree, because every input it needs is in its prompt. It gets no tools except one MCP tool per action its class allows (described below), so it can't run a shell, read files or fetch anything. And it runs on the model its class and tier name.

When a judge lane ends, the kernel raises an event for the lane it judged, as `reviewEnded` does for a review (`review.go:49`). Handling that event closes the judge lane, the way `reviewed` closes a review lane through `dropReview` (`review.go:72-93`, `:162`). Judge lanes stay out of `needs_attention` and the catch-up, and they launch ahead of queued lanes but count against `-max-live`, all as review lanes do (`docs/checks-and-review.md:21`).

Every decision has a deadline (2 minutes is a placeholder). Past it, the class's fallback applies (see Failure handling), and a verdict that arrives later is stored as `late` and never applied. The deadline matters most for `worker_stuck`. The ladder holds its nudge or park until the verdict or the deadline, whichever comes first. A stuck worker still holds its slot, so with `-max-live 1`, or with both default slots held by stuck or slow workers, the judge can't launch at all. The deadline turns that into a short delay before today's ladder runs, never a lane that stays stuck. Open question 1 asks whether judge lanes should skip `-max-live` instead.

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

The kernel applies these to every verdict, whatever the model said and whichever tier said it. A verdict that breaks one isn't applied. It's stored as `refused` with the rule's name, and the class's fallback applies (see Failure handling).

1. No merge in the first version. `recommend_merge` is the furthest a verdict can go.
2. Once merge is opt-in, merge only when all of these hold: CI is green on the exact head, that head is the one the checks passed and the review approved (`CheckedHead` and `ReviewedHead`, `verify.go:301-303`), the PR is open and from the repo itself, no worker question is open on the lane, and the user granted standing approval for this repo, stored where a worker can't write it (see Injection handling).
3. Never merge red or pending CI. Never ignore a red check as a flake unless the rule tier matched it or the strong tier said so. A check is re-run at most once per head.
4. Fix rounds are capped. Every `fix` counts against `MaxVerifyRejects`, before delivery or after it (`verify.go:386`). Before delivery, a `fix` past the cap fails the lane as today (`verify.go:393-396`). After delivery there's no move from `done` to `failed`, so a `fix` past the cap is refused and the lane stays `done` with its PR.
5. A head gets at most one `rereview`. A judge can't keep a lane bouncing between fix rounds or reviewers.
6. Destructive actions aren't in the action set at all: cancel, discard, cleanup, force-push, closing a PR, deleting a branch, and filing, closing or labelling issues stay with the captain.
7. The judge never answers a worker question. It can only draft a recommendation for the captain.
8. `wait` is bounded. A stuck worker judged busy gets at most 2 extensions of the ladder (2 is a placeholder), and then the ladder runs as it does today.
9. A verdict for a stale subject, or one past its deadline, is never applied.

## Action set

The set is fixed in code. A class allows a subset of it, and the judge's tools are generated from that subset. The rule tier may pick any action its class allows, since it's code we review. A model tier below an action's lowest tier passes the decision up instead of applying it.

| Action | What the kernel does | Built? | Classes | Lowest model tier |
|---|---|---|---|---|
| `fix` | `verifyReject` with the `must_fix` items as feedback (`verify.go:384`) | yes while verifying, new after delivery (below) | review_done, ci_red, merge_conflict | cheap |
| `proceed` | treat the review as approved and deliver, as `reviewed` does on approve (`review.go:101-112`) | yes | review_done | strong |
| `rereview` | a new review round on the same head (`review.go:22`) | yes | review_done | strong |
| `escalate` | an attention item with the verdict quoted (below) | new kind, existing path (`attention.go:323`) | all | cheap |
| `wait` | no move, a timer to look again (the `timers` table, `schema.sql:26`) | yes | worker_stuck | cheap |
| `nudge` | the ladder's nudge (`runs.go:966`) | yes | worker_stuck | cheap |
| `ignore` | no move, an audit row | new | ci_red, side_finding | strong for ci_red, cheap for side_finding |
| `record` | add the finding to a local list shown in the catch-up | new | side_finding | cheap |
| `rerun_ci` | re-run the failed check on the forge, as an effect | new | ci_red | cheap |
| `recommend_merge` | a `merge_ready` attention item with the PR URL | new | ci_green | strong |
| `merge` | a `merge` effect (step 5, opt-in) | new | ci_green | strong |

`escalate` raises a new `judge` attention item, except where an item for the same thing already exists. A worker question already raises a `question` item, so the judge's draft is attached to that item, quoted, and no second item appears.

`fix` works as is for `review_done`, because the lane is still `verifying`. A red check or a conflict shows up after delivery, when the lane is `done`. The kernel has no move out of `done` except discard (`internal/lane/lane.go:133-154`), and the captain also has `cleanup`, which closes the lane and removes its worktree (`lane.go:142`, `docs/attention.md:38`). So `fix` after delivery needs a new kernel transition from `done` back to `queued`, and it needs the worktree. For a lane that's already `closed`, `ci_red` and `merge_conflict` can't `fix`, and they escalate with the PR URL instead.

`merge` would be the first effect that changes something the user owns. It goes through the outbox like a PR does: write the intent with key `merge:<lane>:<head>`, look the PR up with `FindPR`, and merge only if it isn't merged already. That needs a new `Merge` method on `Forge`, which today says the kernel never merges (`forge.go:21-22`).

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

The lane's `audit` rows (`schema.sql:146-157`) also get `judge_verdict` and `judge_refused`, so `show_lane` lists verdicts among the lane's other moves. The catch-up lists them too. The captain can mark a verdict wrong with a new `override_verdict` tool. That stores a second row with `status = overridden` pointing at the first. It doesn't undo what was applied, but it feeds the outcome check under Catching a wrong cheap verdict, and it gives us a labelled set to tune the policy and the tiers against later.

## Injection handling

Reviewers and workers read untrusted code, and CI logs, screens and forge reviews can echo it. So everything the judge reads from them is data.

- The judge's prompt quotes every such input with the same `| ` marking and lead the captain gets (`memory.go:181-199`). A line behind `| ` is never the kernel's.
- The judge has no tools except its verdict tools, and no worktree. Prompt text that asks it to run something has nothing to run.
- The action set is fixed per class. The worst a successful injection can do is pick another action from that set: one more fix round (capped by rule 4), one more review of the same head (rule 5, and only from the strong tier), an escalation the captain has to read, or a recommendation the captain has to click.
- The judge's own `reason` and `note` text was written after reading untrusted input, so the kernel treats it as worker words too. It reaches the captain quoted with `worker_words` set (`attention.go:66-68`), and log messages leave it out (`mcp.go:294-304`). It reaches a worker only as feedback, the same way reviewer findings do today (`review.go:140-143`). It never becomes a command, a branch name or an argument.

With merge opted in, the remaining risk through the judge is a fooled reviewer plus green CI plus a fooled judge. But the opt-in itself is only as strong as the credential boundary, and there isn't one yet. Workers run as the user with `--dangerously-skip-permissions`, and nothing stops one from writing to `ak.db` (`README.md:99`) or to `$AK_HOME/repos.json`. A dev worker that reads injected text could set `"merge": true` itself, with no judge fooled at all. So step 5 waits until standing approval lives somewhere a worker can't write. That's either the sandbox work in https://github.com/venkata91/agent-kernel/pull/88 or a store outside the worker's reach.

## Failure handling

Every class has a fallback: what the kernel does today for that event. When a decision doesn't resolve, the kernel applies the fallback and raises a `judge` item saying why (or attaches the reason to the existing item, as `escalate` does). The lane always ends up in a state today's captain tools already handle, so a `judge` item needs no new tool to resolve.

| Class | Lane state | Fallback |
|---|---|---|
| `review_done` | `verifying` | the reviewer's `request_changes` returns the lane, as today (`review.go:113-117`) |
| `ci_red`, `ci_green`, `merge_conflict` | `done` or `closed` | nothing moves. The item carries the PR URL, and the user handles the PR as today |
| `worker_stuck` | `running` | the ladder's next step, nudge or park (`runs.go:966-994`) |
| `worker_question` | `parked` | the question waits for the captain, as today (`events.go:120`) |
| `side_finding` | any | the finding stays in its verdict row and the catch-up |

A decision falls back in each of these cases:

- The judge dies, can't launch or is lost too many times. If the cause is the model setting (`adapter.ModelUnavailable`, `adapter.go:106-109`), the item says so, and that tier is skipped for the class until `repo_judge` changes that tier's model.
- The verdict is invalid. The tool returns the error and the judge can try again. If the session ends with no valid verdict, it counts as the judge dying.
- The verdict breaks a hard rule. It's stored as `refused`. A refused verdict is never retried on the same tier.
- The deadline passes with no verdict.
- Every tier in the class's list returns "undecided" or passes up.
- The budget runs out. Each class has a cap on judge runs per lane, and each repo a cap per day. A `rereview` counts against the lane's cap too, since it starts a full reviewer session. When a cap is hit, the model tiers stop for that scope. The cap counts runs, not tokens, because the kernel can't see a session's token use yet.

A supervisor restarting mid-judgement isn't a failure. The judge lane is a lane, so reconcile finds its run as it does any other. A supervisor from an older build mustn't drain `kernel.decide` events or reconcile a judge lane it doesn't understand. So the leader row gets a `judge_epoch`, and its guard checks for live lanes with `pack = 'judge'` and pending `kernel.decide` events, the way `verifyGuard` checks `pack = 'review'` and `kernel.reviewed` (`internal/store/store.go:185-189`, `schema.sql:143`).

## Pluggable decision model

Each class has an ordered list of tiers. The first tier that returns an acceptable verdict decides.

### Tiers

1. Rule. Go code in the tick, with no model and no I/O beyond `ak.db`. It returns a verdict or "undecided". For `review_done`, every finding marked `blocking` gives `fix` (today's behaviour), and every finding marked `nit` gives `proceed`. A mix is undecided. A failed check that matches a known flake and hasn't been re-run on this head gives `rerun_ci`. A merge conflict gives `fix` (rebase) while the lane is under the cap and still has its worktree, and `escalate` otherwise. For `ci_green`, a head the kernel's review approved, with no forge review asking for changes, gives `recommend_merge`. The rule tier never decides a worker question, so the question passes to a model tier if there is one.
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
2. Each action has a lowest model tier (the last column of the Action set table). The cheap tier may decide `fix`, `rerun_ci`, `wait`, `nudge`, `record`, `escalate`, and `ignore` for a side finding. Each of those is either capped or ends with a person reading it. `proceed` (which overrules a reviewer), `rereview`, `ignore` on red CI, `recommend_merge` and `merge` need the rule tier or the strong tier. A cheap verdict that picks one of those is stored as `passed_up` and goes to the next tier instead of being applied.
3. Tripwires from the rule tier. Facts the kernel already knows bound the answer. A cheap `nit` on a finding the reviewer marked `blocking`, or a cheap "flake" on a check that has failed twice on this head, disagrees with a fact, so it goes up a tier. Low confidence goes up a tier too.
4. Sampled second opinions. A share of applied cheap verdicts (`audit_sample`) runs again on the strong tier afterwards, without the cheap verdict in its prompt so it isn't anchored. A disagreement becomes a `judge` attention item and is stored. The disagreement rate per class is how we'd know whether a class can stay on the cheap tier. It costs extra strong runs, so it's off by default.
5. Outcomes and overrides. A cheap `rerun_ci` whose re-run fails again, a cheap `wait` after which the ladder parks the worker anyway, or a verdict the captain marks wrong with `override_verdict`, is a wrong verdict the kernel sees. The second occurrence on the same lane and class skips the cheap tier.

When the strong tier disagrees with the cheap one on a live decision (not a sample), the kernel applies neither and falls back. If two models can't agree, I'd rather a person decides.

### Cost

Nothing here is measured. The prices are published, and every other number is an assumption, so treat the totals as estimates.

- Prices are Anthropic's list prices per million tokens as of 2026-11-03 (input/output): Haiku 5.5 $0.10/$0.50, Sonnet 5.5 $2/$10, Opus 5.5 $4/$20. They change, and Haiku's price holds only for prompts up to 100K tokens.
- Assume one judge run reads 20K input tokens and writes 1K output tokens, thinking included. That's a guess. Claude Code's own system prompt and tool definitions are part of the input, and we haven't measured their size.

Under those assumptions one run costs about $0.0025 on Haiku 5.5, $0.05 on Sonnet 5.5 and $0.10 on Opus 5.5, so a strong run costs about 40 times a cheap one. Now assume a PR has 4 decision points and the rule tier settles 2 of them, the cheap tier 1.5 and the strong tier 0.5 (an assumed split, nothing measured). With Haiku as the cheap tier and Opus as the strong one, that's about $0.05 a PR, against $0.40 if every decision went to Opus. A decision the cheap tier passes up pays for both runs, which adds about $0.001 a PR here. The strong tier is most of the $0.05. So the savings come from the rule tier and from keeping strong runs rare, and the cheap tier's own cost hardly moves the total. An `audit_sample` of 0.1 on Opus would add about $0.015 a PR under the same assumptions. A `rereview` costs a full reviewer session on top, which these figures leave out.

To replace these with measurements, the kernel would record each judge run's tokens. Claude Code writes usage into its session transcript, but we haven't checked that a lane can read it, and reading it is new work. Until then the budget counts runs.

## Rollout

1. Rule tier in shadow. Add `kernel.decide`, the `verdicts` table, deadlines, fallbacks and the rule tier for the classes that already have events (`review_done`, `worker_stuck`, `worker_question`). Store verdicts as `shadow`, show them in `show_lane`, act on nothing. Compare them with what the captain actually did.
2. Model tiers in shadow. Add the judge lane kind, `judge_epoch`, the `Model` field, the per-class config and the reviewer brief with severities for repos that turn the judge on. Verdicts are still only shown.
3. Low-risk actions. Let verdicts apply `fix`, `proceed`, `rereview`, `wait`, `nudge` and `escalate` for the classes from step 1. Add `side_finding`, its new optional field on `complete`, and `record` and `ignore` for it.
4. The forge poller. It brings in `ci_red`, `ci_green`, `merge_conflict` and forge reviews for `review_done`, plus `rerun_ci`, `fix` after delivery (the move from `done` back to `queued`) and `recommend_merge` with its `merge_ready` item. The click stays with the user.
5. Merge, opt-in per repo. Add `Forge.Merge` and the `merge` effect behind `"merge": true` and rule 2. This waits until standing approval is stored where a worker can't write it (see Injection handling). It changes the promise that the kernel never merges, so the same PR updates every place that makes it: `README.md:7` and `:99`, `internal/devlane/forge.go:21-22`, `internal/devlane/deliver.go:12`, `internal/captain/mcp.go:23` and `:163`, `internal/captain/service.go:541`, `:544` and `:553`, `cmd/ak/main.go:622`, `plugins/agent-kernel/skills/agent-kernel/SKILL.md:8`, `docs/architecture.md:74` and `docs/usage.md:11`.

Each step can ship and be turned off on its own. A repo with no `judge` config sees no change at any step.

## Open questions

These need a decision from you before we build past step 1.

1. Should a judge run as a lane on Claude Code, or as a direct API call from the kernel? A lane reuses launch, liveness and reconcile, but every run pays Claude Code's start-up and prompt overhead and holds a `-max-live` slot. If it stays a lane, should judge lanes skip `-max-live`, since they hold no worktree and run one decision? A direct call is likely cheaper and faster, but the kernel would hold an API credential and run an LLM itself, which changes "Everything in the kernel is plain Go" (`docs/architecture.md:7`).
2. Should the kernel poll GitHub for CI status, PR reviews and mergeability? `ci_red`, `ci_green`, `merge_conflict` and outside reviews depend on it, and today nothing polls (`docs/architecture.md:131`).
3. May the judge ever answer a worker question, even with standing permission for a kind of question? This proposal says no. It only drafts, which keeps away mode's rule that the kernel answers nothing.
4. What does standing approval to merge look like: per repo, per lane at submit, or per class of change? Where should it be stored so a worker can't grant it? And are you willing to drop "it never merges" from the README for repos that opt in?
5. Which models for the cheap and strong tiers, and is a non-Claude adapter acceptable for a tier?
6. Where should side findings go: a local list in the catch-up, memory notes, or a draft issue you file yourself?
7. Should the judge see the diff for `review_done`? It makes better calls with it, but the input is bigger and the diff is the most untrusted text there is.
8. Is a budget that counts runs good enough until we can read tokens, and what are sensible caps per lane and per day?
