# Architecture

Currently there is only watcher/ package, which contains all core logic. The main components are:

### Core Interfaces (watcher/interfaces.go)

- `ResourceStateFetcher` — User implements `GetDesiredState`, `FetchExternalResource`, `TransformExternalState`, and `IsResourceReadyToWatch` to bridge Kubernetes and external resource state. `TransformExternalState` normalizes the raw external API response into the same shape as the desired state.
- `ResourceStatusUpdater` — Optional. `UpdateResourceStatus` runs after each successful fetch, with or without drift. Your controller must ignore status-only updates, or each poll starts a reconcile. See [Update the CR status on each poll](example-implementation.md#optional-update-the-cr-status-on-each-poll).
- `StateComparator` — `HasDrifted(desired, actual any) (bool, error)`. Receives two same-shaped values (transform is applied upstream by the fetcher for type conversion) and determines if drift occurred. Returns a bool and an error (error = unable to compare, do not trigger reconciliation, but log the error). The default comparator returns an error if the two values have different Go types, for example `State` and `*State`.
- `WatcherManager` — `Register(key, ResourceConfig)`, `Unregister(key)`, `IsRegistered(key) bool`.
- `ResourceConfig` — Per-resource config. `PollInterval` (zero = global default). Use `metav1.Duration` for this field in your CRD. With `time.Duration`, `30` means 30 nanoseconds. The watcher logs an error for a value below 1 millisecond and uses the default. Also add a validation pattern to the field, or one bad value stops the informer for all CRs of the kind. See [Define your CRD types](example-implementation.md#1-define-your-crd-types).

### ExternalWatcher (watcher/watcher.go)

The central orchestrator. Implements:
- `source.Source` — `Start(ctx, queue) error`. controller-runtime calls this when the owning controller starts.
- `WatcherManager` — register/unregister resources at any time.

Lifecycle:

1. User creates via `NewExternalWatcher(fetcher, opts...)`.
2. Wired into the controller via `WatchesRawSource(watcher)`.
3. On `Start(ctx, queue)`: if `WithAutoRegister` is configured, sets up informer event handler. Starts pre-registered watchers.
4. `Register()` can be called before or after Start. Post-start, goroutine spawns immediately and enqueues drift directly onto the controller's workqueue.
5. On shutdown: all resource watchers stopped, map cleared.

### Auto-Registration (watcher/auto_register.go)

If users want to automatically register/unregister resources with the help of `informer`, they can use the `WithAutoRegister(cache, obj, extractorFn)` option when creating the `ExternalWatcher`. This hooks into the controller-runtime cache informer for the given object type:

- **Add/Update events**: Starts a readiness check in the background with `fetcher.IsResourceReadyToWatch(ctx, key)`.
  - **Ready**: Calls `extractorFn(obj)` with the latest object from the cache and registers the resource.
  - **Not ready**: Unregisters the resource if it was registered. Then checks again with exponential backoff.
- **Delete events**: Calls `Unregister(key)`. Handles `DeletedFinalStateUnknown` tombstones.

Rules for readiness checks:

- After an event, at most 10 checks run at the same time. The others wait. So a restart does not call the external API for all resources at once.
- Retries of resources that are not ready do not count for this limit. They never delay the check of a new event.
- A check loses its place in the limit after `WithPollTimeout`, even if it still runs.
- If an event comes during a check, the watcher checks that resource again after it.
- If the ID of the external resource changes during a check, the watcher checks again before it registers the new ID.

`Unregister` also cancels a readiness check that runs or waits. After it returns, a poll that still runs cannot start a reconcile. The metrics of the resource stay for 15 minutes after its last poll, so that Prometheus can read the last values. If you register the resource again in that time, its counters continue.

The informer event handler is set up in `Start()` via `cache.GetInformer()`. This runs after the manager starts the cache, so the informer is synced. If the CRD is not installed yet, `Start()` tries again every 10 seconds. The controller fails if this takes longer than its `CacheSyncTimeout` (default: 2 minutes). Its own `For()` watch works the same way.

### resourceWatcher (watcher/resource_watcher.go)

One goroutine per registered resource:

1. Initial poll after a short random delay, so that a restart does not call the external API for all resources at once. The delay is at most 3 seconds with the default `WithPollJitter`. A higher factor spreads the calls more. A factor of 0 removes the delay.
2. Loop: wait `pollInterval` (stretched by a random jitter of up to `WithPollJitter` factor) → wait for a free place, if you set [`WithMaxConcurrentPolls`](#limit-for-polls-at-the-same-time) → `GetDesiredState` → `FetchExternalResource` → `TransformExternalState` → `HasDrifted(desired, transformed)` → enqueue `reconcile.Request` on the controller's workqueue if drifted. If `GetDesiredState` returns `nil, nil`, the poll skips the transform and the comparison.
3. One poll can take at most `WithPollTimeout` (default: 1 minute). After that, the context of the fetcher ends and the poll fails like any other error. Pass this context to your external API calls. The limit cannot stop a call that ignores the context. The watcher logs an error if such a call still runs after twice the limit. The same limit and log apply to `IsResourceReadyToWatch` in auto-register.
4. Fetch/transform/compare errors logged, do not trigger reconciliation, loop continues. After fetch and transform errors, the next wait can be longer. See [Backoff after failed polls](#backoff-after-failed-polls).
5. The exception is `ErrExternalResourceNotFound` from `FetchExternalResource`. The poll skips the status update and the comparison, records a `DriftInfo` with `DriftReasonNotFound`, and enqueues a `reconcile.Request`. It repeats on every poll until the resource is back. A different error for a missing resource is a failed poll: the watcher reports nothing and polls less often.
6. `ErrInProgress` from `GetDesiredState`, `FetchExternalResource` or `TransformExternalState` means that a wanted change is not complete. The poll compares nothing, reports no drift, logs no error and keeps `LastDrift`. Only an old `DriftReasonNotFound` goes away, if the poll finds the resource again. It counts as `in_progress` in the metric `kube_external_watcher_poll_total`. If `GetDesiredState` returns it, the poll still fetches the resource and runs `UpdateResourceStatus`. It does not report a missing resource, because the change can be a replacement.
7. `PollNow(key)` starts one more poll 1 to 2 seconds later. See [PollNow](#pollnow).

Before a poll reports a missing resource (item 5), it re-reads the CR of an auto-registered resource from the cache and re-runs the extractor. If the `ResourceKey` has changed, for example because an `EventFilter` dropped the update carrying a new ID, the watcher switches to the new key and reports nothing. If the CR is also no longer ready, for example because the ID is empty until the resource is provisioned again, the watcher unregisters the resource. It registers the resource again when `IsResourceReadyToWatch` returns true. If that read fails, it skips reporting and tries again on the next poll. This only protects against false removals: if the old ID still exists, the fetch succeeds and the watcher keeps polling it, so filters must still pass `ResourceKey` changes. In manual mode, the reconciler keeps the key current through `Register`.

The `ResourceKey` can change while a poll runs. The watcher then discards the result of that poll. This rule applies to both modes. The next poll uses the new key.

The `PollInterval` can also change at any time. The new value applies immediately, and not after the old interval ends.

`LastDrift` never reports drift about a previous `ResourceKey`. A key change clears the recorded drift.

### PollNow

`ExternalWatcher.PollNow(key)` asks for a poll before the interval ends. It is not in the `WatcherManager` interface.

**When the poll starts:**

- 1 to 2 seconds after the call. The informer cache needs a moment to show your last status write.
- The random part spreads the polls if many resources get a call at the same time. With `WithPollJitter(0)`, the wait is exactly 1 second.
- Calls at the same moment share one or two polls. A call during a poll causes one more poll.
- The poll restarts the poll interval.
- It also works during a [backoff](#backoff-after-failed-polls).
- With `WithMaxConcurrentPolls`, the poll also waits for a free place.

**What happens in a loop:**

A poll can start a reconcile that calls `PollNow` again. The cause can be drift that you cannot fix, or a status write on each poll. So the time between these polls doubles: 2, 4, 8, 16, 30 seconds. After 30 seconds without such a poll, the next call is fast again.

**When a call does nothing:**

- The resource is not registered, or auto-register still waits for `IsResourceReadyToWatch`.
- This replica does not poll. Without `EnableWarmup`, only the leader polls.
- The first poll of the resource did not start yet. That poll comes soon and keeps its random delay. It can still read the old status. Then the next regular poll does the comparison. With `WithPollJitter(0)`, one more poll can follow the first one.

### Backoff after failed polls

If the external API fails, the watcher polls the resource less often. This is on by default. Other resources keep their interval.

**How long is the wait?**

- After the first failed poll: the poll interval. So one failed poll changes nothing.
- After that, the longest wait is the poll interval plus the time since the first failed poll. It about doubles with each failed poll.
- The maximum is 10 minutes. A longer poll interval never changes.
- The real wait is random: at least half of the longest wait. It is never shorter than the poll interval.
- The normal jitter comes on top: up to 10% of the poll interval.

Example with a poll interval of 30 seconds:

| The API fails for | Next poll after |
|---|---|
| 0 seconds (first failed poll) | 30 seconds |
| 30 seconds | 30 seconds to 1 minute |
| 2 minutes | 1 minute 15 seconds to 2.5 minutes |
| 10 minutes or more | 5 to 10 minutes |

With `WithPollJitter(0)`, the wait is not random. It is always the longest wait. If each call fails immediately, that is 30 seconds, then 1, 2, 4, 8, 10 and 10 minutes.

**What is a failed poll?**

| Result of the poll | Effect |
|---|---|
| Error, timeout or panic in `FetchExternalResource` or `TransformExternalState` | The wait gets longer |
| Any answer: a state, `ErrExternalResourceNotFound` or `ErrInProgress` | The backoff ends |
| The API gave a state, but the comparator or `UpdateResourceStatus` fails | The backoff ends |
| Error or panic in `GetDesiredState` | No change, because the poll did not call the API |

A new `PollInterval` or `ResourceKey` also ends the backoff. Then the next poll comes at the normal time, or in 3 seconds or less if that time is over.

**After an outage:**

- The watcher finds drift at the next poll. This can take up to 10 minutes.
- Do you know that the API works again? Call [`PollNow`](#pollnow).
- Is 10 minutes too long for you? Use `WithMaxPollBackoff(2*time.Minute)`.
- Do you want no backoff? Use `WithMaxPollBackoff(0)`.

**How to see it:** the error log of a failed poll shows the next wait as `retryIn` (not after a panic).

**Check your alerts.** Resources that fail are polled less often, so they also give fewer errors.

Alert for one resource: the range must be longer than the longest wait. Use 15 minutes with the default options, or twice the poll interval if that is longer. With 5 minutes, the alert goes on and off.

```promql
increase(kube_external_watcher_poll_total{result=~"error|panic"}[15m]) > 0
```

Alert for many resources: do not divide all errors by all polls. That value gets small if only some resources fail. Count the resources that fail:

```promql
count(
  sum without (result) (increase(kube_external_watcher_poll_total{result=~"error|panic"}[15m]))
  / sum without (result) (increase(kube_external_watcher_poll_total[15m]))
  > 0.2
) > 10
```

- Change 10 to the number of failing resources that you accept.
- With a poll interval of 30 seconds, the alert starts about 7 minutes after the start of an outage. One random error does not count.
- With a poll interval of some minutes, one random error can count. Then use a longer range, for example `[1h]`.

### Limit for polls at the same time

`WithMaxConcurrentPolls(n)` limits how many polls run at the same time. There is no limit by default. The limit is for all resources of one `ExternalWatcher`.

**How to set it:**

1. Calculate `resources * seconds for one poll / poll interval in seconds`. Example: `1000 * 0.5 / 30 = 17`.
2. Use twice that value, but at least 2: `WithMaxConcurrentPolls(34)`.
3. Also set a short timeout, for example `WithPollTimeout(10*time.Second)`. A call that hangs keeps its place until then. The default is 1 minute. The timeout must be longer than your slowest poll and your slowest readiness check. With a long timeout, failing resources can wait longer than 15 minutes for a place. Then the [alerts](#backoff-after-failed-polls) go on and off.

**Do not use `WithPollTimeout(0)` with a limit.** If `n` calls hang, all polls stop.

**What happens to a poll that waits:**

- The oldest poll is next.
- The wait does not count for `WithPollTimeout`.
- The poll reads the CR after the wait, so it does not compare an old state.
- `Unregister` and a shutdown end the wait.

**What you must know:**

- If `n` is too low, all polls come late. The watcher logs an error if a poll waits longer than its poll interval. It writes this log at most once in 10 minutes.
- Resources whose last poll failed get at most half of the places. So calls that hang cannot slow down the healthy resources for a long time.
- A call that ignores its context loses its place after `WithPollTimeout`, but it still runs. Then more than `n` calls can run.
- Readiness checks do not count. They have their own limit of 10.
- It does not limit the calls per second. Use a rate limit in your API client for that.

### Event Bridge

`ExternalWatcher` implements `source.Source` directly. When drift is detected, the resource watcher calls `queue.Add(reconcile.Request{NamespacedName: key})` on the workqueue passed in by controller-runtime when the controller started. No intermediate channel, `event.GenericEvent`, or `client.Object` placeholder is involved.

### Integration pattern for users

#### Option A: Auto-register (recommended)

Uses `WithAutoRegister` to automatically register/unregister resources via cache informer events. No manual `Register`/`Unregister` calls needed in the reconciler.

```go
// 1. Create manager
mgr, _ := ctrl.NewManager(cfg, ctrl.Options{})

// 2. Create watcher with auto-register
// myFetcher must implement GetDesiredState, FetchExternalResource,
// TransformExternalState, and IsResourceReadyToWatch.
ew := watcher.NewExternalWatcher(myFetcher,
    watcher.WithDefaultPollInterval(30*time.Second),
    watcher.WithComparator(watcher.NewDeepEqualComparator(
        cmpopts.IgnoreFields(DatabaseState{}, "Tags"),
    )),
    watcher.WithAutoRegister(mgr.GetCache(), &myv1.Database{}, func(obj client.Object) watcher.ResourceConfig {
        cr := obj.(*myv1.Database)
        return watcher.ResourceConfig{
            PollInterval: cr.Spec.PollInterval.Duration, // metav1.Duration
            ResourceKey:     cr.Status.InstanceID,
        }
    }),
)

// 3. Wire to controller
ctrl.NewControllerManagedBy(mgr).
    For(&myv1.Database{}).
    WatchesRawSource(ew).
    Complete(myReconciler)
```

#### Option B: Manual register/unregister

For cases where you need fine-grained control over when resources are watched, inject the watcher into the reconciler and call `Register`/`Unregister` explicitly.

```go
// 1. Create watcher
ew := watcher.NewExternalWatcher(myFetcher, watcher.WithDefaultPollInterval(30*time.Second))

// 2. Wire to controller
ctrl.NewControllerManagedBy(mgr).
    For(&MyCR{}).
    WatchesRawSource(ew).
    Complete(&MyReconciler{watcher: ew})

// 3. In reconciler: register/unregister
func (r *MyReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
    var cr MyCR
    if err := r.Get(ctx, req.NamespacedName, &cr); err != nil {
        if apierrors.IsNotFound(err) {
            r.watcher.Unregister(req.NamespacedName)
            return ctrl.Result{}, nil
        }
        return ctrl.Result{}, err
    }
    r.watcher.Register(req.NamespacedName, watcher.ResourceConfig{
        PollInterval: cr.Spec.PollInterval.Duration, // metav1.Duration
        ResourceKey:     cr.Status.ExternalID,
    })
    // ... reconciliation logic ...
}
```