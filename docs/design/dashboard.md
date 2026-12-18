# A local dashboard: `ak dash`

**Status:** Proposed
**Author:** vsowrirajan
**Version:** 0.2 (2026-12-18). Revised after two reviews: guarded answers and actions, origin-bound action auth, a bounded snapshot, a stricter read-only open, an `Owes` with precedence, and corrected citations. Section 10 maps each finding to its fix.

## 1. Problem

Chat is the main interface, and it works well for one question at a time. It works less well for a picture of the whole fleet. With 20 lanes live (`-max-live`, [internals](../internals.md#events-and-the-supervisor)), the user asks `list_lanes`, then `show_lane` for each odd one, then `needs_attention`, then `recent_events`. Each answer is text the model has to relay. Nothing shows a lane's history as a timeline, or which PRs are red, or which pushes are still in flight.

VISION.md already welcomes this: "A local dashboard is welcome as a second place to see the same state and act on it, answering questions and discarding lanes included" (`VISION.md:62`). The architecture table lists it as planned, and says `ak status` is the closest thing today (`docs/architecture.md:126`). Known gaps lists "No outbox, attention budget, dashboard" (`docs/known-gaps.md:60`).

This doc proposes `ak dash`: a web page served by the `ak` binary on localhost, which reads `ak.db` and sends the user's actions through the same event path the CLI uses.

## 2. Where the data lives today

Almost everything the dashboard shows is already in `ak.db`.

| Panel | Source |
|---|---|
| Workers | `runs` (`internal/store/schema.sql:77-106`): `adapter`, `backend`, `phase`, `busy`, `last_hook_at`, `last_activity_at`, `wait_until`, `wait_reason`, `nudges`, `started_at`. Joined to `lanes` (`schema.sql:40-75`) on `current_run_id` for `repo`, `state`, `harness` (`internal/store/store.go:182`). |
| Lane timeline | `events` by `lane_id` (`schema.sql:4-22`), `runs` by `lane_id`, `audit` (`schema.sql:152-163`, index `audit_lane`), `decisions` (`schema.sql:121-136`), `messages` (`schema.sql:242-256`), `verdicts` (`schema.sql:168-190`), `side_findings` (`schema.sql:196-208`), `rulings` (`schema.sql:228-237`), and the effects below. |
| Checks and review | `lanes.checked_head`, `verify_step`, `verify_round`, `reviewed_head`, `review_lane`, `first_check`, and a review lane's `verdict` and `findings` (`internal/store/store.go:164-211`, `internal/store/records.go:40-80`) |
| PR follow rounds | `lanes.follow`, `follow_round`, `follow_rounds`, `follow_total`, `follow_end` (`internal/store/store.go:198-203`, `internal/store/records.go:93-117`), the `reply` effects (`internal/supervisor/forge.go:1018`) and the `follow_*` audit rows |
| Failures and dead events | `events` with `status = 'dead'`, `attempts`, `last_error` (`schema.sql:13-19`), and `lanes.outcome_reason` |
| Attention inbox | `attention` (`schema.sql:262-268`), the items from `supervisor.Attention` (`internal/supervisor/attention.go:196`), and their kinds (`attention.go:18-39`) |
| Outbox | `effects` (`schema.sql:109-119`): `kind` (`worktree`, `push`, `pr`, `reply`), `status`, `external_id`, `detail` |
| PR health | `forge_prs.status` (`schema.sql:213-223`), which holds a `devlane.PRStatus` as JSON (`internal/devlane/prstatus.go:38-58`): `head`, `state`, `mergeable`, `runs`, `checks`, `required`, `reviews` |
| Presence | `presence` (`schema.sql:279-285`) |
| Supervisor | the lock's owner record, which `captain.Leader` reads without probing the flock (`internal/captain/leader.go:23-31`), and the `leader` row (`schema.sql:138-150`) |

Four things aren't in the database, and the dashboard says so instead of guessing.

- **Notification delivery.** `noteAttention` records every new item, even when no notify command is set or presence holds the item (`internal/supervisor/attention.go:402-414`). The notifier can then drop it when its queue is full (`internal/supervisor/notify.go:40-45`), and a failed command is only logged. So the kernel knows an item was recorded, not that it was delivered.
- **Effect failures.** The schema comment lists `failed` as an effect status, but `app.RunEffect` never writes it. A failed lookup or call returns an error and leaves the row at `intent`. Only success writes `done` (`internal/app/effect.go:33-50`). The effect row stores no event id, so a dead event can't be tied to the effect it was running.
- **Cost.** `internal/store` has no token or dollar column, and `runs` doesn't record where a run's transcript lives.
- **Liveness without writes.** A supervisor that dies while idle commits nothing on the way out. Only the lock's owner record and the process table say it's gone.

## 3. Requirements

- R1. **One writer.** The dashboard never writes lane state. It reads `ak.db` through a read-only connection. An action is an event inserted the way `supervisor.Send` inserts the CLI's (`internal/supervisor/captain.go:302-329`), with the same checks. The supervisor applies it or rejects it.
- R2. **Localhost only.** It binds to a loopback address and refuses any other. Each start makes a fresh single-use token, and every request needs a credential derived from it.
- R3. **Worker text is data.** Anything a worker, reviewer, forge or repo wrote is shown escaped and quoted, marked as someone else's words, and never as HTML or markdown (`VISION.md:43-49`). Advice and "next" lines come only from kernel words.
- R4. **No hosted service.** Nothing leaves the machine. The page loads no fonts, scripts or images from the network.
- R5. **One static binary.** `ak dash` is a subcommand of `ak`. Templates, CSS and JS are embedded with `go:embed`, as `schema.sql` already is (`internal/store/store.go:20`). CI builds no node project. `CGO_ENABLED=0` still builds it.
- R6. **Works with no supervisor.** It shows the state as of the last commit, says plainly that no supervisor runs, and queues actions the way the CLI does ("queued as event N", `internal/captain/service.go:131-134`). It does not start a supervisor on its own.
- R7. **Never slows the tick.** The tick is single-threaded (`docs/known-gaps.md:53`). The dashboard runs in its own process, never takes a write lock to read, never holds a read transaction across a render, and adds at most one event row per user action.
- R8. **The boundary shows.** The page says the kernel never merges, closes PRs or deletes remote branches. It offers no button that would. Discard deletes the lane's local branch and worktree, and its confirm step says so by name.
- R9. **Apps add panels.** Kernel panels know nothing about PRs. The factory app adds its own panels, and a future feed app can add its own, without touching the kernel's handlers.
- R10. **An action means what the user saw.** An answer applies only to the question the page showed, and any action applies only if the lane hasn't moved since the page rendered.

Not in scope: remote access, more than one user, a phone channel, editing repo settings, writing memory notes, or switching presence mode. Those write to `ak.db` directly from the captain today (`docs/cli.md:34`), outside the event path, and can come later through the same rules.

## 4. Options

### Server-rendered Go templates with partial updates (recommended)

`html/template` renders every page in the `ak` process. A small hand-written script (about 150 lines, embedded) swaps in fresh HTML fragments when the data changes, in the style of htmx, and sends actions. With the script off, every page still reads as plain links, but the dashboard is read-only: actions need the script, since their credential travels as a header (section 5, Security).

- Escaping is the template engine's job, by context, so R3 holds by default rather than by care.
- No build step and no dependency. The JS is ours and small enough to read in review.
- The view model is Go, so it reuses `supervisor.Status` (`internal/supervisor/status.go:89`), the attention rules and the captain's `guidance` (`internal/captain/service.go:469`). The page and chat can't drift.
- Less slick than an SPA. Filtering and sorting are server round trips, which on localhost cost a millisecond.

We could vendor htmx itself (one file, BSD Zero clause). We'd rather not: it adds a third-party file to audit, and needs CSP changes for its inline handling. Our script needs only `fetch`, `replaceWith` and a fetch-based event stream.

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
   |-- read-only *sql.DB  (mode=ro, query_only)   --> snapshot --> templates --> browser
   |-- leader poll        (owner record, every 2s) ------------------------------^
   |
   '-- event writer       (store.Open, lazily)    --> guarded event --> events table
                                                                             |
                                                    ak supervise (separate) <'
```

`ak dash` is its own process. It never takes the leader lock, never probes the flock and never runs a tick. The supervisor doesn't know it exists.

### Opening the database

A new `store.OpenReadOnly(path)` opens `file:<path>?mode=ro&_pragma=query_only(1)&_pragma=busy_timeout(2000)`. Unlike `store.Open` (`internal/store/store.go:42-62`), it applies no schema and adds no columns. It makes no change to the database's contents. It is not free of file writes, though: on a WAL database, SQLite creates `ak.db-wal` and `ak.db-shm` beside it if they're missing, and leaves them there. That is the same pair the supervisor makes, so it's harmless in the user's own home.

Three cases get their own message instead of a raw SQLite error:

- **No `ak.db` yet.** A fresh install has no database until the first `ak` command. `mode=ro` then fails with "unable to open database file" (14). The page says there are no lanes yet, to submit a task first, and tries again every 2 seconds.
- **A directory it can't write.** When `-wal` and `-shm` are missing and the home's directory isn't writable, the first read fails with `SQLITE_READONLY_DIRECTORY` (1544). The page says SQLite needs to create those two files beside `ak.db`, and to run `ak dash` as the home's owner.
- **A schema of another generation.** See the next part.

### Schema generation

The `added` columns aren't enough to check, since new tables and indexes arrive through `CREATE ... IF NOT EXISTS` in `schema.sql` and never appear in `added` (`internal/store/store.go:157-212`). `PRAGMA user_version` is fixed at 1 (`schema.sql:1`). So phase 1 adds a schema generation. `store.SchemaGen` is a constant, and `store.Open` writes it to `meta` as `schema_gen` after applying the schema and the `added` columns. A test hashes `schema.sql` and the `added` list and fails if the hash changes without a bump of `SchemaGen`.

`OpenReadOnly` reads `meta.schema_gen`. Lower than the binary's (or absent): the page says the database is older than this `ak`, and to run `ak status` once to upgrade it. Higher: the page says this `ak` is older than the database, and to use the newer one. Either way it shows nothing else, rather than half the panels.

### The snapshot

Every page is built from one snapshot. The snapshot is collected in one read transaction, closed before rendering starts, so panels agree with each other and no WAL snapshot is held while HTML is written. Collection takes a few milliseconds, which doesn't hold up a checkpoint in practice.

`supervisor.Status` today reads every lane ever, closed ones included, and runs about six queries per lane (`internal/supervisor/status.go:89-130`, `store.ListLanes` at `internal/store/records.go:206`). `supervisor.Attention` then calls `Status` a second time (`attention.go:196-201`). Nothing prunes lanes or events. With 3,000 old lanes that is tens of thousands of point reads per snapshot. Phase 1 changes the supervisor package so the dashboard pays only for what it shows:

- `supervisor.StatusOf(q, now, busyStale, Scope)` takes a scope: every lane not `closed`, plus the newest `N` closed ones (`N` = 50 by default). `Status` becomes `StatusOf` with everything in scope, so `ak status` and chat don't change.
- It batches the per-lane reads. Decisions, messages, dead events, runs and the last move are each one query with `lane_id IN (...)` over the lanes in scope, not one per lane.
- `supervisor.AttentionFrom(q, views, now)` derives the items from views already loaded. `Attention` becomes `StatusOf` plus `AttentionFrom`, so its output doesn't change. The snapshot calls `StatusOf` once and feeds the same views to `AttentionFrom`.
- History is paged. The lanes table shows the snapshot's lanes and an "older" link that pages closed lanes by `updated_at`, one page per request, outside the live snapshot. A lane page reads its own timeline, 100 rows per page.

The timeline reads `events WHERE lane_id = ?`. `events` has no index on `lane_id` today, only `events_ready` (`schema.sql:23`). Phase 1 has the supervisor build `CREATE INDEX IF NOT EXISTS events_lane ON events(lane_id, id)` once, in `supervisor.Open` (`internal/supervisor/supervisor.go:226`). It isn't added to `schema.sql`, because every `store.Open` runs that file in an IMMEDIATE transaction, hook processes included. On a large `events` table the first open after an upgrade would build the index while hooks wait on the busy timeout. The dashboard never builds it. Until a supervisor has built it, the timeline still works, just with a scan.

### Live updates

Two signals drive refreshes.

- **Data.** `PRAGMA data_version` changes on a connection when another connection commits. The dashboard holds one dedicated read connection and checks it once a second. When it moves, the server collects one snapshot and tells every open page.
- **Leader.** A supervisor can die without committing anything. So every 2 seconds the dashboard also calls `captain.Leader(home)`, which reads the owner record and checks the process by pid and start time (`internal/captain/leader.go:23-31`). A change in the leader's pid, or in whether it's alive, pushes a header update and re-labels the workers panel. It never probes the flock, which could make a starting supervisor's lock attempt fail.

Pages listen on `/stream`, an event stream read with `fetch` so it carries the same credential as other requests, and then fetch only the fragments they show. With nothing changing, the cost is one pragma read a second, one owner-record read every 2 seconds, and no queries. With the supervisor writing every tick, it's one snapshot per change, at most one a second, shared by every tab.

### Panels

The home page has the panels below, each a fragment with its own URL so it can refresh alone.

**Workers.** One row per live run: harness (`runs.adapter`), repo, lane id and title, age (`now - started_at`), phase (`launching`, `live`) and busy state, the activity line that `supervisor.Status` already derives (`LaneView.Activity`, `status.go:16-30`), and the time of the last hook. `runs.last_hook_at` is the creation time of the last hook event (`internal/supervisor/events.go:197,213`), not a tick, so the column is labelled "last hook" and reads "none yet" when it is 0. With no supervisor, the panel's heading says the rows are what the last supervisor recorded, and that nothing is watching these workers now.

**Who owes the next move.** A column on the workers panel and on the lanes table. `dash.Owes(v LaneView, items []AttentionItem, leaderUp bool)` takes the lane's view and its attention items, since `merge_ready` and other forge items come from verdicts and PR reads, not from the lane row (`internal/supervisor/forge.go:645-651`). It goes down this list and stops at the first match.

| # | Lane | Owes |
|---|---|---|
| 1 | has a dead event | you: fix the cause, then redrive |
| 2 | has an open question, or is parked blocked, stale, paused or on its PR (`follow`) | you |
| 3 | has a `merge_ready` item | you: merge it on the forge |
| 4 | running, busy | the worker |
| 5 | running, inside a declared wait (`wait_until` in the future) | the worker, until that time |
| 6 | running, idle, nudges left | the kernel: it will nudge |
| 7 | running, idle, no nudges left | the kernel: it will park the lane as stale |
| 8 | queued | the kernel: launch, or relaunch backoff with its `RelaunchWait` |
| 9 | verifying | the kernel: checks, review or judge, from `verify_step` |
| 10 | following | the forge: reviewers and CI |
| 11 | done, a report lane or a `no_change` | you: read the report |
| 12 | done, delivered | you: review the branch or PR, then clean up |
| 13 | failed | you: retry or discard |
| 14 | cancelled | you: retry, discard or leave it |
| 15 | closed | nobody |

With no supervisor, rows 1 to 3 and 11 to 14 read "you, then the kernel once a supervisor runs", since the user's answer or action queues. Rows 4 to 10 read "nobody until a supervisor runs".

Rows 3 and 10 don't contradict. A followed lane gets no `merge_ready` item at all, since its findings go to the worker (`docs/known-gaps.md:46`). A `merge_ready` item only appears on a lane in `done`, and row 3 wins over row 12 there. The test covers two done lanes that differ only in a current green verdict.

**Attention inbox.** The items from `AttentionFrom`, grouped by kind: questions, blocked, ready (`review`, `merge_ready`), reports, failures, dead events and the rest (`attention.go:18-39`). Each item shows the kernel's `next:` text (`captain.Service.Note`, `internal/captain/service.go:747`) and its actions inline. A question shows the worker's options as buttons, its recommendation quoted, and any judge draft (`decisions.draft`, `schema.sql:134`) labelled as the judge's.

**Lanes.** A table of the snapshot's lanes, filterable by state, repo and harness, with done and closed lanes folded away by default and older ones paged. Clicking a lane opens its page.

**Lane page.** The lane's header (state, repo, branch, delivery, PR link, worktree) and one merged timeline, newest first, paged by 100:

- events (type, source, status, attempts, result), with dead ones marked red
- runs, with incarnation, how each ended (`end_cause`) and the nudges spent
- relaunches and nudges, from the audit rows
- questions and answers, steers and whether the worker read them (`Message.State`, `internal/store/records.go:677`)
- check results and review rounds, with each finding's severity
- PR follow rounds and the reply posted for each
- judge verdicts, with tier and status, and side findings
- effects, in the order they were written

Each row says who did it (`audit.actor`). A dev lane's review lanes (`review_of`) and judge lanes (`judge_of`) are nested under it. The page ends with the attach command `ak show` prints, so the user can watch the worker in a terminal.

**Failures.** Lanes in `failed`, with `outcome_reason`, plus every dead event with its type, attempts and error, and a redrive button.

**Outbox.** Two tables that the page keeps apart, since nothing in the database links them (section 2):

- **Effects.** Every effect row, newest first: kind, lane, status, `external_id` (the PR URL or pushed SHA) and age. A row still at `intent` is shown as "not finished". One older than `-deliver-timeout` is shown as "not finished for N minutes", not as failed, because the kernel doesn't record why. `done` rows show their result.
- **Dead events by lane.** The lane's dead events, from the failures panel, listed beside the effects of the same lane. The page doesn't claim one caused the other.

If a later supervisor change stores the event id and the failure on the effect row, the two tables can merge. That's Q1.

**Notifications.** The attention items the supervisor recorded, each labelled "attention recorded, delivery unknown". That's all the kernel knows today (section 2). Recording the notify command's outcome is Q1 too.

**Cost.** See phase 5. Until then the column reads "not measured".

**Boundary.** A fixed line at the top of every page: "agent-kernel never merges, closes PRs or deletes remote branches. You do that on the forge." A `merge_ready` item shows the PR link and "you merge it", never a merge button. When gated merging ([#205](https://github.com/venkata91/agent-kernel/issues/205)) lands, the page shows each gate and whether it held, and still has no merge button. Merging stays where the user's own approval lives.

### Acting

Actions need the page script. The script sends each action as a `fetch` POST with the action credential in a header (Security, below). With scripts off, buttons render disabled with a note that actions need JavaScript.

**Guarded events.** Each form carries what the page showed. The script sends it, and the dashboard puts it in the event. `Command` gets two fields:

```go
// internal/supervisor/captain.go
type Command struct {
	// ... the existing fields
	// Decision is the open question the user answered. An answer with
	// another id, or for a question no longer open, is rejected.
	Decision int64 `json:"decision,omitempty"`
	// AtMove is the lane's last move (store.LastMove) when the page
	// rendered. A command for a lane that moved since then is rejected.
	AtMove int64 `json:"at_move,omitempty"`
}
```

`store.LastMove` is the id of the lane's latest audit row that changed state (`internal/store/attention.go:52-57`). In `handleCaptain` (`internal/supervisor/captain.go:382-473`), before the transition check:

- an answer whose `Decision` isn't the lane's one open decision is rejected: "lane L's question N is no longer open, and it now asks M". Today any open question takes the answer, and `CloseDecisions` closes all of them (`captain.go:459-473`). `judgeAnsweredFirst` (`captain.go:368-380`) catches only the case where no question is open.
- any command whose `AtMove` isn't the lane's current last move is rejected: "lane L moved since you looked (now S)".

The dashboard sends these events with source `dash`, not `captain`. The supervisor routes `dash` to `handleCaptain` and requires both guards on every lane command from that source (and `Decision` on every answer). A supervisor from before this change rejects the source outright: "unknown event source" (`internal/supervisor/supervisor.go:625-638`). So an older supervisor can't apply an unguarded dashboard action, even one queued while no supervisor ran. A new supervisor also writes `dash_guards` = `"<epoch>:1"` to `meta` at start, the way it writes its harnesses (`supervisor.go:278`). While a live leader hasn't written it, the dashboard disables every button and says the running supervisor is from an older `ak` and needs a restart with this one.

The dashboard builds the payload with the same checks `supervisor.Send` runs (`captain.go:305-324`): an empty answer or steer, or text that looks like a secret, is refused before anything is written. Phase 3 splits those checks out of `Send` into `supervisor.CheckCommand`, so both callers share one copy. The dedup key is `dash:<kind>:<lane>:<nonce>`, with the nonce made by the page for each click, so a double click inserts one event.

**POST, redirect, GET.** A POST answers `303 See Other` to `/events/<id>`, the event's status fragment. A refresh or the back button then re-reads the status and never sends the action again.

**Pending.** The action returns at once. The lane shows a pending row with the event id, and all of that lane's buttons are disabled until the supervisor's verdict reaches the page on the stream: applied, rejected with the kernel's reason, or dead. With no supervisor, the row says in the CLI's words that the event is queued and runs when a supervisor starts, and the buttons stay disabled until then.

**Which buttons show.** A button shows only when the supervisor would accept it in the lane's state. The dashboard derives that from the transition table, not from a hand-written list. For each rule in `lane.Table` (`internal/lane/lane.go:128-191`) whose actor is `Captain`, the rule's event shows as a button in the rule's from-state. On top of that:

- review and judge lanes (`review_of`, `judge_of` set) get no buttons, since the supervisor rejects every captain command on them (`captain.go:405-413`)
- Answer shows only with an open question, one button per option plus free text, each carrying that decision's id
- Follow and Stop following in `parked` show only when the lane is parked on its PR (`lane.go:168`, `173`)
- Steer and Redrive aren't transitions. Steer shows on any lane that isn't done or closed, since those refuse messages ([internals](../internals.md#steering-a-worker)). Redrive shows on each dead event.
- Cleanup and `follow_up` aren't offered. Cleanup's landed check can block the tick for minutes (`docs/known-gaps.md:53`), and chat explains its refusals well. A fix round starts from a steer.

A test walks `lane.Table` and checks that every button the dashboard can render has a captain rule from that state, and that every captain rule it doesn't render is on the short exclusion list above.

**Discard.** Discard is destructive (`docs/attention.md:38`). Its confirm step names exactly what goes: "This deletes the local branch `ak/<lane>` and the worktree `<path>`. Commits on that branch that were never pushed are lost. A pushed branch or open PR stays on the forge." The names come from `lanes.branch` and `lanes.worktree`. The user types the lane id to confirm. The kernel's own code does this through `Release` with force (`internal/supervisor/factory.go:193-208`), which runs `git branch -D` (`internal/devlane/git.go:504`).

**The write handle.** The dashboard writes through a second handle, opened with `store.Open` on the first action, as the CLI does. Until the user acts, the dashboard makes no change to the database's contents.

### Security

The URL token, the read cookie and the action secret are three different things, because a cookie can't be scoped to a port. RFC 6265 section 8.5 says cookies don't isolate by port, and `SameSite` counts every port on `127.0.0.1` as the same site. So any other server on `127.0.0.1` that the browser talks to, such as a dev server a lane started, receives the dashboard's cookie.

- **Bind.** `-addr` must resolve to a loopback address. The default port is 0, any free one.
- **Start token.** 32 random bytes per start, held in memory. It is good for one exchange only, and for 2 minutes at most. `ak dash` prints `http://127.0.0.1:<port>/login?t=<token>`.
- **`-open`.** The token never goes in argv, where other users can read it in `/proc/<pid>/cmdline` unless `/proc` is mounted with `hidepid`. `-open` writes a 0600 file under `$AK_HOME/dash/` holding a page that redirects to the login URL, and hands the file's path to `xdg-open` or `open`. The server deletes the file once the token is used, or after 2 minutes.
- **Exchange.** `/login` checks the token, marks it used, and makes two new secrets. The read secret goes in a cookie named `ak_dash_<port>`, `HttpOnly`, `SameSite=Strict`, `Path=/`. Naming it by port keeps two dashboards on different ports from overwriting each other. The action secret goes only into the login response's page, in a `<meta>` tag that `dash.js` copies into `localStorage` before it replaces the location with `/`. `localStorage` is scoped by origin, and the origin includes the port. A second use of the token gets a page that says to start `ak dash` again.
- **What each secret allows.** The cookie allows GETs, so pages read. Every POST needs the action secret in an `X-Ak-Dash` header, which a cross-site form can't set and which never sits in a cookie or in any page after login. So a server on another port that receives the cookie can read the dashboard, but can't act. The page says so on a shared host.
- **Host and Origin.** Every request must carry `Host: 127.0.0.1:<port>` (or `localhost`, `[::1]` with the port), which stops DNS rebinding. Every POST must carry a matching `Origin`. These checks and the header secret are the real CSRF defense. `SameSite` adds nothing between localhost ports.
- **Restarts.** A restart makes new secrets, so old tabs get a page that says to use the new URL.
- **Headers.** `Content-Security-Policy: default-src 'self'; script-src 'self'; style-src 'self'; img-src 'self'; frame-ancestors 'none'; form-action 'self'`, plus `X-Content-Type-Options: nosniff`, `Referrer-Policy: no-referrer` and `Cache-Control: no-store` on the login response. No inline script or style, so the CSP needs no exceptions.
- **Untrusted text.** The view model types someone else's words as `panel.Untrusted` (see Kernel panels and app panels below), following the `worker_words` rule `ak attention -json` already uses (`docs/attention.md:32`) and `LaneView.ReasonByWorker` (`status.go:27-39`). Templates render it only through `quote`, which puts it in a `<blockquote class="untrusted">` with a label ("the worker wrote", "the reviewer wrote", "the forge returned") and `white-space: pre-wrap`. Never as markdown. Links inside quoted text aren't made clickable. The only links are ones the kernel built: PR URLs from `lanes.pr_url` and `effects.external_id`, shown only when they parse as `https://` URLs.
- **Secrets.** The page never shows a run's `token` (`schema.sql:81`) or any dashboard secret.

### No supervisor

The header shows the leader poll's result in `captain.SupervisorLine`'s words (`internal/captain/service.go:103-109`): running with its pid, or not running. With none, the workers panel says its rows are what the last supervisor recorded, and the `Owes` column switches to its no-supervisor wording. Actions still queue, and their pending rows say so. The dashboard doesn't start a supervisor: a page load is not a request to run workers. `ak dash -supervise` could do that later, by calling the same `captain.Starter.Ensure` the chat uses (`internal/captain/leader.go:48`).

### Session groups

Borrowed from Paloma: many lanes working on one goal, seen in one place. The kernel has no goal key today. Phase 4 groups by what the database already links: a dev lane with its review lanes (`review_of`) and judge lanes (`judge_of`). The group view shows them side by side: state, who owes the next move, PR health and cost, with a combined inbox of their attention items. It adds no new action. Each lane keeps its own buttons, since a bulk "discard all" is exactly the kind of destructive shortcut the vision warns against.

A real goal key (`lanes.goal`, set at submit) is a follow-up, outside this design's phases. It would add a kernel column that only apps interpret, so it should wait for a second app that needs it (Q4).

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

An app adds panels through a small leaf package, `internal/dash/panel`. It's a package of its own so that the factory (in `internal/supervisor` today) can import it while `internal/dash` imports the supervisor, with no import cycle. The `Untrusted` type the reviews called `dash.Untrusted` lives there as `panel.Untrusted`.

```go
// internal/dash/panel/panel.go
type Panel struct {
	ID    string // unique, e.g. "factory.pr"
	Title string
	Scope Scope  // Home, Lane or Group
	// Data reads what the panel shows from the dashboard's mode=ro handle.
	// Text from a worker, reviewer, forge or repo must be an Untrusted.
	Data func(ctx context.Context, q store.Q, laneIDs []string) (any, error)
	// Template is the panel's html/template text, parsed with the
	// kernel's funcs.
	Template string
	// Kinds limits a Lane panel to these lane kinds. Empty means all.
	Kinds []string
}

// Untrusted is text someone other than the kernel wrote. Only the quote
// func renders it. Printed any other way, it renders as a visible
// "[untrusted text not quoted]" placeholder, which the tests look for.
type Untrusted struct {
	text string
	who  string // "the worker", "the reviewer", "the forge"
}

func Words(who, text string) Untrusted

// String returns the placeholder, so {{.Body}} can't show the text.
func (Untrusted) String() string

type Panels interface {
	Panels() []Panel
}
```

The design choices behind it:

- **Data, not HTML.** A panel returns data and a template. The kernel parses the template with `html/template` and its own funcs, so an app can't skip escaping. A test parses each app template and fails on `template.HTML` or `safeHTML` use.
- **Untrusted can't leak unlabelled.** Its text is unexported, `String` returns the placeholder, and `quote` is the only func that reads the text. A factory panel that prints `{{.Review.Body}}` shows the placeholder, and the escaping test fails on it.
- **Read-only by `mode=ro`.** `Data` gets the dashboard's read handle. `store.Q` has `Exec` (`internal/store/store.go:26-30`), and `query_only` can be turned off from the same connection, so neither the type nor the pragma enforces it. The `mode=ro` open is what makes a write fail.
- **No new actions.** An app panel can render a button only for a kernel command kind, through the same guarded path. An app action of its own waits for `CaptainExtension` (kernel/app split phase 2), and then goes through it as an event, so R1 still holds.
- **Static.** Panels don't need a running app. The dashboard process has no `app.Kernel` to build the factory with, so the factory exposes its panels from a plain function (`supervisor.FactoryPanels()` today, `apps/factory.Panels()` after split phase 3). `cmd/ak` wires the list in, the same place that will pick apps.

A feed app would add a "today's feed" home panel and a lane panel for one digest's sources, and nothing in `internal/dash` changes.

### Cost

Phase 5 reads token counts for Claude Code runs from their transcripts.

- **Where.** At launch, the Claude Code adapter records the transcript path on the run, in a new `runs.transcript` column. The path depends on the run's `CLAUDE_CONFIG_DIR` (the shared worker home for a skills-pack run, `internal/adapter/claude/home.go:14-17`, or the user's own) and on the worktree. Neither is in `runs` today. A run from before the column has no path and shows "not measured".
- **Counted once.** A resumed run reuses the earlier run's `harness_session_id` (`internal/supervisor/runs.go:724-727`) and writes to the same transcript. So lane and group totals sum each distinct transcript once. A run's own share is the transcript's entries between its `started_at` and `ended_at`.
- **Labelled honestly.** The transcript is written by the worker's harness, in a directory the worker can reach, so its counts are worker-supplied. They're shown as "reported by the harness transcript", never as measured. Dollars are priced from a table in the binary and always say "estimate" (`VISION.md:41`).
- **Bounded.** It reads at most 64 MiB per transcript, off the request path, cached by file size and mtime. A longer file shows the part it read, marked partial.

Copilot and agy runs show "not measured".

## 6. Phases

| Phase | Work | Files | Done when | Days |
|---|---|---|---|---|
| 1 | Read-only store, schema generation and a bounded snapshot. `OpenReadOnly` and its three messages, `SchemaGen` and its stamp, `StatusOf` with batched reads, `AttentionFrom`, the `events_lane` index built in `supervisor.Open`, the snapshot transaction and `Owes`. No HTTP yet. | `internal/store/readonly.go`, `internal/store/readonly_test.go`, `internal/store/store.go` (`SchemaGen`, the stamp), `internal/store/schemagen_test.go`, `internal/supervisor/status.go` (`StatusOf`), `internal/supervisor/attention.go` (`AttentionFrom`), `internal/supervisor/status_test.go`, `internal/supervisor/supervisor.go` (the index), `internal/dash/snapshot.go`, `internal/dash/owes.go`, `internal/dash/timeline.go`, `internal/dash/snapshot_test.go`, `internal/dash/owes_test.go` | The snapshot matches `Status` and `Attention` on a seeded database, query counts stay bounded with a large closed history, and a write through the read handle fails | 4 |
| 2 | The server, read-only. Login exchange, the port-named cookie, Host and Origin checks, headers, templates, the embedded script and CSS, the stream with the data and leader signals, every kernel panel, the boundary line. | `internal/dash/server.go`, `internal/dash/auth.go`, `internal/dash/live.go`, `internal/dash/leader.go`, `internal/dash/embed.go`, `internal/dash/templates/*.html` (`layout`, `login`, `home`, `lane`, `failures`, `outbox`, `quoted`), `internal/dash/assets/dash.js`, `internal/dash/assets/dash.css`, `internal/dash/server_test.go`, `internal/dash/auth_test.go`, `internal/dash/live_test.go`, `cmd/ak/dash.go`, `cmd/ak/main.go` (the `dash` case and usage) | `ak dash` shows a live fleet, and the security and liveness tests pass | 5 |
| 3 | Guarded actions. `Command.Decision` and `Command.AtMove`, the `dash` source and its guards in the supervisor, the `dash_guards` meta, `CheckCommand` split out of `Send`, the action secret header, buttons derived from `lane.Table`, POST-redirect-GET, pending rows, the discard confirm step. | `internal/supervisor/captain.go`, `internal/supervisor/supervisor.go` (the `dash` source, the meta), `internal/supervisor/captain_test.go`, `internal/store/store.go` (`DashGuardsMeta`), `internal/dash/actions.go`, `internal/dash/buttons.go`, `internal/dash/templates/actions.html`, `internal/dash/actions_test.go`, `internal/dash/buttons_test.go`, `cmd/ak/dash_test.go` | Each button inserts a guarded event, the supervisor applies or rejects it, and a stale answer is rejected | 4 |
| 4 | App panels and groups. The `panel` package with `Untrusted` and `quote`, the factory's PR health, checks, review, follow and judge panels, the group view over `review_of` and `judge_of`. | `internal/dash/panel/panel.go`, `internal/dash/panel/panel_test.go`, `internal/dash/funcs.go`, `internal/supervisor/factorypanels.go`, `internal/supervisor/factorypanels_test.go`, `internal/dash/group.go`, `internal/dash/templates/group.html`, `internal/dash/group_test.go` | The factory panels render through the interface, and an `echo` test panel renders with no factory code | 3 |
| 5 | Cost, where known. `runs.transcript` recorded at launch, the transcript reader, per-transcript totals, the price table. | `internal/store/store.go` (`added`: `runs.transcript`), `internal/store/records.go` (`Run.Transcript`), `internal/adapter/adapter.go` (the launch result carries the path), `internal/adapter/claude/claude.go`, `internal/supervisor/runs.go`, `internal/dash/cost.go`, `internal/dash/cost_test.go`, `internal/dash/testdata/transcript.jsonl`, `docs/cost.md` | Tokens match a recorded transcript, a resumed lane counts its transcript once, and every dollar figure says "estimate" | 3 |
| 6 | Docs. A user page, the CLI line, the architecture row, known gaps. | `docs/dashboard.md`, `docs/cli.md`, `docs/architecture.md`, `docs/known-gaps.md`, `README.md` | Docs match the code | 1 |

About 20 days. Phases 1 to 3 are useful on their own and don't depend on the kernel/app split. Phase 4 needs only split phase 1, which is in (`internal/app/app.go`), and moves its factory file to `internal/apps/factory` when split phase 3 does.

## 7. Tests

**Opening the database**

- **Read-only contents.** Open a seeded `ak.db` with `OpenReadOnly`. An `INSERT` and an `UPDATE` both fail. So does one after `PRAGMA query_only = 0` on the same connection. A dump of every table is the same before and after.
- **WAL files.** Open a database with no `-wal` or `-shm` beside it and no supervisor. The read succeeds, the two files exist afterwards, and the contents are unchanged.
- **Read-only directory.** The same with the directory made read-only: the open returns the "run it as the home's owner" error, not a raw 1544.
- **No database.** A home with no `ak.db` returns the "no lanes yet" state, and the page picks the database up once it appears.
- **Schema generation.** A database stamped with an older `SchemaGen`, or none, gets the "run `ak status` once" message. One with a newer stamp gets the "this `ak` is older" message. Neither changes `PRAGMA schema_version`. A test hashes `schema.sql` and the `added` list and fails if the hash changes while `SchemaGen` doesn't.

**The snapshot**

- **Matches chat.** Seed lanes in every state with runs, events, dead events, decisions, messages, effects, verdicts and a `forge_prs` row. With everything in scope, `StatusOf` and `AttentionFrom` match `Status` and `Attention` item for item.
- **Bounded.** Seed 5,000 closed lanes with events, and 10 live ones. Count the queries one snapshot runs through a counting `store.Q`. The count doesn't grow with the closed history, and `StatusOf` is called once.
- **One transaction.** The snapshot runs in a single read transaction, and no transaction is open when rendering starts.
- **Owes.** One case per row of the table in section 5, each with and without a supervisor. Two done lanes that differ only in a current green verdict: the one with `merge_ready` owes "merge it", the other "review, then clean up". A following lane never owes "merge it".

**Liveness**

- **Idle supervisor killed.** Start a supervisor with no lanes, open the dashboard, then SIGKILL the supervisor so nothing more is committed. Within two leader polls the header says not running, and the workers panel and `Owes` switch to their no-supervisor wording.
- **Last hook.** A run with `last_hook_at` 0 shows "none yet", and the column is labelled "last hook".

**Security**

- **Auth.** No credential, a wrong token, a reused token, a token past 2 minutes, a token from a past start, a wrong `Host`, a POST with a foreign or missing `Origin`, and a POST with the cookie but no `X-Ak-Dash` header all get 403 and insert no event. A non-loopback `-addr` is refused at start.
- **Two ports.** Two dashboards on two ports of `127.0.0.1` share one cookie jar (`net/http/cookiejar`). Each keeps working after the other logs in, so neither signs the other out. A plain HTTP server on a third port receives both cookies. Replaying a cookie to either dashboard reads pages but can't act, since POSTs need the header secret.
- **`-open`.** The started command's argv has no token. The file it opens is mode 0600 and is gone after the exchange.
- **Escaping.** Seed worker text, reviewer findings, a dead event's `last_error`, PR review bodies and a lane title with `<script>`, `"><img onerror=...>`, `javascript:` links, markdown and ANSI escapes. Render every page and fragment and check the raw HTML has none of them unescaped, that each sits inside a `blockquote.untrusted`, and that no page shows the "[untrusted text not quoted]" placeholder.
- **Template lint.** A test fails any kernel or app template that uses `template.HTML` or `safeHTML`.

**Actions**

- **Stale answer.** A lane asks question A, and the page renders A's buttons. The test then answers A from chat, the worker asks B, and only then the page posts its answer to A. The supervisor rejects it, B stays open, and the page shows the rejection with B.
- **Lane moved.** The page renders pause for a running lane. The lane parks, and the page's pause is rejected with "moved since you looked".
- **Old supervisor.** A live leader with no `dash_guards` meta gets every button disabled. An event with source `dash` handled by a supervisor without the change is rejected as an unknown source.
- **Same checks as the CLI.** For each button, the dashboard runs `CheckCommand` and builds the payload `Send` would build for the CLI, plus `decision` and `at_move`. An empty answer and a steer that looks like a secret are refused before any event is written.
- **Double click.** Two posts with the same nonce insert one event.
- **POST, redirect, GET.** A POST returns 303 to the event's status, and fetching that URL again inserts nothing.
- **Pending.** After a post, the lane's buttons are disabled until the verdict arrives. With no supervisor, the row says "queued as event N".
- **Buttons from the table.** For every lane state and kind, every rendered button has a captain rule in `lane.Table` from that state, or is Steer or Redrive. Every captain rule not rendered is on the exclusion list. Review and judge lanes render no buttons.
- **Discard confirm.** The confirm step names `lanes.branch` and `lanes.worktree`, and says unpushed commits are lost and a pushed branch or PR stays. Without the typed lane id, nothing is posted.
- **End to end.** In `cmd/ak`, a real supervisor runs the fake harness. The dashboard answers a question, and the lane goes back to `queued` and then `running`.
- **Boundary.** Render every page with a `merge_ready` lane and check the banner says "remote branches", and that no form posts anything but the kernel command kinds above.

**The tick**

The tick isn't tested by wall-clock margins, which flake on loaded CI machines. These structural checks guard R7 instead:

- **No write lock.** The dashboard's read handle is opened `mode=ro`, and a wrapping driver fails the test on any `BEGIN IMMEDIATE`, `BEGIN EXCLUSIVE` or write statement through it. The only writes come from the action handle, one per action.
- **No transaction across a render.** A wrapping `store.Q` counts open read transactions, and the render entry point asserts the count is zero.
- **Checkpoints go through.** With three clients connected, streams open and the snapshot loop running, a writer's `PRAGMA wal_checkpoint(PASSIVE)` checkpoints every frame in the log.

A benchmark, `BenchmarkTickWithDash`, still measures tick time with and without clients. It reports and doesn't gate.

**Panels and cost**

- **Panels.** The `echo` test panel renders on home, lane and group scopes. A panel that prints an `Untrusted` field without `quote` renders the placeholder and fails the escaping test.
- **Cost.** Tokens match a recorded transcript. Two incarnations that share one transcript count it once in the lane total, and each run's share covers only its own time window. A file over 64 MiB is read up to the cap and marked partial. Every dollar figure says "estimate".

Run them with the worker env cleared and the CI gates in [development](../development.md).

## 8. Risks

- **The view drifts from chat.** If the dashboard computes state its own way, it and `list_lanes` will disagree. Mitigation: `Status` and `Attention` become thin wrappers over `StatusOf` and `AttentionFrom`, and the snapshot test compares them.
- **Changing `Status` touches chat.** `StatusOf` and batched reads are a supervisor change under every `list_lanes`. Mitigation: `Status` keeps its output, the existing suite runs unchanged, and the snapshot test checks item for item.
- **Read-only SQLite on WAL is subtle.** A `mode=ro` connection creates `-wal` and `-shm` when they're missing, fails in a read-only directory, and a reader that holds a snapshot blocks checkpoints. Mitigation: clear messages for each case, one short read transaction per snapshot, and the tests above.
- **A second way in is a second attack surface.** A browser on the same machine can be pointed at localhost, and a cookie reaches every localhost port. Mitigation: a single-use start token, a read cookie that can't act, an action secret held only in origin-scoped storage and sent as a header, Host and Origin checks, CSP, and a typed confirm for discard. The honest limit: any local server the browser visits gets the read cookie and can read the dashboard's pages. Other users on a shared host can reach the port, and could read the token from argv if `-open` passed it there, which is why it doesn't. The page says not to run it on a shared host, and that's listed as a gap.
- **Stale pages act on the wrong thing.** A page is always a little behind. Mitigation: the decision id and the last move travel with every action, and the supervisor rejects a mismatch at the moment it applies the event.
- **Worker text in a browser.** HTML is a richer place to inject than a terminal. Mitigation: `Untrusted`, one quoting func, the template lint, and the escaping test with hostile inputs.
- **Scope creep toward a control panel.** Each new button is a new way to act without chat's context. Mitigation: actions are only the captain command kinds that already exist, and anything that writes outside the event path is out of scope.
- **Cost numbers mislead.** Transcripts differ by harness and version, and a worker can write its own. Mitigation: only Claude Code at first, counts labelled as reported by the transcript, dollars always labelled estimates, as `VISION.md:41` asks.

## 9. Open questions

- Q1. Should the supervisor record the notify command's outcome per attention item, and store the event id and the failure on an effect row? Then the outbox could say "delivered" or "failed", and tie a dead event to its effect.
- Q2. Should `ak status` render from the same snapshot as the page, so the CLI and the page come from one place? That's a refactor of `cmd/ak` beyond this doc.
- Q3. Should presence and memory confirms be offered later? They write directly today. Routing them through events first would keep R1 simple.
- Q4. When a second app arrives, does a goal key belong in the kernel or in each app? A feed app would group too, which argues for the kernel. Until then, groups follow `review_of` and `judge_of`.

## 10. Review findings

Two reviews of version 0.1 raised 4 blocking and 17 non-blocking findings between them, with some overlap. Each one was checked against the code at the branch's head, and each held. None was wrong.

| Finding | Fix in this version |
|---|---|
| An answer can land on a newer question (both reviews, blocking) | `Command.Decision`, rejected unless it's the open question. POST-redirect-GET. `AtMove` on every action. A `dash` source that older supervisors reject. Acting |
| A cookie isn't scoped to a port (both) | A port-named read cookie, a single-use start token, an action secret sent as a header, `-open` through a 0600 file. Security |
| The banner says the kernel never deletes branches, but discard deletes the local one | "remote branches" in R8 and the banner, and a confirm step that names the branch and worktree. Acting, Discard |
| A dead idle supervisor still shows as running, and `last_hook_at` isn't a tick time | An independent leader poll, and a "last hook" label. Live updates, Panels |
| "Sent, result not recorded" overstates notifications | "attention recorded, delivery unknown". Panels, Notifications |
| No link from a failed effect to its dead event | Unfinished intents and dead events shown apart. Panels, Outbox |
| `Owes` can't see `merge_ready`, and its table has gaps | `Owes` takes attention items, has a precedence order and the missing rows. Panels |
| The snapshot isn't bounded | `StatusOf` with a scope and batched reads, `AttentionFrom`, paged history. The snapshot |
| "Shown when" disagrees with `lane.Table` | Buttons derived from the table, with review and judge lanes excluded. Acting |
| `mode=ro` creates files and fails in a read-only directory, with no case for a missing database | "No change to the database's contents", the 1544 message, the missing-database state. Opening the database |
| The column check misses new tables and indexes | `SchemaGen` stamped in `meta`. Schema generation |
| App panels can show untrusted text unlabelled, and `store.Q` isn't read-only | `panel.Untrusted`, and "read-only by `mode=ro`". Kernel panels and app panels |
| Transcripts are found, counted and trusted wrongly | `runs.transcript`, one count per distinct transcript, "reported by the harness transcript", a byte cap. Cost |
| The tick test is a wall-clock margin | Structural checks, with a benchmark that doesn't gate. Tests |
| Wrong citations: `captain.Leader` and the flock, `docs/attention.md` lines | `leader.go:23-31` reads the owner record, not the flock. `docs/attention.md:32` and `:38` |
| The `events_lane` index would be built by every `store.Open` | Built once in `supervisor.Open`. The snapshot |
| A goal column adds a kernel field only apps read | Left as a follow-up. Groups use `review_of` and `judge_of`. Session groups |
