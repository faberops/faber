package ui

import (
	"bufio"
	"bytes"
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	authenticationv1 "k8s.io/api/authentication/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/observability"
	"github.com/faberops/faber/internal/store"
)

func signRS256JWT(t *testing.T, priv *rsa.PrivateKey, header, claims map[string]any) string {
	t.Helper()
	hRaw, err := json.Marshal(header)
	if err != nil {
		t.Fatalf("marshal header: %v", err)
	}
	pRaw, err := json.Marshal(claims)
	if err != nil {
		t.Fatalf("marshal claims: %v", err)
	}
	signingInput := base64.RawURLEncoding.EncodeToString(hRaw) + "." + base64.RawURLEncoding.EncodeToString(pRaw)
	digest := sha256.Sum256([]byte(signingInput))
	sig, err := rsa.SignPKCS1v15(rand.Reader, priv, crypto.SHA256, digest[:])
	if err != nil {
		t.Fatalf("rsa sign: %v", err)
	}
	return signingInput + "." + base64.RawURLEncoding.EncodeToString(sig)
}

func signES256JWT(t *testing.T, priv *ecdsa.PrivateKey, header, claims map[string]any) string {
	t.Helper()
	hRaw, err := json.Marshal(header)
	if err != nil {
		t.Fatalf("marshal header: %v", err)
	}
	pRaw, err := json.Marshal(claims)
	if err != nil {
		t.Fatalf("marshal claims: %v", err)
	}
	signingInput := base64.RawURLEncoding.EncodeToString(hRaw) + "." + base64.RawURLEncoding.EncodeToString(pRaw)
	digest := sha256.Sum256([]byte(signingInput))
	r, s, err := ecdsa.Sign(rand.Reader, priv, digest[:])
	if err != nil {
		t.Fatalf("ecdsa sign: %v", err)
	}
	sig := make([]byte, 64)
	rBytes := r.Bytes()
	sBytes := s.Bytes()
	copy(sig[32-len(rBytes):32], rBytes)
	copy(sig[64-len(sBytes):64], sBytes)
	return signingInput + "." + base64.RawURLEncoding.EncodeToString(sig)
}

func rsaPublicJWK(kid string, pub *rsa.PublicKey) map[string]any {
	return map[string]any{
		"kty": "RSA",
		"use": "sig",
		"alg": "RS256",
		"kid": kid,
		"n":   base64.RawURLEncoding.EncodeToString(pub.N.Bytes()),
		"e":   base64.RawURLEncoding.EncodeToString(big.NewInt(int64(pub.E)).Bytes()),
	}
}

func ecPublicJWK(t *testing.T, kid string, pub *ecdsa.PublicKey) map[string]any {
	t.Helper()
	raw, err := pub.Bytes()
	if err != nil || len(raw) != 65 {
		t.Fatalf("ecdsa public key bytes: err=%v len=%d", err, len(raw))
	}
	return map[string]any{
		"kty": "EC",
		"use": "sig",
		"alg": "ES256",
		"crv": "P-256",
		"kid": kid,
		"x":   base64.RawURLEncoding.EncodeToString(raw[1:33]),
		"y":   base64.RawURLEncoding.EncodeToString(raw[33:65]),
	}
}

func newAuthTestStore(t *testing.T) *store.SQLiteStore {
	t.Helper()
	st, err := store.OpenSQLite(context.Background(), store.SQLiteOptions{
		Path: filepath.Join(t.TempDir(), "auth.db"),
	})
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	t.Cleanup(func() {
		if err := st.Close(); err != nil {
			t.Errorf("close sqlite: %v", err)
		}
	})
	return st
}

