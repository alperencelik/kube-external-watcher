# Example Implementation

This guide walks through integrating `kube-external-watcher` into a Kubernetes operator that manages a cloud database resource. The example assumes a CRD called `Database` with a spec/status pattern.

## Prerequisites

- A controller-runtime based operator
- A CRD with a status field that holds the external resource identifier (e.g. `status.instanceID`)

## 1. Define your CRD types

```go
// api/v1/database_types.go
package v1

import (
    metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

type DatabaseSpec struct {
    // Engine is the database engine (e.g. "postgres", "mysql").
    Engine string `json:"engine"`

    // InstanceClass is the cloud instance type.
    InstanceClass string `json:"instanceClass"`

    // PollInterval overrides the global poll interval for this resource.
    // If zero, the global default is used.
    // +kubebuilder:validation:Type=string
    // +kubebuilder:validation:Pattern=`^([0-9]{1,5}(\.[0-9]{1,9})?(h|m|s|ms)){1,4}$`
    PollInterval metav1.Duration `json:"pollInterval,omitempty"`
}

type DatabaseStatus struct {
    // InstanceID is the cloud provider's identifier for the database instance.
    // Empty until the instance is provisioned.
    InstanceID string `json:"instanceID,omitempty"`

    // State is the current state of the cloud database (e.g. "available", "creating").
    State string `json:"state,omitempty"`
}

type Database struct {
    metav1.TypeMeta   `json:",inline"`
    metav1.ObjectMeta `json:"metadata,omitempty"`

    Spec   DatabaseSpec   `json:"spec,omitempty"`
    Status DatabaseStatus `json:"status,omitempty"`
}
```

**Keep the `Pattern` marker on `PollInterval`.** Without it, one bad CR can stop your whole operator:

1. A user writes `pollInterval: "30"` or `"1d"`. The API server accepts it.
2. Go cannot parse the value, so the informer cannot read the list of CRs.
3. A running operator gets no more updates for this kind. It still polls the CRs that it knows.
4. After a restart, no controller starts, also not for other kinds. The operator stops after `CacheSyncTimeout` (default: 2 minutes).
5. This continues until someone fixes the value.

With the pattern, the API server rejects the bad value. `"30s"` and `"1h30m"` are correct.

Do you have a released CRD with a `time.Duration` field? Do not change the type of that field. The stored numbers cause the same problem. A new API version does not help without a conversion webhook. Add a new field with a different name instead.

## 2. Implement `ResourceStateFetcher`

The fetcher is the bridge between your operator and the watcher library. It implements four methods:

```go
// internal/fetcher/database_fetcher.go
package fetcher

import (
    "context"
    "fmt"

    "k8s.io/apimachinery/pkg/types"
    "sigs.k8s.io/controller-runtime/pkg/client"

    cloud "example.com/cloud-sdk" // your cloud SDK
    myv1 "example.com/database-operator/api/v1"
    "github.com/alperencelik/kube-external-watcher/watcher"
)

// DatabaseFetcher implements watcher.ResourceStateFetcher for Database CRs.
type DatabaseFetcher struct {
    Client      client.Reader
    CloudClient cloud.DatabaseAPI
}

// GetDesiredState fetches the Kubernetes CR and extracts the fields
// relevant for drift comparison. The returned value is compared against
// the transformed cloud state by the StateComparator.
func (f *DatabaseFetcher) GetDesiredState(ctx context.Context, key types.NamespacedName) (any, error) {
    var db myv1.Database
    if err := f.Client.Get(ctx, key, &db); err != nil {
        return nil, err
    }
    // Return only the fields you want to compare against cloud state.
    return DatabaseState{
        Engine:        db.Spec.Engine,
        InstanceClass: db.Spec.InstanceClass,
    }, nil
}

// FetchExternalResource calls the cloud API to get the raw state of the
// database instance. The objKey is the ResourceKey from ResourceConfig —
// in this case, the instance ID string.
func (f *DatabaseFetcher) FetchExternalResource(ctx context.Context, objKey any) (any, error) {
    instanceID := objKey.(string)
    instance, err := f.CloudClient.DescribeInstance(ctx, instanceID)
    if cloud.IsNotFound(err) {
        // A definite not-found triggers reconciliation. Keep timeouts and
        // outages as ordinary errors, so they're only logged and retried.
        return nil, fmt.Errorf("instance %s: %w", instanceID, watcher.ErrExternalResourceNotFound)
    }
    if err != nil {
        return nil, err
    }
    return instance, nil
}

// TransformExternalState normalizes the raw cloud API response into
// the same DatabaseState shape used by GetDesiredState. Called in the
// poll loop after FetchExternalResource and before HasDrifted.
func (f *DatabaseFetcher) TransformExternalState(raw any) (any, error) {
    instance := raw.(*cloud.DatabaseInstance)
    return DatabaseState{
        Engine:        instance.Engine,
        InstanceClass: instance.InstanceClass,
    }, nil
}

// IsResourceReadyToWatch checks whether the Database CR has been
// provisioned (i.e. has an instance ID in its status). The watcher
// calls this before registering a resource via auto-register.
func (f *DatabaseFetcher) IsResourceReadyToWatch(ctx context.Context, key types.NamespacedName) bool {
    var db myv1.Database
    if err := f.Client.Get(ctx, key, &db); err != nil {
        return false
    }
    return db.Status.InstanceID != ""
}

// DatabaseState is the normalized shape used for drift comparison.
// Both GetDesiredState and TransformExternalState produce this type.
type DatabaseState struct {
    Engine        string
    InstanceClass string
}
```

