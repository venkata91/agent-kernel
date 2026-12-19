// Package supervisor is the kernel's control plane. It holds the leader lock,
// is the only writer of lanes, runs, timers, effects and decisions, and acts
// only on events. It never calls a model.
package supervisor

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/venkata91/agent-kernel/internal/adapter"
	"github.com/venkata91/agent-kernel/internal/app"
	"github.com/venkata91/agent-kernel/internal/devlane"
	"github.com/venkata91/agent-kernel/internal/lane"
	"github.com/venkata91/agent-kernel/internal/lock"
	"github.com/venkata91/agent-kernel/internal/proc"
	"github.com/venkata91/agent-kernel/internal/session"
	"github.com/venkata91/agent-kernel/internal/skills"
	"github.com/venkata91/agent-kernel/internal/store"
	"github.com/venkata91/agent-kernel/internal/worker"
)

type Config struct {
	Home    string          // holds ak.db, leader.lock, worktrees/ and runs/
	AKBin   string          // the ak binary, for hooks and the worker MCP server
	Adapter adapter.Adapter // for lanes that name no harness
	// Harnesses are the other adapters a lane can name.
	Harnesses []adapter.Adapter
	Forge     devlane.Forge
	Clock     func() int64 // unix seconds
	Log       *log.Logger
	Backend   string // session backend name, recorded on each run

	MaxLive int // lanes running at once
	// PrepWait is how long one launch pass waits for worktrees being made
	// before the tick moves on. A lane whose worktree isn't ready launches
	// on a later tick.
	PrepWait time.Duration
	// PrepTimeout bounds one lane's worktree prep: its fetches and checkout.
	// One that runs past it fails the lane, which a retry prepares again.
	PrepTimeout      time.Duration
	LaunchGrace      int64 // seconds a launch may go without any hook
	IdleAfter        int64 // seconds idle before a nudge
	JudgeIdleAfter   int64 // IdleAfter for a judge run's first nudge
	MaxNudges        int
	RingEvery        int64 // seconds between doorbells for an unread captain message
	MaxRings         int   // doorbells before an unread message goes to the captain
	BusyStale        int64 // seconds busy without hooks before the status overlay
	MaxRelaunches    int
	RelaunchBackoff  int64 // seconds before the first relaunch, doubling after
	MaxVerifyRejects int
	MaxAttempts      int   // event attempts before it goes dead
	Visibility       int64 // event claim visibility timeout, seconds
	ExitTimeout      time.Duration
	// DeliverTimeout bounds one delivery's git and gh calls, and a cleanup's
	// landed check. Open refuses one at or above Visibility, so a claim outlives
	// its handler.
	DeliverTimeout  time.Duration
	AllowUnverified bool // launch harness versions outside the verified range

	// NotifyCmd, when set, runs through /bin/sh at most once per new
	// attention item with the item as JSON on stdin, for at most
	// NotifyTimeout. Items still queued when the process dies are not sent.
	NotifyCmd     string
	NotifyTimeout time.Duration

	// ForgeEvery is seconds between reads of a delivered lane's PR, in repos
	// that turn the forge poller on.
	ForgeEvery int64
	// FollowEvery is seconds between reads of a PR the kernel follows.
	FollowEvery int64

	// Board, if set, is where ak board mirrors live tmux runs: a session on
	// the user's own tmux server. Only a tmux supervisor keeps it.
	Board *session.Board

	// CheckAccount checks a submit event's repo account, for a client
	// from before the check; it defaults to CheckAccount with the gh
	// UseAccounts set.
	CheckAccount func(store.Q, Command) error
}

// DefaultMaxLive is how many lanes run at once when nothing sets the cap.
const DefaultMaxLive = 20

// DefaultPrepTimeout leaves room to fetch and check out a big repo.
const DefaultPrepTimeout = 10 * time.Minute

