package fleetd

import (
	"sync"
	"time"
)

// periodic runs something in the background every interval until it is
// halted.
type periodic struct {
	interval time.Duration
	stop     chan struct{}
	done     chan struct{}
	start    sync.Once
	end      sync.Once
}

func newPeriodic(interval time.Duration) periodic {
	return periodic{interval: interval, stop: make(chan struct{}), done: make(chan struct{})}
}

// every starts the background work; only its first call does. each is run at
// once and every interval after.
func (p *periodic) every(each func()) {
	p.start.Do(func() {
		go func() {
			defer close(p.done)
			ticker := time.NewTicker(p.interval)
			defer ticker.Stop()
			for {
				each()
				select {
				case <-p.stop:
					return
				case <-ticker.C:
				}
			}
		}()
	})
}

// halt stops the background work and waits until what is under way has
// ended. It returns at once when nothing was started, and may be called more
// than once.
func (p *periodic) halt() {
	p.end.Do(func() {
		close(p.stop)
		// A start after halt starts nothing.
		p.start.Do(func() { close(p.done) })
	})
	<-p.done
}

// signal tells whoever reads ch that there is something to do, without
// waiting: one signal that is not read yet covers this one.
func signal(ch chan<- struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}
