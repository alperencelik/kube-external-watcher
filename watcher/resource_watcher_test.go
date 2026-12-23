package watcher

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-logr/logr"
	"github.com/google/go-cmp/cmp/cmpopts"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/workqueue"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// testFetcher is an in-package fake ResourceStateFetcher for testing
// resourceWatcher directly. It is goroutine-safe.
type testFetcher struct {
	mu            sync.RWMutex
	desiredState  any
	resourceState any
	desiredErr    error
	resourceErr   error
	desiredCalls  atomic.Int64
	resourceCalls atomic.Int64
	readyCalls    atomic.Int64
	ready         bool                   // controls IsResourceReadyToWatch; default false (set to true in helpers)
	readyFn       func() bool            // optional; overrides ready when set
	fetchFn       func(any) (any, error) // optional; overrides resourceState and resourceErr when set
	transformFn   func(any) (any, error) // optional transform; default identity
}

func (f *testFetcher) setDesiredState(s any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.desiredState = s
}

func (f *testFetcher) setResourceState(s any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.resourceState = s
}

func (f *testFetcher) GetDesiredState(_ context.Context, _ types.NamespacedName) (any, error) {
	f.desiredCalls.Add(1)
	f.mu.RLock()
	defer f.mu.RUnlock()
	return f.desiredState, f.desiredErr
}

func (f *testFetcher) FetchExternalResource(_ context.Context, objKey any) (any, error) {
	f.resourceCalls.Add(1)
	f.mu.RLock()
	state, err, fn := f.resourceState, f.resourceErr, f.fetchFn
	f.mu.RUnlock()
	if fn != nil {
		return fn(objKey)
	}
	return state, err
}

func (f *testFetcher) IsResourceReadyToWatch(_ context.Context, _ types.NamespacedName) bool {
	f.readyCalls.Add(1)
	f.mu.RLock()
	ready, fn := f.ready, f.readyFn
	f.mu.RUnlock()
	if fn != nil {
		return fn()
	}
	return ready
}

func (f *testFetcher) TransformExternalState(raw any) (any, error) {
	f.mu.RLock()
	defer f.mu.RUnlock()
	if f.transformFn != nil {
		return f.transformFn(raw)
	}
	return raw, nil
}

// testFetcherWithStatusUpdater embeds testFetcher and implements
// ResourceStatusUpdater for testing the optional callback.
type testFetcherWithStatusUpdater struct {
	testFetcher
	statusCalls atomic.Int64
	statusErr   error
	lastState   atomic.Value // stores the raw external state passed to UpdateResourceStatus
}

func (f *testFetcherWithStatusUpdater) UpdateResourceStatus(_ context.Context, _ types.NamespacedName, externalState any) error {
	f.statusCalls.Add(1)
	f.lastState.Store(externalState)
	return f.statusErr
}

func newTestRequestQueue() workqueue.TypedRateLimitingInterface[reconcile.Request] {
	return workqueue.NewTypedRateLimitingQueue(
		workqueue.DefaultTypedControllerRateLimiter[reconcile.Request](),
	)
}

// popRequest pops the next reconcile.Request off the queue within timeout,
// returning the request and a boolean indicating whether one was received.
func popRequest(q workqueue.TypedRateLimitingInterface[reconcile.Request], timeout time.Duration) (reconcile.Request, bool) {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if q.Len() > 0 {
			req, _ := q.Get()
			q.Done(req)
			q.Forget(req)
			return req, true
		}
		time.Sleep(5 * time.Millisecond)
	}
	return reconcile.Request{}, false
}

func TestResourceWatcher_DriftDetectedOnFirstPoll(t *testing.T) {
	q := newTestRequestQueue()
	fetcher := &testFetcher{}
	fetcher.setDesiredState("desired")
	fetcher.setResourceState("actual")
	key := types.NamespacedName{Namespace: "default", Name: "test"}

	rw := newResourceWatcher(key, "resource-key-1", 1*time.Hour, 0, fetcher, NewDeepEqualComparator(), logr.Discard(), nil)

	ctx, cancel := context.WithCancel(context.Background())
	rw.start(ctx, q)

	req, ok := popRequest(q, 2*time.Second)
	if !ok {
		t.Fatal("timed out waiting for drift request on first poll")
	}
	if req.NamespacedName != key {
		t.Errorf("unexpected request key: got %v, want %v", req.NamespacedName, key)
	}

	cancel()
}

func TestResourceWatcher_NoDriftNoEvent(t *testing.T) {
	q := newTestRequestQueue()
	fetcher := &testFetcher{}
	fetcher.setDesiredState("same")
	fetcher.setResourceState("same")
	key := types.NamespacedName{Namespace: "default", Name: "test"}

	rw := newResourceWatcher(key, "resource-key-1", 50*time.Millisecond, 0, fetcher, NewDeepEqualComparator(), logr.Discard(), nil)

	ctx, cancel := context.WithCancel(context.Background())
	rw.start(ctx, q)

	// Wait several poll cycles — no requests expected since desired = cloud.
	time.Sleep(200 * time.Millisecond)

	if q.Len() != 0 {
		t.Errorf("expected no requests when states match, got %d", q.Len())
	}

	cancel()
}

