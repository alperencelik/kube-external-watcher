package watcher

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-logr/logr"
	"github.com/go-logr/logr/funcr"
	"k8s.io/apimachinery/pkg/types"
)

func limitKey(i int) types.NamespacedName {
	return types.NamespacedName{Namespace: "default", Name: fmt.Sprint("r", i)}
}

// limitFetcher notes the start of each fetch, and how many run at the same time.
type limitFetcher struct {
	testFetcher
	fetch func(ctx context.Context, id int) (any, error)

	mu      sync.Mutex
	t0      time.Time
	running int
	most    int
	order   []int
	starts  map[int][]time.Duration
}

func (f *limitFetcher) FetchExternalResource(ctx context.Context, k any) (any, error) {
	id := k.(int)
	f.mu.Lock()
	f.running++
	f.most = max(f.most, f.running)
	f.order = append(f.order, id)
	f.starts[id] = append(f.starts[id], time.Since(f.t0))
	f.mu.Unlock()
	defer func() {
		f.mu.Lock()
		f.running--
		f.mu.Unlock()
	}()
	return f.fetch(ctx, id)
}

// startsOf returns the start times of the polls of one resource.
func (f *limitFetcher) startsOf(id int) []time.Duration {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.starts[id])
}

// startLimitTest starts a watcher without jitter and with a poll interval of
// one hour in the bubble of t.
//
// Use few resources and few polls. In Go 1.26, the race detector can crash if
// many timers run in one bubble (https://go.dev/issue/76691).
func startLimitTest(t *testing.T, fetch func(context.Context, int) (any, error), opts ...Option) (*ExternalWatcher, *limitFetcher) {
	t.Helper()
	f := &limitFetcher{fetch: fetch, t0: time.Now(), starts: map[int][]time.Duration{}}
	f.desiredState = "same"
	w := NewExternalWatcher(f, append([]Option{WithLogger(logr.Discard()), WithPollJitter(0), WithDefaultPollInterval(time.Hour)}, opts...)...)
	if err := w.Start(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { time.Sleep(time.Hour) }) // polls that still run end
	return w, f
}

func oneSecond(context.Context, int) (any, error) { time.Sleep(time.Second); return "same", nil }

func TestPollLimit_OldestFirst(t *testing.T) {
	for _, tt := range []struct{ n, most int }{{1, 1}, {3, 3}, {0, 20}, {-1, 20}} {
		synctest.Test(t, func(t *testing.T) {
			w, f := startLimitTest(t, oneSecond, WithMaxConcurrentPolls(5), WithMaxConcurrentPolls(tt.n))
			var want []int
			for i := range 20 {
				w.Register(limitKey(i), ResourceConfig{ResourceKey: i})
				want = append(want, i)
				time.Sleep(time.Millisecond)
			}
			time.Sleep(time.Minute)
			f.mu.Lock()
			defer f.mu.Unlock()
			if f.most != tt.most || !slices.Equal(f.order, want) {
				t.Errorf("limit %d: %d polls at the same time, want %d. Order: %v", tt.n, f.most, tt.most, f.order)
			}
		})
	}
}

// Operators can pass the same list of options to several watchers. Without the
// option there is no limit, so that an update slows down no operator.
func TestPollLimit_OneForEachWatcher(t *testing.T) {
	opt := WithMaxConcurrentPolls(1)
	a, b := NewExternalWatcher(nil, opt), NewExternalWatcher(nil, opt)
	if a.pollLimit == b.pollLimit {
		t.Error("two watchers share one limit")
	}
	if NewExternalWatcher(nil).pollLimit != nil {
		t.Error("there is a limit by default")
	}
}

