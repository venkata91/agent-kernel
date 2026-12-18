package supervisor

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/venkata91/agent-kernel/internal/adapter"
	"github.com/venkata91/agent-kernel/internal/app"
	"github.com/venkata91/agent-kernel/internal/devlane"
	"github.com/venkata91/agent-kernel/internal/lane"
	"github.com/venkata91/agent-kernel/internal/memory"
	"github.com/venkata91/agent-kernel/internal/proc"
	"github.com/venkata91/agent-kernel/internal/skills"
	"github.com/venkata91/agent-kernel/internal/store"
	"github.com/venkata91/agent-kernel/internal/worker"
)

// NudgeText is typed into an idle dev worker that has not reported;
// ReportNudgeText into a report worker, who must not commit.
const (
	NudgeText = "agent-kernel: you are idle without reporting. If the task is finished, commit and call the complete tool; if it needs no change, commit nothing and call complete with no_change and why. " +
		"If you need the captain, call needs_decision. If you are stuck, call blocked. Otherwise continue."
	ReportNudgeText = "agent-kernel: you are idle without reporting. If you have the answer, call the complete tool " +
		"with your findings as the summary. If you need the captain, call needs_decision. If you are stuck, call blocked. " +
		"Otherwise continue."
)

// ReviewNudgeText is typed into an idle reviewer.
const ReviewNudgeText = "agent-kernel: you are idle without reporting. If you have reviewed the change, call approve " +
	"or request_changes with your findings. If you are stuck, call blocked. Otherwise continue."

// JudgeNudgeText is typed into an idle judge.
const JudgeNudgeText = "agent-kernel: you are idle without answering. Call exactly one of your answer tools, " +
	"or undecided if you can't tell."

func (sv *Supervisor) nudgeText(l *store.Lane) string { return sv.appOf(l).Profile(l).Nudge }

func handleOf(r *store.Run) adapter.Handle {
	return adapter.Handle{Backend: r.Backend, SessionName: r.SessionName, PID: r.PID, PIDStart: r.PIDStart, Token: r.Token}
}

// Screens the kernel saves in a run dir when it ends a run the worker did not
// report on: at launch grace, or at any later exit.
const (
	GraceCapture = "grace-capture.txt"
	ExitCapture  = "exit-capture.txt"
)

// RunDir is where a run keeps its files.
func RunDir(home, laneID string, inc int) string {
	return filepath.Join(home, "runs", laneID, strconv.Itoa(inc))
}

func (sv *Supervisor) runDir(laneID string, inc int) string { return RunDir(sv.cfg.Home, laneID, inc) }

// writePRPack writes the context of the PR a report lane reviews into dir.
// What the forge can't give is noted in the pack for the worker to report.
func (sv *Supervisor) writePRPack(l *store.Lane, dir string) error {
	p, ok := sv.cfg.Forge.(devlane.PRPacker)
	if !ok {
		return devlane.WritePRPackError(dir, "this kernel's forge cannot read PRs")
	}
	top, u, err := devlane.Origin(l.Repo)
	if err != nil {
		return devlane.WritePRPackError(dir, fmt.Sprintf("could not read the repo's origin: %v", err))
	}
	return p.WritePRPack(context.Background(), l.Repo, devlane.GHRepo(u, memory.OriginKey(u, top)), l.PR, dir)
}

func firstOf(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// keepScreen saves a captured screen in the run dir and returns its path, or
// "" if there was nothing to save or the write failed. It never fails the
// caller: losing the screen must not stop the exit that follows.
func (sv *Supervisor) keepScreen(r *store.Run, name, screen string) string {
	if strings.TrimSpace(screen) == "" {
		return ""
	}
	dir := sv.runDir(r.LaneID, r.Incarnation)
	path := filepath.Join(dir, name)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		sv.logf("lane %s: save screen: %v", r.LaneID, err)
		return ""
	}
	if err := os.WriteFile(path, []byte(screen), 0o600); err != nil {
		sv.logf("lane %s: save screen: %v", r.LaneID, err)
		return ""
	}
	return path
}

// checkScreen captures the run's screen for a check that may end the run.
// A replay after a crash finds the session already ended, so a blank capture
// falls back to the screen saved as name before the crash, with its path.
func (sv *Supervisor) checkScreen(r *store.Run, name string) (screen, saved string) {
	screen = sv.adapterOf(r).Capture(handleOf(r))
	if strings.TrimSpace(screen) != "" {
		return screen, ""
	}
	p := filepath.Join(sv.runDir(r.LaneID, r.Incarnation), name)
	if b, err := os.ReadFile(p); err == nil {
		return string(b), p
	}
	return screen, ""
}

// keepChecked saves a screen from checkScreen unless it came from the file.
func (sv *Supervisor) keepChecked(r *store.Run, name, screen, saved string) string {
	if saved != "" {
		return saved
	}
	return sv.keepScreen(r, name, screen)
}

// LastScreen finds the newest screen the kernel saved for a lane's runs
// (oldest first): the run it belongs to, its path and its contents.
func LastScreen(home string, runs []store.Run) (*store.Run, string, string) {
	for i := len(runs) - 1; i >= 0; i-- {
		r := &runs[i]
		for _, name := range []string{ExitCapture, GraceCapture} {
			path := filepath.Join(RunDir(home, r.LaneID, r.Incarnation), name)
			if b, err := os.ReadFile(path); err == nil {
				return r, path, string(b)
			}
		}
	}
	return nil, "", ""
}

// captureExit saves the run's screen before the kernel ends its session.
func (sv *Supervisor) captureExit(r *store.Run) string {
	return sv.keepScreen(r, ExitCapture, sv.adapterOf(r).Capture(handleOf(r)))
}

func savedTo(path string) string {
	if path == "" {
		return "no screen saved"
	}
	return "screen saved to " + path
}

// ScreenTail returns the last n lines of a screen, ignoring blank ones at the
// end. Every line break counts, so each line it returns is one a reader sees.
func ScreenTail(screen string, n int) string {
	lines := strings.Split(strings.TrimRight(memory.Newlines(screen), " \t\n"), "\n")
	return strings.Join(lines[max(0, len(lines)-n):], "\n")
}

// Lines of a dead harness's screen kept in its run_lost row, and that
// row's cap on them.
const (
	screenEnds    = "; screen ends: "
	exitTailLines = 5
	exitTailRunes = 400
)

// exitTail is the end of a dead harness's screen on one line, for its
// run_lost reason: its last few non-blank lines joined with " | ".
func exitTail(screen string) string {
	var keep []string
	for _, line := range strings.Split(ScreenTail(screen, 3*exitTailLines), "\n") {
		if line = strings.Join(strings.Fields(line), " "); line != "" {
			keep = append(keep, line)
		}
	}
	keep = keep[max(0, len(keep)-exitTailLines):]
	r := []rune(strings.Join(keep, " | "))
	if len(r) > exitTailRunes {
		// The end is where the error is, so cut the front.
		r = append([]rune("..."), r[len(r)-exitTailRunes+3:]...)
	}
	return string(r)
}

