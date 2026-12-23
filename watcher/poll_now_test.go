package watcher

import (
	"context"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/workqueue"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

var pollNowKey = types.NamespacedName{Namespace: "default", Name: "x"}

// pollLog records when the polls start.
type pollLog struct {
	mu    sync.Mutex
	polls []time.Time
}

func (l *pollLog) add() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.polls = append(l.polls, time.Now())
}

// since returns the start times of the polls from t0 on, relative to t0.
func (l *pollLog) since(t0 time.Time) []time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []time.Duration
	for _, p := range l.polls {
		if !p.Before(t0) {
			out = append(out, p.Sub(t0))
		}
	}
	return out
}

// startPollNowTest starts a watcher for f in the bubble of t and records its
// polls. onReconcile, if not nil, handles the requests of one worker.
func startPollNowTest(t *testing.T, f *testFetcher, onReconcile func(*ExternalWatcher), opts ...Option) (*ExternalWatcher, workqueue.TypedRateLimitingInterface[reconcile.Request], *pollLog) {
	t.Helper()
	log := &pollLog{}
	fetch := f.fetchFn
	f.fetchFn = func(k any) (any, error) {
		log.add()
		if fetch != nil {
			return fetch(k)
		}
		f.mu.RLock()
		defer f.mu.RUnlock()
		return f.resourceState, f.resourceErr
	}
	w := NewExternalWatcher(f, append([]Option{WithLogger(logr.Discard())}, opts...)...)
	q := newTestRequestQueue()
	t.Cleanup(q.ShutDown)
	if onReconcile != nil {
		go func() {
			for {
				req, shutdown := q.Get()
				if shutdown {
					return
				}
				onReconcile(w)
				q.Forget(req)
				q.Done(req)
			}
		}()
	}
	if err := w.Start(t.Context(), q); err != nil {
		t.Fatal(err)
	}
	return w, q, log
}

func sameState() *testFetcher {
	return &testFetcher{ready: true, desiredState: "same", resourceState: "same"}
}

// Exact times, without jitter.
func TestPollNow_PollTimes(t *testing.T) {
	const s, hour = time.Second, time.Hour
	at := func(d ...time.Duration) []time.Duration { return d }
	for _, tt := range []struct {
		name     string
		interval time.Duration
		pollTime time.Duration
		calls    []time.Duration
		want     []time.Duration // polls in the first 100 s
	}{
		{"one call", hour, 0, at(10 * s), at(0, 11*s)},
		{"calls after it need one more poll", hour, 0, at(10*s, 10*s+s/2, 10*s+s/2), at(0, 11*s, 13*s)},
		{"calls while a poll runs need one more poll", hour, 20 * s, at(30*s, 35*s, 40*s, 45*s), at(0, 31*s, 53*s)},
		{"calls during the first poll need one more poll", hour, 20 * s, at(5*s, 6*s), at(0, 21*s)},
		{"the gap counts from the last poll, not from the call", hour, 0, at(10*s, 12*s, 14*s, 21*s), at(0, 11*s, 13*s, 17*s, 25*s)},
		{"a pause makes it fast again", hour, 0, at(10*s, 12*s, 14*s, 50*s, 52*s), at(0, 11*s, 13*s, 17*s, 51*s, 53*s)},
		{"a pause of 28s is too short", hour, 0, at(10*s, 12*s, 14*s, 45*s, 47*s), at(0, 11*s, 13*s, 17*s, 46*s, 62*s)},
		{"regular polls do not make it slower", 20 * s, 0, at(10*s, 12*s, 14*s, 55*s, 57*s), at(0, 11*s, 13*s, 17*s, 37*s, 56*s, 58*s, 78*s, 98*s)},
		{"the poll restarts the interval", 30 * s, 0, at(20 * s), at(0, 21*s, 51*s, 81*s)},
		{"a regular poll that is too early does not serve the call", 30 * s, 0, at(29*s + s/2), at(0, 30*s, 30*s+s/2, 60*s+s/2, 90*s+s/2)},
		{"a slow regular poll that starts too early does not serve the call", 30 * s, 5 * s, at(34*s + s/2), at(0, 35*s, 40*s, 75*s)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := sameState()
				f.fetchFn = func(any) (any, error) { time.Sleep(tt.pollTime); return "same", nil }
				w, _, log := startPollNowTest(t, f, nil, WithDefaultPollInterval(tt.interval), WithPollJitter(0))
				t0 := time.Now()
				w.Register(pollNowKey, ResourceConfig{})
				for _, c := range tt.calls {
					time.Sleep(c - time.Since(t0))
					w.PollNow(pollNowKey)
				}
				time.Sleep(100*s - 1 - time.Since(t0))
				if got := log.since(t0); !slices.Equal(got, tt.want) {
					t.Errorf("polls at %v, want %v", got, tt.want)
				}
				w.Unregister(pollNowKey)
				time.Sleep(tt.pollTime)
			})
		})
	}
}

