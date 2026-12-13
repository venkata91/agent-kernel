# Composing the agent toolchain around agent-kernel

**Status:** Proposed
**Author:** vsowrirajan

## Version history

| Version | Date | Summary |
|---|---|---|
| 0.1 | 2026-12-13 | First draft |
| 0.2 | 2026-12-13 | Review feedback: treehouse safety and the lease contract, R3 and R7 reworded, the worker-home login premise fixed, a benchmark before any treehouse work |
| 0.3 | 2026-12-13 | My decisions: treehouse for every lane with no git fallback, and one skill per job goes first. Superpowers TDD and verification dropped since relay already covers them. Pocock's `diagnosing-bugs` for debugging. Q2 answered by a spike. Skill comparisons added (section 11). |
| 0.4 | 2026-12-13 | Scout lane lcaf8a4 compared superpowers with relay plus Pocock. Workers keep relay plus `diagnosing-bugs` and pick up superpowers' "Rulings, not stalls" rule (ADR-9). Four firstmate parts come over (ADR-10). |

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

Most of the dozen or so agent tools on my machine want the same few jobs. Four of them make git worktrees. Three decide when a change ships, four run a code review and four write planning docs. Nothing says which one wins, so the agent in front of me picks one per session... and a worker in a lane can pick a different one.

Here's what that looks like:

- agent-kernel cuts lane worktrees with plain `git worktree add` under `~/.agent-kernel/worktrees/<lane>` (`internal/devlane/git.go:250-260`). Relay cuts its own under `<repo>/.worktrees/` and `/tmp/relay-reviews/` (relay `README.md`, "Relay-managed state"), and firstmate and treehouse keep a third pool under `~/.treehouse/`. The supervisor fetches on every new lane (`git.go:253`). On the 2 GB monorepo that fetch held up lane l4b7fdf's launch for minutes, and every fresh worktree starts without dependencies or build caches.
- A Copilot worker launches with my normal `COPILOT_HOME` and only adds a run-local `--plugin-dir` (`~/.agent-kernel/runs/l4b7fdf/1/launch.sh`, built in `internal/adapter/copilot/copilot.go:194-200`). So every lane sees every skill in `~/.copilot/skills` (relay's `deliver-pr`, `open-pr`, `pr-fix`, `rebase`) and every installed plugin (`no-mistakes`, the agent-kernel captain skill, `prepare-pr`). The agent-kernel MCP server is off for workers (`--disable-mcp-server agent-kernel`). But a worker can still follow `open-pr` and push its own PR, or follow `using-git-worktrees` and make a worktree inside a worktree. The lane brief is the only thing in the way.
- One change can get reviewed four times: by relay's `review` phase inside `deliver-pr`, by the kernel's review lane (`docs/checks-and-review.md:17-25`), by the no-mistakes pipeline and by a human on the PR. Every AI pass costs tokens and minutes, and nobody chose to run more than one.
- Planning has three chains that overlap: relay `clarify` then `plan`, superpowers `brainstorming` then `writing-plans`, and Matt Pocock's `grill-me`, `to-spec`, `to-tickets`. Then there's `architect-and-design` from the yolo plugin.

If we leave it, I keep paying for slow cold worktrees and for reviewing the same diff twice, and I keep hoping no worker ships on its own.

## 2. What exists today

### Tools and what each one owns

| Tool | Where | What it owns |
|---|---|---|
| agent-kernel | `~/git/agent-kernel`, plugin in `~/.copilot/installed-plugins/agent-kernel` | Lanes: worktree, worker in tmux, checks, optional review lane, delivery (`pr`, `push`, `local`, `no-mistakes`), memory notes, attention items. Never merges. |
| relay | `~/git/relay` (ronaknnathani/relay), skills in `~/.copilot/skills` | In-session workflow `deliver-pr` (clarify, plan, implement, simplify, review, validate, open-pr), `stack-ship`, Herdr programs with a `tl` agent, `relay pr watch`, `relay review` for other people's PRs. |
| treehouse v3.1.8 | `~/.local/bin/treehouse` | A pool of reusable worktrees with durable leases (`get --lease --json -b <branch> --base <base> --lease-holder <label>`, `return`, `status --json`, `prune`). Seeds ignored files from `.worktreeinclude`. Runs lifecycle hooks. |
| no-mistakes v1.106.1 | `~/.local/bin/no-mistakes` | A local git remote that gates a push: review, test, docs, lint, push, PR, CI. Has an agent interface, `no-mistakes axi`. |
| firstmate | `~/git/firstmate` | A captain-and-crew agent distro written in shell scripts. Uses treehouse for every crewmate (`bin/fm-spawn.sh:150-161`) and ships via no-mistakes, direct PR or local. Its verified primary agents are Claude Code, Grok, Pi, Codex, OpenCode, Cursor and agy (README "Recommended harnesses"). Copilot CLI isn't one of them. |
| stow | `firstmate/skills/stow` (standalone) and `.agents/skills/stow` (firstmate-only) | Sweeps a session for durable facts and files them in existing memory files, with decay tiers. |
| bearings | `firstmate/.agents/skills/bearings` | Fleet digest from firstmate state, with an optional Lavish board. It reads firstmate's `data/` and `state/`, so it won't work outside firstmate. |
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

- Worktrees have no interface, just concrete git calls (`git.go:250-425`). Three call sites go through `devlane.EnsureWorktree` and `devlane.RemoveWorktree`: launch (`internal/supervisor/runs.go:646`), discard (`internal/supervisor/captain.go:577`) and cleanup (`captain.go:772`). Review-lane teardown is a fourth (`internal/supervisor/review.go:203`).
- Worker launch: `copilot.go:194-200` and `internal/adapter/claude/claude.go:115-177` write `launch.sh`. The Copilot side already passes `--plugin-dir`, so a skill pack can use the same flag.
- Delivery: `internal/devlane/deliver.go:13-37,81-118` already has the `no-mistakes` mode. It needs a `no-mistakes` remote and pushes the checked head there. After the push the kernel doesn't follow the pipeline.
- Forge has an interface (`internal/devlane/forge.go:20-29`), and so do agent CLIs (`internal/adapter/adapter.go:84-127`). Those are the patterns to copy.

## 3. Requirements

Must have:

- R1. Every job has one owner: worktrees, orchestration, delivery gate, AI review, planning, memory. When a second tool can do the same job, the doc says when it's allowed to.
- R2. Lanes can come from a pre-warmed treehouse pool, and the kernel's safety rules still hold. Cleanup refuses unlanded work, and only discard throws work away.
- R3. A worker isn't handed skills that deliver, merge, open a PR or make worktrees, so it won't start those workflows by accident. That lowers the odds and enforces nothing. Workers run as me with `--yolo` and all my credentials (`README.md`, "Safety"), so a worker can still push with plain `git`. Enforcement belongs to the sandbox plan in `docs/sandbox.md`, which is out of scope here.
- R4. Every lane survives a supervisor restart, including one in the middle of a treehouse acquire or return.
- R5. Copilot CLI stays a supported captain and worker. It's my main agent, and Claude Code 2.1.346 is refused today.
- R6. Every new lane, review lanes included, gets its worktree from treehouse and branches from a freshly fetched `origin/<base>`. No fallback, no per-repo opt-out. If treehouse is missing, its version isn't verified or an R8 precondition fails, the kernel refuses the submit (or fails the lane at launch) and says how to fix it, the same way it refuses today when tmux is missing. Lanes created before the change finish on git and never move.
- R7. A lane gets at most one automatic AI review. A written precedence decides which one, and turning review off is an explicit choice.
- R8. Kernel-owned git work keeps today's protections against code a worker planted (`internal/devlane/git.go:55`, `VISION.md`, "Worker text is data"), whichever worktree provider runs.
- R9. A session loads exactly one skill per job. Two loaded skills covering the same job is a bug, and fixing that comes before any other phase. Duplicates cost tokens and turns, and we can't predict which one the model picks.

Nice to have:

- N1. A per-repo default delivery, so repos that ran `no-mistakes init` ship through it without me asking each time.
- N2. no-mistakes pipeline status shows up in `needs_attention` after a handoff.
- N3. A large goal becomes several dependent lanes from a ticket graph (`to-tickets`).
- N4. A lane board in Lavish, the idea behind `/bearings lavish`.
- N5. Memory notes that decay, like stow's tiers.

Constraints:

- The kernel is one Go binary with one SQLite database (`VISION.md`, "Small, and upfront about gaps"). Treehouse joins git, tmux and the worker CLI as a required dependency that `check_setup` checks. Every other new tool stays optional.
- Rules first. If the code can make a choice, it doesn't go to a model or to prompt text.
- Never push, post or merge without my approval.

## 4. Options

### A. Keep everything, write conventions down

Install superpowers and the mattpocock skills next to what's there, and add a page to `~/AGENTS.md` saying which skill to use when.

- For: no code. Done in an afternoon.
- Against: R2 and R3 aren't met. Workers still see every skill and prose is the only guard. More skills means more overlap, and the superpowers SessionStart hook adds its bootstrap text to every session, workers included.

### B. Switch to firstmate as the orchestrator

Firstmate already puts treehouse, no-mistakes, stow and bearings together.

- For: it exists and gets daily use upstream.
- Against: Copilot CLI isn't a verified firstmate primary, so R5 fails. We'd trade a Go kernel with SQLite state and typed lane events for shell scripts with a model as supervisor, which goes against the kernel's rules-first choice. And the agent-kernel work, memory notes and Lavish flows would all have to be rebuilt.

### C. agent-kernel stays the controller, other tools plug in by job (recommended)

The kernel keeps lanes and delivery. Treehouse becomes the only worktree provider for new lanes, behind an interface. no-mistakes stays a delivery mode and can be a per-repo default. Workers get a small fixed skill pack with no delivery or worktree skills, and planning skills stay with the captain. I keep using relay's `review-pr` and phase skills, but stop running whole relay deliveries next to lanes.

- For: meets R1 to R9. The code change is contained to one interface, one provider and one launch change. Treehouse becomes required, and nothing else new does.
- Against: about 8.5 engineering days, mostly the treehouse safety and recovery work. A treehouse CLI change can break lanes, so the provider needs a version check like the agent CLI adapters have.

### D. Relay as the controller, agent-kernel as its runner

Relay's `tl` and `stack-ship` would send work to agent-kernel lanes instead of Herdr tabs.

- For: keeps relay's phase pipeline and PR watcher.
- Against: two controllers, each with its own state (`~/.relay/projects` and `ak.db`), that have to stay in sync. Relay programs need Herdr. And relay is someone else's repo (ronaknnathani/relay), so I'd be carrying a fork.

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
| Effort (eng days) | 0.5 | 3 to 5, plus rebuilds | about 8.5 | 10 or more |

Only C meets every must-have. Treehouse is the default because I chose it. The phase 2 benchmark still runs, but now it sets expectations and sizes the pool. It doesn't decide whether treehouse ships.

## 5. Recommended approach (option C)

### Who owns what

| Job | Owner | Others allowed when |
|---|---|---|
| Orchestration, lane state | agent-kernel | Relay `deliver-pr` only when I ask for inline work. Firstmate doesn't run on the same repos. |
| Worktrees for lanes | treehouse, through the kernel, always | none. Relay keeps its own checkouts for `relay review`, which the kernel doesn't run. |
| Worktrees for my own inline work | treehouse (`treehouse get`) | none |
| Checks before delivery | kernel checks | none |
| AI review of a lane | the kernel review lane or the no-mistakes pipeline | Never both by default (R7). |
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

No superpowers skills at all. Relay `implement` already does TDD as tracer bullets, one failing test per cycle, no refactor while red and a reproduction test first for bugs. Relay `validate` already won't accept "done" without evidence for every acceptance criterion. Superpowers `test-driven-development` and `verification-before-completion` do those same two jobs with different rules, so loading both breaks R9. Its TDD "Iron Law" also deletes code written before a test, and its exceptions say to ask a human partner, which a `--no-ask-user` worker can't do. Section 11.1 has the full overlap.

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

The provider hands out a directory and that's all. Branch work stays in the kernel's hardened git (`internal/devlane/git.go:55`). After `Acquire`, the kernel runs `git fetch origin <base>` itself, then `git switch -c ak/<lane> origin/<base>` (or `git switch ak/<lane>` if the branch exists). Then it checks `rev-parse --show-toplevel` and the branch, as `EnsureWorktree` does today (`git.go:400-414`). That keeps today's base rule (always `origin/<base>`, never a local base that's ahead of it), and both providers handle branches the same way.

