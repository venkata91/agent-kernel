package supervisor

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/venkata91/agent-kernel/internal/adapter"
	"github.com/venkata91/agent-kernel/internal/devlane"
	"github.com/venkata91/agent-kernel/internal/lane"
	"github.com/venkata91/agent-kernel/internal/memory"
	"github.com/venkata91/agent-kernel/internal/proc"
	"github.com/venkata91/agent-kernel/internal/store"
)

// Captain commands. The CLI inserts them as events and the supervisor applies
// them, so the captain never writes lane state directly.
const (
	CmdSubmit  = "submit"
	CmdAnswer  = "answer"
	CmdPause   = "pause"
	CmdResume  = "resume"
	CmdCancel  = "cancel"
	CmdRetry   = "retry"
	CmdCleanup = "cleanup"
	CmdDiscard = "discard"
	CmdRedrive = "redrive"
	CmdSteer   = "steer"
	// CmdSetChecks changes a lane's check settings.
	CmdSetChecks = "set_checks"
	// CmdFollow turns following a lane's PR on or off (Command.Follow).
	CmdFollow = "follow"
)

type Command struct {
	Title string `json:"title,omitempty"`
	Task  string `json:"task,omitempty"`
	Repo  string `json:"repo,omitempty"`
	Base  string `json:"base,omitempty"`
	// Kind is dev or report; empty means dev.
	Kind string `json:"kind,omitempty"`
	// Delivery is pr, push, local or no-mistakes; empty means pr. A report
	// lane takes none.
	Delivery string `json:"delivery,omitempty"`
	Answer   string `json:"answer,omitempty"`
	Text     string `json:"text,omitempty"` // a steer message
	Event    int64  `json:"event,omitempty"`
	// Checks are the lane's own check commands, over the repo's settings and
	// detection; NoChecks runs none. Auto (set_checks only) drops the lane's
	// own setting. Review is on or off, or (set_checks only) repo for the
	// repo's setting.
	Checks   []string `json:"checks,omitempty"`
	NoChecks bool     `json:"no_checks,omitempty"`
	Auto     bool     `json:"auto,omitempty"`
	Review   string   `json:"review,omitempty"`
	// Harness names the adapter that runs the lane, such as agy; empty means
	// the supervisor's default.
	Harness               string              `json:"harness,omitempty"`
	Model                 string              `json:"model,omitempty"`
	ReviewHarness         string              `json:"review_harness,omitempty"`
	ReviewModel           string              `json:"review_model,omitempty"`
	ReasoningEffort       string              `json:"reasoning_effort,omitempty"`
	ReviewReasoningEffort string              `json:"review_reasoning_effort,omitempty"`
	ReviewModels          []store.ReviewModel `json:"review_models,omitempty"`
	ReviewRounds          int                 `json:"review_rounds,omitempty"`
	// Set flags distinguish clearing a set_checks override from omission.
	ReviewHarnessSet         bool `json:"review_harness_set,omitempty"`
	ReviewModelSet           bool `json:"review_model_set,omitempty"`
	ReviewReasoningEffortSet bool `json:"review_reasoning_effort_set,omitempty"`
	ReviewModelsSet          bool `json:"review_models_set,omitempty"`
	ReviewRoundsSet          bool `json:"review_rounds_set,omitempty"`
	// PR is the number of a PR on the repo's origin for a report lane to
	// review; see store.Lane.PR.
	PR int `json:"pr,omitempty"`
	// Follow is on or off: whether the kernel follows the lane's PR once it
	// delivers it, or (follow) from now on. Empty takes the repo's setting.
	Follow string `json:"follow,omitempty"`
}

// Review settings; see Command.Review.
const (
	ReviewOn   = "on"
	ReviewOff  = "off"
	ReviewRepo = "repo"
)

// VerifyOptions checks and tidies c's check settings. set is true for
// set_checks, which must change something.
func VerifyOptions(c *Command, set bool) error {
	if set && c.ReviewModels != nil {
		c.ReviewModelsSet = true
	}
	if err := ValidateReviewOptions(c.ReviewModels, c.ReviewRounds); err != nil {
		return err
	}
	var cmds []string
	for _, x := range c.Checks {
		if x = strings.TrimSpace(x); x != "" {
			cmds = append(cmds, x)
		}
	}
	c.Checks = cmds
	n := 0
	for _, b := range []bool{len(cmds) > 0, c.NoChecks, c.Auto} {
		if b {
			n++
		}
	}
	switch {
	case n > 1:
		return errors.New("give only one of: check commands, no checks, or auto")
	case c.Auto && !set:
		return errors.New("auto only changes an existing lane's checks")
	case c.Review == ReviewRepo && !set:
		return errors.New("review repo only changes an existing lane's review; leave it out to use the repo's setting")
	case c.Review != "" && c.Review != ReviewOn && c.Review != ReviewOff && c.Review != ReviewRepo:
		return fmt.Errorf("review is on, off or repo, not %q", c.Review)
	case set && n == 0 && c.Review == "" && !hasReviewer(*c) && c.ReviewRounds == 0 && !c.ReviewRoundsSet:
		return errors.New("nothing to change: give check commands, no checks, auto, or a review setting")
	}
	return nil
}

func hasVerify(c Command) bool {
	return len(c.Checks) > 0 || c.NoChecks || c.Review != "" || hasReviewer(c) || c.ReviewRounds > 0 || c.ReviewRoundsSet
}

func hasReviewer(c Command) bool {
	return c.ReviewHarness != "" || c.ReviewModel != "" || c.ReviewReasoningEffort != "" ||
		c.ReviewHarnessSet || c.ReviewModelSet || c.ReviewReasoningEffortSet || c.ReviewModelsSet || len(c.ReviewModels) > 0
}

