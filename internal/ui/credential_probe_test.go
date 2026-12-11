package ui

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	authenticationv1 "k8s.io/api/authentication/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
)

func TestCredentialProbeAuthorizationAndGuards(t *testing.T) {
	const token = "fixture-upstream-credential"
	var dispatched atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		dispatched.Add(1)
		if r.Method != http.MethodGet || r.URL.Path != "/v1/models" || r.Header.Get("x-api-key") != token || r.Header.Get("anthropic-version") == "" {
			t.Errorf("unexpected provider request: %s %s", r.Method, r.URL.Path)
		}
		switch r.URL.Query().Get("response") {
		case "denied":
			w.WriteHeader(http.StatusUnauthorized)
			if _, err := w.Write([]byte(token)); err != nil {
				t.Error(err)
			}
		case "redirect":
			http.Redirect(w, r, "/unexpected", http.StatusFound)
		default:
			if _, err := w.Write([]byte(`{"data":[]}`)); err != nil {
				t.Error(err)
			}
		}
	}))
	defer upstream.Close()
	sc := runtime.NewScheme()
	if err := corev1.AddToScheme(sc); err != nil {
		t.Fatal(err)
	}
	if err := faberv1beta1.AddToScheme(sc); err != nil {
		t.Fatal(err)
	}
	obj := func(name, ns string, typ faberv1beta1.ConnectorType, endpoint string) *faberv1beta1.Connector {
		return &faberv1beta1.Connector{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Spec: faberv1beta1.ConnectorSpec{Type: typ, URL: endpoint, Config: map[string]string{"protocol": "anthropic"},
				SecretRef: &faberv1beta1.SecretKeyRef{Name: "upstream", Key: "token"}},
		}
	}
	cl := fake.NewClientBuilder().WithScheme(sc).WithObjects(
		obj("model", "team-a", faberv1beta1.ConnectorTypeLLM, upstream.URL+"/v1/messages"),
		obj("model", "team-b", faberv1beta1.ConnectorTypeLLM, upstream.URL),
		obj("denied", "team-a", faberv1beta1.ConnectorTypeLLM, upstream.URL+"?response=denied"),
		obj("redirect", "team-a", faberv1beta1.ConnectorTypeLLM, upstream.URL+"?response=redirect"),
		obj("slack", "team-a", faberv1beta1.ConnectorTypeSlack, upstream.URL),
		&faberv1beta1.Repository{ObjectMeta: metav1.ObjectMeta{Name: "repo", Namespace: "team-a"}},
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "upstream", Namespace: "team-a"}, Data: map[string][]byte{"token": []byte(token)}},
	).Build()
	st := newAuthTestStore(t)
	auth := &fakeK8sAuthenticator{
		tokens: map[string]authenticationv1.TokenReviewStatus{
			"viewer": {Authenticated: true, User: authenticationv1.UserInfo{Username: "viewer"}},
		},
		allowCheck: func(spec authorizationv1.SubjectAccessReviewSpec) (bool, string) {
			a := spec.ResourceAttributes
			return a != nil && spec.User == "viewer" && a.Group == "faberops.dev" && a.Verb == "get" &&
				((a.Namespace == "team-a" && a.Resource == "connectors" && a.Name != "forbidden") || a.Namespace == "team-b"), "not allowed"
		},
	}
	srv, err := NewServer(ServerConfig{Store: st, K8sReader: cl, UIReadOnly: true, WatchNamespaces: []string{"team-a"},
		Auth: AuthConfig{Mode: AuthModeK8s, K8sAuthenticator: auth}})
	if err != nil {
		t.Fatal(err)
	}
	none, err := NewServer(ServerConfig{Store: st, K8sReader: cl, Auth: AuthConfig{Mode: AuthModeNone}})
	if err != nil {
		t.Fatal(err)
	}
	const connectorPath = "/api/v1/connectors/"
	for _, tc := range []struct {
		name, path, bearer, want string
		server                   *Server
		code                     int
		dispatched               int32
	}{
		{"auth disabled", connectorPath + "model/probe?namespace=team-a", "", "--auth-mode=oidc", none, 403, 0},
		{"no token", connectorPath + "model/probe?namespace=team-a", "", "missing bearer token", srv, 401, 0},
		{"denied by RBAC", connectorPath + "forbidden/probe?namespace=team-a", "viewer", "not allowed", srv, 403, 0},
		{"denied repository by RBAC", "/api/v1/repositories/repo/probe?namespace=team-a", "viewer", "not allowed", srv, 403, 0},
		{"not watched", connectorPath + "model/probe?namespace=team-b", "viewer", "resource not found", srv, 404, 0},
		{"unsupported", connectorPath + "slack/probe?namespace=team-a", "viewer", `"status":"skipped"`, srv, 200, 0},
		{"read-only UI succeeds", connectorPath + "model/probe", "viewer", `"status":"ok"`, srv, 200, 1},
		{"redacts provider reply", connectorPath + "denied/probe?namespace=team-a", "viewer", "access denied (HTTP 401)", srv, 200, 1},
		{"does not follow redirect", connectorPath + "redirect/probe?namespace=team-a", "viewer", "returned HTTP 302", srv, 200, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := dispatched.Load()
			req := httptest.NewRequest(http.MethodPost, tc.path, nil)
			if tc.bearer != "" {
				req.Header.Set("Authorization", "Bearer "+tc.bearer)
			}
			req.Header.Set(HeaderFaberOrigin, "ui")
			rec := httptest.NewRecorder()
			tc.server.Handler().ServeHTTP(rec, req)
			if rec.Code != tc.code || !strings.Contains(rec.Body.String(), tc.want) || strings.Contains(rec.Body.String(), token) {
				t.Fatalf("HTTP %d: %s, want HTTP %d containing %q", rec.Code, rec.Body, tc.code, tc.want)
			}
			if got := dispatched.Load() - before; got != tc.dispatched {
				t.Errorf("dispatched %d outbound requests, want %d", got, tc.dispatched)
			}
		})
	}
	for range cap(srv.probes.active) {
		srv.probes.active <- struct{}{}
	}
	req := httptest.NewRequest(http.MethodPost, connectorPath+"model/probe?namespace=team-a", nil)
	req.Header.Set("Authorization", "Bearer viewer")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") == "" {
		t.Fatalf("rate limited response: %d %s", rec.Code, rec.Body)
	}
}

func TestCredentialProbeTimeoutIsSanitized(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), time.Nanosecond)
	defer cancel()
	<-ctx.Done()
	result := classifyCredentialProbe(ctx, &json.SyntaxError{})
	if result.Status != "fail" || !strings.Contains(result.Message, "timed out") {
		t.Fatalf("unexpected result: %+v", result)
	}
}
