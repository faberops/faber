package connector

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
)

func TestParseAlertmanagerWebhook(t *testing.T) {
	body := []byte(`{
		"version": "4",
		"groupKey": "{}:{alertname=\"KubePodCrashLooping\"}",
		"status": "firing",
		"receiver": "faber-ops",
		"externalURL": "https://alertmanager.example.com",
		"commonLabels": {"cluster": "prod-eu", "severity": "critical"},
		"commonAnnotations": {"runbook": "https://docs.example.com/crashloop"},
		"alerts": [
			{
				"status": "firing",
				"fingerprint": "fp-crash-01",
				"labels": {
					"alertname": "KubePodCrashLooping",
					"namespace": "payments",
					"deployment": "checkout-api",
					"pod": "checkout-api-6df8c7b9d-xk21z"
				},
				"annotations": {
					"summary": "checkout-api is crash looping",
					"description": "Pod checkout-api restarted 6 times in 5m"
				},
				"startsAt": "2026-12-01T12:00:00Z",
				"generatorURL": "https://prometheus.example.com/graph?g0.expr=kube_pod_container_status_restarts_total"
			},
			{
				"status": "resolved",
				"labels": {
					"alertname": "HighLatency",
					"namespace": "payments",
					"service": "ledger",
					"severity": "warning"
				},
				"annotations": {
					"summary": "ledger latency recovered"
				},
				"startsAt": "2026-12-01T11:40:00Z"
			}
		]
	}`)

	envs, err := ParseAlertmanagerWebhook(body)
	if err != nil {
		t.Fatalf("ParseAlertmanagerWebhook: %v", err)
	}
	if len(envs) != 2 {
		t.Fatalf("expected 2 envelopes, got %d", len(envs))
	}

	first := envs[0]
	if first.Source != SourceAlertmanager {
		t.Fatalf("source = %q, want %q", first.Source, SourceAlertmanager)
	}
	if first.Fingerprint != "fp-crash-01" {
		t.Fatalf("fingerprint = %q, want fp-crash-01", first.Fingerprint)
	}
	if first.Severity != SeverityCritical {
		t.Fatalf("severity = %q, want critical", first.Severity)
	}
	if first.Status != AlertStatusFiring {
		t.Fatalf("status = %q, want firing", first.Status)
	}
	if first.Workload != "checkout-api" || first.Namespace != "payments" {
		t.Fatalf("workload/namespace = %q/%q, want checkout-api/payments", first.Workload, first.Namespace)
	}
	if first.Title != "checkout-api is crash looping" {
		t.Fatalf("title = %q", first.Title)
	}
	if first.ExternalURL != "https://prometheus.example.com/graph?g0.expr=kube_pod_container_status_restarts_total" {
		t.Fatalf("externalURL = %q", first.ExternalURL)
	}
	if first.StartsAt.IsZero() {
		t.Fatal("expected parsed startsAt")
	}
	if len(first.Raw) == 0 {
		t.Fatal("expected non-empty raw JSON")
	}

	second := envs[1]
	if second.Status != AlertStatusResolved {
		t.Fatalf("second status = %q, want resolved", second.Status)
	}
	if second.Fingerprint == "" {
		t.Fatal("expected derived fingerprint when upstream omits fingerprint")
	}
	if second.ExternalURL != "https://alertmanager.example.com" {
		t.Fatalf("expected top-level externalURL fallback, got %q", second.ExternalURL)
	}
}