// oldLeader refuses c when the live supervisor is too old to honour it.
func oldLeader(s *store.Store, c Command) error {
	l, err := store.CurrentLeader(s.DB)
	if err != nil || !proc.Alive(l.PID, l.PIDStart) {
		return nil
	}
	if c.ReviewModelsSet && len(c.ReviewModels) == 0 || c.ReviewRoundsSet && c.ReviewRounds == 0 {
		v, _, err := store.MetaValue(s.DB, store.RotationOverridesMeta)
		if err != nil {
			return err
		}
		if v != fmt.Sprint(l.Epoch) {
			return fmt.Errorf("the running supervisor can't clear review rotation overrides; ask the user before restarting it with this ak, then try again")
		}
	}
	if c.ReviewHarnessSet && c.ReviewHarness == "" || c.ReviewModelSet && c.ReviewModel == "" ||
		c.ReviewReasoningEffortSet && c.ReviewReasoningEffort == "" {
		v, _, err := store.MetaValue(s.DB, store.ReviewOverridesMeta)
		if err != nil {
			return err
		}
		if v != fmt.Sprint(l.Epoch) {
			return fmt.Errorf("the running supervisor (pid %d) was started by an older ak, which can't clear reviewer "+
				"overrides, ask the user before restarting it with this ak, then try again", l.PID)
		}
	}
	rotation := len(c.ReviewModels) > 0 || c.ReviewRounds > 0
	if c.Kind == lane.KindDev && c.Repo != "" {
		d, err := submissionDefaults(s.DB)
		if err != nil {
			return err
		}
		root, err := devlane.RepoRoot(c.Repo)
		if err != nil {
			root = c.Repo // the submit event reports an invalid checkout
		}
		rc, err := devlane.LoadRepoConfig(s.DB, root)
		if err != nil {
			return err
		}
		rotation = rotation || len(rc.ReviewModels) > 0 || rc.ReviewRounds > 0 ||
			d.Env["AK_REVIEW_MODELS"] != "" || d.Env["AK_REVIEW_ROUNDS"] != ""
	}
	if rotation {
		v, _, err := store.MetaValue(s.DB, store.RotationMeta)
		if err != nil {
			return err
		}
		if v != fmt.Sprint(l.Epoch) {
			return fmt.Errorf("the running supervisor ignores review rotation; ask the user before restarting it with this ak, then try again")
		}
	}
	if c.Repo != "" {
		d, err := submissionDefaults(s.DB)
		if err != nil {
			return err
		}
		rc, err := devlane.LoadRepoConfig(s.DB, c.Repo)
		if err != nil {
			return err
		}
		d.resolveLaunch(&c, rc)
		c.ReviewHarness = firstOf(c.ReviewHarness, firstOf(rc.ReviewHarness, d.Env["AK_REVIEW_HARNESS"]))
		rh, rm := d.resolveReview(c.ReviewHarness, c.ReviewModel, rc, c.Harness)
		c.ReviewModel = rm
		c.ReviewReasoningEffort = d.resolveReviewEffort(c.ReviewReasoningEffort, rc, rh)
	}
	if c.ReasoningEffort != "" || c.ReviewReasoningEffort != "" {
		v, _, err := store.MetaValue(s.DB, store.EffortMeta)
		if err != nil {
			return err
		}
		if v != fmt.Sprint(l.Epoch) {
			return fmt.Errorf("the running supervisor (pid %d) was started by an older ak, which ignores reasoning effort, "+
				"ask the user before restarting it with this ak, then try again", l.PID)
		}
	}
	if c.Model != "" || c.ReviewHarness != "" || c.ReviewModel != "" {
		v, _, err := store.MetaValue(s.DB, store.ModelsMeta)
		if err != nil {
			return err
		}
		if v != fmt.Sprint(l.Epoch) {
			return fmt.Errorf("the running supervisor (pid %d) was started by an older ak, which ignores lane models and "+
				"review harness settings, ask the user before restarting it with this ak, then try again", l.PID)
		}
	}
	switch {
	case !l.Kinds && (c.Kind != lane.KindDev || c.Delivery != devlane.DeliverPR):
		return fmt.Errorf("the running supervisor (pid %d) was started by an older ak, which may run this "+
			"as a dev lane and open a PR; ask the user before restarting it with this ak, then try again", l.PID)
	case !l.Verify && (hasVerify(c) || c.Delivery == devlane.DeliverNoMistakes):
		return fmt.Errorf("the running supervisor (pid %d) was started by an older ak, which ignores check and review settings "+
			"and has no no-mistakes delivery; ask the user before restarting it with this ak, then try again", l.PID)
	case !l.Follow && c.Follow == devlane.FollowOn:
		return fmt.Errorf("the running supervisor (pid %d) was started by an older ak, which can't follow a PR; "+
			"ask the user before restarting it with this ak, then try again", l.PID)
	}
	return nil
}

var harnessRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,31}$`)

// leaderHarness refuses a harness the running supervisor cannot launch; with
// none running, the next one refuses the launch instead.
func leaderHarness(s *store.Store, name string) error {
	l, err := store.CurrentLeader(s.DB)
	if err != nil || !proc.Alive(l.PID, l.PIDStart) {
		return nil
	}
	names, known, err := store.LeaderHarnesses(s.DB)
	if err != nil {
		return err
	}
	if !known {
		return fmt.Errorf("the running supervisor (pid %d) was started by an older ak, which runs every lane on its "+
			"default harness; ask the user before restarting it with this ak, then try again", l.PID)
	}
	if !slices.Contains(names, name) {
		return fmt.Errorf("the running supervisor (pid %d) has no harness %s (it has %s)", l.PID, name,
			strings.Join(names, ", "))
	}
	return nil
}

// OldVerifyLeader says why the live supervisor in home, if any, would ignore
// check and review settings, or "".
func OldVerifyLeader(home string) string {
	if _, err := os.Stat(DBPath(home)); err != nil {
		return ""
	}
	s, err := store.Open(DBPath(home))
	if err != nil {
		return ""
	}
	defer s.Close()
	if err := oldLeader(s, Command{Kind: lane.KindDev, Delivery: devlane.DeliverPR, NoChecks: true}); err != nil {
		return err.Error()
	}
	return ""
}

var laneIDRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,31}$`)

