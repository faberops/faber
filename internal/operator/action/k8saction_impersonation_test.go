package action

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/operator/effective"
)

func TestBuildImpersonatedRESTConfig(t *testing.T) {
	base := &rest.Config{Host: "https://127.0.0.1:6443"}

	cfg, actor, err := BuildImpersonatedRESTConfig(base, ImpersonationConfig{
		Enabled: true,
		Groups:  []string{"faber-actors"},
	}, "ops", "restart-checkout")
	if err != nil {
		t.Fatalf("BuildImpersonatedRESTConfig: %v", err)
	}
	if actor != "faber-actor-restart-checkout" {
		t.Fatalf("actor = %q, want faber-actor-restart-checkout", actor)
	}
	if cfg.Impersonate.UserName != "faber-actor-restart-checkout" {
		t.Fatalf("Impersonate.UserName = %q", cfg.Impersonate.UserName)
	}
	if len(cfg.Impersonate.Groups) != 1 || cfg.Impersonate.Groups[0] != "faber-actors" {
		t.Fatalf("Impersonate.Groups = %+v", cfg.Impersonate.Groups)
	}
	if base.Impersonate.UserName != "" {
		t.Fatal("base rest.Config must not be mutated")
	}

	nsCfg, nsActor, err := BuildImpersonatedRESTConfig(base, ImpersonationConfig{
		Enabled:          true,
		IncludeNamespace: true,
	}, "payments", "scale-api")
	if err != nil {
		t.Fatalf("BuildImpersonatedRESTConfig with namespace: %v", err)
	}
	if nsActor != "faber-actor-payments-scale-api" || nsCfg.Impersonate.UserName != "faber-actor-payments-scale-api" {
		t.Fatalf("unexpected namespaced actor: %q / %q", nsActor, nsCfg.Impersonate.UserName)
	}
}

