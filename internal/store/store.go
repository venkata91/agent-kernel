// Package store is the kernel's SQLite (WAL) state: the event inbox, timers,
// lanes, runs, effects, decisions, the leader epoch and the audit log.
//
// Times are Unix seconds supplied by the caller, so tests control the clock.
package store

import (
	"database/sql"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"

	_ "modernc.org/sqlite"
)

//go:embed schema.sql
var schema string

var ErrNotFound = errors.New("not found")

// Q is satisfied by both *sql.DB and *sql.Tx.
type Q interface {
	Exec(query string, args ...any) (sql.Result, error)
	Query(query string, args ...any) (*sql.Rows, error)
	QueryRow(query string, args ...any) *sql.Row
}

type Store struct {
	DB *sql.DB
	// RepoFileErr is why Open couldn't move an old repos.json into the
	// registry. The file stays, and the next Open tries again.
	RepoFileErr error
}

// Open opens (creating if needed) the database at path. Every pooled
// connection gets WAL, a busy timeout, and BEGIN IMMEDIATE for transactions,
// so read-then-write transactions take the write lock up front.
func Open(path string) (*Store, error) {
	dsn := "file:" + path + "?_pragma=busy_timeout(10000)&_pragma=journal_mode(WAL)" +
		"&_pragma=synchronous(NORMAL)&_pragma=foreign_keys(ON)&_txlock=immediate"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	s := &Store{DB: db}
	if err := s.Tx(s.applySchema); err != nil {
		db.Close()
		return nil, fmt.Errorf("apply schema: %w", err)
	}
	if err := s.addColumns(); err != nil {
		db.Close()
		return nil, fmt.Errorf("upgrade schema: %w", err)
	}
	if err := s.migrateRepoFile(filepath.Dir(path)); err != nil {
		s.RepoFileErr = fmt.Errorf("repo settings not moved into the registry: %w", err)
	}
	return s, nil
}

// AttentionSeed is set in meta on a database that had events before it had
// the attention table: its open items are not news, so the supervisor
// records them without notifying, then clears it.
const AttentionSeed = "attention_seed"

// NotifyMeta is "<epoch>:1" while the leader of that epoch has a notify
// command and "<epoch>:0" while it has none. A supervisor built before away
// and quiet modes never writes it; see LeaderNotify.
const NotifyMeta = "notify_cmd"

// HarnessesMeta is "<epoch>:<name>,<name>...", the harnesses the leader of
// that epoch can launch, its default first. A supervisor built before lanes
// could pick a harness never writes it; see LeaderHarnesses.
const HarnessesMeta = "harnesses"

// ModelsMeta is the epoch of a supervisor that honors lane and review models.
const ModelsMeta = "lane_models"
const RotationMeta = "review_rotation"

// RotationOverridesMeta is the epoch of a leader that can clear rotation overrides.
const RotationOverridesMeta = "review_rotation_overrides"

// EffortMeta is the epoch of a supervisor that honors reasoning effort.
const EffortMeta = "lane_reasoning_effort"

// LaunchDefaultsMeta records the active leader's environment defaults by epoch.
const LaunchDefaultsMeta = "launch_defaults"

// ReviewOverridesMeta is the epoch of a leader that can clear reviewer overrides.
const ReviewOverridesMeta = "review_overrides"

// BoardMeta is the user's board setting, "on" or "off"; absent is off and
// never set. The captain writes it; the supervisor reads it each tick.
const BoardMeta = "board"

// BoardStatusMeta is "<epoch>:<text>", what the leader of that epoch last
// found keeping the board; see LeaderBoard.
const BoardStatusMeta = "board_status"

// BoardCleanupMeta is set while removing the board's windows is owed after
// the board was switched off: the captain sets it with the setting, and a
// supervisor clears it once the removal succeeds. A new supervisor takes up
// a removal still owed.
const BoardCleanupMeta = "board_cleanup"

// LeaderBoard reads what the current leader last said about the board.
// known is false when there is no leader or it said nothing.
func LeaderBoard(q Q) (status string, known bool, err error) {
	l, err := CurrentLeader(q)
	if errors.Is(err, ErrNotFound) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	v, ok, err := MetaValue(q, BoardStatusMeta)
	if err != nil || !ok {
		return "", false, err
	}
	epoch, text, _ := strings.Cut(v, ":")
	if epoch != strconv.FormatInt(l.Epoch, 10) {
		return "", false, nil
	}
	return text, true, nil
}