// ReviewRotationReady refuses settings a live older supervisor would ignore.
func ReviewRotationReady(s *store.Store) error {
	return oldLeader(s, Command{Kind: lane.KindDev, Delivery: devlane.DeliverPR, ReviewRounds: 1})
}

// Submit queues a new lane, using gh for repo identity checks.
// It returns the lane id and the event id.
func Submit(s *store.Store, now int64, gh string, c Command) (string, int64, error) {
	c.Task = strings.TrimSpace(c.Task)
	if c.Task == "" {
		return "", 0, errors.New("empty task")
	}
	// The task goes into the brief, the run logs and the lane's history.
	if memory.HasSecret(c.Task) || memory.HasSecret(c.Title) {
		return "", 0, errors.New("not submitted: the task looks like it holds a secret (a token or private key), " +
			"and the kernel keeps task text in briefs, logs and history; name where the secret lives instead, " +
			"such as an environment variable")
	}
	if err := ApplyRegistry(s.DB, &c); err != nil {
		return "", 0, err
	}
	defaults, err := submissionDefaults(s.DB)
	if err != nil {
		return "", 0, err
	}
	resolved := c
	checkReview, err := defaults.resolveCommand(s.DB, &resolved)
	if err != nil {
		return "", 0, err
	}
	if c.Kind, c.Delivery, err = KindDelivery(c.Kind, c.Delivery); err != nil {
		return "", 0, err
	}
	if c.Base != "" && !devlane.ValidBranch(c.Base) {
		return "", 0, fmt.Errorf("bad base branch %q", c.Base)
	}
	if err := submitFollow(c, c.Kind, c.Delivery); err != nil {
		return "", 0, err
	}
	if err := submitChecks(&c, c.Kind); err != nil {
		return "", 0, err
	}
	if err := oldLeader(s, c); err != nil {
		return "", 0, fmt.Errorf("not submitted: %w", err)
	}
	if c.Harness = strings.TrimSpace(c.Harness); c.Harness != "" {
		if !harnessRe.MatchString(c.Harness) {
			return "", 0, fmt.Errorf("bad harness %q", c.Harness)
		}
		if err := leaderHarness(s, c.Harness); err != nil {
			return "", 0, fmt.Errorf("not submitted: %w", err)
		}
	}
	if checkReview && resolved.ReviewHarness != "" {
		if err := leaderHarness(s, resolved.ReviewHarness); err != nil {
			return "", 0, fmt.Errorf("review not configured: %w", err)
		}
	}
	repo, err := filepath.Abs(c.Repo)
	if err != nil {
		return "", 0, err
	}
	c.Repo = repo
	if err := refreshRepoAliases(s, gh, repo); err != nil {
		return "", 0, err
	}
	if c.Delivery == devlane.DeliverNoMistakes {
		if why := devlane.NoMistakesReady(repo); why != "" {
			return "", 0, fmt.Errorf("not submitted: delivery no-mistakes: %s", why)
		}
	}
	if c.Title == "" {
		c.Title = defaultTitle(c.Task)
	}
	// A taken id would return the earlier submit's event as this one's.
	for range 5 {
		id := newLaneID()
		ev, inserted, err := store.InsertEvent(s.DB, now, store.NewEvent{Source: "captain", Type: "captain." + CmdSubmit,
			LaneID: id, DedupKey: "submit:" + id, Payload: c})
		if err != nil || inserted {
			return id, ev, err
		}
	}
	return "", 0, errors.New("not submitted: no free lane id")
}

func submitChecks(c *Command, kind string) error {
	if err := VerifyOptions(c, false); err != nil {
		return err
	}
	if kind == lane.KindReport && hasVerify(*c) {
		return errors.New("a report lane delivers nothing, so it runs no checks or review; drop those settings")
	}
	switch {
	case c.PR < 0:
		return fmt.Errorf("bad PR number %d", c.PR)
	case c.PR > 0 && kind != lane.KindReport:
		return errors.New("only a report lane reviews a PR; submit it with kind report")
	}
	return nil
}

// submitFollow checks a submit's follow setting: only a PR lane has a PR to
// follow.
func submitFollow(c Command, kind, delivery string) error {
	switch {
	case c.Follow != "" && c.Follow != devlane.FollowOn && c.Follow != devlane.FollowOff:
		return fmt.Errorf("follow is on or off, not %q", c.Follow)
	case c.Follow == devlane.FollowOn && (kind != lane.KindDev || delivery != devlane.DeliverPR):
		return errors.New("only a dev lane delivered to a PR has a PR to follow")
	}
	return nil
}

// ParsePR reads a PR given as a number or as its URL, which must be on the
// origin of the repo at dir.
func ParsePR(s, dir string) (int, error) {
	s = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(s), "#"))
	if s == "" {
		return 0, nil
	}
	if n, err := strconv.Atoi(s); err == nil {
		if n <= 0 {
			return 0, fmt.Errorf("bad PR number %d", n)
		}
		return n, nil
	}
	host, repo, n, err := devlane.ParsePRURL(s)
	if err != nil {
		return 0, errors.New("pr: give a PR number or its URL")
	}
	key, err := memory.RepoKey(dir)
	if err != nil {
		return 0, err
	}
	if !strings.EqualFold(key, host+"/"+repo) {
		return 0, fmt.Errorf("PR %s is not on the repo's origin (%s); pass the checkout of %s/%s", s, key, host, repo)
	}
	return n, nil
}

var newLaneID = func() string { return "l" + randHex(3) }

