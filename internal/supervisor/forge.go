package supervisor

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/venkata91/agent-kernel/internal/devlane"
	"github.com/venkata91/agent-kernel/internal/lane"
	"github.com/venkata91/agent-kernel/internal/store"
)

// The forge poller reads each delivered lane's PR, in repos that turn it on,
// and raises decisions from what it sees. It only reads the forge, calls no
// model, and moves no lane; see docs/checks-and-review.md.

// SourceForge marks a decision the forge poller raised.
const SourceForge = "forge"

const (
	forgeParallel   = 2 // PR reads at once
	forgeTimeout    = 2 * time.Minute
	forgeMaxBackoff = 30 * 60 // seconds between reads of a PR that keeps failing
	forgeHoldMin    = 5 * 60  // first pause on a rate limit, doubling
	forgeHoldMax    = 60 * 60
)

type forgeJob struct {
	prURL  string
	cancel context.CancelFunc
	done   chan struct{}
	st     *devlane.PRStatus // set before done closes
	err    error
}

func (j *forgeJob) ended() bool {
	select {
	case <-j.done:
		return true
	default:
		return false
	}
}

// forgeOn reports whether l's repo turns the poller on.
func (sv *Supervisor) forgeOn(l *store.Lane) bool {
	rc, err := devlane.LoadRepoConfig(sv.cfg.Home, l.Repo)
	if err != nil {
		sv.logf("lane %s: no forge reads: %v", l.ID, err)
	}
	return err == nil && rc.Judge != nil && rc.Judge.Forge
}

// pollForge takes the results of PR reads that ended and starts the reads
// that are due. A forge that can't read PRs polls nothing.
func (sv *Supervisor) pollForge() error {
	w, ok := sv.cfg.Forge.(devlane.PRWatcher)
	if !ok {
		return nil
	}
	for _, id := range slices.Sorted(maps.Keys(sv.forgeJobs)) {
		job := sv.forgeJobs[id]
		if !job.ended() {
			continue
		}
		delete(sv.forgeJobs, id)
		if sv.runCtx().Err() != nil {
			continue // stopping: the read was cut short
		}
		if err := sv.forgeRead(id, job); err != nil {
			return err
		}
	}
	now := sv.now()
	if now < sv.forgeHold || sv.runCtx().Err() != nil || len(sv.forgeJobs) >= forgeParallel {
		return nil
	}
	lanes, err := store.ForgeDue(sv.S.DB, now)
	if err != nil {
		return err
	}
	on := map[string]bool{} // by repo
	for i := range lanes {
		l := &lanes[i]
		if len(sv.forgeJobs) >= forgeParallel {
			break
		}
		if sv.forgeJobs[l.ID] != nil || sv.forgeSkip[l.ID] > now {
			continue
		}
		yes, seen := on[l.Repo]
		if !seen {
			yes = sv.forgeOn(l)
			on[l.Repo] = yes
		}
		if !yes {
			// Asked again later, so turning the switch on needs no restart.
			sv.forgeSkip[l.ID] = now + sv.cfg.ForgeEvery
			continue
		}
		sv.startForge(w, l)
	}
	return nil
}

func (sv *Supervisor) startForge(w devlane.PRWatcher, l *store.Lane) {
	ctx, cancel := context.WithTimeout(sv.runCtx(), forgeTimeout)
	job := &forgeJob{prURL: l.PRURL, cancel: cancel, done: make(chan struct{})}
	sv.forgeJobs[l.ID] = job
	dir := l.Repo
	go func() {
		defer close(job.done)
		defer cancel()
		job.st, job.err = w.PRStatus(ctx, dir, job.prURL)
	}()
}

// stopForge stops the PR reads and waits for them to end.
func (sv *Supervisor) stopForge() {
	for _, job := range sv.forgeJobs {
		job.cancel()
		<-job.done
	}
}