// loginScreen reports whether the adapter reads screen as a login failure.
func loginScreen(a adapter.Adapter, screen string) (string, bool) {
	if ls, ok := a.(adapter.LoginScreen); ok {
		return ls.LoginScreen(screen)
	}
	return "", false
}

// hooklessFailure is the login or model failure on the screen of l's live
// run, read as launch grace reads it, while the run has sent no hook; or "".
func (sv *Supervisor) hooklessFailure(l *store.Lane) string {
	if l.CurrentRunID == 0 {
		return ""
	}
	r, err := store.GetRun(sv.S.DB, l.CurrentRunID)
	if err != nil || r.Phase == store.PhaseExited || r.LastHookAt > 0 {
		return ""
	}
	a := sv.adapterOf(r)
	why, _ := loginScreen(a, a.Capture(handleOf(r)))
	return why
}

func stallScreen(a adapter.Adapter, screen, stopError string) (string, bool) {
	if ss, ok := a.(adapter.StallScreen); ok {
		return ss.StallScreen(screen, stopError)
	}
	return "", false
}

// stopError is the error code the harness gave with idle hook event id.
func (sv *Supervisor) stopError(id int64) string {
	ev, err := store.GetEvent(sv.S.DB, id)
	if err != nil {
		return ""
	}
	var p struct {
		Detail string `json:"detail"`
	}
	json.Unmarshal(ev.Payload, &p)
	return p.Detail
}

// exitCurrent ends the lane's session if it has one, returning the run so the
// caller can record the end in its transaction.
func (sv *Supervisor) exitCurrent(l *store.Lane) (*store.Run, error) {
	if l.CurrentRunID == 0 {
		return nil, nil
	}
	r, err := store.GetRun(sv.S.DB, l.CurrentRunID)
	if err != nil || r.Phase == store.PhaseExited {
		return nil, err
	}
	sv.captureExit(r)
	if err := sv.adapterOf(r).Exit(handleOf(r), sv.cfg.ExitTimeout); err != nil {
		return nil, fmt.Errorf("exit run %d: %w", r.ID, err)
	}
	return r, nil
}

// endRun records that a run's process is confirmed gone and cancels its
// timers.
func (sv *Supervisor) endRun(q store.Q, r *store.Run, cause string) error {
	now := sv.now()
	r.Phase, r.EndedAt, r.EndCause, r.ExitConfirmed = store.PhaseExited, now, cause, true
	if err := store.SaveRun(q, r); err != nil {
		return err
	}
	return store.CancelTimers(q, now, r.ID)
}

// runLost ends a run that died or was given up on, and requeues its lane with
// backoff while the relaunch budget lasts.
// tail, if set, is the end of the run's screen. It is the worker's text, so
// it goes only at the end of audit details, where SplitWords quotes it.
func (sv *Supervisor) runLost(q store.Q, l *store.Lane, r *store.Run, eventID int64, cause, tail string) error {
	if err := sv.endRun(q, r, cause); err != nil {
		return err
	}
	if l.State != string(lane.Running) || l.CurrentRunID != r.ID {
		return sv.audit(q, l, r.ID, eventID, "run_ended", withTail(cause, tail))
	}
	if l.Relaunches < sv.cfg.MaxRelaunches {
		l.Relaunches++
		l.NotBefore = sv.now() + sv.cfg.RelaunchBackoff<<(l.Relaunches-1)
		return sv.move(q, l, lane.RunLost, lane.Kernel, eventID, r.ID,
			withTail(fmt.Sprintf("%s; relaunch %d of %d", cause, l.Relaunches, sv.cfg.MaxRelaunches), tail))
	}
	l.OutcomeReason = cause + "; relaunch budget spent"
	return sv.move(q, l, lane.RunLostFinal, lane.Kernel, eventID, r.ID, withTail(l.OutcomeReason, tail))
}

func withTail(detail, tail string) string {
	if tail == "" {
		return detail
	}
	return detail + screenEnds + tail
}

// A run ends with cutShort when its supervisor died between recording it and
// seeing it start, so as a rule no worker ran. Up to maxCutShort of them in a
// row, since the lane's last run that went live, requeue without spending the
// relaunch budget; past that they spend it, so a launch that always takes the
// supervisor down still ends.
const (
	cutShort    = "launch interrupted by a supervisor restart"
	maxCutShort = 3
)

// A prefix match, so detail added to the cause later still counts.
func wasCutShort(r *store.Run) bool { return strings.HasPrefix(r.EndCause, cutShort) }

func (sv *Supervisor) launchInterrupted(q store.Q, l *store.Lane, r *store.Run) error {
	runs, err := store.LaneRuns(q, l.ID)
	if err != nil {
		return err
	}
	n := 0
	for i := len(runs) - 1; i >= 0; i-- {
		x := &runs[i]
		if x.ID == r.ID {
			continue
		}
		if wasCutShort(x) {
			n++
		} else if x.PIDStart != "" { // went live
			break
		}
	}
	if n >= maxCutShort || l.State != string(lane.Running) || l.CurrentRunID != r.ID {
		return sv.runLost(q, l, r, 0, cutShort, "")
	}
	if err := sv.endRun(q, r, cutShort); err != nil {
		return err
	}
	return sv.move(q, l, lane.RunLost, lane.Kernel, 0, r.ID,
		fmt.Sprintf("%s; not a relaunch (%d of %d free)", cutShort, n+1, maxCutShort))
}

// resumeFrom returns the lane's newest run that was not cut short, starting
// from prev, its current one.
func (sv *Supervisor) resumeFrom(laneID string, prev *store.Run) (*store.Run, error) {
	if prev == nil || !wasCutShort(prev) {
		return prev, nil
	}
	runs, err := store.LaneRuns(sv.S.DB, laneID)
	if err != nil {
		return nil, err
	}
	for i := len(runs) - 1; i >= 0; i-- {
		if !wasCutShort(&runs[i]) {
			return &runs[i], nil
		}
	}
	return nil, nil
}

