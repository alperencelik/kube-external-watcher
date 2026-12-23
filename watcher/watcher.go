package watcher

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sync"
	"time"

	"github.com/go-logr/logr"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/workqueue"
	ctrllog "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"
)

// ExternalWatcher manages per-resource watcher goroutines and integrates
// with controller-runtime by implementing source.Source. It is wired into
// a controller via WatchesRawSource(ew), at which point the controller
// calls Start with its workqueue and the watcher enqueues
// reconcile.Requests directly when drift is detected.
//
// It implements:
//   - source.Source (Start)
//   - WatcherManager (Register, Unregister, IsRegistered)
type ExternalWatcher struct {
	fetcher    ResourceStateFetcher
	comparator StateComparator

	defaultPollInterval time.Duration
	pollJitter          float64
	pollTimeout         time.Duration
	maxPollBackoff      time.Duration
	pollLimit           *pollLimit
	logger              logr.Logger
	metrics             *metricsCollector

	mu       sync.RWMutex
	watchers map[types.NamespacedName]*resourceWatcher

	// expiring holds removed watchers whose metric series still exist.
	// Guarded by mu.
	expiring map[types.NamespacedName]*resourceWatcher

	// autoRegister holds optional auto-registration config. When set,
	// Start hooks into the cache informer to auto-register/unregister.
	autoRegister *autoRegisterConfig

	// started indicates whether Start has been called.
	started bool
	ctx     context.Context
	queue   workqueue.TypedRateLimitingInterface[reconcile.Request]
}

// Compile-time interface checks.
var (
	_ WatcherManager = (*ExternalWatcher)(nil)
	_ source.Source  = (*ExternalWatcher)(nil)
)

// NewExternalWatcher creates a new ExternalWatcher with the given fetcher
// and options. The returned watcher should be wired into a controller via
// WatchesRawSource(watcher); controller-runtime will call Start when the
// controller starts.
func NewExternalWatcher(fetcher ResourceStateFetcher, opts ...Option) *ExternalWatcher {
	w := &ExternalWatcher{
		fetcher:             fetcher,
		pollTimeout:         DefaultPollTimeout,
		maxPollBackoff:      defaultMaxPollBackoff,
		comparator:          NewDeepEqualComparator(),
		defaultPollInterval: DefaultPollInterval,
		pollJitter:          DefaultPollJitter,
		logger:              ctrllog.Log.WithName("external-watcher"),
		watchers:            make(map[types.NamespacedName]*resourceWatcher),
		expiring:            make(map[types.NamespacedName]*resourceWatcher),
	}
	for _, opt := range opts {
		opt(w)
	}
	return w
}

// String names the watcher in the logs and errors of controller-runtime.
// Without it, they print the whole struct, with the fields of the fetcher.
func (w *ExternalWatcher) String() string {
	if w.autoRegister == nil {
		return "external watcher"
	}
	switch obj := w.autoRegister.obj.(type) {
	case *unstructured.Unstructured, *metav1.PartialObjectMetadata:
		return fmt.Sprintf("external watcher: %s", obj.GetObjectKind().GroupVersionKind())
	default:
		return fmt.Sprintf("external watcher: %T", obj)
	}
}

// Start implements source.Source. Called by controller-runtime when the
// owning controller starts. It sets up the auto-register informer (if
// configured), spawns pre-registered resource watchers, and returns. With
// auto-register it waits for the informer, and for the CRD if that is not
// installed yet. Drift events are enqueued onto queue as reconcile.Requests.
func (w *ExternalWatcher) Start(ctx context.Context, queue workqueue.TypedRateLimitingInterface[reconcile.Request]) error {
	// Make sure users can call start only once
	w.mu.Lock()
	if w.started {
		w.mu.Unlock()
		return errors.New("external watcher: Start called more than once")
	}
	w.started = true
	w.ctx = ctx
	w.queue = queue
	if w.defaultPollInterval < minPollInterval {
		w.logger.Error(nil, "default poll interval is too short, using the built-in default. Does the value have the right unit?",
			"pollInterval", w.defaultPollInterval.String(), "default", DefaultPollInterval.String())
	}
	w.mu.Unlock()

	if w.autoRegister != nil {
		if err := setupAutoRegister(ctx, w); err != nil {
			return fmt.Errorf("external watcher start: %w", err)
		}
	}

	w.mu.Lock()
	for key, rw := range w.watchers {
		if !rw.running {
			rw.start(ctx, queue)
			w.logger.V(1).Info("started pre-registered resource watcher",
				"resource", key.String())
		}
	}
	w.mu.Unlock()

	go w.shutdownOnContextDone(ctx)

	return nil
}

