package main

import (
	"log/slog"
	"net/http"
	"sync"
	"time"
)

// activeTracker counts in-flight requests so shutdown can wait for handlers
// that outlive http.Server.Shutdown's deadline before stopping the usage
// recorder. sync.WaitGroup cannot be used here: Add(1) from zero concurrent
// with Wait is a documented race, and after Shutdown closes the listener,
// requests on already-accepted connections can still start handlers while the
// drain wait is parked. The idle channel is recreated on every 0→1 transition
// so a waiter never observes a stale "drained" signal.
type activeTracker struct {
	mu   sync.Mutex
	n    int
	idle chan struct{} // closed when n reaches zero; nil while already idle
}

func (a *activeTracker) enter() {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.n == 0 {
		a.idle = make(chan struct{})
	}
	a.n++
}

func (a *activeTracker) exit() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.n--
	if a.n == 0 {
		close(a.idle)
	}
}

// wait blocks until no request is in flight or grace elapses; it reports
// whether the tracker drained.
func (a *activeTracker) wait(grace time.Duration) bool {
	timer := time.NewTimer(grace)
	defer timer.Stop()
	for {
		a.mu.Lock()
		if a.n == 0 {
			a.mu.Unlock()
			return true
		}
		idle := a.idle
		a.mu.Unlock()
		select {
		case <-idle:
		case <-timer.C:
			return false
		}
	}
}

func trackActive(active *activeTracker, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		active.enter()
		defer active.exit()
		next.ServeHTTP(w, r)
	})
}

// stopRecorderAfterHandlers waits for in-flight handlers to finish their final
// Enqueue, then cancels the recorder. srv.Shutdown's deadline does not
// terminate active handlers, so canceling the recorder right after it would
// drop records from requests still completing.
//
// When the first wait expires, forceClose (srv.Close) aborts the remaining
// connections so their handlers observe cancellation and reach their final
// Enqueue; a second bounded wait drains them before the recorder stops. Both
// waits are bounded so a wedged handler cannot hang shutdown forever.
func stopRecorderAfterHandlers(active *activeTracker, grace time.Duration, forceClose func(), cancelRecorder func(), logger *slog.Logger) {
	if !active.wait(grace) {
		logger.Warn("handlers still active after drain grace, forcing connections closed", "grace", grace)
		forceClose()
		if !active.wait(grace) {
			logger.Warn("handlers still active after forced close, stopping recorder anyway", "grace", grace)
		}
	}
	cancelRecorder()
}
