package watcher

import (
	"context"
	"errors"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-logr/logr"
	"github.com/go-logr/logr/funcr"
	"github.com/prometheus/client_golang/prometheus"
	io_prometheus_client "github.com/prometheus/client_model/go"
	"k8s.io/apimachinery/pkg/types"
)

func newTestMetrics(t *testing.T) (*metricsCollector, *prometheus.Registry) {
	t.Helper()
	reg := prometheus.NewRegistry()
	vecs := newMetricsVecs(reg)
	m := newMetricsCollectorWithVecs("test-controller", vecs)
	return m, reg
}

func getCounterValue(t *testing.T, reg *prometheus.Registry, name string, labels map[string]string) float64 {
	t.Helper()
	families, err := reg.Gather()
	if err != nil {
		t.Fatalf("failed to gather metrics: %v", err)
	}
	for _, f := range families {
		if f.GetName() != name {
			continue
		}
		for _, m := range f.GetMetric() {
			if matchLabels(m.GetLabel(), labels) {
				return m.GetCounter().GetValue()
			}
		}
	}
	return 0
}

func getGaugeValue(t *testing.T, reg *prometheus.Registry, name string, labels map[string]string) float64 {
	t.Helper()
	families, err := reg.Gather()
	if err != nil {
		t.Fatalf("failed to gather metrics: %v", err)
	}
	for _, f := range families {
		if f.GetName() != name {
			continue
		}
		for _, m := range f.GetMetric() {
			if matchLabels(m.GetLabel(), labels) {
				return m.GetGauge().GetValue()
			}
		}
	}
	return 0
}

func getHistogramCount(t *testing.T, reg *prometheus.Registry, name string, labels map[string]string) uint64 {
	t.Helper()
	families, err := reg.Gather()
	if err != nil {
		t.Fatalf("failed to gather metrics: %v", err)
	}
	for _, f := range families {
		if f.GetName() != name {
			continue
		}
		for _, m := range f.GetMetric() {
			if matchLabels(m.GetLabel(), labels) {
				return m.GetHistogram().GetSampleCount()
			}
		}
	}
	return 0
}

func matchLabels(pairs []*io_prometheus_client.LabelPair, expected map[string]string) bool {
	if len(pairs) != len(expected) {
		return false
	}
	for _, p := range pairs {
		v, ok := expected[p.GetName()]
		if !ok || v != p.GetValue() {
			return false
		}
	}
	return true
}

func TestNilMetricsCollector_NoPanic(t *testing.T) {
	var m *metricsCollector
	// All nil-receiver methods should be no-ops.
	m.incPollTotal("ns", "name", "success")
	m.observeFetchDuration("ns", "name", time.Second)
	m.incFetchExternalErrors("ns", "name")
	m.incDriftDetected("ns", "name")
	m.incRegisteredResources()
	m.decRegisteredResources()
	m.resetRegisteredResources()
}

func TestMetrics_PollSuccessIncrementsCounter(t *testing.T) {
	m, reg := newTestMetrics(t)
	fetcher := &testFetcher{}
	fetcher.setDesiredState("state")
	fetcher.setResourceState("state") // no drift
	key := types.NamespacedName{Namespace: "default", Name: "test-poll"}

	rw := newResourceWatcher(key, "rk", 1*time.Hour, 0, fetcher, NewDeepEqualComparator(), logr.Discard(), m)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	rw.poll(ctx)

	labels := map[string]string{"controller": "test-controller", "namespace": "default", "name": "test-poll", "result": "success"}
	if v := getCounterValue(t, reg, "kube_external_watcher_poll_total", labels); v != 1 {
		t.Errorf("expected poll_total{success}=1, got %v", v)
	}
}

func TestMetrics_PollErrorIncrementsCounter(t *testing.T) {
	m, reg := newTestMetrics(t)
	fetcher := &testFetcher{desiredErr: errors.New("fail")}
	key := types.NamespacedName{Namespace: "default", Name: "test-err"}

	rw := newResourceWatcher(key, "rk", 1*time.Hour, 0, fetcher, NewDeepEqualComparator(), logr.Discard(), m)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	rw.poll(ctx)

	labels := map[string]string{"controller": "test-controller", "namespace": "default", "name": "test-err", "result": "error"}
	if v := getCounterValue(t, reg, "kube_external_watcher_poll_total", labels); v != 1 {
		t.Errorf("expected poll_total{error}=1, got %v", v)
	}
}

