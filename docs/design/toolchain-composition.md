# Composing the agent toolchain around agent-kernel

**Status:** Proposed
**Author:** vsowrirajan
**Version:** 0.5 (2026-12-15). Earlier drafts and their review history are in this PR's commits.

## 1. Problem

Most of my agent tools want the same few jobs. Four make git worktrees, three decide when a change ships, four run a code review and four write plans. Nothing says which one wins, so each session picks its own, and so does each worker.

Three things hurt today:

- **Cold worktrees.** The kernel runs `git worktree add` and a fetch for every lane (`internal/devlane/git.go:250-260`). On the 2 GB monorepo that held up lane l4b7fdf for minutes, and every lane starts without dependencies or build caches.
- **Workers see every skill I have.** A Copilot worker starts with my normal `COPILOT_HOME` (`internal/adapter/copilot/copilot.go:194-200`), so it can load `open-pr`, `deliver-pr`, `no-mistakes` or a worktree skill and ship or branch on its own. The lane brief is the only thing in the way. Duplicate skills also cost tokens, and we can't predict which one the model picks.
- **Too many reviews.** One change can be reviewed by relay's `review` phase, the kernel's review lane, the no-mistakes pipeline and a human. Nobody chose to run more than one AI pass.

## 2. Decision

agent-kernel stays the only orchestrator, and every other tool plugs in for one job. I looked at three alternatives:

- **Writing conventions down and installing everything.** Workers would still see every skill.
- **Switching to firstmate.** It doesn't support Copilot CLI as a primary agent, and we'd trade typed SQLite state for shell scripts.
- **Running relay on top of the kernel.** That's two controllers with separate state, and a fork of someone else's repo.

None of them meets the requirements below.

| Job | Owner |
|---|---|
| Orchestration and lane state | agent-kernel |
| Worktrees, lanes and inline work | treehouse, always |
| Checks before delivery | kernel checks |
| AI review of my own change | one per lane: the kernel review lane or the no-mistakes pipeline |
| Delivery and PRs | the kernel (`pr`, `push`, `local`) or no-mistakes. Never a worker. |
| Reviewing other people's PRs | my `oss-pr-review`, extended |
| Requirements and per-PR plan | relay `clarify` and `plan`. Pocock's `grill-me` only when I type it. |
| Design docs | `architect-and-design` |
| Splitting a goal into lanes | Pocock's `to-tickets`, then one `submit_task` per ticket |
| TDD, cleanup, evidence before "done" (in lanes) | relay `implement`, `simplify`, `validate` |
| Debugging (in lanes) | Pocock's `diagnosing-bugs` |
| Memory | kernel notes for lanes, `~/AGENTS.md` for my rules, `stow` after long inline sessions |
| Status | kernel `catch_up` and `needs_attention` |

Requirements this has to meet:

- R1. Each job has exactly one owner, and a session loads exactly one skill per job. A second skill for the same job is a bug.
- R2. Every new lane gets its worktree from treehouse and branches from a freshly fetched `origin/<base>`. There's no fallback to plain git.
- R3. Workers aren't given skills that deliver, merge, open PRs or make worktrees. This lowers the odds and enforces nothing, because workers still run as me with my credentials. Real enforcement is the sandbox work in `docs/sandbox.md`.
- R4. Lanes survive a supervisor restart, including one in the middle of a treehouse call.
- R5. Copilot CLI stays a supported captain and worker.
- R6. The kernel's git keeps its protections against code a worker planted (`git.go:55`), whichever tool hands out the directory.
- R7. A lane gets at most one automatic AI review.

## 3. Skills

### One registry

Every skill a session can load goes in a table in `~/AGENTS.md`, mirrored to venkata91/myconf. Each row has the job, the one skill that owns it, who loads it (captain or worker) and whether it auto-loads or only runs when typed. Anything not in the table gets disabled. A new skill only goes in if it doesn't claim an owned job and its description doesn't trigger on another skill's words. These rules come from firstmate's "one-owner" and "trigger hygiene" guidelines.