func TestResourceWatcher_DriftTriggersEvent(t *testing.T) {
	q := newTestRequestQueue()
	fetcher := &testFetcher{}
	fetcher.setDesiredState("v1")
	fetcher.setResourceState("v1") // Initially in sync.
	key := types.NamespacedName{Namespace: "ns", Name: "db"}

	rw := newResourceWatcher(key, "resource-key-1", 50*time.Millisecond, 0, fetcher, NewDeepEqualComparator(), logr.Discard(), nil)

	ctx, cancel := context.WithCancel(context.Background())
	rw.start(ctx, q)

	// Wait for initial poll to pass without event (states match).
	time.Sleep(30 * time.Millisecond)

	// Change cloud state to introduce drift.
	fetcher.setResourceState("v2")

	req, ok := popRequest(q, 2*time.Second)
	if !ok {
		t.Fatal("timed out waiting for drift request")
	}
	if req.NamespacedName != key {
		t.Errorf("unexpected request key: %v", req.NamespacedName)
	}

	cancel()
}

func TestResourceWatcher_DesiredStateFetchErrorContinues(t *testing.T) {
	q := newTestRequestQueue()
	fetcher := &testFetcher{desiredErr: errors.New("kube api unavailable")}
	key := types.NamespacedName{Namespace: "default", Name: "test"}

	rw := newResourceWatcher(key, "resource-key-1", 50*time.Millisecond, 0, fetcher, NewDeepEqualComparator(), logr.Discard(), nil)

	ctx, cancel := context.WithCancel(context.Background())
	rw.start(ctx, q)

	time.Sleep(200 * time.Millisecond)
	cancel()

	if q.Len() != 0 {
		t.Errorf("expected no requests during desired state error condition, got %d", q.Len())
	}

	// But fetcher was still called multiple times (polls continued).
	if fetcher.desiredCalls.Load() < 2 {
		t.Errorf("expected multiple desired state fetch calls despite errors, got %d", fetcher.desiredCalls.Load())
	}

	// Cloud fetch should NOT have been called (desired state fetch fails first).
	if fetcher.resourceCalls.Load() != 0 {
		t.Errorf("expected no resource fetch calls when desired state fetch errors, got %d", fetcher.resourceCalls.Load())
	}
}

func TestResourceWatcher_CloudFetchErrorContinues(t *testing.T) {
	q := newTestRequestQueue()
	fetcher := &testFetcher{resourceErr: errors.New("cloud api unavailable")}
	fetcher.setDesiredState("desired")
	key := types.NamespacedName{Namespace: "default", Name: "test"}

	rw := newResourceWatcher(key, "resource-key-1", 50*time.Millisecond, 0, fetcher, NewDeepEqualComparator(), logr.Discard(), nil)

	ctx, cancel := context.WithCancel(context.Background())
	rw.start(ctx, q)

	time.Sleep(200 * time.Millisecond)
	cancel()

	if q.Len() != 0 {
		t.Errorf("expected no requests during cloud error condition, got %d", q.Len())
	}

	// Both fetchers were called (desired state succeeds, cloud fails).
	if fetcher.desiredCalls.Load() < 2 {
		t.Errorf("expected multiple desired state fetch calls, got %d", fetcher.desiredCalls.Load())
	}
	if fetcher.resourceCalls.Load() < 2 {
		t.Errorf("expected multiple resource fetch calls despite errors, got %d", fetcher.resourceCalls.Load())
	}
}

func TestResourceWatcher_ContextCancellation(t *testing.T) {
	q := newTestRequestQueue()
	fetcher := &testFetcher{}
	fetcher.setDesiredState("desired")
	fetcher.setResourceState("different")
	key := types.NamespacedName{Namespace: "default", Name: "test"}

	rw := newResourceWatcher(key, "resource-key-1", 1*time.Hour, 0, fetcher, NewDeepEqualComparator(), logr.Discard(), nil)

	ctx, cancel := context.WithCancel(context.Background())
	rw.start(ctx, q)

	// Drain initial drift request.
	if _, ok := popRequest(q, 2*time.Second); !ok {
		t.Fatal("timed out waiting for initial drift request")
	}

	// Cancel context — goroutine should exit promptly.
	cancel()
	time.Sleep(100 * time.Millisecond)

	// Change state — should NOT produce request since goroutine stopped.
	fetcher.setResourceState("changed-again")
	time.Sleep(100 * time.Millisecond)

	if q.Len() != 0 {
		t.Errorf("expected no requests after cancellation, got %d", q.Len())
	}
}

// A new interval must not wait for the old one, which can be hours long.
func TestResourceWatcher_IntervalChangeAppliesImmediately(t *testing.T) {
	const hour = time.Hour
	tests := []struct {
		name          string
		before, after time.Duration
		changeAt      time.Duration // after the first poll
		jitter        float64
		min, max      time.Duration // from the change to the next poll
	}{
		{"shorter and already due", 12 * hour, time.Minute, hour, 0, 0, 0},
		{"shorter and already due, spread by the jitter", 12 * hour, time.Minute, hour, 0.1, 1, 3 * time.Second},
		{"shorter and not due yet", 12 * hour, 3 * hour, hour, 0, 2 * hour, 2 * hour},
		{"longer", hour, 12 * hour, hour / 2, 0, 12*hour - hour/2, 12*hour - hour/2},
		{"not changed", hour, hour, hour / 2, 0, hour / 2, hour / 2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				polls := make(chan time.Time, 10)
				fetcher := &testFetcher{fetchFn: func(any) (any, error) {
					polls <- time.Now()
					return "same", nil
				}}
				fetcher.setDesiredState("same")
				rw := newResourceWatcher(types.NamespacedName{Name: "x"}, "rk", tt.before, tt.jitter,
					fetcher, NewDeepEqualComparator(), logr.Discard(), nil)
				rw.start(t.Context(), nil)
				defer rw.stop()
				<-polls
				time.Sleep(tt.changeAt)

				rw.updateConfig("rk", tt.after)
				changed := time.Now()
				if got := (<-polls).Sub(changed); got < tt.min || got > tt.max {
					t.Errorf("next poll came after %v, want %v to %v", got, tt.min, tt.max)
				}
				if got := (<-polls).Sub(changed); got < tt.after {
					t.Errorf("second poll came after %v, want at least the new interval %v", got, tt.after)
				}
			})
		})
	}
}

