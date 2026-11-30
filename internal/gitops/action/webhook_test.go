package action

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	faberv1alpha1 "github.com/faberops/faber/api/v1alpha1"
)

func TestWebhookExecutorHMACCloudEventAndRedaction(t *testing.T) {
	t.Parallel()

	const signingSecret = "whsec_super_secret_987654321"
	var (
		gotBody        []byte
		gotSig         string
		gotContentType string
		gotCEType      string
		gotCustomHdr   string
		statusToReturn = http.StatusOK
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, readErr := io.ReadAll(r.Body)
		if readErr != nil {
			t.Errorf("read webhook body: %v", readErr)
			http.Error(w, readErr.Error(), http.StatusInternalServerError)
			return
		}
		gotBody = body
		gotSig = r.Header.Get("X-Faber-Signature-256")
		gotContentType = r.Header.Get("Content-Type")
		gotCEType = r.Header.Get("ce-type")
		gotCustomHdr = r.Header.Get("X-Team")
		w.WriteHeader(statusToReturn)
		if _, writeErr := w.Write([]byte(`{"ok":true}`)); writeErr != nil {
			t.Errorf("write webhook response: %v", writeErr)
		}
	}))
	defer srv.Close()

	// 1. Default executor blocks loopback via SSRF guard.
	strictExec := NewWebhookExecutor(WebhookExecutorConfig{})
	_, err := strictExec.Execute(context.Background(), &faberv1alpha1.WebhookActionConfig{
		Enabled: true,
		URL:     srv.URL + "/hook?token=" + signingSecret,
	}, WebhookActionRequest{
		Payload:       map[string]any{"incident": "db-pool"},
		SigningSecret: signingSecret,
	})
	if err == nil {
		t.Fatalf("expected SSRF guard to block loopback address")
	}
	if strings.Contains(err.Error(), signingSecret) {
		t.Fatalf("signing secret leaked in SSRF error: %v", err)
	}

	// 2. Testing executor delivers CloudEvents 1.0 JSON envelope with verified HMAC-SHA256.
	now := time.Date(2026, 11, 30, 16, 0, 0, 0, time.UTC)
	exec := NewWebhookExecutor(WebhookExecutorConfig{
		AllowPrivateNetworksForTesting: true,
		Now:                            func() time.Time { return now },
	})

	res, err := exec.Execute(context.Background(), &faberv1alpha1.WebhookActionConfig{
		Enabled:        true,
		URL:            srv.URL + "/events?token=" + signingSecret,
		Method:         http.MethodPost,
		CloudEventType: "dev.faberops.action.remediation",
		Headers:        map[string]string{"X-Team": "platform"},
	}, WebhookActionRequest{
		EventID:       "evt-123",
		Source:        "https://faberops.dev/cluster/prod",
		Subject:       "apps/api",
		Payload:       map[string]any{"status": "restarted"},
		SigningSecret: signingSecret,
	})
	if err != nil {
		t.Fatalf("Execute(CloudEvent): %v", err)
	}
	if res.StatusCode != http.StatusOK || !strings.HasSuffix(res.RedactedTarget, "/[REDACTED]") {
		t.Fatalf("unexpected WebhookActionResult: %+v", res)
	}
	if gotContentType != "application/cloudevents+json" || gotCEType != "dev.faberops.action.remediation" || gotCustomHdr != "platform" {
		t.Fatalf("unexpected headers: ct=%q ce-type=%q custom=%q", gotContentType, gotCEType, gotCustomHdr)
	}
	if !VerifyHMACSHA256(signingSecret, gotBody, gotSig) {
		t.Fatalf("HMAC-SHA256 verification failed for sig=%q", gotSig)
	}
	if VerifyHMACSHA256("wrong-secret", gotBody, gotSig) {
		t.Fatalf("HMAC-SHA256 verification unexpectedly succeeded with wrong secret")
	}

	var envelope map[string]any
	if err := json.Unmarshal(gotBody, &envelope); err != nil {
		t.Fatalf("unmarshal CloudEvent envelope: %v", err)
	}
	if envelope["specversion"] != "1.0" || envelope["id"] != "evt-123" || envelope["type"] != "dev.faberops.action.remediation" {
		t.Fatalf("unexpected CloudEvent envelope: %+v", envelope)
	}

	// 3. Non-2xx error redacts URL path/query and secrets.
	statusToReturn = http.StatusBadGateway
	_, err = exec.Execute(context.Background(), &faberv1alpha1.WebhookActionConfig{
		Enabled: true,
		URL:     srv.URL + "/hooks/" + signingSecret,
	}, WebhookActionRequest{
		Payload:       map[string]any{"x": 1},
		SigningSecret: signingSecret,
	})
	if err == nil {
		t.Fatalf("expected HTTP 502 error")
	}
	if strings.Contains(err.Error(), signingSecret) {
		t.Fatalf("secret leaked in HTTP 502 error: %v", err)
	}
	if !strings.Contains(err.Error(), "/[REDACTED]") {
		t.Fatalf("expected redacted URL in error, got: %v", err)
	}
}
