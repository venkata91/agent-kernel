# Splitting the kernel from the software factory

**Status:** Proposed
**Author:** vsowrirajan
**Version:** 0.2 (2026-12-15). Added the transaction, effect and lifecycle contracts after review, and reordered the phases.

What comes after the split, so that many apps can be built on the kernel quickly, is in [agent-kernel as an app platform](app-platform.md).

## 1. Problem

The README says agent-kernel is "a kernel with applications on top", but there's only one application and it's compiled into the kernel: "There's no separate application interface yet." Everything we've been adding lately (treehouse worktrees, the worker skill pack, PR following, review precedence) is software-factory policy, and it all lands in the kernel too.

That has two costs. Every factory feature touches the supervisor, so the kernel keeps growing and gets harder to change safely. And the planned apps in the README (the curated feed, the personal feed, agent swarms) would have to work around dev concepts like branches, checks and PRs that mean nothing to them.

## 2. Where the line is today

The kernel parts are already generic. The factory parts are mixed into them.

| Generic kernel today | Factory policy mixed in |
|---|---|
| Lane state machine in `internal/lane` (queued, running, parked, done, failed, cancelled, closed) | The `verifying` state and the `verify_*` and `no_change` events |
| Runs, adapters (`internal/adapter`), session backends (`internal/session`), relaunch and nudges | Briefs (`devlane.Brief`, `BriefPR`) and the worker skill pack |
| Events, timers, idempotent effect rows, crash recovery (`internal/store`) | Checks, review lanes, delivery, landed checks, PR status (`internal/devlane`) |
| Worker MCP: progress, questions, blocked, complete, fail, remember | The forge poller (`internal/supervisor/forge.go`, 676 lines) |
| Attention, catch-up, presence, notify | Repo registry with delivery and base (`repos` table) |
| Memory notes | Judge classes like `ci_red` and `recommend_merge` |

The lane kind is stored as `pack` (`dev`, `report`, `review`, `judge`, `internal/lane/lane.go:10-17`), so the idea of an app is already half there. But the supervisor uses 87 different `devlane` functions, and `PRStatus`, `RepoConfig`, `PRReview` and `DeliverLocal` alone account for over 100 calls. Most of the lane row's 45 columns are factory data (branch, delivery, checks, review, PR, verify and judge state, `internal/store/records.go:101`).

## 3. Requirements

- R1. The kernel builds and passes its tests without importing the factory. A test enforces it.
- R2. The factory becomes an app behind a Go interface, with no change in behavior. The existing test suite is the contract.
- R3. An app owns its lane kinds, workspaces, briefs and skill packs, what happens after the worker completes, its outside event sources, its cleanup rules and its captain tools.
- R4. The kernel owns lane lifecycle, runs, events, timers, effects, attention, questions, steering, presence, memory and notifications. Apps get these as services.
- R5. Crash safety stays as it is. App side effects go through the kernel's effect rows, so a restart never repeats them.

Not in scope: an out-of-process app API, or a second real app. Both wait until we actually build one.

## 4. Options

- **Leave it.** No work now, but every factory feature keeps growing the supervisor, and the README's planned apps stay blocked.
- **Out-of-process apps** talking to the kernel over `ak.sock` or MCP. This is the cleanest boundary, but it adds a wire protocol, versioning and a second process to supervise, all for one app.
- **In-process Go interface (recommended).** This is the same pattern the agent adapters use (`internal/adapter/adapter.go:84-127`). It gives us the boundary and the import rule now, at the lowest cost. If a second app ever needs to run out of process, we can turn the same interface into an RPC.

## 5. Design

### The app interface

The judge already has the pattern we need (`internal/supervisor/judgeact.go:27-43`). Its `act` does any I/O first and then returns a `func(tx *sql.Tx) error`, which the kernel commits together with the state change and the event ack. Every app hook works the same way, so app rows, child lanes, kernel state and the event ack always commit in one transaction.

```go
// internal/app/app.go
type Change func(tx *sql.Tx) error

type App interface {
	Name() string
	Kinds() []string // e.g. factory: dev, report, review, judge
	Migrations() []Migration // the app's own tables, applied in order after the kernel's

	// Submit validates a captain request and fills the app's defaults.
	Submit(tx *sql.Tx, req SubmitReq) (LaneSpec, error)
	Acquire(ctx context.Context, l *Lane) (Workspace, error)
	Launch(ctx context.Context, l *Lane, run *Run) (LaunchPlan, error)

	// Finish runs when a worker completes. c carries the event and run ids
	// and the worker's payload (no_change, a verdict, findings).
	Finish(ctx context.Context, l *Lane, c Completion) (Step, Change, error)
	Observe(ctx context.Context, l *Lane, ev Event) (Step, Change, error)
	// Transition hears every kernel-made change, so a review lane can tell
	// its parent it failed or parked.
	Transition(tx *sql.Tx, l *Lane, from, to State, reason string) error
	// Stop halts app jobs (checks, delivery) before a cancel or shutdown.
	Stop(ctx context.Context, l *Lane) error
	Release(ctx context.Context, l *Lane, force bool) error

	Sources() []Source         // pollers, e.g. the forge poller
	Policies() []JudgePolicy   // stale, refuse, act, fallback per class
	Captain() CaptainExtension // extra tools, submit options, lane details
}
```

`LaunchPlan` covers everything the kernel varies per run today: the brief, a working dir in place of the worktree, the model, the tool restrictions that judge runs rely on, and whether to start a fresh session rather than resume. The kernel still refuses a plan the harness's capabilities can't run (`adapter.Caps.Refuses`). Skill dirs and env aren't per run today; each adapter takes them from its own config, so they join `LaunchPlan` only when an app needs to vary them.

