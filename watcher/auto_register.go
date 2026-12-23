package watcher

import (
	"context"
	"fmt"
	"reflect"
	"sync"
	"time"

	"github.com/go-logr/logr"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	toolscache "k8s.io/client-go/tools/cache"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// ConfigExtractorFn extracts a ResourceConfig from a Kubernetes object.
// Used with WithAutoRegister to automatically register resources when
// they are created or updated, and unregister them when deleted.
//
// Readiness checking is handled separately by the fetcher's
// IsResourceReadyToWatch method — see ResourceStateFetcher.
type ConfigExtractorFn func(obj client.Object) ResourceConfig

// EventFilter provides optional predicates to filter informer events
// before auto-register processes them. If a predicate returns false,
// the event is skipped entirely (the handler logic does not run).
// Nil functions are treated as "allow all" — only set the ones you
// need to filter.
type EventFilter struct {
	// Add is called on informer Add events. Return false to skip.
	Add func(obj client.Object) bool

	// Update is called on informer Update events. Return false to skip.
	// Both the old and new object are provided for comparison
	// (e.g. generation change, annotation diff).
	Update func(oldObj, newObj client.Object) bool

	// Delete is called on informer Delete events. Return false to skip.
	Delete func(obj client.Object) bool
}

// ReadinessRetryConfig holds parameters for the readiness retry loop
// that re-checks IsResourceReadyToWatch with exponential backoff when
// a resource is not ready during auto-registration. Zero values use
// defaults (InitialInterval: 10s, MaxInterval: 10m, MaxRetries: 0/unlimited,
// Jitter: 0.1).
type ReadinessRetryConfig struct {
	// InitialInterval is the delay before the first retry. Default: 10s.
	InitialInterval time.Duration

	// MaxInterval is the backoff cap. Default: 10m.
	MaxInterval time.Duration

	// MaxRetries is the maximum number of retry attempts. 0 = unlimited
	// (stopped by context cancellation or resource deletion). Default: 0.
	MaxRetries int

	// Jitter is the jitter factor applied to each retry sleep: the
	// effective delay is a random duration in
	// [interval, interval+Jitter*interval).
	Jitter *float64
}

const DefaultReadinessRetryJitter = 0.1

func (c ReadinessRetryConfig) withDefaults() ReadinessRetryConfig {
	if c.InitialInterval <= 0 {
		c.InitialInterval = 10 * time.Second
	}
	if c.MaxInterval <= 0 {
		c.MaxInterval = 10 * time.Minute
	}
	if c.Jitter == nil || *c.Jitter < 0 {
		jitter := DefaultReadinessRetryJitter
		c.Jitter = &jitter
	}
	return c
}

// autoRegisterConfig holds the configuration for automatic resource
// registration via cache informer events.
type autoRegisterConfig struct {
	cache     cache.Cache
	obj       client.Object
	extractor ConfigExtractorFn
	filter    *EventFilter

	retryConfig ReadinessRetryConfig

	// checks limits how many readiness checks run at the same time because
	// of an event.
	checks chan struct{}

	// mu guards retries. Cancelling a retry happens under mu, so a retry
	// that holds mu and sees its context alive has not been cancelled.
	mu      sync.Mutex
	retries map[types.NamespacedName]*readinessRetry
}

// maxReadinessChecks is how many readiness checks can run at the same time
// because of an event. A check often calls the external API. After a restart
// all resources get an event, and they must not all call it at once.
const maxReadinessChecks = 10

// readinessRetry is the goroutine that checks one resource until it is ready.
// The pointer is its identity: a finished retry must not remove a newer one
// for the same key.
type readinessRetry struct {
	cancel context.CancelFunc

	// again asks for a check now, because the resource had an event. An event
	// must not cancel a check that already runs: if events come faster than a
	// check ends, no check would ever end. Send only under the mutex.
	again chan struct{}
}

func (r *readinessRetry) checkAgain() {
	select {
	case r.again <- struct{}{}:
	default: // already asked
	}
}

// crdRetryInterval is how often to look again for a missing CRD.
// controller-runtime uses the same value for its own watches.
const crdRetryInterval = 10 * time.Second

// waitForInformer returns the informer for the auto-register type. If the CRD
// is not installed yet, it tries again, like the watches of controller-runtime
// do. The controller gives up after its CacheSyncTimeout.
func (w *ExternalWatcher) waitForInformer(ctx context.Context) (informer cache.Informer, err error) {
	err = wait.PollUntilContextCancel(ctx, crdRetryInterval, true, func(ctx context.Context) (bool, error) {
		var err error
		informer, err = w.autoRegister.cache.GetInformer(ctx, w.autoRegister.obj)
		if meta.IsNoMatchError(err) {
			w.logger.Error(err, "auto-register: the CRD is not installed, trying again", "retryIn", crdRetryInterval.String())
			return false, nil
		}
		return err == nil, err
	})
	return informer, err
}

// setupAutoRegister hooks into the cache informer for the configured
// object type and registers/unregisters resources automatically.
func setupAutoRegister(ctx context.Context, w *ExternalWatcher) error {
	informer, err := w.waitForInformer(ctx)
	if err != nil {
		return fmt.Errorf("auto-register: failed to get informer: %w", err)
	}

	filter := w.autoRegister.filter

	// User code runs in these handlers, and client-go lets a panic in them
	// crash the process. Each handler contains it for its own event.
	const panicMsg = "recovered from panic in auto-register event handler"

	// The informer calls the handlers one by one. A readiness check can be
	// slow, so it runs in the goroutine of its resource and not here.
	_, err = informer.AddEventHandler(toolscache.ResourceEventHandlerFuncs{
		AddFunc: func(obj interface{}) {
			defer recoverPanic(w.logger, panicMsg, nil)
			cObj, ok := obj.(client.Object)
			if !ok {
				return
			}
			if filter != nil && filter.Add != nil && !filter.Add(cObj) {
				return
			}
			w.checkReadiness(ctx, client.ObjectKeyFromObject(cObj))
		},
		UpdateFunc: func(oldObj, newObj interface{}) {
			defer recoverPanic(w.logger, panicMsg, nil)
			cOld, okOld := oldObj.(client.Object)
			cNew, okNew := newObj.(client.Object)
			if !okOld || !okNew {
				return
			}
			if filter != nil && filter.Update != nil && !filter.Update(cOld, cNew) {
				return
			}
			w.checkReadiness(ctx, client.ObjectKeyFromObject(cNew))
		},
		DeleteFunc: func(obj interface{}) {
			defer recoverPanic(w.logger, panicMsg, nil)
			if d, ok := obj.(toolscache.DeletedFinalStateUnknown); ok {
				obj = d.Obj
			}
			cObj, ok := obj.(client.Object)
			if !ok {
				return
			}
			if filter != nil && filter.Delete != nil && !filter.Delete(cObj) {
				return
			}
			key := client.ObjectKeyFromObject(cObj)
			w.cancelReadinessRetry(key)
			w.doUnregister(key)
			w.logger.V(1).Info("auto-unregistered resource", "resource", key.String())
		},
	})
	if err != nil {
		return fmt.Errorf("auto-register: failed to add event handler: %w", err)
	}

	w.logger.Info("auto-register enabled for informer")
	return nil
}

// checkReadiness checks the resource now, in the background, and registers or
// unregisters it. While it is not ready, it checks again with backoff.
func (w *ExternalWatcher) checkReadiness(ctx context.Context, key types.NamespacedName) {
	w.startReadinessRetry(ctx, key, true)
}

// startReadinessRetry starts a per-resource goroutine that re-checks
// IsResourceReadyToWatch with exponential backoff. Once ready, it extracts
// config from the latest cached object and registers it. The first check runs
// immediately if now is set, and else after the first backoff interval. If
// key already has such a goroutine, that one checks again immediately.
func (w *ExternalWatcher) startReadinessRetry(ctx context.Context, key types.NamespacedName, now bool) {
	ar := w.autoRegister
	ar.mu.Lock()
	defer ar.mu.Unlock()
	if r, exists := ar.retries[key]; exists {
		r.checkAgain()
		return
	}
	retryCtx, cancel := context.WithCancel(ctx)
	self := &readinessRetry{cancel: cancel, again: make(chan struct{}, 1)}
	if now {
		self.checkAgain()
	}
	ar.retries[key] = self

	go func() {
		defer func() {
			cancel()
			ar.mu.Lock()
			if ar.retries[key] == self {
				delete(ar.retries, key)
			}
			ar.mu.Unlock()
		}()
		w.retryReadiness(retryCtx, key, self)
	}()
}

// retryReadiness is the loop of a readinessRetry. It returns when the resource
// is registered or deleted, or when no retries are left.
func (w *ExternalWatcher) retryReadiness(ctx context.Context, key types.NamespacedName, self *readinessRetry) {
	cfg := w.autoRegister.retryConfig
	logger := w.logger.WithValues("resource", key.String())

	jitter := DefaultReadinessRetryJitter
	if cfg.Jitter != nil {
		jitter = *cfg.Jitter
	}
	interval := cfg.InitialInterval
	attempts := 0 // retries since the last event
	for {
		delay := interval
		if jitter > 0 {
			// wait.Jitter treats a non-positive factor as 1.0, so only
			// call it when jitter is actually enabled.
			delay = wait.Jitter(interval, jitter)
		}
		release := func() {}
		select {
		case <-ctx.Done():
			logger.V(2).Info("auto-register: readiness retry cancelled")
			return
		case <-self.again:
			interval = cfg.InitialInterval
			attempts = 0
			release = w.acquireReadinessCheck(ctx)
		case <-time.After(delay):
			// The backoff already spreads the retries, so they need no limit.
			// They must not make the checks of new events wait.
			attempts++
			// Exponential backoff for the next retry
			interval = min(2*interval, cfg.MaxInterval)
		}

		if w.attemptReadinessRetry(ctx, logger, key, self, release) {
			if w.finishReadinessRetry(key, self) {
				logger.V(2).Info("auto-register: readiness check finished", "retries", attempts)
				return
			}
			continue
		}
		logger.V(2).Info("auto-register: resource not ready", "retries", attempts, "nextInterval", interval)

		if cfg.MaxRetries > 0 && attempts >= cfg.MaxRetries && w.finishReadinessRetry(key, self) {
			logger.V(1).Info("auto-register: max retries reached, giving up", "maxRetries", cfg.MaxRetries)
			return
		}
	}
}

// finishReadinessRetry removes self, so that the next event starts a new
// retry. It returns false if an event came during the last check: self must
// then check again, because the answer can be about the older object.
func (w *ExternalWatcher) finishReadinessRetry(key types.NamespacedName, self *readinessRetry) bool {
	ar := w.autoRegister
	ar.mu.Lock()
	defer ar.mu.Unlock()
	if len(self.again) > 0 {
		return false
	}
	if ar.retries[key] == self {
		delete(ar.retries, key)
	}
	return true
}

// acquireReadinessCheck waits until fewer than maxReadinessChecks checks run,
// or until ctx ends. Call the returned func when the check ends. More calls
// of it do nothing.
func (w *ExternalWatcher) acquireReadinessCheck(ctx context.Context) (release func()) {
	checks := w.autoRegister.checks
	select {
	case checks <- struct{}{}:
		return sync.OnceFunc(func() { <-checks })
	case <-ctx.Done():
		return func() {}
	}
}

// isReady calls IsResourceReadyToWatch with a time limit. It calls release at
// that limit, because Go can't stop a check that ignores its context, and such
// checks must not block the checks of all other resources.
func (w *ExternalWatcher) isReady(ctx context.Context, key types.NamespacedName, release func()) bool {
	ctx, cancel := withTimeout(ctx, w.pollTimeout, w.logger.WithValues("resource", key.String()),
		"IsResourceReadyToWatch still runs at twice the poll timeout, and the next check of this resource waits for it. Does it ignore its context?")
	defer cancel()
	defer context.AfterFunc(ctx, release)()
	return w.fetcher.IsResourceReadyToWatch(ctx, key)
}

// attemptReadinessRetry runs one check and reports whether checking can stop.
// It registers a ready resource from the latest cached object, and unregisters
// one that is not ready. A panic in the readiness check or the extractor is a
// failed attempt, so the caller keeps retrying.
func (w *ExternalWatcher) attemptReadinessRetry(ctx context.Context, logger logr.Logger, key types.NamespacedName, self *readinessRetry, release func()) bool {
	defer release()
	defer recoverPanic(logger, "recovered from panic during readiness check", nil)
	if ctx.Err() != nil {
		return false // cancelled, which can also happen in the wait for release
	}

	readFailed := func(err error) bool {
		// A deleted CR never becomes ready. Its Delete event cancels the
		// retry, but not one that a poll started after that event.
		if apierrors.IsNotFound(err) {
			return true
		}
		logger.Error(err, "auto-register: failed to read object from cache")
		return false
	}

	before, err := w.cachedObject(ctx, key)
	if err != nil {
		return readFailed(err)
	}
	if !w.isReady(ctx, key, release) {
		w.unregisterNotReady(ctx, logger, key)
		return false
	}
	obj, err := w.cachedObject(ctx, key)
	if err != nil {
		return readFailed(err)
	}

	ar := w.autoRegister
	config := ar.extractor(obj)
	// If the external resource ID changed during the check, the answer can be
	// about the old one. The new ID can be empty, so don't watch it before a
	// new check. An EventFilter can drop that update, so don't wait for its
	// event. DeepEqual because ResourceKey can be a struct that != panics on.
	idChanged := before.GetResourceVersion() != obj.GetResourceVersion() &&
		!reflect.DeepEqual(ar.extractor(before).ResourceKey, config.ResourceKey)

	// A Delete cancels us under ar.mu before unregistering, so checking
	// ctx under the lock means we either register before its unregister
	// or not at all — never after it.
	ar.mu.Lock()
	defer ar.mu.Unlock()
	if ctx.Err() != nil {
		return true
	}
	if idChanged {
		self.checkAgain()
		return true
	}
	w.doRegister(key, config)
	return true
}

// unregisterNotReady unregisters key, unless ctx was cancelled: a newer retry
// can have registered the resource since then.
func (w *ExternalWatcher) unregisterNotReady(ctx context.Context, logger logr.Logger, key types.NamespacedName) {
	ar := w.autoRegister
	ar.mu.Lock()
	defer ar.mu.Unlock()
	if ctx.Err() != nil || !w.IsRegistered(key) {
		return
	}
	w.doUnregister(key)
	logger.V(1).Info("auto-unregistered resource (no longer ready)")
}

// latestResourceKey returns the external resource ID from the latest
// cached object for key.
func (w *ExternalWatcher) latestResourceKey(ctx context.Context, key types.NamespacedName) (any, error) {
	obj, err := w.cachedObject(ctx, key)
	if err != nil {
		return nil, err
	}
	return w.autoRegister.extractor(obj).ResourceKey, nil
}

// cachedObject returns the latest cached object for key.
func (w *ExternalWatcher) cachedObject(ctx context.Context, key types.NamespacedName) (client.Object, error) {
	obj := w.autoRegister.obj.DeepCopyObject().(client.Object)
	return obj, w.autoRegister.cache.Get(ctx, key, obj)
}

// unregisterUntilReady stops rw and starts a readiness retry in its place. It
// does nothing if rw was already unregistered or replaced.
func (w *ExternalWatcher) unregisterUntilReady(rw *resourceWatcher) {
	w.mu.RLock()
	current := w.watchers[rw.key] == rw
	ctx := w.ctx // not the context of rw, which ends here
	w.mu.RUnlock()
	if !current {
		return
	}
	w.doUnregister(rw.key)
	w.startReadinessRetry(ctx, rw.key, false)
}

// cancelReadinessRetry cancels the retry goroutine for the given key
func (w *ExternalWatcher) cancelReadinessRetry(key types.NamespacedName) {
	ar := w.autoRegister
	ar.mu.Lock()
	defer ar.mu.Unlock()
	if r, ok := ar.retries[key]; ok {
		r.cancel()
		delete(ar.retries, key)
	}
}

// cancelAllReadinessRetries cancels all pending retry goroutines
func (w *ExternalWatcher) cancelAllReadinessRetries() {
	ar := w.autoRegister
	ar.mu.Lock()
	defer ar.mu.Unlock()
	for _, r := range ar.retries {
		r.cancel()
	}
	ar.retries = make(map[types.NamespacedName]*readinessRetry)
}
