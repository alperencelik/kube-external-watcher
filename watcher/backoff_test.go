package watcher

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-logr/logr"
	"github.com/go-logr/logr/funcr"
	"k8s.io/apimachinery/pkg/types"
)

var (
	errAPIDown = errors.New("429 too many requests")
	errPanic   = errors.New("panic instead of an error")
)

func alwaysDown() *testFetcher {
	return &testFetcher{ready: true, desiredState: "same", resourceErr: errAPIDown}
}

// Exact times, without jitter.
func TestBackoff_PollTimes(t *testing.T) {
	const s, m = time.Second, time.Minute
	at := func(d ...time.Duration) []time.Duration { return d }
	for _, tt := range []struct {
		name     string
		interval time.Duration
		opts     []Option
		failures int64
		want     []time.Duration // polls in the first 35 minutes
	}{
		{"doubles up to 10m", 30 * s, nil, 99, at(0, 30*s, 90*s, 210*s, 450*s, 930*s, 1530*s)},
		{"one failure changes nothing", 7 * m, nil, 1, at(0, 7*m, 14*m, 21*m, 28*m)},
		{"the first answer ends it", 7 * m, nil, 2, at(0, 7*m, 17*m, 24*m, 31*m)},
		{"an interval near the maximum", 9 * m, nil, 99, at(0, 9*m, 19*m, 29*m)},
		{"an interval above the maximum", 12 * m, nil, 99, at(0, 12*m, 24*m)},
		{"the longest interval", math.MaxInt64, nil, 99, at(0)},
		{"other maximum", 5 * m, []Option{WithMaxPollBackoff(11 * m)}, 99, at(0, 5*m, 15*m, 26*m)},
		{"off", 8 * m, []Option{WithMaxPollBackoff(0)}, 99, at(0, 8*m, 16*m, 24*m, 32*m)},
		{"negative means off", 8 * m, []Option{WithMaxPollBackoff(-1)}, 99, at(0, 8*m, 16*m, 24*m, 32*m)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := sameState()
				f.fetchFn = func(any) (any, error) {
					if f.resourceCalls.Load() <= tt.failures {
						return nil, errAPIDown
					}
					return "same", nil
				}
				w, _, log := startPollNowTest(t, f, nil, append(tt.opts, WithPollJitter(0))...)
				t0 := time.Now()
				w.Register(pollNowKey, ResourceConfig{PollInterval: tt.interval})
				time.Sleep(35*m - 1)
				if got := log.since(t0); !slices.Equal(got, tt.want) {
					t.Errorf("polls at %v, want %v", got, tt.want)
				}
			})
		})
	}
}

// All resources fail at the same time in an outage. Their polls must not stay
// together, and the maximum must hold also with a high jitter factor. No wait is
// shorter than the poll interval, also if half of the longest wait is.
func TestBackoff_RandomWait(t *testing.T) {
	for _, tt := range []struct {
		interval time.Duration
		jitter   float64
	}{{10 * time.Second, DefaultPollJitter}, {10 * time.Second, 3}, {9 * time.Minute, DefaultPollJitter}} {
		interval, jitter := tt.interval, tt.jitter
		synctest.Test(t, func(t *testing.T) {
			var mu sync.Mutex
			polls := map[any][]time.Time{}
			f := sameState()
			f.fetchFn = func(id any) (any, error) {
				mu.Lock()
				defer mu.Unlock()
				polls[id] = append(polls[id], time.Now())
				return nil, errAPIDown
			}
			w := NewExternalWatcher(f, WithLogger(logr.Discard()), WithPollJitter(jitter), WithDefaultPollInterval(interval))
			if err := w.Start(t.Context(), nil); err != nil {
				t.Fatal(err)
			}
			for i := range 100 {
				w.Register(types.NamespacedName{Name: fmt.Sprint(i)}, ResourceConfig{ResourceKey: i})
			}
			time.Sleep(3 * time.Hour)
			mu.Lock()
			defer mu.Unlock()
			normal := time.Duration(jitter * float64(interval))
			var short, long int // waits in the first and last third of 5m to 10m
			for _, p := range polls {
				for i := 1; i < len(p); i++ {
					wait, failingFor := p[i].Sub(p[i-1]), p[i-1].Sub(p[0])
					longest := min(interval+failingFor, defaultMaxPollBackoff)
					if shortest := max(interval, longest/2); wait < shortest || wait > longest+normal {
						t.Fatalf("a wait of %v after %v of failures, want %v to %v", wait, failingFor, shortest, longest+normal)
					}
					if failingFor < 10*time.Minute {
						continue
					}
					if wait < 400*time.Second {
						short++
					} else if wait > 500*time.Second {
						long++
					}
				}
			}
			if interval < time.Minute && (short < 500 || long < 500) {
				t.Errorf("%d short and %d long waits, want them spread", short, long)
			}
		})
	}
}