func (s *Store) applySchema(tx *sql.Tx) error {
	var events, attention int
	if err := tx.QueryRow(`SELECT COALESCE(SUM(name = 'events'), 0), COALESCE(SUM(name = 'attention'), 0)
		FROM sqlite_master WHERE type = 'table'`).Scan(&events, &attention); err != nil {
		return err
	}
	if _, err := tx.Exec(schema); err != nil {
		return err
	}
	if events == 1 && attention == 0 {
		_, err := tx.Exec(`INSERT OR IGNORE INTO meta (key, value) VALUES (?, '1')`, AttentionSeed)
		return err
	}
	return nil
}

// Meta reports whether key is set in meta.
func Meta(q Q, key string) (bool, error) {
	var n int
	err := q.QueryRow(`SELECT COUNT(*) FROM meta WHERE key = ?`, key).Scan(&n)
	return n > 0, err
}

// MetaValue reads a meta key's value; ok is false when the key is absent.
func MetaValue(q Q, key string) (value string, ok bool, err error) {
	err = q.QueryRow(`SELECT value FROM meta WHERE key = ?`, key).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	return value, err == nil, err
}

func SetMeta(q Q, key, value string) error {
	_, err := q.Exec(`INSERT INTO meta (key, value) VALUES (?, ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value`,
		key, value)
	return err
}

func ClearMeta(q Q, key string) error {
	_, err := q.Exec(`DELETE FROM meta WHERE key = ?`, key)
	return err
}