// forgeRead records a read of lane laneID's PR and raises what it shows.
func (sv *Supervisor) forgeRead(laneID string, job *forgeJob) error {
	now := sv.now()
	switch {
	case errors.Is(job.err, devlane.ErrRateLimited) && now >= sv.forgeHold:
		// Reads that hit the same limit together pause once, not once each.
		sv.forgeHoldFor = min(max(sv.forgeHoldFor*2, forgeHoldMin), forgeHoldMax)
		sv.forgeHold = now + sv.forgeHoldFor
		sv.logf("forge rate limit: no PR reads for %ds", sv.forgeHoldFor)
	case job.err == nil:
		sv.forgeHoldFor = 0
	}
	return sv.S.Tx(func(tx *sql.Tx) error {
		l, err := store.GetLane(tx, laneID)
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		if err != nil || l.PRURL != job.prURL {
			return err // a new PR is due a read of its own
		}
		f, err := store.GetForgePR(tx, l.ID)
		if errors.Is(err, store.ErrNotFound) || err == nil && f.PRURL != l.PRURL {
			f, err = &store.ForgePR{LaneID: l.ID, PRURL: l.PRURL}, nil
		}
		if err != nil {
			return err
		}
		f.PolledAt = now
		if job.err != nil {
			f.LastError = clipLine(job.err.Error(), 400)
			if errors.Is(job.err, devlane.ErrRateLimited) {
				// Not this PR's fault: it waits out the hold like every other.
				f.NextAt = sv.forgeHold
				return store.SaveForgePR(tx, f)
			}
			f.Failures++
			f.NextAt = now + min(sv.cfg.ForgeEvery<<min(f.Failures, 10), max(forgeMaxBackoff, sv.cfg.ForgeEvery))
			sv.logf("lane %s: reading %s failed (%d in a row): %v", l.ID, l.PRURL, f.Failures, job.err)
			return store.SaveForgePR(tx, f)
		}
		st := job.st
		// Unknown changes nothing: a mergeable GitHub is still working out
		// keeps the last answer for the same head and base.
		if prev := DecodePRStatus(f.Status); st.Mergeable == nil && prev != nil && prev.Head == st.Head &&
			prev.BaseSHA == st.BaseSHA {
			st.Mergeable = prev.Mergeable
		}
		b, err := json.Marshal(st)
		if err != nil {
			return err
		}
		f.Status, f.ReadAt, f.Failures, f.LastError = string(b), now, 0, ""
		f.NextAt, f.Finished = now+sv.cfg.ForgeEvery, st.State != "OPEN"
		if err := store.SaveForgePR(tx, f); err != nil {
			return err
		}
		if f.Finished {
			return sv.audit(tx, l, 0, 0, "forge_done", fmt.Sprintf("%s is %s; the kernel stops reading it", l.PRURL,
				strings.ToLower(st.State)))
		}
		return sv.raiseForge(tx, l, st)
	})
}

// DecodePRStatus reads a stored PR read, or nil for none.
func DecodePRStatus(s string) *devlane.PRStatus {
	var st devlane.PRStatus
	if s == "" || json.Unmarshal([]byte(s), &st) != nil {
		return nil
	}
	return &st
}

// DeliveredHead is the commit the kernel last pushed for lane id, or "".
func DeliveredHead(q store.Q, id string) (string, error) {
	effs, err := store.LaneEffects(q, id)
	if err != nil {
		return "", err
	}
	for i := len(effs) - 1; i >= 0; i-- {
		if e := effs[i]; e.Kind == "push" && e.Status == "done" {
			return e.ExternalID, nil
		}
	}
	return "", nil
}

// prFacts is what a PR read says about the lane's delivery.
type prFacts struct {
	// matches: the PR is at the head the kernel delivered, from the lane's
	// branch into its base.
	matches bool
	// pushFails are the failed push runs of the lane's branch on the head;
	// other names every other failing workflow run, check run and status. A
	// pull_request run counts only if GitHub lists this PR, into the lane's
	// base, among the open PRs at its head.
	pushFails []devlane.CIRun
	other     []string
	green     bool
	// changesAsked: an author's latest deciding review requests changes.
	changesAsked bool
}

