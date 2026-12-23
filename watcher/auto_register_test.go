package watcher

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	toolscache "k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/workqueue"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

type fakeRegistration struct {
	toolscache.ResourceEventHandlerRegistration // embed interface for only HasSynced is implemented
}

func (f *fakeRegistration) HasSynced() bool { return true }

// fakeInformer keeps a store of objects that, like a real informer, is
// updated before the event handler runs, so fakeCache.Get sees it.
type fakeInformer struct {
	cache.Informer // embed interface for only AddEventHandler is implemented
	handler        toolscache.ResourceEventHandler

	mu      sync.Mutex
	store   map[types.NamespacedName]client.Object
	version int
}

func (f *fakeInformer) setStored(obj any, deleted bool) {
	if d, ok := obj.(toolscache.DeletedFinalStateUnknown); ok {
		obj = d.Obj
	}
	cObj, ok := obj.(client.Object)
	if !ok {
		return
	}
	key := types.NamespacedName{Namespace: cObj.GetNamespace(), Name: cObj.GetName()}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.store == nil {
		f.store = make(map[types.NamespacedName]client.Object)
	}
	if deleted {
		delete(f.store, key)
	} else {
		stored := cObj.DeepCopyObject().(client.Object)
		f.version++
		stored.SetResourceVersion(fmt.Sprint(f.version))
		f.store[key] = stored
	}
}

func (f *fakeInformer) storedID(key types.NamespacedName) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.store[key].(*corev1.ConfigMap).Data["id"]
}

func (f *fakeInformer) AddEventHandler(handler toolscache.ResourceEventHandler) (toolscache.ResourceEventHandlerRegistration, error) {
	f.handler = toolscache.ResourceEventHandlerFuncs{
		AddFunc: func(obj any) {
			f.setStored(obj, false)
			handler.OnAdd(obj, false)
		},
		UpdateFunc: func(oldObj, newObj any) {
			f.setStored(newObj, false)
			handler.OnUpdate(oldObj, newObj)
		},
		DeleteFunc: func(obj any) {
			f.setStored(obj, true)
			handler.OnDelete(obj)
		},
	}
	return &fakeRegistration{}, nil
}

type fakeCache struct {
	cache.Cache // embed interface for only GetInformer and Get are implemented
	informer    *fakeInformer
	getErr      error
}

func (f *fakeCache) Get(_ context.Context, key client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
	f.informer.mu.Lock()
	defer f.informer.mu.Unlock()
	stored, ok := f.informer.store[key]
	if !ok {
		return apierrors.NewNotFound(corev1.Resource("configmaps"), key.Name)
	}
	stored.(*corev1.ConfigMap).DeepCopyInto(obj.(*corev1.ConfigMap))
	return nil
}

func (f *fakeCache) GetInformer(_ context.Context, _ client.Object, _ ...cache.InformerGetOption) (cache.Informer, error) {
	if f.getErr != nil {
		return nil, f.getErr
	}
	return f.informer, nil
}

// helpers

// newTestObj creates a corev1.ConfigMap for use as a simulated informer event.
// ConfigMap is used as a generic, dependency-free client.Object — its shape
// is irrelevant to the watcher logic.
func newTestObj(name string) client.Object {
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: "default",
		},
	}
}

// setupTestWatcher creates an ExternalWatcher configured with auto-register
// and calls setupAutoRegister. Returns the watcher, the fake informer (so
// tests can fire events), the workqueue (for asserting on enqueued
// reconcile.Requests), and the testFetcher (so tests can control readiness).
func setupTestWatcher(t *testing.T, extractor ConfigExtractorFn) (*ExternalWatcher, *fakeInformer, workqueue.TypedRateLimitingInterface[reconcile.Request], *testFetcher) {
	t.Helper()
	fi := &fakeInformer{}
	fc := &fakeCache{informer: fi}

	fetcher := &testFetcher{ready: true}
	fetcher.setDesiredState("desired")
	fetcher.setResourceState("different")

	w := &ExternalWatcher{
		fetcher:             fetcher,
		comparator:          NewDeepEqualComparator(),
		defaultPollInterval: 50 * time.Millisecond,
		logger:              logr.Discard(),
		watchers:            make(map[types.NamespacedName]*resourceWatcher),
		autoRegister: &autoRegisterConfig{
			cache:     fc,
			obj:       &corev1.ConfigMap{},
			extractor: extractor,
			retryConfig: ReadinessRetryConfig{
				InitialInterval: 5 * time.Millisecond,
				MaxInterval:     20 * time.Millisecond,
				MaxRetries:      0,
			},
			checks:  make(chan struct{}, maxReadinessChecks),
			retries: make(map[types.NamespacedName]*readinessRetry),
		},
	}

	if err := setupAutoRegister(context.Background(), w); err != nil {
		t.Fatalf("setupAutoRegister failed: %v", err)
	}

	q := workqueue.NewTypedRateLimitingQueue(
		workqueue.DefaultTypedControllerRateLimiter[reconcile.Request](),
	)
	return w, fi, q, fetcher
}

// setupTestWatcherWithFilter is like setupTestWatcher but attaches an EventFilter.
func setupTestWatcherWithFilter(t *testing.T, extractor ConfigExtractorFn, filter EventFilter) (*ExternalWatcher, *fakeInformer) {
	t.Helper()
	fi := &fakeInformer{}
	fc := &fakeCache{informer: fi}

	fetcher := &testFetcher{ready: true}
	fetcher.setDesiredState("desired")
	fetcher.setResourceState("different")

	w := &ExternalWatcher{
		fetcher:             fetcher,
		comparator:          NewDeepEqualComparator(),
		defaultPollInterval: 50 * time.Millisecond,
		logger:              logr.Discard(),
		watchers:            make(map[types.NamespacedName]*resourceWatcher),
		autoRegister: &autoRegisterConfig{
			cache:     fc,
			obj:       &corev1.ConfigMap{},
			extractor: extractor,
			filter:    &filter,
			retryConfig: ReadinessRetryConfig{
				InitialInterval: 5 * time.Millisecond,
				MaxInterval:     20 * time.Millisecond,
				MaxRetries:      0,
			},
			checks:  make(chan struct{}, maxReadinessChecks),
			retries: make(map[types.NamespacedName]*readinessRetry),
		},
	}

	if err := setupAutoRegister(context.Background(), w); err != nil {
		t.Fatalf("setupAutoRegister failed: %v", err)
	}

	return w, fi
}

// isRetryPending returns whether a readiness retry goroutine is active for the given key.
func isRetryPending(w *ExternalWatcher, key types.NamespacedName) bool {
	ar := w.autoRegister
	if ar == nil {
		return false
	}
	ar.mu.Lock()
	defer ar.mu.Unlock()
	_, ok := ar.retries[key]
	return ok
}

// waitForRetryDone polls until isRetryPending returns false or the timeout expires.
func waitForRetryDone(t *testing.T, w *ExternalWatcher, key types.NamespacedName) {
	t.Helper()
	deadline := time.After(2 * time.Second)
	for {
		if !isRetryPending(w, key) {
			return
		}
		select {
		case <-deadline:
			t.Fatal("timed out waiting for retry goroutine to exit")
		case <-time.After(5 * time.Millisecond):
		}
	}
}

// waitFor polls cond until it is true or the timeout expires.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// waitForFailedCheck waits until a readiness check that started after this
// call has ended. It needs a resource that is not ready: the next check of
// that resource starts only after the last one has ended.
func waitForFailedCheck(t *testing.T, fetcher *testFetcher) {
	t.Helper()
	before := fetcher.readyCalls.Load()
	waitFor(t, "readiness checks", func() bool { return fetcher.readyCalls.Load() >= before+2 })
}

// startTestWatcher marks the watcher as started with the given queue so
// Register spawns goroutines that enqueue onto it.
func startTestWatcher(t *testing.T, w *ExternalWatcher, q workqueue.TypedRateLimitingInterface[reconcile.Request]) context.CancelFunc {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	w.mu.Lock()
	w.ctx = ctx
	w.queue = q
	w.started = true
	w.mu.Unlock()
	return cancel
}

