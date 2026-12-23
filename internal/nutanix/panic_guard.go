package nutanix

import (
	"fmt"
	"strings"
	"sync"

	log "github.com/sirupsen/logrus"
)

// panicGuard carries a panic out of a worker goroutine and back to the goroutine the
// collector itself runs on.
//
// The Prometheus registry calls Describe and Collect from goroutines of its own, and
// the scrape wraps those calls so a panicking collector cannot take the exporter
// down. That protection ends at the collector: a panic raised in a goroutine the
// collector spawns - one NIC worker per host or per VM - is recovered by nothing, so
// it reaches the top of its goroutine and kills the process, losing every health
// counter with it.
//
// Each worker therefore hands its panic here, and the collector re-raises it on its
// own goroutine once the workers are done, where the scrape's recovery can see it and
// report the cycle as failed.
type panicGuard struct {
	mu     sync.Mutex
	panics []string
}

// recoverWorker is deferred inside a worker goroutine. what names the work the worker
// was doing, so the log and the re-raised panic say which host or VM was at fault.
func (g *panicGuard) recoverWorker(what string) {
	p := recover()
	if p == nil {
		return
	}

	log.Errorf("Panic while describing %s: %v", what, p)

	g.mu.Lock()
	defer g.mu.Unlock()
	g.panics = append(g.panics, fmt.Sprintf("%s: %v", what, p))
}

// raise re-raises what the workers caught, and does nothing if they all came back
// cleanly. Call it from the collector's own goroutine, after waiting on the workers.
func (g *panicGuard) raise() {
	g.mu.Lock()
	defer g.mu.Unlock()

	if len(g.panics) == 0 {
		return
	}
	panic(fmt.Sprintf("%d NIC worker(s) panicked: %s", len(g.panics), strings.Join(g.panics, "; ")))
}