// added lists columns introduced after a table was first created. CREATE
// TABLE IF NOT EXISTS leaves an older database without them, so Open adds
// any that are missing.
var added = []struct{ table, column, def string }{
	{"lanes", "review_cycle", "TEXT NOT NULL DEFAULT '{}'"},
	{"lanes", "review_delta", "TEXT NOT NULL DEFAULT ''"},
	{"lanes", "model", "TEXT NOT NULL DEFAULT ''"},
	{"lanes", "review_harness", "TEXT NOT NULL DEFAULT ''"},
	{"lanes", "review_model", "TEXT NOT NULL DEFAULT ''"},
	{"lanes", "reasoning_effort", "TEXT NOT NULL DEFAULT ''"},
	{"lanes", "review_reasoning_effort", "TEXT NOT NULL DEFAULT ''"},
	{"lanes", "delivery", "TEXT NOT NULL DEFAULT 'pr'"},
	{"lanes", "report", "TEXT NOT NULL DEFAULT ''"},
	{"leader", "kinds_epoch", "INTEGER NOT NULL DEFAULT 0"},
	{"lanes", "checks", "TEXT NOT NULL DEFAULT ''"},
	{"lanes", "no_checks", "INTEGER NOT NULL DEFAULT 0"},
	{"lanes", "review", "TEXT NOT NULL DEFAULT ''"},
	{"lanes", "summary", "TEXT NOT NULL DEFAULT ''"},
	{"lanes", "verify_step", "TEXT NOT NULL DEFAULT ''"},
	{"lanes", "verify_round", "INTEGER NOT NULL DEFAULT 0"},
	{"lanes", "checked_head", "TEXT NOT NULL DEFAULT ''"},
	{"lanes", "reviewed_head", "TEXT NOT NULL DEFAULT ''"},
	{"lanes", "review_lane", "TEXT NOT NULL DEFAULT ''"},
	{"lanes", "review_of", "TEXT NOT NULL DEFAULT ''"},
	{"lanes", "start_at", "TEXT NOT NULL DEFAULT ''"},
	{"lanes", "verdict", "TEXT NOT NULL DEFAULT ''"},
	{"leader", "verify_epoch", "INTEGER NOT NULL DEFAULT 0"},
	{"lanes", "verify_head", "TEXT NOT NULL DEFAULT ''"},
	{"runs", "memory_ids", "TEXT NOT NULL DEFAULT ''"},
	{"lanes", "origin_url", "TEXT NOT NULL DEFAULT ''"},
	{"lanes", "push_url", "TEXT NOT NULL DEFAULT ''"},
	{"lanes", "handoff_url", "TEXT NOT NULL DEFAULT ''"},
	{"lanes", "harness", "TEXT NOT NULL DEFAULT ''"},
	{"lanes", "severities", "INTEGER NOT NULL DEFAULT 0"},
	{"lanes", "findings", "TEXT NOT NULL DEFAULT ''"},
	{"lanes", "judge_of", "TEXT NOT NULL DEFAULT ''"},
	{"lanes", "judge", "TEXT NOT NULL DEFAULT ''"},
	{"leader", "judge_epoch", "INTEGER NOT NULL DEFAULT 0"},
	{"leader", "act_epoch", "INTEGER NOT NULL DEFAULT 0"},
	{"lanes", "proceed_verdict", "INTEGER NOT NULL DEFAULT 0"},
	{"runs", "judge_looks", "INTEGER NOT NULL DEFAULT 0"},
	{"decisions", "held_until", "INTEGER NOT NULL DEFAULT 0"},
	{"decisions", "verdict_id", "INTEGER NOT NULL DEFAULT 0"},
	{"decisions", "draft", "TEXT NOT NULL DEFAULT ''"},
	{"decisions", "refusal", "TEXT NOT NULL DEFAULT ''"},
	{"verdicts", "run_id", "INTEGER NOT NULL DEFAULT 0"},
	{"verdicts", "answer", "INTEGER NOT NULL DEFAULT 0"},
	{"lanes", "pr", "INTEGER NOT NULL DEFAULT 0"},
	{"lanes", "follow", "TEXT NOT NULL DEFAULT ''"},
	{"lanes", "follow_rounds", "INTEGER NOT NULL DEFAULT 0"},
	{"lanes", "follow_round", "TEXT NOT NULL DEFAULT ''"},
	{"lanes", "follow_seen", "TEXT NOT NULL DEFAULT ''"},
	{"lanes", "follow_brief", "TEXT NOT NULL DEFAULT ''"},
	{"lanes", "follow_end", "TEXT NOT NULL DEFAULT ''"},
	{"lanes", "follow_total", "INTEGER NOT NULL DEFAULT 0"},
	{"leader", "follow_epoch", "INTEGER NOT NULL DEFAULT 0"},
	{"leader", "account_epoch", "INTEGER NOT NULL DEFAULT 0"},
	{"repos", "account", "TEXT NOT NULL DEFAULT ''"},
	{"lanes", "skills", "TEXT NOT NULL DEFAULT ''"},
	{"lanes", "skills_repo", "TEXT NOT NULL DEFAULT ''"},
	{"leader", "skills_epoch", "INTEGER NOT NULL DEFAULT 0"},
	{"lanes", "first_check", "TEXT NOT NULL DEFAULT ''"},
}

func (s *Store) addColumns() error {
	return s.Tx(func(tx *sql.Tx) error { // IMMEDIATE, so two opens cannot both add one
		for _, c := range added {
			var n int
			if err := tx.QueryRow(`SELECT COUNT(*) FROM pragma_table_info(?) WHERE name = ?`, c.table, c.column).
				Scan(&n); err != nil {
				return err
			}
			if n == 0 {
				if _, err := tx.Exec(fmt.Sprintf(`ALTER TABLE %s ADD COLUMN %s %s`, c.table, c.column, c.def)); err != nil {
					return err
				}
			}
		}
		// After the columns, so an older database has them. The scorecard
		// reads a lane's reviews and questions by these.
		if _, err := tx.Exec(`CREATE INDEX IF NOT EXISTS lanes_review ON lanes(review_of, pack);
			CREATE INDEX IF NOT EXISTS decisions_lane ON decisions(lane_id)`); err != nil {
			return err
		}
		if _, err := tx.Exec(kindsGuard); err != nil {
			return err
		}
		// leader_verify, leader_act and leader_follow are dropped first, so a database made before
		// their guard last changed gets this one.
		if _, err := tx.Exec(`DROP TRIGGER IF EXISTS leader_verify`); err != nil {
			return err
		}
		if _, err := tx.Exec(verifyGuard); err != nil {
			return err
		}
		if _, err := tx.Exec(judgeGuard); err != nil {
			return err
		}
		if _, err := tx.Exec(`DROP TRIGGER IF EXISTS leader_act`); err != nil {
			return err
		}
		if _, err := tx.Exec(actGuard); err != nil {
			return err
		}
		if _, err := tx.Exec(`DROP TRIGGER IF EXISTS leader_follow`); err != nil {
			return err
		}
		if _, err := tx.Exec(followGuard); err != nil {
			return err
		}
		// An account kept in the settings JSON, before it had its column,
		// moves to the column, where an older ak's rewrite of the JSON can't
		// drop it.
		if _, err := tx.Exec(`UPDATE repos SET
			account = CASE WHEN account = '' THEN COALESCE(json_extract(config, '$.account'), '') ELSE account END,
			config = json_remove(config, '$.account')
			WHERE json_valid(config) AND json_type(config, '$.account') IS NOT NULL`); err != nil {
			return err
		}
		if _, err := tx.Exec(`DROP TRIGGER IF EXISTS leader_account`); err != nil {
			return err
		}
		if _, err := tx.Exec(accountGuard); err != nil {
			return err
		}
		if _, err := tx.Exec(`DROP TRIGGER IF EXISTS leader_skills`); err != nil {
			return err
		}
		_, err := tx.Exec(skillsGuard)
		return err
	})
}