func (f prFacts) failing() bool { return len(f.pushFails)+len(f.other) > 0 }

// failNames names every failing check, push runs first.
func (f prFacts) failNames() []string {
	var out []string
	for _, r := range f.pushFails {
		out = append(out, r.Name)
	}
	return append(out, f.other...)
}

func factsOf(st *devlane.PRStatus, l *store.Lane, head string) prFacts {
	f := prFacts{matches: st.State == "OPEN" && head != "" && st.Head == head && st.Base == l.BaseBranch &&
		st.Branch == l.Branch}
	_, _, prNum, _ := devlane.ParsePRURL(l.PRURL)
	ours := devlane.RunPR{Number: prNum, Base: l.BaseBranch}
	pushPassed, prPassed, pending := false, false, false
	for _, r := range st.Runs {
		push := r.Event == "push" && r.Branch == l.Branch
		// GitHub lists every open PR at the run's head, not the one that
		// started it, so only a run listing this PR alone can make it green.
		pr := r.Event == "pull_request" && slices.Contains(r.PRs, ours)
		mine := pr && len(r.PRs) == 1
		switch {
		case r.Event == "pull_request" && !pr: // another PR's or base's run says nothing of this one
		case r.Result == devlane.CIFail && push:
			f.pushFails = append(f.pushFails, r)
		case r.Result == devlane.CIFail:
			f.other = append(f.other, r.Name)
		case r.Result == devlane.CIPending, (push || pr) && r.Result != devlane.CIPass:
			pending = true
		case r.Result == devlane.CIPass && push:
			pushPassed = true
		case r.Result == devlane.CIPass && mine:
			prPassed = true
		}
	}
	passed := map[string][]devlane.CICheck{}
	for _, c := range st.Checks {
		if c.Result == devlane.CIPass {
			passed[c.Name] = append(passed[c.Name], c)
		}
		// A workflow run already counts its jobs' check runs.
		if c.App == devlane.ActionsApp {
			continue
		}
		switch c.Result {
		case devlane.CIFail:
			f.other = append(f.other, c.Name)
		case devlane.CIPending:
			pending = true
		}
	}
	required, pinned := st.RequiredKnown, false
	for _, r := range st.Required {
		ok := false
		for _, c := range passed[r.Context] {
			if r.AppID <= 0 || c.AppID == r.AppID {
				ok = true
			}
		}
		required = required && ok
		// A check any source may post can't be what makes a head green.
		pinned = pinned || ok && r.AppID > 0
	}
	latest := map[string]string{}
	for _, r := range st.Reviews {
		switch r.State {
		case "APPROVED", "CHANGES_REQUESTED", "DISMISSED":
			latest[r.Author] = r.State
		}
	}
	for _, s := range latest {
		f.changesAsked = f.changesAsked || s == "CHANGES_REQUESTED"
	}
	f.green = f.matches && st.Mergeable != nil && *st.Mergeable && !f.failing() && !pending && required &&
		(pushPassed || prPassed || pinned)
	return f
}

// counted reports whether a forge review raises review_done: a changes
// request, or a review that says something, from anyone but the PR's author.
// The author's thread replies are reviews too, and the PR's author is the
// user, whose own words need no item.
func counted(r devlane.PRReview, prAuthor string) bool {
	if prAuthor != "" && r.Author == prAuthor {
		return false
	}
	switch r.State {
	case "CHANGES_REQUESTED":
		return true
	case "APPROVED", "COMMENTED":
		return r.Body != "" || len(r.Comments) > 0
	}
	return false
}