`gitProvider` wraps today's `EnsureWorktree` and `RemoveWorktree` unchanged and only serves lanes created before the change. The lane row gets the allocation columns, and older lanes read as `git`, so a running lane never switches provider. When none are left, `gitProvider` can go.

`treehouseProvider`:

- Preconditions, checked at every acquire (R8). The provider refuses to run, and the lane fails with advice, if any of these hold. The user-level treehouse config defines lifecycle hooks (they run shell commands in the checkout under the supervisor). The repo has a committed `.worktreeinclude` I haven't approved for it. Or the treehouse version is outside the verified range. Treehouse v3.1.8 ignores repo-level hooks, and the version check is what keeps that true.
- Acquire, in order:
  1. Write an `acquire` intent row for the lane.
  2. Run `treehouse status --json` and look for a slot whose lease holder is `ak:<lane>`. If one exists, adopt it, save the allocation and stop. This covers a crash between a successful `get` and saving the path, so a lane never holds two slots.
  3. Otherwise run `treehouse get --lease --json --unique-leaf --lease-holder ak:<lane>` in the repo, without `-b` or `--base`. The slot comes back detached and the kernel does the branch work above.
  4. Save the lease id, holder, pool and path on the lane, then clear the intent.
- If the branch switch fails because `ak/<lane>` is checked out in another slot, the kernel finds that slot by holder and adopts it. A slot it can't attribute gets left alone, and the lane fails with advice. The kernel never steals a slot.
- Release: every cleanup guard the kernel has today runs first, whichever provider is in use. That's the landed check (`internal/supervisor/captain.go:526-556`) and the submodule and nested-repo refusals (`captain.go:751`). Then the kernel writes a `release` intent and runs `treehouse return --if-lease-id <id> --if-lease-holder ak:<lane> <path>`, deletes `ak/<lane>` in the repo and clears the intent. If the conditional return refuses because the lease changed hands, the kernel treats the slot as already released and touches nothing. So a replay after a crash can't reset someone else's checkout.
- `return` is destructive even without `--force`: it resets the slot, removes seeded files and runs `git clean -fd`. That's why the guards go first. Ignored files outside the seed inventory can survive into the next lane, so treehouse lanes treat a slot's ignored files as untrusted cache, and the brief tells the worker that.
- Review lanes use treehouse too. The kernel takes a detached slot, checks out the commit under review with its own git and returns the slot when the review ends.

There's no setting for any of this. Every new lane uses treehouse, and the checks run in two places:

- `check_setup` and the submit preflight (`internal/captain/service.go:224-235`) check that `treehouse` is on `PATH`, that its version is in the verified range and that the user-level config has no lifecycle hooks. A failure refuses the submit with "not submitted" and the fix, like a missing tmux does today.
- Acquire checks the R8 preconditions again, plus the repo's `.worktreeinclude`, since config can change between submit and launch. A failure fails the lane with the fix, and `retry_lane` runs it once that's sorted.

