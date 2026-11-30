package supervisor

import (
	"os"

	"github.com/venkata91/agent-kernel/internal/store"
	"github.com/venkata91/agent-kernel/internal/worker"
)

// listen starts the broker for a run's worker side (see worker.Listen), if
// it has none. Brokers are touched only by the tick, and by Close after it.
func (sv *Supervisor) listen(token, runDir string) error {
	if _, ok := sv.brokers[token]; ok {
		return nil
	}
	if err := os.MkdirAll(runDir, 0o700); err != nil {
		return err
	}
	b, err := worker.Listen(runDir, sv.S, token, sv.now)
	if err != nil {
		return err
	}
	if sv.brokers == nil {
		sv.brokers = map[string]*worker.Broker{}
	}
	sv.brokers[token] = b
	return nil
}

// syncBrokers keeps a broker for each unended run, the ones a supervisor
// before this one started included, and closes the rest.
func (sv *Supervisor) syncBrokers(runs []store.Run) {
	want := map[string]bool{}
	for i := range runs {
		r := &runs[i]
		want[r.Token] = true
		if err := sv.listen(r.Token, sv.runDir(r.LaneID, r.Incarnation)); err != nil && !sv.brokerFailed[r.Token] {
			sv.logf("lane %s: run %d: worker socket: %v", r.LaneID, r.ID, err)
			if sv.brokerFailed == nil {
				sv.brokerFailed = map[string]bool{}
			}
			sv.brokerFailed[r.Token] = true
		}
	}
	for tok, b := range sv.brokers {
		if !want[tok] {
			b.End()
			delete(sv.brokers, tok)
		}
	}
	for tok := range sv.brokerFailed {
		if !want[tok] {
			delete(sv.brokerFailed, tok)
		}
	}
}

// unlisten closes the broker for a launch whose run wasn't recorded.
func (sv *Supervisor) unlisten(token string) {
	if b, ok := sv.brokers[token]; ok {
		b.Close()
		delete(sv.brokers, token)
	}
}

func (sv *Supervisor) closeBrokers() {
	for tok, b := range sv.brokers {
		b.Close()
		delete(sv.brokers, tok)
	}
}
