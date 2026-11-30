package trigger

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	faberv1alpha1 "github.com/faberops/faber/api/v1alpha1"
	"github.com/faberops/faber/internal/store"
	pkgtrigger "github.com/faberops/faber/pkg/trigger"
)

func writeTriggerTestResp(t *testing.T, w http.ResponseWriter, body string) {
	t.Helper()
	if _, err := io.WriteString(w, body); err != nil {
		t.Errorf("write test response: %v", err)
	}
}

func TestCuratedSignaturePacks(t *testing.T) {
	t.Parallel()

	cases := []struct {
		pack    string
		matches []string
		noMatch string
	}{
		{
			pack: SignaturePackDBPoolExhausted,
			matches: []string{
				"ERROR: SQLSTATE 53300 remaining connection slots are reserved",
				"FATAL: SQLSTATE 08006 connection failure",
				"connection pool exhausted while acquiring handle",
				"pq: sorry, too many clients already",
				"HikariPool-1 - Connection is not available, request timed out after 30000ms (timeout)",
				"pgxpool: acquire timeout waiting for connection",
			},
			noMatch: "GET /healthz 200 OK",
		},
		{
			pack: SignaturePackTLSCertExpiredInMemory,
			matches: []string{
				"tls handshake error: x509: certificate has expired or is not yet valid",
				"remote error: tls: bad certificate",
				"handshake failed with SSL_ERROR_EXPIRED_CERT",
			},
			noMatch: "TLS 1.3 handshake succeeded",
		},
		{
			pack: SignaturePackRedisReadonlyFailover,
			matches: []string{
				"READONLY You can not write against a read only replica.",
				"READONLY You can not write against a read-only replica.",
				"CLUSTERDOWN Hash slot not served",
				"MASTERDOWN Link with MASTER is down",
			},
			noMatch: "PONG",
		},
		{
			pack: SignaturePackSoftOOMHeap,
			matches: []string{
				"FATAL ERROR: Reached heap limit Allocation failed - JavaScript heap out of memory",
				"Exception in thread main java.lang.OutOfMemoryError: Java heap space",
				"Traceback: MemoryError",
				"java.lang.OutOfMemoryError: GC overhead limit exceeded",
			},
			noMatch: "heap usage 42%",
		},
		{
			pack: SignaturePackDNSWedged,
			matches: []string{
				"dial tcp: lookup db.internal: no such host",
				"read udp 10.0.0.2:41234->10.96.0.10:53: i/o timeout",
				"socket.gaierror: [Errno -3] Temporary failure in name resolution",
				"getaddrinfo EAI_AGAIN api.example.com",
			},
			noMatch: "resolved db.internal in 2ms",
		},
	}

	if got := len(KnownSignaturePacks()); got != 5 {
		t.Fatalf("KnownSignaturePacks count = %d, want 5", got)
	}

	for _, tc := range cases {
		patterns, fragment, err := LookupSignaturePack(tc.pack)
		if err != nil {
			t.Fatalf("LookupSignaturePack(%q): %v", tc.pack, err)
		}
		if len(patterns) == 0 || fragment == "" {
			t.Fatalf("LookupSignaturePack(%q) returned empty patterns or fragment", tc.pack)
		}
		compiled, err := CompileSignaturePatterns(tc.pack, nil)
		if err != nil {
			t.Fatalf("CompileSignaturePatterns(%q): %v", tc.pack, err)
		}
		for _, sample := range tc.matches {
			if !matchesAnyPattern(sample, compiled) {
				t.Errorf("pack %q did not match expected line %q", tc.pack, sample)
			}
		}
		if matchesAnyPattern(tc.noMatch, compiled) {
			t.Errorf("pack %q unexpectedly matched benign line %q", tc.pack, tc.noMatch)
		}
	}

	if _, _, err := LookupSignaturePack("nonexistent-pack"); err == nil {
		t.Fatal("expected error for unknown signaturePack")
	}
}