// pollResult is what each part of a poll returns.
type pollResult struct {
	desired, fetch, transform, compare, status, lookUp error
	noDesired                                          bool
}

// resultFetcher fails for the first three polls, and then uses the result.
type resultFetcher struct {
	result pollResult
	polls  []time.Time
}

func (f *resultFetcher) end(err error) (any, error) {
	if len(f.polls) <= 3 {
		return "same", nil
	}
	if errors.Is(err, errPanic) {
		panic("boom")
	}
	return "same", err
}

func (f *resultFetcher) GetDesiredState(context.Context, types.NamespacedName) (any, error) {
	f.polls = append(f.polls, time.Now())
	if f.result.noDesired {
		return nil, nil
	}
	return f.end(f.result.desired)
}

func (f *resultFetcher) FetchExternalResource(context.Context, any) (any, error) {
	if len(f.polls) <= 3 {
		return nil, errAPIDown
	}
	return f.end(f.result.fetch)
}

func (f *resultFetcher) UpdateResourceStatus(context.Context, types.NamespacedName, any) error {
	_, err := f.end(f.result.status)
	return err
}
func (f *resultFetcher) TransformExternalState(any) (any, error) { return f.end(f.result.transform) }
func (f *resultFetcher) HasDrifted(_, _ any) (bool, error) {
	_, err := f.end(f.result.compare)
	return true, err
}
func (f *resultFetcher) Diff(_, _ any) string { return "" }
func (f *resultFetcher) IsResourceReadyToWatch(context.Context, types.NamespacedName) bool {
	return true
}

// Only a poll that gets no usable state from the external API is a failure.
func TestBackoff_WhatIsAFailedPoll(t *testing.T) {
	// The polls at 0, 30, 90 and 210 seconds fail before the wait that counts.
	const (
		longer    = 240 * time.Second
		unchanged = 120 * time.Second
		normal    = 30 * time.Second
	)
	for _, tt := range []struct {
		name   string
		result pollResult
		want   time.Duration
	}{
		{"fetch error", pollResult{fetch: errAPIDown}, longer},
		{"fetch timeout", pollResult{fetch: context.DeadlineExceeded}, longer},
		{"fetch panic", pollResult{fetch: errPanic}, longer},
		{"fetch error during a change", pollResult{desired: ErrInProgress, fetch: errAPIDown}, longer},
		{"transform error", pollResult{transform: errAPIDown}, longer},
		{"transform panic", pollResult{transform: errPanic}, longer},

		{"desired state error", pollResult{desired: errAPIDown}, unchanged},
		{"desired state panic", pollResult{desired: errPanic}, unchanged},

		{"drift", pollResult{}, normal},
		{"no desired state", pollResult{noDesired: true}, normal},
		{"not found", pollResult{fetch: ErrExternalResourceNotFound}, normal},
		{"not found, and the ID lookup fails", pollResult{fetch: ErrExternalResourceNotFound, lookUp: errAPIDown}, normal},
		{"not found, and the ID lookup panics", pollResult{fetch: ErrExternalResourceNotFound, lookUp: errPanic}, normal},
		{"in progress, from the desired state", pollResult{desired: ErrInProgress}, normal},
		{"in progress, from the fetch", pollResult{fetch: ErrInProgress}, normal},
		{"in progress, from the transform", pollResult{transform: ErrInProgress}, normal},
		{"status update error", pollResult{status: errAPIDown}, normal},
		{"status update panic", pollResult{status: errPanic}, normal},
		{"comparator error", pollResult{compare: errAPIDown}, normal},
		{"comparator panic", pollResult{compare: errPanic}, normal},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := &resultFetcher{result: tt.result}
				rw := newResourceWatcher(pollNowKey, "id", 30*time.Second, 0, f, f, logr.Discard(), nil)
				rw.maxBackoff = time.Hour
				rw.resolveKey = func(context.Context) (any, error) {
					_, err := f.end(tt.result.lookUp)
					return "id", err
				}
				rw.start(t.Context(), nil)
				time.Sleep(10 * time.Minute)
				rw.stop()
				synctest.Wait()
				if got := f.polls[4].Sub(f.polls[3]); got != tt.want {
					t.Errorf("the next wait is %v, want %v", got, tt.want)
				}
				// The poll limit gives failing resources fewer places.
				if failing := !rw.failingSince.IsZero(); failing != (tt.want != normal) {
					t.Errorf("counts as failing: %v, want %v", failing, !failing)
				}
			})
		})
	}
}

