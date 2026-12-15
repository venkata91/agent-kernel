# Recorded gh responses

Raw GitHub API responses and `gh pr list` output, recorded once from public
repos by `record`, which only reads. `replay` is a `gh` that answers from them
and runs the caller's own `--json` field list and `--jq` filter on them with
`jq`, so a filter typo or a renamed field fails in `go test` instead of live.
`replayGH` in `ghfixture_test.go` points a `GH` at one scenario.

Each scenario directory has a `routes` file of tab-separated lines: the gh
arguments with `--jq`, `--json`, `--paginate`, `--hostname` and `--limit` taken
out, then the files that answer them. More than one file is
pages: `--paginate` reads all of them, running the filter on each as gh does,
and a call without it reads the first. An unrouted call fails like gh's 404.

A call with `--method` other than GET routes as `api POST path`; its `-f`
fields are left out of the route and show only in the call log.

A test that needs the PR to change between reads sets `GH_FIXTURE_OVER` to a
directory with its own `routes` and files (`scriptedGH` does). Its routes
answer first, so rewriting them between calls scripts the PR over time: a new
comment, a failed run, a conflict, a merge.

`--json` fields are checked against gh's own list for the command
(`fields/pr-list`, `fields/pr-view`), and a field the recording lacks fails
with a pointer to `record`.

| Scenario | What it has |
|---|---|
| `agent-kernel` | Open PR 211 with Actions CI in progress, merged PR 203, a protected base requiring nothing, `gh pr list` for an open and a merged branch |
| `cli` | cli/cli 15248: reviews and inline comments (paged in two), a review body over the clip, required checks from branch protection, `gh pr list` for a head that only forks use |
| `kubernetes` | Commit statuses from Prow, many per context |
| `otel` | open-telemetry/opentelemetry-go 9722: required checks from two rulesets with app ids |

To add a call, record its raw response into a scenario and add its route.
For a `gh pr view N --json ...` call record the output with every field the
caller asks for; `replay` projects the requested ones. A `gh api` path keeps
gh's `{owner}/{repo}` placeholders as written, since `replay` doesn't expand
them.