// kindsGuard stops an ak that predates kinds_epoch from becoming leader while
// a lane that can still run, or a queued submit, needs a kind or delivery mode: it would run them as
// dev lanes and open PRs. Its BumpEpoch upsert leaves kinds_epoch behind the
// epoch, and SQLite runs BEFORE INSERT triggers for an upsert that updates.
// It lives in the database because only that constrains an older binary.
const kindsGuard = `CREATE TRIGGER IF NOT EXISTS leader_kinds BEFORE INSERT ON leader
	WHEN NEW.kinds_epoch != NEW.epoch AND (
		EXISTS (SELECT 1 FROM lanes WHERE state NOT IN ('done', 'closed') AND (pack != 'dev' OR delivery != 'pr'))
		OR EXISTS (SELECT 1 FROM events WHERE type = 'captain.submit' AND status IN ('pending', 'claimed')
			AND (COALESCE(json_extract(payload, '$.kind'), '') NOT IN ('', 'dev')
				OR COALESCE(json_extract(payload, '$.delivery'), '') NOT IN ('', 'pr'))))
	BEGIN SELECT RAISE(ABORT, 'this ak is older than the lanes in ak.db: some are report lanes or deliver by push or local, '
		|| 'and it may run them as dev lanes that open a PR; supervise with a newer ak'); END`

// verifyGuard is kindsGuard for verification: an ak older than verify_epoch
// would deliver a lane waiting on checks or a review, or one that asked for
// them, without them, run a review lane as a dev lane that opens a PR, or open
// a PR for a no-mistakes lane.
const verifyGuard = `CREATE TRIGGER IF NOT EXISTS leader_verify BEFORE INSERT ON leader
	WHEN NEW.verify_epoch != NEW.epoch AND (
		EXISTS (SELECT 1 FROM lanes WHERE state NOT IN ('done', 'closed')
			AND (pack = 'review' OR verify_step != '' OR delivery = 'no-mistakes' OR checks != '' OR review = 'on'))
		OR EXISTS (SELECT 1 FROM events WHERE status IN ('pending', 'claimed') AND (type IN ('kernel.checked', 'kernel.reviewed',
			'captain.set_checks') OR (type = 'captain.submit' AND (json_extract(payload, '$.checks') IS NOT NULL
				OR json_extract(payload, '$.no_checks') IS NOT NULL OR json_extract(payload, '$.review') IS NOT NULL
				OR json_extract(payload, '$.delivery') = 'no-mistakes')))))
	BEGIN SELECT RAISE(ABORT, 'this ak is older than the lanes in ak.db: some wait on checks or a review, or deliver '
		|| 'through no-mistakes, and it would skip them or open a PR; supervise with a newer ak'); END`

