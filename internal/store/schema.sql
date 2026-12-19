PRAGMA user_version = 1;

-- The inbox. Short-lived CLI calls (captain, worker, hook) only insert here.
CREATE TABLE IF NOT EXISTS events (
  id               INTEGER PRIMARY KEY,
  source           TEXT    NOT NULL,             -- captain | worker | hook | timer | kernel
  type             TEXT    NOT NULL,
  lane_id          TEXT    NOT NULL DEFAULT '',
  run_id           INTEGER NOT NULL DEFAULT 0,
  token            TEXT    NOT NULL DEFAULT '',  -- incarnation token for worker and hook events
  dedup_key        TEXT    NOT NULL UNIQUE,
  payload          TEXT    NOT NULL DEFAULT '{}',
  status           TEXT    NOT NULL DEFAULT 'pending', -- pending | claimed | done | dead
  attempts         INTEGER NOT NULL DEFAULT 0,
  available_at     INTEGER NOT NULL,
  claimed_by       TEXT    NOT NULL DEFAULT '',
  claim_expires_at INTEGER NOT NULL DEFAULT 0,
  result           TEXT    NOT NULL DEFAULT '',  -- applied | rejected:<reason> | ignored:<reason>
  last_error       TEXT    NOT NULL DEFAULT '',
  created_at       INTEGER NOT NULL,
  done_at          INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS events_ready ON events(status, available_at, id);

-- Durable deadlines, kept apart from the inbox. Firing one inserts an event.
CREATE TABLE IF NOT EXISTS timers (
  id           INTEGER PRIMARY KEY,
  fire_at      INTEGER NOT NULL,
  type         TEXT    NOT NULL,
  lane_id      TEXT    NOT NULL DEFAULT '',
  run_id       INTEGER NOT NULL DEFAULT 0,
  payload      TEXT    NOT NULL DEFAULT '{}',
  dedup_key    TEXT    NOT NULL UNIQUE,
  fired_at     INTEGER NOT NULL DEFAULT 0,
  cancelled_at INTEGER NOT NULL DEFAULT 0,
  created_at   INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS timers_due ON timers(fired_at, cancelled_at, fire_at);

CREATE TABLE IF NOT EXISTS lanes (
  id              TEXT    PRIMARY KEY,
  pack            TEXT    NOT NULL,
  title           TEXT    NOT NULL,
  task            TEXT    NOT NULL,
  repo            TEXT    NOT NULL,
  base_branch     TEXT    NOT NULL,
  branch          TEXT    NOT NULL,
  worktree        TEXT    NOT NULL DEFAULT '',
  worktree_state  TEXT    NOT NULL DEFAULT 'none', -- none | present | removed
  state           TEXT    NOT NULL,
  parked_reason   TEXT    NOT NULL DEFAULT '',
  current_run_id  INTEGER NOT NULL DEFAULT 0,
  relaunches      INTEGER NOT NULL DEFAULT 0,
  verify_attempts INTEGER NOT NULL DEFAULT 0,
  not_before      INTEGER NOT NULL DEFAULT 0,      -- relaunch backoff
  feedback        TEXT    NOT NULL DEFAULT '',     -- carried into the next run's prompt
  pr_url          TEXT    NOT NULL DEFAULT '',
  delivery        TEXT    NOT NULL DEFAULT 'pr',   -- pr | push | local | none (a report lane)
  report          TEXT    NOT NULL DEFAULT '',     -- findings or no-change reason a lane ended with
  outcome_reason  TEXT    NOT NULL DEFAULT '',
  created_at      INTEGER NOT NULL,
  updated_at      INTEGER NOT NULL,
  checks          TEXT    NOT NULL DEFAULT '',     -- the lane's own checks as a JSON array; '' uses the repo's
  no_checks       INTEGER NOT NULL DEFAULT 0,
  review          TEXT    NOT NULL DEFAULT '',     -- on | off | '' (the repo's setting)
  summary         TEXT    NOT NULL DEFAULT '',     -- the worker's complete summary
  verify_step     TEXT    NOT NULL DEFAULT '',     -- '' | checks | review: what verification waits on
  verify_round    INTEGER NOT NULL DEFAULT 0,
  checked_head    TEXT    NOT NULL DEFAULT '',
  reviewed_head   TEXT    NOT NULL DEFAULT '',
  review_lane     TEXT    NOT NULL DEFAULT '',     -- the current round's review lane
  review_of       TEXT    NOT NULL DEFAULT '',     -- a review lane's: the lane it reviews
  start_at        TEXT    NOT NULL DEFAULT '',     -- a review lane's: the commit its worktree starts at
  verdict         TEXT    NOT NULL DEFAULT ''      -- a review lane's: approve | changes
);

CREATE TABLE IF NOT EXISTS runs (
  id                 INTEGER PRIMARY KEY,
  lane_id            TEXT    NOT NULL REFERENCES lanes(id),
  incarnation        INTEGER NOT NULL,
  token              TEXT    NOT NULL UNIQUE,
  adapter            TEXT    NOT NULL,
  adapter_version    TEXT    NOT NULL DEFAULT '',
  backend            TEXT    NOT NULL DEFAULT '',
  session_name       TEXT    NOT NULL DEFAULT '',
  harness_session_id TEXT    NOT NULL DEFAULT '',
  pid                INTEGER NOT NULL DEFAULT 0,
  pid_start          TEXT    NOT NULL DEFAULT '',
  phase              TEXT    NOT NULL DEFAULT 'launching', -- launching | live | exited
  busy               TEXT    NOT NULL DEFAULT '',          -- '' (unknown) | busy | idle | exiting
  last_hook          TEXT    NOT NULL DEFAULT '',
  last_hook_at       INTEGER NOT NULL DEFAULT 0,
  last_hook_event    INTEGER NOT NULL DEFAULT 0,
  last_activity_at   INTEGER NOT NULL DEFAULT 0,
  wait_until         INTEGER NOT NULL DEFAULT 0,
  wait_reason        TEXT    NOT NULL DEFAULT '',
  nudges             INTEGER NOT NULL DEFAULT 0,
  lease_owner        INTEGER NOT NULL DEFAULT 0,   -- unused
  lease_expires_at   INTEGER NOT NULL DEFAULT 0,   -- unused
  started_at         INTEGER NOT NULL,
  ended_at           INTEGER NOT NULL DEFAULT 0,
  end_cause          TEXT    NOT NULL DEFAULT '',
  exit_confirmed     INTEGER NOT NULL DEFAULT 0,
  memory_ids         TEXT    NOT NULL DEFAULT '',  -- the memory notes its brief showed, space-separated
  UNIQUE (lane_id, incarnation)
);

-- External side effects. Write intent, look up externally, create only if absent.
CREATE TABLE IF NOT EXISTS effects (
  id          INTEGER PRIMARY KEY,
  lane_id     TEXT    NOT NULL,
  kind        TEXT    NOT NULL,             -- worktree | push | pr
  idem_key    TEXT    NOT NULL UNIQUE,
  status      TEXT    NOT NULL DEFAULT 'intent', -- intent | done | failed
  external_id TEXT    NOT NULL DEFAULT '',
  detail      TEXT    NOT NULL DEFAULT '',
  created_at  INTEGER NOT NULL,
  updated_at  INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS decisions (
  id             INTEGER PRIMARY KEY,
  lane_id        TEXT    NOT NULL,
  run_id         INTEGER NOT NULL,
  question       TEXT    NOT NULL,
  options        TEXT    NOT NULL DEFAULT '[]',
  recommendation TEXT    NOT NULL DEFAULT '',
  status         TEXT    NOT NULL DEFAULT 'open', -- open | answered | withdrawn
  answer         TEXT    NOT NULL DEFAULT '',
  created_at     INTEGER NOT NULL,
  answered_at    INTEGER NOT NULL DEFAULT 0,
  held_until     INTEGER NOT NULL DEFAULT 0, -- the question waits for the judge until then
  verdict_id     INTEGER NOT NULL DEFAULT 0, -- the judge's verdict that answered it
  draft          TEXT    NOT NULL DEFAULT '', -- the judge's draft when it left the question to the captain
  refusal        TEXT    NOT NULL DEFAULT ''  -- the hard rule that refused the judge's answer, and why
);

CREATE TABLE IF NOT EXISTS leader (
  id          INTEGER PRIMARY KEY CHECK (id = 1),
  epoch       INTEGER NOT NULL,
  pid         INTEGER NOT NULL,
  pid_start   TEXT    NOT NULL,
  boot_id     TEXT    NOT NULL,
  host        TEXT    NOT NULL,
  acquired_at INTEGER NOT NULL,
  kinds_epoch INTEGER NOT NULL DEFAULT 0,  -- = epoch: the leader runs lane kinds and delivery modes
  verify_epoch INTEGER NOT NULL DEFAULT 0, -- = epoch: the leader runs checks, reviews and no-mistakes delivery
  judge_epoch INTEGER NOT NULL DEFAULT 0,  -- = epoch: the leader runs judge lanes
  act_epoch   INTEGER NOT NULL DEFAULT 0   -- = epoch: the leader applies judge verdicts
);

CREATE TABLE IF NOT EXISTS audit (
  id       INTEGER PRIMARY KEY,
  at       INTEGER NOT NULL,
  actor    TEXT    NOT NULL,
  lane_id  TEXT    NOT NULL DEFAULT '',
  run_id   INTEGER NOT NULL DEFAULT 0,
  event_id INTEGER NOT NULL DEFAULT 0,
  action   TEXT    NOT NULL,
  before   TEXT    NOT NULL DEFAULT '',
  after    TEXT    NOT NULL DEFAULT '',
  detail   TEXT    NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS audit_lane ON audit(lane_id, id);

-- Answers to kernel.decide events (docs/design/judge-lane.md), written before
-- anything applies them. judge_lane is empty for the rule tier.
CREATE TABLE IF NOT EXISTS verdicts (
  id                 INTEGER PRIMARY KEY,
  lane_id            TEXT    NOT NULL,
  event_id           INTEGER NOT NULL,             -- the kernel.decide event
  judge_lane         TEXT    NOT NULL DEFAULT '',
  class              TEXT    NOT NULL,
  tier               TEXT    NOT NULL,             -- rule | cheap | strong
  adapter            TEXT    NOT NULL DEFAULT '',
  model              TEXT    NOT NULL DEFAULT '',
  subject_head       TEXT    NOT NULL DEFAULT '',
  subject_occurrence TEXT    NOT NULL,
  action             TEXT    NOT NULL,
  items              TEXT    NOT NULL DEFAULT '[]', -- [{ref, disposition, note}]
  reason             TEXT    NOT NULL DEFAULT '',
  confidence         TEXT    NOT NULL DEFAULT '',  -- high | low
  status             TEXT    NOT NULL CHECK (status IN
                       ('applied', 'shadow', 'passed_up', 'refused', 'stale', 'late', 'escalated', 'overridden')),
  rule               TEXT    NOT NULL DEFAULT '',  -- the hard rule that refused it
  created_at         INTEGER NOT NULL,             -- when the decision was raised
  decided_at         INTEGER NOT NULL,
  run_id             INTEGER NOT NULL DEFAULT 0,   -- the run the decision was raised for
  answer             INTEGER NOT NULL DEFAULT 0    -- an answer's option, from 1
);
CREATE INDEX IF NOT EXISTS verdicts_lane ON verdicts(lane_id, id);

-- Problems a worker saw outside its task (complete's side_findings), in repos
-- with a judge block. status is open until a verdict records, ignores or
-- escalates it; one the fallback leaves stays open.
CREATE TABLE IF NOT EXISTS side_findings (
  id         INTEGER PRIMARY KEY,
  lane_id    TEXT    NOT NULL,
  run_id     INTEGER NOT NULL,
  idx        INTEGER NOT NULL,
  text       TEXT    NOT NULL,
  status     TEXT    NOT NULL DEFAULT 'open', -- open | recorded | ignored | escalated
  verdict_id INTEGER NOT NULL DEFAULT 0,
  reason     TEXT    NOT NULL DEFAULT '',     -- the verdict's reason
  created_at INTEGER NOT NULL,
  updated_at INTEGER NOT NULL,
  UNIQUE (run_id, idx)
);

CREATE TABLE IF NOT EXISTS pr_url_aliases (
  old_url TEXT PRIMARY KEY,
  pr_url  TEXT NOT NULL,
  github_id TEXT NOT NULL DEFAULT ''
);

CREATE TABLE IF NOT EXISTS pr_lane_aliases (
  lane_id TEXT NOT NULL REFERENCES lanes(id) ON DELETE CASCADE,
  old_url TEXT NOT NULL,
  pr_url TEXT NOT NULL,
  github_id TEXT NOT NULL,
  PRIMARY KEY (lane_id, old_url)
);

-- The forge poller's latest read of each delivered lane's PR, when the lane's
-- repo turns the poller on. status is the last good read as JSON; a failed
-- read keeps it and counts a failure.
CREATE TABLE IF NOT EXISTS forge_prs (
  lane_id    TEXT    PRIMARY KEY,
  pr_url     TEXT    NOT NULL,
  status     TEXT    NOT NULL DEFAULT '',
  read_at    INTEGER NOT NULL DEFAULT 0, -- when status was read
  polled_at  INTEGER NOT NULL DEFAULT 0, -- the last try, good or not
  next_at    INTEGER NOT NULL DEFAULT 0,
  failures   INTEGER NOT NULL DEFAULT 0, -- failed reads in a row
  last_error TEXT    NOT NULL DEFAULT '',
  finished   INTEGER NOT NULL DEFAULT 0  -- the PR merged or closed: no more polls
);

-- Calls a worker made on its own when its task was unclear (the ruling
-- tool), so the user can see and undo them. The text is the worker's,
-- redacted, and reaches the user quoted.
CREATE TABLE IF NOT EXISTS rulings (
  id         INTEGER PRIMARY KEY,
  lane_id    TEXT    NOT NULL,
  run_id     INTEGER NOT NULL,
  what       TEXT    NOT NULL,
  why        TEXT    NOT NULL,
  cost       TEXT    NOT NULL,
  undone_at  INTEGER NOT NULL DEFAULT 0,
  created_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS rulings_lane ON rulings (lane_id);

-- Captain messages to a lane's worker. A running worker is told to read them;
-- otherwise they go in the next run's prompt.
CREATE TABLE IF NOT EXISTS messages (
  id           INTEGER PRIMARY KEY,
  lane_id      TEXT    NOT NULL,
  seq          INTEGER NOT NULL,
  text         TEXT    NOT NULL,
  created_at   INTEGER NOT NULL,
  run_id       INTEGER NOT NULL DEFAULT 0,  -- the run it was last delivered to
  via          TEXT    NOT NULL DEFAULT '', -- doorbell | prompt
  delivered_at INTEGER NOT NULL DEFAULT 0,
  rings        INTEGER NOT NULL DEFAULT 0,  -- doorbells rung for run_id
  rung_at      INTEGER NOT NULL DEFAULT 0,
  gave_up_at   INTEGER NOT NULL DEFAULT 0,  -- rings ran out; the captain is told
  acked_at     INTEGER NOT NULL DEFAULT 0,
  UNIQUE (lane_id, seq)
);

-- Attention items the supervisor has recorded: a worker question, a blocked,
-- stale or failed lane, a PR to review, a silent worker, a dead event. One
-- row per occurrence, so ids order them and a caller's cursor is the last id
-- it was shown.
CREATE TABLE IF NOT EXISTS attention (
  id         INTEGER PRIMARY KEY,
  key        TEXT    NOT NULL UNIQUE,
  lane_id    TEXT    NOT NULL DEFAULT '',
  kind       TEXT    NOT NULL,
  created_at INTEGER NOT NULL
);

-- Facts about the database itself, such as work an upgrade left to do.
CREATE TABLE IF NOT EXISTS meta (
  key   TEXT PRIMARY KEY,
  value TEXT NOT NULL
);

-- The captain's presence: present (the default, no row), away or quiet. The
-- captain writes it directly; the supervisor only reads it, to hold routine
-- notifications. One row, so it survives supervisor restarts.
CREATE TABLE IF NOT EXISTS presence (
  id           INTEGER PRIMARY KEY CHECK (id = 1),
  mode         TEXT    NOT NULL,
  since        INTEGER NOT NULL,
  audit_mark   INTEGER NOT NULL DEFAULT 0,  -- the newest audit id when the mode was set
  instructions TEXT    NOT NULL DEFAULT '', -- away mode: the user's own words, verbatim
  away_id      INTEGER NOT NULL DEFAULT 0,
  expected_return TEXT NOT NULL DEFAULT '',
  session      TEXT NOT NULL DEFAULT ''
);

CREATE TABLE IF NOT EXISTS away_windows (
  id INTEGER PRIMARY KEY,
  entered_at INTEGER NOT NULL,
  ended_at INTEGER NOT NULL DEFAULT 0
);

CREATE TABLE IF NOT EXISTS away_mandates (
  id INTEGER PRIMARY KEY,
  away_id INTEGER NOT NULL REFERENCES away_windows(id),
  at INTEGER NOT NULL,
  words TEXT NOT NULL,
  expected_return TEXT NOT NULL DEFAULT '',
  session TEXT NOT NULL DEFAULT ''
);

CREATE TABLE IF NOT EXISTS away_actions (
  id INTEGER PRIMARY KEY,
  away_id INTEGER NOT NULL REFERENCES away_windows(id),
  mandate_id INTEGER NOT NULL REFERENCES away_mandates(id),
  at INTEGER NOT NULL,
  action TEXT NOT NULL,
  mandate TEXT NOT NULL,
  lane_id TEXT NOT NULL DEFAULT '',
  event_id INTEGER NOT NULL DEFAULT 0,
  session TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS away_actions_at ON away_actions(at, id);
CREATE INDEX IF NOT EXISTS away_mandates_window ON away_mandates(away_id, id);

-- When each user last caught up, so a catch-up can say what happened since.
CREATE TABLE IF NOT EXISTS seen (
  user       TEXT    PRIMARY KEY,
  at         INTEGER NOT NULL,
  audit_mark INTEGER NOT NULL DEFAULT 0
);

-- Memory: notes that later workers and the captain's assistant load, kept here
-- and never written into a repo. scope is user (every repo) or repo, with repo
-- the repo's key. status is active, unreviewed (a worker's note the user has
-- not confirmed) or archived. Only rename deduplication deletes rows; aliases
-- preserve their ids. Other removals archive them.
CREATE TABLE IF NOT EXISTS memory_repo_aliases (
  old_key TEXT PRIMARY KEY,
  repo    TEXT NOT NULL,
  github_id TEXT NOT NULL DEFAULT ''
);

CREATE TABLE IF NOT EXISTS memory_lane_repos (
  lane_id TEXT PRIMARY KEY REFERENCES lanes(id) ON DELETE CASCADE,
  repo TEXT NOT NULL,
  github_id TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS memory_note_aliases (
  old_id INTEGER PRIMARY KEY,
  note_id INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS memory (
  id             INTEGER PRIMARY KEY,
  scope          TEXT    NOT NULL,
  repo           TEXT    NOT NULL DEFAULT '',
  text           TEXT    NOT NULL,
  norm           TEXT    NOT NULL,             -- text normalized for duplicate checks
  tier           TEXT    NOT NULL,             -- pinned | aging | perishable
  until_cond     TEXT    NOT NULL DEFAULT '',  -- perishable: when it stops holding
  status         TEXT    NOT NULL,
  source         TEXT    NOT NULL,             -- user | worker
  lane_id        TEXT    NOT NULL DEFAULT '',  -- the lane whose worker wrote it
  corrects       INTEGER NOT NULL DEFAULT 0,   -- a note this one says is wrong
  created_at     INTEGER NOT NULL,
  reinforced_at  INTEGER NOT NULL,
  reinforced     INTEGER NOT NULL DEFAULT 0,   -- times confirmed or used since created
  archived_at    INTEGER NOT NULL DEFAULT 0,
  archive_reason TEXT    NOT NULL DEFAULT '',
  replaced_by    INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS memory_scope ON memory(scope, repo, status);
CREATE INDEX IF NOT EXISTS memory_lane ON memory(lane_id);

-- The repo registry: the repos lanes run on, each under a short name a submit
-- can use instead of a path. path is the top level of the checkout lanes branch
-- from: the user's own, or a clone the kernel made (managed = 1) and removes with
-- the entry. delivery, when set, is the only delivery a dev lane of the repo may
-- use; base is the default base branch. config holds the check, review and judge
-- settings as JSON (devlane.RepoConfig), which used to live in repos.json.
CREATE TABLE IF NOT EXISTS repos (
  name       TEXT    PRIMARY KEY,
  path       TEXT    NOT NULL UNIQUE,
  origin     TEXT    NOT NULL DEFAULT '',
  managed    INTEGER NOT NULL DEFAULT 0,
  delivery   TEXT    NOT NULL DEFAULT '',
  base       TEXT    NOT NULL DEFAULT '',
  config     TEXT    NOT NULL DEFAULT '{}',
  created_at INTEGER NOT NULL
);