### Steps and states

| Step | From | To |
|---|---|---|
| `Done` | finishing | done |
| `BackToWorker` | finishing | queued, using one of the lane's reject rounds |
| `BackToWorkerFinal` | finishing | failed, when the rounds run out |
| `Wait` | finishing | finishing, with a timer or source to wake it |
| `Close` | done | closed, after cleanup guards pass |

These are exactly today's `verify_*` and `no_change` rows (`internal/lane/lane.go:137-141`). `Ask` from finishing (to parked, with a question) isn't a phase 1 row: no verify transition parks a lane today, so adding one would be a behavior change. It comes after the split, with PR following's new row (done to queued, for a review comment). Today `Ask` is used only from following, where it parks the lane for the captain (`follow_stop`).

The persisted state stays `verifying` until phase 4 migrates it. Today's code and databases use that spelling, and the leader guards in `internal/store/store.go:205-256` read factory columns, so the rename and the column split ship together with replacement guards.

### Side effects

A generic `Effect(fn)` wrapper isn't enough. The effects table records intent before the call (`internal/store/records.go:354-367`), so a crash after a PR opens but before the result is saved would open it again. Delivery avoids that today by looking first (`FindPR` and remote SHA checks, `internal/devlane/deliver.go:125-175`). So each app effect supplies two functions: `Do`, and `Find`, which looks for a prior result. The kernel calls `Find` before `Do` on every retry and stores the result durably.

### What moves where

- `internal/devlane` and the factory parts of the supervisor (`verify.go`, `review.go`, `forge.go`, and the factory judge classes in `judgeact.go`) move to `internal/apps/factory`. The judge machinery (tiers, tripwires, settlement) stays in the kernel and calls the app's `JudgePolicy` handlers.
- The lane row keeps the generic columns (`id`, `app`, `kind`, `title`, `task`, `state`, `run`, `relaunches`, `workspace`, `harness`, `summary`, `outcome`). Factory columns move to a `factory_lanes` table keyed by lane id. `repos` and `forge_prs` become factory tables.
- Captain tools split the same way. Lanes, attention, answer, steer, pause, retry, memory and mode stay kernel tools. `submit_task`'s dev options, `repo_checks`, `set_lane_checks`, `add_repo` and the landed rules in `cleanup_lane` come from the factory through `CaptainExtension`. Today `captain.Service.Submit` calls factory validation directly (`internal/captain/service.go:159-173`), so this has to happen before the import rule can pass.
- Plugins split too. The `agent-kernel` plugin keeps the kernel skills (lanes, away, catch-up, memory, setup). A new `agent-kernel-factory` plugin carries the dev skills and the worker skill pack from the toolchain design, and that doc becomes the factory app's design.

## 6. Plan

| Phase | Work | Done when | Days |
|---|---|---|---|
| 1 | Add `internal/app` with the interface, `Change`, the step table and effect `Find`/`Do`. Wrap today's code as the factory app and route the `switch l.Pack` sites, verify, deliver, forge, judge classes and cleanup through it. | Full suite green with no test changes | 6 |
| 2 | Add `CaptainExtension` and move captain submit, presentation and catch-up policy behind it | Captain sees the same tools and output | 3 |
| 3 | Move factory code into `internal/apps/factory`. Add the import rule test, and a tiny `echo` test app that runs a lane end to end without the factory. | The import test and the echo app pass | 3 |
| 4 | Ordered kernel and app migrations: split lane columns into `factory_lanes`, move `repos` and `forge_prs`, rename `verifying`, replace the leader guards | An old `ak.db` with pending events, timers and open effects migrates and carries on | 4 |
| 5 | Split the plugins | Both plugins install and the captain skill text matches the tools | 1 |

That's about 17 days. The two lanes running now don't need to wait. The tmux board (l14aa9a) is kernel work and fits as is. PR following (ld6bdd5) is factory work. It's being built on the existing forge poller, and phase 3 moves it with the rest. Its new done-to-queued transition gets added as an app step after phase 1. After phase 5, treehouse, the worker skill pack and review precedence get built as factory code.

## 7. Tests

- The existing suite runs unchanged after phases 1 and 2. That's the "no behavior change" proof.
- An import test checks that the kernel packages never import `internal/apps/...`.
- The `echo` app submits, runs, finishes and cleans up a lane with a fake worker, exercising every kernel service without any git or `gh`.
- A migration test opens a saved pre-split `ak.db` with lanes in each state and checks they carry on.
- Crash tests kill the supervisor after an effect's external call succeeds but before its result is saved, and between an app hook and its commit. Neither may repeat a PR or lose a step.
- Lifecycle tests cover a review lane that fails or parks, and a cancel during delivery.

## 8. Risks

- **A refactor this size collides with feature work.** `runs.go` alone is 1,248 lines. Mitigation: phase 1 routes calls without moving files, and feature lanes rebase after each phase.
- **Transaction and effect contracts are the hard part.** Phase 1 is mostly about getting `Change`, `Find` and `Transition` right, and it should get its own review before phase 2 starts.
- **Designing an interface around one app.** The `echo` app is the check: anything only the factory needs stays in the factory.
- **The schema migration** has to be right on the first try for people's existing lanes. The saved-database test covers it.

## 9. Open questions

- Q1. Should memory stay keyed by repo? A repo is a factory concept, so a general "subject" key may fit other apps better.
- Q2. Does `report` belong to the factory or to the kernel? Most apps will want a "go find out and tell me" lane, but today's report lanes work in a repo checkout.
- Q3. When a second app arrives, does it run in the same supervisor or its own? This design assumes the same one.
