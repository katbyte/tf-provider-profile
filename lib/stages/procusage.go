package stages

import (
	"sync"
	"time"
)

// procUsage is what the kernel says a process has used so far, beyond what rusage reports when it is reaped.
type procUsage struct {
	Private      int64 // private memory in bytes: the peak memory footprint on macos, anonymous rss at this instant on linux
	Instructions int64 // instructions retired (macos on apple silicon; 0 elsewhere)
}

// procWatch keeps the largest values seen for one process. Private memory is why a provider's memory is measured
// this way as well as by peak rss: rss counts the pages of the program file the process has touched, so it moves with
// the size of the binary, while private memory is only what the process itself allocated or dirtied.
//
// macos keeps the peak itself, so any sample taken before the process is reaped is exact; linux only reports the
// current value, so there the peak is the largest of the samples taken every few milliseconds.
type procWatch struct {
	pid  int
	mu   sync.Mutex
	peak procUsage
	stop chan struct{}
	done chan struct{}
}

const procWatchInterval = 5 * time.Millisecond

func watchProc(pid int) *procWatch {
	w := &procWatch{pid: pid, stop: make(chan struct{}), done: make(chan struct{})}
	go func() {
		defer close(w.done)
		tick := time.NewTicker(procWatchInterval)
		defer tick.Stop()
		for {
			w.sample()
			select {
			case <-w.stop:
				return
			case <-tick.C:
			}
		}
	}()
	return w
}

func (w *procWatch) sample() {
	u, ok := readProcUsage(w.pid)
	if !ok {
		return
	}
	w.mu.Lock()
	w.peak.Private = max(w.peak.Private, u.Private)
	w.peak.Instructions = max(w.peak.Instructions, u.Instructions)
	w.mu.Unlock()
}

// Stop ends the sampling and returns the peaks. Call it while the process still exists (running, or exited and not
// yet reaped) to have a last sample included; once the process is reaped the pid means nothing.
func (w *procWatch) Stop(final bool) procUsage {
	if final {
		w.sample()
	}
	close(w.stop)
	<-w.done
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.peak
}