### Worker skill pack

Workers can get pinned copies of five skills and nothing else: relay `implement`, `pr-fix`, `simplify` and `validate`, plus Pocock's `diagnosing-bugs`. They live in the `factory-worker` plugin of venkata91/software-factory-skills with their MIT notices, not in this repo. `ak skills pin <tag>` (or the captain's `pin_skills`) clones that tag to `$AK_HOME/skills/<tag>-<sha12>` and records the repo, tag and commit. Pinning is opt-in. With no pin, workers launch as they always have and the lane shows `skills: none`. Only dev lanes get the pack. Review, judge and report lanes launch as before. A lane records the pin at its first launch and keeps it, so a new pin reaches only lanes that start after it. [Skills](../skills.md) has the details.

A pinned Copilot worker gets its own `COPILOT_HOME` at `$AK_HOME/worker-home/copilot`. A spike on Copilot 1.0.126 showed that a home holding only the login loads just the `--plugin-dir` pack plus three built-ins, and login still works. That makes it an allow list, so a new captain skill never leaks into workers. The home is isolated from mine but shared between workers, so a resume finds its session. The worker home's `settings.json` disables the three built-ins (`pr-stack`, `customize-cloud-agent`, `github-pr-media`). It also lists the repo skill folders (`.github/skills`, `.agents/skills`, `.claude/skills`) in `ignoredSkillsLocations`, so a repo can't bring in a second TDD skill.

A pinned Claude Code worker gets its own `CLAUDE_CONFIG_DIR` at `$AK_HOME/worker-home/claude`, with `--setting-sources user` and `--plugin-dir` for the pack. A spike on Claude Code 2.1.348 showed it loads the pack's five skills plus a few built-in ones. A stored `claude /login` lives in your own config dir and doesn't reach the worker's, so only a login that comes from the environment (an `ANTHROPIC_*` key or token, or `CLAUDE_CODE_OAUTH_TOKEN` from `claude setup-token`) works there. The kernel checks that before launching a pinned lane and fails the lane with `worker not logged in` when it doesn't.

The pinned `implement` also gets superpowers' "Rulings, not stalls" rule. When the worker hits an ambiguity or a plan defect, it decides, writes `Ruling: <what> - <why> - <cost if wrong>` in its report and keeps going. It only stops for something irreversible, something security-sensitive, a side effect outside the worktree, or a plan so broken every path is a guess. I see the rulings when the lane finishes and can undo a wrong one.

### Captain skills

My main session keeps relay `clarify` and `plan`, `architect-and-design`, and the agent-kernel skills. It also gets Pocock's `grill-me` and `to-tickets`, copied in by hand so his other 25 skills don't come along. Both are marked typed-only, so they can't compete with `clarify` or `plan`. `to-tickets` writes ticket files locally, so nothing reaches GitHub without me.

From firstmate I also take `diagnostic-reasoning` (for briefing bug-investigation lanes), `validation-supervision` (for answering no-mistakes gate questions) and `stow`.

`oss-pr-review` becomes the one skill for other people's PRs. It keeps my priorities and evidence bar, and picks up three things from relay's `review-pr`: a finding ledger across review rounds, reading untrusted code through `git -C` at pinned SHAs, and leaving a pending draft review. It writes in my voice from `~/write-like-me.md`. `review-pr` and the `write-like-me` skill (which profiles Ronak, not me) get disabled.

### Why not superpowers

Superpowers isn't installed anywhere. Relay `implement` and `validate` already cover its TDD and verification skills with different rules, so loading both breaks R1. Its startup hook adds about 800 tokens to every session and tells the model to use a skill on "even a 1% chance" it applies. Its skills also chain into each other: the plan runner pulls in worktrees, extra reviews and a finishing step that merges or pushes. And `brainstorming` won't let code start until I approve a design, which stalls a worker that can't ask me. The one part worth taking is "Rulings, not stalls", which we did.

## 4. Worktrees with treehouse

Treehouse keeps a pool of reusable worktrees with leases. The kernel uses it only to get a directory and keeps all branch work in its own hardened git:

