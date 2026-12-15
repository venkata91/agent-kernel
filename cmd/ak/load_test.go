package main

import (
	"fmt"
	"math/rand/v2"
	"sort"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// TestLoadLanes is T1.5 of the test plan: many lanes under a max-live cap,
// with the captain answering, steering, pausing, resuming and cancelling them
// at once from the CLI and from several `ak mcp-captain` servers while others
// poll status. Under -race the ak binaries are race builds, and TestMain fails
// the run on any race they report.
//
// AK_LOAD_SEED replays a run's choices. AK_LOAD_LANES and AK_LOAD_MAX_LIVE
// size it; AK_SOAK=1 makes the defaults larger.
func TestLoadLanes(t *testing.T) {
	if testing.Short() {
		t.Skip("runs many lanes on the real binary")
	}
	rng := seed(t, "AK_LOAD_SEED")
	nLanes, maxLive := knob(t, "AK_LOAD_LANES", 20, 50), knob(t, "AK_LOAD_MAX_LIVE", 4, 8)
	f := newFleet(t)
	began := time.Now()
	f.start("-max-live", fmt.Sprint(maxLive))

	// Each lane gets a role: plain work, a question first, waiting for a
	// steer, a pause and resume, or a cancel. Every captain action goes
	// through the CLI or MCP, picked by the seed.
	type plan struct {
		id, role string
		viaMCP   bool
		target   string        // the state a pause or cancel is sent in
		jitter   time.Duration // and how long after it is seen there
	}
	var plans []*plan
	wants := map[string]want{}
	for i := range nLanes {
		p := &plan{viaMCP: rng.IntN(2) == 0, target: []string{"queued", "running"}[rng.IntN(2)],
			jitter: time.Duration(rng.IntN(300)) * time.Millisecond}
		delay := 0.5 + rng.Float64()*2.5
		r := rng.IntN(20)
		if r >= 8 && r < 14 {
			// Long enough to still be running when a pause or cancel lands.
			delay += 2.5
		}
		task := fmt.Sprintf("FAKE DELAY %.1f: add a greeting file (%d)", delay, i)
		switch {
		case r < 4:
			p.role, task = "ask", "ASK FIRST: "+task
		case r < 8:
			p.role, task = "steer", "WAIT FOR CAPTAIN: "+task
		case r < 11:
			p.role = "pause"
		case r < 14:
			p.role = "cancel"
		default:
			p.role = "plain"
		}
		p.id = f.submit(task)
		plans = append(plans, p)
		wants[p.id] = want{states: []string{"following"}, deliver: "pr"}
	}

	var mu sync.Mutex
	counts := map[string]int{}
	tally := func(what string, err error) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case err == nil:
			counts[what+" ok"]++
		case refused(err):
			counts[what+" refused"]++
			t.Logf("refused: %v", err)
		default:
			counts[what+" error"]++
			f.violate("%s: %v", what, err)
		}
	}
	clients := make(chan *captainClient, 4)
	for range cap(clients) {
		clients <- f.captain()
	}
	// do runs one captain command through the CLI or a free MCP server.
	do := func(viaMCP bool, cmd, laneID, text string) error {
		if !viaMCP {
			args := []string{cmd, laneID}
			if text != "" {
				args = append(args, text)
			}
			_, err := f.ak(args...)
			tally("cli "+cmd, err)
			return err
		}
		c := <-clients
		defer func() { clients <- c }()
		args := map[string]any{"lane": laneID}
		tool := cmd + "_lane"
		switch cmd {
		case "answer":
			tool, args["answer"] = "answer_question", text
		case "steer":
			args["text"] = text
		}
		_, err := c.call(tool, args)
		tally("mcp "+cmd, err)
		return err
	}

	stop := make(chan struct{})
	var wg sync.WaitGroup
	every := func(d time.Duration, fn func()) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				case <-time.After(d):
				}
				fn()
			}
		}()
	}

	// The cap holds at every sample.
	peak := 0
	every(50*time.Millisecond, func() {
		var n int
		if err := f.s.DB.QueryRow(`SELECT COUNT(*) FROM runs WHERE ended_at = 0`).Scan(&n); err != nil {
			f.violate("count runs: %v", err)
			return
		}
		mu.Lock()
		peak = max(peak, n)
		mu.Unlock()
		if n > maxLive {
			f.violate("%d runs live, over max-live %d", n, maxLive)
		}
	})
	// Readers poll as a captain would.
	reader := f.captain()
	every(300*time.Millisecond, func() {
		_, err := reader.call("list_lanes", nil)
		tally("mcp list_lanes", err)
	})
	every(300*time.Millisecond, func() {
		_, err := f.ak("status", "-json")
		tally("cli status", err)
	})

	// Answer each question and steer each waiting worker, concurrently, by
	// the lane's channel. A steer can race a worker that already read one;
	// the extra one is harmless.
	inflight := map[string]bool{}
	act := func(p *plan, cmd, text string) {
		mu.Lock()
		if inflight[p.id] {
			mu.Unlock()
			return
		}
		inflight[p.id] = true
		mu.Unlock()
		wg.Add(1)
		go func() {
			defer wg.Done()
			do(p.viaMCP, cmd, p.id, text)
			mu.Lock()
			delete(inflight, p.id)
			mu.Unlock()
		}()
	}
	every(150*time.Millisecond, func() {
		ls := f.lanes()
		for _, p := range plans {
			l := ls[p.id]
			switch {
			case l.State == "parked" && l.ParkedReason == "decision":
				act(p, "answer", "hi")
			case p.role == "steer" && l.State == "running" && strings.HasPrefix(activity(f, p.id), "busy"):
				act(p, "steer", "howdy")
			}
		}
	})

	// Pause then resume, and cancel, soon after each lane reaches its planned
	// state. A command that lands after the lane moved on is refused, and the
	// lane ends as it would have.
	for _, p := range plans {
		if p.role != "pause" && p.role != "cancel" {
			continue
		}
		wg.Add(1)
		go func(p *plan) {
			defer wg.Done()
			for !reached(f, p.id, p.target) {
				select {
				case <-stop:
					return
				case <-time.After(20 * time.Millisecond):
				}
			}
			time.Sleep(p.jitter)
			if p.role == "cancel" {
				if do(p.viaMCP, "cancel", p.id, "") == nil {
					mu.Lock()
					wants[p.id] = want{states: []string{"cancelled"}, deliver: "pr"}
					mu.Unlock()
				}
				return
			}
			if do(p.viaMCP, "pause", p.id, "") != nil {
				return
			}
			time.Sleep(time.Duration(500+rand.IntN(1500)) * time.Millisecond)
			do(!p.viaMCP, "resume", p.id, "")
		}(p)
	}

	ids := make([]string, len(plans))
	for i, p := range plans {
		ids[i] = p.id
	}
	ls := f.settle(ids, time.Duration(60+4*nLanes)*time.Second)
	close(stop)
	wg.Wait()
	f.stop(syscall.SIGTERM)

	var keys []string
	for k, n := range counts {
		keys = append(keys, fmt.Sprintf("%s=%d", k, n))
	}
	t.Logf("load: %d lanes, max-live %d (peak %d), %v; %s", nLanes, maxLive, peak, time.Since(began).Round(time.Second), census(ls))
	sort.Strings(keys)
	t.Logf("commands: %s", strings.Join(keys, " "))
	f.checkInvariants(wants)
	f.report()
}

// reached reports whether lane id is in state, or already past it.
func reached(f *fleet, id, state string) bool {
	var st string
	f.s.DB.QueryRow(`SELECT state FROM lanes WHERE id = ?`, id).Scan(&st)
	return st != "" && (st == state || st != "queued")
}

// activity is a lane's activity as status reports it, such as "busy".
func activity(f *fleet, id string) string {
	var busy string
	f.s.DB.QueryRow(`SELECT r.busy FROM runs r JOIN lanes l ON l.current_run_id = r.id WHERE l.id = ? AND r.ended_at = 0`, id).Scan(&busy)
	return busy
}