// launchQueued starts queued lanes, oldest first, into free slots.
func (sv *Supervisor) launchQueued() error {
	runs, err := store.UnendedRuns(sv.S.DB)
	if err != nil {
		return err
	}
	lanes, err := store.ListLanes(sv.S.DB, string(lane.Queued))
	if err != nil {
		return err
	}
	sv.sweepSkills(lanes)
	sv.sweepPreps(lanes)
	// A lane whose worktree is being made holds a slot.
	live := len(runs) + len(sv.preps)
	sv.prepUntil = time.Now().Add(sv.cfg.PrepWait)
	// A judge has a deadline, and a review holds up a lane that is otherwise
	// finished, so they go first.
	first := func(l *store.Lane) int { return sv.appOf(l).Profile(l).Priority }
	sort.SliceStable(lanes, func(i, j int) bool { return first(&lanes[i]) < first(&lanes[j]) })
	if err := sv.recheckWaits(lanes); err != nil {
		return err
	}
	pf := &preflight{sv: sv}
	for i := range lanes {
		if sv.runCtx().Err() != nil {
			break
		}
		job := sv.preps[lanes[i].ID]
		held := job != nil
		if held && !job.ended() || !held && live >= sv.cfg.MaxLive || lanes[i].NotBefore > sv.now() {
			continue
		}
		ok, err := sv.launch(&lanes[i], pf)
		if err != nil {
			return fmt.Errorf("launch %s: %w", lanes[i].ID, err)
		}
		if ok && !held {
			live++
		}
	}
	return nil
}

// preflight reads each harness's version and login at most once per launch
// pass, and only once a lane gets that far. Neither result outlives the pass:
// a refusal fails the lane, so a login fixed since must count at once. A
// failed version read is not kept either, or one slow read would fail every
// lane in the pass.
type preflight struct {
	sv  *Supervisor
	got map[string]*harnessCheck // by adapter name
}

type harnessCheck struct {
	verRead, loginRead, skillsRead bool
	ver                            string
	login, skillsLogin             adapter.Login
	loginOK, skillsOK              bool
}

func (p *preflight) of(a adapter.Adapter) *harnessCheck {
	if p.got == nil {
		p.got = map[string]*harnessCheck{}
	}
	c := p.got[a.Name()]
	if c == nil {
		c = &harnessCheck{}
		p.got[a.Name()] = c
	}
	return c
}

func (p *preflight) version(a adapter.Adapter) (string, error) {
	c := p.of(a)
	if !c.verRead {
		ver, err := p.sv.readVersion(a)
		if err != nil {
			return "", err
		}
		c.ver, c.verRead = ver, true
	}
	return c.ver, nil
}

func (p *preflight) checkLogin(a adapter.Adapter) (adapter.Login, bool) {
	c := p.of(a)
	if !c.loginRead {
		c.login, c.loginOK = p.sv.checkLogin(a)
		c.loginRead = true
	}
	return c.login, c.loginOK
}

// checkSkillsLogin is checkLogin for a lane that loads a skills pack.
func (p *preflight) checkSkillsLogin(a adapter.Adapter) (adapter.Login, bool) {
	c := p.of(a)
	if !c.skillsRead {
		if sc, ok := a.(adapter.SkillsLoginChecker); ok {
			c.skillsLogin, c.skillsOK = sc.CheckSkillsLogin(), true
		}
		c.skillsRead = true
	}
	return c.skillsLogin, c.skillsOK
}

// ActionRelaunchWait audits a lane held by leftovers, and
// ActionRelaunchWaitOver the end of that wait. Status reads them through
// relaunchWait to tell the captain.
const (
	ActionRelaunchWait     = "relaunch_wait"
	ActionRelaunchWaitOver = "relaunch_wait_over"
)

// wait is what holds a lane's relaunch (Detail, "" if nothing), since when,
// and when Detail was last audited.
type wait struct {
	Detail       string
	Since, Noted int64
}

// relaunchWait reads the lane's wait from its audit rows since its last move.
func relaunchWait(q store.Q, laneID string) (wait, error) {
	rows, err := store.SinceMove(q, laneID, ActionRelaunchWait, ActionRelaunchWaitOver)
	var w wait
	for _, r := range rows {
		switch {
		case r.Action == ActionRelaunchWaitOver:
			w = wait{}
		case w.Detail == "":
			w = wait{r.Detail, r.At, r.At}
		default:
			w.Detail, w.Noted = r.Detail, r.At
		}
	}
	return w, err
}

// leftovers ends processes the lane's earlier runs left running, found by
// their run token, and reports whether the relaunch must wait: one survived,
// or another process works in the worktree. That one may be the user's, so
// it is left alone, but a new run beside it would make two writers. A lane
// that waits retries after the relaunch backoff.
func (sv *Supervisor) leftovers(l *store.Lane) (bool, error) {
	left, err := sv.waitingOn(l, true)
	if err != nil || len(left) == 0 {
		if err == nil {
			err = sv.noteWait(l, nil, 0)
		}
		return false, err
	}
	l.NotBefore = sv.now() + sv.cfg.RelaunchBackoff
	if err := store.SaveLane(sv.S.DB, l, sv.now()); err != nil {
		return false, err
	}
	return true, sv.noteWait(l, left, 0)
}

// waitingOn lists what would hold the lane's relaunch, ending the earlier
// runs' processes first if kill is set.
func (sv *Supervisor) waitingOn(l *store.Lane, kill bool) ([]proc.P, error) {
	runs, err := store.LaneRuns(sv.S.DB, l.ID)
	if err != nil {
		return nil, err
	}
	tokens := make([]string, len(runs))
	for i := range runs {
		tokens[i] = runs[i].Token
	}
	find := func() []proc.P { return proc.WithEnv(adapter.TokenEnv, tokens...) }
	left := find()
	if kill {
		left = proc.Kill(find, sv.cfg.ExitTimeout/3)
	}
	for _, p := range proc.InDir(l.Worktree) {
		if !slices.Contains(left, p) {
			left = append(left, p)
		}
	}
	return left, nil
}

// noteWait audits a change in what holds the lane's relaunch, once per
// change rather than once per try, and a changed list at most once per
// every seconds. The end of a wait is audited at once.
func (sv *Supervisor) noteWait(l *store.Lane, left []proc.P, every int64) error {
	was, err := relaunchWait(sv.S.DB, l.ID)
	if err != nil {
		return err
	}
	if len(left) == 0 {
		if was.Detail == "" {
			return nil
		}
		sv.logf("lane %s: nothing holds the relaunch any more", l.ID)
		return sv.audit(sv.S.DB, l, l.CurrentRunID, 0, ActionRelaunchWaitOver, "nothing holds the relaunch any more")
	}
	names := make([]string, 0, 5)
	for _, p := range left[:min(len(left), 5)] {
		names = append(names, p.String())
	}
	if len(left) > 5 {
		names = append(names, fmt.Sprintf("%d more", len(left)-5))
	}
	detail := "relaunch waits until processes from an earlier run or in the worktree end: " + strings.Join(names, ", ")
	if detail == was.Detail || sv.now()-was.Noted < every {
		return nil
	}
	sv.logf("lane %s: %s", l.ID, detail)
	return sv.audit(sv.S.DB, l, l.CurrentRunID, 0, ActionRelaunchWait, detail)
}