// waitForQueueRequest waits up to 2s for at least one request, returning it
// (consumed) or failing the test.
func waitForQueueRequest(t *testing.T, q workqueue.TypedRateLimitingInterface[reconcile.Request]) reconcile.Request {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if q.Len() > 0 {
			req, _ := q.Get()
			q.Done(req)
			q.Forget(req)
			return req
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("timed out waiting for reconcile request")
	return reconcile.Request{}
}

// Tests

func TestAutoRegister_AddEventRegistersResource(t *testing.T) {
	w, fi, q, _ := setupTestWatcher(t, func(obj client.Object) ResourceConfig {
		return ResourceConfig{ResourceKey: "resource-" + obj.GetName()}
	})

	cancel := startTestWatcher(t, w, q)
	defer cancel()

	// Simulate an Add event from the informer.
	obj := newTestObj("my-resource")
	fi.handler.OnAdd(obj, false)

	key := types.NamespacedName{Namespace: "default", Name: "my-resource"}
	waitForRetryDone(t, w, key)
	if !w.IsRegistered(key) {
		t.Fatal("expected resource to be registered after Add event")
	}

	// The resource watcher should detect drift and enqueue a reconcile request.
	req := waitForQueueRequest(t, q)
	if req.NamespacedName != key {
		t.Errorf("expected request for %v, got %v", key, req.NamespacedName)
	}
}

func TestAutoRegister_UpdateEventUpdatesConfig(t *testing.T) {
	callCount := 0
	w, fi, q, _ := setupTestWatcher(t, func(obj client.Object) ResourceConfig {
		callCount++
		return ResourceConfig{
			PollInterval: time.Duration(callCount) * time.Second,
			ResourceKey:  "resource-" + obj.GetName(),
		}
	})

	cancel := startTestWatcher(t, w, q)
	defer cancel()

	obj := newTestObj("updatable")

	key := types.NamespacedName{Namespace: "default", Name: "updatable"}

	// Add then Update.
	fi.handler.OnAdd(obj, false)
	waitForRetryDone(t, w, key)
	fi.handler.OnUpdate(obj, obj)
	waitForRetryDone(t, w, key)

	if !w.IsRegistered(key) {
		t.Fatal("expected resource to remain registered after Update event")
	}

	// Extractor was called twice (once for add, once for update).
	if callCount != 2 {
		t.Errorf("expected extractor called 2 times, got %d", callCount)
	}
}

func TestAutoRegister_DeleteEventUnregistersResource(t *testing.T) {
	w, fi, q, _ := setupTestWatcher(t, func(obj client.Object) ResourceConfig {
		return ResourceConfig{ResourceKey: "resource-" + obj.GetName()}
	})

	cancel := startTestWatcher(t, w, q)
	defer cancel()

	obj := newTestObj("to-delete")

	// Add then Delete.
	fi.handler.OnAdd(obj, false)

	key := types.NamespacedName{Namespace: "default", Name: "to-delete"}
	waitForRetryDone(t, w, key)
	if !w.IsRegistered(key) {
		t.Fatal("expected resource to be registered after Add")
	}

	fi.handler.OnDelete(obj)

	if w.IsRegistered(key) {
		t.Error("expected resource to be unregistered after Delete event")
	}
}

func TestAutoRegister_DeleteTombstoneHandled(t *testing.T) {
	w, fi, q, _ := setupTestWatcher(t, func(obj client.Object) ResourceConfig {
		return ResourceConfig{ResourceKey: "resource-" + obj.GetName()}
	})

	cancel := startTestWatcher(t, w, q)
	defer cancel()

	obj := newTestObj("tombstone-obj")
	fi.handler.OnAdd(obj, false)

	key := types.NamespacedName{Namespace: "default", Name: "tombstone-obj"}
	waitForRetryDone(t, w, key)
	if !w.IsRegistered(key) {
		t.Fatal("expected resource to be registered after Add")
	}

	// Simulate a DeletedFinalStateUnknown tombstone.
	tombstone := toolscache.DeletedFinalStateUnknown{
		Key: "default/tombstone-obj",
		Obj: obj,
	}
	fi.handler.OnDelete(tombstone)

	if w.IsRegistered(key) {
		t.Error("expected resource to be unregistered after tombstone Delete")
	}
}

// lateCRDCache reports a missing CRD for the first calls.
type lateCRDCache struct {
	*fakeCache
	missing int
}

func (c *lateCRDCache) GetInformer(ctx context.Context, obj client.Object, opts ...cache.InformerGetOption) (cache.Informer, error) {
	if c.missing > 0 {
		c.missing--
		return nil, fmt.Errorf("get informer: %w", &meta.NoKindMatchError{GroupKind: schema.GroupKind{Kind: "Widget"}})
	}
	return c.fakeCache.GetInformer(ctx, obj, opts...)
}

// An operator can start before its CRDs are installed. The watches of
// controller-runtime wait for the CRD, so auto-register must not fail first.
func TestAutoRegister_StartWaitsForMissingCRD(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fi := &fakeInformer{}
		w := NewExternalWatcher(&testFetcher{ready: true},
			WithAutoRegister(&lateCRDCache{&fakeCache{informer: fi}, 2}, &corev1.ConfigMap{},
				func(client.Object) ResourceConfig { return ResourceConfig{ResourceKey: "rk"} }))
		q := newTestRequestQueue()
		defer q.ShutDown()

		start := time.Now()
		if err := w.Start(t.Context(), q); err != nil {
			t.Fatalf("expected Start to wait for the CRD, got: %v", err)
		}
		if got := time.Since(start); got != 2*crdRetryInterval {
			t.Errorf("Start took %v, want %v", got, 2*crdRetryInterval)
		}
		fi.handler.OnAdd(newTestObj("a"), false)
		synctest.Wait()
		if !w.IsRegistered(types.NamespacedName{Namespace: "default", Name: "a"}) {
			t.Error("expected auto-register to work after the CRD is installed")
		}
	})
}

// The controller cancels the context when it gives up or shuts down.
func TestAutoRegister_StartStopsWaitingWhenCancelled(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := NewExternalWatcher(&testFetcher{},
			WithAutoRegister(&lateCRDCache{&fakeCache{informer: &fakeInformer{}}, 1000}, &corev1.ConfigMap{},
				func(client.Object) ResourceConfig { return ResourceConfig{} }))
		q := newTestRequestQueue()
		defer q.ShutDown()
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		if err := w.Start(ctx, q); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("Start returned %v, want the context error", err)
		}
	})
}

// If Start takes too long, controller-runtime prints the watcher in its error.
// That must name the watched type and not show the fields of the fetcher.
func TestExternalWatcher_StringHidesFetcher(t *testing.T) {
	gvk := schema.GroupVersionKind{Group: "example.com", Version: "v1", Kind: "Widget"}
	widget := &unstructured.Unstructured{}
	widget.SetGroupVersionKind(gvk)
	widgetMeta := &metav1.PartialObjectMetadata{}
	widgetMeta.SetGroupVersionKind(gvk)
	fetcher := &struct {
		testFetcher
		token string
	}{token: "s3cret"}

	tests := []struct {
		name string
		obj  client.Object // nil means no auto-register
		want string
	}{
		{"manual", nil, "external watcher"},
		{"typed", &corev1.ConfigMap{}, "external watcher: *v1.ConfigMap"},
		{"unstructured", widget, "external watcher: example.com/v1, Kind=Widget"},
		{"metadata only", widgetMeta, "external watcher: example.com/v1, Kind=Widget"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var opts []Option
			if tt.obj != nil {
				opts = append(opts, WithAutoRegister(&fakeCache{}, tt.obj, nil))
			}
			w := NewExternalWatcher(fetcher, opts...)
			for _, verb := range []string{"%s", "%v"} { // controller-runtime uses both
				if got := fmt.Sprintf(verb, w); got != tt.want {
					t.Errorf("%s printed %q, want %q", verb, got, tt.want)
				}
			}
		})
	}
}

func TestAutoRegister_GetInformerError(t *testing.T) {
	fc := &fakeCache{getErr: errors.New("informer unavailable")}

	w := &ExternalWatcher{
		fetcher:             &testFetcher{},
		comparator:          NewDeepEqualComparator(),
		defaultPollInterval: 50 * time.Millisecond,
		logger:              logr.Discard(),
		watchers:            make(map[types.NamespacedName]*resourceWatcher),
		autoRegister: &autoRegisterConfig{
			cache:     fc,
			obj:       &corev1.ConfigMap{},
			extractor: func(obj client.Object) ResourceConfig { return ResourceConfig{} },
		},
	}

	err := setupAutoRegister(context.Background(), w)
	if err == nil {
		t.Fatal("expected error when GetInformer fails")
	}
}