// raiseForge raises the decisions a read of l's open PR shows. Each has an
// occurrence from what was seen, so the next read raises it again only if
// something changed. CI and conflicts count only for a done or closed lane,
// and forge reviews also for a failed one.
func (sv *Supervisor) raiseForge(q store.Q, l *store.Lane, st *devlane.PRStatus) error {
	s := lane.State(l.State)
	if s != lane.Done && s != lane.Closed && s != lane.Failed {
		return nil
	}
	head, err := DeliveredHead(q, l.ID)
	if err != nil {
		return err
	}
	raise := func(class, subject, occurrence string) error {
		return sv.raise(q, l, 0, decidePayload{Class: class, Source: SourceForge, PRURL: l.PRURL, Head: subject,
			Occurrence: occurrence})
	}
	if s != lane.Failed && head != "" {
		f := factsOf(st, l, head)
		r10 := "r10:" + st.Head + ":" + head
		conflict := st.Mergeable != nil && !*st.Mergeable
		switch {
		case !f.matches:
			// Rule 10: not what the kernel delivered, so it goes to the captain.
			if f.failing() {
				if err := raise(ClassCIRed, st.Head, r10); err != nil {
					return err
				}
			}
			if conflict {
				if err := raise(ClassMergeConflict, st.Head, r10); err != nil {
					return err
				}
			}
		default:
			for _, r := range f.pushFails {
				if err := raise(ClassCIRed, head, fmt.Sprintf("%s:%d:%d", head, r.ID, r.Attempt)); err != nil {
					return err
				}
			}
			if len(f.other) > 0 {
				if err := raise(ClassCIRed, head, r10); err != nil {
					return err
				}
			}
			if conflict {
				if err := raise(ClassMergeConflict, head, head); err != nil {
					return err
				}
			}
			if f.green && !f.changesAsked {
				if err := raise(ClassCIGreen, head, head); err != nil {
					return err
				}
			}
		}
	}
	for _, r := range st.Reviews {
		if counted(r, st.Author) {
			if err := raise(ClassReviewDone, r.CommitID, fmt.Sprintf("forge:%d", r.ID)); err != nil {
				return err
			}
		}
	}
	return nil
}

// forgeRule is the rule tier for the poller's decisions. Until a model tier
// exists, everything but a green head goes to the captain.
func (sv *Supervisor) forgeRule(d decision) (store.Verdict, error) {
	p := d.p
	v := store.Verdict{Action: "escalate", Confidence: "high", Status: store.VerdictApplied}
	sentOn := false
	if p.Class == ClassCIGreen && d.l.ProceedVerdict != 0 {
		pv, err := store.GetVerdict(sv.S.DB, d.l.ProceedVerdict)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return v, err
		}
		sentOn = err == nil && pv.SubjectHead == p.Head
	}
	switch {
	case sentOn:
		v.Status = store.VerdictEscalated
		v.Reason = fmt.Sprintf("a judge sent this head on over a blocking finding (verdict %d), so the rule tier "+
			"doesn't recommend merging it", d.l.ProceedVerdict)
	case p.Class == ClassCIGreen:
		v.Action = "recommend_merge"
		v.Reason = "CI is green on the delivered head, the PR merges cleanly and no changes request is outstanding; " +
			"the captain merges"
	case strings.HasPrefix(p.Occurrence, "r10:"):
		v.Reason = "rule 10: the PR doesn't match the kernel's delivery, or the failing check isn't a push run on " +
			"the delivered head"
	case p.Class == ClassReviewDone:
		v.Reason = "a forge review goes to the captain; the kernel doesn't send it to a worker yet"
	default:
		v.Status = store.VerdictEscalated
		v.Reason = "no tier decides this yet, so it goes to the captain"
	}
	return v, nil
}

// JudgeItem is an attention item from a verdict: Lead is the kernel's words,
// Words text from the forge (check names, a review), which is data.
type JudgeItem struct {
	Verdict store.Verdict
	Lead    string
	Words   string
}