func (c *Config) defaults() {
	def := func(p *int64, v int64) {
		if *p == 0 {
			*p = v
		}
	}
	defInt := func(p *int, v int) {
		if *p == 0 {
			*p = v
		}
	}
	def(&c.LaunchGrace, 120)
	def(&c.IdleAfter, 60)
	def(&c.JudgeIdleAfter, 5)
	def(&c.BusyStale, 30*60)
	def(&c.Visibility, 600)
	def(&c.RelaunchBackoff, 30)
	def(&c.RingEvery, 120)
	def(&c.ForgeEvery, 300)
	def(&c.FollowEvery, 180)
	defInt(&c.MaxLive, DefaultMaxLive)
	defInt(&c.MaxNudges, 2)
	defInt(&c.MaxRings, 3)
	defInt(&c.MaxRelaunches, 2)
	defInt(&c.MaxVerifyRejects, 2)
	defInt(&c.MaxAttempts, 5)
	if c.ExitTimeout == 0 {
		c.ExitTimeout = 10 * time.Second
	}
	if c.PrepWait == 0 {
		c.PrepWait = time.Second
	}
	if c.PrepTimeout == 0 {
		c.PrepTimeout = DefaultPrepTimeout
	}
	if c.DeliverTimeout == 0 {
		c.DeliverTimeout = 5 * time.Minute
	}
	if c.CheckAccount == nil {
		c.CheckAccount = func(q store.Q, cmd Command) error { return CheckAccount(q, devlane.AccountsGH(), cmd) }
	}
	if c.NotifyTimeout == 0 {
		c.NotifyTimeout = 10 * time.Second
	}
	if c.Clock == nil {
		c.Clock = func() int64 { return time.Now().Unix() }
	}
	if c.Log == nil {
		c.Log = log.New(os.Stderr, "ak: ", log.LstdFlags)
	}
	if c.Forge == nil {
		c.Forge = devlane.GH{}
	}
}

func DBPath(home string) string   { return filepath.Join(home, "ak.db") }
func LockPath(home string) string { return filepath.Join(home, "leader.lock") }

type Supervisor struct {
	cfg      Config
	defaults launchDefaults
	S        *store.Store
	lock     *lock.Lock
	epoch    int64
	owner    string
	notify   *notifier
	// ctx is Run's: when it ends (Ctrl-C on a foreground supervisor), a
	// delivery's git and gh calls stop rather than wait out their deadline.
	// Those run in their own process group, so the terminal's signal misses them.
	ctx context.Context

	// stuckTried is when retryStuck last tried each stuck launch's kill.
	stuckTried map[int64]int64
	// screens is what pollScreen last read for each run whose harness has
	// no hooks.
	screens map[int64]*screenRead
	// fellBack is the runs adapterOf has logged as having no adapter here.
	fellBack map[int64]bool
	// busyRaised is the last activity pollBusy raised worker_stuck for, by run.
	busyRaised map[int64]int64

	checksMu sync.Mutex
	checks   map[string]*checkJob // by lane id
	// deliveries is touched only by the tick (and Close after it).
	deliveries map[int64]*deliverJob // by kernel.deliver event id
	// beforePush, if set, runs in a delivery job just before it pushes; tests
	// stall it there.
	beforePush func(ctx context.Context, laneID string)
	// beforeClone, if set, runs in a skills clone job before it clones; tests
	// stall it there.
	beforeClone func(ctx context.Context)
	skillsJobs  map[skills.Pin]*skillsJob // skills clones, by version; touched only by the tick
	// skillsStopping holds cancelled clones until they end, so Close can wait
	// for them. Their results are dropped.
	skillsStopping []*skillsJob

	// preps are worktrees being made for queued lanes, by lane id; touched
	// only by the tick (and Close after it). prepUntil is when the current
	// launch pass stops waiting for them.
	preps        map[string]*prepJob
	prepUntil    time.Time
	originChecks map[originCheckKey]originCheck
	// beforePrep, if set, runs in a prep job before it touches git; tests
	// stall it there.
	beforePrep func(ctx context.Context, laneID string)

	brokers      map[string]*worker.Broker // by run token
	brokerFailed map[string]bool           // runs whose broker failed to start, logged once

	prRenameLogs sync.Map // [3]string{lane id, recorded URL, returned URL}, shared by PR readers

	// The forge poller's state, touched only by the tick (and Close after it).
	forgeJobs    map[string]*forgeJob // PR reads running, by lane id
	forgeSkip    map[string]int64     // lanes whose repo has the poller off, until when
	forgeHold    int64                // no reads before this, after a rate limit
	forgeHoldFor int64
	forgeLogins  map[string]string // the login gh posts replies as, by host and repo account

	board *boardSync // nil when this supervisor keeps no board
}

func (sv *Supervisor) runCtx() context.Context {
	if sv.ctx == nil {
		return context.Background()
	}
	return sv.ctx
}

// ErrNotLeader means this process lost the leader lock or a newer supervisor
// bumped the epoch. The process must stop writing and exit.
var ErrNotLeader = errors.New("no longer the leader")

