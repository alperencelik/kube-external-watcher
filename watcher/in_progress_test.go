package watcher

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-logr/logr"
	"github.com/go-logr/logr/funcr"
)

func TestInProgress_Poll(t *testing.T) {
	wrapped := fmt.Errorf("resizing: %w", ErrInProgress)
	gone := fmt.Errorf("id 1: %w", ErrExternalResourceNotFound)
	outage := errors.New("outage")
	for _, tt := range []struct {
		name                      string
		desired, fetch, transform error
		nothingToCompare          bool // GetDesiredState returns nil, nil
		result                    string
		status, logs              int64
		drift                     bool // the poll reports drift
		cleared                   bool // the poll clears LastDrift
	}{
		{name: "desired state", desired: wrapped, result: "in_progress", status: 1},
		{name: "desired state is nil", nothingToCompare: true, desired: wrapped, result: "in_progress", status: 1},
		{name: "fetch", fetch: wrapped, result: "in_progress"},
		{name: "transform", transform: wrapped, result: "in_progress", status: 1},
		{name: "desired state, resource gone", desired: wrapped, fetch: gone, result: "in_progress"},
		{name: "desired state, fetch in progress", desired: wrapped, fetch: wrapped, result: "in_progress"},
		{name: "desired state, fetch fails", desired: wrapped, fetch: outage, result: "error", logs: 1},
		{name: "fetch, in progress and gone", fetch: errors.Join(gone, wrapped), result: "in_progress"},
		{name: "nil desired state, fetch in progress", nothingToCompare: true, fetch: wrapped, result: "in_progress"},
		{name: "nil desired state", nothingToCompare: true, transform: wrapped, result: "success", status: 1, cleared: true},
		{name: "resource gone", fetch: gone, result: "not_found", drift: true},
		{name: "no error", result: "success", status: 1, drift: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := &testFetcherWithStatusUpdater{}
			f.desiredState, f.desiredErr = "new", tt.desired
			if tt.nothingToCompare {
				f.desiredState = nil
			}
			f.resourceState, f.resourceErr = "old", tt.fetch
			f.transformFn = func(raw any) (any, error) { return raw, tt.transform }
			var logs, lookups atomic.Int64
			logger := funcr.New(func(_, _ string) { logs.Add(1) }, funcr.Options{})
			m, reg := newTestMetrics(t)
			rw := newResourceWatcher(pollNowKey, "id", time.Hour, 0, f, NewDeepEqualComparator(), logger, m)
			rw.queue = newTestRequestQueue()
			defer rw.queue.ShutDown()
			rw.resolveKey = func(context.Context) (any, error) { lookups.Add(1); return "id", nil }
			before := DriftInfo{Key: pollNowKey, Diff: "earlier drift"}
			rw.setLastDrift(before)

			rw.poll(t.Context())

			labels := map[string]string{"controller": "test-controller", "namespace": "default", "name": "x", "result": tt.result}
			if n := getCounterValue(t, reg, "kube_external_watcher_poll_total", labels); n != 1 {
				t.Errorf("poll_total{result=%q} = %v, want 1", tt.result, n)
			}
			var fetchErrors float64
			if tt.fetch == outage {
				fetchErrors = 1
			}
			delete(labels, "result")
			if n := getCounterValue(t, reg, "kube_external_watcher_fetch_external_errors_total", labels); n != fetchErrors {
				t.Errorf("fetch_external_errors_total = %v, want %v", n, fetchErrors)
			}
			labels["result"] = "error"
			if n := getCounterValue(t, reg, "kube_external_watcher_poll_total", labels); tt.result != "error" && n != 0 {
				t.Errorf("poll_total{result=\"error\"} = %v, want 0", n)
			}
			if n := f.statusCalls.Load(); n != tt.status {
				t.Errorf("%d status updates, want %d", n, tt.status)
			}
			if n := logs.Load(); n != tt.logs {
				t.Errorf("%d error logs, want %d", n, tt.logs)
			}
			if tt.result == "in_progress" && lookups.Load() != 0 {
				t.Error("the poll looked up the ID, want no handling of a missing resource")
			}
			if got := rw.queue.Len() == 1; got != tt.drift {
				t.Errorf("reconcile enqueued = %v, want %v", got, tt.drift)
			}
			d, ok := rw.getLastDrift()
			if ok == tt.cleared {
				t.Errorf("LastDrift exists = %v, want %v", ok, !tt.cleared)
			}
			if ok && (d == before) == tt.drift {
				t.Errorf("LastDrift = %v, want the earlier drift: %v", d, !tt.drift)
			}
		})
	}
}