// forgeItems works out the poller's attention items from its verdicts and
// each PR's latest read, as dead items are worked out from events: an item
// shows while what it's about still holds.
func forgeItems(s *store.Store, views []LaneView) ([]AttentionItem, error) {
	vs, err := store.ForgeVerdicts(s.DB)
	if err != nil || len(vs) == 0 {
		return nil, err
	}
	prs, err := store.OpenForgePRs(s.DB)
	if err != nil {
		return nil, err
	}
	byID := map[string]*LaneView{}
	for i := range views {
		byID[views[i].ID] = &views[i]
	}
	type read struct {
		st   *devlane.PRStatus
		head string
	}
	reads := map[string]*read{}
	var items []AttentionItem
	for _, v := range vs {
		lv, f := byID[v.LaneID], prs[v.LaneID]
		if lv == nil || f == nil || f.PRURL != lv.PRURL {
			continue
		}
		r := reads[v.LaneID]
		if r == nil {
			head, err := DeliveredHead(s.DB, v.LaneID)
			if err != nil {
				return nil, err
			}
			r = &read{DecodePRStatus(f.Status), head}
			reads[v.LaneID] = r
		}
		if r.st == nil {
			continue
		}
		if it, kind, ok := judgeItem(v, &lv.Lane, r.st, r.head); ok {
			items = append(items, AttentionItem{Key: fmt.Sprintf("%s:%d", kind, v.ID), Kind: kind, Lane: lv, Judge: it})
		}
	}
	return items, nil
}

// judgeItem is verdict v's item on the latest read st, if it shows.
func judgeItem(v store.Verdict, l *store.Lane, st *devlane.PRStatus, head string) (*JudgeItem, string, bool) {
	s := lane.State(l.State)
	if st.State != "OPEN" || s != lane.Done && s != lane.Closed && s != lane.Failed {
		return nil, "", false
	}
	f := factsOf(st, l, head)
	conflict := st.Mergeable != nil && !*st.Mergeable
	it := &JudgeItem{Verdict: v}
	occ := v.SubjectOccurrence
	switch {
	case v.Class == ClassReviewDone:
		var id int64
		if _, err := fmt.Sscanf(occ, "forge:%d", &id); err != nil {
			return nil, "", false
		}
		i := slices.IndexFunc(st.Reviews, func(r devlane.PRReview) bool { return r.ID == id })
		if i < 0 || st.Reviews[i].State == "DISMISSED" {
			return nil, "", false
		}
		r := st.Reviews[i]
		// A reviewer's later review answers this one, or shows as its own item,
		// so each reviewer has one comment item at most, plus an outstanding
		// changes request. That stays until they approve or ask again, since it
		// keeps the PR from green.
		for _, later := range st.Reviews[i+1:] {
			if later.Author != r.Author {
				continue
			}
			if later.State == "APPROVED" || later.State == "CHANGES_REQUESTED" ||
				r.State != "CHANGES_REQUESTED" && counted(later, st.Author) {
				return nil, "", false
			}
		}
		it.Lead, it.Words = reviewLead(r, l.PRURL), reviewWords(r)
	case s == lane.Failed:
		return nil, "", false
	case strings.HasPrefix(occ, "r10:"):
		prHead, laneHead, _ := strings.Cut(strings.TrimPrefix(occ, "r10:"), ":")
		if laneHead != head || st.Head != prHead || prHead != laneHead && f.matches {
			return nil, "", false
		}
		where := "the delivered head " + short(head)
		if prHead != laneHead {
			where = fmt.Sprintf("PR head %s, which isn't the head the kernel delivered (%s)", short(prHead), short(head))
		}
		switch v.Class {
		case ClassCIRed:
			if !f.failing() {
				return nil, "", false
			}
			it.Lead = "checks fail on " + where
			if prHead == laneHead {
				it.Lead = "checks other than the branch's push runs fail on " + where
			}
			it.Words = strings.Join(f.failNames(), "; ")
		case ClassMergeConflict:
			if !conflict {
				return nil, "", false
			}
			it.Lead = fmt.Sprintf("the PR no longer merges cleanly into %s, at %s", l.BaseBranch, where)
		default:
			return nil, "", false
		}
	case !f.matches || head == "":
		return nil, "", false
	case v.Class == ClassCIRed:
		var h string
		var id int64
		var attempt int
		parts := strings.Split(occ, ":")
		if len(parts) != 3 {
			return nil, "", false
		}
		h = parts[0]
		fmt.Sscanf(parts[1]+" "+parts[2], "%d %d", &id, &attempt)
		i := slices.IndexFunc(f.pushFails, func(r devlane.CIRun) bool { return r.ID == id && r.Attempt == attempt })
		if h != head || i < 0 {
			return nil, "", false
		}
		it.Lead = fmt.Sprintf("workflow run %d (attempt %d) failed on the delivered head %s", id, attempt, short(head))
		it.Words = f.pushFails[i].Name
	case v.Class == ClassMergeConflict:
		if occ != head || !conflict {
			return nil, "", false
		}
		it.Lead = fmt.Sprintf("the PR no longer merges cleanly into %s, at the delivered head %s", l.BaseBranch,
			short(head))
	case v.Class == ClassCIGreen:
		if occ != head || v.Status != store.VerdictApplied || f.failing() || conflict || f.changesAsked {
			return nil, "", false
		}
		it.Lead = fmt.Sprintf("CI is green on the delivered head %s, the PR merges cleanly into %s and no changes "+
			"request is outstanding", short(head), l.BaseBranch)
		return it, AttnMergeReady, true
	default:
		return nil, "", false
	}
	return it, AttnJudge, true
}