// Send queues a captain command for an existing lane.
func Send(s *store.Store, now int64, kind, laneID string, c Command) (int64, error) {
	// Refused here too, so a command queued with no supervisor running is
	// not reported as accepted.
	switch {
	case kind == CmdSteer && strings.TrimSpace(c.Text) == "":
		return 0, errors.New("empty message")
	case kind == CmdAnswer && strings.TrimSpace(c.Answer) == "":
		return 0, errors.New("empty answer")
	case kind == CmdSteer && memory.HasSecret(c.Text), kind == CmdAnswer && memory.HasSecret(c.Answer):
		return 0, errors.New("not sent: the text looks like it holds a secret (a token or private key), " +
			"and the kernel keeps it in briefs, logs and history; name where the secret lives instead, " +
			"such as an environment variable")
	case kind == CmdSetChecks:
		if err := VerifyOptions(&c, true); err != nil {
			return 0, err
		}
		if err := oldLeader(s, Command{Kind: lane.KindDev, Delivery: devlane.DeliverPR, NoChecks: true,
			ReviewHarness: c.ReviewHarness, ReviewModel: c.ReviewModel, ReviewReasoningEffort: c.ReviewReasoningEffort,
			ReviewHarnessSet: c.ReviewHarnessSet, ReviewModelSet: c.ReviewModelSet,
			ReviewReasoningEffortSet: c.ReviewReasoningEffortSet,
			ReviewModels:             c.ReviewModels, ReviewRounds: c.ReviewRounds,
			ReviewModelsSet: c.ReviewModelsSet, ReviewRoundsSet: c.ReviewRoundsSet}); err != nil {
			return 0, fmt.Errorf("not sent: %w", err)
		}
	case kind == CmdFollow && c.Follow != devlane.FollowOff:
		if err := oldLeader(s, Command{Kind: lane.KindDev, Delivery: devlane.DeliverPR, Follow: devlane.FollowOn}); err != nil {
			return 0, fmt.Errorf("not sent: %w", err)
		}
	}
	id, _, err := store.InsertEvent(s.DB, now, store.NewEvent{Source: "captain", Type: "captain." + kind,
		LaneID: laneID, DedupKey: fmt.Sprintf("captain:%s:%s:%s", kind, laneID, randHex(8)), Payload: c})
	return id, err
}

// HasWorktree reports whether l has a worktree. git can make one and still
// fail (a post-checkout hook, say), and a launch can die before recording it,
// so the directory counts too.
func HasWorktree(l *store.Lane) bool {
	if l.WorktreeState == "present" {
		return true
	}
	_, err := os.Stat(l.Worktree)
	return l.WorktreeState == "none" && l.Worktree != "" && err == nil
}

// KindDelivery checks a lane kind and its delivery mode. A report lane
// delivers nothing, so it takes no delivery.
func KindDelivery(kind, delivery string) (string, string, error) {
	kind, err := lane.ParseKind(kind)
	if err != nil {
		return "", "", err
	}
	if kind == lane.KindReport {
		if delivery != "" && delivery != devlane.DeliverNone {
			return "", "", fmt.Errorf("a report lane delivers nothing; drop delivery %q", delivery)
		}
		return kind, devlane.DeliverNone, nil
	}
	delivery, err = devlane.ParseDelivery(delivery)
	return kind, delivery, err
}