// recheckWaits keeps each queued lane's shown wait current while
// launchQueued can't reach the lane (every slot busy, or the backoff not yet
// over), so the captain isn't told to end a process that has exited. A
// worktree whose processes keep changing (a build, a dev server) would
// otherwise write an audit row every tick, so a changed list is audited only
// as often as leftovers retries.
func (sv *Supervisor) recheckWaits(lanes []store.Lane) error {
	for i := range lanes {
		l := &lanes[i]
		if l.CurrentRunID == 0 {
			continue
		}
		was, err := relaunchWait(sv.S.DB, l.ID)
		if err != nil {
			return err
		}
		if was.Detail == "" {
			continue
		}
		left, err := sv.waitingOn(l, false)
		if err != nil {
			return err
		}
		if err := sv.noteWait(l, left, sv.cfg.RelaunchBackoff); err != nil {
			return err
		}
	}
	return nil
}

// launch starts a new run for a queued lane. Checks that cannot pass on a
// retry (harness version, worktree, Prepare) refuse the launch and fail the
// lane with the reason. It returns whether the lane now holds a slot: a live
// run, a stuck one (see stuckLaunch), or a worktree still being made.
func (sv *Supervisor) launch(l *store.Lane, pf *preflight) (bool, error) {
	refuse := func(reason string) (bool, error) {
		sv.logf("lane %s: launch refused: %s", l.ID, reason)
		l.OutcomeReason = reason
		return false, sv.S.Tx(func(tx *sql.Tx) error {
			return sv.move(tx, l, lane.LaunchRefused, lane.Kernel, 0, 0, reason)
		})
	}
	// A lane outlives the supervisor that took it, and the next one may not
	// have been given its harness.
	a, ok := sv.adapterNamed(l.Harness)
	if !ok {
		return refuse(fmt.Sprintf("harness %s is not configured on this supervisor (have %s)", l.Harness,
			strings.Join(sv.HarnessNames(), ", ")))
	}
	ver, err := pf.version(a)
	if err != nil {
		return refuse(fmt.Sprintf("cannot read the %s version: %v", a.Name(), err))
	}
	if !a.Verified(ver) && !sv.cfg.AllowUnverified {
		return refuse(fmt.Sprintf("%s %s is outside the verified range; allow unverified versions to run it anyway",
			a.Name(), ver))
	}
	login, ok := pf.checkLogin(a)
	if sv.runCtx().Err() != nil {
		// Shutdown stopped the check, so there is no answer to launch on.
		// The lane stays queued for the next supervisor.
		return false, nil
	}
	if ok && login.State == adapter.LoginMissing {
		return refuse("worker not logged in: " + login.Detail)
	}
	var prev *store.Run
	if l.CurrentRunID != 0 {
		if prev, err = store.GetRun(sv.S.DB, l.CurrentRunID); err != nil {
			return false, err
		}
		if prev.Phase != store.PhaseExited {
			sv.logf("lane %s: run %d has not ended; not launching", l.ID, prev.ID)
			return false, nil
		}
		if wait, err := sv.leftovers(l); err != nil || wait {
			return false, err
		}
	}
	ap := sv.appOf(l)
	var refused *rejectErr
	if err := ap.Acquire(sv.runCtx(), l); errors.Is(err, errPreparing) {
		return true, nil
	} else if errors.As(err, &refused) {
		return refuse(refused.Msg)
	} else if err != nil {
		return false, err
	}

	inc, err := store.MaxIncarnation(sv.S.DB, l.ID)
	if err != nil {
		return false, err
	}
	inc++
	spec := adapter.LaunchSpec{LaneID: l.ID, Incarnation: inc, Token: randHex(16), Worktree: l.Worktree,
		RunDir: sv.runDir(l.ID, inc), SessionName: fmt.Sprintf("ak-%s-%d", l.ID, inc), HarnessSessionID: newUUID(),
		AKBin: sv.cfg.AKBin, AKHome: sv.cfg.Home}
	pack, err := sv.laneSkills(sv.S.DB, l, a, inc)
	if err != nil {
		return false, err
	}
	if pack.version != "" {
		wait, err := sv.skillsReady(l, pack.pin)
		if err != nil {
			return refuse(err.Error())
		}
		if wait {
			return false, nil
		}
		spec.Skills, err = skills.LaneDir(sv.cfg.Home, pack.pin, l.Pack)
		if err != nil {
			return refuse(err.Error())
		}
		if spec.Skills != "" {
			if login, ok := pf.checkSkillsLogin(a); ok && login.State == adapter.LoginMissing {
				return refuse("worker not logged in: " + login.Detail)
			}
		}
	}
	all, err := store.Decisions(sv.S.DB, l.ID, false)
	if err != nil {
		return false, err
	}
	var answered []store.Decision
	for _, d := range all {
		if d.Status == "answered" {
			answered = append(answered, d)
		}
	}
	unread, err := store.Messages(sv.S.DB, l.ID, true)
	if err != nil {
		return false, err
	}
	// A reviewer's brief has no memory section, so its run loads none.
	var mem string
	var memIDs, memDropped []int64
	if ap.Profile(l).Memory {
		if mem, memIDs, memDropped, err = sv.memoryFor(l); err != nil {
			return false, err
		}
	}
	var unblocked *string
	if why, ok, err := store.ResumedFromBlock(sv.S.DB, l.ID); err != nil {
		return false, err
	} else if ok {
		unblocked = &why
	}
	plan, err := ap.Launch(sv.runCtx(), l, app.Run{Incarnation: inc, Dir: spec.RunDir, Answered: answered,
		Unread: unread, Memory: mem, Unblocked: unblocked})
	if errors.As(err, &refused) {
		return refuse(refused.Msg)
	} else if err != nil {
		return false, err
	}
	spec.Prompt, spec.Model, spec.NoTools, spec.Tools = plan.Brief, plan.Model, plan.NoTools, plan.Tools
	if plan.Workdir != "" {
		spec.Worktree = plan.Workdir
	}
	if why := a.Caps().Refuses(spec); why != "" {
		return refuse(why)
	}
	if plan.Workdir != "" {
		if err := os.MkdirAll(spec.Worktree, 0o700); err != nil {
			return false, err
		}
	}
	// Resume only a conversation the harness is known to hold: the last run
	// took a prompt. One that saw only an exiting hook (a resume that found no
	// conversation, say) starts fresh, or every relaunch fails the same way.
	// Launches cut short never took a prompt, so look past them.
	if from, err := sv.resumeFrom(l.ID, prev); err != nil {
		return false, err
	} else if a.Caps().CanResume && !plan.Fresh && from != nil && from.HarnessSessionID != "" && from.LastActivityAt > 0 {
		spec.HarnessSessionID, spec.Resume = from.HarnessSessionID, true
	}
	if err := a.Prepare(spec); err != nil {
		return refuse("prepare: " + err.Error())
	}
	if err := sv.listen(spec.Token, spec.RunDir); err != nil {
		return refuse("worker socket: " + err.Error())
	}

	r := &store.Run{LaneID: l.ID, Incarnation: inc, Token: spec.Token, Adapter: a.Name(), AdapterVersion: ver,
		Backend: sv.cfg.Backend, SessionName: spec.SessionName, HarnessSessionID: spec.HarnessSessionID,
		Phase: store.PhaseLaunching, MemoryIDs: memIDs}
	if err := sv.S.Tx(func(tx *sql.Tx) error {
		// The pin may have changed while the launch prepared (a login check
		// can take seconds), and the version a lane takes is fixed here.
		if now, err := sv.laneSkills(tx, l, a, inc); err != nil {
			return err
		} else if now != pack {
			return errPinMoved
		}
		if err := store.InsertRun(tx, r); err != nil {
			return err
		}
		l.CurrentRunID, l.NotBefore = r.ID, 0
		if spec.Skills != "" {
			l.Skills, l.SkillsRepo = pack.version, pack.pin.Repo
		}
		detail := fmt.Sprintf("run %d (incarnation %d, %s %s)", r.ID, inc, a.Name(), ver)
		if spec.Resume {
			detail += ", resuming " + spec.HarnessSessionID
		}
		if len(memIDs) > 0 {
			detail += ", memory " + noteIDs(memIDs)
		}
		if len(memDropped) > 0 {
			detail += fmt.Sprintf(", %d notes did not fit in the brief: %s", len(memDropped), noteIDs(memDropped))
		}
		return sv.move(tx, l, lane.Launch, lane.Kernel, 0, r.ID, detail)
	}); errors.Is(err, errPinMoved) {
		// Nothing was recorded: the lane stays queued, and its next launch
		// takes the pin as it is then.
		sv.logf("lane %s: the skills pin changed during the launch; launching again", l.ID)
		sv.unlisten(spec.Token)
		os.RemoveAll(spec.RunDir)
		return false, nil
	} else if err != nil {
		// The incarnation isn't recorded, so the next launch reuses the run dir.
		sv.unlisten(spec.Token)
		return false, err
	}

	h, lerr := a.Launch(spec)
	if lerr != nil {
		// A half-started session may remain. If it cannot be killed the run
		// stays unended, so the lane does not relaunch beside it. poll and
		// reconcile retry the kill.
		cause := "launch failed: " + lerr.Error()
		if err := a.Exit(adapter.Handle{SessionName: spec.SessionName, Token: spec.Token}, sv.cfg.ExitTimeout); err != nil {
			sv.logf("lane %s: launch failed (%v) and its session survives: %v", l.ID, lerr, err)
			r.EndCause = cause
			sv.triedStuck(r.ID)
			return true, sv.S.Tx(func(tx *sql.Tx) error {
				if err := store.SaveRun(tx, r); err != nil {
					return err
				}
				return sv.audit(tx, l, r.ID, 0, "launch_exit_failed", fmt.Sprintf("%s; exit: %v", cause, err))
			})
		}
		return false, sv.S.Tx(func(tx *sql.Tx) error {
			return sv.runLost(tx, l, r, 0, cause, "")
		})
	}
	r.PID, r.PIDStart, r.Phase, r.StartedAt = h.PID, h.PIDStart, store.PhaseLive, sv.now()
	sv.logf("lane %s: launched run %d (pid %d, session %s)", l.ID, r.ID, h.PID, h.SessionName)
	return true, sv.S.Tx(func(tx *sql.Tx) error {
		if err := store.SaveRun(tx, r); err != nil {
			return err
		}
		// The prompt carries these; ring only if the worker does not read them.
		for i := range unread {
			m := &unread[i]
			m.RunID, m.Via, m.DeliveredAt, m.Rings, m.RungAt, m.GaveUpAt = r.ID, "prompt", r.StartedAt, 0, r.StartedAt, 0
			if err := store.SaveMessage(tx, m); err != nil {
				return err
			}
		}
		if hasLiveness(a) {
			if err := store.ArmTimer(tx, r.StartedAt, store.NewTimer{FireAt: r.StartedAt + sv.cfg.LaunchGrace,
				Type: "launch_grace", LaneID: l.ID, RunID: r.ID, DedupKey: fmt.Sprintf("grace:%d", r.ID)}); err != nil {
				return err
			}
		}
		return sv.audit(tx, l, r.ID, 0, "live", fmt.Sprintf("pid %d, session %s", h.PID, h.SessionName))
	})
}

