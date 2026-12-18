package supervisor

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/venkata91/agent-kernel/internal/session"
	"github.com/venkata91/agent-kernel/internal/store"
)

// boardEvery is seconds between full board syncs when nothing changed, so
// windows the user closed or a tmux server started later catch up.
const boardEvery = 60

// A failed removal of the board's windows is retried, waiting from
// boardRetryMin and doubling up to boardRetryMax.
var boardRetryMin, boardRetryMax = 2 * time.Second, 5 * time.Minute

// Board targets: the user's tmux server, or their own hc core for the
// Herdr app.
const (
	targetTmux  = "tmux"
	targetHerdr = "herdr"
)

// boarder is a board target: session.Board or session.Herdr.
type boarder interface {
	Sync(ctx context.Context, want []session.BoardWindow) (int, error)
	Clear(ctx context.Context) error
}

// boardSync keeps one board target off the tick: the tick works out which
// windows the board should show, and one goroutine makes the tmux or hc
// calls, so a slow or broken user server never holds up a lane.
type boardSync struct {
	target string
	b      boarder
	logf   func(string, ...any)
	// describe words what a sync found.
	describe func(n int, err error) string
	// statusMeta and cleanupMeta are the target's store keys.
	statusMeta, cleanupMeta string

	// ctx ends with close, stopping a tmux call in flight.
	ctx    context.Context
	cancel context.CancelFunc

	mu      sync.Mutex
	want    []session.BoardWindow
	clear   bool
	gen     int    // counts requests
	cleaned int    // the gen of the last request whose removal succeeded
	status  string // what the last sync found
	kick    chan struct{}
	stop    chan struct{}
	stopped chan struct{}

	// Touched only by the tick.
	sent     string // the plan last handed to the goroutine
	sentAt   int64
	saved    string // the status last written to the store
	clearGen int    // the gen of a removal not yet seen to succeed, or 0
}

func startBoard(target string, b boarder, logf func(string, ...any)) *boardSync {
	bs := &boardSync{target: target, b: b, logf: logf, kick: make(chan struct{}, 1), stop: make(chan struct{}),
		stopped: make(chan struct{}), describe: boardStatus, statusMeta: store.BoardStatusMeta,
		cleanupMeta: store.BoardCleanupMeta}
	if target == targetHerdr {
		bs.statusMeta, bs.cleanupMeta = store.BoardHerdrStatusMeta, store.BoardHerdrCleanupMeta
		if hb, ok := b.(session.Herdr); ok {
			bs.describe = func(n int, err error) string { return herdrStatus(hb, n, err) }
		}
	}
	bs.ctx, bs.cancel = context.WithCancel(context.Background())
	go bs.loop()
	return bs
}

func (bs *boardSync) close() {
	bs.cancel()
	close(bs.stop)
	<-bs.stopped
}

// request hands the goroutine a board to show, or with clear one to
// remove, and returns the request's gen.
func (bs *boardSync) request(want []session.BoardWindow, clear bool) int {
	bs.mu.Lock()
	bs.want, bs.clear = want, clear
	bs.gen++
	gen := bs.gen
	bs.mu.Unlock()
	select {
	case bs.kick <- struct{}{}:
	default:
	}
	return gen
}

func (bs *boardSync) loop() {
	defer close(bs.stopped)
	logged := ""
	var retry <-chan time.Time
	var backoff time.Duration
	for {
		select {
		case <-bs.stop:
			return
		case <-bs.kick:
		case <-retry:
		}
		retry = nil
		bs.mu.Lock()
		want, clear, gen := bs.want, bs.clear, bs.gen
		bs.mu.Unlock()
		var status string
		cleaned := false
		if clear {
			if err := bs.b.Clear(bs.ctx); err != nil {
				// Removal is owed until it succeeds, so it is retried
				// without waiting for another request.
				backoff = min(max(2*backoff, boardRetryMin), boardRetryMax)
				retry = time.After(backoff)
				status = "off, but removing the board's windows failed; retrying: " + err.Error()
			} else {
				status, cleaned = "off", true
			}
		} else {
			n, err := bs.b.Sync(bs.ctx, want)
			status = bs.describe(n, err)
		}
		if !clear || cleaned {
			backoff = 0
		}
		bs.mu.Lock()
		if cleaned {
			bs.cleaned = gen
		}
		bs.status = status
		bs.mu.Unlock()
		if status != logged {
			bs.logf("board (%s): %s", bs.target, status)
			logged = status
		}
	}
}

func boardStatus(n int, err error) string {
	switch {
	case errors.Is(err, session.ErrNoServer):
		return "on, but your tmux server isn't running; the board fills in once it is"
	case errors.Is(err, session.ErrNotOurs):
		return "on, but " + err.Error() + "; rename or close it and the board fills in"
	case err != nil:
		return fmt.Sprintf("on, %d live workers shown, but a board update failed: %v", n, err)
	}
	return fmt.Sprintf("on, %d live workers in tmux session %s", n, session.BoardSession)
}

// herdrStatus words what a Herdr board sync found, with the settings the
// supervisor actually uses, which ak board can't know.
func herdrStatus(b session.Herdr, n int, err error) string {
	switch {
	case errors.Is(err, session.ErrNoCore):
		return "on, but your hc core at " + b.SocketPath() + " isn't running; the board fills in once it is"
	case err != nil:
		return fmt.Sprintf("on, %d live workers shown, but a board update failed: %v", n, err)
	}
	history := "no scrollback"
	if h := b.HistoryLines(); h > 0 {
		history = fmt.Sprintf("the worker's last %d lines of scrollback", h)
	}
	return fmt.Sprintf("on, %d live workers in Herdr space %s on hc core %s; a viewer of a worker on hc starts "+
		"with %s", n, session.HerdrSpace, b.SocketPath(), history)
}