This machine has no `~/.config/treehouse/config.toml` today, so there are no user-level hooks and the precondition passes.

"Latest main" means `origin/<base>` right after the kernel's own fetch. Treehouse's `--base` prefers a local base that's ahead of origin. My local `main` here is often stale or carries my own commits, so the kernel uses neither.

Treehouse fetches on `get` unless told `--no-fetch`, and the kernel fetches again before the branch switch. The provider passes `--no-fetch` so each acquire fetches once. Seeded dependencies get removed on return and copied again on the next acquire. So I think the speedup comes only from reusing the checkout and from build output left in ignored files. The phase 2 benchmark times fetch, checkout and seeding separately before any of this gets built (Q1).

### One skill per job (R9, first phase)

Every skill a session can load goes in one registry: a table in `~/AGENTS.md`, mirrored to venkata91/myconf, with the job, the one skill that owns it, who loads it (captain, worker or both) and how it starts (auto or typed only). Anything not in the table gets disabled. A new skill goes in only after a conflict check against the table. Does it claim a job that's already owned? Does its description trigger on the same words as another skill's?

Here's what the audit found in what I have installed or planned:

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

1. A new plugin directory in this repo, `plugins/agent-kernel-worker/`, holds pinned copies of relay `implement`, `simplify` and `validate`, plus mattpocock `diagnosing-bugs`, under `skills/`. Each copy is pinned to a commit and keeps its MIT license notice. `make sync-worker-skills` refreshes them from upstream, and every refresh is a reviewed change.
2. Workers get their own `COPILOT_HOME` at `$AK_HOME/worker-home`, and the Copilot adapter passes the pack as a second `--plugin-dir`. Claude gets the same through its settings file.
3. Q2 is answered. A spike on Copilot 1.0.126 ran `COPILOT_HOME=<empty dir> copilot --plugin-dir <test pack> -p ...` and asked for the skill list. It got back the test pack's skill and three built-ins (`customize-cloud-agent`, `github-pr-media`, `pr-stack`). Nothing from `~/.copilot/skills`, the installed plugins or `~/.agents/skills` loaded, and login still worked. Copilot's docs say `~/.agents/skills` is skipped when `COPILOT_HOME` points elsewhere. So the worker home works as an allow list. That's better than `disabledSkills`, a deny list that would miss every new captain skill. Still to add:
   - `settings.json` in the worker home sets `disabledSkills: ["pr-stack", "customize-cloud-agent", "github-pr-media"]`, so the built-in that stacks PRs can't load.
   - Project skills (`.github/skills`, `.agents/skills`, `.claude/skills` in the worktree) still load. The worker-home settings list those in `ignoredSkillsLocations`, so a repo can't bring a second TDD skill into a lane.
   - Session state lives in the worker home, so resume has to read from there. The adapter already sets the environment on every launch, which covers it.
4. The brief (`internal/devlane/brief.go`) says what the pack is for in one paragraph and doesn't restate the skills.
5. The pinned relay `implement` swaps "stop and surface" for superpowers' "Rulings, not stalls" (obra/superpowers `skills/subagent-driven-development/SKILL.md:17-31`). On a conflict, an ambiguity or a plan defect, the worker decides, writes `Ruling: <what> - <why> - <cost if wrong>` in its report and keeps going. It stops to ask for only four things: an irreversible or destructive action, a security-sensitive one, a side effect outside the worktree (a push, a publish, a merge), or a plan so broken that every path is a guess. When the lane finishes the kernel shows the rulings, so I can undo a wrong one. The brief repeats this in one line, since it's what keeps lanes from parking on questions.

Left out of the pack on purpose: `open-pr`, `deliver-pr`, `pr-fix`, `rebase`, `no-mistakes`, `pr-stack`, every superpowers skill and its SessionStart hook, `implement-spec`, `to-spec`, `to-tickets`.

### Delivery and review

- Per-repo default delivery (N1). The repo registry already stores delivery (`add_repo` takes `delivery`), so for repos where `git remote get-url no-mistakes` works I set `delivery: no-mistakes` once.
- Review precedence (R7), first match wins:
  1. The lane's own `review` setting.
  2. The repo's `review` setting from `repo_checks`.
  3. If delivery is `no-mistakes` and the repo's `.no-mistakes.yaml` on the default branch has the review step on, the kernel review is off.
  4. Otherwise the kernel review is off, as today. Turning it on per repo is my call.
  The kernel records the chosen review source on the lane, so `show_lane` says which review ran or why none did. This extends the lane-then-repo precedence already in `internal/devlane/checks.go:138-163`.
- Kernel checks stay as the fast gate before handoff. A broken build goes back to the worker in the lane instead of failing later in the pipeline.
- N2 (later): after handoff, a timer runs `no-mistakes axi status` in the worktree and raises a `review` attention item when the pipeline stops on a judgment call. It goes through the same effect and event rows as other outside calls.

### Captain-side skills

These come from firstmate, rewritten without its paths and state (ADR-10):