// judgeGuard is kindsGuard for judge lanes: an ak older than judge_epoch would
// run a judge lane as a dev lane, with its built-in tools and no model set,
// or drop a judge lane's end. A review lane that gives severities waits on it
// too, since an older ak would send every finding back as blocking.
const judgeGuard = `CREATE TRIGGER IF NOT EXISTS leader_judge BEFORE INSERT ON leader
	WHEN NEW.judge_epoch != NEW.epoch AND (
		EXISTS (SELECT 1 FROM lanes WHERE state NOT IN ('done', 'closed') AND (pack = 'judge' OR severities != 0))
		OR EXISTS (SELECT 1 FROM events WHERE status IN ('pending', 'claimed')
			AND type IN ('kernel.decide', 'kernel.judged', 'timer.judge_deadline')))
	BEGIN SELECT RAISE(ABORT, 'this ak is older than the lanes in ak.db: some are judge lanes or reviews with '
		|| 'severities, and it would run them without their limits; supervise with a newer ak'); END`

// actGuard is kindsGuard for applied verdicts: an ak older than act_epoch
// runs today's path when it raises a decision and only shows the verdict, so
// it would leave a lane waiting on a decision it holds (a review held for the
// judge, an idle check the ladder skipped) stuck. That holds while a judge
// lane lives or its deadline is armed, after the decide event is done. An ak
// older than judge_epoch is judgeGuard's.
const actGuard = `CREATE TRIGGER IF NOT EXISTS leader_act BEFORE INSERT ON leader
	WHEN NEW.act_epoch != NEW.epoch AND NEW.judge_epoch = NEW.epoch AND (
		EXISTS (SELECT 1 FROM lanes WHERE state NOT IN ('done', 'closed', 'failed', 'cancelled')
			AND (verify_step = 'judge' OR pack = 'judge'))
		OR EXISTS (SELECT 1 FROM timers WHERE type = 'judge_deadline' AND fired_at = 0 AND cancelled_at = 0)
		OR EXISTS (SELECT 1 FROM events WHERE status IN ('pending', 'claimed')
			AND type IN ('kernel.decide', 'kernel.judged', 'timer.judge_deadline')))
	BEGIN SELECT RAISE(ABORT, 'this ak is older than the lanes in ak.db: some wait on a judge''s verdict, '
		|| 'and it would leave them waiting; supervise with a newer ak'); END`

// followGuard is kindsGuard for following a PR: an ak older than
// follow_epoch would leave a following lane, or one parked on its PR, as it
// is, deliver a follow-up round or a retry of a lane with a PR as a fresh
// lane that opens a new PR, and end a lane submitted with follow on in done.
// Closed lanes don't count, whatever follow metadata they kept.
const followGuard = `CREATE TRIGGER IF NOT EXISTS leader_follow BEFORE INSERT ON leader
	WHEN NEW.follow_epoch != NEW.epoch AND (
		EXISTS (SELECT 1 FROM lanes WHERE state != 'closed' AND (state = 'following'
			OR (state = 'parked' AND parked_reason = 'follow') OR follow_round != ''
			OR (state != 'done' AND delivery = 'pr' AND (follow = 'on' OR pr_url != ''))))
		OR EXISTS (SELECT 1 FROM events WHERE status IN ('pending', 'claimed')
			AND ((type = 'captain.follow' AND COALESCE(json_extract(payload, '$.follow'), '') != 'off')
				OR (type = 'captain.submit' AND json_extract(payload, '$.follow') = 'on'))))
	BEGIN SELECT RAISE(ABORT, 'this ak is older than the lanes in ak.db: some follow their PR, '
		|| 'and it would leave them be or open a new PR for a fix round; supervise with a newer ak'); END`

// accountGuard is kindsGuard for a repo's account: an ak older than
// account_epoch would push, open and follow the PR of a lane of a repo with
// an account as gh's active account. Only lanes and submits of such a repo
// count; closed lanes don't. A dead submit does, since redriving it queues
// it again.
const accountGuard = `CREATE TRIGGER IF NOT EXISTS leader_account BEFORE INSERT ON leader
	WHEN NEW.account_epoch != NEW.epoch AND EXISTS (SELECT 1 FROM repos r WHERE r.account != ''
		AND (EXISTS (SELECT 1 FROM lanes WHERE state != 'closed' AND repo = r.path)
			OR EXISTS (SELECT 1 FROM events WHERE status IN ('pending', 'claimed', 'dead')
				AND type = 'captain.submit' AND json_extract(payload, '$.repo') = r.path)))
	BEGIN SELECT RAISE(ABORT, 'this ak is older than the lanes in ak.db: some are of a repo with a github account, '
		|| 'and it would push and open their PR as gh''s active account; supervise with a newer ak'); END`