// tickBoard hands each target's goroutine the board the store asks for when
// it changed, or every boardEvery seconds while the board is on there. It
// never fails the tick.
func (sv *Supervisor) tickBoard() {
	if len(sv.boards) == 0 {
		return
	}
	setting, _, err := store.MetaValue(sv.S.DB, store.BoardMeta)
	if err != nil {
		sv.logf("board: %v", err)
		return
	}
	// "on" is the tmux board. The Herdr board is "herdr", which a supervisor
	// from before it reads as off.
	for _, bs := range sv.boards {
		sv.tickTarget(bs, (setting == "on" && bs.target == targetTmux) || (setting == "herdr" && bs.target == targetHerdr))
	}
}

func (sv *Supervisor) tickTarget(bs *boardSync, on bool) {
	bs.mu.Lock()
	status, cleaned := bs.status, bs.cleaned
	bs.mu.Unlock()
	if bs.clearGen != 0 && cleaned >= bs.clearGen {
		if err := store.ClearMeta(sv.S.DB, bs.cleanupMeta); err != nil {
			sv.logf("board: %v", err)
		} else {
			bs.clearGen = 0
		}
	}
	if status != "" && status != bs.saved {
		if err := store.SetMeta(sv.S.DB, bs.statusMeta, fmt.Sprintf("%d:%s", sv.epoch, status)); err != nil {
			sv.logf("board: %v", err)
		} else {
			bs.saved = status
		}
	}
	now := sv.now()
	if on {
		want, err := sv.boardWindows(bs.target)
		if err != nil {
			sv.logf("board: %v", err)
			return
		}
		plan := "on"
		for _, w := range want {
			plan += "|" + w.Lane + "=" + w.Session + "=" + w.Name + "=" + w.Backend
		}
		if plan != bs.sent || now-bs.sentAt >= boardEvery {
			bs.request(want, false)
			bs.sent, bs.sentAt = plan, now
		}
		return
	}
	// Only when this supervisor saw the board switched off here, or an
	// earlier one left its removal owed: otherwise, while it is off, the
	// board makes no calls at all.
	owed := false
	if bs.sent == "" {
		v, _, err := store.MetaValue(sv.S.DB, bs.cleanupMeta)
		if err != nil {
			sv.logf("board: %v", err)
			return
		}
		owed = v != ""
	}
	if strings.HasPrefix(bs.sent, "on") || owed {
		// Recorded first, so a removal this supervisor doesn't finish is
		// owed by the next one.
		if err := store.SetMeta(sv.S.DB, bs.cleanupMeta, "1"); err != nil {
			sv.logf("board: %v", err)
			return
		}
		bs.clearGen = bs.request(nil, true)
	}
	bs.sent, bs.sentAt = "off", now
}

// boardWindows is a window for each live run the target can show: runs on
// tmux for the tmux board, runs on tmux or hc for the Herdr board. Review
// runs are runs like any other.
func (sv *Supervisor) boardWindows(target string) ([]session.BoardWindow, error) {
	runs, err := store.UnendedRuns(sv.S.DB)
	if err != nil {
		return nil, err
	}
	var want []session.BoardWindow
	for _, r := range runs {
		if r.Phase != store.PhaseLive || r.SessionName == "" {
			continue
		}
		if r.Backend != "tmux" && (target != targetHerdr || r.Backend != "hc") {
			continue
		}
		title := ""
		if l, err := store.GetLane(sv.S.DB, r.LaneID); err == nil {
			title = l.Title
		}
		want = append(want, session.BoardWindow{Lane: r.LaneID, Session: r.SessionName,
			Name: session.BoardName(r.LaneID, title), Backend: r.Backend})
	}
	return want, nil
}

// openBoard starts a goroutine for each board target this supervisor
// keeps. The tmux board needs a tmux supervisor: on another backend it
// records why that board shows nothing, so ak board can say so.
func (sv *Supervisor) openBoard() error {
	// Recorded at once, so ak board tells this supervisor from an older
	// build that keeps no board.
	first := "on, the first update is on its way"
	start := func(target string, b boarder) error {
		bs := startBoard(target, b, sv.logf)
		sv.boards = append(sv.boards, bs)
		if err := store.SetMeta(sv.S.DB, bs.statusMeta, fmt.Sprintf("%d:%s", sv.epoch, first)); err != nil {
			return err
		}
		bs.saved = first
		return nil
	}
	if sv.cfg.Herdr != nil {
		if err := start(targetHerdr, *sv.cfg.Herdr); err != nil {
			return err
		}
	}
	switch {
	case sv.cfg.Board == nil:
		return nil
	case sv.cfg.Backend == "tmux":
		return start(targetTmux, *sv.cfg.Board)
	}
	note := fmt.Sprintf("workers run on %s here; the tmux board mirrors tmux sessions only, so it shows nothing "+
		"(ak board on -target herdr shows them in Herdr)", sv.cfg.Backend)
	if setting, _, _ := store.MetaValue(sv.S.DB, store.BoardMeta); setting == "on" {
		sv.logf("board: on, but %s", note)
	}
	return store.SetMeta(sv.S.DB, store.BoardStatusMeta, fmt.Sprintf("%d:%s", sv.epoch, "on, but "+note))
}