func TestAutoRegister_NotReadySkipsRegistration(t *testing.T) {
	w, fi, q, fetcher := setupTestWatcher(t, func(obj client.Object) ResourceConfig {
		return ResourceConfig{ResourceKey: "resource-" + obj.GetName()}
	})

	// Mark not ready via fetcher.
	fetcher.mu.Lock()
	fetcher.ready = false
	fetcher.mu.Unlock()

	cancel := startTestWatcher(t, w, q)
	defer cancel()

	obj := newTestObj("not-ready")
	fi.handler.OnAdd(obj, false)

	key := types.NamespacedName{Namespace: "default", Name: "not-ready"}
	waitForFailedCheck(t, fetcher)
	if w.IsRegistered(key) {
		t.Fatal("expected not-ready resource to be skipped on Add")
	}
}

func TestAutoRegister_BecomesReadyOnUpdate(t *testing.T) {
	w, fi, q, fetcher := setupTestWatcher(t, func(obj client.Object) ResourceConfig {
		return ResourceConfig{ResourceKey: "resource-" + obj.GetName()}
	})

	// Start not ready.
	fetcher.mu.Lock()
	fetcher.ready = false
	fetcher.mu.Unlock()

	cancel := startTestWatcher(t, w, q)
	defer cancel()

	obj := newTestObj("deferred")
	key := types.NamespacedName{Namespace: "default", Name: "deferred"}

	// Add while not ready — should be skipped.
	fi.handler.OnAdd(obj, false)
	waitForFailedCheck(t, fetcher)
	if w.IsRegistered(key) {
		t.Fatal("expected resource to be skipped on Add when not ready")
	}

	// Now mark ready via fetcher and send Update.
	fetcher.mu.Lock()
	fetcher.ready = true
	fetcher.mu.Unlock()
	fi.handler.OnUpdate(obj, obj)
	waitForRetryDone(t, w, key)

	if !w.IsRegistered(key) {
		t.Fatal("expected resource to be registered after Update when ready")
	}

	// Should enqueue a reconcile request.
	req := waitForQueueRequest(t, q)
	if req.NamespacedName != key {
		t.Errorf("expected request for %v, got %v", key, req.NamespacedName)
	}
}

func TestAutoRegister_UnregistersWhenNoLongerReady(t *testing.T) {
	w, fi, q, fetcher := setupTestWatcher(t, func(obj client.Object) ResourceConfig {
		return ResourceConfig{ResourceKey: "resource-" + obj.GetName()}
	})

	cancel := startTestWatcher(t, w, q)
	defer cancel()

	obj := newTestObj("transient")
	key := types.NamespacedName{Namespace: "default", Name: "transient"}

	// Add while ready — should register.
	fi.handler.OnAdd(obj, false)
	waitForRetryDone(t, w, key)
	if !w.IsRegistered(key) {
		t.Fatal("expected resource to be registered on Add when ready")
	}

	// Mark not ready via fetcher and send Update — should unregister.
	fetcher.mu.Lock()
	fetcher.ready = false
	fetcher.mu.Unlock()
	fi.handler.OnUpdate(obj, obj)
	waitFor(t, "the resource to be unregistered", func() bool { return !w.IsRegistered(key) })
}

func TestAutoRegister_FilterBlocksAddEvent(t *testing.T) {
	w, fi := setupTestWatcherWithFilter(t,
		func(obj client.Object) ResourceConfig {
			return ResourceConfig{ResourceKey: "resource-" + obj.GetName()}
		},
		EventFilter{
			Add: func(obj client.Object) bool {
				return obj.GetName() != "blocked"
			},
		},
	)

	q := workqueue.NewTypedRateLimitingQueue(
		workqueue.DefaultTypedControllerRateLimiter[reconcile.Request](),
	)
	cancel := startTestWatcher(t, w, q)
	defer cancel()

	// "blocked" should be filtered out.
	fi.handler.OnAdd(newTestObj("blocked"), false)
	blocked := types.NamespacedName{Namespace: "default", Name: "blocked"}
	if w.IsRegistered(blocked) || isRetryPending(w, blocked) {
		t.Fatal("expected filtered Add to be skipped")
	}

	// "allowed" should pass through.
	fi.handler.OnAdd(newTestObj("allowed"), false)
	allowed := types.NamespacedName{Namespace: "default", Name: "allowed"}
	waitForRetryDone(t, w, allowed)
	if !w.IsRegistered(allowed) {
		t.Fatal("expected non-filtered Add to register")
	}
}

func TestAutoRegister_FilterBlocksUpdateEvent(t *testing.T) {
	w, fi := setupTestWatcherWithFilter(t,
		func(obj client.Object) ResourceConfig {
			return ResourceConfig{ResourceKey: "resource-" + obj.GetName()}
		},
		EventFilter{
			Update: func(oldObj, newObj client.Object) bool {
				// Only allow updates where generation changed.
				return oldObj.GetGeneration() != newObj.GetGeneration()
			},
		},
	)

	q := workqueue.NewTypedRateLimitingQueue(
		workqueue.DefaultTypedControllerRateLimiter[reconcile.Request](),
	)
	cancel := startTestWatcher(t, w, q)
	defer cancel()

	// Add the resource first (no Update filter on Add).
	obj := newTestObj("gen-test")
	fi.handler.OnAdd(obj, false)

	key := types.NamespacedName{Namespace: "default", Name: "gen-test"}
	waitForRetryDone(t, w, key)
	if !w.IsRegistered(key) {
		t.Fatal("expected resource to be registered after Add")
	}

	// Update with same generation — should be filtered.
	callCount := 0
	w.autoRegister.extractor = func(obj client.Object) ResourceConfig {
		callCount++
		return ResourceConfig{ResourceKey: "resource-" + obj.GetName()}
	}

	sameGen := newTestObj("gen-test")
	fi.handler.OnUpdate(obj, sameGen)
	waitForRetryDone(t, w, key)
	if callCount != 0 {
		t.Errorf("expected extractor not called for same-generation update, got %d calls", callCount)
	}

	// Update with new generation — should pass.
	newGen := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "gen-test",
			Namespace:  "default",
			Generation: 2,
		},
	}
	fi.handler.OnUpdate(obj, newGen)
	waitForRetryDone(t, w, key)
	if callCount != 1 {
		t.Errorf("expected extractor called once for generation-changed update, got %d", callCount)
	}
}

func TestAutoRegister_FilterBlocksDeleteEvent(t *testing.T) {
	w, fi := setupTestWatcherWithFilter(t,
		func(obj client.Object) ResourceConfig {
			return ResourceConfig{ResourceKey: "resource-" + obj.GetName()}
		},
		EventFilter{
			Delete: func(obj client.Object) bool {
				return obj.GetName() != "keep-me"
			},
		},
	)

	q := workqueue.NewTypedRateLimitingQueue(
		workqueue.DefaultTypedControllerRateLimiter[reconcile.Request](),
	)
	cancel := startTestWatcher(t, w, q)
	defer cancel()

	// Register two resources.
	fi.handler.OnAdd(newTestObj("keep-me"), false)
	fi.handler.OnAdd(newTestObj("remove-me"), false)

	keepKey := types.NamespacedName{Namespace: "default", Name: "keep-me"}
	removeKey := types.NamespacedName{Namespace: "default", Name: "remove-me"}
	waitForRetryDone(t, w, keepKey)
	waitForRetryDone(t, w, removeKey)

	// Delete both — only "remove-me" should actually unregister.
	fi.handler.OnDelete(newTestObj("keep-me"))
	fi.handler.OnDelete(newTestObj("remove-me"))

	if !w.IsRegistered(keepKey) {
		t.Fatal("expected 'keep-me' to remain registered (delete was filtered)")
	}
	if w.IsRegistered(removeKey) {
		t.Fatal("expected 'remove-me' to be unregistered")
	}
}

func TestAutoRegister_NilFilterAllowsAll(t *testing.T) {
	// setupTestWatcher (without filter) should still work — all events pass.
	w, fi, q, _ := setupTestWatcher(t, func(obj client.Object) ResourceConfig {
		return ResourceConfig{ResourceKey: "resource-" + obj.GetName()}
	})

	cancel := startTestWatcher(t, w, q)
	defer cancel()

	fi.handler.OnAdd(newTestObj("no-filter"), false)
	key := types.NamespacedName{Namespace: "default", Name: "no-filter"}
	waitForRetryDone(t, w, key)
	if !w.IsRegistered(key) {
		t.Fatal("expected resource registered when no filter is set")
	}
}

// Readiness retries

