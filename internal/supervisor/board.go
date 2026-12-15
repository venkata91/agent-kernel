package supervisor

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/venkata91/agent-kernel/internal/session"
	"github.com/venkata91/agent-kernel/internal/store"
)

// boardEvery is seconds between full board syncs when nothing changed, so
// windows the user closed or a tmux server started later catch up.
const boardEvery = 60

// boardSync keeps the board off the tick: the tick works out which windows
// the board should show, and one goroutine makes the tmux calls, so a slow or
// broken user tmux server never holds up a lane.
type boardSync struct {
	b    session.Board
	logf func(string, ...any)

	// ctx ends with close, stopping a tmux call in flight.
	ctx    context.Context
	cancel context.CancelFunc

	mu      sync.Mutex
	want    []session.BoardWindow
	clear   bool
	status  string // what the last sync found
	kick    chan struct{}
	stop    chan struct{}
	stopped chan struct{}

	// Touched only by the tick.
	sent   string // the plan last handed to the goroutine
	sentAt int64
	saved  string // the status last written to the store
}

func startBoard(b session.Board, logf func(string, ...any)) *boardSync {
	bs := &boardSync{b: b, logf: logf, kick: make(chan struct{}, 1), stop: make(chan struct{}),
		stopped: make(chan struct{})}
	bs.ctx, bs.cancel = context.WithCancel(context.Background())
	go bs.loop()
	return bs
}

func (bs *boardSync) close() {
	bs.cancel()
	close(bs.stop)
	<-bs.stopped
}

func (bs *boardSync) request(want []session.BoardWindow, clear bool) {
	bs.mu.Lock()
	bs.want, bs.clear = want, clear
	bs.mu.Unlock()
	select {
	case bs.kick <- struct{}{}:
	default:
	}
}

func (bs *boardSync) loop() {
	defer close(bs.stopped)
	logged := ""
	for {
		select {
		case <-bs.stop:
			return
		case <-bs.kick:
		}
		bs.mu.Lock()
		want, clear := bs.want, bs.clear
		bs.mu.Unlock()
		var status string
		if clear {
			status = "off"
			if err := bs.b.Clear(bs.ctx); err != nil {
				status = "off, but removing the board's windows failed: " + err.Error()
			}
		} else {
			n, err := bs.b.Sync(bs.ctx, want)
			status = boardStatus(n, err)
		}
		bs.mu.Lock()
		bs.status = status
		bs.mu.Unlock()
		if status != logged {
			bs.logf("board: %s", status)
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

// tickBoard hands the goroutine the board the store asks for when it
// changed, or every boardEvery seconds while the board is on. It never fails
// the tick.
func (sv *Supervisor) tickBoard() {
	bs := sv.board
	if bs == nil {
		return
	}
	bs.mu.Lock()
	status := bs.status
	bs.mu.Unlock()
	if status != "" && status != bs.saved {
		if err := store.SetMeta(sv.S.DB, store.BoardStatusMeta, fmt.Sprintf("%d:%s", sv.epoch, status)); err != nil {
			sv.logf("board: %v", err)
		} else {
			bs.saved = status
		}
	}
	setting, _, err := store.MetaValue(sv.S.DB, store.BoardMeta)
	if err != nil {
		sv.logf("board: %v", err)
		return
	}
	now := sv.now()
	switch setting {
	case "on":
		want, err := sv.boardWindows()
		if err != nil {
			sv.logf("board: %v", err)
			return
		}
		plan := "on"
		for _, w := range want {
			plan += "|" + w.Lane + "=" + w.Session + "=" + w.Name
		}
		if plan != bs.sent || now-bs.sentAt >= boardEvery {
			bs.request(want, false)
			bs.sent, bs.sentAt = plan, now
		}
	default:
		// Only when this supervisor saw the board switched off: while it
		// is off, the board makes no tmux calls at all.
		if strings.HasPrefix(bs.sent, "on") {
			bs.request(nil, true)
			bs.sent, bs.sentAt = "off", now
		}
	}
}

// boardWindows is a window for each live run on tmux.
func (sv *Supervisor) boardWindows() ([]session.BoardWindow, error) {
	runs, err := store.UnendedRuns(sv.S.DB)
	if err != nil {
		return nil, err
	}
	var want []session.BoardWindow
	for _, r := range runs {
		if r.Phase != store.PhaseLive || r.Backend != "tmux" || r.SessionName == "" {
			continue
		}
		title := ""
		if l, err := store.GetLane(sv.S.DB, r.LaneID); err == nil {
			title = l.Title
		}
		want = append(want, session.BoardWindow{Lane: r.LaneID, Session: r.SessionName,
			Name: session.BoardName(r.LaneID, title)})
	}
	return want, nil
}

// openBoard starts the board's goroutine on a tmux supervisor that has a
// board. On another backend it records why the board shows nothing, so ak
// board can say so.
func (sv *Supervisor) openBoard() error {
	switch {
	case sv.cfg.Board == nil:
		return nil
	case sv.cfg.Backend == "tmux":
		// Recorded at once, so ak board tells this supervisor from an older
		// build that keeps no board.
		first := "on, the first update is on its way"
		if err := store.SetMeta(sv.S.DB, store.BoardStatusMeta, fmt.Sprintf("%d:%s", sv.epoch, first)); err != nil {
			return err
		}
		sv.board = startBoard(*sv.cfg.Board, sv.logf)
		sv.board.saved = first
		return nil
	}
	note := fmt.Sprintf("workers run on %s here; the board mirrors tmux sessions only, so it shows nothing",
		sv.cfg.Backend)
	if setting, _, _ := store.MetaValue(sv.S.DB, store.BoardMeta); setting == "on" {
		sv.logf("board: on, but %s", note)
	}
	return store.SetMeta(sv.S.DB, store.BoardStatusMeta, fmt.Sprintf("%d:%s", sv.epoch, "on, but "+note))
}