// Open takes the leader lock, bumps the leader epoch and reconciles runs with
// live sessions. Without the lock it refuses to start.
func Open(cfg Config) (*Supervisor, error) {
	cfg.defaults()
	if cfg.DeliverTimeout >= time.Duration(cfg.Visibility)*time.Second {
		return nil, fmt.Errorf("deliver timeout %v must be under the %ds claim visibility", cfg.DeliverTimeout, cfg.Visibility)
	}
	if cfg.Adapter == nil {
		return nil, errors.New("no adapter")
	}
	for i, a := range cfg.Harnesses {
		for _, b := range append([]adapter.Adapter{cfg.Adapter}, cfg.Harnesses[:i]...) {
			if a.Name() == b.Name() {
				return nil, fmt.Errorf("two adapters named %s", a.Name())
			}
		}
	}
	if err := os.MkdirAll(cfg.Home, 0o700); err != nil {
		return nil, err
	}
	now := cfg.Clock()
	lk, err := lock.Acquire(LockPath(cfg.Home), now)
	if err != nil {
		return nil, err
	}
	s, err := store.Open(DBPath(cfg.Home))
	if err != nil {
		lk.Release()
		return nil, err
	}
	o := lk.Owner
	epoch, err := store.BumpEpoch(s.DB, store.Leader{PID: o.PID, PIDStart: o.PIDStart, BootID: o.BootID, Host: o.Host,
		AcquiredAt: now})
	if err != nil {
		s.Close()
		lk.Release()
		return nil, err
	}
	// Captain tools say whether a notification can reach the user away, and
	// that this leader holds silent items back in away and quiet modes. The
	// epoch tells this leader's record from one an older leader left.
	notify := "0"
	if cfg.NotifyCmd != "" {
		notify = "1"
	}
	if err = store.SetMeta(s.DB, store.NotifyMeta, fmt.Sprintf("%d:%s", epoch, notify)); err != nil {
		s.Close()
		lk.Release()
		return nil, err
	}
	names := []string{cfg.Adapter.Name()}
	for _, a := range cfg.Harnesses {
		names = append(names, a.Name())
	}
	if err = store.SetMeta(s.DB, store.HarnessesMeta, fmt.Sprintf("%d:%s", epoch, strings.Join(names, ","))); err != nil {
		s.Close()
		lk.Release()
		return nil, err
	}
	if err = store.SetMeta(s.DB, store.ModelsMeta, fmt.Sprint(epoch)); err != nil {
		s.Close()
		lk.Release()
		return nil, err
	}
	if err = store.SetMeta(s.DB, store.EffortMeta, fmt.Sprint(epoch)); err != nil {
		s.Close()
		lk.Release()
		return nil, err
	}
	if err = store.SetMeta(s.DB, store.ReviewOverridesMeta, fmt.Sprint(epoch)); err != nil {
		s.Close()
		lk.Release()
		return nil, err
	}
	if err = store.SetMeta(s.DB, store.RotationMeta, fmt.Sprint(epoch)); err != nil {
		s.Close()
		lk.Release()
		return nil, err
	}
	if err = store.SetMeta(s.DB, store.RotationOverridesMeta, fmt.Sprint(epoch)); err != nil {
		s.Close()
		lk.Release()
		return nil, err
	}
	defaults := environmentDefaults(cfg.Adapter.Name())
	defaults.Epoch = epoch
	b, err := json.Marshal(defaults)
	if err == nil {
		err = store.SetMeta(s.DB, store.LaunchDefaultsMeta, string(b))
	}
	if err != nil {
		s.Close()
		lk.Release()
		return nil, err
	}
	sv := &Supervisor{cfg: cfg, defaults: defaults, S: s, lock: lk, epoch: epoch, owner: claimOwner(o.PID, epoch, o.PIDStart),
		checks: map[string]*checkJob{}, deliveries: map[int64]*deliverJob{}, forgeJobs: map[string]*forgeJob{},
		skillsJobs: map[skills.Pin]*skillsJob{}, preps: map[string]*prepJob{}, forgeSkip: map[string]int64{}, forgeLogins: map[string]string{}}
	sv.logf("leader epoch %d (pid %d)", epoch, o.PID)
	// Publish the launch policy at once: the captain sees this leader from
	// the lock on, and the version read below can take seconds.
	sv.recordVersion(false, "", nil)
	// A database from before attention was recorded has open items that are
	// not news; record them unannounced rather than notify each at once. This
	// runs before claims are released and runs reconciled, so what those find
	// is still news.
	seed, err := store.Meta(s.DB, store.AttentionSeed)
	if err == nil && seed {
		if err = sv.noteAttention(); err == nil {
			err = store.ClearMeta(s.DB, store.AttentionSeed)
		}
	}
	if err != nil {
		sv.Close()
		return nil, fmt.Errorf("attention: %w", err)
	}
	if err := sv.releaseClaims(); err != nil {
		sv.Close()
		return nil, err
	}
	if err := sv.reconcile(); err != nil {
		sv.Close()
		return nil, fmt.Errorf("reconcile: %w", err)
	}
	// Checks a supervisor that died left running; the lanes that still want
	// them start them again.
	left, _ := filepath.Glob(filepath.Join(cfg.Home, "runs", "*", "*", devlane.CheckPID))
	for _, p := range left {
		devlane.KillLeftoverChecks(p)
	}
	if _, err := sv.readVersion(cfg.Adapter); err != nil {
		sv.logf("%s version: %v", cfg.Adapter.Name(), err)
	}
	for _, a := range append([]adapter.Adapter{cfg.Adapter}, cfg.Harnesses...) {
		if l, ok := sv.checkLogin(a); ok && l.State != adapter.LoginOK {
			sv.logf("%s worker login %s: %s", a.Name(), l.State, l.Detail)
		}
	}
	if err := sv.openBoard(); err != nil {
		sv.Close()
		return nil, fmt.Errorf("board: %w", err)
	}
	if cfg.NotifyCmd != "" {
		sv.notify = startNotifier(cfg.NotifyCmd, cfg.NotifyTimeout, sv.logf)
	}
	return sv, nil
}

