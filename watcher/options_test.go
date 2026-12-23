package watcher

import (
	"context"
	"math"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-logr/logr"
	"github.com/go-logr/logr/funcr"
	"k8s.io/apimachinery/pkg/types"
)

func TestWithPollJitter(t *testing.T) {
	tests := []struct {
		name string
		opts []Option
		want float64
	}{
		{"default", nil, DefaultPollJitter},
		{"explicit", []Option{WithPollJitter(0.5)}, 0.5},
		{"disabled", []Option{WithPollJitter(0)}, 0},
		{"negative clamped to zero", []Option{WithPollJitter(-1)}, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := NewExternalWatcher(&testFetcher{}, tt.opts...)
			if w.pollJitter != tt.want {
				t.Errorf("pollJitter = %v, want %v", w.pollJitter, tt.want)
			}
		})
	}
}

func TestWithPollTimeout(t *testing.T) {
	if got := NewExternalWatcher(&testFetcher{}).pollTimeout; got != DefaultPollTimeout {
		t.Errorf("default pollTimeout = %v, want %v", got, DefaultPollTimeout)
	}
	w := NewExternalWatcher(&testFetcher{}, WithPollTimeout(0))
	ctx, cancel := withTimeout(t.Context(), w.pollTimeout, logr.Discard(), "")
	defer cancel()
	if _, limited := ctx.Deadline(); limited {
		t.Error("expected no deadline when the timeout is disabled")
	}
}

// Go can't stop a call that ignores its context. Then polling ends for the
// resource, or events stop for all resources, so at least the logs must say it.
func TestWithPollTimeout_LogsCallThatIgnoresContext(t *testing.T) {
	const pollMsg, readyMsg = "the poll still runs", "IsResourceReadyToWatch still runs"
	key := types.NamespacedName{Namespace: "default", Name: "slow"}
	poll := func(ctx context.Context, w *ExternalWatcher) { w.watchers[key].poll(ctx) }
	checkReady := func(ctx context.Context, w *ExternalWatcher) { w.isReady(ctx, key) }
	atDeadline := func(ctx context.Context) { <-ctx.Done() }
	sleep := func(d time.Duration) func(context.Context) {
		return func(context.Context) { time.Sleep(d) }
	}
	tests := []struct {
		name    string
		timeout time.Duration
		run     func(ctx context.Context, w *ExternalWatcher)
		call    func(ctx context.Context)
		want    string // empty means no log
	}{
		{"poll returns at the deadline", time.Minute, poll, atDeadline, ""},
		{"poll ignores the context", time.Minute, poll, sleep(10 * time.Minute), pollMsg},
		{"readiness check returns at the deadline", time.Minute, checkReady, atDeadline, ""},
		{"readiness check ignores the context", time.Minute, checkReady, sleep(10 * time.Minute), readyMsg},
		{"timeout is too large to double", math.MaxInt64, poll, sleep(time.Second), ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var logs []string
				logger := funcr.New(func(_, args string) {
					if strings.Contains(args, "twice the poll timeout") {
						logs = append(logs, args)
					}
				}, funcr.Options{})
				w := NewExternalWatcher(&ctxFetcher{onFetch: tt.call, onReady: tt.call},
					WithLogger(logger), WithPollTimeout(tt.timeout))
				w.Register(key, ResourceConfig{ResourceKey: "rk"})

				tt.run(t.Context(), w)
				time.Sleep(time.Hour)
				synctest.Wait()

				if tt.want == "" {
					if len(logs) != 0 {
						t.Errorf("expected no log, got: %v", logs)
					}
					return
				}
				if len(logs) != 1 || !strings.Contains(logs[0], tt.want) || !strings.Contains(logs[0], "default/slow") {
					t.Errorf("expected one log with %q for default/slow, got: %v", tt.want, logs)
				}
			})
		})
	}
}

func TestReadinessRetryConfig_JitterDefaults(t *testing.T) {
	ptrTo := func(v float64) *float64 { return &v }
	tests := []struct {
		name string
		in   *float64
		want float64
	}{
		{"nil defaults to 0.1", nil, DefaultReadinessRetryJitter},
		{"explicit zero disables", ptrTo(0), 0},
		{"explicit value kept", ptrTo(0.3), 0.3},
		{"negative treated as unset", ptrTo(-1), DefaultReadinessRetryJitter},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ReadinessRetryConfig{Jitter: tt.in}.withDefaults().Jitter
			if got == nil {
				t.Fatal("Jitter is nil after withDefaults")
			}
			if *got != tt.want {
				t.Errorf("Jitter = %v, want %v", *got, tt.want)
			}
		})
	}
}

// Failed polls are only visible in the logs, so they must not be dropped by
// default.
func TestDefaultLoggerIsNotDiscarded(t *testing.T) {
	if NewExternalWatcher(&testFetcher{}).logger.GetSink() == nil {
		t.Error("expected the default logger to have a sink")
	}
	if NewExternalWatcher(&testFetcher{}, WithLogger(logr.Discard())).logger.GetSink() != nil {
		t.Error("expected WithLogger(logr.Discard()) to turn logs off")
	}
}

func TestWithDefaultPollInterval(t *testing.T) {
	tests := []struct {
		name string
		opts []Option
		want time.Duration
	}{
		{"default", nil, DefaultPollInterval},
		{"explicit", []Option{WithDefaultPollInterval(time.Minute)}, time.Minute},
		// A zero interval would make every poll timer fire immediately.
		{"zero ignored", []Option{WithDefaultPollInterval(0)}, DefaultPollInterval},
		{"negative ignored", []Option{WithDefaultPollInterval(-time.Second)}, DefaultPollInterval},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := NewExternalWatcher(&testFetcher{}, tt.opts...)
			if w.defaultPollInterval != tt.want {
				t.Errorf("defaultPollInterval = %v, want %v", w.defaultPollInterval, tt.want)
			}
		})
	}
}

// doRegister is the last guard against a hot poll loop when the option
// path is bypassed.
func TestDoRegister_ClampsNonPositivePollInterval(t *testing.T) {
	w := &ExternalWatcher{
		fetcher:             &testFetcher{},
		comparator:          NewDeepEqualComparator(),
		defaultPollInterval: 0,
		logger:              logr.Discard(),
		watchers:            make(map[types.NamespacedName]*resourceWatcher),
	}

	key := types.NamespacedName{Namespace: "default", Name: "no-interval"}
	w.doRegister(key, ResourceConfig{ResourceKey: "resource-key"})

	rw, ok := w.watchers[key]
	if !ok {
		t.Fatal("expected resource to be registered")
	}
	if got := rw.currentPollInterval(); got != DefaultPollInterval {
		t.Errorf("poll interval = %v, want %v", got, DefaultPollInterval)
	}
}