func TestK8sActionImpersonationHeadersAndEvidence(t *testing.T) {
	var (
		mu              sync.Mutex
		observedHeaders []string
		observedGroups  []string
		observedMethods []string
		dryRunSeen      bool
		livePatchSeen   bool
	)

	replicas := int32(2)
	dep := &appsv1.Deployment{
		TypeMeta: metav1.TypeMeta{APIVersion: "apps/v1", Kind: "Deployment"},
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "payments",
			Name:      "checkout-api",
		},
		Spec: appsv1.DeploymentSpec{
			Replicas: &replicas,
		},
	}

	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		observedHeaders = append(observedHeaders, r.Header.Get("Impersonate-User"))
		observedGroups = append(observedGroups, r.Header.Get("Impersonate-Group"))
		observedMethods = append(observedMethods, r.Method+" "+r.URL.Path)
		if r.Method == http.MethodPatch {
			if r.URL.Query().Get("dryRun") == metav1.DryRunAll {
				dryRunSeen = true
			} else {
				livePatchSeen = true
			}
		}
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/selfsubjectaccessreviews"):
			resp := &authorizationv1.SelfSubjectAccessReview{
				TypeMeta: metav1.TypeMeta{APIVersion: "authorization.k8s.io/v1", Kind: "SelfSubjectAccessReview"},
				Status:   authorizationv1.SubjectAccessReviewStatus{Allowed: true},
			}
			if encErr := json.NewEncoder(w).Encode(resp); encErr != nil {
				t.Errorf("encode SSAR: %v", encErr)
			}
		case strings.HasSuffix(r.URL.Path, "/deployments/checkout-api"):
			if encErr := json.NewEncoder(w).Encode(dep); encErr != nil {
				t.Errorf("encode deployment: %v", encErr)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer apiSrv.Close()

	restCfg := &rest.Config{
		Host: apiSrv.URL,
	}

	exec, err := NewK8sActionExecutor(K8sActionExecutorConfig{
		RESTConfig: restCfg,
		Impersonation: ImpersonationConfig{
			Enabled: true,
			Groups:  []string{"faber:automations"},
		},
		Now: func() time.Time { return time.Date(2026, 12, 1, 15, 30, 0, 0, time.UTC) },
	})
	if err != nil {
		t.Fatalf("NewK8sActionExecutor: %v", err)
	}

	router := NewRouter(RouterConfig{
		K8sExecutor: exec,
		Now:         func() time.Time { return time.Date(2026, 12, 1, 15, 30, 0, 0, time.UTC) },
	})

	exitZero := int32(0)
	secPass := true
	evIn := &effective.EvidenceInput{
		InputsDigest:      "sha256:1111",
		ValidatorCommand:  "k8s_action dryRun=All",
		ValidatorExitCode: 0,
		SecretScanPassed:  true,
	}
	baseEv := &faberv1beta1.EvidenceStatus{
		VerdictDigest:     effective.ComputeVerdictDigest(*evIn),
		ValidatorCommand:  evIn.ValidatorCommand,
		ValidatorExitCode: &exitZero,
		SecretScanPassed:  &secPass,
	}

	targetReplicas := int32(3)
	act := &faberv1beta1.PlaybookAction{
		Name:          "scale-checkout",
		Kind:          faberv1beta1.ActionKindK8sAction,
		Ceiling:       faberv1beta1.TrustLevelAuto,
		K8sOperations: []faberv1beta1.K8sActionOperation{faberv1beta1.K8sActionOperationScale},
		BlastRadius: &faberv1beta1.BlastRadius{
			Kinds:      []string{"Deployment"},
			Namespaces: []string{"payments"},
			MaxObjects: 1,
		},
	}
	tp := &faberv1beta1.TrustPolicy{
		Spec: faberv1beta1.TrustPolicySpec{
			DefaultCeiling: faberv1beta1.TrustLevelAuto,
		},
	}

	res, err := router.Dispatch(context.Background(), DispatchRequest{
		ActionName:       act.Name,
		Action:           act,
		ActionKind:       faberv1beta1.ActionKindK8sAction,
		RequestedTrust:   faberv1beta1.TrustLevelAuto,
		PlaybookVerified: true,
		TrustPolicy:      tp,
		EarnedTrust:      faberv1beta1.TrustLevelAuto,
		Evidence:         baseEv,
		EvidenceInput:    evIn,
		K8sAction: &K8sActionRequest{
			Operation:           faberv1beta1.K8sActionOperationScale,
			Targets:             []K8sActionTarget{{Kind: "Deployment", Namespace: "payments", Name: "checkout-api"}},
			Replicas:            &targetReplicas,
			AutomationNamespace: "ops",
			AutomationName:      "scale-checkout",
		},
	})
	if err != nil {
		t.Fatalf("Router.Dispatch: %v", err)
	}
	if res.K8sResult == nil || res.K8sResult.ImpersonatedActor != "faber-actor-scale-checkout" {
		t.Fatalf("expected ImpersonatedActor=faber-actor-scale-checkout, got %+v", res.K8sResult)
	}
	if res.Evidence == nil || !strings.Contains(res.Evidence.ValidatorCommand, "faber-actor-scale-checkout") {
		t.Fatalf("expected impersonated actor recorded in status.evidence, got %+v", res.Evidence)
	}
	if res.Evidence.VerdictDigest == baseEv.VerdictDigest {
		t.Fatal("expected sealed verdictDigest to incorporate dryRun=All and impersonated actor")
	}

	mu.Lock()
	defer mu.Unlock()
	if !dryRunSeen || !livePatchSeen {
		t.Fatalf("expected both dryRun=All (%v) and live patch (%v)", dryRunSeen, livePatchSeen)
	}
	if len(observedHeaders) == 0 {
		t.Fatal("expected K8s API calls to be observed")
	}
	for i, h := range observedHeaders {
		if h != "faber-actor-scale-checkout" {
			t.Fatalf("request[%d] (%s) Impersonate-User = %q, want faber-actor-scale-checkout", i, observedMethods[i], h)
		}
		if observedGroups[i] != "faber:automations" {
			t.Fatalf("request[%d] (%s) Impersonate-Group = %q, want faber:automations", i, observedMethods[i], observedGroups[i])
		}
	}
}