func TestResourceWatcher_PollIntervalUpdate(t *testing.T) {
	fetcher := &testFetcher{}
	fetcher.setDesiredState("v1")
	fetcher.setResourceState("v1")
	key := types.NamespacedName{Namespace: "default", Name: "test"}

	rw := newResourceWatcher(key, "resource-key-1", 1*time.Hour, 0, fetcher, NewDeepEqualComparator(), logr.Discard(), nil)

	if got := rw.currentPollInterval(); got != 1*time.Hour {
		t.Errorf("expected initial poll interval 1h, got %v", got)
	}

	rw.updateConfig("resource-key-1", 30*time.Second)

	if got := rw.currentPollInterval(); got != 30*time.Second {
		t.Errorf("expected updated poll interval 30s, got %v", got)
	}
}

// All resources are registered at almost the same time at startup. Their first
// polls must not all hit the external API at once.
func TestResourceWatcher_InitialDelaySpreadsFirstPolls(t *testing.T) {
	tests := []struct {
		name     string
		interval time.Duration
		jitter   float64
		max      time.Duration // exclusive; zero means no delay at all
	}{
		{"default interval", DefaultPollInterval, 0.1, 3 * time.Second},
		{"short interval", 100 * time.Millisecond, 0.1, 10 * time.Millisecond},
		{"long interval is capped", 12 * time.Hour, 0.1, 3 * time.Second},
		{"jitter disabled", DefaultPollInterval, 0, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rw := newResourceWatcher(types.NamespacedName{}, "rk", tt.interval, tt.jitter,
				&testFetcher{}, NewDeepEqualComparator(), logr.Discard(), nil)
			seen := map[time.Duration]bool{}
			for range 100 {
				d := rw.initialDelay()
				if d < 0 || (d >= tt.max && d != 0) {
					t.Fatalf("delay = %v, want a value in [0, %v)", d, tt.max)
				}
				seen[d] = true
			}
			if tt.max > 0 && len(seen) < 50 {
				t.Errorf("only %d different delays in 100 tries, want them spread", len(seen))
			}
		})
	}
}

// The poll loop must also use that delay for its first poll.
func TestResourceWatcher_FirstPollIsDelayed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		polled := make(chan struct{}, 1)
		fetcher := &testFetcher{fetchFn: func(any) (any, error) {
			polled <- struct{}{}
			return "same", nil
		}}
		fetcher.setDesiredState("same")
		rw := newResourceWatcher(types.NamespacedName{Name: "x"}, "rk", time.Hour, 0.1,
			fetcher, NewDeepEqualComparator(), logr.Discard(), nil)
		begin := time.Now()
		rw.start(t.Context(), nil)
		defer rw.stop()
		<-polled
		if got := time.Since(begin); got <= 0 || got >= 3*time.Second {
			t.Errorf("first poll came after %v, want a random delay between 0 and 3s", got)
		}
	})
}

// A reconciler can call Register at any time and often. That must not wake up
// the poll loop without a change, and must not block while the loop is busy.
func TestResourceWatcher_UpdateConfigSignalsIntervalChange(t *testing.T) {
	synctest.Test(t, func(t *testing.T) { // reports a blocked call immediately
		rw := newResourceWatcher(types.NamespacedName{Name: "x"}, "rk", time.Hour, 0,
			&testFetcher{}, NewDeepEqualComparator(), logr.Discard(), nil)
		rw.updateConfig("rk", time.Hour)
		if len(rw.intervalChanged) != 0 {
			t.Error("expected no signal for the same interval")
		}

		// Nothing reads the signal here, like during a long poll.
		rw.updateConfig("rk", 2*time.Hour)
		rw.updateConfig("rk", 3*time.Hour)
		if len(rw.intervalChanged) != 1 {
			t.Error("expected a signal for the new interval")
		}
		if got := rw.currentPollInterval(); got != 3*time.Hour {
			t.Errorf("poll interval = %v, want the last value 3h", got)
		}
	})
}

func TestResourceWatcher_TransformAppliedBeforeComparison(t *testing.T) {
	type desiredState struct {
		Engine        string
		InstanceClass string
	}
	type cloudResponse struct {
		Engine        string
		InstanceClass string
		LastSyncTime  int64
	}

	q := newTestRequestQueue()
	fetcher := &testFetcher{}
	fetcher.setDesiredState(desiredState{Engine: "postgres", InstanceClass: "db.m5.large"})
	fetcher.setResourceState(cloudResponse{Engine: "postgres", InstanceClass: "db.m5.large", LastSyncTime: 12345})
	// Transform strips the cloud-only field so both sides match.
	fetcher.transformFn = func(raw any) (any, error) {
		resp := raw.(cloudResponse)
		return desiredState{
			Engine:        resp.Engine,
			InstanceClass: resp.InstanceClass,
		}, nil
	}
	key := types.NamespacedName{Namespace: "default", Name: "test"}

	rw := newResourceWatcher(key, "resource-key-1", 50*time.Millisecond, 0, fetcher, NewDeepEqualComparator(), logr.Discard(), nil)

	ctx, cancel := context.WithCancel(context.Background())
	rw.start(ctx, q)

	// States match after transform — no request expected.
	time.Sleep(200 * time.Millisecond)

	if q.Len() != 0 {
		t.Errorf("expected no requests when states match after transform, got %d", q.Len())
	}

	// Now introduce drift in a relevant field.
	fetcher.setResourceState(cloudResponse{Engine: "mysql", InstanceClass: "db.m5.large", LastSyncTime: 99999})

	req, ok := popRequest(q, 2*time.Second)
	if !ok {
		t.Fatal("timed out waiting for drift request after engine changed")
	}
	if req.NamespacedName != key {
		t.Errorf("expected request for %v, got %v", key, req.NamespacedName)
	}

	cancel()
}