// shutdownOnContextDone waits for ctx cancellation and cleans up all
// running resource watchers and pending readiness retries.
func (w *ExternalWatcher) shutdownOnContextDone(ctx context.Context) {
	<-ctx.Done()

	if w.autoRegister != nil {
		w.cancelAllReadinessRetries()
	}

	w.mu.Lock()
	defer w.mu.Unlock()
	for key, rw := range w.watchers {
		rw.stop()
		w.logger.V(1).Info("stopped resource watcher", "resource", key.String())
	}
	w.watchers = make(map[types.NamespacedName]*resourceWatcher)
	w.metrics.resetRegisteredResources()
}

// Register starts watching the external state for the given resource.
// If the resource is already registered, its configuration is updated
// without restarting the watcher goroutine. Goroutine-safe.
//
// When WithAutoRegister is enabled, this method is a no-op — auto-register
// manages the full lifecycle via informer events. Use one approach per
// watcher instance, not both.
func (w *ExternalWatcher) Register(key types.NamespacedName, config ResourceConfig) {
	if w.autoRegister != nil {
		w.logger.Info(
			"Register called while WithAutoRegister is enabled; "+
				"call ignored — use either auto-register or manual Register/Unregister, not both",
			"resource", key.String(),
		)
		return
	}
	w.doRegister(key, config)
}

// minPollInterval rejects intervals with a wrong unit. A CRD field of type
// time.Duration reads 30 as 30 nanoseconds, and polling that often floods the
// external API.
const minPollInterval = time.Millisecond

func (w *ExternalWatcher) doRegister(key types.NamespacedName, config ResourceConfig) {
	w.mu.Lock()
	defer w.mu.Unlock()

	pollInterval := w.defaultPollInterval
	if pollInterval < minPollInterval {
		pollInterval = DefaultPollInterval // Start logs the invalid default
	}
	existing, registered := w.watchers[key]
	// Use config.PollInterval if set and valid. Otherwise, use the default.
	var rejected time.Duration
	if config.PollInterval >= minPollInterval {
		pollInterval = config.PollInterval
	} else {
		rejected = config.PollInterval
	}
	// Reconcilers call Register each time, so log an invalid value only once.
	if rejected != 0 && (!registered || existing.rejectedInterval != rejected) {
		w.logger.Error(nil, "poll interval is too short, using the default. Does the value have the right unit?",
			"resource", key.String(), "pollInterval", rejected.String(), "default", pollInterval.String())
	}

	if registered {
		existing.rejectedInterval = rejected
		// ResourceKey changes when the CR points at a recreated external
		// resource; dropping it here would poll the old one forever.
		existing.updateConfig(config.ResourceKey, pollInterval)
		w.logger.V(1).Info("updated resource watcher config",
			"resource", key.String(), "pollInterval", pollInterval)
		return
	}

	rw := newResourceWatcher(key, config.ResourceKey, pollInterval, w.pollJitter,
		w.fetcher, w.comparator, w.logger.WithValues("resource", key.String()),
		w.metrics)
	rw.pollTimeout = w.pollTimeout
	rw.maxBackoff = w.maxPollBackoff
	rw.limit = w.pollLimit
	rw.rejectedInterval = rejected
	if w.autoRegister != nil {
		rw.resolveKey = func(ctx context.Context) (any, error) {
			return w.latestResourceKey(ctx, key)
		}
		rw.waitUntilReady = func() { w.unregisterUntilReady(rw) }
	}

	w.watchers[key] = rw
	w.metrics.incRegisteredResources()
	delete(w.expiring, key)
	rw.onExit = func() { w.expireMetrics(rw) }

	if w.started {
		rw.start(w.ctx, w.queue)
		w.logger.V(1).Info("started resource watcher",
			"resource", key.String(), "pollInterval", pollInterval)
	}
}

// Unregister stops watching the external state for the given resource.
// No-op if the key is not registered. Goroutine-safe.
//
// When WithAutoRegister is enabled, the resource is unregistered immediately
// but may be re-registered automatically on the next informer event if the
// resource still exists and is ready. This allows controllers to temporarily
// stop watching during operations like deletion or terminal errors. A status
// write by the controller is also an informer event. Use an EventFilter to
// ignore status-only updates, or that write registers the resource again.
func (w *ExternalWatcher) Unregister(key types.NamespacedName) {
	if w.autoRegister != nil {
		w.cancelReadinessRetry(key)
	}
	w.doUnregister(key)
}