func TestOIDCAuthMiddlewareRS256ES256RotationAndClaims(t *testing.T) {
	rsaKey1, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate rsa key 1: %v", err)
	}
	ecKey1, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate ec key 1: %v", err)
	}
	rsaKey2, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate rsa key 2: %v", err)
	}

	var (
		jwksMu      sync.RWMutex
		jwksKeys    = []map[string]any{rsaPublicJWK("rsa-1", &rsaKey1.PublicKey), ecPublicJWK(t, "ec-1", &ecKey1.PublicKey)}
		jwksFetches atomic.Int32
	)

	var idpSrv *httptest.Server
	idpSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/.well-known/openid-configuration":
			if err := json.NewEncoder(w).Encode(map[string]any{
				"issuer":   idpSrv.URL,
				"jwks_uri": idpSrv.URL + "/keys",
			}); err != nil {
				t.Errorf("encode discovery: %v", err)
			}
		case "/keys":
			jwksFetches.Add(1)
			jwksMu.RLock()
			keys := append([]map[string]any(nil), jwksKeys...)
			jwksMu.RUnlock()
			if err := json.NewEncoder(w).Encode(map[string]any{"keys": keys}); err != nil {
				t.Errorf("encode jwks: %v", err)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer idpSrv.Close()

	now := time.Date(2026, 11, 29, 2, 0, 0, 0, time.UTC)
	st := newAuthTestStore(t)
	auditLog, err := observability.NewAuditLogger(observability.AuditLoggerConfig{Now: func() time.Time { return now }})
	if err != nil {
		t.Fatalf("NewAuditLogger: %v", err)
	}

	// Seed a WaitingApproval run + checkpoint to test verified decidedBy stamping.
	if err := st.CreateRun(context.Background(), &store.Run{
		ID:         "run-oidc-approve",
		Namespace:  "faber",
		Name:       "run-oidc-approve",
		PolicyName: "ops-hygiene",
		RepoName:   "home-ops",
		Phase:      string(faberv1beta1.RunPhaseWaitingApproval),
		StartedAt:  now.Add(-5 * time.Minute),
	}); err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	if err := st.SaveCheckpoint(context.Background(), &store.Checkpoint{
		RunID:           "run-oidc-approve",
		PolicyNamespace: "faber",
		PolicyName:      "ops-hygiene",
		RepoName:        "home-ops",
		CheckpointBlob:  []byte(`{}`),
		Decision:        store.ApprovalDecisionPending,
		ExpiresAt:       now.Add(time.Hour),
	}); err != nil {
		t.Fatalf("SaveCheckpoint: %v", err)
	}

	srv, err := NewServer(ServerConfig{
		Store:   st,
		Audit:   auditLog,
		Version: "1.0.0-test",
		Now:     func() time.Time { return now },
		Auth: AuthConfig{
			Mode:               AuthModeOIDC,
			OIDCIssuerURL:      idpSrv.URL,
			OIDCAudience:       "faber-api",
			OIDCUsernameClaim:  "email",
			HTTPClient:         idpSrv.Client(),
			Now:                func() time.Time { return now },
			JWKSRefreshMinWait: 0,
		},
	})
	if err != nil {
		t.Fatalf("NewServer oidc: %v", err)
	}

	// 1. Unauthenticated paths remain accessible without a token.
	for _, pubPath := range []string{"/api/v1/health"} {
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, pubPath, nil))
		if rec.Code != http.StatusOK {
			t.Errorf("unauthenticated GET %s = %d, want 200", pubPath, rec.Code)
		}
	}
	// Former SPA paths are no longer public now that Proba serves the console.
	for _, closedPath := range []string{"/", "/assets/app.js", "/theme.js"} {
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, closedPath, nil))
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("unauthenticated GET %s = %d, want 401", closedPath, rec.Code)
		}
	}
	// Verify middleware directly allows /healthz, /readyz, /metrics.
	passthrough := srv.auth.middleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	for _, probePath := range []string{"/healthz", "/readyz", "/metrics"} {
		rec := httptest.NewRecorder()
		passthrough.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, probePath, nil))
		if rec.Code != http.StatusOK {
			t.Errorf("unauthenticated probe %s = %d, want 200", probePath, rec.Code)
		}
	}

	// 2. Protected endpoints reject missing tokens.
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/runs", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("missing token GET /api/v1/runs = %d, want 401", rec.Code)
	}

	// 3. Valid RS256 token passes and populates /api/v1/whoami.
	validRS := signRS256JWT(t, rsaKey1,
		map[string]any{"alg": "RS256", "kid": "rsa-1", "typ": "JWT"},
		map[string]any{
			"iss":    idpSrv.URL,
			"aud":    "faber-api",
			"sub":    "user-123",
			"email":  "jan@example.com",
			"groups": []string{"sre", "platform"},
			"exp":    now.Add(10 * time.Minute).Unix(),
			"nbf":    now.Add(-1 * time.Minute).Unix(),
		},
	)
	req := httptest.NewRequest(http.MethodGet, "/api/v1/whoami", nil)
	req.Header.Set("Authorization", "Bearer "+validRS)
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("valid RS256 GET /api/v1/whoami = %d, body=%s", rec.Code, rec.Body.String())
	}
	var who WhoAmIResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &who); err != nil {
		t.Fatalf("unmarshal whoami: %v", err)
	}
	if who.AuthMode != AuthModeOIDC || !who.Authenticated || who.Subject != "jan@example.com" || len(who.Groups) != 2 {
		t.Fatalf("unexpected whoami response: %+v", who)
	}

	// 4. Valid ES256 token (with aud array and email absent -> fallback to sub).
	validES := signES256JWT(t, ecKey1,
		map[string]any{"alg": "ES256", "kid": "ec-1", "typ": "JWT"},
		map[string]any{
			"iss": idpSrv.URL,
			"aud": []string{"other", "faber-api"},
			"sub": "svc-bot-42",
			"exp": now.Add(10 * time.Minute).Unix(),
		},
	)
	req = httptest.NewRequest(http.MethodGet, "/api/v1/whoami", nil)
	req.Header.Set("Authorization", "Bearer "+validES)
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("valid ES256 GET /api/v1/whoami = %d, body=%s", rec.Code, rec.Body.String())
	}
	var whoES WhoAmIResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &whoES); err != nil {
		t.Fatalf("unmarshal ES256 whoami: %v", err)
	}
	if whoES.Subject != "svc-bot-42" {
		t.Fatalf("ES256 fallback subject = %q, want svc-bot-42", whoES.Subject)
	}
	if jwksFetches.Load() != 1 {
		t.Fatalf("expected 1 cached JWKS fetch, got %d", jwksFetches.Load())
	}

	// 5. Key rotation: add rsa-2 to JWKS and verify refresh on unknown kid succeeds.
	jwksMu.Lock()
	jwksKeys = append(jwksKeys, rsaPublicJWK("rsa-2", &rsaKey2.PublicKey))
	jwksMu.Unlock()
	rotatedRS := signRS256JWT(t, rsaKey2,
		map[string]any{"alg": "RS256", "kid": "rsa-2", "typ": "JWT"},
		map[string]any{
			"iss":   idpSrv.URL,
			"aud":   "faber-api",
			"sub":   "rotated-user",
			"email": "rotated@example.com",
			"exp":   now.Add(10 * time.Minute).Unix(),
		},
	)
	req = httptest.NewRequest(http.MethodGet, "/api/v1/whoami", nil)
	req.Header.Set("Authorization", "Bearer "+rotatedRS)
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("rotated kid GET /api/v1/whoami = %d, body=%s", rec.Code, rec.Body.String())
	}
	if jwksFetches.Load() != 2 {
		t.Fatalf("expected 2 JWKS fetches after rotation, got %d", jwksFetches.Load())
	}

	// 6. Negative JWT validation cases: alg=none, wrong iss, wrong aud, expired, future nbf.
	algNoneHdr := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none","typ":"JWT"}`))
	algNonePay := base64.RawURLEncoding.EncodeToString([]byte(`{"iss":"` + idpSrv.URL + `","aud":"faber-api","sub":"evil","exp":9999999999}`))
	algNoneTok := algNoneHdr + "." + algNonePay + ".sig"

	badTokens := map[string]string{
		"alg=none": algNoneTok,
		"wrong iss": signRS256JWT(t, rsaKey1,
			map[string]any{"alg": "RS256", "kid": "rsa-1"},
			map[string]any{"iss": "https://evil.example", "aud": "faber-api", "sub": "u", "exp": now.Add(time.Minute).Unix()},
		),
		"wrong aud": signRS256JWT(t, rsaKey1,
			map[string]any{"alg": "RS256", "kid": "rsa-1"},
			map[string]any{"iss": idpSrv.URL, "aud": "wrong-aud", "sub": "u", "exp": now.Add(time.Minute).Unix()},
		),
		"expired": signRS256JWT(t, rsaKey1,
			map[string]any{"alg": "RS256", "kid": "rsa-1"},
			map[string]any{"iss": idpSrv.URL, "aud": "faber-api", "sub": "u", "exp": now.Add(-time.Second).Unix()},
		),
		"future nbf": signRS256JWT(t, rsaKey1,
			map[string]any{"alg": "RS256", "kid": "rsa-1"},
			map[string]any{"iss": idpSrv.URL, "aud": "faber-api", "sub": "u", "exp": now.Add(time.Hour).Unix(), "nbf": now.Add(time.Minute).Unix()},
		),
	}
	for name, tok := range badTokens {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/runs", nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("bad token %q returned %d, want 401", name, rec.Code)
		}
	}

	// 7. Approve endpoint MUST stamp verified Principal.Subject and ignore client-supplied actor.
	approveBody := bytes.NewBufferString(`{"actor":"spoofed-attacker","comment":"looks safe"}`)
	approveReq := httptest.NewRequest(http.MethodPost, "/api/v1/runs/run-oidc-approve/approve", approveBody)
	approveReq.Header.Set("Authorization", "Bearer "+validRS)
	approveRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(approveRec, approveReq)
	if approveRec.Code != http.StatusOK {
		t.Fatalf("POST approve = %d, body=%s", approveRec.Code, approveRec.Body.String())
	}
	var decResp ApprovalDecisionResponse
	if err := json.Unmarshal(approveRec.Body.Bytes(), &decResp); err != nil {
		t.Fatalf("unmarshal approve response: %v", err)
	}
	if decResp.DecidedBy != "jan@example.com" {
		t.Fatalf("decidedBy = %q, want verified principal jan@example.com", decResp.DecidedBy)
	}

	auditEvents, err := auditLog.Query(observability.AuditQuery{EventType: observability.AuditEventApprovalDecided})
	if err != nil || len(auditEvents) != 1 || auditEvents[0].Actor != "jan@example.com" {
		t.Fatalf("expected approval.decided audit event with actor jan@example.com, got %+v (err=%v)", auditEvents, err)
	}
}