func TestResourceWatcher_TransformErrorContinues(t *testing.T) {
	q := newTestRequestQueue()
	fetcher := &testFetcher{
		transformFn: func(raw any) (any, error) {
			return nil, errors.New("transform failed")
		},
	}
	fetcher.setDesiredState("desired")
	fetcher.setResourceState("raw-cloud")
	key := types.NamespacedName{Namespace: "default", Name: "test"}

	rw := newResourceWatcher(key, "resource-key-1", 50*time.Millisecond, 0, fetcher, NewDeepEqualComparator(), logr.Discard(), nil)

	ctx, cancel := context.WithCancel(context.Background())
	rw.start(ctx, q)

	time.Sleep(200 * time.Millisecond)
	cancel()

	if q.Len() != 0 {
		t.Errorf("expected no requests during transform error, got %d", q.Len())
	}

	// Both fetch calls were made (transform fails after fetch succeeds).
	if fetcher.desiredCalls.Load() < 2 {
		t.Errorf("expected multiple desired state fetch calls, got %d", fetcher.desiredCalls.Load())
	}
	if fetcher.resourceCalls.Load() < 2 {
		t.Errorf("expected multiple resource fetch calls, got %d", fetcher.resourceCalls.Load())
	}
}

func TestResourceWatcher_TransformWithCmpOptions(t *testing.T) {
	type normalizedState struct {
		Engine        string
		InstanceClass string
		Tags          []string
	}
	type cloudResponse struct {
		Engine        string
		InstanceClass string
		Tags          []string
		UpdatedAt     int64
	}

	q := newTestRequestQueue()
	fetcher := &testFetcher{}
	fetcher.setDesiredState(normalizedState{
		Engine:        "postgres",
		InstanceClass: "db.m5.large",
		Tags:          []string{"prod", "us-east"},
	})
	// Cloud returns tags in different order — should not drift with SortSlices.
	fetcher.setResourceState(cloudResponse{
		Engine:        "postgres",
		InstanceClass: "db.m5.large",
		Tags:          []string{"us-east", "prod"},
		UpdatedAt:     99999,
	})
	fetcher.transformFn = func(raw any) (any, error) {
		resp := raw.(cloudResponse)
		return normalizedState{
			Engine:        resp.Engine,
			InstanceClass: resp.InstanceClass,
			Tags:          resp.Tags,
		}, nil
	}
	key := types.NamespacedName{Namespace: "default", Name: "test"}

	comparator := NewDeepEqualComparator(
		cmpopts.SortSlices(func(a, b string) bool { return a < b }),
	)

	rw := newResourceWatcher(key, "resource-key-1", 50*time.Millisecond, 0, fetcher, comparator, logr.Discard(), nil)

	ctx, cancel := context.WithCancel(context.Background())
	rw.start(ctx, q)

	// Tag order differs but SortSlices makes them equal — no drift.
	time.Sleep(200 * time.Millisecond)

	if q.Len() != 0 {
		t.Errorf("expected no requests when only tag order differs, got %d", q.Len())
	}

	cancel()
}

func TestResourceWatcher_StatusUpdaterCalledOnEveryPoll(t *testing.T) {
	q := newTestRequestQueue()
	fetcher := &testFetcherWithStatusUpdater{}
	fetcher.setDesiredState("same")
	fetcher.setResourceState("same") // no drift
	key := types.NamespacedName{Namespace: "default", Name: "test-status"}

	rw := newResourceWatcher(key, "rk", 50*time.Millisecond, 0, fetcher, NewDeepEqualComparator(), logr.Discard(), nil)

	ctx, cancel := context.WithCancel(context.Background())
	rw.start(ctx, q)

	time.Sleep(200 * time.Millisecond)
	cancel()

	// Status updater should have been called on every poll, even without drift.
	if calls := fetcher.statusCalls.Load(); calls < 2 {
		t.Errorf("expected multiple status update calls, got %d", calls)
	}

	if q.Len() != 0 {
		t.Errorf("expected no drift requests, got %d", q.Len())
	}
}

func TestResourceWatcher_StatusUpdaterReceivesRawState(t *testing.T) {
	fetcher := &testFetcherWithStatusUpdater{}
	fetcher.setDesiredState("desired")
	fetcher.setResourceState("raw-external-state")
	// Transform changes the state, but UpdateResourceStatus should get the raw value.
	fetcher.transformFn = func(raw any) (any, error) {
		return "transformed", nil
	}
	key := types.NamespacedName{Namespace: "default", Name: "test-raw"}

	rw := newResourceWatcher(key, "rk", 1*time.Hour, 0, fetcher, NewDeepEqualComparator(), logr.Discard(), nil)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	rw.poll(ctx)

	if got := fetcher.lastState.Load(); got != "raw-external-state" {
		t.Errorf("expected raw state passed to UpdateResourceStatus, got %v", got)
	}
}