// The informer cache can miss the last status write at the time of the call. So
// each call needs a poll that starts pollNowDelay later, also if a regular poll
// or the poll of an earlier call comes at a bad moment.
func TestPollNow_EachCallGetsALatePoll(t *testing.T) {
	for gap := 100 * time.Millisecond; gap < 4*time.Second; gap += 100 * time.Millisecond {
		synctest.Test(t, func(t *testing.T) {
			w, _, log := startPollNowTest(t, sameState(), nil)
			w.Register(pollNowKey, ResourceConfig{})
			time.Sleep(DefaultPollInterval - 2*time.Second + gap) // near a regular poll
			w.PollNow(pollNowKey)
			time.Sleep(gap)
			w.PollNow(pollNowKey)
			last := time.Now()
			time.Sleep(6 * time.Second)
			if got := log.since(last); len(got) == 0 || got[len(got)-1] < pollNowDelay {
				t.Errorf("calls %v apart: polls %v after the last call, want one after %v or more", gap, got, pollNowDelay)
			}
		})
	}
}

// A poll that starts a reconcile that calls PollNow is a loop. It must not poll
// much more often than DefaultPollInterval, whatever its cause is.
func TestPollNow_LoopSlowsDown(t *testing.T) {
	for _, interval := range []time.Duration{DefaultPollInterval, 10 * time.Minute} {
		for _, cause := range []string{"drift that the reconciler can't fix", "a status write on each poll"} {
			t.Run(cause+", "+interval.String(), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					f := sameState()
					onReconcile := func(w *ExternalWatcher) { w.PollNow(pollNowKey) }
					var w *ExternalWatcher
					if cause == "a status write on each poll" {
						f.fetchFn = func(any) (any, error) {
							time.AfterFunc(10*time.Millisecond, func() { onReconcile(w) })
							return "same", nil
						}
					} else {
						f.desiredState = "other"
					}
					w, _, log := startPollNowTest(t, f, onReconcile, WithDefaultPollInterval(interval))
					t0 := time.Now()
					w.Register(pollNowKey, ResourceConfig{})
					time.Sleep(time.Hour)
					// Not less either: other calls, such as from a webhook, wait
					// for the same poll.
					if n := len(log.since(t0)); n < 110 || n > 125 {
						t.Errorf("%d polls in 1h, want about 2 per minute", n)
					}
					w.Unregister(pollNowKey)
					time.Sleep(time.Second)
				})
			})
		}
	}
}

// A webhook can report a change of all resources at the same moment.
func TestPollNow_SpreadsManyResources(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, _, log := startPollNowTest(t, sameState(), nil, WithDefaultPollInterval(time.Hour))
		keys := make([]types.NamespacedName, 1000)
		for i := range keys {
			keys[i] = types.NamespacedName{Name: string(rune('a'+i%26)) + time.Duration(i).String()}
			w.Register(keys[i], ResourceConfig{})
		}
		time.Sleep(time.Minute)
		t0 := time.Now()
		for _, k := range keys {
			w.PollNow(k)
		}
		time.Sleep(time.Minute)
		got := log.since(t0)
		if len(got) != len(keys) {
			t.Fatalf("%d polls, want one for each of the %d resources", len(got), len(keys))
		}
		perTenth := map[time.Duration]int{}
		for _, p := range got {
			perTenth[p/(100*time.Millisecond)]++
			if p < pollNowDelay || p >= 2*pollNowDelay {
				t.Errorf("poll after %v, want 1s to 2s", p)
			}
		}
		for at, n := range perTenth {
			if n > 200 {
				t.Errorf("%d polls start within 100ms (at %v), want about 100", n, at*100*time.Millisecond)
			}
		}
	})
}

// Register can change the interval in the same reconcile. Both signals wait for
// run, and neither may undo the other.
func TestPollNow_WithIntervalChange(t *testing.T) {
	for range 50 { // select picks one of two ready channels at random
		synctest.Test(t, func(t *testing.T) {
			f := sameState()
			f.fetchFn = func(any) (any, error) { time.Sleep(10 * time.Second); return "same", nil }
			w, _, log := startPollNowTest(t, f, nil, WithDefaultPollInterval(time.Hour), WithPollJitter(0))
			t0 := time.Now()
			w.Register(pollNowKey, ResourceConfig{})
			time.Sleep(5 * time.Second) // the first poll runs
			w.PollNow(pollNowKey)
			w.Register(pollNowKey, ResourceConfig{PollInterval: 2 * time.Hour})
			time.Sleep(3 * time.Hour)
			want := []time.Duration{0, 11 * time.Second, 2*time.Hour + 21*time.Second}
			if got := log.since(t0); !slices.Equal(got, want) {
				t.Fatalf("polls at %v, want %v", got, want)
			}
		})
	}
}