- The one-owner and trigger-hygiene rules (firstmate `.agents/skills/firstmate-coding-guidelines/SKILL.md`, "One-owner rule" and "Trigger hygiene") become the written rules for the R9 registry. Each contract is written out in full once and everything else points to it. A skill that doesn't name its load trigger in its description doesn't go in.
- `diagnostic-reasoning` becomes the captain's checklist for briefing a bug-investigation report lane and judging what comes back. Separate the trigger, the masking condition and the symptom, compare against a working path, name the smallest change that should flip the result and look for evidence against it. It sits next to the worker's `diagnosing-bugs`: one guides the brief, the other does the debugging.
- `validation-supervision` becomes the rules for answering no-mistakes gate questions, once N2 surfaces them.
- `stow` (the standalone copy in firstmate `skills/stow`) goes in as is, for the end of long inline sessions.

From Pocock, the captain gets `grill-me` and `to-tickets`. I copy them in by hand instead of through the marketplace, so the other 25 of his skills don't come along. Both have `disable-model-invocation: true`, so they only run when I type them and can't compete with `clarify` or `plan` for a prompt. `to-spec` stays out because `plan` and `architect-and-design` already own that job. Superpowers stays out of the captain too. Its SessionStart hook loads into every session, and `brainstorming` says it must run "before any creative work", which would start a second planning chain next to `clarify`.

`to-tickets` publishes to an issue tracker after `/setup-matt-pocock-skills`. I'll use its local mode, one file per ticket, so nothing reaches GitHub without my approval. Each ticket becomes one `submit_task` call, in dependency order. Until the kernel has lane dependencies, I only submit a ticket once its blockers are done (N3).

## 6. Migration plan

| Phase | Work | Gate to move on | Effort |
|---|---|---|---|
| 0 | Skill registry in `~/AGENTS.md` (mirrored to venkata91/myconf). Disable what it doesn't list. Extend `oss-pr-review` (ADR-7) and switch its voice to `~/write-like-me.md`. Install `grill-me` and `to-tickets` by hand. Set `delivery: no-mistakes` on repos that have the gate. | A captain session lists exactly the registry's captain skills. | 1 day |
| 1 | Worker home and skill pack: `$AK_HOME/worker-home` with `disabledSkills` and `ignoredSkillsLocations`, the pinned pack, the second `--plugin-dir`. | A report lane lists only the pack, with no built-ins, and login and resume work across a supervisor restart. | 1 day |
| 2 | `WorktreeProvider` and `Allocation` with `gitProvider`, no behavior change. Run the benchmark on the monorepo and one small repo, timing fetch, checkout and seeding separately. | Full test suite green, a lane runs as before. Benchmark numbers go into Q1. | 1.5 days |
| 3 | `treehouseProvider` for every new lane, review lanes included: setup and preflight checks, preconditions at acquire, holder adoption, intent rows, conditional return, version check. | Section 7 tests pass, including the real-binary ones. Ten real lanes on a small repo, then five on the monorepo, with no lost work and no leaked lease. | 4 days |
| 4 | Review precedence and the recorded review source. | A no-mistakes lane delivers with one AI review, and `show_lane` names it. | 1 day |
| 5 (later) | N2 pipeline status, N3 lane dependencies, N4 Lavish board. | Separate design notes. | open |

Phases 0 to 4 come to about 8.5 days. Phases 0 and 1 go first because R9 is the problem I hit every day, and neither depends on treehouse. Phase 3 is the one most likely to grow. Lanes stay on git until phase 3 ships, and after that there's no per-repo rollback. Rolling back means reverting the release, and lanes already on treehouse keep their provider until they close.

## 7. Test strategy

- Provider contract tests run against both providers: first launch, relaunch with a saved allocation, an existing branch, cleanup refused for unlanded work and for submodules or nested repos, discard of unlanded work, and a missing worktree on release.
- A script on `PATH` fakes treehouse. It records its arguments and plays back JSON, the way `internal/devlane/ghfixture_test.go` fakes `gh`. The fake checks that `get` never gets `-b` or `--base`, and that `return` always carries `--if-lease-id` and `--if-lease-holder`.
- Crash tests in `internal/devlane/crash_test.go` get new cases that kill the supervisor between `get` and saving the allocation, between the branch switch and launch, and between `return` and deleting the branch. After a restart the lane has to end up where it would have without the crash, holding exactly one lease.
- Replay test: after a completed return, a second consumer leases the same slot. A replayed release must leave that slot alone.
- Setup and precondition tests extend `internal/captain/setup_test.go`. A missing binary, an unverified version and a user-level hook each refuse the submit with "not submitted" and the fix. A hook or an unapproved `.worktreeinclude` that shows up after submit fails the lane at acquire, and no lane ever gets a git worktree.
- Real-binary tests run when `AK_TEST_TREEHOUSE=1`, against a scratch repo with a local bare origin. They cover the base coming from `origin/<base>` while the local base is ahead, a modified seed file, a nested repo, files left behind for the next lane and a return that gets cut short.
- Skill pack: an adapter test checks that `launch.sh` sets `COPILOT_HOME` to the worker home and passes both `--plugin-dir` flags, and that the worker home's `settings.json` has the `disabledSkills` and `ignoredSkillsLocations` entries. Then a manual check: run one report lane in a repo with a `.github/skills` folder and read the session log for which skills loaded.
- Registry: a script lists what a captain session and a worker session load and diffs it against the registry table. It runs after any skill install.
- Review precedence: one table-driven test over the lane setting, repo setting, delivery and the pipeline's review step. It checks which review runs and the source recorded on the lane.