func TestResourceWatcher_StatusUpdaterErrorDoesNotBlockPoll(t *testing.T) {
	q := newTestRequestQueue()
	fetcher := &testFetcherWithStatusUpdater{statusErr: errors.New("status update failed")}
	fetcher.setDesiredState("desired")
	fetcher.setResourceState("different") // drift exists
	key := types.NamespacedName{Namespace: "default", Name: "test-status-err"}

	rw := newResourceWatcher(key, "rk", 1*time.Hour, 0, fetcher, NewDeepEqualComparator(), logr.Discard(), nil)
	rw.queue = q

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	rw.poll(ctx)

	// Status update errored, but drift detection should still proceed.
	req, ok := popRequest(q, 100*time.Millisecond)
	if !ok {
		t.Fatal("expected drift request despite status update error")
	}
	if req.NamespacedName != key {
		t.Errorf("expected request for %v, got %v", key, req.NamespacedName)
	}

	if fetcher.statusCalls.Load() != 1 {
		t.Errorf("expected 1 status update call, got %d", fetcher.statusCalls.Load())
	}
}

// A nil desired state means "nothing to compare", not "drift on every poll".
func TestResourceWatcher_NilDesiredStateSkipsComparison(t *testing.T) {
	fetcher := &testFetcherWithStatusUpdater{}
	fetcher.setDesiredState("desired")
	fetcher.setResourceState("different")
	q := newTestRequestQueue()
	defer q.ShutDown()
	key := types.NamespacedName{Namespace: "default", Name: "observed"}
	rw := newResourceWatcher(key, "rk", time.Hour, 0, fetcher, NewDeepEqualComparator(), logr.Discard(), nil)
	rw.queue = q
	rw.poll(t.Context())
	if _, ok := popRequest(q, time.Second); !ok {
		t.Fatal("expected drift while there is a desired state")
	}

	fetcher.setDesiredState(nil)
	rw.poll(t.Context())

	if _, ok := popRequest(q, 50*time.Millisecond); ok {
		t.Error("expected no reconcile without a desired state")
	}
	if _, ok := rw.getLastDrift(); ok {
		t.Error("expected the old drift to be cleared")
	}
	if got := fetcher.statusCalls.Load(); got != 2 {
		t.Errorf("status updates = %d, want 2", got)
	}

	fetcher.mu.Lock()
	fetcher.resourceErr = ErrExternalResourceNotFound
	fetcher.mu.Unlock()
	rw.poll(t.Context())
	if _, ok := popRequest(q, time.Second); !ok {
		t.Error("expected a missing resource to be reported without a desired state too")
	}
}

func TestResourceWatcher_LastDriftPopulatedAndCleared(t *testing.T) {
	q := newTestRequestQueue()
	fetcher := &testFetcher{}
	fetcher.setDesiredState("running")
	fetcher.setResourceState("stopped")
	key := types.NamespacedName{Namespace: "ns", Name: "db"}

	rw := newResourceWatcher(key, "rk", 1*time.Hour, 0, fetcher, NewDeepEqualComparator(), logr.Discard(), nil)
	rw.queue = q

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	if _, ok := rw.getLastDrift(); ok {
		t.Fatal("expected no drift before any poll")
	}

	rw.poll(ctx)
	if _, ok := popRequest(q, 100*time.Millisecond); !ok {
		t.Fatal("expected drift request after drifted poll")
	}

	info, ok := rw.getLastDrift()
	if !ok {
		t.Fatal("expected drift to be recorded after drifted poll")
	}
	if info.Key != key {
		t.Errorf("DriftInfo.Key = %v, want %v", info.Key, key)
	}
	if info.DetectedAt.IsZero() {
		t.Error("DriftInfo.DetectedAt should not be zero")
	}
	if info.Diff == "" {
		t.Error("expected DriftInfo.Diff to be populated by DeepEqualComparator")
	}

	// External resource is brought back into compliance — next poll should
	// observe no drift and clear the recorded entry.
	fetcher.setResourceState("running")
	rw.poll(ctx)

	if _, ok := rw.getLastDrift(); ok {
		t.Error("expected last drift to be cleared after clean poll")
	}
}

func TestResourceWatcher_WithoutStatusUpdaterStillWorks(t *testing.T) {
	// testFetcher does NOT implement ResourceStatusUpdater — poll should work normally.
	q := newTestRequestQueue()
	fetcher := &testFetcher{}
	fetcher.setDesiredState("desired")
	fetcher.setResourceState("different")
	key := types.NamespacedName{Namespace: "default", Name: "test-no-updater"}

	rw := newResourceWatcher(key, "rk", 1*time.Hour, 0, fetcher, NewDeepEqualComparator(), logr.Discard(), nil)
	rw.queue = q

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	rw.poll(ctx)

	req, ok := popRequest(q, 100*time.Millisecond)
	if !ok {
		t.Fatal("expected drift request without status updater")
	}
	if req.NamespacedName != key {
		t.Errorf("expected request for %v, got %v", key, req.NamespacedName)
	}
}

// A panic in user code must cost one poll cycle, not the process.
func TestResourceWatcher_PanicInFetcherIsContained(t *testing.T) {
	fetcher := &testFetcher{}
	fetcher.setDesiredState("desired")
	fetcher.setResourceState("actual")
	fetcher.transformFn = func(any) (any, error) {
		panic("external SDK blew up")
	}

	key := types.NamespacedName{Namespace: "default", Name: "panicking"}
	rw := newResourceWatcher(key, "resource-key", 10*time.Millisecond, 0,
		fetcher, NewDeepEqualComparator(), logr.Discard(), nil)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	q := newTestRequestQueue()
	rw.start(ctx, q)

	// The loop must survive the panic and keep polling.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && fetcher.desiredCalls.Load() < 3 {
		time.Sleep(5 * time.Millisecond)
	}
	if got := fetcher.desiredCalls.Load(); got < 3 {
		t.Fatalf("expected polling to continue after a panic, got %d poll(s)", got)
	}

	// A panicking poll produces no drift event.
	if q.Len() != 0 {
		t.Errorf("expected no reconcile requests from panicking polls, got %d", q.Len())
	}
}