### Optional: skip drift detection for some CRs

Return `nil, nil` from `GetDesiredState`. Use this for a CR that you only want to observe.

```go
if db.Annotations["example.com/mode"] == "observe" {
    return nil, nil
}
```

What the watcher still does for this CR:

- It fetches the external resource on each poll.
- It runs `UpdateResourceStatus`, if you have it.
- It starts a reconcile if the external resource does not exist.

### Optional: no drift while a change is in progress

Use this if a change takes longer than a moment, for example a resize of 5 minutes. Without it, each poll in that time reports drift.

**Step 1.** Return `ErrInProgress` while the change runs. Use the place that knows it.

The external state shows the change. This is the best place:

```go
// In TransformExternalState:
if instance.State == "Resizing" {
    return nil, watcher.ErrInProgress
}
```

Or only your CR shows the change:

```go
// In GetDesiredState, after you read the CR:
if db.Status.ObservedGeneration != db.Generation {
    return nil, watcher.ErrInProgress
}
```

For this, add the field `ObservedGeneration int64` with the JSON name `observedGeneration` to `DatabaseStatus`.

**Step 2.** When the change is complete, write the status. Then call `PollNow`.

```go
db.Status.ObservedGeneration = db.Generation
if err := r.Status().Update(ctx, &db); err != nil {
    return ctrl.Result{}, err
}
r.Watcher.PollNow(req.NamespacedName) // Watcher is a *watcher.ExternalWatcher
```

`LastDrift` is correct about 2 seconds later.

Know these facts:

- **Set `ObservedGeneration` only after the change is complete**, and only in the reconciler. If you write it in `UpdateResourceStatus`, the watcher compares too early.
- `ObservedGeneration` does not show a slow fix of drift, because the spec did not change. Use the external state or your own status field for that.
- If the change never ends, the watcher never reports drift. To see this, turn on metrics with `watcher.WithMetrics("database")`. Then check `kube_external_watcher_poll_total{result="in_progress"}`.
- With `ErrInProgress` from `GetDesiredState`, the watcher also does not report a missing resource. Do you need that report? Return `nil, nil`.
- `LastDrift` keeps its value during the change. Only an old `NotFound` goes away, when a poll finds the resource again.

### Optional: poll soon after a change or a webhook

Call `PollNow(key)` in two cases:

1. Your reconciler completed a change.
2. The external system reports a change, for example with a webhook.

Know these facts:

- **Do not call it in each reconcile.** Each call makes the next calls slower, up to 30 seconds.
- Does your API show the old state for some seconds after a change? Then the poll reports drift that you already fixed. Call `PollNow` later: `time.AfterFunc(20*time.Second, func() { r.Watcher.PollNow(key) })`.
- Your own changes can also cause webhooks. Return `ErrInProgress` until a change is complete.
- Usually only the leader polls. If a webhook reaches a different replica, the call does nothing. The next regular poll finds the change.
- 1000 resources with a call at the same moment give 1000 polls within 1 second. Is that too much for your API? See the next section.

### Optional: protect your API

You do not need this section to start. If your API fails, the watcher already polls less often.

| Problem | Solution |
|---|---|
| Too many calls run at the same time | `watcher.WithMaxConcurrentPolls(34)` and `watcher.WithPollTimeout(10*time.Second)`. [Calculate your value](architecture.md#limit-for-polls-at-the-same-time). |
| Too many calls per second | Use a rate limit in your API client. |
| The API always rejects some calls ("too many requests") | Use a longer poll interval. |
| After an outage, the watcher finds drift too late | `watcher.WithMaxPollBackoff(2*time.Minute)` |

Know these facts:

- **Did you fix the cause of the errors, for example a wrong password? Call `PollNow`.** The watcher does not see that change. Without the call, the next poll can come 10 minutes later.
- **Return `ErrExternalResourceNotFound` for a missing resource.** With a different error, the watcher polls less often and never reports the missing resource.

### Optional: update the CR status on each poll

Use this when you want live external data in `.status`, for example the power state or an IP address.

**Do both steps. If you skip step 2, each poll can start a reconcile without drift.**

**Step 1.** Add `UpdateResourceStatus` to your fetcher. The watcher calls it after each successful fetch.

```go
func (f *DatabaseFetcher) UpdateResourceStatus(ctx context.Context, key types.NamespacedName, raw any) error {
    var db myv1.Database
    if err := f.Client.Get(ctx, key, &db); err != nil {
        return err
    }
    patch := client.MergeFrom(db.DeepCopy())
    db.Status.State = raw.(*cloud.DatabaseInstance).State
    return f.Client.Status().Patch(ctx, &db, patch)
}
```

This method writes to the cluster. Change the type of `Client` in the fetcher from `client.Reader` to `client.Client`.

**Step 2.** Tell your controller to ignore status-only updates.

```go
ctrl.NewControllerManagedBy(mgr).
    For(&myv1.Database{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
    WatchesRawSource(ew).
    Complete(&DatabaseReconciler{Client: mgr.GetClient()})
```

Why step 2 is necessary:

1. A poll writes a new value to `.status`.
2. Kubernetes sends an update event for the CR.
3. `For()` starts a reconcile for that event.

Know these facts:

- Drift still starts a reconcile. `WatchesRawSource` does not use predicates.
- The CRD must have the status subresource (`+kubebuilder:subresource:status`). Without it, a status write also changes the generation.
- `GenerationChangedPredicate` also ignores label and annotation changes. If your reconciler needs them, combine predicates with `predicate.Or`.
- Do not write a value that changes on each poll, such as uptime, unless you need it. Each change is a write to the Kubernetes API.

## 3. Wire everything together

### Option A: Auto-register (recommended)

Auto-register hooks into the controller-runtime cache informer. When a `Database` CR is created/updated, the watcher automatically checks readiness and registers it. No manual `Register`/`Unregister` calls needed in the reconciler.

```go
// main.go
package main

import (
    "time"

    ctrl "sigs.k8s.io/controller-runtime"
    "sigs.k8s.io/controller-runtime/pkg/client"

    myv1 "example.com/database-operator/api/v1"
    "example.com/database-operator/internal/fetcher"
    "github.com/alperencelik/kube-external-watcher/watcher"
)

func main() {
    mgr, _ := ctrl.NewManager(ctrl.GetConfigOrDie(), ctrl.Options{})

    dbFetcher := &fetcher.DatabaseFetcher{
        Client:      mgr.GetClient(),
        CloudClient: newCloudClient(),
    }

    // The extractor maps CR fields to ResourceConfig.
    // Readiness and transformation are handled by dbFetcher
    // (IsResourceReadyToWatch and TransformExternalState).
    ew := watcher.NewExternalWatcher(dbFetcher,
        watcher.WithDefaultPollInterval(30*time.Second),
        watcher.WithLogger(ctrl.Log.WithName("external-watcher")),
        watcher.WithAutoRegister(mgr.GetCache(), &myv1.Database{},
            func(obj client.Object) watcher.ResourceConfig {
                cr := obj.(*myv1.Database)
                return watcher.ResourceConfig{
                    PollInterval: cr.Spec.PollInterval.Duration,
                    ResourceKey:     cr.Status.InstanceID,
                }
            },
            // Optional: skip updates that can't affect registration
            // (our own status writes, resyncs) and tune readiness retries.
            // Readiness and ResourceKey come from status.instanceID, so
            // changes to it must pass the filter too.
            watcher.AutoRegisterWithFilter(watcher.EventFilter{
                Update: func(oldObj, newObj client.Object) bool {
                    o, n := oldObj.(*myv1.Database), newObj.(*myv1.Database)
                    return o.GetGeneration() != n.GetGeneration() ||
                        o.Status.InstanceID != n.Status.InstanceID
                },
            }),
            watcher.AutoRegisterWithReadinessRetry(watcher.ReadinessRetryConfig{
                InitialInterval: 5 * time.Second,
            }),
        ),
    )

    // Wire the source to the controller. The watcher enqueues a reconcile.Request on drift.
    ctrl.NewControllerManagedBy(mgr).
        For(&myv1.Database{}).
        WatchesRawSource(ew).
        Complete(&DatabaseReconciler{Client: mgr.GetClient()})

    mgr.Start(ctrl.SetupSignalHandler())
}
```

### Option B: Manual register/unregister

For fine-grained control, inject the watcher into the reconciler and call `Register`/`Unregister` explicitly. `IsResourceReadyToWatch` is not called in this path — you control registration yourself.

```go
// main.go (setup)
ew := watcher.NewExternalWatcher(dbFetcher,
    watcher.WithDefaultPollInterval(30*time.Second),
    watcher.WithLogger(ctrl.Log.WithName("external-watcher")),
)

ctrl.NewControllerManagedBy(mgr).
    For(&myv1.Database{}).
    WatchesRawSource(ew).
    Complete(&DatabaseReconciler{
        Client:  mgr.GetClient(),
        Watcher: ew,
    })
```

```go
// internal/controller/database_reconciler.go
type DatabaseReconciler struct {
    client.Client
    Watcher watcher.WatcherManager
}

func (r *DatabaseReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
    var db myv1.Database
    if err := r.Get(ctx, req.NamespacedName, &db); err != nil {
        if apierrors.IsNotFound(err) {
            r.Watcher.Unregister(req.NamespacedName)
            return ctrl.Result{}, nil
        }
        return ctrl.Result{}, err
    }

    // Only register once provisioned.
    if db.Status.InstanceID != "" {
        r.Watcher.Register(req.NamespacedName, watcher.ResourceConfig{
            PollInterval: db.Spec.PollInterval.Duration,
            ResourceKey:     db.Status.InstanceID,
        })
    }

    // ... reconciliation logic (create/update cloud resource, update status) ...

    return ctrl.Result{}, nil
}
```

## 4. The reconciler (auto-register version)

With auto-register, the reconciler does not need to know about the watcher at all. It only handles the drift — the watcher triggers reconciliation when cloud state diverges from the desired state.

```go
// internal/controller/database_reconciler.go
type DatabaseReconciler struct {
    client.Client
}

func (r *DatabaseReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
    var db myv1.Database
    if err := r.Get(ctx, req.NamespacedName, &db); err != nil {
        return ctrl.Result{}, client.IgnoreNotFound(err)
    }

    // This runs on:
    //   1. CR create/update (standard controller-runtime watch)
    //   2. External drift detected (watcher enqueues a reconcile.Request)
    //
    // In both cases, fetch the current cloud state and reconcile.
    if db.Status.InstanceID == "" {
        // Provision the cloud resource...
        return ctrl.Result{}, nil
    }

    // Compare and fix drift...
    return ctrl.Result{}, nil
}
```

## 5. How it works end-to-end

```

┌─────────────┐     informer event      ┌───────────────────┐
│  Cache      │ ───────────────────────>│  ExternalWatcher  │
│  (informer) │  Add/Update/Delete      │                   │
└─────────────┘                         │  IsReadyToWatch?  │
                                        │  ──> yes: Register│
                                        │  ──> no:  Retry   │
                                        └────────┬──────────┘
                                                 │
                                    one goroutine per resource
                                                 │
                                         ┌────────▼──────────┐
                                         │ resourceWatcher   │
                                         │                   │
                                         │ poll loop:        │
                                         │  GetDesiredState()│
                                         │  FetchExternal()  │
                                         │  Transform()      │
                                         │  HasDrifted()?    │
                                         │  ──> yes: enqueue │
                                         └────────┬──────────┘
                                                  │
                                        reconcile.Request
                                                  │
                                         ┌────────▼─────────┐
                                         │  Controller      │
                                         │  workqueue       │
                                         │  → Reconcile()   │
                                         └──────────────────┘
```

### What to expect

**1. Drift that you do not fix starts a reconcile on each poll.**

- The controller backoff does not slow this down.
- If an error is permanent, call `Unregister(key)`. This stops the polls.

**2. Your own spec change can look like drift.**

- The poll compares the new spec with the external resource. They are different until your reconciler applies the change.
- Each poll in that time adds a reconcile. This is safe.
- To prevent this, return `ErrInProgress`. See [No drift while a change is in progress](#optional-no-drift-while-a-change-is-in-progress).
- Do not use drift as proof that a person changed the external resource.

**3. With `EnableWarmup`, standby replicas also poll.**

- Each replica calls the external API, so the number of calls increases.
- Each replica also runs `UpdateResourceStatus`, if you have it.
- `EnableWarmup` is a controller-runtime option. It is off by default.

## 6. Transform and compare

The poll loop has three distinct stages after fetching:

1. **Fetch** — `GetDesiredState` and `FetchExternalResource` retrieve raw data from both sides.
2. **Transform** — `TransformExternalState` (on the fetcher) normalizes the raw cloud response into the same shape as the desired state.
3. **Compare** — `StateComparator.HasDrifted` compares two same-shaped values with user-provided `cmp.Options`.

The fetcher owns the transform because it already knows the cloud API response shape and the desired state shape. See the `TransformExternalState` method in section 2.

### Comparator with `cmp.Options`

The `DeepEqualComparator` accepts `cmp.Options` for fine-grained control. Since both inputs are already the same shape (transform ran first), you can use options like `cmpopts.IgnoreFields` and `cmpopts.SortSlices`:

```go
// Ignore InstanceClass after transformation — only care about engine drift.
comparator := watcher.NewDeepEqualComparator(
    cmpopts.IgnoreFields(DatabaseState{}, "InstanceClass"),
)

// Or sort slices so tag order doesn't matter.
comparator := watcher.NewDeepEqualComparator(
    cmpopts.SortSlices(func(a, b string) bool { return a < b }),
)
```

### Custom comparator

For full control, implement the `StateComparator` interface directly. Since the fetcher's `TransformExternalState` runs before comparison, both inputs are already in the same shape. `Diff` is used to populate `DriftInfo.Diff` when drift is detected — keep it consistent with `HasDrifted` (any field that can trigger drift should appear in the diff string):

```go
type EngineOnlyComparator struct{}

func (c *EngineOnlyComparator) HasDrifted(desired, actual any) (bool, error) {
    d := desired.(DatabaseState)
    a := actual.(DatabaseState)
    return d.Engine != a.Engine, nil
}

func (c *EngineOnlyComparator) Diff(desired, actual any) string {
    d := desired.(DatabaseState)
    a := actual.(DatabaseState)
    if d.Engine == a.Engine {
        return ""
    }
    return fmt.Sprintf("Engine: %q -> %q", d.Engine, a.Engine)
}
```

Pass it via option:

```go
watcher.NewExternalWatcher(dbFetcher,
    watcher.WithComparator(&EngineOnlyComparator{}),
    // ...
)
```

## 7. Emitting Kubernetes Events on drift (optional)

The watcher signals drift by enqueueing a `reconcile.Request` directly onto the controller's workqueue (which triggers `Reconcile`) and exposes structured details via `ExternalWatcher.LastDrift(key)`. This lets the reconciler emit a Kubernetes Event with a diff string, without the library having to take a dependency on `record.EventRecorder` itself.

To use it, inject the watcher into the reconciler (same shape as the manual-register example) and add an `EventRecorder`:

```go
// main.go
recorder := mgr.GetEventRecorderFor("database-controller")

ctrl.NewControllerManagedBy(mgr).
    For(&myv1.Database{}).
    WatchesRawSource(ew).
    Complete(&DatabaseReconciler{
        Client:   mgr.GetClient(),
        Watcher:  ew,
        Recorder: recorder,
    })
```

Then in the reconciler, query `LastDrift` and emit when it returns true:

```go
type DatabaseReconciler struct {
    client.Client
    Watcher  *watcher.ExternalWatcher
    Recorder record.EventRecorder
}

func (r *DatabaseReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
    var db myv1.Database
    if err := r.Get(ctx, req.NamespacedName, &db); err != nil {
        return ctrl.Result{}, client.IgnoreNotFound(err)
    }

    // If the last poll found drift, surface it as a K8s Event. Keep the time
    // out of the message: Kubernetes merges Events only if the text is equal.
    if d, ok := r.Watcher.LastDrift(req.NamespacedName); ok {
        r.Recorder.Eventf(&db, corev1.EventTypeWarning, "ExternalDrift",
            "External resource drifted: %s", d.Diff)
    }

    // ... reconcile cloud state back to desired ...
    return ctrl.Result{}, nil
}
```

Notes:

- `LastDrift` gives the last drift that a poll found. It does not tell you what started this reconcile. After you fix drift, it stays set until a poll compares the states again. A poll with `ErrInProgress` or another error does not do that. A CR update in that time also sees it.
- So one drift can cause more than one Event. If the text is the same, Kubernetes keeps one Event and increases its count.
- `DriftInfo.Diff` is produced by the configured `StateComparator.Diff`. The default `DeepEqualComparator` uses `cmp.Diff` with the same `cmp.Options` it uses for `HasDrifted`, so the diff respects any `IgnoreFields`/`SortSlices` you pass in.
- The watcher clears the entry on the next poll that finds the resource, if the states match again or `GetDesiredState` returns `nil, nil`.

## 8. Reacting to a removed external resource (optional)

When `FetchExternalResource` returns `watcher.ErrExternalResourceNotFound`, the watcher triggers a reconcile with `DriftInfo.Reason` set to `DriftReasonNotFound`. The watcher only detects the removal, so what happens next is up to your reconciler:

```go
func (r *DatabaseReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
    var db myv1.Database
    if err := r.Get(ctx, req.NamespacedName, &db); err != nil {
        return ctrl.Result{}, client.IgnoreNotFound(err)
    }
    if !db.DeletionTimestamp.IsZero() {
        return ctrl.Result{}, nil // ... finalizer handling ...
    }

    if d, ok := r.Watcher.LastDrift(req.NamespacedName); ok && d.Reason == watcher.DriftReasonNotFound {
        // Confirm with your own read before acting on it, then recreate
        // the resource, or only report it if this CR must not recreate it.
    }

    // ...
    return ctrl.Result{}, nil
}
```

Notes:

- The reconcile repeats on every poll until the resource is back, which also retries a failed recreate. Record the removal in a status condition, not a new Event on each reconcile.
- `UpdateResourceStatus` doesn't run while the resource is missing, so `.status` keeps its last-seen values until your reconciler updates it.
- `DriftInfo.Reason` tells you the last observation, not the current state. `LastDrift` clears only in these cases:
  - A poll finds the resource, and its state matches.
  - A poll finds the resource, and `GetDesiredState` returns `nil, nil`.
  - The `ResourceKey` changes.
  - The resource is unregistered, by you or by auto-register.
- A poll that ends with `ErrInProgress` or another error does not clear it. The exception is an old `NotFound`: `ErrInProgress` clears it if the poll found the resource.
- After you create the resource again, `LastDrift` can still show `NotFound` until the next poll. Check your own status before you create it one more time.