// errPinMoved abandons a first launch whose skills pin changed while it
// prepared.
var errPinMoved = errors.New("the skills pin changed during the launch")

// lanePack is the skills pack a launch loads; version "" is none.
type lanePack struct {
	version string
	pin     skills.Pin
}

// laneSkills is the pack a lane's launch loads: the version the lane recorded
// at its first run, or else the pin if its kind and harness can load a pack.
// The launch selects the plugin once the clone is ready and records a version
// only if that plugin exists. A refused launch takes the pin again next try.
func (sv *Supervisor) laneSkills(q store.Q, l *store.Lane, a adapter.Adapter, inc int) (lanePack, error) {
	if tag, sha, ok := skills.ParseVersion(l.Skills); ok {
		repo := l.SkillsRepo
		if repo == "" {
			repo = skills.DefaultRepo
		}
		p := skills.Pin{Repo: repo, Tag: tag, SHA: sha}
		if skills.LanePlugin(l.Pack) == skills.ReviewerPlugin {
			p.Reviewer = skills.ReviewerPresent
		}
		return lanePack{l.Skills, p}, nil
	}
	if inc != 1 || l.Skills != "" || skills.LanePlugin(l.Pack) == "" || !a.Caps().LoadSkills {
		return lanePack{}, nil
	}
	cur, pinned, err := skills.Current(q)
	if err != nil || !pinned {
		return lanePack{}, err
	}
	if skills.LanePlugin(l.Pack) == skills.ReviewerPlugin && cur.Reviewer == skills.ReviewerAbsent {
		return lanePack{}, nil
	}
	return lanePack{cur.Version(), cur}, nil
}

// skillsJob clones a lost skills pack off the tick, for every queued lane
// waiting on that version.
type skillsJob struct {
	pin    skills.Pin
	lanes  map[string]bool // the queued lanes waiting on it
	cancel context.CancelFunc
	done   chan struct{}
	err    error
}

