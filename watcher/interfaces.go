package watcher

import (
	"context"
	"errors"
	"time"

	"k8s.io/apimachinery/pkg/types"
)

// ErrExternalResourceNotFound is returned (optionally wrapped) by
// FetchExternalResource when the external system confirms the resource
// does not exist. The watcher treats it as drift rather than a fetch
// failure: it records a DriftInfo with DriftReasonNotFound and triggers
// reconciliation on every poll until the resource is back. The exception is a
// poll where GetDesiredState returns ErrInProgress.
//
// Only return it for a definite not-found. Errors from timeouts, outages
// or wrong credentials must stay ordinary errors, otherwise a controller
// may recreate a resource that still exists.
var ErrExternalResourceNotFound = errors.New("external resource not found")

// ErrInProgress is returned (optionally wrapped with %w) by GetDesiredState,
// FetchExternalResource or TransformExternalState while a wanted change is not
// complete, for example a resize that takes minutes. The poll then compares
// nothing, reports no drift, logs no error and leaves LastDrift as it is. Only
// an old DriftReasonNotFound goes away, if the resource exists again.
//
//   - GetDesiredState: for a change that the CR shows. The status update still
//     runs. A missing external resource is not reported, because the change can
//     be its replacement. To get that report, return nil, nil.
//   - TransformExternalState: for a change that the external state shows. The
//     status update runs before it.
//   - FetchExternalResource: if the resource exists, but has no state to
//     return yet. No status update runs.
//
// The watcher finds no drift for as long as a method returns it. With
// WithMetrics, kube_external_watcher_poll_total counts such polls with the
// result "in_progress".
var ErrInProgress = errors.New("change in progress")

// ResourceStateFetcher bridges Kubernetes and external resource state
// for drift detection. Users implement this interface to provide the
// watcher with both sides of the comparison.
type ResourceStateFetcher interface {
	// GetDesiredState retrieves the desired state from the Kubernetes CR
	// corresponding to the given key. Implementations typically use a
	// controller-runtime client.Reader to fetch the CR and extract the
	// fields that should be compared against the external resource state.
	//
	// Return nil, nil to skip the comparison for this resource, for example
	// for a CR that must only be observed. The status update still runs, and
	// ErrExternalResourceNotFound still triggers reconciliation.
	//
	// Return ErrInProgress while your reconciler applies a change, for example
	// while status.observedGeneration is not equal to metadata.generation.
	GetDesiredState(ctx context.Context, key types.NamespacedName) (any, error)

	// FetchExternalResource retrieves the raw state from an external
	// API (e.g., a cloud provider). The objKey is the resource identifier
	// whose type depends on the external API (e.g., instance ID string,
	// ARN, numeric ID, composite struct). The value comes from
	// ResourceConfig.ResourceKey provided at registration time.
	//
	// The returned value is passed to TransformExternalState to
	// normalize it into the same shape as the desired state before
	// comparison.
	//
	// Return ErrExternalResourceNotFound when the resource does not
	// exist, so the watcher can trigger reconciliation. Return ErrInProgress
	// if it exists but has no state to return yet. Any other error is logged
	// and retried on the next poll. While such errors continue, the resource is
	// polled less often. See WithMaxPollBackoff.
	//
	// Pass ctx to the external call. It ends after WithPollTimeout, so that
	// a call that hangs can't stop drift detection for this resource.
	FetchExternalResource(ctx context.Context, objKey any) (any, error)

	// TransformExternalState normalizes the raw external API response
	// (from FetchExternalResource) into the same shape as the desired
	// state (from GetDesiredState), so both sides can be compared
	// like-for-like by the StateComparator. Called in the poll loop
	// after FetchExternalResource and before HasDrifted.
	//
	// Return ErrInProgress for a temporary external state, such as "Resizing".
	TransformExternalState(raw any) (any, error)

	// IsResourceReadyToWatch returns whether the resource identified by
	// key is ready to be watched. Auto-registration calls this before
	// registering a resource — if it returns false, the resource is
	// skipped (or unregistered if it was previously registered).
	// Implementations typically fetch the CR and check whether the
	// external resource has been provisioned (e.g. status.instanceID
	// is non-empty). Several goroutines can call it at the same time.
	IsResourceReadyToWatch(ctx context.Context, key types.NamespacedName) bool
}

// ResourceStatusUpdater is an optional interface that ResourceStateFetcher
// implementations can implement to receive a callback on every successful
// poll cycle. This runs after FetchExternalResource succeeds, regardless
// of whether drift was detected — useful for syncing external state
// (e.g., uptime, IP addresses, power state) into the Kubernetes resource's
// .status on every poll.
//
// Each status write that changes the CR is also an update event. A plain
// For(&MyCR{}) then reconciles on every poll, even without drift. To prevent
// this, add a predicate that ignores status-only updates, such as
// predicate.GenerationChangedPredicate. Drift reconciles still arrive,
// because WatchesRawSource does not use predicates.
type ResourceStatusUpdater interface {
	UpdateResourceStatus(ctx context.Context, key types.NamespacedName, externalState any) error
}

// StateComparator determines whether the desired state and the
// (transformed) external state differ. Both inputs are expected to be
// in the same shape — the fetcher's TransformExternalState normalizes
// the external API response before HasDrifted is called. If drift is
// detected, the watcher triggers reconciliation for the corresponding
// resource.
//
// The default DeepEqualComparator uses github.com/google/go-cmp/cmp
// with user-provided cmp.Options for fine-grained comparison control
// (e.g. cmpopts.IgnoreFields, cmpopts.SortSlices).
type StateComparator interface {
	// HasDrifted returns true if the desired and actual state differ
	// in a way that should trigger reconciliation. Both inputs should
	// already be in the same shape (transformation is done upstream).
	HasDrifted(desired, actual any) (bool, error)

	// Diff returns a human-readable summary of the difference between
	// desired and actual. Used to populate DriftInfo.Diff for callers
	// emitting Kubernetes Events or status messages. May be empty if
	// the implementation cannot meaningfully describe the difference.
	Diff(desired, actual any) string
}

// WatcherManager defines the interface for registering and unregistering
// resources with the external watcher. The reconciler calls these methods
// during its Reconcile loop.
type WatcherManager interface {
	// Register starts watching the external state for the given resource.
	// If the resource is already registered, its configuration is updated.
	// Goroutine-safe.
	Register(key types.NamespacedName, config ResourceConfig)

	// Unregister stops watching the external state for the given resource.
	// No-op if the key is not registered.
	Unregister(key types.NamespacedName)

	// IsRegistered returns whether a resource is currently being watched.
	IsRegistered(key types.NamespacedName) bool
}

// ResourceConfig holds per-resource configuration for the watcher.
type ResourceConfig struct {
	// PollInterval overrides the global default poll interval for this
	// specific resource. If zero, the global default is used. A value below
	// one millisecond is an error: the watcher logs it and uses the default.
	// Use metav1.Duration in your CRD. A time.Duration field reads 30 as 30
	// nanoseconds. Also add a validation pattern to the field: one value that
	// Go cannot parse, such as "30" or "1d", stops the informer for all CRs
	// of the kind. See docs/example-implementation.md for the pattern.
	PollInterval time.Duration

	// ResourceKey is the external resource identifier passed to
	// ResourceStateFetcher.FetchExternalResource. Its type depends on
	// the external API — for example, a string instance ID for AWS EC2,
	// an ARN, a numeric ID, or a composite struct.
	ResourceKey any
}