func reviewLead(r devlane.PRReview, prURL string) string {
	what := "a review"
	switch r.State {
	case "CHANGES_REQUESTED":
		what = "a review requesting changes"
	case "APPROVED":
		what = "an approving review with comments"
	case "COMMENTED":
		what = "a review comment"
	}
	return fmt.Sprintf("%s on %s (review %d)", what, prURL, r.ID)
}

// reviewWords is a forge review as one quotable text: who wrote it, its body
// and its inline comments.
func reviewWords(r devlane.PRReview) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s", firstNonEmpty(r.Author, "(unknown author)"))
	if r.Body != "" {
		fmt.Fprintf(&b, ": %s", clipLine(r.Body, 400))
	}
	for i, c := range r.Comments {
		if i == 5 {
			fmt.Fprintf(&b, "\n(%d more inline comments)", len(r.Comments)-i)
			break
		}
		fmt.Fprintf(&b, "\n%s:%d: %s", c.Path, c.Line, clipLine(c.Body, 200))
	}
	return b.String()
}

func short(sha string) string {
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}

// ForgeText says in one line what the poller last read of l's PR, or "" when
// it hasn't read it.
func ForgeText(q store.Q, l *store.Lane, now int64) (string, error) {
	f, err := store.GetForgePR(q, l.ID)
	if errors.Is(err, store.ErrNotFound) || err == nil && f.PRURL != l.PRURL {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	st := DecodePRStatus(f.Status)
	var b strings.Builder
	if st == nil {
		b.WriteString("not read yet")
	} else {
		fmt.Fprintf(&b, "%s at %s", strings.ToLower(st.State), short(st.Head))
		if st.State == "OPEN" {
			head, err := DeliveredHead(q, l.ID)
			if err != nil {
				return "", err
			}
			fx := factsOf(st, l, head)
			switch {
			case !fx.matches:
				b.WriteString(", not the kernel's delivery")
			case fx.green:
				b.WriteString(", green")
			case fx.failing():
				fmt.Fprintf(&b, ", %d failing check(s)", len(fx.failNames()))
			default: // pending, or a run skipped, cancelled or shared with another PR
				b.WriteString(", not green yet")
			}
			switch {
			case st.Mergeable == nil:
				b.WriteString(", mergeability unknown")
			case *st.Mergeable:
				b.WriteString(", merges cleanly")
			default:
				b.WriteString(", conflicts with its base")
			}
			if fx.changesAsked {
				b.WriteString(", changes requested")
			}
		}
		fmt.Fprintf(&b, "; read %ds ago", now-f.ReadAt)
	}
	if f.LastError != "" {
		fmt.Fprintf(&b, "; the last %d read(s) failed: %s", f.Failures, f.LastError)
	}
	return b.String(), nil
}
