package watcher

import (
	"testing"
	"time"

	"github.com/go-logr/logr"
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
	ctx, cancel := withTimeout(t.Context(), w.pollTimeout)
	defer cancel()
	if _, limited := ctx.Deadline(); limited {
		t.Error("expected no deadline when the timeout is disabled")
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
