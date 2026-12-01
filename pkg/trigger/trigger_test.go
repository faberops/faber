package trigger_test

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/faberops/faber/pkg/trigger"
)

func TestNewClientValidation(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		cfg  trigger.ClientConfig
	}{
		{
			name: "missing endpoint",
			cfg:  trigger.ClientConfig{Source: "app://billing-api"},
		},
		{
			name: "invalid scheme",
			cfg:  trigger.ClientConfig{EndpointURL: "ftp://faber.example.com/webhooks/app", Source: "app://billing-api"},
		},
		{
			name: "missing host",
			cfg:  trigger.ClientConfig{EndpointURL: "https:///webhooks/app", Source: "app://billing-api"},
		},
		{
			name: "missing source",
			cfg:  trigger.ClientConfig{EndpointURL: "https://faber.example.com/webhooks/app"},
		},
		{
			name: "negative timeout",
			cfg: trigger.ClientConfig{
				EndpointURL: "https://faber.example.com/webhooks/app",
				Source:      "app://billing-api",
				Timeout:     -time.Second,
			},
		},
		{
			name: "negative base backoff",
			cfg: trigger.ClientConfig{
				EndpointURL: "https://faber.example.com/webhooks/app",
				Source:      "app://billing-api",
				BaseBackoff: -time.Millisecond,
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := trigger.NewClient(tc.cfg)
			if !errors.Is(err, trigger.ErrInvalidConfig) {
				t.Fatalf("expected ErrInvalidConfig, got %v", err)
			}
		})
	}
}