func randHex(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// judgeAnsweredFirst says, when the captain answers l after the judge already
// answered its latest question, what the judge answered. The answer is the
// worker's own option, so it's quoted.
func (sv *Supervisor) judgeAnsweredFirst(l *store.Lane) (string, error) {
	open, err := store.Decisions(sv.S.DB, l.ID, true)
	if err != nil || len(open) > 0 {
		return "", err
	}
	d, err := store.LastJudgeAnswer(sv.S.DB, l.ID)
	if err != nil || d == nil {
		return "", err
	}
	return fmt.Sprintf("the kernel's judge already answered lane %s's question %d (verdict %d), so your answer "+
		"wasn't sent. The question was %s, and the judge answered %s. To change course, steer the lane", l.ID, d.ID,
		d.VerdictID, quoteWords(d.Question), quoteWords(d.Answer)), nil
}

func (sv *Supervisor) handleCaptain(ev *store.Event) (outcome, error) {
	var c Command
	if err := json.Unmarshal(ev.Payload, &c); err != nil {
		return outcome{}, reject("bad payload: %v", err)
	}
	kind := strings.TrimPrefix(ev.Type, "captain.")
	switch kind {
	case CmdSubmit:
		return sv.submit(ev, c)
	case CmdRedrive:
		dead, err := store.GetEvent(sv.S.DB, c.Event)
		if err != nil || dead.Status != "dead" {
			return outcome{}, reject("event %d is not dead", c.Event)
		}
		return outcome{fmt.Sprintf("event %d requeued", c.Event), func(tx *sql.Tx) error {
			if err := store.Redrive(tx, c.Event, sv.now()); err != nil || dead.LaneID == "" {
				return err
			}
			return sv.auditLane(tx, dead.LaneID, dead.RunID, ev.ID, "event_redrive", fmt.Sprintf("event %d %s requeued", dead.ID, dead.Type))
		}}, nil
	}

	l, err := store.GetLane(sv.S.DB, ev.LaneID)
	if errors.Is(err, store.ErrNotFound) {
		return outcome{}, reject("no lane %q", ev.LaneID)
	}
	if err != nil {
		return outcome{}, err
	}
	if l.ReviewOf != "" {
		return outcome{}, reject("lane %s is the kernel's review of lane %s and closes when it is over; "+
			"to stop it, turn lane %s's review off or cancel that lane", l.ID, l.ReviewOf, l.ReviewOf)
	}
	if l.JudgeOf != "" {
		return outcome{}, reject("lane %s is the kernel's judge for lane %s and closes when it is over, "+
			"at its deadline at the latest", l.ID, l.JudgeOf)
	}
	if l.ReviewCycle.Pending && (kind == CmdResume || kind == CmdSteer) {
		return outcome{}, reject("answer the review limit question: ship anyway, give it N more rounds, or fail")
	}
	switch kind {
	case CmdSteer:
		return sv.steer(ev, l, c.Text)
	case CmdSetChecks:
		return sv.setChecks(ev, l, c)
	case CmdFollow:
		return sv.follow(ev, l, c.Follow != devlane.FollowOff)
	case CmdResume:
		if l.State == string(lane.Parked) && l.ParkedReason == lane.ReasonFollow {
			return sv.follow(ev, l, true)
		}
	}
	if kind == CmdAnswer {
		if l.State == string(lane.Parked) && l.ReviewCycle.Pending {
			return sv.answerReviewLimit(ev, l, c.Answer)
		}
		if why, err := sv.judgeAnsweredFirst(l); err != nil || why != "" {
			if err != nil {
				return outcome{}, err
			}
			return outcome{}, reject("%s", why)
		}
	}
	// Check the transition before any side effect.
	le := lane.Event(kind)
	if _, err := lane.Next(lane.State(l.State), le, lane.Captain); err != nil {
		if (kind == CmdDiscard || kind == CmdCleanup) && (l.State == string(lane.Running) || l.State == string(lane.Verifying)) {
			return outcome{}, reject("lane %s is %s; cancel it first", l.ID, l.State)
		}
		return outcome{}, reject("%v", err)
	}
	move := func(detail string, before func(tx *sql.Tx) error) func(tx *sql.Tx) error {
		return func(tx *sql.Tx) error {
			if before != nil {
				if err := before(tx); err != nil {
					return err
				}
			}
			return sv.move(tx, l, le, lane.Captain, ev.ID, l.CurrentRunID, detail)
		}
	}

	switch kind {
	case CmdAnswer:
		open, err := store.Decisions(sv.S.DB, l.ID, true)
		if err != nil {
			return outcome{}, err
		}
		if len(open) == 0 {
			return outcome{}, reject("lane %s has no open question", l.ID)
		}
		if strings.TrimSpace(c.Answer) == "" {
			return outcome{}, reject("empty answer")
		}
		return outcome{"answered; lane requeued", move(c.Answer, func(tx *sql.Tx) error {
			l.Relaunches, l.NotBefore, l.OutcomeReason = 0, 0, ""
			return store.CloseDecisions(tx, sv.now(), l.ID, c.Answer)
		})}, nil

	case CmdResume:
		return outcome{"lane requeued", move("", func(tx *sql.Tx) error {
			l.Relaunches, l.NotBefore, l.OutcomeReason = 0, 0, ""
			return store.CloseDecisions(tx, sv.now(), l.ID, "") // an unanswered question is withdrawn
		})}, nil

	case CmdPause, CmdCancel:
		stopped, err := sv.appOf(l).Stop(sv.runCtx(), l, lane.Event(kind), ev.ID)
		if err != nil {
			return outcome{}, err
		}
		r, err := sv.exitCurrent(l)
		if err != nil {
			return outcome{}, err
		}
		result := "paused; worktree kept"
		switch {
		case kind == CmdCancel && !HasWorktree(l):
			result = "cancelled before it made a worktree"
		case kind == CmdCancel:
			result = "cancelled; worktree kept at " + l.Worktree
		}
		detail := stopped.Note
		if detail != "" {
			result += "; " + detail
		}
		return outcome{result, move(detail, func(tx *sql.Tx) error {
			if stopped.Change != nil {
				if err := stopped.Change(tx); err != nil {
					return err
				}
			}
			if r != nil {
				if err := sv.endRun(tx, r, kind+" by captain"); err != nil {
					return err
				}
			}
			if kind == CmdCancel {
				l.ReviewCycle.Pending, l.ReviewCycle.QuestionHead = false, ""
				return store.CloseDecisions(tx, sv.now(), l.ID, "")
			}
			return nil
		})}, nil

	case CmdRetry:
		return outcome{"lane requeued", move("", func(*sql.Tx) error {
			l.Relaunches, l.VerifyAttempts, l.NotBefore, l.Feedback, l.OutcomeReason = 0, 0, 0, "", ""
			l.VerifyStep = ""
			return nil
		})}, nil

	case CmdCleanup:
		result, err := sv.appOf(l).Release(sv.runCtx(), l, false)
		if err != nil {
			return outcome{}, err
		}
		return outcome{result, move("", func(*sql.Tx) error {
			l.WorktreeState = "removed"
			l.FollowRound, l.FollowBrief = "", ""
			return nil
		})}, nil

	case CmdDiscard:
		// A parked lane's run has normally exited already; make sure.
		r, err := sv.exitCurrent(l)
		if err != nil {
			return outcome{}, err
		}
		result, err := sv.appOf(l).Release(sv.runCtx(), l, true)
		if err != nil {
			return outcome{}, err
		}
		return outcome{result, move("", func(tx *sql.Tx) error {
			if r != nil {
				if err := sv.endRun(tx, r, "discard by captain"); err != nil {
					return err
				}
			}
			l.WorktreeState = "removed"
			l.FollowRound, l.FollowBrief = "", ""
			l.ReviewCycle.Pending, l.ReviewCycle.QuestionHead = false, ""
			return store.CloseDecisions(tx, sv.now(), l.ID, "")
		})}, nil
	}
	return outcome{}, reject("unknown command %q", kind)
}

// steer stores a captain message for the lane's worker. A running worker is
// rung to read it (see ring); any other lane gets it in its next run's prompt.
func (sv *Supervisor) steer(ev *store.Event, l *store.Lane, text string) (outcome, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return outcome{}, reject("empty message")
	}
	if l.State == string(lane.Done) || l.State == string(lane.Closed) {
		return outcome{}, reject("lane %s is %s; no worker will run on it again", l.ID, l.State)
	}
	m := &store.Message{LaneID: l.ID, Text: text, CreatedAt: sv.now()}
	if followed(l) {
		// A message to a followed lane is a round of its own, outside the
		// round limit, on whatever the PR shows.
		return outcome{"message queued; the worker resumes on the PR with it", func(tx *sql.Tx) error {
			if err := store.InsertMessage(tx, m); err != nil {
				return err
			}
			if err := sv.audit(tx, l, l.CurrentRunID, ev.ID, "steer", fmt.Sprintf("message %d: %s", m.Seq, text)); err != nil {
				return err
			}
			if l.State == string(lane.Parked) {
				if err := sv.move(tx, l, lane.Follow, lane.Captain, ev.ID, 0, "steered"); err != nil {
					return err
				}
				l.FollowRounds = 0
			}
			l.FollowRound, l.FollowBrief = devlane.RoundSteer, ""
			l.FollowTotal++
			l.VerifyAttempts, l.Relaunches, l.NotBefore, l.Feedback, l.OutcomeReason = 0, 0, 0, "", ""
			return sv.move(tx, l, lane.FollowUp, lane.Captain, ev.ID, 0, "steer")
		}}, nil
	}
	result := "message queued; the worker gets it when the lane next runs"
	switch lane.State(l.State) {
	case lane.Running:
		result = "message queued; the running worker is told to read it"
		if r, err := store.GetRun(sv.S.DB, l.CurrentRunID); err == nil && stuckLaunch(r) {
			result = "message queued; the lane's launch failed, so the next run gets it in its prompt"
		}
	case lane.Verifying:
		result = "message queued; the worker finished, so it gets it only if verification sends the lane back"
	}
	return outcome{result, func(tx *sql.Tx) error {
		if err := store.InsertMessage(tx, m); err != nil {
			return err
		}
		return sv.audit(tx, l, l.CurrentRunID, ev.ID, "steer", fmt.Sprintf("message %d: %s", m.Seq, text))
	}}, nil
}