func TestAutoRegister_RetryRegistersWhenReady(t *testing.T) {
	w, fi, q, fetcher := setupTestWatcher(t, func(obj client.Object) ResourceConfig {
		return ResourceConfig{ResourceKey: "resource-" + obj.GetName()}
	})

	fetcher.mu.Lock()
	fetcher.ready = false
	fetcher.mu.Unlock()

	cancel := startTestWatcher(t, w, q)
	defer cancel()

	obj := newTestObj("slow-provision")
	key := types.NamespacedName{Namespace: "default", Name: "slow-provision"}

	// Add while not ready — should start retry.
	fi.handler.OnAdd(obj, false)
	if w.IsRegistered(key) {
		t.Fatal("expected resource not registered immediately when not ready")
	}
	if !isRetryPending(w, key) {
		t.Fatal("expected retry to be pending after Add when not ready")
	}

	// Mark ready — retry goroutine should register it.
	fetcher.mu.Lock()
	fetcher.ready = true
	fetcher.mu.Unlock()

	req := waitForQueueRequest(t, q)
	if req.NamespacedName != key {
		t.Errorf("expected request for %v, got %v", key, req.NamespacedName)
	}

	if !w.IsRegistered(key) {
		t.Fatal("expected resource to be registered after retry succeeded")
	}
}

func TestAutoRegister_RetryNoDuplicateForSameKey(t *testing.T) {
	w, fi, q, fetcher := setupTestWatcher(t, func(obj client.Object) ResourceConfig {
		return ResourceConfig{ResourceKey: "resource-" + obj.GetName()}
	})

	fetcher.mu.Lock()
	fetcher.ready = false
	fetcher.mu.Unlock()

	cancel := startTestWatcher(t, w, q)
	defer cancel()

	obj := newTestObj("dup-retry")
	key := types.NamespacedName{Namespace: "default", Name: "dup-retry"}

	// Fire two Add events for the same key.
	fi.handler.OnAdd(obj, false)
	fi.handler.OnAdd(obj, false)

	if !isRetryPending(w, key) {
		t.Fatal("expected retry to be pending")
	}

	// Verify there's exactly one entry in the retries map.
	w.autoRegister.mu.Lock()
	count := len(w.autoRegister.retries)
	w.autoRegister.mu.Unlock()
	if count != 1 {
		t.Errorf("expected 1 retry entry, got %d", count)
	}
}

// readinessFetcher calls check with the name of the resource.
type readinessFetcher struct {
	testFetcher
	check func(ctx context.Context, name string) bool
}

func (f *readinessFetcher) IsResourceReadyToWatch(ctx context.Context, key types.NamespacedName) bool {
	return f.check(ctx, key.Name)
}

// startReadinessTest starts a watcher with the given readiness check. It must
// run in a synctest bubble.
func startReadinessTest(t *testing.T, check func(ctx context.Context, name string) bool) (*ExternalWatcher, *fakeInformer) {
	t.Helper()
	fi := &fakeInformer{}
	w := NewExternalWatcher(&readinessFetcher{check: check}, WithLogger(logr.Discard()),
		WithDefaultPollInterval(24*time.Hour),
		WithAutoRegister(&fakeCache{informer: fi}, &corev1.ConfigMap{},
			func(obj client.Object) ResourceConfig {
				return ResourceConfig{ResourceKey: obj.(*corev1.ConfigMap).Data["id"]}
			}))
	q := newTestRequestQueue()
	t.Cleanup(q.ShutDown)
	if err := w.Start(t.Context(), q); err != nil {
		t.Fatal(err)
	}
	return w, fi
}

// The informer calls the handlers one by one, so a readiness check that hangs
// must not block the handler. If a check also ignores its context, it must not
// block the checks of other resources either.
func TestAutoRegister_HungReadinessChecksDoNotBlockOthers(t *testing.T) {
	tests := []struct {
		name string
		hang func(ctx context.Context, testEnd <-chan struct{})
	}{
		{"stops at the deadline", func(ctx context.Context, _ <-chan struct{}) { <-ctx.Done() }},
		{"ignores the context", func(_ context.Context, testEnd <-chan struct{}) { <-testEnd }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				testEnd := make(chan struct{})
				defer close(testEnd)
				w, fi := startReadinessTest(t, func(ctx context.Context, name string) bool {
					if name != "healthy" {
						tt.hang(ctx, testEnd)
						return false
					}
					return true
				})

				begin := time.Now()
				for i := range maxReadinessChecks { // they take all places
					fi.handler.OnAdd(newTestObj(fmt.Sprint("hung", i)), true)
				}
				synctest.Wait()
				fi.handler.OnAdd(newTestObj("healthy"), true)
				if got := time.Since(begin); got != 0 {
					t.Errorf("the handlers were blocked for %v", got)
				}

				time.Sleep(DefaultPollTimeout + time.Second)
				if !w.IsRegistered(types.NamespacedName{Namespace: "default", Name: "healthy"}) {
					t.Error("expected the healthy resource to be registered after the poll timeout")
				}
			})
		})
	}
}

// All resources need a check after a restart. One by one is too slow, and all
// at once is too much for the external API.
func TestAutoRegister_ReadinessChecksRunInParallelUpToALimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const resources, checkTime = 100, time.Second
		var running, peak atomic.Int64
		w, fi := startReadinessTest(t, func(context.Context, string) bool {
			peak.Store(max(peak.Load(), running.Add(1)))
			time.Sleep(checkTime)
			running.Add(-1)
			return true
		})
		for i := range resources {
			fi.handler.OnAdd(newTestObj(fmt.Sprint(i)), true)
		}

		time.Sleep(resources/maxReadinessChecks*checkTime + time.Millisecond)
		w.mu.RLock()
		defer w.mu.RUnlock()
		if got := len(w.watchers); got != resources {
			t.Errorf("%d resources are registered, want %d", got, resources)
		}
		if got := peak.Load(); got != maxReadinessChecks {
			t.Errorf("up to %d checks ran at the same time, want %d", got, maxReadinessChecks)
		}
	})
}

// Events can come faster than a readiness check ends. The checks must still
// end, and the last event must decide.
func TestAutoRegister_EventsDuringReadinessCheck(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		key := types.NamespacedName{Namespace: "default", Name: "busy"}
		var ready atomic.Bool
		ready.Store(true)
		w, fi := startReadinessTest(t, func(context.Context, string) bool {
			result := ready.Load() // an older answer, once the check ends
			time.Sleep(10 * time.Second)
			return result
		})
		obj := newTestObj("busy")
		fi.handler.OnAdd(obj, false)
		for range 15 {
			time.Sleep(time.Second)
			fi.handler.OnUpdate(obj, obj)
		}
		if !w.IsRegistered(key) {
			t.Error("expected the resource to be registered while events still come")
		}

		ready.Store(false)
		fi.handler.OnUpdate(obj, obj) // during the second check, which still says ready
		time.Sleep(20 * time.Second)
		if w.IsRegistered(key) {
			t.Error("expected the last event to unregister the resource")
		}
	})
}

// The ID can change while a check runs, and then the answer is about the old
// one. The watcher must not watch the new ID, which can be empty, before a new
// check.
func TestAutoRegister_IDChangesDuringReadinessCheck(t *testing.T) {
	key := types.NamespacedName{Namespace: "default", Name: "vm"}
	withID := func(id string) client.Object {
		obj := newTestObj("vm").(*corev1.ConfigMap)
		obj.Data = map[string]string{"id": id}
		return obj
	}
	watchedID := func(w *ExternalWatcher) any {
		w.mu.RLock()
		defer w.mu.RUnlock()
		rw, ok := w.watchers[key]
		if !ok {
			return "not watched"
		}
		id, _ := rw.currentResourceKey()
		return id
	}

	t.Run("cleared", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var fi *fakeInformer
			w, fi := startReadinessTest(t, func(context.Context, string) bool {
				ready := fi.storedID(key) != ""
				time.Sleep(10 * time.Second)
				return ready
			})
			fi.handler.OnAdd(withID("old"), false)
			time.Sleep(time.Second)
			fi.handler.OnUpdate(withID("old"), withID(""))
			for range 25 { // the second check ends after 20s
				time.Sleep(time.Second)
				if got := watchedID(w); got != "not watched" {
					t.Fatalf("watches the ID %q before a check of it", got)
				}
			}
		})
	})

	// An EventFilter often drops status updates, so no event says that the ID
	// is there.
	t.Run("set without an event", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var fi *fakeInformer
			w, fi := startReadinessTest(t, func(context.Context, string) bool {
				time.Sleep(10 * time.Second)
				return fi.storedID(key) != ""
			})
			fi.handler.OnAdd(withID(""), false)
			time.Sleep(time.Second)
			fi.setStored(withID("new"), false)
			time.Sleep(20 * time.Second)
			if got := watchedID(w); got != "new" {
				t.Errorf("watches the ID %q, want %q", got, "new")
			}
		})
	})
}