// When does the next poll get the place of a poll that does not end normally?
func TestPollLimit_PlaceIsFree(t *testing.T) {
	const never = -1
	rude := func(context.Context, int) (any, error) { time.Sleep(10 * time.Minute); return "same", nil }
	for _, tt := range []struct {
		name       string
		fetch      func(context.Context, int) (any, error)
		timeout    time.Duration
		unregister bool // after 10 seconds
		want       time.Duration
	}{
		{"panic", func(context.Context, int) (any, error) { panic("boom") }, time.Minute, false, 0},
		{"hangs until its context ends", func(ctx context.Context, _ int) (any, error) { <-ctx.Done(); return nil, ctx.Err() }, 2 * time.Minute, false, 2 * time.Minute},
		{"ignores its context", rude, 2 * time.Minute, false, 2 * time.Minute},
		{"ignores its context and is unregistered", rude, 2 * time.Minute, true, 2 * time.Minute}, // the call still runs
		{"no timeout", rude, 0, false, never},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w, f := startLimitTest(t, func(ctx context.Context, id int) (any, error) {
					if id == 1 {
						return "same", nil
					}
					return tt.fetch(ctx, id)
				}, WithMaxConcurrentPolls(1), WithPollTimeout(tt.timeout))
				w.Register(limitKey(0), ResourceConfig{ResourceKey: 0})
				synctest.Wait()
				w.Register(limitKey(1), ResourceConfig{ResourceKey: 1})
				time.Sleep(10 * time.Second)
				if tt.unregister {
					w.Unregister(limitKey(0))
				}
				time.Sleep(5 * time.Minute)
				got := time.Duration(never)
				if s := f.startsOf(1); len(s) > 0 {
					got = s[0]
				}
				if got != tt.want {
					t.Errorf("the next poll starts after %v, want %v", got, tt.want)
				}
				time.Sleep(5 * time.Minute) // the first call ends
				synctest.Wait()
				if n := len(w.pollLimit.places); n != 0 {
					t.Errorf("%d places are still taken", n)
				}
			})
		})
	}
}

// A poll that ends after its timeout already lost its place. It must not free
// the place of another poll.
func TestPollLimit_LateEndFreesNoOtherPlace(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const s = time.Second
		w, f := startLimitTest(t, func(_ context.Context, id int) (any, error) {
			time.Sleep([]time.Duration{90 * s, 40 * s, 0}[id]) // until 90s, 100s and 100s
			return "same", nil
		}, WithMaxConcurrentPolls(1), WithPollTimeout(60*s))
		for i := range 3 {
			w.Register(limitKey(i), ResourceConfig{ResourceKey: i})
			synctest.Wait()
		}
		time.Sleep(5 * time.Minute)
		if got := f.startsOf(2); !slices.Equal(got, []time.Duration{100 * s}) {
			t.Errorf("the last poll starts at %v, want 100s", got)
		}
	})
}

// A poll that waits must not start after Unregister or a shutdown, and must not
// keep a place.
func TestPollLimit_StopDuringTheWait(t *testing.T) {
	for _, shutdown := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			f := &limitFetcher{fetch: oneSecond, starts: map[int][]time.Duration{}}
			w := NewExternalWatcher(f, WithLogger(logr.Discard()), WithPollJitter(0), WithMaxConcurrentPolls(1))
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if err := w.Start(ctx, nil); err != nil {
				t.Fatal(err)
			}
			for i := range 50 {
				w.Register(limitKey(i), ResourceConfig{ResourceKey: i})
			}
			// The first poll ends at the same moment.
			time.Sleep(time.Second)
			if shutdown {
				cancel()
			} else {
				for i := range 50 {
					w.Unregister(limitKey(i))
				}
			}
			synctest.Wait()
			polls := f.desiredCalls.Load()
			time.Sleep(time.Minute)
			if got := f.desiredCalls.Load(); got != polls || got > 10 {
				t.Errorf("%d polls started, and %d more later", polls, got-polls)
			}
			if n := len(w.pollLimit.places); n != 0 {
				t.Errorf("%d places are still taken", n)
			}
		})
	}
}

// The wait is not a part of the poll. If it were, a long line would give false
// timeouts. The poll interval starts at the end of the poll.
func TestPollLimit_WaitDoesNotCount(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var timeouts atomic.Int64
		w, f := startLimitTest(t, func(ctx context.Context, _ int) (any, error) {
			select {
			case <-ctx.Done():
				timeouts.Add(1)
				return nil, ctx.Err()
			case <-time.After(10 * time.Second):
				return "same", nil
			}
		}, WithMaxConcurrentPolls(1), WithPollTimeout(11*time.Second), WithDefaultPollInterval(100*time.Second))
		for i := range 5 {
			w.Register(limitKey(i), ResourceConfig{ResourceKey: i})
			time.Sleep(time.Millisecond)
		}
		time.Sleep(3 * time.Minute)
		if got, want := f.startsOf(4), []time.Duration{40 * time.Second, 150 * time.Second}; timeouts.Load() != 0 || !slices.Equal(got, want) {
			t.Errorf("%d timeouts, polls of the last resource at %v, want %v", timeouts.Load(), got, want)
		}
	})
}