## 8. Risks

Doing it:

- Lost work if a slot goes back to the pool with unpushed commits, since `return` resets and cleans even without `--force`. Mitigation: every kernel cleanup guard runs before `return`, leases block prune and reuse, and only discard passes `--force`.
- Repo or worker code running under the supervisor. Treehouse's git calls don't have the kernel's hook and filter protections, and user-level lifecycle hooks run shell commands in the checkout. Mitigation: the provider never asks treehouse for branch work, and refuses to run when hooks or an unapproved `.worktreeinclude` are present (R8).
- A replayed release resetting another consumer's slot. Mitigation: conditional return on lease id and holder, plus release intent rows.
- Leftover ignored files carrying over from one lane to the next. Mitigation: the brief treats them as untrusted cache, and the real-binary test checks what survives.
- Treehouse flags change. v3 already moved `get` to `--lease`. Mitigation: the version check, and the fake tests pin the expected arguments.
- Treehouse hooks can fail without failing the caller (treehouse `internal/hooks/hooks.go:1-18`). Kernel lanes refuse hooks up front, so this only matters for my own inline `treehouse get`.
- Slots share the leaf name `<repo>` by default, so tools that key on the directory name see every slot as the same checkout. Mitigation: pass `--unique-leaf` for lanes.
- Someone reads skill hiding as a safety boundary. Workers still run with my credentials (R3), and the brief says so too.
- The worker home has its own settings, so a setting I change for the captain (a model, say) won't reach workers. The adapter writes the worker-home `settings.json` on every launch from a short list of keys it copies over.
- With no fallback, a broken treehouse release or a bad user config stops every new lane until someone fixes it. Mitigation: the version range check refuses an unverified release at submit, with the fix, before any lane starts. I upgrade treehouse on purpose and only bump the verified range once the real-binary tests pass.
- Relay's `implement` and `validate` were written for inline sessions. If a copy tells the worker to ask the user, it asks through the kernel and the lane waits. The pinned copy is ours, so we can edit it for lanes.
- Pinned skill copies go stale. `make sync-worker-skills` and the commit pin make every update a reviewed change.
- Upstream versions in this doc come from the research pass on 2026-12-13 and will change.

Not doing it:

- Slow cold worktrees on big repos stay, and every lane reinstalls dependencies.
- A worker can still ship through `open-pr` or the no-mistakes skill, with only the brief in the way.
- Lanes keep paying for two or three AI reviews.

## 9. Decision records

ADR-1. agent-kernel is the only orchestrator.
Context: firstmate, relay programs and agent-kernel each run a captain with a crew. Decision: lanes run only through agent-kernel. Relay does inline single-PR work and PR reviews when I ask, and firstmate doesn't run on the same repos. Why: Copilot support, typed state in SQLite and rules-first supervision. Result: firstmate ideas (treehouse, stow tiers, the bearings board) come in one part at a time, and there's never a second controller.

ADR-2. Treehouse for every lane, with no fallback.
Context: worktree code is concrete git (`git.go:250-425`), and cold worktrees on the monorepo are slow. v0.2 made treehouse opt-in. Decision (v0.3, mine): every new lane, review lanes included, uses treehouse behind a `WorktreeProvider`. A missing or unverified treehouse refuses the submit, and a failed precondition fails the lane. Neither one falls back to git. Why: one worktree path to reason about and test, with warm slots everywhere. A fallback would hide a broken setup behind slow lanes. Result: treehouse is a required dependency that `check_setup` checks, `gitProvider` only lives until the older lanes close, and the benchmark tunes the pool instead of deciding whether to ship.

ADR-3. Workers get a fixed skill pack, with no delivery or worktree skills.
Context: workers inherit my whole `~/.copilot`. Decision: the pack is set at launch, and a worker-only `COPILOT_HOME` hides the captain-side skills (the Q2 spike showed this works). Why: R3 should hold through how the worker gets launched as well as through the prompt. Result: the pack has to be kept in sync with upstream.

ADR-4. Relay owns TDD and verification, Pocock owns debugging and ticket splitting, and superpowers isn't installed.
Context: v0.2 put superpowers TDD and verification in workers. On a closer read, relay `implement` and `validate` already do both, with different rules (section 11.1). Decision: workers get relay `implement`, `simplify`, `validate` and Pocock's `diagnosing-bugs`. The captain gets Pocock's `grill-me` and `to-tickets`, typed only. Why: R9. Result: two upstreams to track, relay and Pocock, and they already share vocabulary (seams, tracer bullets).

ADR-5. At most one automatic AI review per lane.
Context: relay, the kernel and no-mistakes can each review. Decision: the precedence in section 5. A no-mistakes lane skips the kernel review only when the pipeline's own review step is on, and relay's review phase isn't in the worker pack. Why: R7. Result: a lane outside no-mistakes still gets no AI review unless I turn it on, which is today's default, and `show_lane` says so.