func TestParseGrafanaWebhook(t *testing.T) {
	t.Run("unified alerting", func(t *testing.T) {
		body := []byte(`{
			"receiver": "faber-grafana",
			"status": "firing",
			"orgId": 1,
			"title": "[FIRING:1] HighErrorRate",
			"message": "5xx error rate exceeded 5%",
			"externalURL": "https://grafana.example.com",
			"alerts": [{
				"status": "firing",
				"fingerprint": "graf-fp-99",
				"labels": {
					"alertname": "HighErrorRate",
					"namespace": "storefront",
					"deployment": "web-frontend",
					"severity": "sev2"
				},
				"annotations": {
					"summary": "web-frontend 5xx spike"
				},
				"startsAt": "2026-12-01T13:10:00Z",
				"panelURL": "https://grafana.example.com/d/abc?viewPanel=4"
			}]
		}`)

		envs, matched, err := ParseWebhookPayload("", nil, body)
		if err != nil {
			t.Fatalf("ParseWebhookPayload: %v", err)
		}
		if !matched || len(envs) != 1 {
			t.Fatalf("matched=%v len=%d, want true and 1", matched, len(envs))
		}
		got := envs[0]
		if got.Source != SourceGrafana || got.Severity != SeverityHigh || got.Status != AlertStatusFiring {
			t.Fatalf("unexpected grafana envelope: %+v", got)
		}
		if got.Workload != "web-frontend" || got.Namespace != "storefront" {
			t.Fatalf("workload/namespace = %q/%q", got.Workload, got.Namespace)
		}
		if got.ExternalURL != "https://grafana.example.com/d/abc?viewPanel=4" {
			t.Fatalf("externalURL = %q", got.ExternalURL)
		}
	})

	t.Run("classic grafana resolved", func(t *testing.T) {
		body := []byte(`{
			"ruleName": "DBConnections",
			"state": "ok",
			"message": "Database connections back to normal",
			"ruleUrl": "https://grafana.example.com/alerting/list",
			"tags": {"namespace": "db", "statefulset": "postgres-main", "severity": "info"}
		}`)
		envs, err := ParseGrafanaWebhook(body)
		if err != nil {
			t.Fatalf("ParseGrafanaWebhook classic: %v", err)
		}
		if len(envs) != 1 || envs[0].Status != AlertStatusResolved || envs[0].Workload != "postgres-main" {
			t.Fatalf("unexpected classic grafana envelope: %+v", envs)
		}
	})
}

