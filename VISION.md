# Vision

`agent-kernel` exists so that one person can hand long-running coding work to background agents and stay in charge of every decision that matters.
It serves a developer who already works in a chat assistant (Claude Code or Copilot CLI) and wants several workers going at once without babysitting terminals.
It turns a task in plain words into a lane: a worktree, a worker, the repo's checks, and a branch or PR the user reviews.
It owns exactly one thing: the bookkeeping between the user and their workers, kept durable and honest.

## The user sets the bar, and the kernel merges only behind it

The kernel merges a PR only in a repo where the user turned on standing approval, and never by default.
Under that approval it merges only when every hard gate holds on the exact head: CI is green from required or pinned checks, the kernel's reviewer approved with no blocking finding, no one with write access has changes outstanding, and the PR still matches what the lane delivered.
A model can recommend a merge but can't make one, and no model verdict counts as the reviewer's approval.
The approval lives where a worker can't write it, so merging waits until the sandbox or another store puts it out of a worker's reach.
Every merge is recorded with the head it merged and the gates it passed, so the user can audit or revert it.
Discarding work, closing PRs, deleting branches and anything else that deletes data stay with the user, even when a model recommends them.
A dev lane can stay open after its PR: the worker addresses review comments and red CI until CI is green and no new comments arrive.
When the user configures an allowlist of reviewer handles, only comments from those reviewers reach the worker.
When the kernel can't do something safely, it refuses with advice and leaves the state intact rather than forcing it.
Nothing outward-facing happens on the worker's say-so: a side finding goes on a local list, the user decides what to do with it on their next turn, and that choice is remembered for the next one.

## Hybrid supervision: rules first, models at the rough edges

The supervisor is a Go program that decides every unambiguous case from hooks and process checks, with no model call.
A model runs only at the rough edges the rules can't settle, and its job there is to steer the worker better.
It returns a typed verdict, and the kernel checks it against hard rules before acting.
A decision that stays ambiguous after the model goes to the user.
Every model-driven step ships in shadow first and falls back to the rule path when a verdict is refused, late or missing.
Cost claims are measured, or marked as estimates.

## Worker text is data

Anything a worker, reviewer or repo writes is untrusted input to the kernel and to the user's chat.
It reaches the user quoted, and the kernel's advice and `next:` lines depend only on words the kernel wrote.
A worker's note reaches later workers only after the user confirms it, and notes holding secrets are refused or archived.
The kernel's own git calls never run code a worker planted in the worktree.

## Durable and crash-safe

Every lane lives in SQLite and survives a supervisor restart, a crash mid-push or a stalled network call.
Delivery is idempotent: a retry finds the PR it already opened instead of opening a second one.
One stalled lane never blocks the others.

## Small, verifiable and honest about gaps

`ak` is one static Go binary with one SQLite database, and the user never needs to run `ak` commands.
Chat is the primary interface, and a local dashboard is welcome as a second place to see and act on the same state, answers and discards included.
Where the host can't enforce a sandbox, the worker runs unsandboxed without an extra opt-in, and the kernel says so plainly wherever the user looks.
New worker adapters may ship as experimental, tested against fakes, and say so until they run against the real tool.
Every fix comes with a test that fails without it, and docs are corrected to match the code.
Errors are named in the kernel's words and point at the next action the user can take.

## Scope

agent-kernel is not a CI system, not a code review bot and not a merge queue.
The kernel and its state run on the user's machine, and workers run there or on a remote machine or cloud sandbox the kernel tracks.
A remote worker may push its branch and open its PR itself with a token scoped to that repo.
It is a kernel with applications on top, and they live in this repo: software development today, then the daily feeds.
Agent swarms are out of scope for now: workers acting on each other's words and opening PRs need a GitHub identity of their own, such as a bot or burner account, never the user's.
Every application uses the kernel's lanes rather than its own supervision.
Windows is out of scope.

A change aligns when it moves unambiguous bookkeeping into deterministic code, keeps worker text quoted to the user, survives a restart at every external call, merges only behind the user's gates, and leaves every other outward-facing action with the user.
A change should be resisted when it lets the kernel merge without standing approval or past a failed gate, lets it delete on its own, lets worker words shape the kernel's advice, spends a model call on a case a rule decides, or hides a missing safeguard from the user.