// skillsGuard is kindsGuard for the skills pack: an ak older than
// skills_epoch would launch workers without the pinned pack, and in the
// user's own harness home. A pin counts, since every new lane would get it,
// and so does an open lane with a skills version.
const skillsGuard = `CREATE TRIGGER IF NOT EXISTS leader_skills BEFORE INSERT ON leader
	WHEN NEW.skills_epoch != NEW.epoch AND (EXISTS (SELECT 1 FROM meta WHERE key = 'skills_pin')
		OR EXISTS (SELECT 1 FROM lanes WHERE state != 'closed' AND skills != ''))
	BEGIN SELECT RAISE(ABORT, 'this ak is older than the lanes in ak.db: a skills pack is pinned, '
		|| 'and it would launch workers without it; supervise with a newer ak'); END`

func (s *Store) Close() error { return s.DB.Close() }

// Tx runs fn in one IMMEDIATE transaction.
func (s *Store) Tx(fn func(tx *sql.Tx) error) error {
	tx, err := s.DB.Begin()
	if err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		tx.Rollback()
		return err
	}
	return tx.Commit()
}

func toJSON(v any) string {
	switch t := v.(type) {
	case nil:
		return "{}"
	case string:
		return t
	case json.RawMessage:
		return string(t)
	}
	b, err := json.Marshal(v)
	if err != nil {
		panic(err) // only kernel-defined payload types reach here
	}
	return string(b)
}

// ---- events ----

type Event struct {
	ID          int64
	Source      string
	Type        string
	LaneID      string
	RunID       int64
	Token       string
	DedupKey    string
	Payload     json.RawMessage
	Status      string
	Attempts    int
	AvailableAt int64
	ClaimedBy   string
	Result      string
	LastError   string
	CreatedAt   int64
	DoneAt      int64
}

const eventCols = `id, source, type, lane_id, run_id, token, dedup_key, payload, status, attempts,
	available_at, claimed_by, result, last_error, created_at, done_at`

func scanEvent(sc interface{ Scan(...any) error }) (*Event, error) {
	var e Event
	var payload string
	err := sc.Scan(&e.ID, &e.Source, &e.Type, &e.LaneID, &e.RunID, &e.Token, &e.DedupKey, &payload,
		&e.Status, &e.Attempts, &e.AvailableAt, &e.ClaimedBy, &e.Result, &e.LastError, &e.CreatedAt, &e.DoneAt)
	if err != nil {
		return nil, err
	}
	e.Payload = json.RawMessage(payload)
	return &e, nil
}

type NewEvent struct {
	Source   string
	Type     string
	LaneID   string
	RunID    int64
	Token    string
	DedupKey string
	Payload  any
}

// InsertEvent adds an event unless one with the same dedup key exists. It
// returns the id of the stored event and whether this call inserted it.
func InsertEvent(q Q, now int64, e NewEvent) (int64, bool, error) {
	if e.DedupKey == "" {
		return 0, false, errors.New("event needs a dedup key")
	}
	res, err := q.Exec(`INSERT INTO events (source, type, lane_id, run_id, token, dedup_key, payload, available_at, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?) ON CONFLICT(dedup_key) DO NOTHING`,
		e.Source, e.Type, e.LaneID, e.RunID, e.Token, e.DedupKey, toJSON(e.Payload), now, now)
	if err != nil {
		return 0, false, err
	}
	if n, _ := res.RowsAffected(); n == 1 {
		id, err := res.LastInsertId()
		return id, true, err
	}
	var id int64
	err = q.QueryRow(`SELECT id FROM events WHERE dedup_key = ?`, e.DedupKey).Scan(&id)
	return id, false, err
}

