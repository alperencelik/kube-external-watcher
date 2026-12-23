package watcher

import (
	"context"
	"errors"
	"reflect"
	"sync"
	"time"

	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/util/workqueue"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// resourceWatcher is a per-resource polling goroutine that gets the
// desired state from Kubernetes, the actual state from an external API,
// detects drift, and enqueues a reconcile.Request when drift is found.
type resourceWatcher struct {
	key types.NamespacedName

	// resourceKey is the external resource ID. It can change while the
	// watcher runs, so mu guards it. keyGen counts the changes, so a poll
	// can tell that its result is about an ID we no longer watch.
	resourceKey any
	keyGen      uint64

	// stopped is set by stop, and mu guards it. The context is not enough: a
	// poll in flight must not report anything after stop returns.
	stopped bool

	// resolveKey returns the current external resource ID from the CR.
	// Set only for auto-registered resources, where the reconciler cannot
	// correct the ID through Register. Nil otherwise.
	resolveKey func(ctx context.Context) (any, error)

	// waitUntilReady stops this watcher and registers the resource again once
	// it is ready. Set together with resolveKey.
	waitUntilReady func()

	fetcher    ResourceStateFetcher
	comparator StateComparator
	logger     logr.Logger

	// queue is the controller's workqueue, set when start is called.
	queue workqueue.TypedRateLimitingInterface[reconcile.Request]

	// cancel stops this resource watcher's goroutine.
	cancel context.CancelFunc

	// running indicates whether the goroutine is active.
	running bool

	// onExit, if set, runs when the goroutine ends.
	onExit func()

	metrics *metricsCollector

	// mu protects resourceKey, keyGen and pollInterval for dynamic updates.
	mu           sync.Mutex
	pollInterval time.Duration

	// rejectedInterval is the last invalid interval that doRegister logged,
	// or zero. The mutex of ExternalWatcher guards it.
	rejectedInterval time.Duration

	// intervalChanged wakes up run after pollInterval changed. A new resourceKey
	// does it too, because it ends a backoff.
	intervalChanged chan struct{}

	// pollRequested wakes up run after a PollNow call.
	pollRequested chan struct{}

	// jitter is the poll jitter factor. Each sleep is stretched by a
	// random amount in [0, jitter*interval).
	jitter float64

	// pollTimeout limits one poll. Zero means no limit.
	pollTimeout time.Duration

	// limit is shared by all resources. Nil means no limit.
	limit *pollLimit

	// failingSince is the end of the first failed poll since the last answer of
	// the external API, or zero. backoff is the time that the last failed poll
	// adds to pollInterval. Only the goroutine of run uses them.
	failingSince time.Time
	backoff      time.Duration

	// maxBackoff limits pollInterval plus backoff.
	maxBackoff time.Duration

	// driftMu protects lastDrift. It is separate from mu so that callers
	// of LastDrift do not contend with poll-interval updates. When both are
	// needed, take mu first.
	driftMu   sync.RWMutex
	lastDrift *DriftInfo
}

func newResourceWatcher(
	key types.NamespacedName,
	resourceKey any,
	pollInterval time.Duration,
	jitter float64,
	fetcher ResourceStateFetcher,
	comparator StateComparator,
	logger logr.Logger,
	metrics *metricsCollector,
) *resourceWatcher {
	return &resourceWatcher{
		intervalChanged: make(chan struct{}, 1),
		pollRequested:   make(chan struct{}, 1),
		key:             key,
		resourceKey:     resourceKey,
		pollInterval:    pollInterval,
		jitter:          jitter,
		fetcher:         fetcher,
		comparator:      comparator,
		logger:          logger,
		metrics:         metrics,
	}
}

func (rw *resourceWatcher) start(parentCtx context.Context, queue workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	ctx, cancel := context.WithCancel(parentCtx)
	rw.cancel = cancel
	rw.queue = queue
	rw.running = true
	go func() {
		rw.run(ctx)
		if rw.onExit != nil {
			rw.onExit()
		}
	}()
}

func (rw *resourceWatcher) stop() {
	rw.mu.Lock()
	rw.stopped = true
	rw.mu.Unlock()
	if rw.cancel != nil {
		rw.cancel()
	}
	rw.running = false
}

// updateConfig re-configures a running watcher. The next poll uses the new
// key, and a new interval also changes the wait that is already running.
func (rw *resourceWatcher) updateConfig(resourceKey any, pollInterval time.Duration) {
	rw.setResourceKey(resourceKey)
	rw.mu.Lock()
	defer rw.mu.Unlock()
	if rw.pollInterval == pollInterval {
		return
	}
	rw.pollInterval = pollInterval
	rw.signalIntervalChanged()
}

func (rw *resourceWatcher) signalIntervalChanged() {
	select {
	case rw.intervalChanged <- struct{}{}:
	default: // run did not see the last change yet and will read this value
	}
}

// setResourceKey points the watcher at resourceKey. A new key drops the
// recorded drift and ends a backoff, because both are about the previous
// resource.
func (rw *resourceWatcher) setResourceKey(resourceKey any) {
	rw.mu.Lock()
	defer rw.mu.Unlock()
	// DeepEqual because ResourceKey can be a struct that != panics on.
	if reflect.DeepEqual(rw.resourceKey, resourceKey) {
		return
	}
	rw.resourceKey = resourceKey
	rw.keyGen++
	rw.clearLastDrift()
	rw.signalIntervalChanged()
}

// currentResourceKey returns the resource key and its generation.
func (rw *resourceWatcher) currentResourceKey() (any, uint64) {
	rw.mu.Lock()
	defer rw.mu.Unlock()
	return rw.resourceKey, rw.keyGen
}

func (rw *resourceWatcher) currentPollInterval() time.Duration {
	rw.mu.Lock()
	defer rw.mu.Unlock()
	return rw.pollInterval
}

func (rw *resourceWatcher) getLastDrift() (DriftInfo, bool) {
	rw.driftMu.RLock()
	defer rw.driftMu.RUnlock()
	if rw.lastDrift == nil {
		return DriftInfo{}, false
	}
	return *rw.lastDrift, true
}

func (rw *resourceWatcher) setLastDrift(info DriftInfo) {
	rw.driftMu.Lock()
	defer rw.driftMu.Unlock()
	rw.lastDrift = &info
}

func (rw *resourceWatcher) clearLastDrift() {
	rw.driftMu.Lock()
	defer rw.driftMu.Unlock()
	rw.lastDrift = nil
}

// requestPoll asks run for one more poll. It never blocks.
func (rw *resourceWatcher) requestPoll() {
	select {
	case rw.pollRequested <- struct{}{}:
	default: // run did not see the last call yet, and one poll serves both
	}
}

// dropPollRequest forgets a PollNow call that run did not see yet.
func (rw *resourceWatcher) dropPollRequest() {
	select {
	case <-rw.pollRequested:
	default:
	}
}

func (rw *resourceWatcher) run(ctx context.Context) {
	next := time.Now().Add(rw.initialDelay()) // the next regular poll
	var lastPoll time.Time
	var extra pollNowSchedule
	// A poll for PollNow can already be due when a slow poll ends. Without this
	// check, select could start it although the watcher was stopped.
	for ctx.Err() == nil {
		wakeUp, pollRequested := next, rw.pollRequested
		if !extra.due.IsZero() {
			// Later calls stay in the channel until the poll for this one is
			// done, because that poll can be too early for them.
			pollRequested = nil
			if extra.due.Before(next) {
				wakeUp = extra.due
			}
		}
		select {
		case <-ctx.Done():
			return
		// time.After instead of ticker for dynamic intervals
		case <-time.After(time.Until(wakeUp)):
			release := rw.limit.acquire(ctx, rw)
			if lastPoll.IsZero() {
				rw.dropPollRequest() // it came before the first poll, see below
			}
			start := time.Now()
			rw.poll(ctx)
			release()
			lastPoll = time.Now()
			next = lastPoll.Add(rw.nextDelay())
			extra.polled(start)
		case <-rw.intervalChanged:
			rw.endBackoff()
			// Wait for the rest of the new interval. If the poll is already
			// due, still spread it: many CRs can change at the same time.
			next = time.Now().Add(max(rw.nextDelay()-time.Since(lastPoll), rw.initialDelay()))
		case <-pollRequested:
			// After a restart, each reconcile can call PollNow. That must not
			// undo the spread of the first polls, and not double them.
			if !lastPoll.IsZero() {
				extra.request(rw.jitter > 0)
			}
		}
	}
}

// nextDelay returns the poll interval, stretched by the jitter. After failed
// polls it adds the time of the backoff.
func (rw *resourceWatcher) nextDelay() time.Duration {
	interval := rw.currentPollInterval()
	if rw.jitter <= 0 {
		// wait.Jitter treats a non-positive factor as 1.0, so only call it
		// when jitter is actually enabled.
		return interval + rw.backoff
	}
	return wait.Jitter(interval, rw.jitter) + rw.backoff
}

// initialDelay returns a random delay for the first poll. At startup all
// resources are registered at almost the same time, and without a delay each
// of them would call the external API at once. DefaultPollInterval caps the
// delay, so that a resource with a long interval doesn't wait long for it.
func (rw *resourceWatcher) initialDelay() time.Duration {
	if rw.jitter <= 0 {
		return 0
	}
	base := min(rw.currentPollInterval(), DefaultPollInterval)
	return wait.Jitter(base, rw.jitter) - base
}

// updateStatus runs the optional status callback. Like an error, a panic in
// it is only logged, so that it can't stop drift detection.
func (rw *resourceWatcher) updateStatus(ctx context.Context, rawExternal any) {
	updater, ok := rw.fetcher.(ResourceStatusUpdater)
	if !ok {
		return
	}
	defer recoverPanic(rw.logger, "recovered from panic during status update", nil)
	if err := updater.UpdateResourceStatus(ctx, rw.key, rawExternal); err != nil {
		rw.logger.Error(err, "failed to update resource status")
	}
}

// describeDrift returns the comparator's diff text. The text is optional, so
// a panic in Diff must not stop the reconcile for drift we already found.
func (rw *resourceWatcher) describeDrift(desired, actual any) (diff string) {
	defer recoverPanic(rw.logger, "recovered from panic in comparator Diff", func() {
		diff = "diff unavailable: comparator panicked"
	})
	return rw.comparator.Diff(desired, actual)
}

// startBackoff notes a failed poll. It returns the wait until the next poll, for
// the log.
//
// The longest wait is the poll interval plus the time since the first failure.
// So it about doubles with each failed poll. A count of the failures would do the
// same, but each failed poll for PollNow would also double it.
//
// With jitter, the wait is random between half of the longest wait and all of it.
// The normal jitter is too small here: if an API fails at regular times, polls
// that always wait the same time can meet each failure.
func (rw *resourceWatcher) startBackoff() (retryIn string) {
	if rw.failingSince.IsZero() {
		rw.failingSince = time.Now()
	}
	interval := rw.currentPollInterval()
	next := max(interval, min(interval+time.Since(rw.failingSince), rw.maxBackoff))
	if rw.jitter > 0 {
		next = max(interval, wait.Jitter(next/2, 1))
	}
	rw.backoff = next - interval
	return next.Round(time.Millisecond).String()
}

// endBackoff notes that the external API gave an answer.
func (rw *resourceWatcher) endBackoff() {
	rw.failingSince, rw.backoff = time.Time{}, 0
}

func (rw *resourceWatcher) poll(ctx context.Context) {
	if ctx.Err() != nil {
		return // stopped while the poll waited for a free place
	}
	ns, name := rw.key.Namespace, rw.key.Name
	waiting := false // for a usable answer of the external API

	// Contain panics from user code (fetcher, comparator) to this cycle
	// instead of letting them kill the process.
	defer recoverPanic(rw.logger, "recovered from panic during poll cycle", func() {
		rw.metrics.incPollTotal(ns, name, "panic")
		if waiting {
			rw.startBackoff()
		}
	})

	// One limit for the whole poll, not one per call: the external resource
	// can still need its context after the fetch, for example to read a body.
	ctx, cancel := withTimeout(ctx, rw.pollTimeout, rw.logger,
		"the poll still runs at twice the poll timeout, and the next poll waits for it. Does a fetcher method ignore its context?")
	defer cancel()

	desired, err := rw.fetcher.GetDesiredState(ctx, rw.key)
	inProgress := errors.Is(err, ErrInProgress)
	if err != nil && !inProgress {
		// This tells nothing about the external API, so the backoff stays.
		rw.logger.Error(err, "failed to fetch desired state")
		rw.metrics.incPollTotal(ns, name, "error")
		return
	}

	polledKey, keyGen := rw.currentResourceKey()
	waiting = true
	fetchStart := time.Now()
	rawExternal, err := rw.fetcher.FetchExternalResource(ctx, polledKey)
	rw.metrics.observeFetchDuration(ns, name, time.Since(fetchStart))
	if !rw.isCurrent(keyGen) {
		rw.logger.V(1).Info("resource was unregistered or got a new external ID during the poll, discarding the result")
		rw.metrics.incPollTotal(ns, name, "success")
		return
	}
	if err != nil {
		notFound := errors.Is(err, ErrExternalResourceNotFound)
		// The change can be the replacement of the resource, so a missing one
		// is not drift. If it is really gone, a poll after the change finds it.
		if errors.Is(err, ErrInProgress) || inProgress && notFound {
			rw.skipInProgress(!notFound)
			return
		}
		if notFound {
			waiting = false
			rw.handleNotFound(ctx, polledKey, keyGen)
			return
		}
		rw.logger.Error(err, "failed to fetch external resource state", "retryIn", rw.startBackoff())
		rw.metrics.incFetchExternalErrors(ns, name)
		rw.metrics.incPollTotal(ns, name, "error")
		return
	}

	rw.updateStatus(ctx, rawExternal)

	if inProgress {
		rw.skipInProgress(true)
		return
	}
	if desired == nil {
		// Nothing to compare: the fetcher skips drift detection for this one.
		rw.endBackoff()
		rw.clearLastDrift()
		rw.metrics.incPollTotal(ns, name, "success")
		return
	}

	actual, err := rw.fetcher.TransformExternalState(rawExternal)
	if errors.Is(err, ErrInProgress) {
		rw.skipInProgress(true)
		return
	}
	if err != nil {
		// Also a backoff, because a fetcher can read the answer of the external
		// API only here.
		rw.logger.Error(err, "failed to transform external state", "retryIn", rw.startBackoff())
		rw.metrics.incPollTotal(ns, name, "error")
		return
	}
	waiting = false
	rw.endBackoff()

	drifted, err := rw.comparator.HasDrifted(desired, actual)
	if err != nil {
		rw.logger.Error(err, "failed to compare states")
		rw.metrics.incPollTotal(ns, name, "error")
		return
	}

	if drifted {
		rw.logger.V(1).Info("drift detected, triggering reconciliation")

		rw.reportDrift(keyGen, DriftInfo{
			Key:        rw.key,
			DetectedAt: time.Now(),
			Reason:     DriftReasonStateMismatch,
			Diff:       rw.describeDrift(desired, actual),
		})
	} else {
		rw.clearLastDrift()
	}

	rw.metrics.incPollTotal(ns, name, "success")
}

// skipInProgress ends a poll that found a change in progress. LastDrift stays,
// because the poll compared nothing. The exception is an old not-found, if the
// poll found the resource (exists): a reconciler that still sees it can create
// the resource a second time.
func (rw *resourceWatcher) skipInProgress(exists bool) {
	rw.endBackoff()
	if d, ok := rw.getLastDrift(); ok && exists && d.Reason == DriftReasonNotFound {
		rw.clearLastDrift() // only this goroutine records drift, so it is still d
	}
	rw.logger.V(1).Info("a change is in progress, skipping the comparison")
	rw.metrics.incPollTotal(rw.key.Namespace, rw.key.Name, "in_progress")
}

// isCurrent reports whether a poll that read the key at keyGen can still use
// its result.
func (rw *resourceWatcher) isCurrent(keyGen uint64) bool {
	rw.mu.Lock()
	defer rw.mu.Unlock()
	return !rw.stopped && rw.keyGen == keyGen
}

// reportDrift records the drift and enqueues a reconcile, unless the watcher
// stopped or the resource key changed since the poll read it. It holds mu
// throughout, so a concurrent key change either prevents the report or
// clears it, and nothing is enqueued after stop returns.
func (rw *resourceWatcher) reportDrift(keyGen uint64, info DriftInfo) {
	rw.mu.Lock()
	defer rw.mu.Unlock()
	if rw.stopped || rw.keyGen != keyGen {
		return
	}
	rw.metrics.incDriftDetected(rw.key.Namespace, rw.key.Name)
	rw.setLastDrift(info)
	if rw.queue != nil {
		rw.queue.Add(reconcile.Request{NamespacedName: rw.key})
		rw.logger.V(2).Info("reconcile request enqueued")
	}
}

// handleNotFound reports a removed external resource, unless polledKey is
// out of date. The CR may point at a new ID that an EventFilter kept from
// reaching us, and reporting that as a removal would repeat on every poll.
func (rw *resourceWatcher) handleNotFound(ctx context.Context, polledKey any, keyGen uint64) {
	ns, name := rw.key.Namespace, rw.key.Name
	rw.endBackoff()

	if rw.resolveKey != nil {
		latest, err := rw.resolveKey(ctx)
		if err != nil {
			rw.logger.Error(err, "failed to confirm external resource ID")
			rw.metrics.incPollTotal(ns, name, "error")
			return
		}
		// DeepEqual because ResourceKey can be a struct that != panics on.
		if !reflect.DeepEqual(latest, polledKey) {
			// The new ID can be empty until the resource is provisioned again.
			// Don't switch to it: only a not-found looks the ID up again, so
			// any other error for a wrong ID would keep us on it forever.
			if !rw.fetcher.IsResourceReadyToWatch(ctx, rw.key) {
				rw.logger.V(1).Info("external resource ID changed and the resource is not ready, waiting until it is")
				rw.metrics.incPollTotal(ns, name, "success")
				rw.waitUntilReady()
				return
			}
			rw.logger.V(1).Info("external resource ID changed, switching to it")
			rw.setResourceKey(latest)
			rw.metrics.incPollTotal(ns, name, "success")
			return
		}
	}

	rw.logger.V(1).Info("external resource not found, triggering reconciliation")
	rw.metrics.incPollTotal(ns, name, "not_found")

	rw.reportDrift(keyGen, DriftInfo{
		Key:        rw.key,
		DetectedAt: time.Now(),
		Reason:     DriftReasonNotFound,
		Diff:       ErrExternalResourceNotFound.Error(),
	})
}