type fakeK8sAuthenticator struct {
	tokens     map[string]authenticationv1.TokenReviewStatus
	allowCheck func(spec authorizationv1.SubjectAccessReviewSpec) (bool, string)
	sarCalls   []authorizationv1.SubjectAccessReviewSpec
	mu         sync.Mutex
}

func (f *fakeK8sAuthenticator) ReviewToken(_ context.Context, token string) (*authenticationv1.TokenReviewStatus, error) {
	if st, ok := f.tokens[token]; ok {
		cp := st
		return &cp, nil
	}
	return &authenticationv1.TokenReviewStatus{Authenticated: false}, nil
}

func (f *fakeK8sAuthenticator) CheckAccess(_ context.Context, spec authorizationv1.SubjectAccessReviewSpec) (bool, string, error) {
	f.mu.Lock()
	f.sarCalls = append(f.sarCalls, spec)
	f.mu.Unlock()
	if f.allowCheck != nil {
		ok, reason := f.allowCheck(spec)
		return ok, reason, nil
	}
	return false, "denied by default", nil
}

func TestK8sAuthTokenReviewAndSubjectAccessReview(t *testing.T) {
	now := time.Date(2026, 11, 29, 2, 30, 0, 0, time.UTC)
	st := newAuthTestStore(t)

	scheme := runtime.NewScheme()
	if err := faberv1beta1.AddToScheme(scheme); err != nil {
		t.Fatalf("AddToScheme: %v", err)
	}
	auto := &faberv1beta1.Automation{
		ObjectMeta: metav1.ObjectMeta{Name: "ops-hygiene", Namespace: "team-a"},
		Spec: faberv1beta1.AutomationSpec{
			PlaybookRef:    &faberv1beta1.LocalObjectRef{Name: "ops-hygiene-pb"},
			RepositoryRefs: []faberv1beta1.LocalObjectRef{{Name: "repo"}},
		},
	}
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(auto).Build()

	if err := st.CreateRun(context.Background(), &store.Run{
		ID:         "run-k8s-cancel",
		Namespace:  "team-a",
		Name:       "ops-hygiene-1",
		PolicyName: "ops-hygiene",
		RepoName:   "repo",
		Phase:      string(faberv1beta1.RunPhasePending),
		StartedAt:  now,
	}); err != nil {
		t.Fatalf("CreateRun cancel: %v", err)
	}
	if err := st.CreateRun(context.Background(), &store.Run{
		ID:         "run-k8s-reject",
		Namespace:  "team-a",
		Name:       "ops-hygiene-2",
		PolicyName: "ops-hygiene",
		RepoName:   "repo",
		Phase:      string(faberv1beta1.RunPhaseWaitingApproval),
		StartedAt:  now,
	}); err != nil {
		t.Fatalf("CreateRun reject: %v", err)
	}
	if err := st.SaveCheckpoint(context.Background(), &store.Checkpoint{
		RunID:           "run-k8s-reject",
		PolicyNamespace: "team-a",
		PolicyName:      "ops-hygiene",
		RepoName:        "repo",
		CheckpointBlob:  []byte(`{}`),
		Decision:        store.ApprovalDecisionPending,
		ExpiresAt:       now.Add(time.Hour),
	}); err != nil {
		t.Fatalf("SaveCheckpoint: %v", err)
	}

	fakeAuth := &fakeK8sAuthenticator{
		tokens: map[string]authenticationv1.TokenReviewStatus{
			"viewer-tok": {
				Authenticated: true,
				User:          authenticationv1.UserInfo{Username: "system:serviceaccount:team-a:viewer", Groups: []string{"viewers"}},
			},
			"admin-tok": {
				Authenticated: true,
				User:          authenticationv1.UserInfo{Username: "system:serviceaccount:team-a:admin", Groups: []string{"admins"}},
			},
		},
		allowCheck: func(spec authorizationv1.SubjectAccessReviewSpec) (bool, string) {
			if spec.ResourceAttributes == nil ||
				spec.ResourceAttributes.Group != "faberops.dev" ||
				spec.ResourceAttributes.Resource != "automationruns" ||
				spec.ResourceAttributes.Namespace != "team-a" {
				return false, "wrong scope"
			}
			for _, g := range spec.Groups {
				if g == "admins" {
					return true, ""
				}
			}
			return false, "viewer cannot mutate automationruns"
		},
	}

	srv, err := NewServer(ServerConfig{
		Store:     st,
		K8sReader: k8sClient,
		K8sClient: k8sClient,
		Now:       func() time.Time { return now },
		Auth: AuthConfig{
			Mode:             AuthModeK8s,
			K8sAuthenticator: fakeAuth,
		},
	})
	if err != nil {
		t.Fatalf("NewServer k8s: %v", err)
	}

	// Invalid token -> 401.
	req := httptest.NewRequest(http.MethodGet, "/api/v1/whoami", nil)
	req.Header.Set("Authorization", "Bearer bad-tok")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("invalid k8s token = %d, want 401", rec.Code)
	}

	// Viewer token -> 200 on whoami and read endpoints, 403 on all mutating endpoints.
	req = httptest.NewRequest(http.MethodGet, "/api/v1/whoami", nil)
	req.Header.Set("Authorization", "Bearer viewer-tok")
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("viewer whoami = %d, want 200", rec.Code)
	}

	mutatingReqs := []struct {
		name string
		path string
		body string
	}{
		{name: "trigger", path: "/api/v1/policies/ops-hygiene/runs", body: `{"dryRun":true}`},
		{name: "cancel", path: "/api/v1/runs/run-k8s-cancel/cancel", body: ``},
		{name: "reject", path: "/api/v1/runs/run-k8s-reject/reject", body: `{"actor":"spoof","comment":"nope"}`},
		{name: "invoke", path: "/v1/invoke/ops-hygiene", body: `{"dryRun":true}`},
		{name: "mcp tools/call", path: "/mcp", body: `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"faber_invoke_ops_hygiene","arguments":{"dryRun":true}}}`},
	}
	for _, tc := range mutatingReqs {
		mReq := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.body))
		mReq.Header.Set("Authorization", "Bearer viewer-tok")
		mRec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(mRec, mReq)
		if mRec.Code != http.StatusForbidden {
			t.Errorf("viewer POST %s (%s) = %d, want 403 (body=%s)", tc.path, tc.name, mRec.Code, mRec.Body.String())
		}
	}

	// Admin token -> allowed on trigger, cancel, reject (with verified decidedBy).
	trigReq := httptest.NewRequest(http.MethodPost, "/api/v1/policies/ops-hygiene/runs", strings.NewReader(`{"dryRun":true}`))
	trigReq.Header.Set("Authorization", "Bearer admin-tok")
	trigRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(trigRec, trigReq)
	if trigRec.Code != http.StatusCreated {
		t.Fatalf("admin POST trigger = %d, want 201 (body=%s)", trigRec.Code, trigRec.Body.String())
	}

	rejReq := httptest.NewRequest(http.MethodPost, "/api/v1/runs/run-k8s-reject/reject", strings.NewReader(`{"actor":"fake-client","comment":"denied"}`))
	rejReq.Header.Set("Authorization", "Bearer admin-tok")
	rejRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rejRec, rejReq)
	if rejRec.Code != http.StatusOK {
		t.Fatalf("admin POST reject = %d, want 200 (body=%s)", rejRec.Code, rejRec.Body.String())
	}
	var rejResp ApprovalDecisionResponse
	if err := json.Unmarshal(rejRec.Body.Bytes(), &rejResp); err != nil {
		t.Fatalf("unmarshal reject response: %v", err)
	}
	if rejResp.DecidedBy != "system:serviceaccount:team-a:admin" {
		t.Fatalf("k8s reject decidedBy = %q, want verified SA subject", rejResp.DecidedBy)
	}
}