// Checks of resources that are not ready can all run until the poll timeout,
// for example when an endpoint is down. They repeat, so they must not make new
// resources wait.
func TestAutoRegister_RetriesDoNotDelayEvents(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, fi := startReadinessTest(t, func(ctx context.Context, name string) bool {
			if name != "healthy" {
				<-ctx.Done()
				return false
			}
			return true
		})
		w.autoRegister.retryConfig.MaxInterval = time.Second
		for i := range 5 * maxReadinessChecks {
			fi.handler.OnAdd(newTestObj(fmt.Sprint("down", i)), true)
		}
		time.Sleep(time.Hour) // all of them only retry now

		fi.handler.OnAdd(newTestObj("healthy"), false)
		synctest.Wait()
		if !w.IsRegistered(types.NamespacedName{Namespace: "default", Name: "healthy"}) {
			t.Error("expected the new resource to be registered at once")
		}
	})
}

// A check that waits for its turn must not run for a deleted resource.
func TestAutoRegister_DeleteWhileReadinessCheckWaits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		key := types.NamespacedName{Namespace: "default", Name: "deleted"}
		w, fi := startReadinessTest(t, func(_ context.Context, name string) bool {
			if name == "deleted" {
				t.Error("checked a deleted resource")
			}
			time.Sleep(10 * time.Second)
			return true
		})
		for i := range maxReadinessChecks {
			fi.handler.OnAdd(newTestObj(fmt.Sprint("slow", i)), true)
		}
		synctest.Wait()
		fi.handler.OnAdd(newTestObj("deleted"), true)
		synctest.Wait()
		fi.handler.OnDelete(newTestObj("deleted"))

		// The wait must also end at once, and not free the place of another check.
		cancelled, cancel := context.WithCancel(t.Context())
		cancel()
		begin := time.Now()
		w.acquireReadinessCheck(cancelled)()
		if got := time.Since(begin); got != 0 {
			t.Errorf("the wait ended %v after the cancel", got)
		}
		if got := len(w.autoRegister.checks); got != maxReadinessChecks {
			t.Errorf("%d checks run, want %d", got, maxReadinessChecks)
		}
		time.Sleep(time.Minute)
		if isRetryPending(w, key) {
			t.Error("expected no check to be pending for the deleted resource")
		}
	})
}

// The last retry must not give up if an event came while it ran.
func TestAutoRegister_EventDuringLastRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var ready atomic.Bool
		w, fi := startReadinessTest(t, func(context.Context, string) bool {
			result := ready.Load()
			time.Sleep(time.Second)
			return result
		})
		noJitter := 0.0
		w.autoRegister.retryConfig = ReadinessRetryConfig{
			InitialInterval: 10 * time.Second, MaxInterval: 10 * time.Second, MaxRetries: 1, Jitter: &noJitter,
		}
		obj := newTestObj("late")
		fi.handler.OnAdd(obj, false)         // check from 0s to 1s
		time.Sleep(11500 * time.Millisecond) // the only retry runs from 11s to 12s
		ready.Store(true)
		fi.handler.OnUpdate(obj, obj)
		time.Sleep(time.Minute)
		if !w.IsRegistered(types.NamespacedName{Namespace: "default", Name: "late"}) {
			t.Error("expected the event to start one more check")
		}
	})
}

// A poll that finds the resource not ready has just checked it. The next check
// must wait for the backoff.
func TestAutoRegister_UnregisterByPollWaitsBeforeNextCheck(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		key := types.NamespacedName{Namespace: "default", Name: "vm"}
		var checks atomic.Int64
		w, fi := startReadinessTest(t, func(context.Context, string) bool {
			checks.Add(1)
			return true
		})
		fi.handler.OnAdd(newTestObj("vm"), false)
		synctest.Wait()
		w.mu.RLock()
		rw := w.watchers[key]
		w.mu.RUnlock()

		w.unregisterUntilReady(rw)
		time.Sleep(w.autoRegister.retryConfig.InitialInterval - time.Second)
		if got := checks.Load(); got != 1 {
			t.Errorf("%d checks before the backoff interval ended, want 1", got)
		}
		time.Sleep(time.Minute)
		if !w.IsRegistered(key) {
			t.Error("expected the resource to be registered after the backoff")
		}
	})
}

// Delete and Unregister must also win against a check that already runs.
func TestAutoRegister_StopDuringReadinessCheck(t *testing.T) {
	key := types.NamespacedName{Namespace: "default", Name: "stopped"}
	stops := map[string]func(*ExternalWatcher, *fakeInformer){
		"delete":     func(_ *ExternalWatcher, fi *fakeInformer) { fi.handler.OnDelete(newTestObj("stopped")) },
		"unregister": func(w *ExternalWatcher, _ *fakeInformer) { w.Unregister(key) },
	}
	for name, stop := range stops {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w, fi := startReadinessTest(t, func(context.Context, string) bool {
					time.Sleep(10 * time.Second)
					return true
				})
				obj := newTestObj("stopped")
				fi.handler.OnAdd(obj, false)
				time.Sleep(time.Second)
				fi.handler.OnUpdate(obj, obj) // asks for one more check
				stop(w, fi)
				time.Sleep(time.Hour)
				if w.IsRegistered(key) || isRetryPending(w, key) {
					t.Error("expected the resource to stay unregistered until its next event")
				}
			})
		})
	}
}

// A cancelled check can still end much later. Its answer is about a deleted
// resource and must not stop the watcher of a new one with the same name.
func TestAutoRegister_CancelledCheckDoesNotUnregister(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var checks atomic.Int64
		w, fi := startReadinessTest(t, func(context.Context, string) bool {
			if checks.Add(1) == 1 {
				time.Sleep(10 * time.Second) // ignores its context
				return false
			}
			return true
		})
		obj := newTestObj("recreated")
		fi.handler.OnAdd(obj, false)
		time.Sleep(time.Second)
		fi.handler.OnDelete(obj)
		fi.handler.OnAdd(obj, false)
		time.Sleep(20 * time.Second)
		if !w.IsRegistered(types.NamespacedName{Namespace: "default", Name: "recreated"}) {
			t.Error("expected the new resource to stay registered")
		}
	})
}

func TestAutoRegister_RetryBackoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fi := &fakeInformer{}
		begin := time.Now()
		var checks []time.Duration
		noJitter := 0.0
		w := NewExternalWatcher(&readinessFetcher{check: func(context.Context, string) bool {
			checks = append(checks, time.Since(begin))
			return false
		}}, WithLogger(logr.Discard()), WithAutoRegister(&fakeCache{informer: fi}, &corev1.ConfigMap{}, nil,
			AutoRegisterWithReadinessRetry(ReadinessRetryConfig{
				InitialInterval: 10 * time.Second, MaxInterval: 40 * time.Second, MaxRetries: 4, Jitter: &noJitter,
			})))
		q := newTestRequestQueue()
		defer q.ShutDown()
		if err := w.Start(t.Context(), q); err != nil {
			t.Fatal(err)
		}
		obj := newTestObj("slow")
		fi.handler.OnAdd(obj, false)
		time.Sleep(35 * time.Second)
		fi.handler.OnUpdate(obj, obj) // starts the backoff and the retries again
		time.Sleep(time.Hour)
		synctest.Wait()

		want := []time.Duration{0, 10, 30, 35, 45, 65, 105, 145}
		for i := range want {
			want[i] *= time.Second
		}
		if !slices.Equal(checks, want) {
			t.Errorf("checks at %v, want %v", checks, want)
		}
	})
}

func TestAutoRegister_RetryCancelledOnDelete(t *testing.T) {
	w, fi, q, fetcher := setupTestWatcher(t, func(obj client.Object) ResourceConfig {
		return ResourceConfig{ResourceKey: "resource-" + obj.GetName()}
	})

	fetcher.mu.Lock()
	fetcher.ready = false
	fetcher.mu.Unlock()

	cancel := startTestWatcher(t, w, q)
	defer cancel()

	obj := newTestObj("delete-during-retry")
	key := types.NamespacedName{Namespace: "default", Name: "delete-during-retry"}

	fi.handler.OnAdd(obj, false)
	if !isRetryPending(w, key) {
		t.Fatal("expected retry to be pending after Add")
	}

	// Delete should cancel the retry.
	fi.handler.OnDelete(obj)

	waitForRetryDone(t, w, key)
	if w.IsRegistered(key) {
		t.Fatal("expected resource not to be registered after Delete")
	}
}

