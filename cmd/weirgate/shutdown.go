package main

import (
	"log/slog"
	"net/http"
	"sync"
	"time"
)

// trackActive counts in-flight requests so shutdown can wait for handlers that
// outlive http.Server.Shutdown's deadline before stopping the usage recorder.
func trackActive(active *sync.WaitGroup, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		active.Add(1)
		defer active.Done()
		next.ServeHTTP(w, r)
	})
}

// stopRecorderAfterHandlers waits for in-flight handlers to finish their final
// Enqueue, then cancels the recorder. srv.Shutdown's deadline does not
// terminate active handlers, so canceling the recorder right after it would
// drop records from requests still completing. The wait is bounded so a wedged
// handler cannot hang shutdown forever.
func stopRecorderAfterHandlers(active *sync.WaitGroup, grace time.Duration, cancelRecorder func(), logger *slog.Logger) {
	done := make(chan struct{})
	go func() { active.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(grace):
		logger.Warn("handlers still active after drain grace, stopping recorder anyway", "grace", grace)
	}
	cancelRecorder()
}