func TestMetrics_FetchExternalErrorIncrementsCounter(t *testing.T) {
	m, reg := newTestMetrics(t)
	fetcher := &testFetcher{resourceErr: errors.New("api fail")}
	fetcher.setDesiredState("desired")
	key := types.NamespacedName{Namespace: "default", Name: "test-fetch-err"}

	rw := newResourceWatcher(key, "rk", 1*time.Hour, 0, fetcher, NewDeepEqualComparator(), logr.Discard(), m)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	rw.poll(ctx)

	labels := map[string]string{"controller": "test-controller", "namespace": "default", "name": "test-fetch-err"}
	if v := getCounterValue(t, reg, "kube_external_watcher_fetch_external_errors_total", labels); v != 1 {
		t.Errorf("expected fetch_external_errors=1, got %v", v)
	}

	pollLabels := map[string]string{"controller": "test-controller", "namespace": "default", "name": "test-fetch-err", "result": "error"}
	if v := getCounterValue(t, reg, "kube_external_watcher_poll_total", pollLabels); v != 1 {
		t.Errorf("expected poll_total{error}=1, got %v", v)
	}
}

func TestMetrics_NotFoundCountsAsDriftNotError(t *testing.T) {
	m, reg := newTestMetrics(t)
	fetcher := &testFetcher{resourceErr: ErrExternalResourceNotFound}
	fetcher.setDesiredState("desired")
	key := types.NamespacedName{Namespace: "default", Name: "test-not-found"}

	rw := newResourceWatcher(key, "rk", 1*time.Hour, 0, fetcher, NewDeepEqualComparator(), logr.Discard(), m)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	rw.poll(ctx)

	labels := map[string]string{"controller": "test-controller", "namespace": "default", "name": "test-not-found"}
	if v := getCounterValue(t, reg, "kube_external_watcher_drift_detected_total", labels); v != 1 {
		t.Errorf("expected drift_detected=1, got %v", v)
	}
	if v := getCounterValue(t, reg, "kube_external_watcher_fetch_external_errors_total", labels); v != 0 {
		t.Errorf("expected fetch_external_errors=0, got %v", v)
	}

	pollLabels := map[string]string{"controller": "test-controller", "namespace": "default", "name": "test-not-found", "result": "not_found"}
	if v := getCounterValue(t, reg, "kube_external_watcher_poll_total", pollLabels); v != 1 {
		t.Errorf("expected poll_total{not_found}=1, got %v", v)
	}
}

func TestMetrics_FetchDurationRecorded(t *testing.T) {
	m, reg := newTestMetrics(t)
	fetcher := &testFetcher{}
	fetcher.setDesiredState("state")
	fetcher.setResourceState("state")
	key := types.NamespacedName{Namespace: "default", Name: "test-duration"}

	rw := newResourceWatcher(key, "rk", 1*time.Hour, 0, fetcher, NewDeepEqualComparator(), logr.Discard(), m)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	rw.poll(ctx)

	labels := map[string]string{"controller": "test-controller", "namespace": "default", "name": "test-duration"}
	if c := getHistogramCount(t, reg, "kube_external_watcher_fetch_external_duration_seconds", labels); c != 1 {
		t.Errorf("expected histogram sample count=1, got %v", c)
	}
}

func TestMetrics_DriftDetectedIncrementsCounter(t *testing.T) {
	m, reg := newTestMetrics(t)
	fetcher := &testFetcher{}
	fetcher.setDesiredState("desired")
	fetcher.setResourceState("different")
	key := types.NamespacedName{Namespace: "default", Name: "test-drift"}

	rw := newResourceWatcher(key, "rk", 1*time.Hour, 0, fetcher, NewDeepEqualComparator(), logr.Discard(), m)
	rw.queue = newTestRequestQueue()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	rw.poll(ctx)

	labels := map[string]string{"controller": "test-controller", "namespace": "default", "name": "test-drift"}
	if v := getCounterValue(t, reg, "kube_external_watcher_drift_detected_total", labels); v != 1 {
		t.Errorf("expected drift_detected=1, got %v", v)
	}
}