func TestAutoRegister_RetryCancelledWhenUpdateMakesReady(t *testing.T) {
	w, fi, q, fetcher := setupTestWatcher(t, func(obj client.Object) ResourceConfig {
		return ResourceConfig{ResourceKey: "resource-" + obj.GetName()}
	})

	fetcher.mu.Lock()
	fetcher.ready = false
	fetcher.mu.Unlock()

	cancel := startTestWatcher(t, w, q)
	defer cancel()

	obj := newTestObj("update-ready")
	key := types.NamespacedName{Namespace: "default", Name: "update-ready"}

	// Add while not ready — starts retry.
	fi.handler.OnAdd(obj, false)
	if !isRetryPending(w, key) {
		t.Fatal("expected retry pending after Add")
	}

	// Mark ready and send Update — the retry must check again and register.
	fetcher.mu.Lock()
	fetcher.ready = true
	fetcher.mu.Unlock()
	fi.handler.OnUpdate(obj, obj)
	waitForRetryDone(t, w, key)

	if !w.IsRegistered(key) {
		t.Fatal("expected resource to be registered after Update when ready")
	}
}

func TestAutoRegister_RetryCancelledOnShutdown(t *testing.T) {
	// Build the watcher manually with a cancellable context passed to
	// setupAutoRegister, so that cancelling it simulates manager shutdown.
	fi := &fakeInformer{}
	fc := &fakeCache{informer: fi}

	fetcher := &testFetcher{ready: false}
	fetcher.setDesiredState("desired")
	fetcher.setResourceState("different")

	ctx, cancel := context.WithCancel(context.Background())

	w := &ExternalWatcher{
		fetcher:             fetcher,
		comparator:          NewDeepEqualComparator(),
		defaultPollInterval: 50 * time.Millisecond,
		logger:              logr.Discard(),
		watchers:            make(map[types.NamespacedName]*resourceWatcher),
		autoRegister: &autoRegisterConfig{
			cache: fc,
			obj:   &corev1.ConfigMap{},
			extractor: func(obj client.Object) ResourceConfig {
				return ResourceConfig{ResourceKey: "resource-" + obj.GetName()}
			},
			retryConfig: ReadinessRetryConfig{
				InitialInterval: 5 * time.Millisecond,
				MaxInterval:     20 * time.Millisecond,
				MaxRetries:      0,
			},
			checks:  make(chan struct{}, maxReadinessChecks),
			retries: make(map[types.NamespacedName]*readinessRetry),
		},
	}

	if err := setupAutoRegister(ctx, w); err != nil {
		t.Fatalf("setupAutoRegister failed: %v", err)
	}

	q := workqueue.NewTypedRateLimitingQueue(
		workqueue.DefaultTypedControllerRateLimiter[reconcile.Request](),
	)
	w.mu.Lock()
	w.ctx = ctx
	w.queue = q
	w.started = true
	w.mu.Unlock()

	obj := newTestObj("shutdown-retry")
	key := types.NamespacedName{Namespace: "default", Name: "shutdown-retry"}

	fi.handler.OnAdd(obj, false)
	if !isRetryPending(w, key) {
		t.Fatal("expected retry pending after Add")
	}

	// Cancel the context (simulates shutdown).
	cancel()

	waitForRetryDone(t, w, key)
}

func TestAutoRegister_RetryMaxRetriesGivesUp(t *testing.T) {
	w, fi, q, fetcher := setupTestWatcher(t, func(obj client.Object) ResourceConfig {
		return ResourceConfig{ResourceKey: "resource-" + obj.GetName()}
	})

	fetcher.mu.Lock()
	fetcher.ready = false
	fetcher.mu.Unlock()

	// Set maxRetries to 3.
	w.autoRegister.retryConfig.MaxRetries = 3

	cancel := startTestWatcher(t, w, q)
	defer cancel()

	obj := newTestObj("max-retry")
	key := types.NamespacedName{Namespace: "default", Name: "max-retry"}

	fi.handler.OnAdd(obj, false)
	if !isRetryPending(w, key) {
		t.Fatal("expected retry pending after Add")
	}

	waitForRetryDone(t, w, key)
	if w.IsRegistered(key) {
		t.Fatal("expected resource not to be registered after max retries exhausted")
	}
}

func TestAutoRegister_RetryOnUpdateNotRegistered(t *testing.T) {
	w, fi, q, fetcher := setupTestWatcher(t, func(obj client.Object) ResourceConfig {
		return ResourceConfig{ResourceKey: "resource-" + obj.GetName()}
	})

	fetcher.mu.Lock()
	fetcher.ready = false
	fetcher.mu.Unlock()

	cancel := startTestWatcher(t, w, q)
	defer cancel()

	obj := newTestObj("update-not-registered")
	key := types.NamespacedName{Namespace: "default", Name: "update-not-registered"}

	// Send an Update event for a resource that was never registered.
	fi.handler.OnUpdate(obj, obj)
	waitForFailedCheck(t, fetcher)

	if w.IsRegistered(key) {
		t.Fatal("expected resource not registered when not ready")
	}
	if !isRetryPending(w, key) {
		t.Fatal("expected retry to start on Update when not ready and not registered")
	}
}

// Auto-register vs manual register guardrails

func TestAutoRegister_ManualRegisterNoOpWhenAutoRegisterEnabled(t *testing.T) {
	w, _, q, _ := setupTestWatcher(t, func(obj client.Object) ResourceConfig {
		return ResourceConfig{ResourceKey: "resource-" + obj.GetName()}
	})

	cancel := startTestWatcher(t, w, q)
	defer cancel()

	key := types.NamespacedName{Namespace: "default", Name: "manual-register"}

	// Manual Register should be a no-op when auto-register is enabled.
	w.Register(key, ResourceConfig{ResourceKey: "manual"})

	if w.IsRegistered(key) {
		t.Fatal("expected manual Register to be a no-op when auto-register is enabled")
	}
}

func TestAutoRegister_ManualUnregisterAllowedWhenAutoRegisterEnabled(t *testing.T) {
	w, fi, q, _ := setupTestWatcher(t, func(obj client.Object) ResourceConfig {
		return ResourceConfig{ResourceKey: "resource-" + obj.GetName()}
	})

	cancel := startTestWatcher(t, w, q)
	defer cancel()

	// Auto-register a resource via informer Add event.
	obj := newTestObj("auto-registered")
	fi.handler.OnAdd(obj, false)

	key := types.NamespacedName{Namespace: "default", Name: "auto-registered"}
	waitForRetryDone(t, w, key)
	if !w.IsRegistered(key) {
		t.Fatal("expected resource to be registered via auto-register")
	}

	// Manual Unregister should work even with auto-register enabled.
	w.Unregister(key)

	if w.IsRegistered(key) {
		t.Fatal("expected manual Unregister to stop watching the resource")
	}

	// Auto-register should re-register on the next informer Update event.
	fi.handler.OnUpdate(obj, obj)
	waitForRetryDone(t, w, key)

	if !w.IsRegistered(key) {
		t.Fatal("expected auto-register to re-register the resource on update event")
	}
}

// Unregister must also stop a readiness retry, which would register the
// resource again without any new informer event.
func TestAutoRegister_ManualUnregisterCancelsPendingRetry(t *testing.T) {
	w, fi, q, fetcher := setupTestWatcher(t, func(client.Object) ResourceConfig {
		return ResourceConfig{ResourceKey: "rk"}
	})
	defer q.ShutDown()
	var ready atomic.Bool
	fetcher.mu.Lock()
	fetcher.readyFn = ready.Load
	fetcher.mu.Unlock()
	cancel := startTestWatcher(t, w, q)
	defer cancel()
	key := types.NamespacedName{Namespace: "default", Name: "paused"}
	fi.handler.OnAdd(newTestObj("paused"), false)

	w.Unregister(key)
	ready.Store(true)

	time.Sleep(60 * time.Millisecond)
	if w.IsRegistered(key) {
		t.Error("expected the resource to stay unregistered until its next event")
	}
}