1. Write an `acquire` intent row for the lane.
2. If `treehouse status --json` already shows a slot held by `ak:<lane>`, adopt it. This covers a crash after `get`.
3. Otherwise run `treehouse get --lease --json --unique-leaf --no-fetch --lease-holder ak:<lane>`, which returns a detached slot.
4. Save the lease on the lane row, then run `git fetch origin <base>` and `git switch -c ak/<lane> origin/<base>`.

"Latest main" means `origin/<base>` right after that fetch. Treehouse's own `--base` prefers a local branch that's ahead of origin, and my local `main` is often stale, so we don't use it.

Release runs every existing cleanup guard first, because `treehouse return` resets and cleans the slot even without `--force`. Then it runs `treehouse return --if-lease-id <id> --if-lease-holder ak:<lane>`. If the lease has changed hands, the kernel touches nothing, so a replay after a crash can't wipe someone else's slot. Review lanes use treehouse the same way.

Treehouse is a required dependency, like tmux:

- `check_setup` and the submit preflight refuse a submit with "not submitted" when treehouse is missing, its version isn't verified, or my user config defines lifecycle hooks. Those hooks would run shell commands under the supervisor.
- Acquire checks again, plus a committed `.worktreeinclude` I haven't approved. A failure fails the lane, and `retry_lane` reruns it after the fix.
- Lanes created before the change finish on plain git and never move.

The code change is a small `WorktreeProvider` interface (`Acquire`, `Release`) with a `gitProvider` for older lanes and a `treehouseProvider` for new ones. The lease details go on the lane row.

I think most of the speedup comes from reusing the checkout and its build output. Seeded dependencies get removed on return and copied again on the next acquire. The benchmark in phase 2 measures this and sizes the pool. It doesn't decide whether treehouse ships.

### Phase 2 results

Phase 2 is in. `WorktreeProvider` lives in `internal/devlane/provider.go`. `Acquire` takes the lane, repo, branch and base and returns a `Lease`. It must adopt what an earlier call for the same lane left, which covers a crash after the directory is made. `Release` takes the lease and runs only after the caller's cleanup guards. Only a discard or the drop of a review lane sets `force` and skips them. Callers pass a context with no deadline today, so phase 3 has to add one for a pool that can hang. The `Lease` has `ID` and `Holder` fields for phase 3 to save on the lane row. The git provider leaves them empty and wraps today's `EnsureWorktree` and `RemoveWorktree` unchanged.

Two fixes came with it. A lane whose worktree is still being made shows `preparing worktree for <time>` in `ak status`, `list_lanes` and `show_lane`, where it used to say it was waiting for a free worker slot. The supervisor log now has start and end lines, with durations, for the prep, the fetch and the `worktree add`.

`go run ./scripts/worktree-bench -repo <checkout> -runs N` times the git provider. Each run acquires a worktree on a new branch in a temp dir and then releases it with force. By default it starts at `origin/<base>` as it is and skips the base fetch, so it leaves the checkout's refs alone. It still downloads LFS objects the commit needs, timed as their own step. Each run uses a new branch and refuses one that exists, so it deletes only branches it made. `-base` must be a branch name. `-fetch` adds the fetch a new lane does. Numbers from 2026-12-17, on a shared dev box with other lanes running:

| Repo | Tracked files | `.git` | Acquire (median) | Release (median) |
|---|---|---|---|---|
| agent-kernel clone, 5 runs | 310 | 15 MB | 80 ms (100 ms with `-fetch`) | 30 ms |
| infinity-microsoft/yolo, 3 runs, no fetch | 250,806 | 4.4 GB | 79 s (75 to 80 s) | 32 s (25 to 37 s) |

On yolo all of the acquire time is the `worktree add` checkout, and it is bound by disk, not CPU (about 1 minute of user time and 1.5 minutes of system time over 5.5 minutes of wall time). A lane also pays the fetch of `origin/main` on top, and waits for other lanes' fetches in that repo. That is the cost a warm treehouse slot has to beat. Phase 3 runs the same script against the treehouse provider.

