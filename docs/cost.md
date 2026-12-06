# Cost compared with firstmate

firstmate's supervisor is a model session, so each supervision event costs a model turn. agent-kernel's supervisor is a Go program that ticks every 2 seconds (`cmd/ak/main.go:286`) and makes no model calls unless a repo turns on the [judge lane](design/judge-lane.md)'s model tiers, which spend model runs on corner cases only. Without them supervision costs no tokens.

We measured one firstmate fleet from its Claude Code transcripts over 18 days, from 2026-11-12 00:00 to 2026-11-30 00:00 UTC (432 hours). A supervision turn is a model turn firstmate takes for a monitoring event (a scheduled wake or a worker notification), not for a message from you.[^method] Each call is priced by its own model at Anthropic's [API prices](https://platform.claude.com/docs/en/about-claude/pricing), read 2026-11-30.

| supervision turns | turns | median | p90 | mean | total |
|---|---:|---:|---:|---:|---:|
| firstmate turns on Sonnet 5.5 (wake sessions) | 3,340 | $0.027 | $0.12 | $0.051 | $171 |
| firstmate turns on Opus 5.5 (main session notifications) | 944 | $0.28 | $0.85 | $0.43 | $404 |
| firstmate, all | 4,284 | $0.039 | $0.37 | $0.13 | $575 |
| agent-kernel | 0 | $0 | $0 | $0 | $0 |

That's about 10 supervision turns and $1.33 an hour, around the clock. The fleet merged 100 PRs in the window (every merged PR whose head branch the fleet pushed, in any repo), which comes to 43 supervision turns and $5.75 per merged PR. Supervision turns make a median of 3 model calls and 152k tokens. Cache reads are 91% of their prompt tokens. Cache writes are 64% of the supervision dollars, cache reads 27% and output 9%. These are one operator's numbers, from one fleet with one model mix, in this window.

Supervision is one part of the fleet's spend. In the same window, counting the supervisor's sessions, every worker worktree session and every no-mistakes review session:

| | dollars | share |
|---|---:|---:|
| firstmate supervision | $575 | 15% |
| firstmate turns answering you | $499 | 13% |
| workers, with their subagents | $2,296 | 61% |
| no-mistakes review pipeline | $374 | 10% |
| total | $3,745 | |

Other Claude Code sessions on the machine are left out. They cost $593 in the window, nearly all of it in sessions the operator started by hand outside the fleet.

agent-kernel removes only the first row, about 15% of this fleet's spend. Workers, review and your own chat cost tokens either way.

The per-PR figure moves with model and caching. Priced on the same tokens (computed, not measured), supervision would cost $7.45 per PR all on Opus 5.5, $3.73 all on Sonnet 5.5 and $0.73 all on Haiku 5.5. With each call's own model it would cost $10.47 at an 80% cache-read share, $4.28 at 95% (the rest of each prompt priced as 5-minute cache writes) and $34.89 with no caching.

agent-kernel still spends tokens on workers, on nudges to idle workers (each one is a worker turn), on the optional reviewer (a second Claude Code session per round, `internal/supervisor/review.go:22`), on `check_setup`'s live login test (one prompt, `internal/adapter/claude/login.go:315`) and on your chat with it. The supervisor's own login check runs `claude auth status`, which sends no prompt (`internal/supervisor/login.go:35`, `internal/adapter/claude/login.go:107`). No non-test package in this repo imports `net/http`, and both MCP servers talk over stdio. `TestSupervisionSendsNoPrompt` (`cmd/ak/e2e_test.go`) runs one lane through a fake `claude` that logs its arguments: a worker question, a supervisor restart, the answer and a PR. The kernel starts `claude` for 2 worker runs and for login and version checks, and never sends a prompt of its own (no `-p`).

The spend buys firstmate something. A model looks at each odd case and decides with judgment. agent-kernel's rules handle only the cases they were written for and send the rest to you. The [judge lane](design/judge-lane.md) ([#187](https://github.com/venkata91/agent-kernel/issues/187)) is a middle ground: a model decides the cases the rules don't cover, while the kernel keeps enforcing the rules. It spends tokens on those cases only, in repos that turn it on.

[^method]: A turn starts at a prompt in the transcript (not a tool result or a meta entry) and runs to the next one. It's a supervision turn when Claude Code marks it as a task notification, or its prompt starts with `<task-notification>` or contains `FIRSTMATE SUPERVISION WAKE`. A compaction summary continues the turn it interrupted. Any other turn answers you. A turn that started before the window counts with only its calls inside it, so turn counts at the edges are slightly off. Calls are deduplicated by message id. The per-turn rows split turns by the model of each turn's first call, which here matches the split between wake sessions and the main session. The supervisor transcripts had no subagent calls, and worker subagent calls are in the workers row. All cache writes were 5-minute writes. For the wake sessions the total matches the cost Claude Code recorded exactly. For the main session Claude Code recorded about 11% more than its transcript shows, probably from background calls that write no transcript entry, so its rows are a floor. To reproduce, run `go run ./scripts/supervision-cost -since 2026-11-12 -until 2026-11-30 -prs 100 -- DIR...` on the supervisor's transcript directories, and add `-as work` for the worker worktree and no-mistakes directories. It prints aggregates only.