// After a restart, all reconcilers can call PollNow at once. That must neither
// move the first poll nor add a second one.
func TestPollNow_KeepsTheFirstPoll(t *testing.T) {
	var latest time.Duration
	for range 20 {
		synctest.Test(t, func(t *testing.T) {
			// A jitter of 10 spreads the first polls over 5 minutes.
			w, _, log := startPollNowTest(t, sameState(), nil, WithDefaultPollInterval(10*time.Hour), WithPollJitter(10))
			t0 := time.Now()
			w.Register(pollNowKey, ResourceConfig{})
			for len(log.since(t0)) == 0 {
				w.PollNow(pollNowKey)
				time.Sleep(time.Second)
			}
			latest = max(latest, log.since(t0)[0])
			time.Sleep(30 * time.Minute)
			if got := log.since(t0); len(got) != 1 {
				t.Errorf("polls at %v, want only the first one", got)
			}
		})
	}
	if latest < 30*time.Second {
		t.Errorf("all first polls came within %v, want them spread over 5m", latest)
	}
}

func TestPollNow_NotRunning(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := sameState()
		w := NewExternalWatcher(f, WithDefaultPollInterval(time.Hour), WithLogger(logr.Discard()))
		w.PollNow(pollNowKey) // not registered
		w.Register(pollNowKey, ResourceConfig{})
		w.PollNow(pollNowKey) // before Start
		ctx, cancel := context.WithCancel(t.Context())
		if err := w.Start(ctx, nil); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Minute)
		if n := f.resourceCalls.Load(); n != 1 {
			t.Errorf("%d polls after Start, want 1", n)
		}
		w.Unregister(pollNowKey)
		w.PollNow(pollNowKey)
		cancel()
		synctest.Wait()
		w.PollNow(pollNowKey) // after shutdown
		time.Sleep(time.Minute)
		if n := f.resourceCalls.Load(); n != 1 {
			t.Errorf("%d polls after Unregister, want no more", n-1)
		}
	})
}

// A slow regular poll can end after the time of the PollNow poll. If the
// resource is unregistered during it, no more poll may start.
func TestPollNow_NoPollAfterUnregister(t *testing.T) {
	for range 20 { // select picks one of two ready channels at random
		synctest.Test(t, func(t *testing.T) {
			f := sameState()
			f.fetchFn = func(any) (any, error) { time.Sleep(5 * time.Second); return "same", nil }
			w, _, log := startPollNowTest(t, f, nil, WithPollJitter(0))
			w.Register(pollNowKey, ResourceConfig{})
			time.Sleep(34*time.Second + 500*time.Millisecond)
			w.PollNow(pollNowKey) // due at 35.5s, but the regular poll runs from 35s to 40s
			time.Sleep(2 * time.Second)
			w.Unregister(pollNowKey)
			stopped := time.Now()
			time.Sleep(time.Minute)
			if got := log.since(stopped); len(got) != 0 {
				t.Fatalf("polls %v after Unregister, want none", got)
			}
		})
	}
}

func TestPollNow_WaitingForReadiness(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := sameState()
		f.ready = false
		fi := &fakeInformer{}
		w, _, log := startPollNowTest(t, f, nil, WithAutoRegister(&fakeCache{informer: fi}, &corev1.ConfigMap{},
			func(client.Object) ResourceConfig { return ResourceConfig{ResourceKey: "id"} }))
		t0 := time.Now()
		fi.handler.OnAdd(newTestObj("x"), false)
		w.PollNow(pollNowKey)
		time.Sleep(time.Minute)
		if n := len(log.since(t0)); n != 0 || w.IsRegistered(pollNowKey) || !isRetryPending(w, pollNowKey) {
			t.Errorf("%d polls, registered %v: PollNow changed a resource that is not ready", n, w.IsRegistered(pollNowKey))
		}
		fi.handler.OnDelete(newTestObj("x"))
	})
}

// Run with -race. After Unregister returns, nothing may be enqueued.
func TestPollNow_ConcurrentWithUnregister(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := sameState()
		f.desiredState = "other" // each poll finds drift
		w, q, _ := startPollNowTest(t, f, nil, WithDefaultPollInterval(10*time.Millisecond), WithPollJitter(0))
		ctx, cancel := context.WithCancel(t.Context())
		for range 8 {
			go func() {
				for ctx.Err() == nil {
					w.PollNow(pollNowKey)
					time.Sleep(time.Millisecond)
				}
			}()
		}
		for i := range 300 {
			w.Register(pollNowKey, ResourceConfig{ResourceKey: i, PollInterval: time.Duration(1+i%7) * 5 * time.Millisecond})
			time.Sleep(time.Duration(i%30) * time.Millisecond)
			w.Unregister(pollNowKey)
			for q.Len() > 0 {
				req, _ := q.Get()
				q.Done(req)
			}
			time.Sleep(time.Millisecond)
			if q.Len() != 0 {
				t.Fatal("a reconcile was enqueued after Unregister returned")
			}
		}
		cancel()
		time.Sleep(time.Second)
	})
}
