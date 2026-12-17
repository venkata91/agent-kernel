# A local dashboard: `ak dash`

**Status:** Proposed
**Author:** vsowrirajan
**Version:** 0.1 (2026-12-17). First draft.

## 1. Problem

Chat is the main interface, and it works well for one question at a time. It works less well for a picture of the whole fleet. With 20 lanes live (`-max-live`, [internals](../internals.md#events-and-the-supervisor)), the user asks `list_lanes`, then `show_lane` for each odd one, then `needs_attention`, then `recent_events`. Each answer is text the model has to relay. Nothing shows a lane's history as a timeline, or which PRs are red, or which pushes are still in flight.

VISION.md already welcomes this: "A local dashboard is welcome as a second place to see the same state and act on it, answering questions and discarding lanes included" (`VISION.md:62`). The architecture table lists it as planned, and says `ak status` is the closest thing today (`docs/architecture.md:126`). Known gaps lists "No outbox, attention budget, dashboard" (`docs/known-gaps.md:60`).

This doc proposes `ak dash`: a web page served by the `ak` binary on localhost, which reads `ak.db` and sends the user's actions through the same event path the CLI uses.

## 2. Where the data lives today

Everything the dashboard shows is already in `ak.db`. It needs no new state, except two small additions in phases 4 and 5 (a goal key and cost).

| Panel | Source |
|---|---|
| Workers | `runs` (`internal/store/schema.sql:77-106`): `adapter`, `backend`, `phase`, `busy`, `last_hook_at`, `last_activity_at`, `wait_until`, `wait_reason`, `nudges`, `started_at`. Joined to `lanes` (`schema.sql:40-75`) on `current_run_id` for `repo`, `state`, `harness` (`internal/store/store.go:182`). |
| Lane timeline | `events` by `lane_id` (`schema.sql:4-22`), `runs` by `lane_id`, `audit` (`schema.sql:152-163`, index `audit_lane`), `decisions` (`schema.sql:121-136`), `messages` (`schema.sql:242-256`), `verdicts` (`schema.sql:168-190`), `side_findings` (`schema.sql:196-208`), `rulings` (`schema.sql:228-237`), and the effects below. |
| Checks and review | `lanes.checked_head`, `verify_step`, `verify_round`, `reviewed_head`, `review_lane`, `first_check`, and a review lane's `verdict` and `findings` (`internal/store/store.go:164-211`, `internal/store/records.go:40-80`) |
| PR follow rounds | `lanes.follow`, `follow_round`, `follow_rounds`, `follow_total`, `follow_end` (`internal/store/store.go:198-203`, `internal/store/records.go:93-117`), the `reply` effects (`internal/supervisor/forge.go:1018`) and the `follow_*` audit rows |
| Failures and dead events | `events` with `status = 'dead'`, `attempts`, `last_error` (`schema.sql:13-19`), and `lanes.outcome_reason` |
| Attention inbox | `attention` (`schema.sql:262-268`), the items from `supervisor.Attention` (`internal/supervisor/attention.go:196`), and their kinds (`attention.go:18-39`) |
| Outbox | `effects` (`schema.sql:109-119`): `kind` (`worktree`, `push`, `pr`, `reply`), `status` (`intent`, `done`, `failed`), `external_id`, `detail` |
| PR health | `forge_prs.status` (`schema.sql:213-223`), which holds a `devlane.PRStatus` as JSON (`internal/devlane/prstatus.go:38-58`): `head`, `state`, `mergeable`, `runs`, `checks`, `required`, `reviews` |
| Presence | `presence` (`schema.sql:279-285`) |
| Supervisor | `leader` (`schema.sql:138-150`) and the flock that `captain.Leader` reads (`internal/captain/leader.go:26`) |

Two things aren't in the database. Notifications are sent once per new attention item by `noteAttention` (`internal/supervisor/attention.go:383-416`), and whether the notify command succeeded is only logged. Cost isn't recorded anywhere: `internal/store` has no token or dollar column. The dashboard shows both gaps plainly instead of guessing.

## 3. Requirements

- R1. **One writer.** The dashboard never writes lane state. It reads `ak.db` through a read-only connection. An action is a captain event inserted by `supervisor.Send` (`internal/supervisor/captain.go:302-329`), the same function `ak pause`, `ak steer` and the MCP tools use through `captain.Service.Command` (`internal/captain/service.go:302`). The supervisor applies it or rejects it, as for the CLI ([cli](../cli.md), "Each command is written to the database as an event").
- R2. **Localhost only.** It binds to `127.0.0.1` (or `::1`) and refuses any other address. Each start makes a fresh random token, and every request needs it.
- R3. **Worker text is data.** Anything a worker, reviewer, forge or repo wrote is shown escaped and quoted, marked as someone else's words, and never as HTML or markdown (`VISION.md:43-49`). Advice and "next" lines come only from kernel words.
- R4. **No hosted service.** Nothing leaves the machine. The page loads no fonts, scripts or images from the network.
- R5. **One static binary.** `ak dash` is a subcommand of `ak`. Templates, CSS and JS are embedded with `go:embed`, as `schema.sql` already is (`internal/store/store.go:20`). CI builds no node project. `CGO_ENABLED=0` still builds it.
- R6. **Works with no supervisor.** It shows the state as of the last tick, says plainly that no supervisor runs, and queues actions the way the CLI does ("queued as event N", `internal/captain/service.go:132-134`). It does not start a supervisor on its own.
- R7. **Never slows the tick.** The tick is single-threaded (`docs/known-gaps.md:53`). The dashboard runs in its own process, holds no write lock while it reads, keeps every read short, and adds at most one event row per user action.
- R8. **The boundary shows.** The page says the kernel never merges, closes PRs or deletes branches. It offers no button that would.
- R9. **Apps add panels.** Kernel panels know nothing about PRs. The factory app adds its own panels, and a future feed app can add its own, without touching the kernel's handlers.

Not in scope: remote access, more than one user, a phone channel, editing repo settings, writing memory notes, or switching presence mode. Those write to `ak.db` directly from the captain today (`docs/cli.md:34`), outside the event path, and can come later through the same rules.

## 4. Options

### Server-rendered Go templates with partial updates (recommended)

`html/template` renders every page in the `ak` process. A small hand-written script (about 100 lines, embedded) swaps in fresh HTML fragments when the data changes, in the style of htmx. Every page also works with the script off, as plain links and forms.

- Escaping is the template engine's job, by context, so R3 holds by default rather than by care.
- No build step and no dependency. The JS is ours and small enough to read in review.
- The view model is Go, so it reuses `supervisor.Status` (`internal/supervisor/status.go:89`) and `supervisor.Attention` and the captain's `guidance` (`internal/captain/service.go:469`). The page and chat can't drift.
- Less slick than an SPA. Filtering and sorting are server round trips, which on localhost cost a millisecond.

We could vendor htmx itself (one file, BSD Zero clause). We'd rather not: it adds a third-party file to audit, and needs CSP changes for its inline handling. Our script needs only `fetch`, `replaceWith` and `EventSource`.

### A single-page app

A React or Svelte front end over a JSON API.

- Richer interaction, and a JSON API other tools could use.
- It needs node in CI, or committed build output that nobody reviews. That breaks R5 unless we accept a checked-in bundle.
- The JSON API becomes a second public interface to version, next to MCP and the CLI.
- Escaping moves to the client. One `innerHTML` or `dangerouslySetInnerHTML` on worker text breaks R3, and a review has to catch it every time.

### A terminal UI

A full-screen `ak top` in the terminal, with a TUI library.

- Fits SSH and people who live in tmux. No token or browser needed.
- It adds a dependency, and clickable PR links and long quoted text work badly in many terminals.
- It overlaps `ak status` and the [board](../internals.md#the-board), which already shows live workers.
- Acting from it means building forms in a terminal.

### Recommendation

Server-rendered templates. It is the only option that meets R3 and R5 without extra discipline, and it reuses the code that already answers chat. The view model (section 5) has no HTML in it, so a TUI can render the same model later if users ask for one.

## 5. Design

### Shape

```
ak dash [-addr 127.0.0.1:0] [-open]
   |
   |-- read-only *sql.DB  (mode=ro, query_only)   --> view model --> templates --> browser
   |
   '-- event writer       (store.Open, lazily)    --> supervisor.Send --> events table
                                                                              |
                                                     ak supervise (separate) <'
```

`ak dash` is its own process. It never takes the leader lock and never runs a tick. The supervisor doesn't know it exists.

### Reading

A new `store.OpenReadOnly(path)` opens `file:<path>?mode=ro&_pragma=query_only(1)&_pragma=busy_timeout(2000)`. Unlike `store.Open` (`internal/store/store.go:42-62`), it applies no schema and adds no columns, since both write. It then checks that every column in the `added` list (`internal/store/store.go:157-212`) exists. If the database is older than the binary, the page says so and tells the user to run `ak status` once, which upgrades it.

Reads are short. Each page builds its model from a handful of indexed queries, outside any transaction, so no read holds a WAL snapshot open across a render. That matters because a long reader stops checkpoints and lets the WAL grow. Lists are capped: 200 lanes, 100 events per timeline, 50 dead events, with an "older" link.

The timeline reads `events WHERE lane_id = ?`. `events` has no index on `lane_id` today, only `events_ready` (`schema.sql:23`). Phase 1 adds `CREATE INDEX IF NOT EXISTS events_lane ON events(lane_id, id)` to `schema.sql`. The supervisor's own `store.Open` creates it, and the dashboard never does.

### Live updates

Each SQLite connection can read `PRAGMA data_version`, which changes when another connection commits. The dashboard holds one dedicated read connection and checks it once a second. When it moves, the server rebuilds the snapshot once and tells every open page through a Server-Sent Events stream (`/events/stream`). Pages then fetch only the fragments they show. With nothing changing, the cost is one pragma read a second and no queries. With the supervisor writing every tick, the cost is one snapshot per change, at most one a second, shared by every tab.

### Panels

The home page has the panels below, each a fragment with its own URL so it can refresh alone.

**Workers.** One row per live run: harness (`runs.adapter`), repo, lane id and title, age (`now - started_at`), phase (`launching`, `live`) and busy state, and the activity line that `supervisor.Status` already derives (`LaneView.Activity`, `status.go:16-30`). The last column is **who owes the next move**:

| Lane | Owes |
|---|---|
| running, busy | the worker |
| running, idle with nudges left | the kernel (it will nudge) |
| queued, a supervisor running | the kernel (launch or relaunch backoff, with `RelaunchWait`) |
| queued or any state, no supervisor | nobody: "no supervisor runs" |
| parked on a question or block, or paused | you |
| verifying | the kernel (checks, review or judge, from `verify_step`) |
| following | the forge (reviewers and CI), or the worker during a round |
| a dead event | you (fix the cause, then redrive) |
| done with `merge_ready` | you (merge on the forge) |

The rule is one function, `dash.Owes(LaneView, leaderUp bool)`, tested row by row against this table.

**Attention inbox.** The items `supervisor.Attention` returns, grouped by kind: questions, blocked, ready (`review`, `merge_ready`), reports, failures, dead events and the rest (`attention.go:18-39`). Each item shows the kernel's `next:` text (`captain.Service.Note`, `service.go:747`) and its actions inline. A question shows the worker's options as buttons, its recommendation quoted, and any judge draft (`decisions.draft`, `schema.sql:134`) labelled as the judge's.

**Lanes.** A table of every lane, filterable by state, repo and harness, with done and closed lanes folded away by default. Clicking a lane opens its page.

**Lane page.** The lane's header (state, repo, branch, delivery, PR link, worktree) and one merged timeline, newest first:

- events (type, source, status, attempts, result), with dead ones marked red
- runs, with incarnation, how each ended (`end_cause`) and the nudges spent
- relaunches and nudges, from the audit rows
- questions and answers, steers and whether the worker read them (`Message.State`, `internal/store/records.go:677`)
- check results and review rounds, with each finding's severity
- PR follow rounds and the reply posted for each
- judge verdicts, with tier and status, and side findings
- effects, in the order they were written

Each row says who did it (`audit.actor`). The page ends with the attach command `ak show` prints, so the user can watch the worker in a terminal.

**Failures.** Lanes in `failed`, with `outcome_reason`, plus every dead event with its type, attempts and error, and a redrive button.

**Outbox.** Every effect row, newest first: kind, lane, status, `external_id` (the PR URL or pushed SHA) and age. An `intent` row older than `-deliver-timeout` shows as stuck. A `failed` row links to the dead event behind it. A second table lists attention items the notify command was handed. It says "sent, result not recorded", because that is all the kernel knows today. Recording the result is a supervisor change, listed in section 9.

**Cost.** See phase 5. Until then the column reads "not measured".

**Boundary.** A fixed line at the top of every page: "agent-kernel never merges, closes PRs or deletes branches. You do that on the forge." A `merge_ready` item shows the PR link and "you merge it", never a merge button. When gated merging ([#205](https://github.com/venkata91/agent-kernel/issues/205)) lands, the page shows each gate and whether it held, and still has no merge button. Merging stays where the user's own approval lives.

### Acting

Every action is an HTML form that POSTs to the dashboard. The handler checks auth (below), then calls `supervisor.Send` with the same kind and `Command` fields the CLI would, and returns at once with the event id. It does not wait the 60 seconds `captain.Service.Command` waits (`service.go:122-128`). The page shows the event as pending, and the live stream updates it to applied, rejected or dead. Because `Send` runs the CLI's own checks first (an empty answer, a steer that looks like a secret, `internal/supervisor/captain.go:305-324`), those refusals read the same as in chat.

| Button | Command kind | Shown when |
|---|---|---|
| Answer (an option, or free text) | `answer` | an open question |
| Steer | `steer` | not done or closed |
| Pause, Resume | `pause`, `resume` | running, queued or parked |
| Retry | `retry` | failed or cancelled |
| Cancel | `cancel` | running, queued, parked, verifying or following |
| Discard | `discard` | done, failed, cancelled, queued or parked |
| Redrive | `redrive` (with the event id) | a dead event |
| Follow, Stop following | `follow` | a `pr` lane with a PR |

The supervisor's transition table (`internal/lane/lane.go`) is still the judge of what's allowed. "Shown when" only hides buttons that would surely be rejected. Discard is destructive (`docs/attention.md:104`), so it opens a confirm step that names what it removes and asks for the lane id typed in. Cleanup isn't offered in phase 3, since its landed check can block the tick for minutes (`docs/known-gaps.md:53`) and chat already explains its refusals well.

The dashboard writes through a second handle, opened with `store.Open` on the first action, as the CLI does. Until the user acts, the dashboard has made no write of any kind.

### Security

- **Bind.** `-addr` must resolve to a loopback address. The default port is 0 (any free one). The URL is printed with the token: `http://127.0.0.1:41733/?t=<token>`. `-open` hands it to `xdg-open` or `open`.
- **Token.** 32 random bytes per start, held only in memory. The first request trades `?t=` for an `HttpOnly`, `SameSite=Strict` cookie scoped to that port, then redirects to drop the token from the address bar and history. A restart makes old tabs fail with a page that says to use the new URL.
- **Host and origin.** Every request must carry `Host: 127.0.0.1:<port>` (or `localhost`, `[::1]`), which stops DNS rebinding. Every POST must carry a matching `Origin` and a form field derived from the token, which stops cross-site forms.
- **Headers.** `Content-Security-Policy: default-src 'self'; script-src 'self'; style-src 'self'; img-src 'self'; frame-ancestors 'none'; form-action 'self'`, plus `X-Content-Type-Options: nosniff` and `Referrer-Policy: no-referrer`. No inline script or style, so the CSP needs no exceptions.
- **Untrusted text.** The view model types each string as kernel words or someone else's words. It follows the `worker_words` rule `ak attention -json` already uses (`docs/attention.md:98`) and `LaneView.ReasonByWorker` (`status.go:27-39`). Templates render someone else's words only through one partial, `quoted.html`, which puts them in a `<blockquote class="untrusted">` with a label ("the worker wrote", "the reviewer wrote", "the forge returned"), and `white-space: pre-wrap`. Never as markdown. Links inside quoted text aren't made clickable. The only links are ones the kernel built: PR URLs from `lanes.pr_url` and `effects.external_id`, shown only when they parse as `https://` URLs.
- **Secrets.** The page never shows a run's `token` (`schema.sql:81`) or the dashboard token. Steer and answer text go through the same secret check as the CLI.

### No supervisor

The header shows `captain.SupervisorLine` (`service.go:103-109`): running with its pid, or not running. With none, the workers panel says the rows are as of the last tick and shows that time (the newest `runs.last_hook_at`). Actions still queue, and the reply says so in the CLI's words. The dashboard doesn't start a supervisor: a page load is not a request to run workers. `ak dash -supervise` could do that later, by calling the same `captain.Starter.Ensure` the chat uses (`leader.go:48`).

### Session groups

Borrowed from Paloma: many lanes working on one goal, seen in one place. The kernel has no goal today. A dev lane's review lanes (`review_of`) and judge lanes (`judge_of`) already group under it, and phase 1 shows them nested on the lane page.

Phase 4 adds a real key. `lanes.goal TEXT NOT NULL DEFAULT ''`, added through the `added` list, set by a new `goal` option on `submit_task` and `ak submit -goal`. The supervisor writes it at submit like every other lane column. The group page (`/groups/<goal>`) shows the goal's lanes side by side: state, who owes the next move, PR health and cost, with a combined inbox of their attention items. It adds no new action. Each lane keeps its own buttons, since a bulk "discard all" is exactly the kind of destructive shortcut the vision warns against.

### PR health

A factory panel (next section), one row per lane with a PR:

| Column | From |
|---|---|
| Head SHA, and whether it is the head the kernel delivered | `PRStatus.Head` against the lane's last `push` effect `external_id` |
| CI | `PRStatus.Runs`, `Checks`, `Required`, `RequiredKnown` (green, red, pending, or "required checks unknown") |
| Review | `PRStatus.Reviews`, the latest state per reviewer |
| Conflicts | `PRStatus.Mergeable` (clean, conflicting, still computing) |
| Following | `lanes.follow`, `follow_rounds` against the repo's limit, `follow_end` |
| Last read | `forge_prs.read_at`, `failures` and `last_error` when reads fail |

All of it comes from the poller's last read. The dashboard makes no `gh` call, so it adds no load on the rate limit (`docs/known-gaps.md:39`). A read older than the poll interval shows its age.

### Kernel panels and app panels

The [kernel/app split](kernel-app-split.md) draws the line, and the dashboard follows it.

| Kernel panels (`internal/dash`) | Factory panels (the factory app) |
|---|---|
| Supervisor and presence header | PR health |
| Workers and who owes the next move | Checks and review rounds, findings |
| Attention inbox | PR follow rounds and replies |
| Lanes, lane page and timeline | Judge verdicts and side findings |
| Failures and dead events | Repos and their delivery settings |
| Outbox (effects), notifications | |
| Session groups, cost | |

An app adds panels through a new interface in `internal/app`, next to `App` (`internal/app/app.go:148-175`):

```go
// internal/app/panel.go
type Panel struct {
	ID    string // unique, e.g. "factory.pr"
	Title string
	Scope Scope  // Home, Lane or Group
	// Data reads what the panel shows. q is read-only.
	Data func(ctx context.Context, q store.Q, laneIDs []string) (any, error)
	// Template is the panel's html/template text. It is parsed with the
	// kernel's funcs, so "quote" is the only way to show untrusted text.
	Template string
	// Kinds limits a Lane panel to these lane kinds. Empty means all.
	Kinds []string
}

type Panels interface {
	Panels() []Panel
}
```

The design choices behind it:

- **Data, not HTML.** A panel returns data and a template. The kernel parses the template with `html/template` and its own funcs, so an app can't skip escaping. A CI test parses each app template and fails on `template.HTML` or `safeHTML` use.
- **Read-only by type.** `Data` gets the read-only `store.Q`. A write would fail at the SQLite layer (`query_only`), not just by convention.
- **No new actions.** An app panel can render a button only for a kernel command kind from the table above. An app action of its own waits for `CaptainExtension` (kernel/app split phase 2), and then goes through it as an event, so R1 still holds.
- **Static.** Panels don't need a running app. The dashboard process has no `app.Kernel` to build the factory with, so the factory exposes its panels from a plain function (`supervisor.FactoryPanels()` today, `apps/factory.Panels()` after split phase 3). `cmd/ak` wires the list in, the same place that will pick apps.

A feed app would add a "today's feed" home panel and a lane panel for one digest's sources, and nothing in `internal/dash` changes.

## 6. Phases

| Phase | Work | Files | Done when | Days |
|---|---|---|---|---|
| 1 | Read-only store and the view model. `OpenReadOnly`, the schema check, the `events_lane` index, the snapshot (workers, lanes, attention, failures, outbox, lane timeline) and `Owes`. No HTTP yet. | `internal/store/readonly.go`, `internal/store/readonly_test.go`, `internal/store/schema.sql`, `internal/dash/model.go`, `internal/dash/owes.go`, `internal/dash/timeline.go`, `internal/dash/model_test.go`, `internal/dash/owes_test.go` | The model matches `supervisor.Status` and `supervisor.Attention` on a seeded database, and a write through the read-only handle fails | 3 |
| 2 | The server, read-only. Auth, headers, templates, the embedded script and CSS, SSE on `data_version`, every kernel panel, the boundary line. | `internal/dash/server.go`, `internal/dash/auth.go`, `internal/dash/live.go`, `internal/dash/embed.go`, `internal/dash/templates/*.html` (`layout`, `home`, `lane`, `failures`, `outbox`, `quoted`), `internal/dash/assets/dash.js`, `internal/dash/assets/dash.css`, `internal/dash/server_test.go`, `internal/dash/auth_test.go`, `cmd/ak/dash.go`, `cmd/ak/main.go` (the `dash` case and usage) | `ak dash` shows a live fleet, and the security tests pass | 4 |
| 3 | Actions. Forms and handlers for the table in section 5, the discard confirm step, pending event rows. | `internal/dash/actions.go`, `internal/dash/templates/actions.html`, `internal/dash/actions_test.go`, `cmd/ak/dash_test.go` | Each button inserts the event the CLI inserts, and the supervisor applies it | 3 |
| 4 | App panels and groups. The `Panel` interface, the factory's PR health, checks, review, follow and judge panels, the `goal` column and submit option, the group page. | `internal/app/panel.go`, `internal/supervisor/factorypanels.go`, `internal/supervisor/factorypanels_test.go`, `internal/store/store.go` (`added`), `internal/store/records.go` (`Lane.Goal`), `internal/supervisor/captain.go` (`Command.Goal`), `internal/captain/mcp.go`, `cmd/ak/main.go` (`submit -goal`), `internal/dash/group.go`, `internal/dash/templates/group.html`, `internal/dash/group_test.go`, `internal/dash/panel_test.go` | The factory panels render through the interface, and an `echo` test panel renders with no factory code | 3 |
| 5 | Cost, where known. For Claude Code runs, read the run's transcript (named by `runs.harness_session_id`, `schema.sql:86`) for token counts, off the request path and cached by file size and mtime. Price it from a table in the binary and label dollars as an estimate. Copilot and agy runs show "not measured". | `internal/dash/cost.go`, `internal/dash/cost_test.go`, `internal/dash/testdata/transcript.jsonl`, `docs/cost.md` | Tokens match a recorded transcript, and every dollar figure carries "estimate" | 2 |
| 6 | Docs. A user page, the CLI line, the architecture row, known gaps. | `docs/dashboard.md`, `docs/cli.md`, `docs/architecture.md`, `docs/known-gaps.md`, `README.md` | Docs match the code | 1 |

About 16 days. Phases 1 to 3 are useful on their own and don't depend on the kernel/app split. Phase 4 needs only split phase 1, which is in (`internal/app/app.go`), and moves its factory file to `internal/apps/factory` when split phase 3 does.

## 7. Tests

- **Read-only.** Open a seeded `ak.db` with `OpenReadOnly`, try an `INSERT` and an `UPDATE`, and expect both to fail. Open a database older than the binary and expect the "run `ak status` once" message and no schema change (compare `PRAGMA schema_version` before and after).
- **No WAL files.** Open a database with no `-wal` or `-shm` beside it and no supervisor, and still read it.
- **Model.** Seed lanes in every state with runs, events, dead events, decisions, messages, effects, verdicts and a `forge_prs` row. The snapshot must match `supervisor.Status` and `supervisor.Attention` item for item.
- **Owes.** One case per row of the table in section 5, with and without a supervisor.
- **Escaping.** Seed worker text, reviewer findings, a dead event's `last_error`, PR review bodies and a lane title with `<script>`, `"><img onerror=...>`, `javascript:` links, markdown and ANSI escapes. Render every page and fragment and check the raw HTML has none of them unescaped, and that each sits inside a `blockquote.untrusted`. A template lint test fails any template that uses `template.HTML`, `safeHTML` or prints a field marked untrusted without `quote`.
- **Auth.** No token, a wrong token, a token from a past start, a wrong `Host` header, a POST with a foreign or missing `Origin`, and a POST without the form field must all get 403 and insert no event. A non-loopback `-addr` must be refused at start.
- **Actions.** For each button, the dashboard inserts an event with the same `type` and `payload` that `supervisor.Send` builds for the CLI. In `cmd/ak`, an end-to-end test runs a real supervisor with the fake harness, answers a question from the dashboard, and sees the lane go back to `queued` and then `running`. With no supervisor, the action returns "queued as event N" and the event stays `pending`.
- **Tick cost.** A test runs the supervisor's tick loop with and without three dashboard clients polling and SSE streams open, over 200 lanes, and checks that tick time doesn't grow by more than a set margin and that the WAL is checkpointed. This guards R7.
- **Boundary.** Render every page with a `merge_ready` lane and check there is no form that posts anything but the kernel command kinds in section 5.
- **Panels.** The `echo` test panel renders on home, lane and group scopes. An app template that uses `template.HTML` fails the lint test.

Run them with the worker env cleared and the CI gates in [development](../development.md).

## 8. Risks

- **The view drifts from chat.** If the dashboard computes state its own way, it and `list_lanes` will disagree. Mitigation: the model calls `supervisor.Status`, `supervisor.Attention` and the captain's guidance, and the model test compares them.
- **Read-only SQLite on WAL is subtle.** A read-only connection still needs the `-shm` file, and readers that hold a snapshot block checkpoints. Mitigation: short reads with no open transaction, one connection for `data_version`, and the tests above.
- **A second way in is a second attack surface.** A browser on the same machine can be pointed at localhost. Mitigation: token, host check, origin check, CSP, and no action that deletes data without a typed confirm. Other local users on a shared host can reach the port but not the token. The page says that on a shared host they should not run it, and that is listed as a gap.
- **Worker text in a browser.** HTML is a richer place to inject than a terminal. Mitigation: one quoting partial, the template lint, and the escaping test with hostile inputs.
- **Scope creep toward a control panel.** Each new button is a new way to act without chat's context. Mitigation: actions are only the captain command kinds that already exist, and anything that writes outside the event path is out of scope.
- **Cost numbers mislead.** Transcripts differ by harness and version. Mitigation: only Claude Code at first, measured tokens shown as measured, dollars always labelled estimates, as `VISION.md:41` asks.

## 9. Open questions

- Q1. Should the supervisor record the notify command's result per attention item, so the outbox can say "sent" or "failed"? It is a small change to `noteAttention`, and the dashboard would read it.
- Q2. Should `ak dash` share its view model with `ak status`, so the CLI and the page come from one place? That would be a refactor of `cmd/ak` beyond this doc.
- Q3. Should presence and memory confirms be offered later? They write directly today. Routing them through events first would keep R1 simple.
- Q4. Does the goal key belong in the kernel, or in each app? A feed app would group too, which argues for the kernel.
