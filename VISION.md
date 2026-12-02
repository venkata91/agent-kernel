# Vision

`agent-kernel` exists so one person can hand long-running coding work to background agents without losing control of it.
The user still owns the calls that matter: what merges, what gets deleted and what leaves the machine.
It's for a developer who already works in a chat assistant (Claude Code or Copilot CLI) and wants several workers going at once, without babysitting terminals.
A task in plain words becomes a lane.
Each lane gets a worktree, a worker and the repo's checks, and it ends in a branch or PR the user reviews.
The kernel owns exactly one thing: the bookkeeping between the user and their workers, kept durable and accurate.

Parts of this aren't built yet, like gated merging ([#205](https://github.com/venkata91/agent-kernel/issues/205)), running unsandboxed with a warning ([#206](https://github.com/venkata91/agent-kernel/issues/206)), remote workers pushing their own branch ([#207](https://github.com/venkata91/agent-kernel/issues/207)), lanes that stay open after the PR ([#210](https://github.com/venkata91/agent-kernel/issues/210)) and a stalled lane never blocking the others ([#209](https://github.com/venkata91/agent-kernel/issues/209)).
Wherever this file and the code or `docs/` disagree, the code and `docs/` say what the kernel does today. Build to them unless the task is to change that behavior, and this rule wins over the accept/resist test below.

## The user sets the bar, and the kernel merges only behind it

The kernel never merges by default.
It merges a PR only in a repo where the user turned on standing approval, and only when every hard gate holds on the exact head.
The gates are green CI from required or pinned checks, an approval from the kernel's reviewer with no blocking finding, no changes request outstanding from anyone with write access, and a PR that still matches what the lane delivered.
A model can recommend a merge but can't make one.
A judge's verdict can't stand in for the reviewer's approval or override a blocking finding.
The approval itself lives where a worker can't write it, so merging waits until the sandbox (or another store) puts it out of a worker's reach.
Every merge is recorded with the head it merged and the gates it passed, so the user can audit it or revert it.
Discarding work, closing PRs, deleting branches and anything else that deletes the user's data stay with the user, even when a model recommends them.
The kernel cleans up only scratch state it made for itself, like a review lane's worktree and branch.

A dev lane can stay open after its PR.
Its worker keeps addressing review comments and red CI until CI is green and no new comments come in.
If the user sets an allowlist of reviewer handles, only those reviewers' comments reach the worker.
When the kernel can't do something safely, it refuses with advice and leaves the state as it was instead of forcing it.
Past delivering the lane's own branch or PR and replying on that PR's review threads, nothing outward-facing happens just because a worker said so.
A side finding goes on a local list, the user decides what to do with it on their next turn, and the kernel remembers that choice for next time.

## Hybrid supervision: rules first, models where the rules run out

The supervisor is a Go program.
It decides every unambiguous case from hooks and process checks, with no model call.
A model runs only where the rules can't settle a case, and its job there is to steer the worker better or to recommend a call the kernel then gates.
It returns a typed verdict, which the kernel checks against hard rules before acting on it.
If the decision is still ambiguous after that, it goes to the user.
Every model-driven step ships in shadow first.
When a verdict is refused, late or missing, the kernel falls back to the rule path.
Cost claims are measured, or marked as estimates.

## Worker text is data

Anything a worker, reviewer or repo writes is untrusted input, both to the kernel and to the user's chat.
It reaches the user quoted.
The kernel's advice and its `next:` lines come only from words the kernel wrote.
A worker's note reaches later workers only after the user confirms it, and the kernel refuses or archives notes that hold secrets.
The kernel's own git calls never run code a worker planted in the worktree.

## Durable and crash-safe

Every lane lives in SQLite.
It survives a supervisor restart, a crash in the middle of a push, or a network call that stalls.
Delivery is idempotent, so a retry finds the PR it already opened instead of opening a second one.
One stalled lane never blocks the others.

## Small, and upfront about gaps

`ak` is one static Go binary with one SQLite database, and with the plugin installed the user never has to run an `ak` command.
Chat is the main interface.
A local dashboard is welcome as a second place to see the same state and act on it, answering questions and discarding lanes included.
Where the host can't enforce a sandbox, the worker runs unsandboxed with no extra opt-in, and the kernel says so plainly everywhere the user looks.
New worker adapters can ship as experimental, tested against fakes, and they say so until they've run against the real tool.
Every fix comes with a test that fails without it.
Docs get corrected to match the code.
Errors use the kernel's own words and point at the next thing the user can do.

## Scope

agent-kernel isn't a CI system, a code review bot or a merge queue.
The kernel and its state run on the user's machine.
Workers run there too, or on a remote machine or cloud sandbox the kernel tracks.
A remote worker may push its branch and open its PR itself, with a token scoped to that one repo.
It's a kernel with applications on top, and the applications live in this repo: software development today, the daily feeds next.
Every application uses the kernel's lanes instead of supervising its own work.
Agent swarms are out of scope for now.
If swarms come back, swarm workers that act on each other's words and open PRs need a GitHub identity of their own, like a bot or a burner account, never the user's.
Windows is out of scope too.

A change aligns when it moves unambiguous bookkeeping into deterministic code, keeps worker text quoted to the user, survives a restart at every external call, delivers only the lane's own branch or PR (and replies on its review threads), merges only behind the user's gates, and leaves every other outward-facing action (other comments, issues, closing PRs) with the user.
A change should be resisted when it lets the kernel merge without standing approval or past a failed gate, lets it delete the user's data on its own, lets worker words shape the kernel's advice, spends a model call on a case a rule decides, or hides a missing safeguard from the user.