// Unregistering on a not-ready Update is not enough: readiness can come
// back with no new event, so a retry has to keep watching for it.
func TestAutoRegister_RetryScheduledWhenUpdateMakesUnready(t *testing.T) {
	w, fi, q, fetcher := setupTestWatcher(t, func(obj client.Object) ResourceConfig {
		return ResourceConfig{ResourceKey: "resource-" + obj.GetName()}
	})

	cancel := startTestWatcher(t, w, q)
	defer cancel()

	obj := newTestObj("blipping")
	key := types.NamespacedName{Namespace: "default", Name: "blipping"}

	fi.handler.OnAdd(obj, false)
	waitForRetryDone(t, w, key)
	if !w.IsRegistered(key) {
		t.Fatal("expected resource to be registered on Add when ready")
	}

	// External dependency blips: not ready on the next Update.
	fetcher.mu.Lock()
	fetcher.ready = false
	fetcher.mu.Unlock()
	fi.handler.OnUpdate(obj, obj)

	waitFor(t, "the resource to be unregistered", func() bool { return !w.IsRegistered(key) })
	if !isRetryPending(w, key) {
		t.Fatal("expected a readiness retry to be scheduled after unregistering")
	}

	// Readiness recovers with no new event; the retry must re-register.
	fetcher.mu.Lock()
	fetcher.ready = true
	fetcher.mu.Unlock()

	waitForRetryDone(t, w, key)
	if !w.IsRegistered(key) {
		t.Fatal("expected the readiness retry to re-register the resource")
	}
}

// A Delete that lands between the retry's readiness check and its register
// must win: the resource must not come back as a zombie watcher.
func TestAutoRegister_RetryDoesNotRegisterDeletedResource(t *testing.T) {
	w, fi, q, fetcher := setupTestWatcher(t, func(obj client.Object) ResourceConfig {
		return ResourceConfig{ResourceKey: "resource-" + obj.GetName()}
	})

	cancel := startTestWatcher(t, w, q)
	defer cancel()

	obj := newTestObj("deleted-mid-retry")
	key := types.NamespacedName{Namespace: "default", Name: "deleted-mid-retry"}

	// First check (Add handler) says not ready; the retry's check reports
	// ready but the object is deleted before it can register.
	var calls int
	fetcher.mu.Lock()
	fetcher.readyFn = func() bool {
		calls++
		if calls == 1 {
			return false
		}
		fi.handler.OnDelete(obj)
		return true
	}
	fetcher.mu.Unlock()

	fi.handler.OnAdd(obj, false)
	waitForRetryDone(t, w, key)

	if w.IsRegistered(key) {
		t.Fatal("expected deleted resource not to be registered by the retry")
	}
}

// A retry that exits after being replaced must not remove its successor.
func TestAutoRegister_FinishedRetryKeepsNewerRetry(t *testing.T) {
	w, fi, q, fetcher := setupTestWatcher(t, func(obj client.Object) ResourceConfig {
		return ResourceConfig{ResourceKey: "resource-" + obj.GetName()}
	})

	cancel := startTestWatcher(t, w, q)
	defer cancel()

	obj := newTestObj("replaced-retry")
	key := types.NamespacedName{Namespace: "default", Name: "replaced-retry"}

	// On the first retry check, replace the running retry with a new one
	// for the same key. The old one then sees its ctx cancelled and exits.
	var calls int
	fetcher.mu.Lock()
	fetcher.readyFn = func() bool {
		calls++
		if calls == 2 {
			w.cancelReadinessRetry(key)
			w.startReadinessRetry(context.Background(), key, false)
		}
		return false
	}
	fetcher.mu.Unlock()

	fi.handler.OnAdd(obj, false)

	// Give the replaced retry time to exit and run its cleanup.
	time.Sleep(50 * time.Millisecond)
	if !isRetryPending(w, key) {
		t.Fatal("expected the newer retry to still be tracked")
	}
	w.cancelReadinessRetry(key)
}

// The retry must register from the latest object, not the one it started with.
func TestAutoRegister_RetryUsesLatestObject(t *testing.T) {
	w, fi, q, fetcher := setupTestWatcher(t, func(obj client.Object) ResourceConfig {
		return ResourceConfig{ResourceKey: obj.(*corev1.ConfigMap).Data["id"]}
	})

	fetcher.mu.Lock()
	fetcher.ready = false
	fetcher.mu.Unlock()

	cancel := startTestWatcher(t, w, q)
	defer cancel()

	oldObj := newTestObj("changed-while-waiting").(*corev1.ConfigMap)
	oldObj.Data = map[string]string{"id": "old"}
	newObj := oldObj.DeepCopy()
	newObj.Data["id"] = "new"
	key := types.NamespacedName{Namespace: "default", Name: "changed-while-waiting"}

	fi.handler.OnAdd(oldObj, false)
	fi.handler.OnUpdate(oldObj, newObj) // still not ready; retry keeps running

	fetcher.mu.Lock()
	fetcher.ready = true
	fetcher.mu.Unlock()
	waitForRetryDone(t, w, key)

	w.mu.RLock()
	rw, ok := w.watchers[key]
	w.mu.RUnlock()
	if !ok {
		t.Fatal("expected resource to be registered after retry")
	}
	if got, _ := rw.currentResourceKey(); got != "new" {
		t.Errorf("expected ResourceKey from latest object %q, got %v", "new", got)
	}
}

// A filter can drop the update that carries a new external ID. The old ID
// then reports not-found, which must not look like a removal.
func TestAutoRegister_NotFoundOnStaleKeyFollowsLatestObject(t *testing.T) {
	w, fi := setupTestWatcherWithFilter(t, func(obj client.Object) ResourceConfig {
		return ResourceConfig{ResourceKey: obj.(*corev1.ConfigMap).Data["id"]}
	}, EventFilter{
		Update: func(_, _ client.Object) bool { return false },
	})

	var oldRemoved atomic.Bool
	fetcher := w.fetcher.(*testFetcher)
	fetcher.mu.Lock()
	fetcher.fetchFn = func(objKey any) (any, error) {
		if objKey == "old" && oldRemoved.Load() {
			return nil, ErrExternalResourceNotFound
		}
		return "desired", nil
	}
	fetcher.mu.Unlock()

	q := newTestRequestQueue()
	defer q.ShutDown()
	cancel := startTestWatcher(t, w, q)
	defer cancel()

	oldObj := newTestObj("repointed").(*corev1.ConfigMap)
	oldObj.Data = map[string]string{"id": "old"}
	newObj := oldObj.DeepCopy()
	newObj.Data["id"] = "new"
	key := types.NamespacedName{Namespace: "default", Name: "repointed"}

	fi.handler.OnAdd(oldObj, false)
	waitForRetryDone(t, w, key)
	fi.handler.OnUpdate(oldObj, newObj)
	oldRemoved.Store(true)

	w.mu.RLock()
	rw := w.watchers[key]
	w.mu.RUnlock()

	deadline := time.Now().Add(2 * time.Second)
	for {
		got, _ := rw.currentResourceKey()
		if got == "new" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("resource key = %v, want new", got)
		}
		time.Sleep(5 * time.Millisecond)
	}

	// Let a poll run against the new key, which exists.
	time.Sleep(100 * time.Millisecond)
	if q.Len() != 0 {
		t.Errorf("expected no reconcile for a stale key, queue len = %d", q.Len())
	}
	if _, ok := w.LastDrift(key); ok {
		t.Error("expected no drift to be recorded for a stale key")
	}
}

// A controller can clear the ID before it provisions the resource again. If a
// filter drops those status updates, only the poll can notice.
func TestAutoRegister_ClearedIDWaitsUntilReady(t *testing.T) {
	w, fi := setupTestWatcherWithFilter(t, func(obj client.Object) ResourceConfig {
		return ResourceConfig{ResourceKey: obj.(*corev1.ConfigMap).Data["id"]}
	}, EventFilter{
		Update: func(_, _ client.Object) bool { return false },
	})
	key := types.NamespacedName{Namespace: "default", Name: "reprovisioned"}
	fetcher := w.fetcher.(*testFetcher)
	var emptyIDPolls atomic.Int64
	fetcher.mu.Lock()
	fetcher.readyFn = func() bool {
		obj := &corev1.ConfigMap{}
		err := w.autoRegister.cache.Get(context.Background(), key, obj)
		return err == nil && obj.Data["id"] != ""
	}
	fetcher.fetchFn = func(objKey any) (any, error) {
		switch objKey {
		case "old":
			return nil, ErrExternalResourceNotFound
		case "":
			emptyIDPolls.Add(1)
			return nil, errors.New("validation error: ID is required")
		}
		return "desired", nil
	}
	fetcher.mu.Unlock()

	q := newTestRequestQueue()
	defer q.ShutDown()
	cancel := startTestWatcher(t, w, q)
	defer cancel()

	obj := newTestObj("reprovisioned").(*corev1.ConfigMap)
	obj.Data = map[string]string{"id": "old"}
	fi.handler.OnAdd(obj, false)
	waitForRetryDone(t, w, key)

	cleared := obj.DeepCopy()
	cleared.Data["id"] = ""
	fi.handler.OnUpdate(obj, cleared)
	waitFor(t, "the resource to be unregistered", func() bool { return !w.IsRegistered(key) })

	provisioned := obj.DeepCopy()
	provisioned.Data["id"] = "new"
	fi.handler.OnUpdate(cleared, provisioned)
	waitFor(t, "the resource to be registered with the new ID", func() bool {
		w.mu.RLock()
		defer w.mu.RUnlock()
		rw, ok := w.watchers[key]
		if !ok {
			return false
		}
		got, _ := rw.currentResourceKey()
		return got == "new"
	})
	if got := emptyIDPolls.Load(); got != 0 {
		t.Errorf("polled the empty ID %d times, want 0", got)
	}
}