func TestPagerDutyWebhookAndClient(t *testing.T) {
	secret := []byte("pd-webhook-secret-123")
	body := []byte(`{
		"event": {
			"id": "01JPD0001",
			"event_type": "incident.triggered",
			"occurred_at": "2026-12-01T14:05:00Z",
			"data": {
				"id": "PINC123",
				"status": "triggered",
				"title": "API gateway 503 storm",
				"urgency": "high",
				"html_url": "https://acme.pagerduty.com/incidents/PINC123",
				"service": {"id": "PSVC1", "summary": "api-gateway"},
				"body": {
					"details": {
						"namespace": "edge",
						"deployment": "api-gateway",
						"description": "Upstream returned 503 on /v1/orders"
					}
				}
			}
		}
	}`)

	mac := hmac.New(sha256.New, secret)
	mac.Write(body)
	validSig := "v1=deadbeef,v1=" + hex.EncodeToString(mac.Sum(nil))

	if err := VerifyPagerDutySignature(secret, validSig, body); err != nil {
		t.Fatalf("VerifyPagerDutySignature valid failed: %v", err)
	}
	if err := VerifyPagerDutySignature(secret, "v1=0000", body); err == nil {
		t.Fatal("expected invalid pagerduty signature to fail closed")
	}

	envs, matched, err := ParseWebhookPayload(faberv1beta1.ConnectorTypePagerDuty, nil, body)
	if err != nil || !matched || len(envs) != 1 {
		t.Fatalf("ParseWebhookPayload pagerduty: matched=%v len=%d err=%v", matched, len(envs), err)
	}
	if envs[0].Source != SourcePagerDuty || envs[0].Fingerprint != "PINC123" || envs[0].Severity != SeverityHigh {
		t.Fatalf("unexpected pagerduty envelope: %+v", envs[0])
	}
	if envs[0].Workload != "api-gateway" || envs[0].Namespace != "edge" {
		t.Fatalf("workload/ns = %q/%q", envs[0].Workload, envs[0].Namespace)
	}

	// Test Events API v2 and Incident Notes client calls.
	var gotEvent PagerDutyEventV2
	var gotNoteAuth, gotNoteFrom, gotNoteContent string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v2/enqueue":
			if err := json.NewDecoder(r.Body).Decode(&gotEvent); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			w.WriteHeader(http.StatusAccepted)
			if _, err := w.Write([]byte(`{"status":"success","message":"Event processed","dedup_key":"dedup-1"}`)); err != nil {
				t.Errorf("write events response: %v", err)
			}
		case "/incidents/PINC123/notes":
			gotNoteAuth = r.Header.Get("Authorization")
			gotNoteFrom = r.Header.Get("From")
			var payload struct {
				Note struct {
					Content string `json:"content"`
				} `json:"note"`
			}
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			gotNoteContent = payload.Note.Content
			w.WriteHeader(http.StatusCreated)
			if _, err := w.Write([]byte(`{"note":{"id":"NOTE1"}}`)); err != nil {
				t.Errorf("write note response: %v", err)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	pdClient := NewPagerDutyClient(PagerDutyClientConfig{
		EventsURL:  srv.URL + "/v2/enqueue",
		APIURL:     srv.URL,
		RoutingKey: "rk-test-1",
		APIToken:   "tok-rest-1",
		FromEmail:  "faber@example.com",
		HTTPClient: srv.Client(),
	})

	resp, err := pdClient.EnqueueEvent(context.Background(), PagerDutyEventV2{
		EventAction: "trigger",
		DedupKey:    "dedup-1",
		Payload: PagerDutyEventV2Payload{
			Summary:  "Faber escalated OOMLoop",
			Severity: SeverityCritical,
		},
	})
	if err != nil {
		t.Fatalf("EnqueueEvent: %v", err)
	}
	if resp.Status != "success" || gotEvent.RoutingKey != "rk-test-1" || gotEvent.Payload.Severity != "critical" {
		t.Fatalf("unexpected enqueue result: resp=%+v sent=%+v", resp, gotEvent)
	}

	if err := pdClient.AddIncidentNote(context.Background(), "PINC123", "", "Faber opened PR #42 with validated fix"); err != nil {
		t.Fatalf("AddIncidentNote: %v", err)
	}
	if gotNoteAuth != "Token token=tok-rest-1" || gotNoteFrom != "faber@example.com" || !strings.Contains(gotNoteContent, "PR #42") {
		t.Fatalf("unexpected incident note request: auth=%q from=%q content=%q", gotNoteAuth, gotNoteFrom, gotNoteContent)
	}
}

func TestHubbleGRPCClientAndFlowHealth(t *testing.T) {
	now := time.Date(2026, 12, 1, 14, 0, 0, 0, time.UTC)
	sampleFlows := []FlowEvent{
		{
			Time:          now,
			Verdict:       FlowVerdictDropped,
			DropReason:    133,
			Source:        FlowEndpoint{Namespace: "frontend", PodName: "web-1", Workload: "web"},
			Destination:   FlowEndpoint{Namespace: "payments", PodName: "checkout-1", Workload: "checkout"},
			SourceIP:      "10.0.1.5",
			DestinationIP: "10.0.2.8",
			NodeName:      "k8s-1",
			Summary:       "Policy denied",
		},
		{
			Time:        now.Add(1 * time.Second),
			Verdict:     FlowVerdictForwarded,
			Source:      FlowEndpoint{Namespace: "payments", PodName: "checkout-1", Workload: "checkout"},
			Destination: FlowEndpoint{Namespace: "kube-system", PodName: "coredns-1", Workload: "coredns"},
			L7: &FlowL7{
				Type: "DNS",
				DNS:  &FlowDNS{Query: "db.payments.svc.cluster.local.", RCode: 3, QTypes: []string{"A"}},
			},
			NodeName: "k8s-1",
		},
		{
			Time:        now.Add(2 * time.Second),
			Verdict:     FlowVerdictForwarded,
			Source:      FlowEndpoint{Namespace: "frontend", PodName: "web-1", Workload: "web"},
			Destination: FlowEndpoint{Namespace: "payments", PodName: "checkout-1", Workload: "checkout"},
			L4: &FlowL4{
				Protocol:        "TCP",
				SourcePort:      49210,
				DestinationPort: 8080,
				TCPFlags:        &FlowTCPFlags{RST: true, ACK: true},
			},
			NodeName: "k8s-1",
		},
		{
			Time:        now.Add(3 * time.Second),
			Verdict:     FlowVerdictForwarded,
			Source:      FlowEndpoint{Namespace: "frontend", PodName: "web-1", Workload: "web"},
			Destination: FlowEndpoint{Namespace: "payments", PodName: "checkout-1", Workload: "checkout"},
			L7: &FlowL7{
				Type: "HTTP",
				HTTP: &FlowHTTP{Code: 503, Method: "POST", URL: "/v1/pay", Protocol: "HTTP/1.1"},
			},
			NodeName: "k8s-1",
		},
	}

	var gotAuth string
	srv := grpc.NewServer(grpc.ForceServerCodec(rawBytesCodec{}))
	srv.RegisterService(&grpc.ServiceDesc{
		ServiceName: "observer.Observer",
		HandlerType: (*any)(nil),
		Streams: []grpc.StreamDesc{
			{
				StreamName:    "GetFlows",
				ServerStreams: true,
				Handler: func(_ any, stream grpc.ServerStream) error {
					if md, ok := metadata.FromIncomingContext(stream.Context()); ok {
						if vals := md.Get("authorization"); len(vals) > 0 {
							gotAuth = vals[0]
						}
					}
					var req rawProtoFrame
					if err := stream.RecvMsg(&req); err != nil {
						return err
					}
					for _, fl := range sampleFlows {
						if err := stream.SendMsg(&rawProtoFrame{data: EncodeHubbleGetFlowsResponse(fl)}); err != nil {
							return err
						}
					}
					return nil
				},
			},
		},
	}, new(any))

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	go func() {
		if serveErr := srv.Serve(lis); serveErr != nil && !strings.Contains(serveErr.Error(), "closed") {
			t.Errorf("hubble mock serve: %v", serveErr)
		}
	}()
	defer srv.Stop()

	client, err := NewHubbleGRPCClient(HubbleClientConfig{
		Endpoint:    "grpc://" + lis.Addr().String(),
		BearerToken: "hubble-tok",
	})
	if err != nil {
		t.Fatalf("NewHubbleGRPCClient: %v", err)
	}
	defer func() {
		if closeErr := client.Close(); closeErr != nil {
			t.Errorf("close hubble client: %v", closeErr)
		}
	}()

	report, err := client.VerifyFlowHealth(context.Background(), FlowFilter{
		Namespaces: []string{"payments"},
		Workloads:  []string{"checkout"},
	})
	if err != nil {
		t.Fatalf("VerifyFlowHealth: %v", err)
	}
	if gotAuth != "Bearer hubble-tok" {
		t.Fatalf("expected bearer token in gRPC metadata, got %q", gotAuth)
	}
	if report.Healthy {
		t.Fatalf("expected unhealthy flow report, got %+v", report)
	}
	if report.DroppedCount != 1 || report.DNSErrorCount != 1 || report.TCPRSTCount != 1 || report.L75xxCount != 1 {
		t.Fatalf("unexpected anomaly counts: %+v", report)
	}
	if len(report.SampleAnomalies) != 4 {
		t.Fatalf("expected 4 normalized flow envelopes, got %d", len(report.SampleAnomalies))
	}

	// Verify healthy flow set passes VerifyFlowHealth.
	healthy := EvaluateFlowHealth([]FlowEvent{
		{
			Time:        now,
			Verdict:     FlowVerdictForwarded,
			Destination: FlowEndpoint{Namespace: "payments", PodName: "checkout-1", Workload: "checkout"},
			L7:          &FlowL7{Type: "HTTP", HTTP: &FlowHTTP{Code: 200, Method: "GET", URL: "/healthz"}},
		},
	}, FlowFilter{Namespaces: []string{"payments"}, Workloads: []string{"checkout"}})
	if !healthy.Healthy {
		t.Fatalf("expected healthy report, got %+v", healthy)
	}
}

func TestTetragonParserAndGRPCClient(t *testing.T) {
	rawJSON := []byte(`{
		"node_name": "k8s-2",
		"time": "2026-12-01T14:20:00Z",
		"process_kprobe": {
			"process": {
				"pid": 4242,
				"binary": "/bin/sh",
				"arguments": "-c curl http://169.254.169.254",
				"pod": {
					"namespace": "payments",
					"name": "checkout-api-7f8d9",
					"workload": "checkout-api",
					"workload_kind": "Deployment"
				}
			},
			"parent": {"binary": "/usr/local/bin/node"},
			"function_name": "security_file_open",
			"policy_name": "block-metadata-access",
			"action": "SIGKILL"
		}
	}`)

	envs, matched, err := ParseWebhookPayload("", nil, rawJSON)
	if err != nil || !matched || len(envs) != 1 {
		t.Fatalf("ParseWebhookPayload tetragon: matched=%v len=%d err=%v", matched, len(envs), err)
	}
	got := envs[0]
	if got.Source != SourceTetragon || got.Severity != SeverityCritical || got.Status != AlertStatusFiring {
		t.Fatalf("unexpected tetragon envelope: %+v", got)
	}
	if got.Workload != "checkout-api" || got.Namespace != "payments" {
		t.Fatalf("workload/namespace = %q/%q", got.Workload, got.Namespace)
	}
	if got.Labels["policy"] != "block-metadata-access" || got.Labels["action"] != "SIGKILL" {
		t.Fatalf("unexpected labels: %+v", got.Labels)
	}

	// Verify Tetragon gRPC client streaming.
	srv := grpc.NewServer(grpc.ForceServerCodec(rawBytesCodec{}))
	srv.RegisterService(&grpc.ServiceDesc{
		ServiceName: "tetragon.FineGuidanceSensors",
		HandlerType: (*any)(nil),
		Streams: []grpc.StreamDesc{
			{
				StreamName:    "GetEvents",
				ServerStreams: true,
				Handler: func(_ any, stream grpc.ServerStream) error {
					var req rawProtoFrame
					if err := stream.RecvMsg(&req); err != nil {
						return err
					}
					frame := EncodeTetragonGetEventsResponse(TetragonEvent{
						NodeName: "k8s-2",
						Time:     "2026-12-01T14:21:00Z",
						ProcessKprobe: &TetragonPolicyEvent{
							Process: &TetragonProcess{
								PID:    1001,
								Binary: "/usr/bin/nc",
								Pod:    &TetragonPod{Namespace: "prod", Name: "api-1", Workload: "api"},
							},
							FunctionName: "tcp_connect",
							PolicyName:   "egress-guard",
							Action:       "Post",
						},
					})
					return stream.SendMsg(&rawProtoFrame{data: frame})
				},
			},
		},
	}, new(any))

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	go func() {
		if serveErr := srv.Serve(lis); serveErr != nil && !strings.Contains(serveErr.Error(), "closed") {
			t.Errorf("tetragon mock serve: %v", serveErr)
		}
	}()
	defer srv.Stop()

	tc, err := NewTetragonGRPCClient(TetragonClientConfig{
		Endpoint: "grpc://" + lis.Addr().String(),
	})
	if err != nil {
		t.Fatalf("NewTetragonGRPCClient: %v", err)
	}
	defer func() {
		if closeErr := tc.Close(); closeErr != nil {
			t.Errorf("close tetragon client: %v", closeErr)
		}
	}()

	streamed, err := tc.StreamEvents(context.Background(), 1)
	if err != nil {
		t.Fatalf("StreamEvents: %v", err)
	}
	if len(streamed) != 1 || streamed[0].Workload != "api" || streamed[0].Severity != SeverityHigh {
		t.Fatalf("unexpected streamed tetragon events: %+v", streamed)
	}
}