ADR-6. The provider hands out directories, and the kernel keeps the branch work.
Context: treehouse can create branches (`get -b`) and pick a base (`--base`). But its git runner doesn't carry the kernel's hook and filter protections, and it prefers a local base that's ahead of origin. Decision: acquire detached, then branch from `origin/<base>` with the kernel's own git. Why: R8, and the same base for every provider. Result: `get -b` and `--base` go unused, and the kernel fetches once per lane like it does today.

ADR-7. `oss-pr-review` owns reviewing other people's PRs, with parts of `review-pr` added.
Context: relay `review-pr` and my `oss-pr-review` both review someone else's PR. no-mistakes doesn't do this job. Decision (v0.3, mine): option A in section 11.4. `oss-pr-review` gets the finding ledger, `git -C` reads at pinned SHAs and a pending draft review, with voice from `~/write-like-me.md`. `review-pr` gets disabled. Why: R9, and it keeps my priorities and evidence bar. Result: one skill of mine to maintain, and I stop using relay's review CLI.

ADR-8. `diagnosing-bugs` is the debugging skill in lanes.
Context: relay has no debugging skill. Superpowers `systematic-debugging` and Pocock's `diagnosing-bugs` both fill the gap. Decision (v0.3, mine): `diagnosing-bugs`. Why: it stands alone. `systematic-debugging` tells the model to use `superpowers:test-driven-development` and `superpowers:verification-before-completion`, which this design leaves out (R9), and it's 283 lines plus four extra files against 138. `diagnosing-bugs` keeps working through its own hypothesis ranking when I'm away, and writes the regression test before the fix, like relay `implement`. Result: when a bug won't reproduce, the worker asks through the kernel and the lane waits.

ADR-9. Workers decide and record instead of stopping.
Context: scout lane lcaf8a4 found superpowers as a whole doesn't fit workers. Its startup hook (about 800 tokens a session) tells the model to invoke a skill on "even a 1% chance" it applies. Its chained skills make worktrees, run extra reviews and ask me to pick merge, push or PR. But its plan runner has the best rule I've seen for running without me, "Rulings, not stalls". Decision (v0.4, mine): keep relay plus `diagnosing-bugs` and add that rule to the pinned `implement`. Why: fewer parked lanes, without a second skill set. Result: a wrong ruling costs rework that I can see and undo, and the pinned copy differs from upstream relay by that one section.

ADR-10. Take firstmate's parts and leave the orchestrator.
Context: firstmate is an orchestrator, a peer of agent-kernel (ADR-1). Its 33 skills are captain procedures, all but `stow` marked internal to a firstmate home, and it has no planning, TDD or review skill. Decision (v0.4, mine): take the one-owner and trigger-hygiene rules, `diagnostic-reasoning`, `validation-supervision` and `stow`, rewritten where they assume firstmate's paths. Why: they cover captain-side gaps that nothing else does. Result: three short adapted procedures to keep up, and `stow` as an upstream.

## 10. Open questions

- Q1. On the 2 GB monorepo, how much faster is `treehouse get` on a warm pool, plus the kernel's own fetch and switch, than today's path? Phase 2 measures it. The answer sets the pool size and what to expect, and no longer decides whether treehouse ships.
- Q2. Answered in v0.3: a worker-only `COPILOT_HOME` works on 1.0.126 as an allow list (section 5, worker skill pack). Phase 1 still has to check resume across a supervisor restart.
- Q3. Should relay's `review-pr` use treehouse for its checkouts too? It's someone else's repo, so I'd send that upstream instead of changing it here.
- Q4. Does a no-mistakes lane need the kernel's checks at all if the pipeline runs the same tests? Today they catch a broken build earlier and cheaper, so I'm keeping them until the numbers say otherwise.
- Q5. Can we read the R8 preconditions reliably from treehouse's user config, or does treehouse need a flag that turns hooks off for one call? There's no user config on this machine today. If we need a flag, that's a request for upstream.

## 11. Skill comparisons

### 11.1 Superpowers against relay (why superpowers is out)

| Job | Relay | Superpowers | Verdict |
|---|---|---|---|
| TDD | `implement`: tracer bullets, one failing test per cycle, never refactor while red, a reproduction test first for bugs | `test-driven-development`: the same red, green, refactor, plus an "Iron Law" that deletes code written before its test, and exceptions that need "your human partner" | Same job, different rules. Keep relay. |
| Evidence before done | `validate`: runs the repo's gates in order, never masks a failure, every acceptance criterion needs evidence | `verification-before-completion`: run the command and read the output before claiming done | Relay's covers all of it. Keep relay. |
| Debugging | nothing beyond the reproduction test | `systematic-debugging`: no fix before a root cause, four phases | A real gap. `diagnosing-bugs` fills it (ADR-8). |
| Planning | `clarify`, `plan` | `brainstorming` (auto-loads before "any creative work"), `writing-plans` | Conflict. Keep relay. |

### 11.2 Superpowers against no-mistakes

These run at different points, so we never had to pick between them.

