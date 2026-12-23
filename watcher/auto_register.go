package watcher

import (
	"context"
	"fmt"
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

	// mu guards retries. Cancelling a retry happens under mu, so a retry
	// that holds mu and sees its context alive has not been cancelled.
	mu      sync.Mutex
	retries map[types.NamespacedName]*readinessRetry
}

// readinessRetry is one pending retry goroutine. The pointer is its
// identity: a finished retry must not remove a newer one for the same key.
type readinessRetry struct {
	cancel context.CancelFunc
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
	// crash the process. Each handler contains it for its own event. After
	// the filter has passed, Add and Update also start a readiness retry, so
	// that the resource doesn't stay unwatched until its next event.
	const panicMsg = "recovered from panic in auto-register event handler"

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
			key := types.NamespacedName{Name: cObj.GetName(), Namespace: cObj.GetNamespace()}
			defer recoverPanic(w.logger.WithValues("resource", key.String()), panicMsg, func() {
				w.startReadinessRetry(ctx, key)
			})
			if !w.isReady(ctx, key) {
				w.logger.V(2).Info("auto-register: resource not ready, starting retry", "resource", key.String())
				w.startReadinessRetry(ctx, key)
				return
			}
			w.cancelReadinessRetry(key)
			config := w.autoRegister.extractor(cObj)
			w.doRegister(key, config)
			w.logger.V(1).Info("auto-registered resource", "resource", key.String())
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
			key := types.NamespacedName{Name: cNew.GetName(), Namespace: cNew.GetNamespace()}
			// A pending retry can be about to register the resource from an
			// older check. Cancel it first, so that it can't do that after
			// this update unregisters the resource.
			w.cancelReadinessRetry(key)
			defer recoverPanic(w.logger.WithValues("resource", key.String()), panicMsg, func() {
				w.startReadinessRetry(ctx, key)
			})
			if !w.isReady(ctx, key) {
				if w.IsRegistered(key) {
					w.doUnregister(key)
					w.logger.V(1).Info("auto-unregistered resource (no longer ready)", "resource", key.String())
				} else {
					w.logger.V(2).Info("auto-register: resource not ready on update", "resource", key.String())
				}
				// Readiness can recover with no change to the object, and
				// so no new event. Without a retry it stays unwatched.
				w.startReadinessRetry(ctx, key)
				return
			}
			config := w.autoRegister.extractor(cNew)
			w.doRegister(key, config)
			w.logger.V(2).Info("auto-register updated resource config", "resource", key.String())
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
			key := types.NamespacedName{Name: cObj.GetName(), Namespace: cObj.GetNamespace()}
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

// startReadinessRetry starts a per-resource goroutine that periodically
// re-checks IsResourceReadyToWatch with exponential backoff. Once ready,
// it extracts config from the latest cached object and registers it.
func (w *ExternalWatcher) startReadinessRetry(ctx context.Context, key types.NamespacedName) {
	ar := w.autoRegister
	ar.mu.Lock()
	if _, exists := ar.retries[key]; exists {
		ar.mu.Unlock()
		return
	}
	retryCtx, cancel := context.WithCancel(ctx)
	self := &readinessRetry{cancel: cancel}
	ar.retries[key] = self
	ar.mu.Unlock()

	cfg := ar.retryConfig
	w.logger.V(1).Info("auto-register: starting readiness retry", "resource", key.String())

	retryLogger := w.logger.WithValues("resource", key.String())

	go func() {
		defer func() {
			cancel()
			ar.mu.Lock()
			if ar.retries[key] == self {
				delete(ar.retries, key)
			}
			ar.mu.Unlock()
		}()

		interval := cfg.InitialInterval
		attempts := 0
		for {
			delay := interval
			jitter := DefaultReadinessRetryJitter
			if cfg.Jitter != nil {
				jitter = *cfg.Jitter
			}
			if jitter > 0 {
				// wait.Jitter treats a non-positive factor as 1.0, so only
				// call it when jitter is actually enabled.
				delay = wait.Jitter(interval, jitter)
			}
			select {
			case <-retryCtx.Done():
				w.logger.V(2).Info("auto-register: readiness retry cancelled", "resource", key.String())
				return
			case <-time.After(delay):
			}

			attempts++
			// A deleted CR never becomes ready. Its Delete event cancels the
			// retry, but not one that a poll started after that event.
			_, err := w.cachedObject(retryCtx, key)
			if apierrors.IsNotFound(err) || w.attemptReadinessRetry(retryCtx, retryLogger, key) {
				w.logger.V(1).Info("auto-register: readiness retry finished",
					"resource", key.String(), "attempts", attempts)
				return
			}

			w.logger.V(2).Info("auto-register: resource still not ready",
				"resource", key.String(), "attempt", attempts, "nextInterval", interval)

			if cfg.MaxRetries > 0 && attempts >= cfg.MaxRetries {
				w.logger.V(1).Info("auto-register: max retries reached, giving up",
					"resource", key.String(), "maxRetries", cfg.MaxRetries)
				return
			}

			// Exponential backoff for retry
			interval *= 2
			if interval > cfg.MaxInterval {
				interval = cfg.MaxInterval
			}
		}
	}()
}

// isReady calls IsResourceReadyToWatch with a time limit. It runs in the
// informer handlers, where a call that hangs blocks the events of all
// resources.
func (w *ExternalWatcher) isReady(ctx context.Context, key types.NamespacedName) bool {
	ctx, cancel := withTimeout(ctx, w.pollTimeout, w.logger.WithValues("resource", key.String()),
		"IsResourceReadyToWatch still runs at twice the poll timeout, this can block the events of all resources. Does it ignore its context?")
	defer cancel()
	return w.fetcher.IsResourceReadyToWatch(ctx, key)
}

// attemptReadinessRetry runs one retry and reports whether retrying can stop.
// A panic in the readiness check or the extractor is a failed attempt, so the
// caller keeps retrying.
func (w *ExternalWatcher) attemptReadinessRetry(ctx context.Context, logger logr.Logger, key types.NamespacedName) bool {
	defer recoverPanic(logger, "recovered from panic during readiness retry", nil)
	if !w.isReady(ctx, key) {
		return false
	}
	done, err := w.completeReadinessRetry(ctx, key)
	if !done {
		logger.Error(err, "auto-register: failed to read object from cache")
	}
	return done
}

// completeReadinessRetry registers key from the latest cached object. The
// object that started the retry may be stale, and a NotFound means the
// resource was deleted while we waited. It returns false with an error
// when the cache read fails, so the caller keeps retrying.
func (w *ExternalWatcher) completeReadinessRetry(ctx context.Context, key types.NamespacedName) (bool, error) {
	ar := w.autoRegister
	obj, err := w.cachedObject(ctx, key)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return true, nil
		}
		return false, err
	}
	config := ar.extractor(obj)

	// A Delete cancels us under ar.mu before unregistering, so checking
	// ctx under the lock means we either register before its unregister
	// or not at all — never after it.
	ar.mu.Lock()
	defer ar.mu.Unlock()
	if ctx.Err() != nil {
		return true, nil
	}
	w.doRegister(key, config)
	return true, nil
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
	w.startReadinessRetry(ctx, rw.key)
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