// The poll of a call starts at least 1s after it, and calls before the first
// poll do nothing. Both must also hold for a poll that waits. The poll at 0s
// takes the only place until 10s.
func TestPollLimit_PollNow(t *testing.T) {
	const s = time.Second
	at := func(d ...time.Duration) []time.Duration { return d }
	for _, tt := range []struct {
		name     string
		first    time.Duration // the first poll of the resource
		interval time.Duration
		calls    []time.Duration
		want     []time.Duration // polls in the first 115s
	}{
		{"calls before the first poll", 100 * s, time.Hour, at(101*s, 105*s), at(110 * s)},
		{"one call, and its poll waits", 90 * s, time.Hour, at(99*s + s/2), at(90*s, 110*s)},
		{"a regular poll that waits serves the call", 90 * s, 11 * s, at(100*s + s/2), at(90*s, 110*s)},
		{"a call while the poll waits needs one more poll", 90 * s, time.Hour, at(99*s, 109*s+s/2), at(90*s, 110*s, 112*s)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w, f := startLimitTest(t, func(_ context.Context, id int) (any, error) {
					if id == 0 {
						time.Sleep(10 * s)
					}
					return "same", nil
				}, WithMaxConcurrentPolls(1))
				go func() {
					time.Sleep(100*s - time.Millisecond)
					w.Register(limitKey(0), ResourceConfig{ResourceKey: 0})
				}()
				time.Sleep(tt.first)
				w.Register(limitKey(1), ResourceConfig{ResourceKey: 1, PollInterval: tt.interval})
				for _, c := range tt.calls {
					time.Sleep(c - time.Since(f.t0))
					w.PollNow(limitKey(1))
				}
				time.Sleep(115*s - time.Since(f.t0))
				got := f.startsOf(1)
				for i := range got {
					got[i] = got[i].Round(10 * time.Millisecond)
				}
				if !slices.Equal(got, tt.want) {
					t.Errorf("polls at %v, want %v", got, tt.want)
				}
			})
		})
	}
}

// Calls that hang must not take the places of the healthy resources. The rule
// must also work without the backoff.
func TestPollLimit_FailingResourcesGetHalfOfThePlaces(t *testing.T) {
	const resources = 20 // of each kind
	for _, tt := range []struct{ n, failing int }{{10, 5}, {3, 1}, {1, 1}} {
		synctest.Test(t, func(t *testing.T) {
			var failing, healthy atomic.Int64 // polls that run
			t0 := time.Now()
			w, f := startLimitTest(t, func(ctx context.Context, id int) (any, error) {
				running, err := &healthy, error(nil)
				if id < resources {
					running, err = &failing, errAPIDown
				}
				if time.Since(t0) >= 30*time.Second { // the second poll hangs
					running.Add(1)
					defer running.Add(-1)
					<-ctx.Done()
				}
				return "same", err
			}, WithMaxConcurrentPolls(tt.n), WithMaxPollBackoff(0), WithDefaultPollInterval(30*time.Second))
			for i := range 2 * resources {
				if i == resources {
					time.Sleep(time.Second) // the failing resources are first in the line
				}
				w.Register(limitKey(i), ResourceConfig{ResourceKey: i})
			}
			time.Sleep(40 * time.Second)
			synctest.Wait()
			if a, b := failing.Load(), healthy.Load(); a != int64(tt.failing) || b != int64(tt.n-tt.failing) {
				t.Errorf("limit %d: %d polls of failing and %d of healthy resources run, want %d and %d", tt.n, a, b, tt.failing, tt.n-tt.failing)
			}
			for i := range 2 * resources {
				w.Unregister(limitKey(i))
			}
			synctest.Wait()
			if a, b := len(w.pollLimit.places), len(w.pollLimit.failing); a+b != 0 {
				t.Errorf("%d and %d places are still taken", a, b)
			}
			if f.most > tt.n {
				t.Errorf("limit %d: %d polls ran at the same time", tt.n, f.most)
			}
		})
	}
}