| | Superpowers skills | no-mistakes |
|---|---|---|
| When it runs | while the worker writes code | after a commit is pushed to the `no-mistakes` remote |
| What it is | instructions the model follows | a pipeline in a throwaway worktree: intent, rebase, review, test, document, lint, push, PR, CI |
| Can it fail a change | no, it's guidance | yes, findings park the step until I approve, fix or skip |
| Fixes things | the worker, as it goes | auto-fix runs per step, up to a limit, then asks me |
| Overlap with my setup | TDD and verification overlap relay | review overlaps the kernel review lane (R7 handles it). Test and lint overlap kernel checks, which stay as the cheaper first gate (Q4). |

What works together: relay's in-lane skills write the code, kernel checks are the fast gate, and on repos that have it, no-mistakes is the one review and ship gate.

### 11.3 Matt Pocock against superpowers

They'd only conflict if both were installed on the captain side. `brainstorming` and `grill-me` both interview me before work starts, and `writing-plans` and `to-spec` both write the plan. Leaving superpowers out removes that. The real overlap is with relay. `clarify` asks one question at a time, while Pocock's grilling asks a whole numbered round with a recommended answer for each, and `to-spec` covers the same ground as `plan`. So `clarify` and `plan` stay the default chain. `grill-me` is there when I want the harder interview and type it. `to-tickets` is the only Pocock skill doing a job nothing else does.

### 11.4 Reviewing other people's PRs

no-mistakes is out, since it gates my own pushes and would push or open a PR. That leaves two skills. Either one can run inline or in a kernel report lane with `pr`.

| | relay `review-pr` | my `oss-pr-review` |
|---|---|---|
| Priorities | AGENTS.md compliance, `review` and `simplify` roles in report mode | correctness, then robustness, scalability, performance. Ambiguous trade-offs flagged. |
| Evidence bar | confidence-scored findings | every Critical and High needs a source trace, a test or a repro. Facts and guesses kept apart. Third-party behavior checked against the pinned upstream source. CI matrix cells checked. |
| Follow-up rounds | finding ledger with stable IDs in `~/.relay/reviews/`, re-verified each round | re-review section, no ledger |
| Untrusted code | reads only through `git -C` at pinned SHAs and never runs from the checkout | own `/tmp` worktree, runs repros and tests there |
| Output | a pending draft review on GitHub | drafted comments, I post after approving |
| Voice | the `write-like-me` skill, which profiles Ronak | its own comment voice rules |

I'd make `oss-pr-review` the one skill and add three things from `review-pr`. First, the finding ledger. Second, the `git -C` trust boundary for reading code (repros still run in a throwaway worktree). Third, leaving a pending draft review instead of loose text. Voice comes from `~/write-like-me.md`, and `review-pr` gets disabled. That keeps the priorities and evidence bar I wrote for myself, and the ledger is the relay feature I'd miss most on long multi-round reviews.

### 11.5 All of superpowers against the chosen set (scout lane lcaf8a4)

The scout read obra/superpowers@522986d, mattpocock/skills@8497ce4 and the installed relay skills. Here's what it found, each point checked against the source:

- The startup hook injects `using-superpowers` on startup, clear and compaction. That skill says "If you think there is even a 1% chance a skill might apply... you ABSOLUTELY MUST invoke the skill". The only opt-out is for subagents, and a lane worker is a full session.
- The skills chain through "REQUIRED SUB-SKILL" lines and shared scripts: brainstorming, writing-plans, the plan runners, then TDD, verification, worktrees, review and finishing. Take the plan runner alone and the worktree and finishing skills come with it.
- `finishing-a-development-branch` asks me to pick merge, push or PR, and runs `git merge`, `git push` and `git branch -D`. `brainstorming` won't let any code start until I approve a design. Either one stops a `--no-ask-user` worker.
- Size: about 11.6k lines for superpowers, against about 2k for the relay and Pocock skills in this design.
- Where superpowers is better: "Rulings, not stalls" (ADR-9), and tighter wording in its TDD, debugging and verification rules.

### 11.6 firstmate

firstmate is an orchestrator, so it lines up against agent-kernel and the skill sets aren't its competition. It handles orchestration, away mode, recaps, stuck-worker recovery, gate supervision and landing. Planning, TDD and review it leaves to the agent CLI and the no-mistakes pipeline. Four parts come over (ADR-10).

## Review incorporation summary

- Critical issues resolved: 1. Treehouse could run hooks and unhardened git under the supervisor. That's now R8, the preconditions and ADR-6.
- High issues resolved: 4. Acquire adopts by lease holder before getting a new slot. Release uses `--if-lease-id` and `--if-lease-holder` with intent rows. All cleanup guards run before the destructive `return`. And R3 now says skill hiding lowers the odds and enforces nothing.
- Medium issues resolved: 4. The worker-home login premise is corrected, with `disabledSkills` as an alternative. The base comes from `origin/<base>` through the kernel's own git. R7 and ADR-5 now say at most one automatic review, with a written precedence. A benchmark phase comes before the treehouse build, which took the v0.2 estimate from about 6 to about 9 days.
- Deferred: nothing. Q5 is new, from the hooks finding.
- v0.3 changes from me: treehouse as the default (ADR-2), R9 and the registry as phase 0, the superpowers skills dropped (ADR-4), Q2 answered by a spike, ADR-7 and ADR-8 added.
- v0.4 changes from me: ADR-9 (rulings in workers), ADR-10 (firstmate parts), sections 11.5 and 11.6.