func TestAuditEndpointAndWhoAmIAuthModeNoneAndOpenAPI(t *testing.T) {
	now := time.Date(2026, 11, 29, 3, 0, 0, 0, time.UTC)
	st := newAuthTestStore(t)
	auditLog, err := observability.NewAuditLogger(observability.AuditLoggerConfig{Now: func() time.Time { return now }})
	if err != nil {
		t.Fatalf("NewAuditLogger: %v", err)
	}
	auditLog.Record(observability.AuditEvent{
		Timestamp: now.Add(-2 * time.Hour),
		EventType: observability.AuditEventTriggerAccepted,
		Namespace: "faber",
		Policy:    "ops-hygiene",
		RunID:     "r1",
		Outcome:   "accepted",
	})
	auditLog.Record(observability.AuditEvent{
		Timestamp: now.Add(-10 * time.Minute),
		EventType: observability.AuditEventPRSynced,
		Namespace: "team-a",
		Policy:    "flux-fixer",
		RunID:     "r2",
		CommitSHA: "deadbeef",
		PRURL:     "https://github.com/org/repo/pull/7",
		Outcome:   "open",
	})

	srv, err := NewServer(ServerConfig{
		Store:   st,
		Audit:   auditLog,
		Version: "1.0.0",
		Now:     func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewServer none: %v", err)
	}

	// 1. whoami in auth-mode=none returns authenticated=false.
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/whoami", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/whoami = %d, want 200", rec.Code)
	}
	var who WhoAmIResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &who); err != nil {
		t.Fatalf("unmarshal none whoami: %v", err)
	}
	if who.AuthMode != AuthModeNone || who.Authenticated {
		t.Fatalf("unexpected auth-mode=none whoami: %+v", who)
	}

	// 2. GET /api/v1/audit JSON envelope + filters.
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/audit?policy=flux-fixer&since=1h", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/audit = %d, body=%s", rec.Code, rec.Body.String())
	}
	var env struct {
		Items []observability.AuditEvent `json:"items"`
		Count int                        `json:"count"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("unmarshal audit envelope: %v", err)
	}
	if env.Count != 1 || len(env.Items) != 1 || env.Items[0].CommitSHA != "deadbeef" {
		t.Fatalf("unexpected audit envelope: %+v", env)
	}

	// 3. GET /api/v1/audit?format=jsonl and Accept: application/x-ndjson return raw JSONL.
	for _, tc := range []struct {
		url    string
		accept string
	}{
		{url: "/api/v1/audit?format=jsonl"},
		{url: "/api/v1/audit", accept: "application/x-ndjson"},
	} {
		req := httptest.NewRequest(http.MethodGet, tc.url, nil)
		if tc.accept != "" {
			req.Header.Set("Accept", tc.accept)
		}
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s = %d", tc.url, rec.Code)
		}
		if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "application/x-ndjson") {
			t.Errorf("GET %s Content-Type = %q, want application/x-ndjson", tc.url, ct)
		}
		lines := strings.Split(strings.TrimSpace(rec.Body.String()), "\n")
		if len(lines) != 2 {
			t.Fatalf("GET %s lines = %d, want 2", tc.url, len(lines))
		}
	}

	// 4. OpenAPI spec documents /api/v1/whoami and /api/v1/audit.
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/openapi.json", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /openapi.json = %d", rec.Code)
	}
	var doc map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
		t.Fatalf("unmarshal openapi: %v", err)
	}
	paths, ok := doc["paths"].(map[string]any)
	if !ok {
		t.Fatalf("openapi.json missing paths map")
	}
	for _, wantPath := range []string{"/api/v1/whoami", "/api/v1/audit"} {
		if _, ok := paths[wantPath]; !ok {
			t.Errorf("openapi.json missing path %s", wantPath)
		}
	}
}

func TestK8sAuthEnforcesSubjectAccessReviewOnReadEndpoints(t *testing.T) {
	now := time.Date(2026, 11, 30, 9, 0, 0, 0, time.UTC)
	st := newAuthTestStore(t)
	auditLog, err := observability.NewAuditLogger(observability.AuditLoggerConfig{Now: func() time.Time { return now }})
	if err != nil {
		t.Fatalf("NewAuditLogger: %v", err)
	}

	scheme := runtime.NewScheme()
	if err := faberv1beta1.AddToScheme(scheme); err != nil {
		t.Fatalf("AddToScheme: %v", err)
	}
	auto := &faberv1beta1.Automation{
		ObjectMeta: metav1.ObjectMeta{Name: "ops-hygiene", Namespace: "team-a"},
		Spec: faberv1beta1.AutomationSpec{
			PlaybookRef:    &faberv1beta1.LocalObjectRef{Name: "ops-hygiene-pb"},
			RepositoryRefs: []faberv1beta1.LocalObjectRef{{Name: "repo"}},
		},
	}
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(auto).Build()

	if err := st.CreateRun(context.Background(), &store.Run{
		ID:         "run-read-1",
		Namespace:  "team-a",
		Name:       "ops-hygiene-1",
		PolicyName: "ops-hygiene",
		RepoName:   "repo",
		Phase:      string(faberv1beta1.RunPhaseSucceeded),
		StartedAt:  now,
	}); err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	art := &store.Artifact{
		RunID:       "run-read-1",
		Kind:        store.ArtifactKindGitDiff,
		ContentType: "text/plain",
		Body:        []byte("+secret-diff\n"),
	}
	if err := st.PutArtifact(context.Background(), art); err != nil {
		t.Fatalf("PutArtifact: %v", err)
	}

	fakeAuth := &fakeK8sAuthenticator{
		tokens: map[string]authenticationv1.TokenReviewStatus{
			"zero-priv-tok": {
				Authenticated: true,
				User:          authenticationv1.UserInfo{Username: "system:serviceaccount:default:default", Groups: []string{"system:authenticated"}},
			},
			"reader-tok": {
				Authenticated: true,
				User:          authenticationv1.UserInfo{Username: "system:serviceaccount:team-a:reader", Groups: []string{"readers"}},
			},
		},
		allowCheck: func(spec authorizationv1.SubjectAccessReviewSpec) (bool, string) {
			if spec.ResourceAttributes == nil {
				return false, "missing attributes"
			}
			for _, g := range spec.Groups {
				if g == "readers" && (spec.ResourceAttributes.Verb == "get" || spec.ResourceAttributes.Verb == "list") {
					return true, ""
				}
			}
			return false, "no read permission"
		},
	}

	srv, err := NewServer(ServerConfig{
		Store:     st,
		Audit:     auditLog,
		K8sReader: k8sClient,
		K8sClient: k8sClient,
		Now:       func() time.Time { return now },
		Auth: AuthConfig{
			Mode:             AuthModeK8s,
			K8sAuthenticator: fakeAuth,
		},
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	readEndpoints := []struct {
		method string
		path   string
		body   string
	}{
		{method: http.MethodGet, path: "/api/v1/overview"},
		{method: http.MethodGet, path: "/api/v1/runs"},
		{method: http.MethodGet, path: "/api/v1/runs/run-read-1"},
		{method: http.MethodGet, path: "/api/v1/artifacts/" + art.ID},
		{method: http.MethodGet, path: "/api/v1/audit"},
		{method: http.MethodGet, path: "/api/v1/policies"},
		{method: http.MethodGet, path: "/api/v1/repositories"},
		{method: http.MethodGet, path: "/api/v1/events"},
		{method: http.MethodGet, path: "/openapi.json"},
		{method: http.MethodPost, path: "/mcp", body: `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`},
	}

	// Zero-privilege ServiceAccount must receive 403 on every read endpoint.
	for _, ep := range readEndpoints {
		req := httptest.NewRequest(ep.method, ep.path, strings.NewReader(ep.body))
		req.Header.Set("Authorization", "Bearer zero-priv-tok")
		if ep.body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Errorf("zero-priv %s %s = %d, want 403 (body=%s)", ep.method, ep.path, rec.Code, rec.Body.String())
		}
	}

	// Authorized reader ServiceAccount receives 200 on read endpoints.
	for _, path := range []string{"/api/v1/runs", "/api/v1/runs/run-read-1", "/api/v1/artifacts/" + art.ID, "/api/v1/audit"} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("Authorization", "Bearer reader-tok")
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Errorf("reader GET %s = %d, want 200 (body=%s)", path, rec.Code, rec.Body.String())
		}
	}
}

func TestK8sAuthScopesEventReplayAndLiveStreamToAuthorizedNamespaces(t *testing.T) {
	st := newAuthTestStore(t)
	for _, ns := range []string{"team-a", "team-b"} {
		if err := st.CreateRun(t.Context(), &store.Run{ID: "run-" + ns, Namespace: ns, Name: "run", PolicyName: "policy", Phase: "Running"}); err != nil {
			t.Fatal(err)
		}
	}
	publish := func(namespace, eventType string) int64 {
		t.Helper()
		ev, err := st.Publish(t.Context(), store.RunEvent{RunID: "run-" + namespace, Type: eventType})
		if err != nil {
			t.Fatal(err)
		}
		return ev.ID
	}
	fakeAuth := &fakeK8sAuthenticator{
		tokens: map[string]authenticationv1.TokenReviewStatus{"reader": {
			Authenticated: true, User: authenticationv1.UserInfo{Username: "reader"},
		}},
		allowCheck: func(spec authorizationv1.SubjectAccessReviewSpec) (bool, string) {
			a := spec.ResourceAttributes
			return a != nil && a.Resource == "automationruns" && a.Namespace == "team-a" && a.Verb == "list", "namespace not allowed"
		},
	}
	srv, err := NewServer(ServerConfig{Store: st, WatchNamespaces: []string{"team-a", "team-b"}, Auth: AuthConfig{
		Mode: AuthModeK8s, K8sAuthenticator: fakeAuth,
	}})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	get := func(path string) *http.Response {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		t.Cleanup(cancel)
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/api/v1/events"+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer reader")
		resp, err := ts.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := resp.Body.Close(); err != nil {
				t.Errorf("close SSE response: %v", err)
			}
		})
		return resp
	}
	if resp := get("?namespace=team-a&runId=run-team-b"); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("cross-namespace runId status = %d, want 404", resp.StatusCode)
	}
	for _, query := range []string{"?namespace=team-a&", "?"} {
		afterID := publish("team-a", "start")
		publish("team-b", "private.replay")
		publish("team-a", "allowed.replay")
		resp := get(fmt.Sprintf("%safterId=%d", query, afterID))
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("event stream status = %d, want 200", resp.StatusCode)
		}
		scan := bufio.NewScanner(resp.Body)
		readEventType := func() string {
			t.Helper()
			for scan.Scan() {
				if eventType, ok := strings.CutPrefix(scan.Text(), "event: "); ok {
					return eventType
				}
			}
			t.Fatalf("expected event, scanner error: %v", scan.Err())
			return ""
		}
		if got := readEventType(); got != "allowed.replay" {
			t.Fatalf("first replayed event = %q, want allowed.replay", got)
		}
		publish("team-b", "private.live")
		publish("team-a", "allowed.live")
		if got := readEventType(); got != "allowed.live" {
			t.Fatalf("first live event = %q, want allowed.live", got)
		}
	}
}

func TestOIDCCachedSigningKeyDoesNotWaitForJWKSRefresh(t *testing.T) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	jwks, err := json.Marshal(map[string]any{"keys": []any{ecPublicJWK(t, "cached", &key.PublicKey)}})
	if err != nil {
		t.Fatal(err)
	}
	var requests atomic.Int32
	refreshStarted := make(chan struct{})
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if requests.Add(1) == 1 {
			if _, err := w.Write(jwks); err != nil {
				t.Errorf("write JWKS: %v", err)
			}
			return
		}
		close(refreshStarted)
		<-r.Context().Done()
	}))
	defer ts.Close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	verifier, err := newOIDCVerifier(AuthConfig{OIDCIssuerURL: ts.URL, OIDCJWKSURL: ts.URL, OIDCAudience: "console", Now: time.Now})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := verifier.resolveKey(ctx, "cached", "ES256"); err != nil {
		t.Fatal(err)
	}
	unknownDone := make(chan error, 1)
	go func() {
		_, err := verifier.resolveKey(ctx, "unknown", "ES256")
		unknownDone <- err
	}()
	select {
	case <-refreshStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("JWKS refresh did not start")
	}
	cachedDone := make(chan error, 1)
	go func() {
		_, err := verifier.resolveKey(ctx, "cached", "ES256")
		cachedDone <- err
	}()
	select {
	case err := <-cachedDone:
		if err != nil {
			t.Fatalf("cached signing key unavailable during refresh: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("cached signing key blocked on an in-flight JWKS request")
	}
	cancel()
	if err := <-unknownDone; err == nil {
		t.Fatal("unknown signing key was accepted")
	}
}

func TestOIDCGroupRBACDiscoveryIssuerAndRSAKeySize(t *testing.T) {
	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate 2048-bit RSA key: %v", err)
	}
	weakRSAKey, err := rsa.GenerateKey(rand.Reader, 1024)
	if err != nil {
		t.Fatalf("generate 1024-bit RSA key: %v", err)
	}

	// 1. parseJWKPublicKey rejects RSA modulus < 2048 bits.
	weakRaw := rsaPublicJWK("weak-rsa", &weakRSAKey.PublicKey)
	weakN, okN := weakRaw["n"].(string)
	weakE, okE := weakRaw["e"].(string)
	if !okN || !okE {
		t.Fatalf("unexpected weak JWK fields: %+v", weakRaw)
	}
	if _, err := parseJWKPublicKey(jwkRaw{
		Kty: "RSA",
		Kid: "weak-rsa",
		N:   weakN,
		E:   weakE,
	}); err == nil || !strings.Contains(err.Error(), "below minimum 2048") {
		t.Fatalf("expected weak 1024-bit RSA key rejection, got err=%v", err)
	}

	// 2. discoverJWKSURL rejects mismatched discovery issuer.
	var mismatchSrv *httptest.Server
	mismatchSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/.well-known/openid-configuration" {
			if encErr := json.NewEncoder(w).Encode(map[string]any{
				"issuer":   "https://spoofed-issuer.example",
				"jwks_uri": mismatchSrv.URL + "/jwks.json",
			}); encErr != nil {
				t.Errorf("encode mismatch discovery: %v", encErr)
			}
			return
		}
		http.NotFound(w, r)
	}))
	defer mismatchSrv.Close()

	badVer, err := newOIDCVerifier(AuthConfig{
		Mode:          AuthModeOIDC,
		OIDCIssuerURL: mismatchSrv.URL,
		OIDCAudience:  "faber-api",
		HTTPClient:    mismatchSrv.Client(),
	})
	if err != nil {
		t.Fatalf("newOIDCVerifier: %v", err)
	}
	if _, err := badVer.discoverJWKSURL(context.Background()); err == nil || !strings.Contains(err.Error(), "does not match configured issuer") {
		t.Fatalf("expected discovery issuer mismatch error, got %v", err)
	}

	// 3. OIDC group-based RBAC enforces OIDCAllowedGroups and OIDCMutationGroups.
	now := time.Date(2026, 11, 30, 9, 30, 0, 0, time.UTC)
	var idpSrv *httptest.Server
	idpSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/.well-known/openid-configuration":
			if encErr := json.NewEncoder(w).Encode(map[string]any{
				"issuer":   idpSrv.URL,
				"jwks_uri": idpSrv.URL + "/jwks.json",
			}); encErr != nil {
				t.Errorf("encode discovery: %v", encErr)
			}
		case "/jwks.json":
			if encErr := json.NewEncoder(w).Encode(map[string]any{
				"keys": []map[string]any{rsaPublicJWK("rsa-1", &rsaKey.PublicKey)},
			}); encErr != nil {
				t.Errorf("encode jwks: %v", encErr)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer idpSrv.Close()

	st := newAuthTestStore(t)
	if err := st.CreateRun(context.Background(), &store.Run{
		ID:         "run-oidc-rbac",
		Namespace:  "faber",
		Name:       "run-oidc-rbac",
		PolicyName: "ops-hygiene",
		Phase:      string(faberv1beta1.RunPhaseWaitingApproval),
		StartedAt:  now,
	}); err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	if err := st.SaveCheckpoint(context.Background(), &store.Checkpoint{
		RunID:           "run-oidc-rbac",
		PolicyNamespace: "faber",
		PolicyName:      "ops-hygiene",
		RepoName:        "home-ops",
		CheckpointBlob:  []byte(`{}`),
		Decision:        store.ApprovalDecisionPending,
		ExpiresAt:       now.Add(time.Hour),
	}); err != nil {
		t.Fatalf("SaveCheckpoint: %v", err)
	}

	srv, err := NewServer(ServerConfig{
		Store: st,
		Now:   func() time.Time { return now },
		Auth: AuthConfig{
			Mode:               AuthModeOIDC,
			OIDCIssuerURL:      idpSrv.URL,
			OIDCAudience:       "faber-api",
			OIDCAllowedGroups:  []string{"faber-viewers"},
			OIDCMutationGroups: []string{"faber-admins"},
			HTTPClient:         idpSrv.Client(),
			Now:                func() time.Time { return now },
		},
	})
	if err != nil {
		t.Fatalf("NewServer oidc rbac: %v", err)
	}

	makeTok := func(sub string, groups []string) string {
		return signRS256JWT(t, rsaKey,
			map[string]any{"alg": "RS256", "kid": "rsa-1", "typ": "JWT"},
			map[string]any{
				"iss":    idpSrv.URL,
				"aud":    "faber-api",
				"sub":    sub,
				"email":  sub + "@example.com",
				"groups": groups,
				"exp":    now.Add(10 * time.Minute).Unix(),
			},
		)
	}

	outsiderTok := makeTok("outsider", []string{"marketing"})
	viewerTok := makeTok("viewer", []string{"faber-viewers"})
	adminTok := makeTok("admin", []string{"faber-admins"})

	// Outsider: denied on both read and mutation.
	for _, tc := range []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodGet, "/api/v1/runs", ""},
		{http.MethodPost, "/api/v1/runs/run-oidc-rbac/reject", `{"comment":"nope"}`},
	} {
		req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
		req.Header.Set("Authorization", "Bearer "+outsiderTok)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("outsider %s %s = %d, want 403 (body=%s)", tc.method, tc.path, rec.Code, rec.Body.String())
		}
	}

	// Viewer: allowed on read (200), denied on mutation (403).
	readReq := httptest.NewRequest(http.MethodGet, "/api/v1/runs", nil)
	readReq.Header.Set("Authorization", "Bearer "+viewerTok)
	readRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(readRec, readReq)
	if readRec.Code != http.StatusOK {
		t.Fatalf("viewer GET /api/v1/runs = %d, want 200", readRec.Code)
	}
	mutReq := httptest.NewRequest(http.MethodPost, "/api/v1/runs/run-oidc-rbac/reject", strings.NewReader(`{"comment":"nope"}`))
	mutReq.Header.Set("Authorization", "Bearer "+viewerTok)
	mutRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(mutRec, mutReq)
	if mutRec.Code != http.StatusForbidden {
		t.Fatalf("viewer POST reject = %d, want 403", mutRec.Code)
	}

	// Admin: allowed on both read (200) and mutation (200).
	admRead := httptest.NewRequest(http.MethodGet, "/api/v1/runs", nil)
	admRead.Header.Set("Authorization", "Bearer "+adminTok)
	admReadRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(admReadRec, admRead)
	if admReadRec.Code != http.StatusOK {
		t.Fatalf("admin GET /api/v1/runs = %d, want 200", admReadRec.Code)
	}
	admMut := httptest.NewRequest(http.MethodPost, "/api/v1/runs/run-oidc-rbac/reject", strings.NewReader(`{"comment":"ok"}`))
	admMut.Header.Set("Authorization", "Bearer "+adminTok)
	admMutRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(admMutRec, admMut)
	if admMutRec.Code != http.StatusOK {
		t.Fatalf("admin POST reject = %d, want 200 (body=%s)", admMutRec.Code, admMutRec.Body.String())
	}
}