// skillsReady checks the clone of p, and clones it again if it is gone. A
// clone can take minutes, so it runs in the background and wait is true until
// it ends: the lane stays queued, and other lanes launch meanwhile. A clone's
// result counts only for the lanes that waited on it.
func (sv *Supervisor) skillsReady(l *store.Lane, p skills.Pin) (wait bool, err error) {
	// Clone jobs share one key even if a lane predates presence metadata.
	p.Reviewer = ""
	// A supervisor shutting down stopped its clones: the lane waits for the
	// next one.
	if sv.runCtx().Err() != nil {
		return true, nil
	}
	// A lane waits on one version: the one it needs now.
	for q, job := range sv.skillsJobs {
		if q != p {
			delete(job.lanes, l.ID)
		}
	}
	if job, ok := sv.skillsJobs[p]; ok {
		select {
		case <-job.done:
			if job.lanes[l.ID] {
				delete(job.lanes, l.ID)
				if len(job.lanes) == 0 {
					delete(sv.skillsJobs, p)
				}
				if job.err != nil {
					return false, job.err
				}
			}
		default:
			job.lanes[l.ID] = true
			return true, nil
		}
	}
	missing, err := skills.Check(sv.cfg.Home, p)
	if !missing {
		return false, err
	}
	ctx, cancel := context.WithCancel(sv.runCtx())
	job := &skillsJob{pin: p, lanes: map[string]bool{l.ID: true}, cancel: cancel, done: make(chan struct{})}
	sv.skillsJobs[p] = job
	sv.logf("lane %s: cloning skills %s again", l.ID, skills.Short(p.Version()))
	home, hook := sv.cfg.Home, sv.beforeClone
	go func() {
		defer close(job.done)
		defer cancel()
		if hook != nil {
			hook(ctx)
		}
		// A stopped clone has no result.
		if err := skills.Ensure(ctx, home, p); ctx.Err() == nil {
			job.err = err
		}
	}()
	return true, nil
}

// sweepSkills drops the lanes that left the queue from the clones they
// waited on. A clone no lane waits on is forgotten at once, and stopped if it
// still runs, so its result never reaches a later launch.
func (sv *Supervisor) sweepSkills(queued []store.Lane) {
	in := map[string]bool{}
	for i := range queued {
		in[queued[i].ID] = true
	}
	for p, job := range sv.skillsJobs {
		for id := range job.lanes {
			if !in[id] {
				delete(job.lanes, id)
			}
		}
		if len(job.lanes) > 0 {
			continue
		}
		delete(sv.skillsJobs, p)
		select {
		case <-job.done:
		default:
			job.cancel()
			sv.skillsStopping = append(sv.skillsStopping, job)
		}
	}
	running := sv.skillsStopping[:0]
	for _, job := range sv.skillsStopping {
		select {
		case <-job.done:
		default:
			running = append(running, job)
		}
	}
	sv.skillsStopping = running
}

// stopSkills stops the clones and waits for them to end.
func (sv *Supervisor) stopSkills() {
	for _, job := range sv.skillsJobs {
		job.cancel()
		<-job.done
	}
	for _, job := range sv.skillsStopping {
		<-job.done
	}
}