func (w *ExternalWatcher) doUnregister(key types.NamespacedName) {
	w.mu.Lock()
	defer w.mu.Unlock()

	if rw, ok := w.watchers[key]; ok {
		rw.stop()
		delete(w.watchers, key)
		w.metrics.decRegisteredResources()
		w.logger.V(1).Info("unregistered resource watcher", "resource", key.String())
	}
}

// metricsRetention is how long the metric series of a resource stay after its
// last poll. Prometheus reads metrics only once per scrape interval, so an
// immediate removal would lose the values since the last scrape. 15 minutes
// also covers slow scrape intervals and a short outage of Prometheus.
const metricsRetention = 15 * time.Minute

// expireMetrics removes the metric series of rw after metricsRetention, unless
// the resource is registered again before that. The goroutine of rw calls it
// last, so that a poll in flight can't create the series again.
func (w *ExternalWatcher) expireMetrics(rw *resourceWatcher) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if _, ok := w.watchers[rw.key]; ok || w.metrics == nil {
		return
	}
	w.expiring[rw.key] = rw
	time.AfterFunc(metricsRetention, func() {
		w.mu.Lock()
		defer w.mu.Unlock()
		// Another watcher here means that a later removal has its own timer.
		if w.expiring[rw.key] == rw {
			delete(w.expiring, rw.key)
			w.metrics.deleteResource(rw.key.Namespace, rw.key.Name)
		}
	})
}

// IsRegistered returns whether a resource is currently being watched.
func (w *ExternalWatcher) IsRegistered(key types.NamespacedName) bool {
	w.mu.RLock()
	defer w.mu.RUnlock()
	_, ok := w.watchers[key]
	return ok
}

// PollNow polls the given resource 1 to 2 seconds after the call, and not only
// after its poll interval. Call it when your reconciler completed a change, so
// that LastDrift is correct soon, or when the external system reports a change,
// for example with a webhook.
//
// The wait gives the informer cache time to show a status write that you did
// before the call. The poll of a call never starts less than 1 second after it.
// Calls at the same moment share one or two polls.
//
// If the calls continue, the time between their polls doubles, up to 30
// seconds. After 30 seconds without such a poll, the next call is fast again.
// So a reconciler that calls PollNow for drift that it can't fix does not flood
// the external API.
//
// It also polls while the resource waits longer because its polls failed. So call
// it when you fixed the cause, for example a wrong password. If the poll fails
// again, the backoff continues. See WithMaxPollBackoff.
//
// It does nothing if the resource is not registered. This is also the case
// while auto-register waits for IsResourceReadyToWatch, and on a replica that
// does not poll because it is not the leader. It also does nothing before the
// first poll of a resource. That poll comes soon, but it can still read the old
// status, and then the next regular poll does the comparison. PollNow never
// blocks. Goroutine-safe.
func (w *ExternalWatcher) PollNow(key types.NamespacedName) {
	w.mu.RLock()
	rw, ok := w.watchers[key]
	w.mu.RUnlock()
	if !ok {
		w.logger.V(1).Info("PollNow ignored, the resource is not registered", "resource", key.String())
		return
	}
	rw.requestPoll()
}

// LastDrift returns the most recently observed drift for the given
// resource, if any. It is intended to be called from a reconciler. The
// returned DriftInfo carries the timestamp and the diff text from the
// StateComparator. The bool return is false when the resource is not
// registered or its last poll observed no drift.
//
// The watcher clears the entry when a later poll finds the states matching
// again. Until that poll, a reconcile for any other reason also sees the
// drift, even if it is already fixed. It also clears the entry when a poll
// finds the resource but GetDesiredState returned nil, nil, and when the
// ResourceKey changes, because the drift was about the previous external
// resource. A poll that ends with ErrInProgress or another error keeps the
// entry. But ErrInProgress clears a DriftReasonNotFound if the poll found the
// resource. Goroutine-safe.
func (w *ExternalWatcher) LastDrift(key types.NamespacedName) (DriftInfo, bool) {
	w.mu.RLock()
	rw, ok := w.watchers[key]
	ctx := w.ctx
	w.mu.RUnlock()
	if !ok {
		return DriftInfo{}, false
	}
	watchedKey, _ := rw.currentResourceKey()
	info, ok := rw.getLastDrift()
	if ok && rw.resolveKey != nil {
		// The reconciler can see a new ID in the CR before the auto-register
		// handler has processed the same update.
		latest, err := rw.resolveKey(ctx)
		if err == nil && !reflect.DeepEqual(latest, watchedKey) {
			return DriftInfo{}, false
		}
	}
	return info, ok
}
