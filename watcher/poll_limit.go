package watcher

import (
	"context"
	"sync"
	"time"

	"github.com/go-logr/logr"
)

// pollLimit limits how many polls run at the same time, for all resources of
// one ExternalWatcher. Nil means no limit.
type pollLimit struct {
	// places has one element for each poll that runs. Go serves the goroutines
	// that wait for a channel in order, so the oldest poll is next.
	places chan struct{}

	// failing has one element for each poll that runs or waits for places, if
	// the last poll of its resource failed. It has room for half of the places.
	// Without it, resources with calls that hang take all places again and
	// again, and drift of the healthy resources is found late for hours.
	failing chan struct{}

	mu     sync.Mutex
	logged time.Time // last time logLate wrote a log
}

func newPollLimit(n int) *pollLimit {
	if n <= 0 {
		return nil
	}
	return &pollLimit{
		places:  make(chan struct{}, n),
		failing: make(chan struct{}, max(1, n/2)),
	}
}

// acquire waits for a free place for a poll of rw, or until ctx ends. Call
// release when the poll ends. After the poll timeout, the place is free also
// without that call: Go can't stop a poll that ignores its context, and such
// polls must not block all others.
func (l *pollLimit) acquire(ctx context.Context, rw *resourceWatcher) (release func()) {
	if l == nil {
		return func() {}
	}
	// A timer, and not a check after the wait. The wait can take forever if the
	// polls that run hang and there is no timeout.
	interval := rw.currentPollInterval()
	late := time.AfterFunc(interval, func() { l.logLate(interval, rw.logger) })
	freeFailing := func() {}
	if !rw.failingSince.IsZero() {
		select {
		case l.failing <- struct{}{}:
			freeFailing = sync.OnceFunc(func() { <-l.failing })
		case <-rw.intervalChanged:
			// A new key or interval ends the backoff. The other failing polls
			// can hang for minutes, so don't wait behind them any longer.
			rw.endBackoff()
		case <-ctx.Done():
		}
	}
	freePlace := acquirePlace(ctx, l.places)
	late.Stop()

	free := func() {
		freePlace()
		freeFailing()
	}
	if rw.pollTimeout <= 0 {
		return free
	}
	// Not at the end of the context of the poll. That is also the moment of
	// Unregister, and the call to the external API can still run then.
	expired := time.AfterFunc(rw.pollTimeout, free)
	return func() {
		expired.Stop()
		free()
	}
}

// lateLogInterval is the shortest time between two logs of logLate. If the
// limit is too low, all resources wait too long.
const lateLogInterval = 10 * time.Minute

// logLate logs that a poll waits too long. Nothing else shows it: the polls
// succeed, and only come late.
func (l *pollLimit) logLate(interval time.Duration, logger logr.Logger) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if time.Since(l.logged) < lateLogInterval {
		return
	}
	l.logged = time.Now()
	logger.Error(nil, "a poll waited longer than its poll interval for other polls to end, so drift is found late. Is WithMaxConcurrentPolls too low, or is the external API slow?",
		"maxConcurrentPolls", cap(l.places), "pollInterval", interval.String())
}

// acquirePlace waits for a free place in places, or until ctx ends. Call the
// returned func to free the place. More calls of it do nothing.
func acquirePlace(ctx context.Context, places chan struct{}) (release func()) {
	select {
	case places <- struct{}{}:
		return sync.OnceFunc(func() { <-places })
	case <-ctx.Done():
		return func() {}
	}
}