// follow starts or stops following lane l's PR for the captain. Starting
// takes a done lane delivered to a PR, its PR closed (and maybe reopened
// since) or not, or one the kernel stopped acting on, with a fresh round
// limit; for a lane started late, what the PR already says is taken as
// seen, and the next read decides whether a closed PR is open again.
// Stopping leaves the lane done.
func (sv *Supervisor) follow(ev *store.Event, l *store.Lane, on bool) (outcome, error) {
	if !on {
		if l.Follow == devlane.FollowOff && !followed(l) {
			return outcome{}, reject("lane %s isn't followed", l.ID)
		}
		result := "the kernel won't follow lane " + l.ID + "'s PR"
		return outcome{result, func(tx *sql.Tx) error {
			l.Follow = devlane.FollowOff
			if followed(l) {
				l.OutcomeReason = ""
				return sv.move(tx, l, lane.Unfollow, lane.Captain, ev.ID, 0, "unfollowed")
			}
			if err := store.SaveLane(tx, l, sv.now()); err != nil {
				return err
			}
			return sv.audit(tx, l, 0, ev.ID, "unfollow", result)
		}}, nil
	}
	switch {
	case l.Pack != lane.KindDev || l.Delivery != "" && l.Delivery != devlane.DeliverPR:
		return outcome{}, reject("lane %s isn't delivered to a PR, so it has none to follow", l.ID)
	case l.State == string(lane.Following):
		return outcome{}, reject("lane %s is following its PR already", l.ID)
	case l.State == string(lane.Parked) && l.ParkedReason != lane.ReasonFollow:
		return outcome{}, reject("lane %s is parked (%s), not stopped on its PR; resume it", l.ID, l.ParkedReason)
	case l.State == string(lane.Done) && l.PRURL == "":
		return outcome{}, reject("lane %s has no PR to follow", l.ID)
	case l.State == string(lane.Done) && l.FollowEnd == "merged":
		return outcome{}, reject("lane %s's PR is merged", l.ID)
	case l.State != string(lane.Done) && l.State != string(lane.Parked):
		if l.Follow == devlane.FollowOn {
			return outcome{}, reject("lane %s follows its PR already once it delivers", l.ID)
		}
		return outcome{"the kernel follows lane " + l.ID + "'s PR once it delivers it", func(tx *sql.Tx) error {
			l.Follow = devlane.FollowOn
			if err := store.SaveLane(tx, l, sv.now()); err != nil {
				return err
			}
			return sv.audit(tx, l, 0, ev.ID, "follow", "on, from delivery")
		}}, nil
	}
	if _, ok := sv.cfg.Forge.(devlane.PRFollower); !ok {
		return outcome{}, reject("this supervisor's forge can't follow PRs")
	}
	late := l.State == string(lane.Done)
	return outcome{"the kernel follows " + l.PRURL, func(tx *sql.Tx) error {
		l.Follow, l.FollowRounds, l.OutcomeReason = devlane.FollowOn, 0, ""
		if late {
			seen := devlane.DecodeFollowSeen(l.FollowSeen)
			seen.Baseline = true
			l.FollowSeen, l.FollowEnd = seen.Encode(), ""
		}
		if err := store.ReopenForgePR(tx, l.ID); err != nil {
			return err
		}
		if err := store.CloseDecisions(tx, sv.now(), l.ID, ""); err != nil {
			return err
		}
		return sv.move(tx, l, lane.Follow, lane.Captain, ev.ID, 0, "following "+l.PRURL)
	}}, nil
}