// Claim takes the oldest event that is pending and available, or whose claim
// has expired, and marks it claimed by owner until now+visibility. It returns
// nil when nothing is ready.
func Claim(q Q, owner string, now, visibility int64) (*Event, error) {
	row := q.QueryRow(`UPDATE events SET status = 'claimed', claimed_by = ?, claim_expires_at = ?, attempts = attempts + 1
		WHERE id = (SELECT id FROM events
			WHERE (status = 'pending' AND available_at <= ?) OR (status = 'claimed' AND claim_expires_at <= ?)
			ORDER BY id LIMIT 1)
		RETURNING `+eventCols, owner, now+visibility, now, now)
	e, err := scanEvent(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return e, err
}

// ClaimOwners lists who holds claimed events.
func ClaimOwners(q Q) ([]string, error) {
	rows, err := q.Query(`SELECT DISTINCT claimed_by FROM events WHERE status = 'claimed'`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var o string
		if err := rows.Scan(&o); err != nil {
			return nil, err
		}
		out = append(out, o)
	}
	return out, rows.Err()
}

// ReleaseClaims puts events claimed by from back in the queue at once,
// keeping their attempts. A new leader calls it for a dead supervisor before
// reconcile, so an event it was handling runs again, in id order, ahead of
// anything reconcile adds about the same run. An event that has used up its
// attempts goes dead instead: one that kills its handler would otherwise be
// the first thing every restart runs.
func ReleaseClaims(q Q, from string, now int64, maxAttempts int) (released int64, dead []Event, err error) {
	rows, err := q.Query(`UPDATE events SET status = 'dead', done_at = ?,
		last_error = 'the supervisor stopped while handling it, ' || attempts || ' time(s)'
		WHERE status = 'claimed' AND claimed_by = ? AND attempts >= ? RETURNING `+eventCols, now, from, maxAttempts)
	if err != nil {
		return 0, nil, err
	}
	for rows.Next() {
		e, err := scanEvent(rows)
		if err != nil {
			rows.Close()
			return 0, nil, err
		}
		dead = append(dead, *e)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, nil, err
	}
	res, err := q.Exec(`UPDATE events SET status = 'pending', claimed_by = '', claim_expires_at = 0
		WHERE status = 'claimed' AND claimed_by = ?`, from)
	if err != nil {
		return 0, nil, err
	}
	released, _ = res.RowsAffected()
	return released, dead, nil
}

var ErrClaimLost = errors.New("event claim lost")

// Ack marks a claimed event done with a result. Call it in the same
// transaction as the state change the event caused. It fails with
// ErrClaimLost if the claim expired and someone else took the event.
func Ack(q Q, id int64, owner string, now int64, result string) error {
	res, err := q.Exec(`UPDATE events SET status = 'done', result = ?, done_at = ?, last_error = ''
		WHERE id = ? AND status = 'claimed' AND claimed_by = ?`, result, now, id, owner)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return ErrClaimLost
	}
	return nil
}

// Fail releases a claimed event after a handler error. It retries after
// 2^attempts seconds (capped at 5 minutes) and goes dead once attempts
// reaches maxAttempts.
func Fail(q Q, id int64, owner string, now int64, msg string, maxAttempts int) (dead bool, err error) {
	var attempts int
	if err := q.QueryRow(`SELECT attempts FROM events WHERE id = ? AND status = 'claimed' AND claimed_by = ?`,
		id, owner).Scan(&attempts); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, ErrClaimLost
		}
		return false, err
	}
	if attempts >= maxAttempts {
		_, err = q.Exec(`UPDATE events SET status = 'dead', last_error = ?, done_at = ? WHERE id = ?`, msg, now, id)
		return true, err
	}
	backoff := int64(1) << min(attempts, 8)
	backoff = min(backoff, 300)
	_, err = q.Exec(`UPDATE events SET status = 'pending', claimed_by = '', claim_expires_at = 0,
		available_at = ?, last_error = ? WHERE id = ?`, now+backoff, msg, id)
	return false, err
}

// Redrive puts a dead event back in the queue with a fresh attempt budget.
func Redrive(q Q, id, now int64) error {
	res, err := q.Exec(`UPDATE events SET status = 'pending', attempts = 0, available_at = ?, claimed_by = '',
		claim_expires_at = 0, done_at = 0 WHERE id = ? AND status = 'dead'`, now, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return fmt.Errorf("event %d is not dead", id)
	}
	return nil
}

