package store

import (
	"database/sql"
	"errors"
	"strings"
)

// ForgePR is the forge poller's record of one lane's PR.
type ForgePR struct {
	LaneID    string
	PRURL     string
	Status    string // devlane.PRStatus as JSON, "" before the first good read
	ReadAt    int64
	PolledAt  int64
	NextAt    int64
	Failures  int
	LastError string
	Finished  bool
}

const forgeCols = `lane_id, pr_url, status, read_at, polled_at, next_at, failures, last_error, finished`

func scanForgePR(sc interface{ Scan(...any) error }) (*ForgePR, error) {
	var f ForgePR
	err := sc.Scan(&f.LaneID, &f.PRURL, &f.Status, &f.ReadAt, &f.PolledAt, &f.NextAt, &f.Failures, &f.LastError,
		&f.Finished)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return &f, err
}

func GetForgePR(q Q, laneID string) (*ForgePR, error) {
	return scanForgePR(q.QueryRow(`SELECT `+forgeCols+` FROM forge_prs WHERE lane_id = ?`, laneID))
}

func SaveForgePR(q Q, f *ForgePR) error {
	_, err := q.Exec(`INSERT INTO forge_prs (`+forgeCols+`)
		VALUES (?,`+stalePRURLSQL("?")+`,?,?,?,?,?,?,?)
		ON CONFLICT (lane_id) DO UPDATE SET pr_url = excluded.pr_url, status = excluded.status,
		read_at = excluded.read_at, polled_at = excluded.polled_at, next_at = excluded.next_at,
		failures = excluded.failures, last_error = excluded.last_error, finished = excluded.finished`,
		f.LaneID, f.LaneID, f.PRURL, f.PRURL, f.Status, f.ReadAt, f.PolledAt, f.NextAt, f.Failures, f.LastError, f.Finished)
	if err != nil {
		return err
	}
	f.PRURL, err = CanonicalLanePRURL(q, f.LaneID, f.PRURL)
	return err
}

// OpenForgePRs is every record whose PR the poller still watches, by lane.
func OpenForgePRs(q Q) (map[string]*ForgePR, error) {
	rows, err := q.Query(`SELECT ` + forgeCols + ` FROM forge_prs WHERE finished = 0`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]*ForgePR{}
	for rows.Next() {
		f, err := scanForgePR(rows)
		if err != nil {
			return nil, err
		}
		out[f.LaneID] = f
	}
	return out, rows.Err()
}

// ForgeDue lists the lanes whose PR is due a poll at now: delivered to a PR,
// done, closed or failed, or followed (following, or parked for its PR), and
// not yet seen merged or closed. A lane whose recorded PR changed since its
// last read is due at once.
func ForgeDue(q Q, now int64) ([]Lane, error) {
	rows, err := q.Query(`SELECT `+prefixed("l.", laneCols)+` FROM lanes l LEFT JOIN forge_prs f ON f.lane_id = l.id
		WHERE l.pr_url != '' AND (l.state IN ('done', 'closed', 'failed', 'following')
			OR (l.state = 'parked' AND (l.parked_reason = 'follow'
				OR (l.parked_reason = 'decision' AND l.follow_round != '' AND l.follow != 'off'))))
		AND (f.lane_id IS NULL OR f.pr_url != l.pr_url OR (f.finished = 0 AND f.next_at <= ?))
		ORDER BY COALESCE(f.next_at, 0), l.created_at, l.id`, now)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Lane
	for rows.Next() {
		l, err := scanLane(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *l)
	}
	return out, rows.Err()
}

// ForgeVerdicts lists the forge poller's verdicts on lanes whose PR it still
// watches, oldest first.
func ForgeVerdicts(q Q) ([]Verdict, error) {
	return queryVerdicts(q, `WHERE lane_id IN (SELECT lane_id FROM forge_prs WHERE finished = 0)
		AND action IN ('escalate', 'recommend_merge')
		AND (class IN ('ci_red', 'ci_green', 'merge_conflict') OR (class = 'review_done' AND subject_occurrence LIKE 'forge:%'))
		ORDER BY id`)
}

// prefixed puts p before each column in cols.
func prefixed(p, cols string) string {
	parts := strings.Split(cols, ",")
	for i, c := range parts {
		parts[i] = p + strings.TrimSpace(c)
	}
	return strings.Join(parts, ", ")
}

// ReopenForgePR makes lane laneID's PR due a read at once, even one the
// poller saw merged or closed, for a lane the captain starts following.
func ReopenForgePR(q Q, laneID string) error {
	_, err := q.Exec(`UPDATE forge_prs SET finished = 0, next_at = 0 WHERE lane_id = ?`, laneID)
	return err
}
