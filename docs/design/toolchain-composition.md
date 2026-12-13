# Composing the agent toolchain around agent-kernel

**Status:** Proposed
**Author:** vsowrirajan

## Version history

| Version | Date | Summary |
|---|---|---|
| 0.1 | 2026-12-13 | First draft |
| 0.2 | 2026-12-13 | Incorporated review feedback: treehouse safety and lease contract, R3 and R7 reworded, worker-home login premise fixed, benchmark gate before the treehouse work |
| 0.3 | 2026-12-13 | Author decisions: treehouse is required for every lane with no git fallback, and one-skill-per-job comes first. Superpowers TDD and verification dropped as duplicates of relay. Debugging skill switched to Pocock's `diagnosing-bugs`. Q2 answered by a spike. Skill comparisons added (section 11). |
| 0.4 | 2026-12-13 | Scout lane lcaf8a4 compared superpowers with relay plus Pocock. Kept relay plus `diagnosing-bugs` for workers, adding superpowers' "Rulings, not stalls" rule (ADR-9). Compared firstmate and took four of its parts (ADR-10). |

## Contents

1. Problem
2. What exists today
3. Requirements
4. Options
5. Recommended approach
6. Migration plan
7. Test strategy
8. Risks
9. Decision records
10. Open questions
11. Skill comparisons

## 1. Problem

My machine runs about a dozen agent tools, and most of them want to own the same few jobs. Four tools make git worktrees, three decide when a change ships, four run a code review and four write planning docs. Nothing says which one wins, so the agent in front of me picks one per session, and a worker in a lane can pick another one.

Concrete cases:

- agent-kernel cuts lane worktrees with plain `git worktree add` under `~/.agent-kernel/worktrees/<lane>` (`internal/devlane/git.go:250-260`). Relay cuts its own under `<repo>/.worktrees/` and `/tmp/relay-reviews/` (relay `README.md`, "Relay-managed state"). Firstmate and treehouse keep a third pool under `~/.treehouse/`. The supervisor fetches on every new lane (`git.go:253`), and on the 2 GB monorepo that fetch held up lane l4b7fdf's launch for minutes. Each fresh worktree also starts with no dependencies or build caches.
- A Copilot worker launches with my normal `COPILOT_HOME` and only adds a run-local `--plugin-dir` (`~/.agent-kernel/runs/l4b7fdf/1/launch.sh`, built in `internal/adapter/copilot/copilot.go:194-200`). So every lane sees every skill in `~/.copilot/skills` (relay's `deliver-pr`, `open-pr`, `pr-fix`, `rebase`) and every installed plugin (`no-mistakes`, the agent-kernel captain skill, `prepare-pr`). The agent-kernel MCP server is turned off for workers (`--disable-mcp-server agent-kernel`), but nothing stops a worker from following `open-pr` and pushing its own PR, or `using-git-worktrees` and making a worktree inside a worktree. The lane brief is the only guard.
- A change can be reviewed up to four times: by relay's `review` phase inside `deliver-pr`, by the kernel's review lane (`docs/checks-and-review.md:17-25`), by the no-mistakes pipeline and by a human on the PR. Each AI pass costs tokens and minutes, and nobody chose to run more than one.
- Planning has three overlapping chains: relay `clarify` then `plan`, superpowers `brainstorming` then `writing-plans`, and Matt Pocock's `grill-me` then `to-spec` then `to-tickets`. I also have `architect-and-design` from the yolo plugin.

If nothing changes, I'll keep paying for slow cold worktrees, reviewing the same diff more than once, and hoping no worker ships on its own.

## 2. What exists today

### Tools and what each one owns

| Tool | Where | What it owns |
|---|---|---|
| agent-kernel | `~/git/agent-kernel`, plugin in `~/.copilot/installed-plugins/agent-kernel` | Lanes: worktree, worker in tmux, checks, optional review lane, delivery (`pr`, `push`, `local`, `no-mistakes`), memory notes, attention items. Never merges. |
| relay | `~/git/relay` (ronaknnathani/relay), skills in `~/.copilot/skills` | In-session workflow `deliver-pr` (clarify, plan, implement, simplify, review, validate, open-pr), `stack-ship`, Herdr programs with a `tl` agent, `relay pr watch`, `relay review` for other people's PRs. |
| treehouse v3.1.8 | `~/.local/bin/treehouse` | A pool of reusable worktrees with durable leases (`get --lease --json -b <branch> --base <base> --lease-holder <label>`, `return`, `status --json`, `prune`). Seeds ignored files from `.worktreeinclude`. Runs lifecycle hooks. |
| no-mistakes v1.106.1 | `~/.local/bin/no-mistakes` | A local git remote that gates a push: review, test, docs, lint, push, PR, CI. Has an agent interface, `no-mistakes axi`. |
| firstmate | `~/git/firstmate` | A captain-and-crew agent distro in shell scripts. Uses treehouse for every crewmate (`bin/fm-spawn.sh:150-161`) and ships via no-mistakes, direct PR or local. Its verified primary agents are Claude Code, Grok, Pi, Codex, OpenCode, Cursor and agy (README "Recommended harnesses"). Copilot CLI isn't on that list. |
| stow | `firstmate/skills/stow` (standalone) and `.agents/skills/stow` (firstmate-only) | Sweeps a session for durable facts and files them in existing memory files, with decay tiers. |
| bearings | `firstmate/.agents/skills/bearings` | Fleet digest from firstmate state, with an optional Lavish board. Reads firstmate's `data/` and `state/`, so it doesn't work outside firstmate. |
| superpowers | obra/superpowers, not installed | 15 skills: brainstorming, writing-plans, executing and subagent-driven development, using-git-worktrees, TDD, systematic-debugging, verification-before-completion, code review both ways, finishing-a-development-branch. A SessionStart hook injects `using-superpowers`. Documents a Copilot CLI install. |
| mattpocock skills | mattpocock/skills, not installed | 27 skills: grill-me, to-spec, to-tickets, implement-spec, tdd, diagnosing-bugs, domain-modeling, codebase-design, code-review, handoff and others. Documents a Copilot CLI install. |
| yolo plugin | `~/.copilot/installed-plugins/yolo` | architect-and-design, prepare-pr, git-spice-workflow. |

### Who does what today

```
 me ──chat──> Copilot CLI (captain)
               │ skills: relay (all), agent-kernel, no-mistakes, yolo
               │
               ├── inline work (relay deliver-pr, review-pr, architect-and-design)
               │      └── worktrees: <repo>/.worktrees, /tmp/relay-reviews
               │
               └── agent-kernel MCP ──> supervisor (Go, SQLite)
                         │  git worktree add ~/.agent-kernel/worktrees/<lane>
                         ▼
                    worker: copilot --plugin-dir run/plugin
                         │ sees ALL of ~/.copilot skills and plugins
                         ▼
                    kernel checks ─> review lane? ─> delivery
                                                     ├── pr / push / local
                                                     └── no-mistakes remote ─> pipeline ─> PR
```

### Where the kernel would need to change

- Worktrees: three call sites go through `devlane.EnsureWorktree` and `devlane.RemoveWorktree`: launch (`internal/supervisor/runs.go:646`), discard (`internal/supervisor/captain.go:577`), cleanup (`captain.go:772`), plus review-lane teardown (`internal/supervisor/review.go:203`). There's no interface. The paths are concrete git calls (`git.go:250-425`).
- Worker launch: `copilot.go:194-200` and `internal/adapter/claude/claude.go:115-177` write `launch.sh`. The Copilot side already passes `--plugin-dir`, so a skill pack can ride the same flag.
- Delivery: `internal/devlane/deliver.go:13-37,81-118` already has the `no-mistakes` mode. It needs a `no-mistakes` remote and pushes the checked head there. The kernel doesn't follow the pipeline after the push.
- Forge has an interface (`internal/devlane/forge.go:20-29`), and so do agent CLIs (`internal/adapter/adapter.go:84-127`). These are the patterns to copy.

## 3. Requirements

Must have:

- R1. One owner for each job: worktrees, orchestration, delivery gate, AI review, planning, memory. If a second tool can do the same job, the doc says when it's allowed to.
- R2. Lanes can come from a pre-warmed treehouse pool, with the kernel's current safety rules kept: cleanup refuses unlanded work, and only discard throws work away.
- R3. A worker isn't handed skills that deliver, merge, open a PR or make worktrees, so it doesn't start those workflows by accident. This lowers the odds. It doesn't enforce anything: workers run as me with `--yolo` and all my credentials (`README.md`, "Safety"), so a worker can still push with plain `git`. Enforcement belongs to the sandbox plan in `docs/sandbox.md` and is out of scope here.
- R4. Every lane still survives a supervisor restart, including one in the middle of a treehouse acquire or return.
- R5. Copilot CLI stays a supported captain and worker, since it's my main agent and Claude Code 2.1.346 is refused today.
- R6. Every new lane, review lanes included, gets its worktree from treehouse, and branches from a freshly fetched `origin/<base>`. There's no fallback and no per-repo opt-out. When treehouse is missing, its version isn't verified, or an R8 precondition fails, the kernel refuses the submit (or fails the lane at launch) with the fix, the same way it refuses today when tmux is missing. Lanes created before the change finish on git and are never moved.
- R7. A lane gets at most one automatic AI review. Which one runs follows a written precedence, and turning it off is an explicit choice.
- R8. Kernel-owned git work keeps today's protections against code a worker planted (`internal/devlane/git.go:55`, `VISION.md`, "Worker text is data"), whichever worktree provider runs it.
- R9. Each job has exactly one skill that a session loads for it. Two loaded skills that cover the same job is a bug to fix, and this comes before any other phase. Duplicate skills cost tokens and turns, and which one the model picks isn't predictable.

Nice to have:

- N1. A per-repo default delivery, so repos with `no-mistakes init` ship through it without me saying so each time.
- N2. no-mistakes pipeline status shows up in `needs_attention` after a handoff.
- N3. Turning a large goal into several dependent lanes from a ticket graph (`to-tickets`).
- N4. A lane board in Lavish, the idea behind `/bearings lavish`.
- N5. Memory notes that decay, as stow's tiers do.

Constraints:

- The kernel is one Go binary with one SQLite database (`VISION.md`, "Small, and upfront about gaps"). Treehouse becomes a required dependency, like git, tmux and the worker CLI, and `check_setup` checks it. Every other new tool stays optional.
- Rules first: a choice the code can make doesn't go to a model or to prompt text.
- Never push, post or merge without my approval.

## 4. Options

### A. Keep everything, write conventions down

Install superpowers and the mattpocock skills next to what's there, and add a page to `~/AGENTS.md` that says which skill to use when.

- For: no code, done in an afternoon.
- Against: R2 and R3 aren't met. Workers still see every skill, and the only guard is prose. More skills mean more overlap, and the SessionStart hook from superpowers adds its bootstrap text to every session, workers included.

### B. Switch to firstmate as the orchestrator

Firstmate already composes treehouse, no-mistakes, stow and bearings.

- For: the composition exists and gets daily use upstream.
- Against: Copilot CLI isn't a verified firstmate primary, so R5 fails. It would replace a Go kernel with SQLite state and typed lane events with shell scripts and a model as supervisor, which goes against the kernel's "rules first" choice. The agent-kernel work, memory notes and Lavish flows would have to be rebuilt.

### C. agent-kernel stays the controller, and the other tools plug in by job (recommended)

The kernel keeps lanes and delivery. Treehouse becomes the only worktree provider for new lanes, behind an interface. no-mistakes stays a delivery mode and becomes a per-repo default. Workers get a small, fixed skill pack, with no delivery or worktree skills. Planning skills stay captain-side. Relay keeps `review-pr` and its phase skills and stops being used to run whole deliveries next to lanes.

- For: meets R1 to R9. The code change is contained: one interface, one provider, one launch change. Treehouse becomes required, and every other new tool stays optional.
- Against: about 9 engineering days, most of it the treehouse safety and recovery work. A treehouse CLI change can break lanes, so the provider needs a version check like the agent CLI adapters have.

### D. Relay as the controller, agent-kernel as its runner

Relay's `tl` and `stack-ship` would dispatch to agent-kernel lanes instead of Herdr tabs.

- For: keeps relay's phase pipeline and PR watcher.
- Against: two controllers with their own state (`~/.relay/projects` and `ak.db`) to keep in sync, and relay programs need Herdr. Relay is someone else's repo (ronaknnathani/relay), so I'd be carrying a fork.

### Comparison

| | A. conventions | B. firstmate | C. kernel plus plug-ins | D. relay on top |
|---|---|---|---|---|
| R1 one owner per job | prose only | yes | yes | partly |
| R2 treehouse lanes | no | yes | yes | no |
| R3 no shipping skills in lanes | no | prose only | yes, set at launch | no |
| R4 restart-safe | as today | yes | yes | split state |
| R5 Copilot captain | yes | no | yes | yes |
| R6 treehouse for every lane | no | yes | yes | no |
| R9 one skill per job | prose only | no | yes, set at launch | no |
| Effort (eng days) | 0.5 | 3 to 5, plus rebuilds | about 9 | 10 or more |

C is the only option that meets all the must-haves. Treehouse is the default by my call. The benchmark in phase 2 still runs, but it now sets expectations and tunes the pool, and it doesn't decide whether treehouse ships.

## 5. Recommended approach (option C)

### Who owns what

| Job | Owner | Others allowed when |
|---|---|---|
| Orchestration, lane state | agent-kernel | Relay `deliver-pr` only when I ask for inline work. Firstmate not run on the same repos. |
| Worktrees for lanes | treehouse, through the kernel, always | none. Relay keeps its own checkouts for `relay review`, which the kernel doesn't run. |
| Worktrees for my own inline work | treehouse (`treehouse get`) | none |
| Checks before delivery | kernel checks | none |
| AI review of a lane | one of: kernel review lane, or the no-mistakes pipeline | Never both by default (R7). |
| Delivery and PR | kernel (`pr`, `push`, `local`) or no-mistakes | Workers never. |
| Reviewing other people's PRs | `oss-pr-review`, extended (section 11.4, ADR-7) | A kernel report lane with `pr` when I want it in the background. no-mistakes never. |
| Requirements | relay `clarify` | `grill-me` only when I type it (it can't auto-load) |
| Design docs | `architect-and-design` | |
| Per-PR plan | relay `plan` | |
| Splitting a goal into lanes | mattpocock `to-tickets`, then one `submit_task` per ticket | Relay `stack-ship` only for an explicit PR stack. |
| TDD inside a lane | relay `implement` (tracer bullets, one failing test per cycle, Prove-It test for bugs) | |
| Debugging inside a lane | mattpocock `diagnosing-bugs` | |
| Evidence before "done" | relay `validate`, then kernel checks | |
| Memory | agent-kernel notes for lane facts, `~/AGENTS.md` for my standing rules | stow at the end of a long inline session |
| Status | agent-kernel `catch_up` and `needs_attention` | bearings isn't used (it needs firstmate state) |

Why no superpowers skills at all: relay `implement` already runs TDD as tracer bullets, with one failing test per cycle, no refactor while red and a reproduction test first for bugs. Relay `validate` already refuses a "done" without evidence for every acceptance criterion. Superpowers `test-driven-development` and `verification-before-completion` cover the same two jobs with different rules. Its TDD "Iron Law" says to delete code written before a test, and its exceptions say to ask a human partner, which a `--no-ask-user` worker can't do. Loading both sets breaks R9. Section 11.1 has the full overlap.

### Architecture

```
 me ──chat──> Copilot CLI captain
               │ captain skills: agent-kernel, relay clarify/plan, one PR-review skill,
               │ architect-and-design, mattpocock grill-me/to-tickets (typed only)
               ▼
          agent-kernel supervisor
               │ WorktreeProvider
               ├── treehouse (every new lane)  treehouse get --lease ... ~/.treehouse/<slot>/<repo>
               └── git (legacy lanes only)     lanes created before the change, until they close
               then kernel git: fetch origin <base>, switch -c ak/<lane> origin/<base>
               ▼
          worker: COPILOT_HOME=$AK_HOME/worker-home copilot --plugin-dir run/plugin
                  --plugin-dir <worker pack>
               │ worker skills only: implement, simplify, validate (relay),
               │ diagnosing-bugs (mattpocock)
               ▼
          kernel checks ─> one AI review ─> delivery ─┬─ pr / push / local
                                                      └─ no-mistakes ─> pipeline ─> PR
```

### Worktree provider

```go
// internal/devlane/worktree.go
type WorktreeProvider interface {
	Name() string
	// Acquire returns a slot for the lane, reusing the one recorded in
	// alloc or found by holder before it acquires anything new.
	Acquire(ctx context.Context, req WorktreeReq) (Allocation, error)
	// Release hands back exactly this allocation and nothing else.
	// The kernel's cleanup guards have already passed when it's called.
	Release(ctx context.Context, a Allocation, force bool) error
}

type WorktreeReq struct {
	Repo, Lane string
	Alloc      *Allocation // from the lane row, nil on first launch
}

// Allocation is saved on the lane row before the worker launches.
type Allocation struct {
	Provider string // "git" or "treehouse"
	Path     string
	LeaseID  string // treehouse lease identity, "" for git
	Holder   string // "ak:<lane>"
	Pool     string // treehouse pool root
}
```

The provider only hands out a directory. Branch work stays in the kernel's hardened git (`internal/devlane/git.go:55`): after `Acquire`, the kernel itself runs `git fetch origin <base>` and then `git switch -c ak/<lane> origin/<base>`, or `git switch ak/<lane>` when the branch exists. Then it checks `rev-parse --show-toplevel` and the branch, as `EnsureWorktree` does today (`git.go:400-414`). This keeps today's base semantics (always `origin/<base>`, never a local base that's ahead of it) and keeps branch handling the same for both providers.

`gitProvider` wraps today's `EnsureWorktree` and `RemoveWorktree` unchanged, and only serves lanes created before the change. The lane row gets the allocation columns. Lanes from before the change read as `git`, so a running lane never switches provider. Once none are left, `gitProvider` can go.

`treehouseProvider`:

- Preconditions, checked at every acquire (R8). The provider refuses to run, and the lane fails with advice, when any of these is true: the user-level treehouse config defines lifecycle hooks (they run shell commands in the checkout under the supervisor), the repo has a committed `.worktreeinclude` I haven't approved for this repo, or the treehouse version is outside the verified range. Treehouse v3.1.8 ignores repo-level hooks, and the version check is what keeps that true.
- Acquire, in order:
  1. Write an `acquire` intent row for the lane.
  2. Run `treehouse status --json` and look for a slot whose lease holder is `ak:<lane>`. If there is one, adopt it, save the allocation and stop. This covers a crash between a successful `get` and saving the path, so a lane never ends up holding two slots.
  3. Otherwise run `treehouse get --lease --json --unique-leaf --lease-holder ak:<lane>` in the repo, without `-b` and without `--base`, so the slot comes back detached and the kernel does the branch work above.
  4. Save the lease id, holder, pool and path on the lane, then clear the intent.
- If the branch switch fails because `ak/<lane>` is checked out in another slot, the kernel finds that slot by holder and adopts it. A slot it can't attribute is left alone and the lane fails with advice. The kernel never steals a slot.
- Release: every cleanup guard the kernel has today runs first, whichever provider is in use. That covers the landed check (`internal/supervisor/captain.go:526-556`) and the submodule and nested-repo refusals (`captain.go:751`). Then the kernel writes a `release` intent and runs `treehouse return --if-lease-id <id> --if-lease-holder ak:<lane> <path>`. After that it deletes `ak/<lane>` in the repo and clears the intent. If the conditional return refuses because the lease has changed hands, the kernel treats the slot as already released and touches nothing. A replay after a crash then can't reset someone else's checkout.
- `return` is destructive even without `--force`. It resets the slot, removes seeded files and runs `git clean -fd`. That's why the guards run before it and not after. Ignored files outside the seed inventory can survive into the next lane, so lanes on treehouse treat a slot's ignored files as untrusted cache, and the brief says so.
- Review lanes use treehouse too. The kernel acquires a detached slot and checks out the commit under review with its own git, then returns the slot when the review ends.

Selection: there's no setting. Every new lane uses treehouse. The checks run in two places:

- `check_setup` and the submit preflight (`internal/captain/service.go:224-235`) check that `treehouse` is on `PATH`, that its version is in the verified range, and that the user-level config has no lifecycle hooks. A failure refuses the submit with "not submitted" and the fix, as a missing tmux does today.
- Acquire checks the R8 preconditions again, plus the repo's `.worktreeinclude`, since config can change between submit and launch. A failure fails the lane with the fix. Once it's fixed, `retry_lane` runs it.

Today there's no `~/.config/treehouse/config.toml`, so no user-level hooks exist and the precondition passes.

"Latest main" means `origin/<base>` right after the kernel's own fetch. Treehouse's `--base` prefers a local base that's ahead of origin, and a local `main` on this machine is often stale or carries my own commits, so the kernel never uses either.

Treehouse still fetches on `get` unless told `--no-fetch`, and the kernel fetches again before the branch switch. The provider passes `--no-fetch` to `get`, so each acquire fetches once. Seeded dependencies are removed on return and copied again on the next acquire, so the speedup comes only from reusing the checkout and from build output that stays in ignored files. The benchmark in phase 1 measures fetch, checkout and seeding separately before any of this is built (Q1).

### One skill per job (R9, first phase)

Every skill a session can load goes in one registry, a table in `~/AGENTS.md` mirrored to venkata91/myconf: job, the one skill that owns it, who loads it (captain, worker or both), and how it starts (auto or typed only). A skill that isn't in the table gets disabled. A new skill goes in only after a conflict check against the table: does it claim a job that's already owned, and does its description trigger on the same words as another skill's?

The audit for this doc found these conflicts in what I have installed or planned:

| Job | Skills that claim it | Keep |
|---|---|---|
| Requirements interview | relay `clarify`, mattpocock `grill-me`/`grilling`, superpowers `brainstorming` | `clarify`. `grill-me` stays, typed only. `brainstorming` not installed. |
| Plan or spec | relay `plan`, mattpocock `to-spec`, superpowers `writing-plans`, yolo `architect-and-design` | `plan` per PR, `architect-and-design` for design docs. `to-spec` and `writing-plans` not installed. |
| TDD | relay `implement`, superpowers `test-driven-development`, mattpocock `tdd` | `implement` |
| Debugging | superpowers `systematic-debugging`, mattpocock `diagnosing-bugs` | `diagnosing-bugs` (ADR-8) |
| Evidence before done | relay `validate`, superpowers `verification-before-completion`, yolo `prepare-pr` | `validate`. `prepare-pr` only when I ask for a scorecard. |
| Gate and ship my own PR | relay `open-pr`/`deliver-pr`, `no-mistakes`, built-in `pr-stack`, `git-spice-workflow`, kernel delivery | kernel delivery in lanes, `no-mistakes` inline. Others off in workers. |
| Review my own change | relay `review`, kernel review lane, no-mistakes review step, `code-review` agent | one per lane by the R7 precedence |
| Review other people's PRs | relay `review-pr`, my `oss-pr-review`, `agent-kernel` report lane | `oss-pr-review`, extended (ADR-7). A report lane runs it in the background. |
| Write in my voice | `write-like-me` skill (profiles Ronak), `~/write-like-me.md` (mine) | `~/write-like-me.md`. The skill gets disabled or rewritten from my file. |
| Worktrees | treehouse, relay, superpowers `using-git-worktrees`, kernel | kernel through treehouse |

### Worker skill pack

1. A new plugin directory in this repo, `plugins/agent-kernel-worker/`, with `skills/` holding pinned copies of relay `implement`, `simplify` and `validate`, and mattpocock `diagnosing-bugs`. Copies are pinned to a commit and carry their MIT license notices. A `make sync-worker-skills` target refreshes them from upstream, and the refresh is a reviewed change.
2. Workers get their own `COPILOT_HOME` at `$AK_HOME/worker-home`, and the Copilot adapter passes the pack as a second `--plugin-dir`. Claude gets the same through its settings file.
3. Q2 is answered. A spike on Copilot 1.0.126 ran `COPILOT_HOME=<empty dir> copilot --plugin-dir <test pack> -p ...` and asked for the skill list. It came back with the test pack's skill plus the three built-ins (`customize-cloud-agent`, `github-pr-media`, `pr-stack`). None of `~/.copilot/skills`, none of the installed plugins and none of `~/.agents/skills` loaded, and login still worked. Copilot's docs say `~/.agents/skills` is skipped when `COPILOT_HOME` points elsewhere. So the worker home is an allow list, which is better than `disabledSkills`, a deny list that misses every new captain skill. What's left to add:
   - `settings.json` in the worker home sets `disabledSkills: ["pr-stack", "customize-cloud-agent", "github-pr-media"]`, so the built-in that stacks PRs can't load.
   - Project skills (`.github/skills`, `.agents/skills`, `.claude/skills` in the worktree) still load. The worker-home settings use `ignoredSkillsLocations` for those, so a repo can't bring a second TDD skill into a lane.
   - Session state lives in the worker home, so resume has to read from it. The adapter already sets the environment on every launch, which covers that.
4. The brief (`internal/devlane/brief.go`) says what the pack is for, in one paragraph. It doesn't restate the skills.
5. The pinned copy of relay `implement` replaces "stop and surface" with superpowers' "Rulings, not stalls" (obra/superpowers `skills/subagent-driven-development/SKILL.md:17-31`). On a conflict, an ambiguity or a plan defect, the worker decides, writes `Ruling: <what> - <why> - <cost if wrong>` in its report and keeps going. It stops and asks only for four things: an irreversible or destructive action, a security-sensitive one, a side effect outside the worktree (a push, a publish, a merge), or a plan so broken that every path is a guess. The kernel shows the rulings when the lane finishes, so I can undo a wrong one. The brief says the same in one line, since it's what keeps lanes from parking on questions.

Not in the pack, on purpose: `open-pr`, `deliver-pr`, `pr-fix`, `rebase`, `no-mistakes`, `pr-stack`, every superpowers skill and its SessionStart hook, `implement-spec`, `to-spec`, `to-tickets`.

### Delivery and review

- Per-repo default delivery (N1): the repo registry already stores delivery (`add_repo` takes `delivery`). For repos where `git remote get-url no-mistakes` works, I set `delivery: no-mistakes` once.
- Review precedence (R7), first match wins:
  1. The lane's own `review` setting.
  2. The repo's `review` setting from `repo_checks`.
  3. If delivery is `no-mistakes` and the repo's `.no-mistakes.yaml` on the default branch has the review step on, the kernel review is off.
  4. Otherwise the kernel review is off, as today. Turning it on per repo is my call.
  The kernel writes the chosen review source on the lane, so `show_lane` says which review ran or why none did. This extends the existing lane-then-repo precedence in `internal/devlane/checks.go:138-163`.
- Kernel checks stay as the fast gate before handoff, so a broken build goes back to the worker in the lane rather than failing later in the pipeline.
- N2 (later): after handoff, a timer runs `no-mistakes axi status` in the worktree and raises a `review` attention item when the pipeline stops on a judgment call. This goes through the same effect and event rows as other outside calls.

### Captain-side skills

From firstmate, rewritten without its paths and state (ADR-10):

- The one-owner and trigger-hygiene rules (firstmate `.agents/skills/firstmate-coding-guidelines/SKILL.md`, "One-owner rule" and "Trigger hygiene") become the written rules for the R9 registry. Each contract is stated in full once and everything else points to it. Every skill names its load trigger in its description, or it doesn't go in.
- `diagnostic-reasoning` becomes the checklist the captain uses to brief a bug-investigation report lane and to judge its findings: separate the trigger, the masking condition and the symptom, compare against a working path, name the smallest change that should flip the result, and look for disconfirming evidence. It sits alongside the worker's `diagnosing-bugs`: one skill guides the briefing, the other does the debugging.
- `validation-supervision` becomes the rules for answering no-mistakes gate questions once N2 surfaces them.
- `stow` (firstmate `skills/stow`, the standalone copy) is installed as is, for the end of long inline sessions.


Installed in the captain: mattpocock `grill-me` and `to-tickets`, copied in by hand rather than through the marketplace, so the rest of his 27 skills don't come with them. Both have `disable-model-invocation: true`, so they run only when I type them and can't fight `clarify` or `plan` for a prompt. `to-spec` is left out because `plan` and `architect-and-design` already own that job. Superpowers isn't installed in the captain. Its SessionStart hook loads into every session, and `brainstorming` says it must run "before any creative work", which would start a second planning chain next to `clarify`.

`to-tickets` publishes to an issue tracker after `/setup-matt-pocock-skills`. I use its local mode, one file per ticket, so nothing goes to GitHub without my approval. Each ticket becomes one `submit_task` call, in dependency order. Until the kernel has lane dependencies, I submit a ticket only after its blockers are done (N3).

## 6. Migration plan

| Phase | Work | Gate to move on | Effort |
|---|---|---|---|
| 0 | Skill registry in `~/AGENTS.md` (mirrored to venkata91/myconf). Disable what it doesn't list. Extend `oss-pr-review` (ADR-7) and switch voice to `~/write-like-me.md`. Install `grill-me` and `to-tickets` by hand. Set `delivery: no-mistakes` on repos that have the gate. | A captain session lists exactly the registry's captain skills. | 1 day |
| 1 | Worker home and skill pack: `$AK_HOME/worker-home` with `disabledSkills` and `ignoredSkillsLocations`, the pinned pack, the second `--plugin-dir`. | A report lane lists only the pack plus no built-ins, and login and resume work across a supervisor restart. | 1 day |
| 2 | `WorktreeProvider` and `Allocation` with `gitProvider`. No behavior change. Run the benchmark on the monorepo and one small repo, timing fetch, checkout and seeding apart. | Full test suite green, a lane runs as before. Benchmark numbers written into Q1. | 1.5 days |
| 3 | `treehouseProvider` for every new lane, review lanes included: setup and preflight checks, preconditions at acquire, holder adoption, intent rows, conditional return, version check. | Tests in section 7 pass, including the real-binary ones. Ten real lanes on a small repo, then five on the monorepo, with no lost work and no leaked lease. | 4 days |
| 4 | Review precedence and the recorded review source. | A no-mistakes lane delivers with one AI review, and `show_lane` names it. | 1 day |
| 5 (later) | N2 pipeline status, N3 lane dependencies, N4 Lavish board. | Separate design notes. | open |

Total for phases 0 to 4: about 8.5 days. Phases 0 and 1 come first because R9 is the problem I feel every day, and they don't depend on treehouse. Phase 3 is the one most likely to grow. Until phase 3 ships, lanes stay on git. After it ships there's no per-repo rollback. Rolling back means reverting the release, and lanes already on treehouse keep their provider until they close.

## 7. Test strategy

- Provider contract tests run against both providers: first launch, a relaunch with a saved allocation, an existing branch, cleanup refused for unlanded work and for submodules or nested repos, discard of unlanded work, and a missing worktree on release.
- Treehouse is faked by a script on `PATH` that records its arguments and plays back JSON, the way `internal/devlane/ghfixture_test.go` fakes `gh`. The fake checks that `get` never gets `-b` or `--base` and that `return` always carries `--if-lease-id` and `--if-lease-holder`.
- Crash tests in `internal/devlane/crash_test.go` gain cases that kill the supervisor between `get` and saving the allocation, between the branch switch and launch, and between `return` and deleting the branch. After a restart the lane must reach the same state as without the crash, and hold exactly one lease.
- Replay test: after a completed return, a second consumer leases the same slot, and a replayed release must leave that slot untouched.
- Setup and precondition tests: a missing binary, an unverified version and a user-level hook each refuse the submit with "not submitted" and the fix, extending `internal/captain/setup_test.go`. A hook or unapproved `.worktreeinclude` that appears after submit fails the lane at acquire, and no lane ever gets a git worktree.
- Real-binary tests, run when `AK_TEST_TREEHOUSE=1` against a scratch repo with a local bare origin: base taken from `origin/<base>` while the local base is ahead, a modified seed file, a nested repo, files left behind for the next lane, and a return cut short.
- Skill pack: an adapter test checks that `launch.sh` sets `COPILOT_HOME` to the worker home and has both `--plugin-dir` flags, and that the worker home's `settings.json` has the `disabledSkills` and `ignoredSkillsLocations` entries. A manual check runs one report lane in a repo with a `.github/skills` folder and reads the session log for the skills that loaded.
- Registry: a script lists the skills a captain session and a worker session load and diffs them against the registry table. It runs after any skill install.
- Review precedence: one table-driven test over lane setting, repo setting, delivery and the pipeline's review step, checking the review that runs and the source recorded on the lane.

## 8. Risks

Doing it:

- Lost work if a slot goes back to the pool with unpushed commits. `return` resets and cleans the slot even without `--force`. Mitigation: every kernel cleanup guard runs before `return`, leases block prune and reuse, and only discard passes `--force`.
- Running repo or worker code under the supervisor. Treehouse's git calls lack the kernel's hook and filter protections, and user-level lifecycle hooks run shell commands in the checkout. Mitigation: the provider never asks treehouse for branch work, and it refuses to run when hooks or an unapproved `.worktreeinclude` are present (R8).
- A replayed release resetting another consumer's slot. Mitigation: conditional return on lease id and holder, and release intent rows.
- Leftover ignored files passing from one lane to the next. Mitigation: the brief treats them as untrusted cache. The real-binary test checks what survives.
- Treehouse flags change. v3 already moved `get` to `--lease`. Mitigation: the version check, and the fake tests pin the expected arguments.
- Treehouse hooks fail without failing the caller (treehouse `internal/hooks/hooks.go:1-18`). The precondition refuses hooks for kernel lanes, so this applies only to my own inline `treehouse get`.
- Slots share the leaf name `<repo>` by default, and tools that key on the directory name see all slots as one checkout. Mitigation: pass `--unique-leaf` for lanes.
- Hiding skills is mistaken for a safety boundary. It isn't one: workers still run with my credentials (R3). The doc and the brief both say so.
- The worker home has its own settings, so a setting I change for the captain (a model, say) doesn't reach workers. The adapter writes the worker-home `settings.json` on launch from a short list of keys it copies.
- With no fallback, a broken treehouse release or a bad user config stops every new lane until it's fixed. Mitigation: the version range check refuses an unverified release at submit, with the fix, before any lane starts. I upgrade treehouse on purpose and bump the verified range after the real-binary tests pass.
- Relay's `implement` and `validate` were written for inline sessions. If a copy tells the worker to ask the user, the worker asks through the kernel and the lane waits. The pinned copy can be edited for lanes since it's ours.
- Pinned skill copies get stale. `make sync-worker-skills` and the commit pin make updating a reviewed change.
- Upstream numbers in this doc (stars, versions) come from the research pass on 2026-12-13 and will change.

Not doing it:

- Slow cold worktrees on big repos stay, and every lane reinstalls dependencies.
- A worker can still ship through `open-pr` or the no-mistakes skill, and the only guard is the brief.
- Lanes keep paying for two or three AI reviews.

## 9. Decision records

ADR-1. agent-kernel is the only orchestrator.
Context: firstmate, relay programs and agent-kernel all run a captain with a crew. Decision: lanes run only through agent-kernel. Relay runs inline single-PR work and PR reviews when I ask, and firstmate isn't run on the same repos. Why: Copilot support, typed state in SQLite, and rules-first supervision. Result: firstmate ideas (treehouse, stow tiers, the bearings board) come in as parts, not as a second controller.

ADR-2. Treehouse for every lane, with no fallback.
Context: worktree code is concrete git (`git.go:250-425`), and cold worktrees on the monorepo are slow. v0.2 made treehouse opt-in. Decision (v0.3, mine): every new lane, review lanes included, uses treehouse behind a `WorktreeProvider`. A missing or unverified treehouse refuses the submit, and a failed precondition fails the lane. Neither falls back to git. Why: one worktree path to reason about and test, and warm slots everywhere. A fallback would hide a broken setup behind slow lanes. Result: treehouse is a required dependency checked by `check_setup`, `gitProvider` lives only until the lanes from before the change close, and the benchmark tunes the pool rather than deciding whether to ship.

ADR-3. Workers get a fixed skill pack and no delivery or worktree skills.
Context: workers inherit my whole `~/.copilot`. Decision: the pack is set at launch, and the captain-side skills are hidden from workers if the spike shows that's safe. Why: R3 should hold through how the worker is launched, and not only through prompt text. Result: the pack has to be kept in sync with upstream.

ADR-4. Relay owns TDD and verification, Pocock owns debugging and ticket splitting, superpowers isn't installed.
Context: v0.2 put superpowers TDD and verification in workers. A closer read showed relay `implement` and `validate` already do both, with different rules (section 11.1). Decision: workers get relay `implement`, `simplify`, `validate` and Pocock's `diagnosing-bugs`. The captain gets Pocock's `grill-me` and `to-tickets`, typed only. Why: R9, and the superpowers bootstrap hook and `brainstorming` would start a second planning chain. Result: two upstreams to track, relay and Pocock, and they already share vocabulary (seams, tracer bullets).

ADR-5. At most one automatic AI review per lane.
Context: relay, the kernel and no-mistakes can each review. Decision: the precedence in section 5. A no-mistakes lane skips the kernel review only when the pipeline's own review step is on, and relay's review phase isn't in the worker pack. Why: R7. Result: a lane outside no-mistakes still gets no AI review unless I turn it on, which is today's default, and `show_lane` says so.

ADR-6. The provider hands out directories, and the kernel keeps the branch work.
Context: treehouse can create branches (`get -b`) and pick a base (`--base`), but its git runner doesn't carry the kernel's hook and filter protections, and it prefers a local base that's ahead of origin. Decision: acquire detached, then branch with the kernel's own git from `origin/<base>`. Why: R8 and the same base for every provider. Result: `get -b` and `--base` go unused, and the kernel fetches once per lane as it does today.

ADR-7. `oss-pr-review` owns reviewing other people's PRs, extended with parts of `review-pr`.
Context: relay `review-pr` and my `oss-pr-review` both review someone else's PR, and no-mistakes doesn't do this job. Decision (v0.3, mine): option A in section 11.4. `oss-pr-review` gains the finding ledger, `git -C` reads at pinned SHAs, and a pending draft review. Voice comes from `~/write-like-me.md`. `review-pr` gets disabled. Why: R9, and it keeps my priorities and evidence bar. Result: one skill of mine to maintain, and relay's review CLI is no longer used.

ADR-8. `diagnosing-bugs` is the debugging skill in lanes.
Context: relay has no debugging skill, and both superpowers `systematic-debugging` and Pocock's `diagnosing-bugs` fill the gap. Decision (v0.3, mine): `diagnosing-bugs`. Why: it stands alone, while `systematic-debugging` tells the model to use `superpowers:test-driven-development` and `superpowers:verification-before-completion`, which this design leaves out (R9). It's 138 lines against 283 plus four extra files. It keeps going on its own hypothesis ranking when I'm away, and it writes the regression test before the fix, as relay `implement` does. Result: when a bug can't be reproduced, the worker asks through the kernel and the lane waits.

ADR-9. Workers decide and record instead of stopping.
Context: scout lane lcaf8a4 found that superpowers as a whole set doesn't fit workers. Its startup hook (about 800 tokens a session) tells the model to invoke a skill on "even a 1% chance" it applies, and its chained skills make worktrees, run extra reviews and ask me to choose merge, push or PR. Its plan runner does have the best rule for running without me: "Rulings, not stalls". Decision (v0.4, mine): keep relay plus `diagnosing-bugs` and add that rule to the pinned `implement`. Why: fewer parked lanes, without a second skill set. Result: a wrong ruling costs rework I can see and undo, and the pinned copy diverges from upstream relay by that one section.

ADR-10. Parts from firstmate, not firstmate.
Context: firstmate is an orchestrator, a peer of agent-kernel (ADR-1). Its 33 skills are captain procedures, all but `stow` marked internal to a firstmate home, and it has no planning, TDD or review skill. Decision (v0.4, mine): take the one-owner and trigger-hygiene rules, `diagnostic-reasoning`, `validation-supervision` and `stow`, rewritten where they assume firstmate's paths. Why: they fill captain-side gaps nothing else covers. Result: three short adapted procedures to keep, and `stow` as an upstream.

## 10. Open questions

- Q1. How much faster is `treehouse get` on a warm pool, plus the kernel's own fetch and switch, than today's path on the 2 GB monorepo? Phase 2 measures it. The answer sets pool size and expectations. It no longer decides whether treehouse ships.
- Q2. Answered in v0.3: a worker-only `COPILOT_HOME` works on 1.0.126, as an allow list (section 5, worker skill pack). Still to check in phase 1: resume across a supervisor restart.
- Q5. Can the R8 preconditions be read reliably from treehouse's user config, or does treehouse need a flag that turns hooks off for one call? There's no user config on this machine today. If a flag is needed, that's a request to send upstream.
- Q3. Should relay's `review-pr` move to treehouse for its checkouts as well? It's someone else's repo, so that would be a change to send upstream, not one I make here.
- Q4. Does a no-mistakes lane need the kernel's checks at all if the pipeline runs the same tests? Today they catch a broken build earlier and cheaper, so I keep them until the numbers say otherwise.

## 11. Skill comparisons

### 11.1 Superpowers against relay (why superpowers is out)

| Job | Relay | Superpowers | Verdict |
|---|---|---|---|
| TDD | `implement`: tracer bullets, one failing test per cycle, never refactor while red, a reproduction test first for bugs | `test-driven-development`: the same red, green, refactor, plus an "Iron Law" that deletes code written before its test, and exceptions that need "your human partner" | Same job, different rules. Keep relay. |
| Evidence before done | `validate`: runs the repo's gates in order, never masks a failure, every acceptance criterion needs evidence | `verification-before-completion`: run the command and read the output before claiming done | Relay's is a superset. Keep relay. |
| Debugging | nothing beyond the reproduction test | `systematic-debugging`: no fix before a root cause, four phases | A real gap. Filled by `diagnosing-bugs` (ADR-8). |
| Planning | `clarify`, `plan` | `brainstorming` (auto-loads before "any creative work"), `writing-plans` | Conflict. Keep relay. |

### 11.2 Superpowers against no-mistakes

They sit at different points, so this was never a choice between the two.

| | Superpowers skills | no-mistakes |
|---|---|---|
| When it runs | while the worker writes code | after a commit is pushed to the `no-mistakes` remote |
| What it is | instructions the model follows | a pipeline in a disposable worktree: intent, rebase, review, test, document, lint, push, PR, CI |
| Can it fail a change | no, it's guidance | yes, findings park the step until I approve, fix or skip |
| Fixes things | the worker, as it goes | auto-fix runs per step, up to a limit, then asks me |
| Overlap with my setup | TDD and verification overlap relay | review overlaps the kernel review lane (R7 handles it). Test and lint overlap kernel checks, which stay as the cheaper first gate (Q4). |

The useful pairing is relay's in-lane skills to write the code, kernel checks as the fast gate, and no-mistakes as the one review and ship gate on repos that have it.

### 11.3 Matt Pocock against superpowers

They conflict only if both are installed captain-side. `brainstorming` and `grill-me` both interview me before work starts, and `writing-plans` and `to-spec` both write the plan. Leaving superpowers out removes that. The real overlap is with relay: `clarify` asks one question at a time, while Pocock's grilling asks a whole round of numbered questions with a recommended answer for each. `to-spec` covers the same ground as `plan`. So `clarify` and `plan` stay the default chain, `grill-me` is there when I want the harder interview and type it, and `to-tickets` is the only Pocock skill with a job nothing else does.

### 11.4 Reviewing other people's PRs

no-mistakes is out. It gates my own pushes and would push or open a PR. That leaves two skills, and either can run inline or in a kernel report lane with `pr`.

| | relay `review-pr` | my `oss-pr-review` |
|---|---|---|
| Priorities | AGENTS.md compliance, `review` and `simplify` roles in report mode | correctness, then robustness, scalability, performance. Ambiguous trade-offs flagged. |
| Evidence bar | confidence-scored findings | every Critical and High needs a source trace, a test or a repro. Facts and guesses kept apart. Third-party behavior checked against the pinned upstream source. CI matrix cells checked. |
| Follow-up rounds | finding ledger with stable IDs in `~/.relay/reviews/`, re-verified each round | re-review section, no ledger |
| Untrusted code | reads only through `git -C` at pinned SHAs and never runs from the checkout | own `/tmp` worktree, runs repros and tests there |
| Output | a pending draft review on GitHub | drafted comments, I post after approving |
| Voice | the `write-like-me` skill, which profiles Ronak | its own comment voice rules |

My recommendation is to make `oss-pr-review` the one skill and add three things from `review-pr`: the finding ledger, the `git -C` trust boundary for reading code (repros still run in a throwaway worktree), and leaving a pending draft review instead of loose text. Voice comes from `~/write-like-me.md`. `review-pr` then gets disabled. This keeps the priorities and evidence bar I wrote for myself. Relay's ledger is the one feature I'd miss most on long multi-round reviews.

### 11.5 Whole superpowers against the chosen set (scout lane lcaf8a4)

The scout read obra/superpowers@522986d, mattpocock/skills@8497ce4 and the installed relay skills. Its main facts, each checked against the source:

- The startup hook injects `using-superpowers` on startup, clear and compaction, and that skill says "If you think there is even a 1% chance a skill might apply... you ABSOLUTELY MUST invoke the skill". Its only opt-out is for subagents, and a lane worker is a full session.
- The skills chain through "REQUIRED SUB-SKILL" lines and shared scripts: brainstorming, writing-plans, the plan runners, then TDD, verification, worktrees, review and finishing. Taking the plan runner alone pulls in the worktree and finishing skills.
- `finishing-a-development-branch` asks me to pick merge, push or PR, and runs `git merge`, `git push` and `git branch -D`. `brainstorming` won't let any code start until I approve a design. Both stop a `--no-ask-user` worker.
- Size: about 11.6k lines across superpowers, against about 2k for the relay and Pocock skills in this design.
- What superpowers does better: "Rulings, not stalls" (ADR-9), and stricter wording in its TDD, debugging and verification rules.

### 11.6 firstmate

firstmate competes with agent-kernel, not with the skill sets. It covers orchestration, away mode, recaps, stuck-worker recovery, gate supervision and landing, and leaves planning, TDD and review to the agent CLI and the no-mistakes pipeline. Four parts come over (ADR-10).

## Review incorporation summary

- Critical issues resolved: 1 (treehouse running hooks and unhardened git under the supervisor, now R8, the preconditions and ADR-6).
- High issues resolved: 4. Acquire now adopts by lease holder before getting a new slot. Release uses `--if-lease-id` and `--if-lease-holder` with intent rows. All cleanup guards run before the destructive `return`. R3 now says skill hiding lowers the odds and doesn't enforce anything.
- Medium issues resolved: 4. The worker-home login premise is corrected, with `disabledSkills` as an alternative. The base comes from `origin/<base>` through the kernel's own git. R7 and ADR-5 now say at most one automatic review, with a written precedence. A benchmark phase comes before the treehouse build, and the estimate went from about 6 to about 9 days.
- Deferred: nothing. Q5 is new and comes from the hooks finding.
- v0.3 author changes: treehouse default (ADR-2), R9 and the registry as phase 0, the superpowers skills dropped (ADR-4), Q2 answered by a spike, ADR-7 and ADR-8 added.
- v0.4 author changes: ADR-9 (rulings in workers), ADR-10 (firstmate parts), sections 11.5 and 11.6.

---

Note for the author: I kept "harness" out of the prose and said "agent CLI" instead, even though the code calls them harnesses. Star counts and versions are from today's research pass and are the first things to go stale.