func GetEvent(q Q, id int64) (*Event, error) {
	e, err := scanEvent(q.QueryRow(`SELECT `+eventCols+` FROM events WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return e, err
}

// ListEvents returns the newest events first, optionally filtered by status
// and lane.
func ListEvents(q Q, status, laneID string, limit int) ([]Event, error) {
	rows, err := q.Query(`SELECT `+eventCols+` FROM events
		WHERE (? = '' OR status = ?) AND (? = '' OR lane_id = ?) ORDER BY id DESC LIMIT ?`,
		status, status, laneID, laneID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Event
	for rows.Next() {
		e, err := scanEvent(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *e)
	}
	return out, rows.Err()
}

// ---- timers ----

type NewTimer struct {
	FireAt   int64
	Type     string
	LaneID   string
	RunID    int64
	Payload  any
	DedupKey string
}

// ArmTimer schedules a timer. Arming the same dedup key again is a no-op.
func ArmTimer(q Q, now int64, t NewTimer) error {
	_, err := q.Exec(`INSERT INTO timers (fire_at, type, lane_id, run_id, payload, dedup_key, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?) ON CONFLICT(dedup_key) DO NOTHING`,
		t.FireAt, t.Type, t.LaneID, t.RunID, toJSON(t.Payload), t.DedupKey, now)
	return err
}

// FireDueTimers turns every due timer into a "timer.<type>" event and stamps
// it fired, all in one transaction, so a timer fires at most once.
func (s *Store) FireDueTimers(now int64) (int, error) {
	n := 0
	err := s.Tx(func(tx *sql.Tx) error {
		rows, err := tx.Query(`SELECT id, type, lane_id, run_id, payload FROM timers
			WHERE fired_at = 0 AND cancelled_at = 0 AND fire_at <= ? ORDER BY fire_at, id`, now)
		if err != nil {
			return err
		}
		type due struct {
			id            int64
			typ, lane, pl string
			run           int64
		}
		var list []due
		for rows.Next() {
			var d due
			if err := rows.Scan(&d.id, &d.typ, &d.lane, &d.run, &d.pl); err != nil {
				rows.Close()
				return err
			}
			list = append(list, d)
		}
		rows.Close()
		for _, d := range list {
			if _, _, err := InsertEvent(tx, now, NewEvent{Source: "timer", Type: "timer." + d.typ, LaneID: d.lane,
				RunID: d.run, DedupKey: fmt.Sprintf("timer:%d", d.id), Payload: json.RawMessage(d.pl)}); err != nil {
				return err
			}
			if _, err := tx.Exec(`UPDATE timers SET fired_at = ? WHERE id = ?`, now, d.id); err != nil {
				return err
			}
			n++
		}
		return nil
	})
	return n, err
}

// CancelTimers cancels unfired timers for a run.
func CancelTimers(q Q, now, runID int64) error {
	_, err := q.Exec(`UPDATE timers SET cancelled_at = ? WHERE run_id = ? AND fired_at = 0 AND cancelled_at = 0`, now, runID)
	return err
}

// TimerKey returns the dedup key of the timer that fired the event with
// eventKey; see FireDueTimers.
func TimerKey(q Q, eventKey string) (string, error) {
	id, ok := strings.CutPrefix(eventKey, "timer:")
	if !ok {
		return "", fmt.Errorf("event %q did not come from a timer", eventKey)
	}
	var key string
	err := q.QueryRow(`SELECT dedup_key FROM timers WHERE id = ?`, id).Scan(&key)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	return key, err
}

type Timer struct {
	ID          int64
	FireAt      int64
	Type        string
	LaneID      string
	RunID       int64
	FiredAt     int64
	CancelledAt int64
}

func PendingTimers(q Q, laneID string) ([]Timer, error) {
	rows, err := q.Query(`SELECT id, fire_at, type, lane_id, run_id, fired_at, cancelled_at FROM timers
		WHERE fired_at = 0 AND cancelled_at = 0 AND (? = '' OR lane_id = ?) ORDER BY fire_at`, laneID, laneID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Timer
	for rows.Next() {
		var t Timer
		if err := rows.Scan(&t.ID, &t.FireAt, &t.Type, &t.LaneID, &t.RunID, &t.FiredAt, &t.CancelledAt); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}