// Same for a custom comparator that panics.
func TestResourceWatcher_PanicInComparatorIsContained(t *testing.T) {
	fetcher := &testFetcher{}
	fetcher.setDesiredState("desired")
	fetcher.setResourceState("different")

	key := types.NamespacedName{Namespace: "default", Name: "panicking-comparator"}
	rw := newResourceWatcher(key, "resource-key", 10*time.Millisecond, 0,
		fetcher, panicComparator{}, logr.Discard(), nil)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	rw.start(ctx, newTestRequestQueue())

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && fetcher.desiredCalls.Load() < 3 {
		time.Sleep(5 * time.Millisecond)
	}
	if got := fetcher.desiredCalls.Load(); got < 3 {
		t.Fatalf("expected polling to continue after a comparator panic, got %d poll(s)", got)
	}
}

// panicComparator exercises the guard in the poll loop itself;
// DeepEqualComparator recovers on its own.
// diffPanicComparator finds drift, then panics while it describes it.
type diffPanicComparator struct{}

func (diffPanicComparator) HasDrifted(_, _ any) (bool, error) { return true, nil }
func (diffPanicComparator) Diff(_, _ any) string              { panic("diff blew up") }

// statusPanicFetcher panics in the optional status callback.
type statusPanicFetcher struct{ testFetcher }

func (*statusPanicFetcher) UpdateResourceStatus(context.Context, types.NamespacedName, any) error {
	panic("status update blew up")
}

// Diff text and status updates are optional extras. A panic in either must not
// lose the reconcile for real drift.
func TestResourceWatcher_PanicInOptionalCodeStillReconciles(t *testing.T) {
	plain := &testFetcher{desiredState: "desired", resourceState: "different"}
	panicking := &statusPanicFetcher{}
	panicking.setDesiredState("desired")
	panicking.setResourceState("different")

	tests := []struct {
		name       string
		fetcher    ResourceStateFetcher
		comparator StateComparator
	}{
		{"Diff", plain, diffPanicComparator{}},
		{"UpdateResourceStatus", panicking, NewDeepEqualComparator()},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			key := types.NamespacedName{Namespace: "default", Name: "panicky"}
			rw := newResourceWatcher(key, "rk", time.Hour, 0, tt.fetcher, tt.comparator, logr.Discard(), nil)
			q := newTestRequestQueue()
			defer q.ShutDown()
			rw.queue = q

			rw.poll(context.Background())

			if _, ok := popRequest(q, time.Second); !ok {
				t.Fatal("expected a reconcile request despite the panic")
			}
			info, ok := rw.getLastDrift()
			if !ok {
				t.Fatal("expected LastDrift to be set")
			}
			if info.Diff == "" {
				t.Error("expected a non-empty Diff")
			}
		})
	}
}

// blockingFetcher hangs on its first external call until the context ends.
type blockingFetcher struct {
	testFetcher
	calls atomic.Int64
}