func (sv *Supervisor) submit(ev *store.Event, c Command) (outcome, error) {
	if !laneIDRe.MatchString(ev.LaneID) {
		return outcome{}, reject("bad lane id %q", ev.LaneID)
	}
	if _, err := store.GetLane(sv.S.DB, ev.LaneID); err == nil {
		return outcome{}, reject("lane %s exists", ev.LaneID)
	}
	if strings.TrimSpace(c.Task) == "" {
		return outcome{}, reject("empty task")
	}
	// Again here, for a client from before the registry.
	if err := ApplyRegistry(sv.S.DB, &c); err != nil {
		return outcome{}, reject("%v", err)
	}
	kind, delivery, err := KindDelivery(c.Kind, c.Delivery)
	if err != nil {
		return outcome{}, reject("%v", err)
	}
	if err := submitFollow(c, kind, delivery); err != nil {
		return outcome{}, reject("%v", err)
	}
	if err := submitChecks(&c, kind); err != nil {
		return outcome{}, reject("%v", err)
	}
	// Again here too, for a client from before the account check. One that
	// got no answer about the account is tried again, not refused.
	if err := sv.cfg.CheckAccount(sv.S.DB, c); errors.Is(err, devlane.ErrAccountUnchecked) {
		return outcome{}, err
	} else if err != nil {
		return outcome{}, reject("%v", err)
	}
	reviewHarness, reviewModel, reviewEffort := c.ReviewHarness, c.ReviewModel, c.ReviewReasoningEffort
	checkReview, err := sv.defaults.resolveCommand(sv.S.DB, &c)
	if err != nil {
		return outcome{}, reject("%v", err)
	}
	if a, ok := sv.adapterNamed(c.Harness); !ok {
		return outcome{}, reject("harness %s is not configured on this supervisor (have %s)", c.Harness,
			strings.Join(sv.HarnessNames(), ", "))
	} else if why := a.Caps().Refuses(adapter.LaunchSpec{Model: c.Model, ReasoningEffort: c.ReasoningEffort}); why != "" {
		return outcome{}, reject("%s", why)
	}
	if checkReview {
		if a, ok := sv.adapterNamed(c.ReviewHarness); !ok {
			return outcome{}, reject("review harness %s is not configured on this supervisor", c.ReviewHarness)
		} else if why := a.Caps().Refuses(adapter.LaunchSpec{Model: c.ReviewModel,
			ReasoningEffort: c.ReviewReasoningEffort}); why != "" {
			return outcome{}, reject("review: %s", why)
		}
	}
	c.ReviewHarness, c.ReviewModel, c.ReviewReasoningEffort = reviewHarness, reviewModel, reviewEffort
	root, err := devlane.RepoRoot(c.Repo)
	if err != nil {
		return outcome{}, reject("%v", err)
	}
	if delivery == devlane.DeliverNoMistakes {
		if why := devlane.NoMistakesReady(root); why != "" {
			return outcome{}, reject("delivery no-mistakes: %s", why)
		}
	}
	fetchURL, pushURL, err := devlane.Remotes(root)
	if err != nil {
		return outcome{}, reject("%v", err)
	}
	handoff := ""
	if delivery == devlane.DeliverNoMistakes {
		if handoff, err = devlane.HandoffURL(root); err != nil {
			return outcome{}, reject("delivery no-mistakes: %v", err)
		}
	}
	base := c.Base
	if base == "" {
		base = devlane.DefaultBranch(root)
	}
	if !devlane.ValidBranch(base) {
		return outcome{}, reject("bad base branch %q", base)
	}
	l := &store.Lane{ID: ev.LaneID, Pack: kind, Title: c.Title, Task: c.Task, Repo: root, BaseBranch: base,
		Branch: "ak/" + ev.LaneID, Worktree: filepath.Join(sv.cfg.Home, "worktrees", ev.LaneID),
		WorktreeState: "none", Delivery: delivery, CreatedAt: sv.now(), Checks: c.Checks, NoChecks: c.NoChecks,
		Review: c.Review, OriginURL: fetchURL, PushURL: pushURL, HandoffURL: handoff, Harness: c.Harness, PR: c.PR,
		Follow: c.Follow, Model: c.Model, ReviewHarness: c.ReviewHarness, ReviewModel: c.ReviewModel,
		ReasoningEffort: c.ReasoningEffort, ReviewReasoningEffort: c.ReviewReasoningEffort,
		ReviewCycle: store.ReviewCycle{Models: c.ReviewModels, Rounds: c.ReviewRounds}}
	detail := fmt.Sprintf("%s lane, %s onto %s, delivery %s", kind, root, base, delivery)
	if c.PR > 0 {
		detail += fmt.Sprintf(", PR #%d", c.PR)
	}
	if c.Harness != "" {
		detail += ", harness " + c.Harness
	}
	if c.Follow != "" {
		detail += ", follow " + c.Follow
	}
	if hasVerify(c) {
		detail += "; checks " + laneChecks(l)
	}
	return outcome{"queued lane " + l.ID, func(tx *sql.Tx) error {
		if err := store.InsertLane(tx, l); err != nil {
			return err
		}
		if err := store.BindLaneMemory(tx, l); err != nil {
			return err
		}
		return sv.move(tx, l, lane.Submit, lane.Captain, ev.ID, 0, detail)
	}}, nil
}

// defaultTitle is the task's first line, cut at a word to fit a PR title.
func defaultTitle(task string) string {
	t := strings.SplitN(task, "\n", 2)[0]
	if len(t) <= 72 {
		return t
	}
	t = t[:69]
	if i := strings.LastIndex(t, " "); i > 40 {
		t = t[:i]
	}
	return strings.ToValidUTF8(t, "") + "..."
}