// A failing resource takes two places. Both must be free after the timeout.
func TestPollLimit_FailingPlaceIsFree(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		t0 := time.Now()
		w, f := startLimitTest(t, func(_ context.Context, id int) (any, error) {
			if id == 0 && time.Since(t0) > 0 { // from its second poll on
				time.Sleep(30 * time.Minute)
			}
			return nil, errAPIDown
		}, WithMaxConcurrentPolls(2), WithMaxPollBackoff(0), WithDefaultPollInterval(time.Minute))
		for i := range 2 {
			w.Register(limitKey(i), ResourceConfig{ResourceKey: i})
			synctest.Wait()
		}
		time.Sleep(10 * time.Minute)
		if got := len(f.startsOf(1)); got < 9 {
			t.Errorf("%d polls of the other failing resource in 10 minutes, want about 10", got)
		}
	})
}

// A new key or interval ends the backoff, so the resource must also leave the
// line of the failing resources. Here that line takes 10 more minutes.
func TestPollLimit_ConfigChangeDuringTheWait(t *testing.T) {
	for _, tt := range []struct {
		name   string
		config ResourceConfig
	}{
		{"new key", ResourceConfig{ResourceKey: 100}},
		{"new interval", ResourceConfig{ResourceKey: 19, PollInterval: 2 * time.Hour}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w, f := startLimitTest(t, func(ctx context.Context, id int) (any, error) {
					if id == 100 {
						return "same", nil
					}
					<-ctx.Done()
					return nil, ctx.Err()
				}, WithMaxConcurrentPolls(2))
				for i := range 20 {
					w.Register(limitKey(i), ResourceConfig{ResourceKey: i})
					synctest.Wait()
				}
				// The last resource is due after 1h10m, behind other resources.
				const change = 70*time.Minute + 30*time.Second
				time.Sleep(change)
				w.Register(limitKey(19), tt.config)
				time.Sleep(time.Second)
				synctest.Wait()
				polls := f.startsOf(tt.config.ResourceKey.(int))
				if len(polls) == 0 || polls[len(polls)-1] != change {
					t.Errorf("polls at %v, want the last one at %v", polls, change)
				}
				if !w.watchers[limitKey(19)].failingSince.IsZero() {
					t.Error("the backoff continues")
				}
			})
		})
	}
}

// Nothing else shows a limit that is too low: the polls succeed and come late.
func TestPollLimit_LogsThatPollsAreLate(t *testing.T) {
	for _, tt := range []struct {
		name  string
		fetch func(context.Context, int) (any, error)
		want  int // logs in 35 minutes
	}{
		{"enough", func(context.Context, int) (any, error) { return "same", nil }, 0},
		// Polls are late after 5, 16, 22, 28 and 34 minutes. The logs come after
		// 5, 16 and 28 minutes.
		{"too low", func(context.Context, int) (any, error) { time.Sleep(6 * time.Minute); return "same", nil }, 3},
		{"all polls hang", func(ctx context.Context, _ int) (any, error) { <-ctx.Done(); return nil, ctx.Err() }, 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var logs atomic.Int64
				logger := funcr.New(func(_, args string) {
					if strings.Contains(args, `"maxConcurrentPolls"=2 "pollInterval"="5m0s"`) {
						logs.Add(1)
					}
				}, funcr.Options{})
				w, _ := startLimitTest(t, tt.fetch, WithLogger(logger), WithMaxConcurrentPolls(2), WithPollTimeout(0), WithDefaultPollInterval(5*time.Minute))
				for i := range 6 {
					w.Register(limitKey(i), ResourceConfig{ResourceKey: i})
				}
				time.Sleep(35 * time.Minute)
				if got := logs.Load(); got != int64(tt.want) {
					t.Errorf("%d logs, want %d", got, tt.want)
				}
			})
		})
	}
}

// New resources must get their readiness check also while all polls hang.
func TestPollLimit_ReadinessChecksDoNotCount(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, informer := startReadinessTest(t, func(context.Context, string) bool { return true })
		WithMaxConcurrentPolls(1)(w)
		w.pollLimit.places <- struct{}{} // a poll that hangs
		informer.handler.OnAdd(newTestObj("new"), false)
		synctest.Wait()
		if !w.IsRegistered(types.NamespacedName{Namespace: "default", Name: "new"}) {
			t.Error("the readiness check waits for a poll")
		}
	})
}