// Without a change, polls start at 0, 30, 90, 210, 450, 930 and 1530 seconds.
func TestBackoff_ConfigChange(t *testing.T) {
	const s = time.Second
	at := func(d ...time.Duration) []time.Duration { return d }
	for _, tt := range []struct {
		name     string
		changeAt time.Duration
		config   ResourceConfig
		want     []time.Duration // polls from 900s to 1200s
	}{
		{"the same config", 1000 * s, ResourceConfig{ResourceKey: "id"}, at(930 * s)},
		{"new key", 1000 * s, ResourceConfig{ResourceKey: "new"}, at(930*s, 1000*s, 1030*s, 1090*s)},
		{"new key soon after a poll", 940 * s, ResourceConfig{ResourceKey: "new"}, at(930*s, 960*s, 990*s, 1050*s, 1170*s)},
		{"new interval", 1000 * s, ResourceConfig{ResourceKey: "id", PollInterval: 45 * s}, at(930*s, 1000*s, 1045*s, 1135*s)},
		{"new key during a poll", 930*s + s/2, ResourceConfig{ResourceKey: "new"}, at(930*s, 961*s, 992*s, 1054*s, 1178*s)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				t0, f := time.Now(), sameState()
				f.fetchFn = func(any) (any, error) {
					if tt.changeAt%s != 0 && time.Since(t0) >= 930*s {
						time.Sleep(s) // so that the change comes during the poll
					}
					return nil, errAPIDown
				}
				w, _, log := startPollNowTest(t, f, nil, WithPollJitter(0))
				w.Register(pollNowKey, ResourceConfig{ResourceKey: "id"})
				time.Sleep(tt.changeAt)
				w.Register(pollNowKey, tt.config)
				time.Sleep(1200*s - time.Since(t0))
				got := slices.DeleteFunc(log.since(t0), func(d time.Duration) bool { return d < 900*s })
				if !slices.Equal(got, tt.want) {
					t.Errorf("polls at %v, want %v", got, tt.want)
				}
			})
		})
	}
}

// Without a call, polls start at 0, 30, 90, 210, 450, 930 and 1530 seconds.
func TestBackoff_PollNow(t *testing.T) {
	const s = time.Second
	at := func(d ...time.Duration) []time.Duration { return d }
	for _, tt := range []struct {
		name  string
		calls []time.Duration
		apiUp time.Duration
		want  []time.Duration // the next polls after the first call
	}{
		{"a successful poll ends the backoff", at(1000 * s), 1000 * s, at(1001*s, 1031*s, 1061*s)},
		{"a failed poll does not end it", at(1000 * s), time.Hour, at(1001*s, 1601*s, 2201*s)},
		// A count of failures would give a wait of 8 minutes after these calls.
		{"many calls do not add up", at(5*s, 10*s, 15*s, 20*s), time.Hour, at(6*s, 11*s, 16*s, 24*s, 78*s, 186*s)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				t0, f := time.Now(), sameState()
				f.fetchFn = func(any) (any, error) {
					if time.Since(t0) < tt.apiUp {
						return nil, errAPIDown
					}
					return "same", nil
				}
				w, _, log := startPollNowTest(t, f, nil, WithPollJitter(0))
				w.Register(pollNowKey, ResourceConfig{})
				for _, c := range tt.calls {
					time.Sleep(c - time.Since(t0))
					w.PollNow(pollNowKey)
				}
				time.Sleep(time.Hour)
				got := slices.DeleteFunc(log.since(t0), func(d time.Duration) bool { return d < tt.calls[0] })
				if got = got[:len(tt.want)]; !slices.Equal(got, tt.want) {
					t.Errorf("polls at %v, want %v", got, tt.want)
				}
			})
		})
	}
}

// Without the wait in the log, no new error can mean that the external API works
// again, or that the next poll is minutes away.
func TestBackoff_LogShowsTheWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var mu sync.Mutex
		var got []string
		logger := funcr.New(func(_, args string) {
			mu.Lock()
			defer mu.Unlock()
			if _, wait, ok := strings.Cut(args, `"retryIn"=`); ok {
				got = append(got, wait)
			}
		}, funcr.Options{})
		f := alwaysDown()
		w := NewExternalWatcher(f, WithLogger(logger), WithPollJitter(0))
		if err := w.Start(t.Context(), nil); err != nil {
			t.Fatal(err)
		}
		w.Register(pollNowKey, ResourceConfig{})
		time.Sleep(100 * time.Second) // polls at 0, 30s and 90s
		f.mu.Lock()
		f.resourceErr, f.transformFn = nil, func(any) (any, error) { return nil, errAPIDown }
		f.mu.Unlock()
		time.Sleep(200 * time.Second) // poll at 210s
		mu.Lock()
		defer mu.Unlock()
		if want := []string{`"30s"`, `"1m0s"`, `"2m0s"`, `"4m0s"`}; !slices.Equal(got, want) {
			t.Errorf("waits in the log: %v, want %v", got, want)
		}
	})
}