// leftBehind says what a lane's deliveries may have left on the forge for the
// user to close, from its effect rows, or "" when nothing.
func leftBehind(effs []store.Effect, branch string) string {
	var pr *store.Effect
	var pushed, mayPush, handed, mayHand bool
	for i, e := range effs {
		done := e.Status == "done"
		switch e.Kind {
		case "pr":
			if pr == nil || done {
				pr = &effs[i]
			}
		case "push":
			pushed, mayPush = pushed || done, mayPush || !done
		case "handoff":
			handed, mayHand = handed || done, mayHand || !done
		}
	}
	switch {
	case pr != nil && pr.Status == "done" && pr.ExternalID != "":
		return fmt.Sprintf("its delivery opened PR %s from %s; the PR and branch are left for the user to close", pr.ExternalID, branch)
	case pr != nil:
		return fmt.Sprintf("its delivery pushed %s and may have opened a PR for it; "+
			"the branch and any PR are left for the user to close", branch)
	case pushed:
		return fmt.Sprintf("its delivery pushed %s; the branch is left for the user to delete", branch)
	case mayPush:
		return fmt.Sprintf("its delivery may have pushed %s; a pushed branch is left for the user to delete", branch)
	case handed:
		return fmt.Sprintf("its delivery handed %s to no-mistakes, whose pipeline can push it and open a PR; "+
			"those are left for the user to close", branch)
	case mayHand:
		return fmt.Sprintf("its delivery may have handed %s to no-mistakes, whose pipeline can push it and open a PR; "+
			"those are left for the user to close", branch)
	}
	return ""
}

// cleanWorktree removes a finished lane's worktree once the guards show
// nothing in it would be lost, for the captain's cleanup and the kernel's
// after a merge. A refusal comes back as a reject; l.WorktreeState says
// whether there was a worktree.
func (sv *Supervisor) cleanWorktree(l *store.Lane) (string, error) {
	if HasWorktree(l) {
		l.WorktreeState = "present"
	}
	if _, err := os.Stat(l.Worktree); l.WorktreeState == "present" && errors.Is(err, fs.ErrNotExist) {
		// A cleanup that died after removing the directory, or a removal by
		// hand. Nothing can check a branch left behind, so keep it.
		left, err := devlane.ForgetWorktree(l.Repo, l.Branch)
		if err != nil {
			return "", err
		}
		result := "worktree removed; lane closed"
		if left {
			result = fmt.Sprintf("worktree was already gone; branch %s kept; lane closed", l.Branch)
		}
		return result, nil
	}
	if l.WorktreeState == "present" && l.Pack == lane.KindReport {
		// No landed check: there is nothing to land. RemoveWorktree also
		// deletes the branch, so anything the worker left must stop it.
		var changes string
		var err error
		if l.PR > 0 && l.StartAt != "" {
			changes, err = devlane.ChangesSince(devlane.LaneWorktree(l), l.StartAt, fmt.Sprintf("PR #%d's head as fetched", l.PR))
		} else {
			changes, err = devlane.Changes(devlane.LaneWorktree(l), l.BaseBranch)
		}
		if err != nil {
			return "", reject("%v; fix that, or discard the lane to remove it anyway", err)
		}
		if changes != "" {
			return "", reject("the worktree has %s; discard the lane to remove it anyway", changes)
		}
		if err := removeChecked(l); err != nil {
			return "", err
		}
	} else if l.WorktreeState == "present" {
		if why := sv.originMoved(l); why != "" {
			return "", reject("%s, then clean it up again; or discard the lane to remove it anyway", why)
		}
		ctx, cancel := context.WithTimeout(sv.runCtx(), sv.cfg.DeliverTimeout)
		if err := sv.reconcilePRAtBranch(ctx, l); err != nil {
			cancel()
			return "", reject("%v; fix that, or discard the lane", err)
		}
		res, err := devlane.CheckLanded(ctx, devlane.LaneWorktree(l), devlane.FetchURL(l), l.BaseBranch, l.Branch, l.Delivery, sv.cfg.Forge)
		cancel()
		if err != nil {
			return "", reject("%v; fix that, or discard the lane to remove it anyway", err)
		}
		if !res.Landed {
			return "", reject("not landed: %s; land it first (retry a cancelled or failed lane so it delivers), "+
				"or discard the lane", res.Reason)
		}
		if err := removeChecked(l); err != nil {
			return "", err
		}
	}
	result := "worktree removed; lane closed"
	if l.WorktreeState != "present" {
		result = "lane closed; it had no worktree"
	}
	return result, nil
}

// removeChecked removes a worktree whose work the caller found landed or
// absent. A submodule's work is out of the kernel's sight: status may be set to
// ignore it, and its own branches and stashes go with the worktree. So the
// user checks it and discards the lane.
func removeChecked(l *store.Lane) error {
	subs, err := devlane.Submodules(devlane.LaneWorktree(l))
	if err != nil {
		return reject("%v; fix that, or discard the lane to remove it anyway", err)
	}
	if subs != "" {
		return reject("the worktree has submodules (%s), whose work the kernel doesn't check; "+
			"once the user has checked nothing in them is needed, discard the lane to remove it", subs)
	}
	repos, err := devlane.IgnoredRepos(devlane.LaneWorktree(l))
	if err != nil {
		return reject("%v; fix that, or discard the lane to remove it anyway", err)
	}
	if repos != "" {
		return reject("ignored paths in the worktree hold git repos (%s), whose work the kernel doesn't check; "+
			"once the user has checked nothing in them is needed, discard the lane to remove it", repos)
	}
	if err := devlane.RemoveWorktree(l.Repo, l.Worktree, l.Branch, false); err != nil {
		if devlane.Locked(devlane.LaneWorktree(l)) {
			return reject("the worktree is locked; unlock it with git worktree unlock %s, then clean up again, "+
				"or discard the lane to remove it anyway", l.Worktree)
		}
		return reject("%v; discard the lane to remove it anyway", err)
	}
	return nil
}

// quoteWords quotes a worker's words in a reply to the captain.
func quoteWords(s string) string { return strconv.Quote(clipLine(s, 300)) }