func TestEmitSuccessAndHMACWebhookCompatibility(t *testing.T) {
	t.Parallel()

	const hmacSecret = "super-secret-webhook-signing-key"
	var (
		mu          sync.Mutex
		gotMethod   string
		gotCT       string
		gotSig      string
		gotPolicy   string
		gotAuth     string
		gotRawBody  []byte
		gotEnvelope map[string]any
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, readErr := io.ReadAll(r.Body)
		if readErr != nil {
			t.Errorf("read request body: %v", readErr)
			http.Error(w, "read failed", http.StatusInternalServerError)
			return
		}
		var env map[string]any
		if unmarshalErr := json.Unmarshal(raw, &env); unmarshalErr != nil {
			t.Errorf("unmarshal CloudEvent JSON: %v", unmarshalErr)
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}

		mu.Lock()
		gotMethod = r.Method
		gotCT = r.Header.Get("Content-Type")
		gotSig = r.Header.Get(trigger.SignatureHeader256)
		gotPolicy = r.Header.Get(trigger.PolicyHeader)
		gotAuth = r.Header.Get("Authorization")
		gotRawBody = raw
		gotEnvelope = env
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		mustWrite(t, w, `{"status":"accepted","runName":"app-incident-01","namespace":"faber","dedupeKey":"billing-500","triggerSource":"cloudevent"}`)
	}))
	defer srv.Close()

	client, err := trigger.NewClient(trigger.ClientConfig{
		EndpointURL: srv.URL + "/webhooks/app-incidents",
		Policy:      "billing-remediation",
		Source:      "app://billing-api",
		HMACSecret:  hmacSecret,
		BaseBackoff: time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	res, err := client.Emit(context.Background(), trigger.IncidentEvent{
		Subject:   "deployment/billing-api",
		DedupeKey: "billing-500",
		Severity:  trigger.SeverityCritical,
		Summary:   "Checkout handler returning 500 on payment capture",
		Component: "stripe-adapter",
		Error:     "context deadline exceeded",
		Metadata: map[string]any{
			"region": "eu-central-1",
			"retry":  3,
		},
	})
	if err != nil {
		t.Fatalf("Emit: %v", err)
	}

	if res.StatusCode != http.StatusCreated {
		t.Fatalf("expected status 201, got %d", res.StatusCode)
	}
	if res.Status != "accepted" || res.RunName != "app-incident-01" || res.Namespace != "faber" || res.DedupeKey != "billing-500" {
		t.Fatalf("unexpected EmitResult: %+v", res)
	}
	if res.EventID == "" {
		t.Fatal("expected non-empty auto-generated EventID")
	}
	if res.Attempts != 1 {
		t.Fatalf("expected 1 attempt, got %d", res.Attempts)
	}

	mu.Lock()
	defer mu.Unlock()

	if gotMethod != http.MethodPost {
		t.Fatalf("expected POST, got %s", gotMethod)
	}
	if gotCT != trigger.CloudEventsContentType {
		t.Fatalf("expected Content-Type %q, got %q", trigger.CloudEventsContentType, gotCT)
	}
	if gotPolicy != "billing-remediation" {
		t.Fatalf("expected policy header billing-remediation, got %q", gotPolicy)
	}
	if gotAuth != "" {
		t.Fatalf("expected empty Authorization header, got %q", gotAuth)
	}

	// Verify exact compatibility with internal/operator/trigger/webhook.go verifyAuth logic.
	if !strings.HasPrefix(gotSig, "sha256=") {
		t.Fatalf("expected X-Faber-Signature-256 with sha256= prefix, got %q", gotSig)
	}
	providedBytes, err := hex.DecodeString(strings.TrimPrefix(gotSig, "sha256="))
	if err != nil {
		t.Fatalf("decode hex signature: %v", err)
	}
	mac := hmac.New(sha256.New, []byte(hmacSecret))
	if _, err := mac.Write(gotRawBody); err != nil {
		t.Fatalf("hmac write: %v", err)
	}
	if !hmac.Equal(providedBytes, mac.Sum(nil)) {
		t.Fatal("HMAC-SHA256 signature did not match raw wire payload")
	}
	if gotSig != trigger.ComputeHMACSHA256(hmacSecret, gotRawBody) {
		t.Fatal("ComputeHMACSHA256 helper mismatch")
	}

	// Verify CloudEvents v1.0 envelope fields.
	if gotEnvelope["specversion"] != trigger.CloudEventsSpecVersion {
		t.Fatalf("unexpected specversion: %v", gotEnvelope["specversion"])
	}
	if gotEnvelope["type"] != trigger.DefaultEventType {
		t.Fatalf("unexpected type: %v", gotEnvelope["type"])
	}
	if gotEnvelope["source"] != "app://billing-api" {
		t.Fatalf("unexpected source: %v", gotEnvelope["source"])
	}
	if gotEnvelope["id"] != res.EventID {
		t.Fatalf("envelope id %v != result id %s", gotEnvelope["id"], res.EventID)
	}
	if gotEnvelope["subject"] != "deployment/billing-api" {
		t.Fatalf("unexpected subject: %v", gotEnvelope["subject"])
	}
	if gotEnvelope["faberpolicy"] != "billing-remediation" {
		t.Fatalf("unexpected faberpolicy: %v", gotEnvelope["faberpolicy"])
	}
	if gotEnvelope["faberdedupekey"] != "billing-500" {
		t.Fatalf("unexpected faberdedupekey: %v", gotEnvelope["faberdedupekey"])
	}
	timeStr, ok := gotEnvelope["time"].(string)
	if !ok {
		t.Fatalf("expected string time field, got %T", gotEnvelope["time"])
	}
	parsedTime, err := time.Parse(time.RFC3339Nano, timeStr)
	if err != nil {
		t.Fatalf("parse CloudEvent time %q: %v", timeStr, err)
	}
	if parsedTime.Location() != time.UTC {
		t.Fatalf("expected UTC timestamp, got %v", parsedTime.Location())
	}

	dataMap, ok := gotEnvelope["data"].(map[string]any)
	if !ok {
		t.Fatalf("expected object data field, got %T", gotEnvelope["data"])
	}
	if dataMap["severity"] != trigger.SeverityCritical || dataMap["component"] != "stripe-adapter" {
		t.Fatalf("unexpected data map: %+v", dataMap)
	}
}

func TestEmitBearerTokenAndExplicitFields(t *testing.T) {
	t.Parallel()

	fixedTime := time.Date(2026, 11, 30, 18, 0, 0, 123456789, time.FixedZone("CET", 3600))
	var gotAuth string
	var gotEnv map[string]any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		raw, readErr := io.ReadAll(r.Body)
		if readErr != nil {
			t.Errorf("read request body: %v", readErr)
			return
		}
		if unmarshalErr := json.Unmarshal(raw, &gotEnv); unmarshalErr != nil {
			t.Errorf("unmarshal body: %v", unmarshalErr)
			return
		}
		w.WriteHeader(http.StatusAccepted)
		mustWrite(t, w, `{"status":"coalesced","runName":"existing-run","dedupeKey":"k1"}`)
	}))
	defer srv.Close()

	client, err := trigger.NewClient(trigger.ClientConfig{
		EndpointURL: srv.URL,
		Source:      "app://orders",
		BearerToken: "tok-12345",
		BaseBackoff: time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	res, err := client.Emit(context.Background(), trigger.IncidentEvent{
		Type:    "dev.faberops.app.degraded",
		ID:      "evt-custom-42",
		Time:    fixedTime,
		Summary: "Latency above SLO",
	})
	if err != nil {
		t.Fatalf("Emit: %v", err)
	}

	if gotAuth != "Bearer tok-12345" {
		t.Fatalf("expected Bearer token header, got %q", gotAuth)
	}
	if res.EventID != "evt-custom-42" || res.Status != "coalesced" || res.RunName != "existing-run" {
		t.Fatalf("unexpected EmitResult: %+v", res)
	}
	if gotEnv["type"] != "dev.faberops.app.degraded" {
		t.Fatalf("unexpected type: %v", gotEnv["type"])
	}
	if gotEnv["time"] != fixedTime.UTC().Format(time.RFC3339Nano) {
		t.Fatalf("expected UTC formatted time %q, got %v", fixedTime.UTC().Format(time.RFC3339Nano), gotEnv["time"])
	}
	dataMap, ok := gotEnv["data"].(map[string]any)
	if !ok {
		t.Fatalf("expected data object, got %T", gotEnv["data"])
	}
	if dataMap["severity"] != trigger.SeverityWarning {
		t.Fatalf("expected default severity warning, got %v", dataMap["severity"])
	}
}

func TestEmitRetriesOn5xxAnd429(t *testing.T) {
	t.Parallel()

	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n := attempts.Add(1)
		switch n {
		case 1:
			w.WriteHeader(http.StatusTooManyRequests)
			mustWrite(t, w, `{"error":"rate limited"}`)
		case 2:
			w.WriteHeader(http.StatusServiceUnavailable)
			mustWrite(t, w, `{"error":"overloaded"}`)
		default:
			w.WriteHeader(http.StatusCreated)
			mustWrite(t, w, `{"status":"accepted","runName":"recovered-run"}`)
		}
	}))
	defer srv.Close()

	client, err := trigger.NewClient(trigger.ClientConfig{
		EndpointURL: srv.URL,
		Source:      "app://worker",
		MaxRetries:  2,
		BaseBackoff: time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	res, err := client.Emit(context.Background(), trigger.IncidentEvent{
		Summary:  "Queue lag spike",
		Severity: trigger.SeverityWarning,
	})
	if err != nil {
		t.Fatalf("expected retry recovery, got error: %v", err)
	}
	if res.Attempts != 3 || attempts.Load() != 3 {
		t.Fatalf("expected 3 attempts, got result=%d server=%d", res.Attempts, attempts.Load())
	}
	if res.RunName != "recovered-run" {
		t.Fatalf("expected recovered-run, got %q", res.RunName)
	}
}

func TestEmitExhaustsRetriesAndReturnsHTTPError(t *testing.T) {
	t.Parallel()

	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		attempts.Add(1)
		w.WriteHeader(http.StatusBadGateway)
		mustWrite(t, w, "upstream down")
	}))
	defer srv.Close()

	client, err := trigger.NewClient(trigger.ClientConfig{
		EndpointURL: srv.URL,
		Source:      "app://worker",
		BaseBackoff: time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	_, err = client.Emit(context.Background(), trigger.IncidentEvent{Summary: "Persistent outage"})
	if err == nil {
		t.Fatal("expected error after exhausting retries")
	}
	var httpErr *trigger.HTTPError
	if !errors.As(err, &httpErr) {
		t.Fatalf("expected *trigger.HTTPError, got %T: %v", err, err)
	}
	if httpErr.StatusCode != http.StatusBadGateway || httpErr.Attempts != 3 {
		t.Fatalf("unexpected HTTPError: %+v", httpErr)
	}
	if attempts.Load() != 3 {
		t.Fatalf("expected default 1+2=3 attempts, got %d", attempts.Load())
	}
}

func TestEmitDoesNotRetryOn4xx(t *testing.T) {
	t.Parallel()

	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		attempts.Add(1)
		w.WriteHeader(http.StatusUnauthorized)
		mustWrite(t, w, `{"error":"invalid hmac signature"}`)
	}))
	defer srv.Close()

	client, err := trigger.NewClient(trigger.ClientConfig{
		EndpointURL: srv.URL,
		Source:      "app://billing",
		MaxRetries:  3,
		BaseBackoff: time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	_, err = client.Emit(context.Background(), trigger.IncidentEvent{Summary: "Auth failure test"})
	if err == nil {
		t.Fatal("expected error on 401")
	}
	var httpErr *trigger.HTTPError
	if !errors.As(err, &httpErr) {
		t.Fatalf("expected *trigger.HTTPError, got %T: %v", err, err)
	}
	if httpErr.StatusCode != http.StatusUnauthorized || httpErr.Attempts != 1 || attempts.Load() != 1 {
		t.Fatalf("expected single non-retried attempt on 401, got err=%+v calls=%d", httpErr, attempts.Load())
	}
}

func TestEmitDisableRetriesWithNegativeMaxRetries(t *testing.T) {
	t.Parallel()

	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		attempts.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	client, err := trigger.NewClient(trigger.ClientConfig{
		EndpointURL: srv.URL,
		Source:      "app://billing",
		MaxRetries:  -1,
		BaseBackoff: time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	_, err = client.Emit(context.Background(), trigger.IncidentEvent{Summary: "No retry test"})
	if err == nil {
		t.Fatal("expected error on 503")
	}
	if attempts.Load() != 1 {
		t.Fatalf("expected 1 attempt with retries disabled, got %d", attempts.Load())
	}
}

func TestEmitRetriesOnNetworkError(t *testing.T) {
	t.Parallel()

	var attempts atomic.Int32
	hc := &http.Client{
		Transport: roundTripFunc(func(_ *http.Request) (*http.Response, error) {
			if attempts.Add(1) == 1 {
				return nil, errors.New("dial tcp: connection reset by peer")
			}
			return &http.Response{
				StatusCode: http.StatusCreated,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(`{"status":"accepted","runName":"net-recovered"}`)),
			}, nil
		}),
	}

	client, err := trigger.NewClient(trigger.ClientConfig{
		EndpointURL: "https://faber.example.com/webhooks/app",
		Source:      "app://net-test",
		HTTPClient:  hc,
		MaxRetries:  2,
		BaseBackoff: time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	res, err := client.Emit(context.Background(), trigger.IncidentEvent{Summary: "Transient TCP reset"})
	if err != nil {
		t.Fatalf("expected network retry recovery, got: %v", err)
	}
	if res.Attempts != 2 || res.RunName != "net-recovered" {
		t.Fatalf("unexpected EmitResult: %+v", res)
	}
}

func TestEmitRespectsContextCancellation(t *testing.T) {
	t.Parallel()

	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		attempts.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	client, err := trigger.NewClient(trigger.ClientConfig{
		EndpointURL: srv.URL,
		Source:      "app://cancel-test",
		MaxRetries:  5,
		BaseBackoff: 5 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()

	start := time.Now()
	_, err = client.Emit(ctx, trigger.IncidentEvent{Summary: "Cancel during backoff"})
	elapsed := time.Since(start)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected context.DeadlineExceeded, got %v", err)
	}
	if elapsed > time.Second {
		t.Fatalf("expected prompt cancellation, took %v", elapsed)
	}
	if attempts.Load() != 1 {
		t.Fatalf("expected 1 attempt before backoff cancel, got %d", attempts.Load())
	}
}

func TestEmitEventValidation(t *testing.T) {
	t.Parallel()

	client, err := trigger.NewClient(trigger.ClientConfig{
		EndpointURL: "https://faber.example.com/webhooks/app",
		Source:      "app://validation",
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	if _, err := client.Emit(context.Background(), trigger.IncidentEvent{}); !errors.Is(err, trigger.ErrInvalidEvent) {
		t.Fatalf("expected ErrInvalidEvent for empty summary, got %v", err)
	}
	if _, err := client.Emit(context.Background(), trigger.IncidentEvent{
		Summary:  "Bad severity",
		Severity: "fatal",
	}); !errors.Is(err, trigger.ErrInvalidEvent) {
		t.Fatalf("expected ErrInvalidEvent for invalid severity, got %v", err)
	}
}

func TestEmitConcurrentRaceFreeAndRedactsSecrets(t *testing.T) {
	t.Parallel()

	const bearer = "secret-bearer-token-xyz"
	hc := &http.Client{
		Transport: roundTripFunc(func(_ *http.Request) (*http.Response, error) {
			return nil, errors.New("transport failed with " + bearer)
		}),
	}
	failClient, err := trigger.NewClient(trigger.ClientConfig{
		EndpointURL: "https://faber.example.com/webhooks/app",
		Source:      "app://redact",
		BearerToken: bearer,
		HTTPClient:  hc,
		MaxRetries:  -1,
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	_, emitErr := failClient.Emit(context.Background(), trigger.IncidentEvent{Summary: "Test secret redaction"})
	if emitErr == nil {
		t.Fatal("expected error from failing transport")
	}
	if strings.Contains(emitErr.Error(), bearer) {
		t.Fatalf("error leaked bearer token: %v", emitErr)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusCreated)
		mustWrite(t, w, `{"status":"accepted"}`)
	}))
	defer srv.Close()

	client, err := trigger.NewClient(trigger.ClientConfig{
		EndpointURL: srv.URL,
		Source:      "app://concurrent",
		HMACSecret:  "concurrent-secret",
		BaseBackoff: time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	const workers = 16
	ids := make(chan string, workers)
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, callErr := client.Emit(context.Background(), trigger.IncidentEvent{
				Summary:  "Concurrent event",
				Severity: trigger.SeverityInfo,
			})
			if callErr != nil {
				t.Errorf("concurrent Emit failed: %v", callErr)
				return
			}
			ids <- res.EventID
		}()
	}
	wg.Wait()
	close(ids)

	seen := make(map[string]bool, workers)
	for id := range ids {
		if seen[id] {
			t.Fatalf("duplicate auto-generated EventID %q", id)
		}
		seen[id] = true
	}
	if len(seen) != workers {
		t.Fatalf("expected %d unique IDs, got %d", workers, len(seen))
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func mustWrite(t *testing.T, w http.ResponseWriter, body string) {
	t.Helper()
	if _, err := w.Write([]byte(body)); err != nil {
		t.Errorf("write mock response: %v", err)
	}
}