func newUUID() string {
	b := make([]byte, 16)
	rand.Read(b)
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// poll checks live runs: a dead process becomes a run_exited event, handled
// after anything the worker reported before it died.
func (sv *Supervisor) poll() error {
	runs, err := store.UnendedRuns(sv.S.DB)
	if err != nil {
		return err
	}
	sv.syncBrokers(runs)
	now := sv.now()
	for i := range runs {
		r := &runs[i]
		if stuckLaunch(r) {
			if err := sv.retryStuck(r); err != nil {
				return err
			}
			continue
		}
		if r.Phase != store.PhaseLive {
			continue
		}
		if !proc.Alive(r.PID, r.PIDStart) {
			if _, _, err := store.InsertEvent(sv.S.DB, now, store.NewEvent{Source: "kernel", Type: "kernel.run_exited",
				LaneID: r.LaneID, RunID: r.ID, DedupKey: fmt.Sprintf("exited:%d", r.ID)}); err != nil {
				return err
			}
			continue
		}
		if err := sv.pollScreen(r, now); err != nil {
			return err
		}
		if err := sv.pollRing(r, now); err != nil {
			return err
		}
		if err := sv.pollBusy(r, now); err != nil {
			return err
		}
	}
	for id := range sv.busyRaised {
		if !slices.ContainsFunc(runs, func(r store.Run) bool { return r.ID == id }) {
			delete(sv.busyRaised, id)
		}
	}
	for id := range sv.screens {
		if !slices.ContainsFunc(runs, func(r store.Run) bool { return r.ID == id }) {
			delete(sv.screens, id)
		}
	}
	for id := range sv.fellBack {
		if !slices.ContainsFunc(runs, func(r store.Run) bool { return r.ID == id }) {
			delete(sv.fellBack, id)
		}
	}
	return nil
}

// pollBusy raises worker_stuck once for a busy-stale run (no hook for longer
// than BusyStale and no declared wait), in a repo with a judge, until rule 8's
// looks run out.
func (sv *Supervisor) pollBusy(r *store.Run, now int64) error {
	if r.Busy != adapter.HookBusy || r.WaitUntil > now || now-r.LastActivityAt <= sv.cfg.BusyStale ||
		r.JudgeLooks >= MaxJudgeLooks || sv.busyRaised[r.ID] == r.LastActivityAt {
		return nil
	}
	l, err := store.GetLane(sv.S.DB, r.LaneID)
	if err != nil {
		return err
	}
	if sv.busyRaised == nil {
		sv.busyRaised = map[int64]int64{}
	}
	sv.busyRaised[r.ID] = r.LastActivityAt
	if l.CurrentRunID != r.ID || l.State != string(lane.Running) || !sv.judging(l) {
		return nil
	}
	return sv.raiseDecision(sv.S.DB, l, r.ID, ClassWorkerStuck, "", fmt.Sprintf("busy:%d:%d", r.ID, r.LastActivityAt))
}

// screenRead is what pollScreen last saw on a run's screen.
type screenRead struct {
	at      int64
	state   string // the state it last recorded
	content string // ScreenContent of the last capture
}

const (
	// screenEvery spaces pollScreen's captures of one run, in seconds.
	screenEvery = 5
	// screenActivityEvery spaces the activity a busy, changing screen
	// records, which keeps busy-stale honest without a hook per capture.
	screenActivityEvery = 60
)

// pollScreen gives a run whose harness has no hooks the hooks its screen
// implies: busy or idle when the status row changes, and activity now and
// then while a busy screen's content keeps changing. These drive launch
// grace, idle checks and nudges as real hooks would. A screen that shows neither state
// (a dialog, or output that scrolled the row away) records nothing.
func (sv *Supervisor) pollScreen(r *store.Run, now int64) error {
	a := sv.adapterOf(r)
	sl, ok := a.(adapter.ScreenLiveness)
	if !ok || a.Caps().HookLiveness {
		return nil
	}
	if sv.screens == nil {
		sv.screens = map[int64]*screenRead{}
	}
	last := sv.screens[r.ID]
	if last == nil {
		// After a restart, what the run last recorded.
		last = &screenRead{state: r.Busy}
		sv.screens[r.ID] = last
	} else if now-last.at < screenEvery {
		return nil
	}
	screen := a.Capture(handleOf(r))
	content := sl.ScreenContent(screen)
	changed := content != last.content
	last.at, last.content = now, content
	kind := sl.ScreenState(screen)
	switch {
	case kind == "":
		return nil
	case kind != last.state:
	case kind == adapter.HookBusy && changed && now-r.LastActivityAt >= screenActivityEvery:
		kind = adapter.HookActivity
	default:
		return nil
	}
	if err := worker.Hook(sv.S, now, r.Token, kind, "screen", ""); err != nil && !errors.Is(err, worker.ErrStale) {
		return err
	}
	if kind != adapter.HookActivity {
		last.state = kind
	}
	return nil
}

// stuckLaunch reports whether r is a failed launch whose session survived
// the kill. Such a run is unended with its launch error as EndCause.
func stuckLaunch(r *store.Run) bool {
	return r.Phase == store.PhaseLaunching && r.EndCause != ""
}

// stuckRetryEvery spaces retryStuck's kills: each Exit can wait out
// ExitTimeout, and poll runs every tick.
const stuckRetryEvery = 60

// retryStuck kills a stuck launch's session again and, once it is gone, ends
// the run as the launch failure it was.
func (sv *Supervisor) retryStuck(r *store.Run) error {
	if last, ok := sv.stuckTried[r.ID]; ok && sv.now()-last < stuckRetryEvery {
		return nil
	}
	sv.triedStuck(r.ID)
	if sv.adapterOf(r).Exit(adapter.Handle{Backend: r.Backend, SessionName: r.SessionName, Token: r.Token}, sv.cfg.ExitTimeout) != nil {
		return nil // still there; poll tries again in a minute
	}
	l, err := store.GetLane(sv.S.DB, r.LaneID)
	if err != nil {
		return err
	}
	delete(sv.stuckTried, r.ID)
	sv.logf("lane %s: killed the session left by run %d's failed launch", l.ID, r.ID)
	return sv.S.Tx(func(tx *sql.Tx) error { return sv.runLost(tx, l, r, 0, r.EndCause, "") })
}

func (sv *Supervisor) triedStuck(id int64) {
	if sv.stuckTried == nil {
		sv.stuckTried = map[int64]int64{}
	}
	sv.stuckTried[id] = sv.now()
}

func (sv *Supervisor) handleKernel(ev *store.Event) (outcome, error) {
	switch ev.Type {
	case "kernel.run_exited":
		r, err := store.GetRun(sv.S.DB, ev.RunID)
		if err != nil {
			return outcome{}, err
		}
		if r.Phase == store.PhaseExited {
			return outcome{result: "run already ended"}, nil
		}
		// The process is gone; make sure its session is too, keeping its
		// screen first: why the harness exited is often only there.
		screen, saved := sv.checkScreen(r, ExitCapture)
		sv.keepChecked(r, ExitCapture, screen, saved)
		if err := sv.adapterOf(r).Exit(handleOf(r), sv.cfg.ExitTimeout); err != nil {
			return outcome{}, err
		}
		l, err := store.GetLane(sv.S.DB, r.LaneID)
		if err != nil {
			return outcome{}, err
		}
		cause := "harness process exited"
		if r.LastHook != "" {
			cause += " (last hook " + r.LastHook + ")"
		}
		return outcome{cause, func(tx *sql.Tx) error { return sv.runLost(tx, l, r, ev.ID, cause, exitTail(screen)) }}, nil

	case "kernel.ring":
		return sv.ring(ev)

	case "kernel.deliver":
		l, err := store.GetLane(sv.S.DB, ev.LaneID)
		if err != nil {
			return outcome{}, err
		}
		if l.State != string(lane.Verifying) {
			return outcome{}, reject("lane is %s, not verifying", l.State)
		}
		// A redriven delivery of an earlier run would check this run's work
		// against that run's claim.
		if ev.RunID != l.CurrentRunID {
			return outcome{}, reject("stale: for run %d; the lane's run is %d", ev.RunID, l.CurrentRunID)
		}
		var p deliverPayload
		if len(ev.Payload) > 0 {
			if err := json.Unmarshal(ev.Payload, &p); err != nil {
				return outcome{}, reject("bad payload: %v", err)
			}
		}
		st, ch, err := sv.appOf(l).Finish(sv.runCtx(), l,
			app.Completion{EventID: ev.ID, RunID: ev.RunID, NoChange: p.NoChange, Summary: p.Summary})
		return sv.taken(ev, l, st, ch, err)

	case "kernel.cleanup", "kernel.checked", "kernel.reviewed":
		// A review's result is read before its lane, so a bad one is refused
		// even once the lane is gone, rather than retried until dead.
		if ev.Type == "kernel.reviewed" {
			if err := json.Unmarshal(ev.Payload, &reviewedPayload{}); err != nil {
				return outcome{}, reject("bad payload: %v", err)
			}
		}
		l, err := store.GetLane(sv.S.DB, ev.LaneID)
		if err != nil {
			return outcome{}, err
		}
		st, ch, err := sv.appOf(l).Observe(sv.runCtx(), l, app.Event{Type: ev.Type, Stored: ev})
		return sv.taken(ev, l, st, ch, err)
	case "kernel.decide":
		return sv.decide(ev)
	case "kernel.judged":
		return sv.judged(ev)
	}
	return outcome{}, reject("unknown kernel event %q", ev.Type)
}

// handleTimer runs the stale ladder: launch grace, then idle nudges, then
// park. Busy without hooks is only shown as an overlay in status.
func (sv *Supervisor) handleTimer(ev *store.Event) (outcome, error) {
	if ev.Type == "timer.judge_deadline" {
		return sv.judgeDeadline(ev)
	}
	r, err := store.GetRun(sv.S.DB, ev.RunID)
	if errors.Is(err, store.ErrNotFound) {
		return outcome{}, reject("no run %d", ev.RunID)
	}
	if err != nil {
		return outcome{}, err
	}
	l, err := store.GetLane(sv.S.DB, r.LaneID)
	if err != nil {
		return outcome{}, err
	}
	if r.Phase == store.PhaseExited || l.CurrentRunID != r.ID || l.State != string(lane.Running) {
		return outcome{result: "run no longer current"}, nil
	}
	a, h := sv.adapterOf(r), handleOf(r)

	switch ev.Type {
	case "timer.launch_grace":
		if r.LastHookAt > 0 {
			return outcome{result: "hooks seen"}, nil
		}
		screen, saved := sv.checkScreen(r, GraceCapture)
		path := sv.keepChecked(r, GraceCapture, screen, saved)
		if err := a.Exit(h, sv.cfg.ExitTimeout); err != nil {
			return outcome{}, err
		}
		if reason, ok := loginScreen(a, screen); ok {
			return sv.loginFailed(l, r, ev.ID, reason, path), nil
		}
		cause := fmt.Sprintf("no hook within %ds of launch; %s", sv.cfg.LaunchGrace, savedTo(path))
		return outcome{cause, func(tx *sql.Tx) error { return sv.runLost(tx, l, r, ev.ID, cause, "") }}, nil

	case "timer.idle_check":
		var p struct {
			HookEvent int64 `json:"hook_event"`
		}
		json.Unmarshal(ev.Payload, &p)
		if why, still := sv.idleGuard(r, p.HookEvent); why != "" {
			return outcome{why, still}, nil
		}
		screen, saved, failed, err := sv.loginCheck(ev.ID, l, r)
		if err != nil || failed != nil {
			return deref(failed), err
		}
		// With a judge, the decision takes the ladder's next step (rule 8
		// bounds how often), so nothing goes out before it settles.
		if sv.judging(l) && r.JudgeLooks < MaxJudgeLooks {
			key, err := store.TimerKey(sv.S.DB, ev.DedupKey)
			if err != nil {
				return outcome{}, err
			}
			return outcome{"idle; held for the judge", func(tx *sql.Tx) error {
				return sv.raiseDecision(tx, l, r.ID, ClassWorkerStuck, "", key)
			}}, nil
		}
		return sv.idleLadder(ev.ID, l, r, p.HookEvent, screen, saved)
	}
	return outcome{}, reject("unknown timer %q", ev.Type)
}

// idleGuard is the idle check's guard: why the worker no longer counts as
// idle, or "". A declared wait re-arms the check.
func (sv *Supervisor) idleGuard(r *store.Run, hookEvent int64) (string, func(tx *sql.Tx) error) {
	if r.Busy != adapter.HookIdle || r.LastHookEvent != hookEvent {
		return "worker active again", nil
	}
	if r.WaitUntil > sv.now() {
		return "declared wait", func(tx *sql.Tx) error {
			return sv.armIdle(tx, r, hookEvent, r.WaitUntil, fmt.Sprintf("wait%d", r.WaitUntil))
		}
	}
	return "", nil
}

// loginCheck looks at an idle worker's screen before anything is sent to it:
// the hooks fire even when the harness only shows a login error. Only its
// foot counts: the error and status line sit there, while a login string
// higher up may be the worker's own output. failed is set when the worker
// can't log in; its session is stopped already.
func (sv *Supervisor) loginCheck(eventID int64, l *store.Lane, r *store.Run) (screen, saved string, failed *outcome, err error) {
	a := sv.adapterOf(r)
	screen, saved = sv.checkScreen(r, ExitCapture)
	if reason, ok := loginScreen(a, ScreenTail(screen, 8)); ok {
		path := sv.keepChecked(r, ExitCapture, screen, saved)
		if err := a.Exit(handleOf(r), sv.cfg.ExitTimeout); err != nil {
			return "", "", nil, err
		}
		o := sv.loginFailed(l, r, eventID, reason, path)
		return "", "", &o, nil
	}
	return screen, saved, nil, nil
}

func deref(o *outcome) outcome {
	if o == nil {
		return outcome{}
	}
	return *o
}

// idleLadder takes an idle worker one step up the stale ladder: a nudge
// while it has nudges left, then park. screen is what loginCheck captured.
func (sv *Supervisor) idleLadder(eventID int64, l *store.Lane, r *store.Run, hookEvent int64, screen, saved string) (outcome, error) {
	a, h := sv.adapterOf(r), handleOf(r)
	if r.Nudges < sv.cfg.MaxNudges {
		if err := a.Send(h, sv.nudgeText(l)); err != nil {
			return outcome{}, err
		}
		return outcome{"nudged", func(tx *sql.Tx) error {
			r.Nudges++
			if err := store.SaveRun(tx, r); err != nil {
				return err
			}
			if err := sv.armIdle(tx, r, hookEvent, sv.now()+sv.cfg.IdleAfter, strconv.Itoa(r.Nudges)); err != nil {
				return err
			}
			return sv.audit(tx, l, r.ID, eventID, "nudge", fmt.Sprintf("%d of %d", r.Nudges, sv.cfg.MaxNudges))
		}}, nil
	}
	path := sv.keepChecked(r, ExitCapture, screen, saved)
	if err := a.Exit(h, sv.cfg.ExitTimeout); err != nil {
		return outcome{}, err
	}
	cause := fmt.Sprintf("idle without reporting after %d nudges", r.Nudges)
	if reason, ok := stallScreen(a, ScreenTail(screen, 8), sv.stopError(hookEvent)); ok {
		cause = fmt.Sprintf("%s (idle after %d nudges)", reason, r.Nudges)
	}
	return outcome{"parked: " + cause, func(tx *sql.Tx) error {
		if err := sv.endRun(tx, r, cause); err != nil {
			return err
		}
		l.OutcomeReason = cause
		return sv.move(tx, l, lane.StalePark, lane.Kernel, eventID, r.ID, cause+"; "+savedTo(path))
	}}, nil
}

// loginFailed fails a lane whose worker cannot log in: relaunching or nudging
// it would only meet the same screen.
func (sv *Supervisor) loginFailed(l *store.Lane, r *store.Run, eventID int64, reason, path string) outcome {
	return outcome{"failed: " + reason, func(tx *sql.Tx) error {
		if err := sv.endRun(tx, r, reason); err != nil {
			return err
		}
		l.OutcomeReason = reason
		return sv.move(tx, l, lane.HarnessFailed, lane.Kernel, eventID, r.ID, reason+"; "+savedTo(path))
	}}
}

// armIdle schedules an idle check tied to the idle hook event that started it,
// so any later hook makes it a no-op.
func (sv *Supervisor) armIdle(q store.Q, r *store.Run, hookEvent, at int64, suffix string) error {
	key := fmt.Sprintf("idle:%d:%d", r.ID, hookEvent)
	if suffix != "" {
		key += ":" + suffix
	}
	return store.ArmTimer(q, sv.now(), store.NewTimer{FireAt: at, Type: "idle_check", LaneID: r.LaneID, RunID: r.ID,
		Payload: map[string]int64{"hook_event": hookEvent}, DedupKey: key})
}

// hasLiveness reports whether the kernel learns when a's workers are busy or
// idle, from hooks or from the screen. Without it there is no launch grace,
// idle check or nudge, and the doorbell rings even before the first turn.
func hasLiveness(a adapter.Adapter) bool {
	if a.Caps().HookLiveness {
		return true
	}
	_, ok := a.(adapter.ScreenLiveness)
	return ok
}