// claimOwner names a supervisor's event claims. The pid's start time tells a
// supervisor that still runs from a process that reused its pid; spaces
// (ps's lstart on macOS) would end the name early when it is parsed.
func claimOwner(pid int, epoch int64, start string) string {
	return fmt.Sprintf("sup-%d-e%d-%s", pid, epoch, strings.ReplaceAll(start, " ", "_"))
}

// ownerRuns reports whether the supervisor that claimed as owner still runs.
// An owner without a start time (from an older ak) is matched by pid alone.
func ownerRuns(owner string) bool {
	pid, start, ok := parseOwner(owner)
	switch {
	case !ok || pid == os.Getpid():
		return false
	case start != "":
		return proc.Alive(pid, start)
	}
	return proc.StartTime(pid) != ""
}

func parseOwner(owner string) (pid int, start string, ok bool) {
	var epoch int64
	n, _ := fmt.Sscanf(owner, "sup-%d-e%d-%s", &pid, &epoch, &start)
	return pid, strings.ReplaceAll(start, "_", " "), n >= 2
}

// releaseClaims voids the claims of supervisors that are gone. Left to
// expire, they would let reconcile's run_exited overtake a worker's report or
// a captain's cancel the last leader was handling. A claim whose process
// still runs (its lock file was removed, say) is left to expire, so two
// supervisors never handle one event at once.
func (sv *Supervisor) releaseClaims() error {
	owners, err := store.ClaimOwners(sv.S.DB)
	if err != nil {
		return err
	}
	for _, o := range owners {
		if o != sv.owner && ownerRuns(o) {
			sv.logf("events claimed by %s wait for their claim to expire: it still runs", o)
			continue
		}
		err := sv.S.Tx(func(tx *sql.Tx) error {
			n, dead, err := store.ReleaseClaims(tx, o, sv.now(), sv.cfg.MaxAttempts)
			if err != nil {
				return err
			}
			if n+int64(len(dead)) > 0 {
				sv.logf("requeued %d event(s) %s was handling; %d more went dead", n, o, len(dead))
			}
			for _, ev := range dead {
				if ev.LaneID == "" {
					continue
				}
				if err := sv.auditLane(tx, ev.LaneID, ev.RunID, ev.ID, "event_dead",
					fmt.Sprintf("event %d %s went dead: %s", ev.ID, ev.Type, ev.LastError)); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	return nil
}

// Close releases the lock and leaves sessions running, as a crash would.
// The next supervisor adopts them.
func (sv *Supervisor) Close() {
	sv.closeBrokers()
	sv.stopSkills()
	sv.stopPreps()
	for _, a := range sv.apps() {
		a.Close()
	}
	if sv.notify != nil {
		sv.notify.stop()
	}
	// The board's windows stay: the sessions they show outlive this
	// process, and the next supervisor reconciles them.
	if sv.board != nil {
		sv.board.close()
	}
	sv.S.Close()
	sv.lock.Release()
}

// adapterNamed is the adapter a lane's harness names; "" is the default.
func (sv *Supervisor) adapterNamed(name string) (adapter.Adapter, bool) {
	if name == "" || name == sv.cfg.Adapter.Name() {
		return sv.cfg.Adapter, true
	}
	for _, a := range sv.cfg.Harnesses {
		if a.Name() == name {
			return a, true
		}
	}
	return nil, false
}

// adapterOf is the adapter that started r. A run from a harness this
// supervisor was not given falls back to the default, whose session calls
// still reach the run's session.
func (sv *Supervisor) adapterOf(r *store.Run) adapter.Adapter {
	if a, ok := sv.adapterNamed(r.Adapter); ok {
		return a
	}
	if sv.fellBack == nil {
		sv.fellBack = map[int64]bool{}
	}
	if !sv.fellBack[r.ID] {
		sv.fellBack[r.ID] = true
		sv.logf("run %d: harness %s is not configured on this supervisor; %s handles its session, and liveness "+
			"checks the harness provided are off", r.ID, r.Adapter, sv.cfg.Adapter.Name())
	}
	return sv.cfg.Adapter
}

// HarnessNames lists the harnesses a lane can name, the default first.
func (sv *Supervisor) HarnessNames() []string {
	names := []string{sv.cfg.Adapter.Name()}
	for _, a := range sv.cfg.Harnesses {
		names = append(names, a.Name())
	}
	return names
}

func (sv *Supervisor) logf(format string, args ...any) { sv.cfg.Log.Printf(format, args...) }

func (sv *Supervisor) now() int64 { return sv.cfg.Clock() }

func (sv *Supervisor) checkLeader() error {
	if err := sv.lock.Check(); err != nil {
		return fmt.Errorf("%w: %v", ErrNotLeader, err)
	}
	l, err := store.CurrentLeader(sv.S.DB)
	if err != nil {
		return err
	}
	if l.Epoch != sv.epoch {
		return fmt.Errorf("%w: epoch is %d, ours is %d", ErrNotLeader, l.Epoch, sv.epoch)
	}
	return nil
}

// Run ticks until ctx ends or leadership is lost.
func (sv *Supervisor) Run(ctx context.Context, interval time.Duration) error {
	sv.ctx = ctx
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		if err := sv.Tick(); err != nil {
			if errors.Is(err, ErrNotLeader) {
				return err
			}
			sv.logf("tick: %v", err)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
		}
	}
}

// Tick does one pass: serve each unended run's worker side, fire due timers,
// take the results of deliveries that ended, handle pending events in order,
// start checks that verification waits on, check live runs, read delivered
// PRs, launch queued lanes into free slots, record what now needs the
// captain, then hand the board its windows.
func (sv *Supervisor) Tick() error {
	if err := sv.checkLeader(); err != nil {
		return err
	}
	// Before the rest, so a step that keeps failing doesn't cut workers off.
	// poll syncs again, to close the sockets of runs this tick ended.
	runs, err := store.UnendedRuns(sv.S.DB)
	if err != nil {
		return err
	}
	sv.syncBrokers(runs)
	if _, err := sv.S.FireDueTimers(sv.now()); err != nil {
		return err
	}
	if err := sv.pollSources(app.BeforeEvents); err != nil {
		return err
	}
	if err := sv.drain(200); err != nil {
		return err
	}
	if err := sv.pollSources(app.AfterEvents); err != nil {
		return err
	}
	if err := sv.poll(); err != nil {
		return err
	}
	if err := sv.pollSources(app.AfterRuns); err != nil {
		return err
	}
	if err := sv.launchQueued(); err != nil {
		return err
	}
	if err := sv.noteAttention(); err != nil {
		return err
	}
	sv.tickBoard()
	return nil
}

// rejectErr marks an event that is invalid now (bad transition, stale
// token). It is acked with the reason and never retried. An app's Refusal is
// the same thing.
type rejectErr = app.Refusal

func reject(format string, args ...any) error { return app.Refuse(format, args...) }

// outcome is what a handler wants committed. apply runs in the same
// transaction as the event's ack, so the state change and the ack land
// together or not at all.
type outcome struct {
	result string
	apply  func(tx *sql.Tx) error
}

func (sv *Supervisor) drain(max int) error {
	for i := 0; i < max; i++ {
		// Stopping: leave the rest unclaimed rather than fail each one.
		if sv.runCtx().Err() != nil {
			return nil
		}
		ev, err := store.Claim(sv.S.DB, sv.owner, sv.now(), sv.cfg.Visibility)
		if err != nil || ev == nil {
			return err
		}
		if err := sv.process(ev); err != nil {
			return err
		}
	}
	return nil
}

// errDelivering leaves an event claimed while its app's I/O, such as a
// delivery, runs off the tick; see deliverJob.
var errDelivering = app.ErrPending

// process handles claimed event ev and acks or fails it.
func (sv *Supervisor) process(ev *store.Event) error {
	out, herr := sv.handle(ev)
	if errors.Is(herr, errDelivering) {
		return nil
	}
	now := sv.now()
	var re *rejectErr
	var err error
	switch {
	case errors.As(herr, &re):
		sv.logf("event %d %s rejected: %s", ev.ID, ev.Type, re.Msg)
		err = store.Ack(sv.S.DB, ev.ID, sv.owner, now, "rejected: "+re.Msg)
	case herr != nil:
		err = sv.fail(ev, now, herr)
	default:
		err = sv.S.Tx(func(tx *sql.Tx) error {
			if out.apply != nil {
				if err := out.apply(tx); err != nil {
					return err
				}
			}
			return store.Ack(tx, ev.ID, sv.owner, now, out.result)
		})
		// A change that cannot commit is retried and goes dead like a
		// handler error, rather than sitting claimed until its claim expires.
		if err != nil && !errors.Is(err, store.ErrClaimLost) {
			err = sv.fail(ev, now, fmt.Errorf("commit: %w", err))
		}
	}
	if err != nil {
		return fmt.Errorf("event %d: %w", ev.ID, err)
	}
	return nil
}

// fail releases ev for a retry after herr, or marks it dead and audits that.
func (sv *Supervisor) fail(ev *store.Event, now int64, herr error) error {
	return sv.S.Tx(func(tx *sql.Tx) error {
		dead, err := store.Fail(tx, ev.ID, sv.owner, now, herr.Error(), sv.cfg.MaxAttempts)
		sv.logf("event %d %s failed (dead=%v): %v", ev.ID, ev.Type, dead, herr)
		if err != nil || !dead || ev.LaneID == "" {
			return err
		}
		return sv.auditLane(tx, ev.LaneID, ev.RunID, ev.ID, "event_dead",
			fmt.Sprintf("event %d %s went dead after %d attempts: %s", ev.ID, ev.Type, ev.Attempts, herr))
	})
}

func (sv *Supervisor) handle(ev *store.Event) (outcome, error) {
	switch ev.Source {
	case "captain":
		return sv.handleCaptain(ev)
	case "worker":
		return sv.handleWorker(ev)
	case "hook":
		return sv.handleHook(ev)
	case "timer":
		return sv.handleTimer(ev)
	case "kernel":
		return sv.handleKernel(ev)
	}
	return outcome{}, reject("unknown event source %q", ev.Source)
}

// move applies a transition from the table to l and audits it. It is the
// only place lane state changes.
func (sv *Supervisor) move(q store.Q, l *store.Lane, ev lane.Event, actor lane.Actor, eventID, runID int64, detail string) error {
	r, err := lane.Next(lane.State(l.State), ev, actor)
	if err != nil {
		return err
	}
	before := l.State
	l.State, l.ParkedReason = string(r.To), r.Reason
	now := sv.now()
	if err := store.SaveLane(q, l, now); err != nil {
		return err
	}
	if err := store.Audit(q, store.AuditRow{At: now, Actor: string(actor), LaneID: l.ID, RunID: runID, EventID: eventID,
		Action: string(ev), Before: before, After: l.State, Detail: detail}); err != nil {
		return err
	}
	if err := sv.appOf(l).Transition(q, l, lane.State(before), r.To); err != nil {
		return err
	}
	return sv.judgeEnded(q, l)
}

// auditLane audits a lane by id; an event can name a lane that is gone.
func (sv *Supervisor) auditLane(q store.Q, laneID string, runID, eventID int64, action, detail string) error {
	l, err := store.GetLane(q, laneID)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	return sv.audit(q, l, runID, eventID, action, detail)
}

func (sv *Supervisor) audit(q store.Q, l *store.Lane, runID, eventID int64, action, detail string) error {
	return store.Audit(q, store.AuditRow{At: sv.now(), Actor: "kernel", LaneID: l.ID, RunID: runID, EventID: eventID,
		Action: action, Before: l.State, After: l.State, Detail: detail})
}