func TestMetrics_RegisteredResourcesGauge(t *testing.T) {
	m, reg := newTestMetrics(t)

	labels := map[string]string{"controller": "test-controller"}

	m.incRegisteredResources()
	m.incRegisteredResources()
	if v := getGaugeValue(t, reg, "kube_external_watcher_registered_resources", labels); v != 2 {
		t.Errorf("expected registered_resources=2, got %v", v)
	}

	m.decRegisteredResources()
	if v := getGaugeValue(t, reg, "kube_external_watcher_registered_resources", labels); v != 1 {
		t.Errorf("expected registered_resources=1, got %v", v)
	}

	m.resetRegisteredResources()
	if v := getGaugeValue(t, reg, "kube_external_watcher_registered_resources", labels); v != 0 {
		t.Errorf("expected registered_resources=0, got %v", v)
	}
}

// A CRD field of type time.Duration reads 30 as 30 nanoseconds. That must not
// turn into millions of calls to the external API.
func TestPollInterval_TooShortUsesDefault(t *testing.T) {
	tests := []struct {
		name               string
		global, own, wants time.Duration
	}{
		{"own interval in nanoseconds", time.Minute, 30, time.Minute},
		{"negative own interval", time.Minute, -time.Second, time.Minute},
		{"default in nanoseconds", 30, 0, DefaultPollInterval},
		{"shortest valid interval", time.Minute, time.Millisecond, time.Millisecond},
		{"not set", time.Minute, 0, time.Minute},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := NewExternalWatcher(&testFetcher{}, WithDefaultPollInterval(tt.global))
			key := types.NamespacedName{Namespace: "default", Name: "x"}
			for range 2 { // the first call registers, the second one updates
				w.Register(key, ResourceConfig{ResourceKey: "rk", PollInterval: tt.own})
				if got := w.watchers[key].currentPollInterval(); got != tt.wants {
					t.Errorf("poll interval = %v, want %v", got, tt.wants)
				}
			}
		})
	}
}

// Reconcilers call Register each time. One wrong value must not log an error
// on each reconcile, and one wrong default must not log it for each resource.
func TestPollInterval_TooShortIsLoggedOnce(t *testing.T) {
	const own, global = "\"poll interval is too short", "\"default poll interval is too short"
	tests := []struct {
		name      string
		global    time.Duration
		intervals []time.Duration // one Register call each, for two resources
		want      map[string]int
	}{
		{"same value again", time.Minute, []time.Duration{30, 30, 30}, map[string]int{own: 2}},
		{"negative value", time.Minute, []time.Duration{-1, -1}, map[string]int{own: 2}},
		{"other wrong value", time.Minute, []time.Duration{30, 60, 60}, map[string]int{own: 4}},
		{"wrong after the default", time.Minute, []time.Duration{0, 30, 30}, map[string]int{own: 2}},
		{"wrong again after a fix", time.Minute, []time.Duration{30, time.Hour, 30}, map[string]int{own: 4}},
		{"wrong default", 30, []time.Duration{0, 0, 0}, map[string]int{global: 1}},
		{"valid values", time.Minute, []time.Duration{0, time.Hour, 0}, map[string]int{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var logs []string
			logger := funcr.New(func(_, args string) { logs = append(logs, args) }, funcr.Options{})
			w := NewExternalWatcher(&testFetcher{}, WithLogger(logger), WithDefaultPollInterval(tt.global))
			for _, interval := range tt.intervals {
				for _, name := range []string{"a", "b"} {
					w.Register(types.NamespacedName{Namespace: "default", Name: name},
						ResourceConfig{ResourceKey: "rk", PollInterval: interval})
				}
			}
			q := newTestRequestQueue()
			defer q.ShutDown()
			ctx, cancel := context.WithCancel(t.Context())
			cancel() // Start must check the default, but no poll is needed
			if err := w.Start(ctx, q); err != nil {
				t.Fatal(err)
			}
			for _, msg := range []string{own, global} {
				got := 0
				for _, l := range logs {
					if strings.Contains(l, msg) {
						got++
					}
				}
				if got != tt.want[msg] {
					t.Errorf("logged %s %d times, want %d: %v", msg, got, tt.want[msg], logs)
				}
			}
		})
	}
}