func (f *blockingFetcher) FetchExternalResource(ctx context.Context, _ any) (any, error) {
	if f.calls.Add(1) == 1 {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return "different", nil
}

// A call that hangs must fail the poll, not end drift detection.
func TestResourceWatcher_HungFetchTimesOutAndPollingContinues(t *testing.T) {
	fetcher := &blockingFetcher{}
	fetcher.setDesiredState("desired")
	m, reg := newTestMetrics(t)
	key := types.NamespacedName{Namespace: "default", Name: "hung"}
	rw := newResourceWatcher(key, "rk", 5*time.Millisecond, 0, fetcher, NewDeepEqualComparator(), logr.Discard(), m)
	rw.pollTimeout = 20 * time.Millisecond
	q := newTestRequestQueue()
	defer q.ShutDown()
	rw.start(t.Context(), q)
	defer rw.stop()

	if _, ok := popRequest(q, 2*time.Second); !ok {
		t.Fatal("expected polling to continue and find the drift after the hung call")
	}
	labels := map[string]string{"controller": "test-controller", "namespace": "default", "name": "hung"}
	if got := getCounterValue(t, reg, "kube_external_watcher_fetch_external_errors_total", labels); got != 1 {
		t.Errorf("fetch errors = %v, want 1", got)
	}
}

// The raw resource can depend on the context, for example a response body.
func TestResourceWatcher_ContextStaysAliveAfterFetch(t *testing.T) {
	var fetchCtx context.Context
	fetcher := &ctxFetcher{onFetch: func(ctx context.Context) { fetchCtx = ctx }}
	fetcher.transformFn = func(raw any) (any, error) { return raw, fetchCtx.Err() }
	m, reg := newTestMetrics(t)
	key := types.NamespacedName{Namespace: "default", Name: "body"}
	rw := newResourceWatcher(key, "rk", time.Hour, 0, fetcher, NewDeepEqualComparator(), logr.Discard(), m)
	rw.pollTimeout = time.Minute

	rw.poll(t.Context())

	labels := map[string]string{"controller": "test-controller", "namespace": "default", "name": "body", "result": "success"}
	if got := getCounterValue(t, reg, "kube_external_watcher_poll_total", labels); got != 1 {
		t.Errorf("successful polls = %v, want 1", got)
	}
}

type ctxFetcher struct {
	testFetcher
	onFetch func(context.Context)
	onReady func(context.Context)
}

func (f *ctxFetcher) FetchExternalResource(ctx context.Context, _ any) (any, error) {
	f.onFetch(ctx)
	return nil, nil
}

func (f *ctxFetcher) IsResourceReadyToWatch(ctx context.Context, _ types.NamespacedName) bool {
	f.onReady(ctx)
	return true
}

type panicComparator struct{}

func (panicComparator) HasDrifted(_, _ any) (bool, error) { panic("comparator blew up") }
func (panicComparator) Diff(_, _ any) string              { panic("comparator blew up") }

// A repointed resource must be polled with the new key.
func TestResourceWatcher_UpdateConfigChangesResourceKey(t *testing.T) {
	fetcher := &testFetcher{}
	key := types.NamespacedName{Namespace: "default", Name: "repointed"}
	rw := newResourceWatcher(key, "resource-old", time.Hour, 0,
		fetcher, NewDeepEqualComparator(), logr.Discard(), nil)

	if got, _ := rw.currentResourceKey(); got != "resource-old" {
		t.Fatalf("initial resource key = %v, want resource-old", got)
	}

	rw.updateConfig("resource-new", time.Hour)

	if got, _ := rw.currentResourceKey(); got != "resource-new" {
		t.Errorf("resource key = %v, want resource-new", got)
	}
}

func TestResourceWatcher_NotFoundTriggersReconcile(t *testing.T) {
	var transformCalls atomic.Int64
	fetcher := &testFetcherWithStatusUpdater{}
	fetcher.setDesiredState(nil) // removal must not depend on the comparison
	fetcher.resourceErr = fmt.Errorf("describe instance: %w", ErrExternalResourceNotFound)
	fetcher.transformFn = func(raw any) (any, error) {
		transformCalls.Add(1)
		return raw, nil
	}

	key := types.NamespacedName{Namespace: "default", Name: "removed"}
	rw := newResourceWatcher(key, "rk", time.Hour, 0, fetcher, NewDeepEqualComparator(), logr.Discard(), nil)
	q := newTestRequestQueue()
	defer q.ShutDown()
	rw.queue = q

	rw.poll(context.Background())

	req, ok := popRequest(q, time.Second)
	if !ok {
		t.Fatal("expected a reconcile request for the removed resource")
	}
	if req.NamespacedName != key {
		t.Errorf("request key = %v, want %v", req.NamespacedName, key)
	}
	if got := fetcher.statusCalls.Load(); got != 0 {
		t.Errorf("UpdateResourceStatus called %d times, want 0", got)
	}
	if got := transformCalls.Load(); got != 0 {
		t.Errorf("TransformExternalState called %d times, want 0", got)
	}

	info, ok := rw.getLastDrift()
	if !ok {
		t.Fatal("expected LastDrift to be set")
	}
	if info.Reason != DriftReasonNotFound {
		t.Errorf("Reason = %q, want %q", info.Reason, DriftReasonNotFound)
	}
	if info.Diff == "" {
		t.Error("expected a non-empty Diff")
	}
}

func TestResourceWatcher_NotFoundClearedWhenResourceReturns(t *testing.T) {
	fetcher := &testFetcher{resourceErr: ErrExternalResourceNotFound}
	fetcher.setDesiredState("state")
	fetcher.setResourceState("state")

	key := types.NamespacedName{Namespace: "default", Name: "recreated"}
	rw := newResourceWatcher(key, "rk", time.Hour, 0, fetcher, NewDeepEqualComparator(), logr.Discard(), nil)

	rw.poll(context.Background())
	if _, ok := rw.getLastDrift(); !ok {
		t.Fatal("expected LastDrift to be set while the resource is missing")
	}

	fetcher.mu.Lock()
	fetcher.resourceErr = nil
	fetcher.mu.Unlock()

	rw.poll(context.Background())
	if _, ok := rw.getLastDrift(); ok {
		t.Error("expected LastDrift to clear once the resource is back")
	}
}

func TestResourceWatcher_StateDriftReportsMismatchReason(t *testing.T) {
	fetcher := &testFetcher{}
	fetcher.setDesiredState("desired")
	fetcher.setResourceState("actual")

	key := types.NamespacedName{Namespace: "default", Name: "changed"}
	rw := newResourceWatcher(key, "rk", time.Hour, 0, fetcher, NewDeepEqualComparator(), logr.Discard(), nil)

	rw.poll(context.Background())

	info, ok := rw.getLastDrift()
	if !ok {
		t.Fatal("expected LastDrift to be set")
	}
	if info.Reason != DriftReasonStateMismatch {
		t.Errorf("Reason = %q, want %q", info.Reason, DriftReasonStateMismatch)
	}
}

// compositeKey can't be compared with != because it holds a slice.
type compositeKey struct {
	IDs []string
}

func TestResourceWatcher_NotFoundWithStaleKeySwitchesKey(t *testing.T) {
	fetcher := &testFetcher{resourceErr: ErrExternalResourceNotFound, ready: true}
	fetcher.setDesiredState("state")

	key := types.NamespacedName{Namespace: "default", Name: "repointed"}
	rw := newResourceWatcher(key, compositeKey{IDs: []string{"old"}}, time.Hour, 0,
		fetcher, NewDeepEqualComparator(), logr.Discard(), nil)
	rw.resolveKey = func(context.Context) (any, error) {
		return compositeKey{IDs: []string{"new"}}, nil
	}
	q := newTestRequestQueue()
	defer q.ShutDown()
	rw.queue = q

	rw.poll(context.Background())

	if q.Len() != 0 {
		t.Errorf("expected no reconcile for a stale key, queue len = %d", q.Len())
	}
	if _, ok := rw.getLastDrift(); ok {
		t.Error("expected no LastDrift for a stale key")
	}
	current, _ := rw.currentResourceKey()
	got := current.(compositeKey)
	if len(got.IDs) != 1 || got.IDs[0] != "new" {
		t.Errorf("resource key = %v, want the new key", got)
	}
}

func TestResourceWatcher_NotFoundWithCurrentKeyReports(t *testing.T) {
	fetcher := &testFetcher{resourceErr: ErrExternalResourceNotFound}
	fetcher.setDesiredState("state")

	key := types.NamespacedName{Namespace: "default", Name: "really-gone"}
	rw := newResourceWatcher(key, compositeKey{IDs: []string{"id"}}, time.Hour, 0,
		fetcher, NewDeepEqualComparator(), logr.Discard(), nil)
	rw.resolveKey = func(context.Context) (any, error) {
		return compositeKey{IDs: []string{"id"}}, nil
	}
	q := newTestRequestQueue()
	defer q.ShutDown()
	rw.queue = q

	rw.poll(context.Background())

	if _, ok := popRequest(q, time.Second); !ok {
		t.Fatal("expected a reconcile request when the current key is missing")
	}
}

func TestResourceWatcher_NotFoundUnconfirmedDoesNotReport(t *testing.T) {
	fetcher := &testFetcher{resourceErr: ErrExternalResourceNotFound}
	fetcher.setDesiredState("state")

	key := types.NamespacedName{Namespace: "default", Name: "unconfirmed"}
	rw := newResourceWatcher(key, "rk", time.Hour, 0, fetcher, NewDeepEqualComparator(), logr.Discard(), nil)
	rw.resolveKey = func(context.Context) (any, error) {
		return nil, errors.New("cache unavailable")
	}
	q := newTestRequestQueue()
	defer q.ShutDown()
	rw.queue = q

	rw.poll(context.Background())

	if q.Len() != 0 {
		t.Errorf("expected no reconcile when the key can't be confirmed, queue len = %d", q.Len())
	}
	if _, ok := rw.getLastDrift(); ok {
		t.Error("expected no LastDrift when the key can't be confirmed")
	}
}

// The key changes while a fetch of the old ID is in flight. Whatever that
// fetch returns, it says nothing about the new resource.
func TestResourceWatcher_KeyChangeDuringPollDiscardsResult(t *testing.T) {
	tests := []struct {
		name  string
		state any
		err   error
	}{
		{name: "old resource not found", err: ErrExternalResourceNotFound},
		{name: "old resource drifted", state: "different"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fetcher := &testFetcherWithStatusUpdater{}
			fetcher.setDesiredState("state")
			key := types.NamespacedName{Namespace: "default", Name: "recreated"}
			rw := newResourceWatcher(key, "old", time.Hour, 0,
				fetcher, NewDeepEqualComparator(), logr.Discard(), nil)
			fetcher.fetchFn = func(any) (any, error) {
				rw.updateConfig("new", time.Hour)
				return tt.state, tt.err
			}
			q := newTestRequestQueue()
			defer q.ShutDown()
			rw.queue = q

			rw.poll(context.Background())

			if q.Len() != 0 {
				t.Errorf("expected no reconcile for the old ID, queue len = %d", q.Len())
			}
			if info, ok := rw.getLastDrift(); ok {
				t.Errorf("expected no LastDrift for the old ID, got %q", info.Reason)
			}
			if got := fetcher.statusCalls.Load(); got != 0 {
				t.Errorf("UpdateResourceStatus called %d times with the old resource, want 0", got)
			}
		})
	}
}