// A poll that finds the resource proves that an old not-found is wrong. A
// reconciler that still sees it can create the resource again.
func TestInProgress_ClearsOldNotFound(t *testing.T) {
	for _, tt := range []struct {
		name                      string
		desired, fetch, transform error
		reason                    DriftReason
		cleared                   bool
	}{
		{name: "desired state", desired: ErrInProgress, reason: DriftReasonNotFound, cleared: true},
		{name: "fetch", fetch: ErrInProgress, reason: DriftReasonNotFound, cleared: true},
		{name: "transform", transform: ErrInProgress, reason: DriftReasonNotFound, cleared: true},
		{name: "still gone", desired: ErrInProgress, fetch: ErrExternalResourceNotFound, reason: DriftReasonNotFound},
		{name: "outage", desired: ErrInProgress, fetch: errors.New("outage"), reason: DriftReasonNotFound},
		{name: "other drift", desired: ErrInProgress, reason: DriftReasonStateMismatch},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := sameState()
			f.desiredErr, f.resourceErr = tt.desired, tt.fetch
			f.transformFn = func(raw any) (any, error) { return raw, tt.transform }
			rw := newResourceWatcher(pollNowKey, "id", time.Hour, 0, f, NewDeepEqualComparator(), logr.Discard(), nil)
			rw.setLastDrift(DriftInfo{Key: pollNowKey, Reason: tt.reason})

			rw.poll(t.Context())

			if _, ok := rw.getLastDrift(); ok == tt.cleared {
				t.Errorf("LastDrift exists = %v, want %v", ok, !tt.cleared)
			}
		})
	}
}

// Issue 25: a change takes 5 minutes. At its end the reconciler writes the
// status and calls PollNow, and the cache shows the status some time later.
func TestInProgress_LongChange(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := sameState()
		w, q, _ := startPollNowTest(t, f, nil)
		set := func(desired, external string, err error) {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.desiredState, f.resourceState, f.desiredErr = desired, external, err
		}
		set("small", "drifted", nil)
		w.Register(pollNowKey, ResourceConfig{})
		time.Sleep(5 * time.Second)
		if q.Len() != 1 {
			t.Fatalf("%d reconciles for real drift, want 1", q.Len())
		}
		req, _ := q.Get()
		q.Done(req)

		set("large", "small", ErrInProgress)
		time.Sleep(5 * time.Minute)
		if q.Len() != 0 {
			t.Error("the change was reported as drift")
		}
		if _, ok := w.LastDrift(pollNowKey); !ok {
			t.Error("LastDrift was cleared without a comparison")
		}

		w.PollNow(pollNowKey)
		time.AfterFunc(900*time.Millisecond, func() { set("large", "large", nil) }) // the cache lags
		time.Sleep(2*pollNowDelay + 100*time.Millisecond)
		if d, ok := w.LastDrift(pollNowKey); ok {
			t.Errorf("LastDrift = %v 2s after the change, want none", d)
		}
	})
}

// A resource that is really gone is reported after the change.
func TestInProgress_MissingResourceIsReportedLater(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := sameState()
		f.desiredErr, f.resourceErr = ErrInProgress, ErrExternalResourceNotFound
		w, q, _ := startPollNowTest(t, f, nil)
		w.Register(pollNowKey, ResourceConfig{})
		time.Sleep(5 * time.Minute)
		if q.Len() != 0 {
			t.Error("a missing resource was reported during the change")
		}
		f.mu.Lock()
		f.desiredErr = nil
		f.mu.Unlock()
		w.PollNow(pollNowKey)
		time.Sleep(2*pollNowDelay + 100*time.Millisecond)
		if d, _ := w.LastDrift(pollNowKey); d.Reason != DriftReasonNotFound || q.Len() != 1 {
			t.Errorf("LastDrift = %v and %d reconciles after the change, want NotFound and 1", d, q.Len())
		}
	})
}