// Series of removed resources must go away, or they pile up until a restart.
// But they must stay long enough for Prometheus to read the last values.
func TestMetrics_SeriesExpireAfterUnregister(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, series := startMetricsTest(t, func(any) (any, error) { return "different", nil })
		gone := types.NamespacedName{Namespace: "default", Name: "gone"}
		kept := types.NamespacedName{Namespace: "default", Name: "kept"}
		w.Register(gone, ResourceConfig{ResourceKey: "rk"})
		w.Register(kept, ResourceConfig{ResourceKey: "rk"})
		synctest.Wait()

		w.Unregister(gone)
		time.Sleep(metricsRetention - time.Second)
		if series("gone") == 0 {
			t.Error("the series are gone before Prometheus had time to read them")
		}
		time.Sleep(2 * time.Second)
		if got := series("gone"); got != 0 {
			t.Errorf("%d series left for the unregistered resource, want 0", got)
		}
		if series("kept") == 0 {
			t.Error("expected the series of the other resource to stay")
		}
	})
}

// A resource that comes back keeps its counters, and a second removal gets the
// full time again.
func TestMetrics_RegisterAgainKeepsSeries(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, series := startMetricsTest(t, func(any) (any, error) {
			time.Sleep(time.Second)
			return "different", nil
		})
		key := types.NamespacedName{Namespace: "default", Name: "back"}
		w.Register(key, ResourceConfig{ResourceKey: "rk"})
		synctest.Wait()

		w.Unregister(key) // its poll still runs and ends after the next line
		w.Register(key, ResourceConfig{ResourceKey: "rk"})
		time.Sleep(metricsRetention + time.Minute)
		if series("back") == 0 {
			t.Fatal("the old poll deleted the series of a registered resource")
		}

		w.Unregister(key)
		time.Sleep(metricsRetention / 2)
		w.Register(key, ResourceConfig{ResourceKey: "rk"})
		time.Sleep(metricsRetention)
		if series("back") == 0 {
			t.Fatal("the removal deleted the series of a resource that came back")
		}

		w.Unregister(key)
		time.Sleep(metricsRetention / 2)
		w.Register(key, ResourceConfig{ResourceKey: "rk"})
		time.Sleep(metricsRetention / 4)
		w.Unregister(key)

		time.Sleep(metricsRetention / 2) // the first removal is due by now
		if series("back") == 0 {
			t.Error("the first removal deleted the series too early")
		}
		time.Sleep(metricsRetention)
		if got := series("back"); got != 0 {
			t.Errorf("%d series left after the second removal, want 0", got)
		}
	})
}

// A fetcher can ignore its context and return long after Unregister. That poll
// must not bring the series back for good.
func TestMetrics_SlowPollDoesNotRecreateSeries(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, series := startMetricsTest(t, func(any) (any, error) {
			time.Sleep(2 * metricsRetention)
			return "different", nil
		})
		key := types.NamespacedName{Namespace: "default", Name: "slow"}
		w.Register(key, ResourceConfig{ResourceKey: "rk"})
		synctest.Wait()

		w.Unregister(key)
		time.Sleep(2*metricsRetention + time.Second)
		if series("slow") == 0 {
			t.Fatal("expected the slow poll to have written metrics")
		}
		time.Sleep(metricsRetention)
		if got := series("slow"); got != 0 {
			t.Errorf("%d series left after the slow poll, want 0", got)
		}
	})
}

// startMetricsTest starts a watcher with metrics and a long poll interval. The
// returned func counts the series of one resource. Call it in a synctest
// bubble: it stops the watcher before the bubble ends.
func startMetricsTest(t *testing.T, fetch func(any) (any, error)) (*ExternalWatcher, func(name string) int) {
	t.Helper()
	fetcher := &testFetcher{fetchFn: fetch}
	fetcher.setDesiredState("desired")
	m, reg := newTestMetrics(t)
	w := NewExternalWatcher(fetcher, WithDefaultPollInterval(24*time.Hour), WithPollJitter(0))
	w.metrics = m
	q := newTestRequestQueue()
	t.Cleanup(q.ShutDown)
	if err := w.Start(t.Context(), q); err != nil {
		t.Fatal(err)
	}
	return w, func(name string) (n int) {
		families, err := reg.Gather()
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range families {
			for _, metric := range f.GetMetric() {
				for _, l := range metric.GetLabel() {
					if l.GetName() == "name" && l.GetValue() == name {
						n++
					}
				}
			}
		}
		return n
	}
}