## 5. Review and delivery

- The first match decides a lane's AI review: the lane's own setting, then the repo's setting. Next, if delivery is no-mistakes and its pipeline review is on, the kernel review is off. Otherwise review stays off, as today. `show_lane` says which review ran and why.
- Kernel checks stay as the cheap first gate, so a broken build goes back to the worker before it reaches the pipeline.
- Repos with a no-mistakes remote get `delivery: no-mistakes` as their default.
- Later, the kernel could poll `no-mistakes axi status` after a handoff and raise an attention item when the pipeline needs me.

## 6. Plan

| Phase | Work | Done when | Days |
|---|---|---|---|
| 0 | Skill registry in `~/AGENTS.md`, disable everything else, extend `oss-pr-review`, install `grill-me`, `to-tickets` and `stow`, set no-mistakes defaults | A captain session loads exactly the registry's skills | 1 |
| 1 | Worker home and skill pack | A report lane loads only the pack, and login and resume survive a supervisor restart | 1 |
| 2 | `WorktreeProvider` with `gitProvider`, no behavior change, plus the benchmark | Tests green, benchmark numbers recorded. Done, see [phase 2 results](#phase-2-results) | 1.5 |
| 3 | `treehouseProvider` with preflight, adoption, intent rows and conditional return | Tests below pass, then 10 real lanes on a small repo and 5 on the monorepo with no lost work or leaked lease | 4 |
| 4 | Review precedence | A no-mistakes lane gets exactly one AI review and `show_lane` names it | 1 |

That's about 8.5 days. Phases 0 and 1 come first because duplicate skills hit me every day and don't depend on treehouse. Phase 3 is the most likely to grow. Rolling it back means reverting the release.

## 7. Tests

- Contract tests run against both providers: first launch, relaunch, existing branch, cleanup refused for unlanded work, discard.
- A fake `treehouse` on `PATH` checks that `get` never gets `-b` or `--base` and that `return` always carries the lease conditions.
- Crash tests kill the supervisor between each step of acquire and release. After a restart the lane must end up where it would have, holding exactly one lease.
- A replayed release must leave a slot that another consumer now holds alone.
- Preflight tests cover a missing binary, an unverified version and a user-level hook.
- With `AK_TEST_TREEHOUSE=1`, real-binary tests run against a scratch repo with a local bare origin.
- A script diffs the skills a captain and a worker session load against the registry. It runs after every skill install.

## 8. Risks

- **Lost work if a slot goes back with unpushed commits.** The cleanup guards run before `return`, and only discard passes `--force`.
- **Treehouse running code under the supervisor.** We never ask it for branch work, and we refuse to run when hooks or an unapproved `.worktreeinclude` exist.
- **No fallback, so a bad treehouse release blocks every new lane.** The version check refuses an unverified release at submit, and I only upgrade on purpose.
- **Skill hiding read as a security boundary.** It isn't one, as R3 says.
- **Ignored files left in a slot carry over to the next lane.** The brief treats them as untrusted cache.
- **Pinned skills go stale.** An update is a new tag in software-factory-skills and a new `ak skills pin`, both on purpose.
- **The worker home doesn't see captain settings changes.** The adapter copies a short list of keys on every launch.

If we do nothing, lanes stay cold, workers can still ship on their own, and a change can get two or three AI reviews.

## 9. Open questions

- Q1. How much faster is a warm treehouse slot than today's path on the monorepo? Phase 2 answers it.
- Q2. Does Copilot resume work from the worker home across a supervisor restart? Phase 1 checks it. Copilot keeps its session state under `COPILOT_HOME`, and the worker home stays put across restarts, but no restart has been tried with a pinned lane yet.
- Q3. Can we read treehouse hooks reliably from its config, or do we need an upstream flag that turns hooks off for one call?
- Q4. Does a no-mistakes lane still need kernel checks if the pipeline runs the same tests? I'm keeping them until the numbers say otherwise.