func TestLogQueryManager_VictoriaLogsLokiAndHTTP(t *testing.T) {
	ctx := context.Background()
	scheme := newTriggerTestScheme(t)

	pol := &faberv1alpha1.MaintenancePolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "db-healer", Namespace: "faber"},
		Spec: faberv1alpha1.MaintenancePolicySpec{
			Triggers: []faberv1alpha1.TriggerSpec{{Name: "vl-db"}},
		},
	}
	authSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "log-auth", Namespace: "faber"},
		Data:       map[string][]byte{"token": []byte("vlogs-secret-token")},
	}
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(pol, authSecret).Build()

	var vlAuthHeader string
	var vlQueryParam string
	vlLines := []string{}
	vlServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/select/logsql/query" {
			http.NotFound(w, r)
			return
		}
		vlAuthHeader = r.Header.Get("Authorization")
		vlQueryParam = r.URL.Query().Get("query")
		w.Header().Set("Content-Type", "application/x-ndjson")
		for _, line := range vlLines {
			writeTriggerTestResp(t, w, line+"\n")
		}
	}))
	defer vlServer.Close()

	mgr, err := NewLogQueryManager(LogQueryManagerConfig{
		K8sClient: k8sClient,
		Now:       func() time.Time { return time.Date(2026, 11, 30, 18, 0, 0, 0, time.UTC) },
	})
	if err != nil {
		t.Fatalf("NewLogQueryManager: %v", err)
	}

	vlSpec := faberv1alpha1.LogQueryTrigger{
		Backend:       faberv1alpha1.LogQueryBackendVictoriaLogs,
		URL:           vlServer.URL,
		AuthSecretRef: &faberv1alpha1.SecretKeyRef{Name: "log-auth", Key: "token"},
		SignaturePack: SignaturePackDBPoolExhausted,
		Window:        &metav1.Duration{Duration: 5 * time.Minute},
		MinMatches:    2,
	}

	// Below minMatches (1 matching line + 1 non-matching line) -> $0 no run.
	vlLines = []string{
		`{"_msg":"SQLSTATE 53300 too many clients","_time":"2026-11-30T17:58:00Z"}`,
		`{"_msg":"healthy request","_time":"2026-11-30T17:58:01Z"}`,
	}
	run, created, err := mgr.PollOnce(ctx, "faber", "db-healer", "vl-db", vlSpec)
	if err != nil {
		t.Fatalf("VictoriaLogs PollOnce below threshold: %v", err)
	}
	if created || run != nil {
		t.Fatalf("expected no run below minMatches, got created=%v run=%v", created, run)
	}
	if vlAuthHeader != "Bearer vlogs-secret-token" {
		t.Fatalf("Authorization header = %q, want Bearer vlogs-secret-token", vlAuthHeader)
	}
	if !strings.Contains(vlQueryParam, "SQLSTATE 53300") {
		t.Fatalf("VictoriaLogs query param = %q, want signaturePack fragment", vlQueryParam)
	}

	// Meets minMatches (2 matching lines) -> creates RemediationRun.
	vlLines = []string{
		`{"_msg":"SQLSTATE 53300 too many clients","_time":"2026-11-30T17:58:00Z"}`,
		`{"_msg":"pgxpool acquire timeout after 5s","_time":"2026-11-30T17:59:00Z"}`,
	}
	run, created, err = mgr.PollOnce(ctx, "faber", "db-healer", "vl-db", vlSpec)
	if err != nil {
		t.Fatalf("VictoriaLogs PollOnce threshold met: %v", err)
	}
	if !created || run == nil {
		t.Fatal("expected RemediationRun when VictoriaLogs minMatches reached")
	}
	if run.Spec.TriggerSource != TriggerSourceLogQuery || run.Spec.TriggerOrigin != faberv1alpha1.TriggerOriginTrigger {
		t.Fatalf("unexpected trigger metadata: source=%q origin=%q", run.Spec.TriggerSource, run.Spec.TriggerOrigin)
	}
	if run.Spec.DedupeKey != "db-healer/db-pool-exhausted" {
		t.Fatalf("dedupeKey = %q, want db-healer/db-pool-exhausted", run.Spec.DedupeKey)
	}
	var payload map[string]any
	if err := json.Unmarshal(run.Spec.Input.Raw, &payload); err != nil {
		t.Fatalf("unmarshal run input: %v", err)
	}
	samples, ok := payload["samples"].([]any)
	if !ok || len(samples) != 2 {
		t.Fatalf("expected 2 sample lines in payload, got %+v", payload["samples"])
	}

	// Loki backend test.
	lokiServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/loki/api/v1/query_range" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		writeTriggerTestResp(t, w, `{
			"status": "success",
			"data": {
				"resultType": "streams",
				"result": [{
					"stream": {"app": "checkout", "namespace": "prod"},
					"values": [
						["1764525500000000000", "remote error: tls: bad certificate"],
						["1764525510000000000", "x509: certificate has expired"]
					]
				}]
			}
		}`)
	}))
	defer lokiServer.Close()

	lokiRun, lokiCreated, err := mgr.PollOnce(ctx, "faber", "db-healer", "loki-tls", faberv1alpha1.LogQueryTrigger{
		Backend:       faberv1alpha1.LogQueryBackendLoki,
		URL:           lokiServer.URL,
		Query:         `{app="checkout"}`,
		SignaturePack: SignaturePackTLSCertExpiredInMemory,
		MinMatches:    2,
	})
	if err != nil {
		t.Fatalf("Loki PollOnce: %v", err)
	}
	if !lokiCreated || lokiRun == nil {
		t.Fatal("expected RemediationRun from Loki trigger")
	}

	// Generic HTTP JSON log backend test.
	httpLogServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		writeTriggerTestResp(t, w, `{"logs":[{"message":"READONLY You can not write against a read only replica"},{"message":"OK"}]}`)
	}))
	defer httpLogServer.Close()

	httpRun, httpCreated, err := mgr.PollOnce(ctx, "faber", "db-healer", "http-redis", faberv1alpha1.LogQueryTrigger{
		Backend:       faberv1alpha1.LogQueryBackendHTTP,
		URL:           httpLogServer.URL,
		SignaturePack: SignaturePackRedisReadonlyFailover,
		MinMatches:    1,
	})
	if err != nil {
		t.Fatalf("HTTP logQuery PollOnce: %v", err)
	}
	if !httpCreated || httpRun == nil {
		t.Fatal("expected RemediationRun from HTTP logQuery trigger")
	}
}

type fakePodLogFetcher struct {
	mu           sync.Mutex
	logs         map[string]string
	fetchedPods  []string
	sinceSeconds int64
	limitBytes   int64
}

func (f *fakePodLogFetcher) FetchPodLogs(_ context.Context, namespace, podName, _ string, sinceSeconds int64, limitBytes int64) (io.ReadCloser, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	key := namespace + "/" + podName
	f.fetchedPods = append(f.fetchedPods, key)
	f.sinceSeconds = sinceSeconds
	f.limitBytes = limitBytes
	return io.NopCloser(strings.NewReader(f.logs[key])), nil
}

func TestPodLogManager_MaxPodsNamespaceRestrictionAndMatching(t *testing.T) {
	ctx := context.Background()
	scheme := newTriggerTestScheme(t)

	pol := &faberv1alpha1.MaintenancePolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "pod-healer", Namespace: "faber"},
	}

	controllerTrue := true
	objs := []client.Object{pol}
	logs := map[string]string{}
	for i := 1; i <= 5; i++ {
		name := fmt.Sprintf("api-7f8d9c-%d", i)
		objs = append(objs, &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: "apps",
				Labels:    map[string]string{"app": "api"},
				OwnerReferences: []metav1.OwnerReference{{
					Kind:       "ReplicaSet",
					Name:       "api-7f8d9c",
					Controller: &controllerTrue,
				}},
			},
		})
		logs["apps/"+name] = "INFO startup ok\nERROR: JavaScript heap out of memory\nERROR: JavaScript heap out of memory\n"
	}

	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).Build()
	fetcher := &fakePodLogFetcher{logs: logs}

	mgr, err := NewPodLogManager(PodLogManagerConfig{
		K8sClient:       k8sClient,
		LogFetcher:      fetcher,
		WatchNamespaces: []string{"apps", "faber"},
		Now:             func() time.Time { return time.Date(2026, 11, 30, 18, 0, 0, 0, time.UTC) },
	})
	if err != nil {
		t.Fatalf("NewPodLogManager: %v", err)
	}

	// Verify effective maxPods bounds: default 10, hard cap 50.
	if got := EffectivePodLogMaxPods(0); got != 10 {
		t.Fatalf("EffectivePodLogMaxPods(0) = %d, want 10", got)
	}
	if got := EffectivePodLogMaxPods(200); got != 50 {
		t.Fatalf("EffectivePodLogMaxPods(200) = %d, want 50", got)
	}

	// Unwatched namespace must return *NamespaceNotWatchedError.
	_, err = mgr.PollOnce(ctx, "faber", "pod-healer", "unwatched", faberv1alpha1.PodLogTrigger{
		Namespaces:    []string{"kube-system"},
		SignaturePack: SignaturePackSoftOOMHeap,
	})
	var nsErr *NamespaceNotWatchedError
	if !errors.As(err, &nsErr) {
		t.Fatalf("expected NamespaceNotWatchedError for unwatched namespace, got %v", err)
	}

	// Empty namespaces (all-namespaces) must also be rejected when WatchNamespaces is set.
	_, err = mgr.PollOnce(ctx, "faber", "pod-healer", "clusterwide", faberv1alpha1.PodLogTrigger{
		SignaturePack: SignaturePackSoftOOMHeap,
	})
	if !errors.As(err, &nsErr) {
		t.Fatalf("expected NamespaceNotWatchedError for empty namespaces, got %v", err)
	}

	// High minMatches threshold -> $0 no runs created, and maxPods=2 caps inspection to 2 pods.
	runs, err := mgr.PollOnce(ctx, "faber", "pod-healer", "heap-oom", faberv1alpha1.PodLogTrigger{
		Namespaces:    []string{"apps"},
		LabelSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "api"}},
		SignaturePack: SignaturePackSoftOOMHeap,
		Window:        &metav1.Duration{Duration: 3 * time.Minute},
		MinMatches:    10,
		MaxPods:       2,
	})
	if err != nil {
		t.Fatalf("PodLog PollOnce below minMatches: %v", err)
	}
	if len(runs) != 0 {
		t.Fatalf("expected 0 runs below minMatches, got %d", len(runs))
	}
	if len(fetcher.fetchedPods) != 2 {
		t.Fatalf("fetched %d pods, want maxPods cap 2 (%v)", len(fetcher.fetchedPods), fetcher.fetchedPods)
	}
	if fetcher.sinceSeconds != 180 {
		t.Fatalf("sinceSeconds = %d, want 180", fetcher.sinceSeconds)
	}

	// Threshold met (2 pods * 2 matches = 4 >= 3) -> emits 1 workload-aggregated RemediationRun.
	fetcher.fetchedPods = nil
	runs, err = mgr.PollOnce(ctx, "faber", "pod-healer", "heap-oom", faberv1alpha1.PodLogTrigger{
		Namespaces:    []string{"apps"},
		LabelSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "api"}},
		SignaturePack: SignaturePackSoftOOMHeap,
		Window:        &metav1.Duration{Duration: 3 * time.Minute},
		MinMatches:    3,
		MaxPods:       2,
	})
	if err != nil {
		t.Fatalf("PodLog PollOnce threshold met: %v", err)
	}
	if len(runs) != 1 {
		t.Fatalf("expected 1 RemediationRun, got %d", len(runs))
	}
	if runs[0].Spec.TriggerSource != TriggerSourcePodLog || runs[0].Spec.TriggerOrigin != faberv1alpha1.TriggerOriginTrigger {
		t.Fatalf("unexpected podLog run metadata: source=%q origin=%q", runs[0].Spec.TriggerSource, runs[0].Spec.TriggerOrigin)
	}
	if runs[0].Spec.DedupeKey != "Deployment/apps/api" {
		t.Fatalf("dedupeKey = %q, want Deployment/apps/api", runs[0].Spec.DedupeKey)
	}
}

func TestMetricQueryManager_PromQLAndForDuration(t *testing.T) {
	ctx := context.Background()
	scheme := newTriggerTestScheme(t)

	pol := &faberv1alpha1.MaintenancePolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "pvc-watcher", Namespace: "faber"},
	}
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(pol).Build()

	var currentVal atomic.Value
	currentVal.Store("0.50")

	promServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/query" {
			http.NotFound(w, r)
			return
		}
		v, ok := currentVal.Load().(string)
		if !ok {
			t.Errorf("currentVal type assertion failed")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		writeTriggerTestResp(t, w, fmt.Sprintf(`{"status":"success","data":{"resultType":"vector","result":[{"metric":{"pvc":"data-0"},"value":[1764525600,"%s"]}]}}`, v))
	}))
	defer promServer.Close()

	clock := time.Date(2026, 11, 30, 18, 0, 0, 0, time.UTC)
	mgr, err := NewMetricQueryManager(MetricQueryManagerConfig{
		K8sClient: k8sClient,
		Now:       func() time.Time { return clock },
	})
	if err != nil {
		t.Fatalf("NewMetricQueryManager: %v", err)
	}

	spec := faberv1alpha1.MetricQueryTrigger{
		URL:         promServer.URL,
		Query:       `kubelet_volume_stats_used_bytes / kubelet_volume_stats_capacity_bytes`,
		Condition:   `count > 0 && value > 0.85`,
		ForDuration: &metav1.Duration{Duration: 5 * time.Minute},
	}

	// 1. Healthy (0.50) -> no run.
	run, created, err := mgr.PollOnce(ctx, "faber", "pvc-watcher", "pvc-high", spec)
	if err != nil || created || run != nil {
		t.Fatalf("healthy poll: created=%v run=%v err=%v", created, run, err)
	}

	// 2. First breach at t=0 (0.92) -> starts forDuration timer, no run yet.
	currentVal.Store("0.92")
	run, created, err = mgr.PollOnce(ctx, "faber", "pvc-watcher", "pvc-high", spec)
	if err != nil || created || run != nil {
		t.Fatalf("initial breach poll: created=%v run=%v err=%v", created, run, err)
	}

	// 3. t+2m still breaching -> < 5m, no run yet.
	clock = clock.Add(2 * time.Minute)
	run, created, err = mgr.PollOnce(ctx, "faber", "pvc-watcher", "pvc-high", spec)
	if err != nil || created || run != nil {
		t.Fatalf("partial breach poll: created=%v run=%v err=%v", created, run, err)
	}

	// 4. t+3m recovers (0.40) -> clears breach timer.
	clock = clock.Add(1 * time.Minute)
	currentVal.Store("0.40")
	run, created, err = mgr.PollOnce(ctx, "faber", "pvc-watcher", "pvc-high", spec)
	if err != nil || created || run != nil {
		t.Fatalf("recovery poll: created=%v run=%v err=%v", created, run, err)
	}

	// 5. t+4m breaches again (0.95) -> fresh timer starts at t+4m.
	clock = clock.Add(1 * time.Minute)
	currentVal.Store("0.95")
	run, created, err = mgr.PollOnce(ctx, "faber", "pvc-watcher", "pvc-high", spec)
	if err != nil || created || run != nil {
		t.Fatalf("fresh breach poll: created=%v run=%v err=%v", created, run, err)
	}

	// 6. t+9m (5m sustained) -> fires RemediationRun!
	clock = clock.Add(5 * time.Minute)
	run, created, err = mgr.PollOnce(ctx, "faber", "pvc-watcher", "pvc-high", spec)
	if err != nil {
		t.Fatalf("sustained breach poll failed: %v", err)
	}
	if !created || run == nil {
		t.Fatal("expected RemediationRun after sustained forDuration breach")
	}
	if run.Spec.TriggerSource != TriggerSourceMetricQuery || run.Spec.TriggerOrigin != faberv1alpha1.TriggerOriginTrigger {
		t.Fatalf("unexpected metricQuery metadata: source=%q origin=%q", run.Spec.TriggerSource, run.Spec.TriggerOrigin)
	}

	// 7. t+10m still breaching in same episode -> does not re-fire.
	clock = clock.Add(1 * time.Minute)
	run, created, err = mgr.PollOnce(ctx, "faber", "pvc-watcher", "pvc-high", spec)
	if err != nil || created || run != nil {
		t.Fatalf("expected no duplicate fire in same breach episode: created=%v run=%v err=%v", created, run, err)
	}
}

func TestHTTPPollManager_ETag304CursorPersistenceAndSSRF(t *testing.T) {
	ctx := context.Background()
	scheme := newTriggerTestScheme(t)

	pol := &faberv1alpha1.MaintenancePolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "cve-watcher", Namespace: "faber"},
	}
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(pol).Build()

	st, err := store.OpenSQLite(ctx, store.SQLiteOptions{Path: filepath.Join(t.TempDir(), "poll.db")})
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	t.Cleanup(func() {
		if closeErr := st.Close(); closeErr != nil {
			t.Errorf("close store: %v", closeErr)
		}
	})

	var mu sync.Mutex
	etag := `"v1"`
	feedJSON := `{"advisories":[{"id":"CVE-2026-0002","severity":"critical","pkg":"nginx"},{"id":"CVE-2026-0001","severity":"low","pkg":"curl"}]}`
	notModifiedCount := 0

	feedServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		curETag := etag
		curBody := feedJSON
		mu.Unlock()

		if r.Header.Get("If-None-Match") == curETag {
			mu.Lock()
			notModifiedCount++
			mu.Unlock()
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", curETag)
		w.Header().Set("Content-Type", "application/json")
		writeTriggerTestResp(t, w, curBody)
	}))
	defer feedServer.Close()

	// Default production manager blocks private loopback addresses (SSRF protection).
	prodMgr, err := NewHTTPPollManager(HTTPPollManagerConfig{
		K8sClient: k8sClient,
		Store:     st,
	})
	if err != nil {
		t.Fatalf("NewHTTPPollManager prod: %v", err)
	}
	if _, err := prodMgr.PollOnce(ctx, "faber", "cve-watcher", "feed", faberv1alpha1.HTTPPollTrigger{
		URL: feedServer.URL,
	}); !errors.Is(err, ErrPollSchemeNotAllowed) {
		t.Fatalf("expected ErrPollSchemeNotAllowed for plain http in prod mode, got %v", err)
	}
	if _, err := prodMgr.PollOnce(ctx, "faber", "cve-watcher", "feed", faberv1alpha1.HTTPPollTrigger{
		URL: "https://127.0.0.1:1/advisories.json",
	}); !errors.Is(err, ErrPollPrivateNetworkBlocked) {
		t.Fatalf("expected ErrPollPrivateNetworkBlocked for loopback in prod mode, got %v", err)
	}

	// Test manager with AllowPrivateNetworksForTesting enabled for httptest.
	clock := time.Date(2026, 11, 30, 18, 0, 0, 0, time.UTC)
	mgr, err := NewHTTPPollManager(HTTPPollManagerConfig{
		K8sClient:                      k8sClient,
		Store:                          st,
		AllowPrivateNetworksForTesting: true,
		Now:                            func() time.Time { return clock },
	})
	if err != nil {
		t.Fatalf("NewHTTPPollManager test: %v", err)
	}

	spec := faberv1alpha1.HTTPPollTrigger{
		URL:       feedServer.URL,
		CursorKey: "id",
		Filter:    `item.severity == "critical"`,
	}

	// Poll 1: 2 items in feed, only CVE-2026-0002 matches filter -> 1 run, cursor & ETag persisted.
	runs, err := mgr.PollOnce(ctx, "faber", "cve-watcher", "feed", spec)
	if err != nil {
		t.Fatalf("PollOnce 1: %v", err)
	}
	if len(runs) != 1 {
		t.Fatalf("PollOnce 1 created %d runs, want 1", len(runs))
	}
	if runs[0].Spec.TriggerSource != TriggerSourceHTTPPoll || runs[0].Spec.TriggerOrigin != faberv1alpha1.TriggerOriginTrigger {
		t.Fatalf("unexpected httpPoll metadata: source=%q origin=%q", runs[0].Spec.TriggerSource, runs[0].Spec.TriggerOrigin)
	}
	if runs[0].Spec.DedupeKey != "cve-watcher/feed/CVE-2026-0002" {
		t.Fatalf("dedupeKey = %q, want cve-watcher/feed/CVE-2026-0002", runs[0].Spec.DedupeKey)
	}

	cur, err := st.GetTriggerCursor(ctx, HTTPPollCursorStorageKey("faber", "cve-watcher", "feed"))
	if err != nil || cur == nil {
		t.Fatalf("expected persisted cursor, cur=%+v err=%v", cur, err)
	}
	if cur.Cursor != "CVE-2026-0002" || cur.ETag != `"v1"` {
		t.Fatalf("unexpected saved cursor: %+v", cur)
	}

	// Poll 2: server returns 304 Not Modified -> 0 runs at $0.00.
	clock = clock.Add(5 * time.Minute)
	runs, err = mgr.PollOnce(ctx, "faber", "cve-watcher", "feed", spec)
	if err != nil {
		t.Fatalf("PollOnce 2 (304): %v", err)
	}
	if len(runs) != 0 {
		t.Fatalf("expected 0 runs on 304, got %d", len(runs))
	}
	if notModifiedCount != 1 {
		t.Fatalf("notModifiedCount = %d, want 1", notModifiedCount)
	}

	// Poll 3: new critical item prepended with new ETag -> only CVE-2026-0003 triggers.
	mu.Lock()
	etag = `"v2"`
	feedJSON = `{"advisories":[{"id":"CVE-2026-0003","severity":"critical","pkg":"envoy"},{"id":"CVE-2026-0002","severity":"critical","pkg":"nginx"}]}`
	mu.Unlock()

	clock = clock.Add(5 * time.Minute)
	runs, err = mgr.PollOnce(ctx, "faber", "cve-watcher", "feed", spec)
	if err != nil {
		t.Fatalf("PollOnce 3 (new item): %v", err)
	}
	if len(runs) != 1 {
		t.Fatalf("PollOnce 3 created %d runs, want 1", len(runs))
	}
	if runs[0].Spec.DedupeKey != "cve-watcher/feed/CVE-2026-0003" {
		t.Fatalf("PollOnce 3 dedupeKey = %q, want cve-watcher/feed/CVE-2026-0003", runs[0].Spec.DedupeKey)
	}

	cur2, err := st.GetTriggerCursor(ctx, HTTPPollCursorStorageKey("faber", "cve-watcher", "feed"))
	if err != nil || cur2 == nil || cur2.Cursor != "CVE-2026-0003" || cur2.ETag != `"v2"` {
		t.Fatalf("unexpected updated cursor: %+v (err=%v)", cur2, err)
	}
}

func TestWebhookHandler_AppIncidentCloudEventPropagation(t *testing.T) {
	ctx := context.Background()
	scheme := newTriggerTestScheme(t)

	pol := &faberv1alpha1.MaintenancePolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "billing-healer", Namespace: "faber"},
		Spec: faberv1alpha1.MaintenancePolicySpec{
			Triggers: []faberv1alpha1.TriggerSpec{{
				Name: "app-incidents",
				Webhook: &faberv1alpha1.WebhookTrigger{
					Path:          "/app-incidents",
					CloudEvent:    true,
					AuthSecretRef: &faberv1alpha1.SecretKeyRef{Name: "app-hmac", Key: "secret"},
					Match:         `event.type == "dev.faberops.app.incident" && event.severity == "critical"`,
				},
			}},
		},
	}
	sec := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "app-hmac", Namespace: "faber"},
		Data:       map[string][]byte{"secret": []byte("shared-hmac-key")},
	}
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(pol, sec).Build()

	handler, err := NewWebhookHandler(WebhookHandlerConfig{K8sClient: k8sClient})
	if err != nil {
		t.Fatalf("NewWebhookHandler: %v", err)
	}
	handler.SyncPolicy(pol)

	srv := httptest.NewServer(handler)
	defer srv.Close()

	emitterClient, err := pkgtrigger.NewClient(pkgtrigger.ClientConfig{
		EndpointURL: srv.URL + "/webhooks/app-incidents",
		Policy:      "billing-healer",
		Source:      "app://billing-api",
		HMACSecret:  "shared-hmac-key",
		MaxRetries:  -1,
	})
	if err != nil {
		t.Fatalf("pkg/trigger NewClient: %v", err)
	}

	emitRes, err := emitterClient.Emit(ctx, pkgtrigger.IncidentEvent{
		Subject:   "deployment/billing-api",
		DedupeKey: "billing-api/pgxpool-exhausted",
		Severity:  pkgtrigger.SeverityCritical,
		Summary:   "PostgreSQL connection pool exhausted",
		Component: "pgxpool",
		Error:     "SQLSTATE 53300: too many clients",
		Metadata:  map[string]any{"poolMax": 50, "waiting": 18},
	})
	if err != nil {
		t.Fatalf("pkg/trigger Emit: %v", err)
	}
	if emitRes.StatusCode != http.StatusCreated {
		t.Fatalf("Emit status = %d, want 201", emitRes.StatusCode)
	}
	if emitRes.DedupeKey != "billing-api/pgxpool-exhausted" {
		t.Fatalf("Emit DedupeKey = %q, want billing-api/pgxpool-exhausted", emitRes.DedupeKey)
	}

	var runs faberv1alpha1.RemediationRunList
	if err := k8sClient.List(ctx, &runs, client.InNamespace("faber")); err != nil {
		t.Fatalf("list runs: %v", err)
	}
	if len(runs.Items) != 1 {
		t.Fatalf("expected 1 RemediationRun, got %d", len(runs.Items))
	}
	run := runs.Items[0]
	if run.Spec.TriggerOrigin != faberv1alpha1.TriggerOriginTrigger {
		t.Fatalf("TriggerOrigin = %q, want %q", run.Spec.TriggerOrigin, faberv1alpha1.TriggerOriginTrigger)
	}
	if run.Spec.DedupeKey != "billing-api/pgxpool-exhausted" {
		t.Fatalf("run DedupeKey = %q, want billing-api/pgxpool-exhausted", run.Spec.DedupeKey)
	}

	var input map[string]any
	if err := json.Unmarshal(run.Spec.Input.Raw, &input); err != nil {
		t.Fatalf("unmarshal run input: %v", err)
	}
	for k, want := range map[string]string{
		"subject":   "deployment/billing-api",
		"dedupeKey": "billing-api/pgxpool-exhausted",
		"severity":  "critical",
		"summary":   "PostgreSQL connection pool exhausted",
		"component": "pgxpool",
		"error":     "SQLSTATE 53300: too many clients",
	} {
		got, ok := input[k].(string)
		if !ok || got != want {
			t.Errorf("input[%q] = %q (ok=%v), want %q", k, got, ok, want)
		}
	}
	md, ok := input["metadata"].(map[string]any)
	if !ok || md["poolMax"] != float64(50) || md["waiting"] != float64(18) {
		t.Fatalf("expected propagated metadata in input, got %+v", input["metadata"])
	}

	// Binary CloudEvent mode for dev.faberops.app.incident also propagates fields cleanly.
	binBody := `{"severity":"critical","summary":"Binary incident","component":"worker","error":"timeout","metadata":{"attempt":3}}`
	binReq, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/webhooks/app-incidents", strings.NewReader(binBody))
	if err != nil {
		t.Fatalf("new binary request: %v", err)
	}
	binReq.Header.Set("Content-Type", "application/json")
	binReq.Header.Set("ce-specversion", "1.0")
	binReq.Header.Set("ce-id", "evt-bin-1")
	binReq.Header.Set("ce-source", "app://worker")
	binReq.Header.Set("ce-type", AppIncidentCloudEventType)
	binReq.Header.Set("ce-subject", "deployment/worker")
	binReq.Header.Set("ce-faberdedupekey", "worker/timeout")
	binReq.Header.Set(pkgtrigger.SignatureHeader256, pkgtrigger.ComputeHMACSHA256("shared-hmac-key", []byte(binBody)))

	binResp, err := http.DefaultClient.Do(binReq)
	if err != nil {
		t.Fatalf("post binary CloudEvent: %v", err)
	}
	defer func() {
		if closeErr := binResp.Body.Close(); closeErr != nil {
			t.Errorf("close binary response body: %v", closeErr)
		}
	}()
	if binResp.StatusCode != http.StatusCreated {
		bodyBytes, readErr := io.ReadAll(binResp.Body)
		if readErr != nil {
			t.Fatalf("binary CloudEvent status = %d, read body err = %v", binResp.StatusCode, readErr)
		}
		t.Fatalf("binary CloudEvent status = %d, want 201: %s", binResp.StatusCode, string(bodyBytes))
	}

	var allRuns faberv1alpha1.RemediationRunList
	if err := k8sClient.List(ctx, &allRuns, client.InNamespace("faber")); err != nil {
		t.Fatalf("list runs after binary event: %v", err)
	}
	if len(allRuns.Items) != 2 {
		t.Fatalf("expected 2 RemediationRuns, got %d", len(allRuns.Items))
	}
	foundBinary := false
	for _, r := range allRuns.Items {
		if r.Spec.DedupeKey == "worker/timeout" {
			foundBinary = true
			if r.Spec.TriggerOrigin != faberv1alpha1.TriggerOriginTrigger {
				t.Errorf("binary run TriggerOrigin = %q, want trigger", r.Spec.TriggerOrigin)
			}
			var binInput map[string]any
			if err := json.Unmarshal(r.Spec.Input.Raw, &binInput); err != nil {
				t.Fatalf("unmarshal binary run input: %v", err)
			}
			if binInput["subject"] != "deployment/worker" || binInput["component"] != "worker" || binInput["error"] != "timeout" {
				t.Errorf("unexpected binary propagated payload: %+v", binInput)
			}
		}
	}
	if !foundBinary {
		t.Fatal("did not find binary CloudEvent RemediationRun with dedupeKey worker/timeout")
	}
}

func TestHTTPPollManager_RedirectStripsAuthHeader(t *testing.T) {
	ctx := context.Background()
	scheme := newTriggerTestScheme(t)

	pol := &faberv1alpha1.MaintenancePolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "redirect-pol", Namespace: "faber"},
	}
	sec := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "feed-token", Namespace: "faber"},
		Data:       map[string][]byte{"token": []byte("top-secret-token")},
	}
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(pol, sec).Build()

	var targetAuth string
	targetSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		writeTriggerTestResp(t, w, `[{"id":"item-1"}]`)
	}))
	defer targetSrv.Close()

	var originAuth string
	originSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		originAuth = r.Header.Get("Authorization")
		http.Redirect(w, r, targetSrv.URL, http.StatusFound)
	}))
	defer originSrv.Close()

	mgr, err := NewHTTPPollManager(HTTPPollManagerConfig{
		K8sClient:                      k8sClient,
		AllowPrivateNetworksForTesting: true,
	})
	if err != nil {
		t.Fatalf("NewHTTPPollManager: %v", err)
	}

	runs, err := mgr.PollOnce(ctx, "faber", "redirect-pol", "feed", faberv1alpha1.HTTPPollTrigger{
		URL:           originSrv.URL,
		AuthSecretRef: &faberv1alpha1.SecretKeyRef{Name: "feed-token", Key: "token"},
		CursorKey:     "id",
	})
	if err != nil {
		t.Fatalf("PollOnce redirect: %v", err)
	}
	if len(runs) != 1 {
		t.Fatalf("expected 1 run, got %d", len(runs))
	}
	if originAuth != "Bearer top-secret-token" {
		t.Fatalf("origin Auth = %q, want Bearer top-secret-token", originAuth)
	}
	if targetAuth != "" {
		t.Fatalf("cross-host redirect leaked Authorization header: %q", targetAuth)
	}
}