// An update can make the resource not ready while a check that saw it as ready
// is about to register it. The resource must not stay registered.
func TestAutoRegister_NotReadyUpdateBeatsPendingRetry(t *testing.T) {
	inExtractor, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	w, fi, q, fetcher := setupTestWatcher(t, func(client.Object) ResourceConfig {
		once.Do(func() {
			close(inExtractor)
			<-release
		})
		return ResourceConfig{ResourceKey: "rk"}
	})
	defer q.ShutDown()
	var ready atomic.Bool
	fetcher.mu.Lock()
	fetcher.readyFn = ready.Load
	fetcher.mu.Unlock()
	cancel := startTestWatcher(t, w, q)
	defer cancel()

	obj := newTestObj("flapping")
	key := types.NamespacedName{Namespace: "default", Name: "flapping"}
	fi.handler.OnAdd(obj, false)
	ready.Store(true)
	<-inExtractor // the retry saw "ready" and is about to register
	ready.Store(false)
	fi.handler.OnUpdate(obj, obj)
	close(release)

	time.Sleep(50 * time.Millisecond)
	if w.IsRegistered(key) {
		t.Error("expected the resource to stay unregistered while it is not ready")
	}
	if !isRetryPending(w, key) {
		t.Error("expected a retry to be pending")
	}
}

// A poll can start a retry after the Delete event. That retry has nothing
// left to cancel it, so it must stop on its own.
func TestAutoRegister_RetryStopsWhenResourceIsDeleted(t *testing.T) {
	w, _, q, fetcher := setupTestWatcher(t, func(client.Object) ResourceConfig {
		return ResourceConfig{ResourceKey: "rk"}
	})
	defer q.ShutDown()
	fetcher.mu.Lock()
	fetcher.ready = false
	fetcher.mu.Unlock()
	key := types.NamespacedName{Namespace: "default", Name: "deleted"}

	w.startReadinessRetry(t.Context(), key, false) // the cache has no such object

	waitForRetryDone(t, w, key)
}

// The reconciler and the auto-register handler get the same CR update, and
// the reconciler can run first. It must not see drift about the previous ID.
func TestAutoRegister_LastDriftIgnoresPreviousID(t *testing.T) {
	w, fi, q, fetcher := setupTestWatcher(t, func(obj client.Object) ResourceConfig {
		return ResourceConfig{ResourceKey: obj.(*corev1.ConfigMap).Data["id"], PollInterval: time.Hour}
	})
	fetcher.mu.Lock()
	fetcher.resourceErr = ErrExternalResourceNotFound
	fetcher.mu.Unlock()
	defer q.ShutDown()
	cancel := startTestWatcher(t, w, q)
	defer cancel()

	obj := newTestObj("recreated").(*corev1.ConfigMap)
	obj.Data = map[string]string{"id": "old"}
	key := types.NamespacedName{Namespace: "default", Name: "recreated"}
	fi.handler.OnAdd(obj, false)
	waitForQueueRequest(t, q)
	if _, ok := w.LastDrift(key); !ok {
		t.Fatal("expected LastDrift to be set for the removed resource")
	}

	recreated := obj.DeepCopy()
	recreated.Data["id"] = "new"
	fi.setStored(recreated, false) // in the cache, but the handler has not run

	if _, ok := w.LastDrift(key); ok {
		t.Error("expected no LastDrift once the CR points at a new ID")
	}
}

// With a current key, not-found is a real removal.
func TestAutoRegister_NotFoundOnCurrentKeyTriggersReconcile(t *testing.T) {
	w, fi, q, fetcher := setupTestWatcher(t, func(obj client.Object) ResourceConfig {
		return ResourceConfig{ResourceKey: "resource-" + obj.GetName()}
	})

	fetcher.mu.Lock()
	fetcher.fetchFn = func(any) (any, error) {
		return nil, ErrExternalResourceNotFound
	}
	fetcher.mu.Unlock()

	cancel := startTestWatcher(t, w, q)
	defer cancel()

	key := types.NamespacedName{Namespace: "default", Name: "gone"}
	fi.handler.OnAdd(newTestObj("gone"), false)

	if req := waitForQueueRequest(t, q); req.NamespacedName != key {
		t.Errorf("request key = %v, want %v", req.NamespacedName, key)
	}
	info, ok := w.LastDrift(key)
	if !ok {
		t.Fatal("expected LastDrift to be set")
	}
	if info.Reason != DriftReasonNotFound {
		t.Errorf("Reason = %q, want %q", info.Reason, DriftReasonNotFound)
	}
}

// panicOnce returns a func that panics on its first call only.
func panicOnce() func() {
	var once sync.Once
	return func() { once.Do(func() { panic("user code blew up") }) }
}

// client-go crashes the process on a panic in an event handler, so user code
// must not panic out of ours. The resource must also not stay unwatched.
func TestAutoRegister_PanicInHandlerIsContainedAndRetried(t *testing.T) {
	key := types.NamespacedName{Namespace: "default", Name: "panicky"}
	events := map[string]func(*fakeInformer){
		"add":    func(fi *fakeInformer) { fi.handler.OnAdd(newTestObj("panicky"), false) },
		"update": func(fi *fakeInformer) { fi.handler.OnUpdate(newTestObj("panicky"), newTestObj("panicky")) },
	}
	for event, fire := range events {
		for _, source := range []string{"extractor", "readiness check"} {
			t.Run(event+"/"+source, func(t *testing.T) {
				blowUp := panicOnce()
				w, fi, q, fetcher := setupTestWatcher(t, func(client.Object) ResourceConfig {
					if source == "extractor" {
						blowUp()
					}
					return ResourceConfig{ResourceKey: "rk"}
				})
				defer q.ShutDown()
				if source == "readiness check" {
					fetcher.readyFn = func() bool { blowUp(); return true }
				}
				cancel := startTestWatcher(t, w, q)
				defer cancel()

				fire(fi) // must not panic

				waitForRetryDone(t, w, key)
				if !w.IsRegistered(key) {
					t.Error("expected the retry to register the resource after the panic")
				}
			})
		}
	}
}

// A filter that panics gives no answer, so the event is skipped. Retrying
// would watch a resource that the filter may want to exclude.
func TestAutoRegister_PanicInFilterSkipsEvent(t *testing.T) {
	key := types.NamespacedName{Namespace: "default", Name: "panicky"}
	w, fi := setupTestWatcherWithFilter(t, func(client.Object) ResourceConfig {
		return ResourceConfig{ResourceKey: "rk"}
	}, EventFilter{
		Add:    func(client.Object) bool { panic("filter blew up") },
		Update: func(_, _ client.Object) bool { panic("filter blew up") },
		Delete: func(client.Object) bool { panic("filter blew up") },
	})

	fi.handler.OnAdd(newTestObj("panicky"), false)
	fi.handler.OnUpdate(newTestObj("panicky"), newTestObj("panicky"))
	fi.handler.OnDelete(newTestObj("panicky"))

	if w.IsRegistered(key) || isRetryPending(w, key) {
		t.Error("expected the event to be skipped when the filter panics")
	}
}

// One bad readiness check must not end the retries.
func TestAutoRegister_RetryContinuesAfterPanic(t *testing.T) {
	key := types.NamespacedName{Namespace: "default", Name: "panicky"}
	w, fi, q, fetcher := setupTestWatcher(t, func(client.Object) ResourceConfig {
		return ResourceConfig{ResourceKey: "rk"}
	})
	defer q.ShutDown()
	var checks atomic.Int64
	fetcher.readyFn = func() bool {
		switch checks.Add(1) {
		case 1:
			return false // not ready on Add, so a retry starts
		case 2:
			panic("transient")
		}
		return true
	}
	cancel := startTestWatcher(t, w, q)
	defer cancel()

	fi.handler.OnAdd(newTestObj("panicky"), false)

	waitForRetryDone(t, w, key)
	if !w.IsRegistered(key) {
		t.Error("expected the retry to continue after a panic and register the resource")
	}
}