// The key can also change after the fetch, while the poll compares states.
func TestResourceWatcher_KeyChangeDuringCompareDiscardsDrift(t *testing.T) {
	fetcher := &testFetcher{}
	fetcher.setDesiredState("state")
	fetcher.setResourceState("different")
	key := types.NamespacedName{Namespace: "default", Name: "recreated"}
	rw := newResourceWatcher(key, "old", time.Hour, 0,
		fetcher, NewDeepEqualComparator(), logr.Discard(), nil)
	fetcher.transformFn = func(raw any) (any, error) {
		rw.updateConfig("new", time.Hour)
		return raw, nil
	}
	q := newTestRequestQueue()
	defer q.ShutDown()
	rw.queue = q

	rw.poll(context.Background())

	if q.Len() != 0 {
		t.Errorf("expected no reconcile for the old ID, queue len = %d", q.Len())
	}
	if _, ok := rw.getLastDrift(); ok {
		t.Error("expected no LastDrift for the old ID")
	}
}

// A reconciler that recreates a removed resource must not see NotFound again
// for the new ID. Re-registering the same ID must keep the drift, because
// manual-mode reconcilers call Register before they read LastDrift.
func TestResourceWatcher_LastDriftClearedOnlyWhenKeyChanges(t *testing.T) {
	fetcher := &testFetcher{resourceErr: ErrExternalResourceNotFound}
	key := types.NamespacedName{Namespace: "default", Name: "recreated"}
	rw := newResourceWatcher(key, compositeKey{IDs: []string{"old"}}, time.Hour, 0,
		fetcher, NewDeepEqualComparator(), logr.Discard(), nil)

	rw.poll(context.Background())

	rw.updateConfig(compositeKey{IDs: []string{"old"}}, time.Minute)
	if _, ok := rw.getLastDrift(); !ok {
		t.Fatal("expected LastDrift to survive an update with the same key")
	}
	rw.updateConfig(compositeKey{IDs: []string{"new"}}, time.Minute)
	if _, ok := rw.getLastDrift(); ok {
		t.Error("expected LastDrift to clear when the key changes")
	}
}
