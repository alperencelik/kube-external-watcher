package watcher

import (
	"context"
	"time"

	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// DefaultPollInterval is the fallback poll interval when neither
// the resource config nor the global option specifies one.
const DefaultPollInterval = 30 * time.Second

// DefaultPollJitter is the default jitter factor applied to poll
// intervals. Each sleep is stretched by a random amount in
// [0, factor*interval), and the first poll waits for a random part of that
// time. So watchers registered at the same time (e.g. during startup
// cache sync) don't hit the external API in synchronized bursts.
const DefaultPollJitter = 0.1

// Option is a functional option for configuring an ExternalWatcher.
type Option func(*ExternalWatcher)

// WithDefaultPollInterval sets the global default poll interval.
// Per-resource intervals in ResourceConfig take precedence.
//
// Non-positive values are ignored — a zero interval (easy to pass from an
// unset config field) would spin every watcher goroutine. A positive value
// below one millisecond is an error: Start logs it, and the watcher uses
// DefaultPollInterval.
func WithDefaultPollInterval(d time.Duration) Option {
	return func(w *ExternalWatcher) {
		if d <= 0 {
			return
		}
		w.defaultPollInterval = d
	}
}

// WithPollJitter sets the jitter factor applied to every poll sleep.
// The effective sleep is a random duration in
// [interval, interval+factor*interval). The first poll starts after a random
// delay in [0, factor*interval), where interval counts as at most
// DefaultPollInterval: up to 3 seconds with the default factor. Use a higher
// factor to spread the calls at startup over more time. Defaults to
// DefaultPollJitter; pass 0 to disable jitter, poll on exact intervals and
// start the first poll immediately.
func WithPollJitter(factor float64) Option {
	return func(w *ExternalWatcher) {
		if factor < 0 {
			factor = 0
		}
		w.pollJitter = factor
	}
}

// DefaultPollTimeout is the default time limit for one poll.
const DefaultPollTimeout = time.Minute

// WithPollTimeout limits how long one poll of a resource can take. The next
// poll of a resource starts only after the current one ends, so without a
// limit one call that hangs stops drift detection for that resource. The
// limit also applies to each IsResourceReadyToWatch call by auto-register.
//
// The limit is the deadline of the context that the fetcher methods get. It
// can't stop a method that ignores its context, but the watcher logs an error
// if one still runs at twice the limit. Defaults to
// DefaultPollTimeout; pass 0 to disable the limit. Without it, a few
// IsResourceReadyToWatch calls that hang can stop auto-register for all
// resources.
func WithPollTimeout(d time.Duration) Option {
	return func(w *ExternalWatcher) {
		w.pollTimeout = d
	}
}

// defaultMaxPollBackoff is the same as the default MaxInterval of
// ReadinessRetryConfig.
const defaultMaxPollBackoff = 10 * time.Minute

// WithMaxPollBackoff sets the longest wait between two polls of a resource while
// its polls fail. Defaults to 10 minutes; pass 0 to turn the backoff off. A
// resource with a longer poll interval keeps its interval.
//
// A poll fails if FetchExternalResource or TransformExternalState returns an
// error or panics. ErrExternalResourceNotFound and ErrInProgress are answers and
// not failures.
//
// After the first failed poll, the wait is still the poll interval. After that,
// the longest wait is the poll interval plus the time since the first failed
// poll, but not more than d. It about doubles with each failed poll. The real wait is
// random: at least half of the longest wait, and never less than the poll
// interval. With WithPollJitter(0), it is always the longest wait.
//
// The first answer of the external API ends the backoff. A new PollInterval or
// ResourceKey does the same. After an outage, the watcher finds drift at the
// next poll, so up to d later. Call PollNow if you know that the external API
// works again.
func WithMaxPollBackoff(d time.Duration) Option {
	return func(w *ExternalWatcher) {
		w.maxPollBackoff = d
	}
}

// WithMaxConcurrentPolls limits how many polls run at the same time, for all
// resources of this watcher together. The other polls wait, and the oldest one
// is next. There is no limit by default, and also not if n is 0 or less.
//
// Use twice the value of resources * duration of a poll / poll interval. For 1000
// resources, 0.5 seconds and 30 seconds, that is 34. If n is too low, all polls
// come late, and so does drift detection. The watcher logs an error if a poll
// waits longer than its poll interval.
//
// A poll that hangs keeps its place until WithPollTimeout, also if it ignores
// its context. So set a short timeout too. Don't use WithPollTimeout(0) here:
// n polls that hang then stop drift detection for all resources.
//
// Resources whose last poll failed get at most half of the places. If n is 1,
// they can use the only place. The wait for a place does not count for
// WithPollTimeout. The readiness checks of auto-register are not polls and have
// their own limit of 10.
func WithMaxConcurrentPolls(n int) Option {
	return func(w *ExternalWatcher) {
		// Not outside of this func: several watchers can get the same Option.
		w.pollLimit = newPollLimit(n)
	}
}

// withTimeout is context.WithTimeout, where a non-positive d means no limit.
// It also logs stuckMsg as an error if the work still runs at twice the limit,
// because nothing else would show that a fetcher method ignores its context.
func withTimeout(ctx context.Context, d time.Duration, logger logr.Logger, stuckMsg string) (context.Context, context.CancelFunc) {
	if d <= 0 {
		return ctx, func() {}
	}
	ctx, cancel := context.WithTimeout(ctx, d)
	// 2*d is negative if d is too large to double. The timer would then fire
	// immediately, so use d itself.
	stuck := time.AfterFunc(max(d, 2*d), func() {
		logger.Error(nil, stuckMsg, "pollTimeout", d.String())
	})
	return ctx, func() {
		stuck.Stop()
		cancel()
	}
}

// WithComparator sets a custom StateComparator. If not set,
// DeepEqualComparator is used.
func WithComparator(c StateComparator) Option {
	return func(w *ExternalWatcher) {
		w.comparator = c
	}
}

// WithLogger sets a structured logger. If not set, the watcher uses the
// controller-runtime logger (ctrl.SetLogger) with the name "external-watcher",
// so that failed polls are visible. Pass logr.Discard() for no logs.
func WithLogger(l logr.Logger) Option {
	return func(w *ExternalWatcher) {
		w.logger = l
	}
}

// WithMetrics enables Prometheus metrics, registered against
// controller-runtime's default metrics registry. The controller name
// is used as a label to distinguish metrics from different controllers
// when multiple ExternalWatcher instances share the same process.
// When not set, all metric operations are no-ops with zero overhead.
func WithMetrics(controllerName string) Option {
	return func(w *ExternalWatcher) {
		w.metrics = newMetricsCollector(controllerName)
	}
}

// WithAutoRegister enables automatic resource registration via cache
// informer events. When a CR of the given type is created or updated,
// the fetcher's IsResourceReadyToWatch method is called first, in the
// background — if it returns false, a per-resource goroutine with
// exponential backoff re-checks readiness until the resource is ready,
// deleted, or the watcher shuts down. If ready, the extractor function
// produces a ResourceConfig from the latest object in the cache, and the
// resource is registered. When the CR is deleted, the resource is
// unregistered.
//
// The cache is typically obtained via mgr.GetCache(). The obj parameter
// is a prototype of the CR type to watch (e.g. &myv1.Database{}). Pass
// AutoRegisterOption values (AutoRegisterWithFilter,
// AutoRegisterWithReadinessRetry) to tune behavior.
func WithAutoRegister(c cache.Cache, obj client.Object, fn ConfigExtractorFn, opts ...AutoRegisterOption) Option {
	return func(w *ExternalWatcher) {
		cfg := &autoRegisterConfig{
			cache:     c,
			obj:       obj,
			extractor: fn,
			checks:    make(chan struct{}, maxReadinessChecks),
			retries:   make(map[types.NamespacedName]*readinessRetry),
		}
		for _, opt := range opts {
			opt(cfg)
		}
		cfg.retryConfig = cfg.retryConfig.withDefaults()
		w.autoRegister = cfg
	}
}

// AutoRegisterOption configures auto-register behavior. Pass these to
// WithAutoRegister to tune filtering and readiness retries.
type AutoRegisterOption func(*autoRegisterConfig)

// AutoRegisterWithFilter sets an EventFilter to control which informer
// events are processed by auto-register. Events rejected by the filter
// are silently skipped — the handler logic does not run for them.
func AutoRegisterWithFilter(f EventFilter) AutoRegisterOption {
	return func(cfg *autoRegisterConfig) {
		cfg.filter = &f
	}
}

// AutoRegisterWithReadinessRetry overrides the default readiness retry
// configuration used when IsResourceReadyToWatch returns false
func AutoRegisterWithReadinessRetry(rc ReadinessRetryConfig) AutoRegisterOption {
	return func(cfg *autoRegisterConfig) {
		cfg.retryConfig = rc
	}
}
