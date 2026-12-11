package controller

import (
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
)

func TestCredentialSecretWatchReconcilesReferences(t *testing.T) {
	const namespace = "release"
	ctx := t.Context()
	ref := faberv1beta1.SecretKeyRef{Name: "shared", Key: "credential"}
	conn := &faberv1beta1.Connector{
		ObjectMeta: metav1.ObjectMeta{Name: "model", Namespace: namespace},
		Spec:       faberv1beta1.ConnectorSpec{Type: faberv1beta1.ConnectorTypeLLM, URL: "https://llm.example", SecretRef: &ref},
	}
	tokenRepo := makeTestRepository(namespace, "with-token")
	tokenRepo.Spec.Forge.TokenSecretRef = &ref
	tokenRepo.Spec.Forge.GitHubApp = nil
	appRepo := makeTestRepository(namespace, "with-app")
	appRepo.Spec.Forge.TokenSecretRef = nil
	appRepo.Spec.Forge.GitHubApp = &faberv1beta1.GitHubAppAuth{SecretRef: ref}
	other := conn.DeepCopy()
	other.Namespace = "another-team"
	cl := newFakeClient(t, newTestScheme(t), conn, tokenRepo, appRepo, other)
	connectors := &ConnectorReconciler{Client: cl, SecretWatchNamespace: namespace}
	repositories := &RepositoryReconciler{Client: cl, SecretWatchNamespace: namespace}
	check := func(cReqs, rReqs []ctrl.Request, wantReady bool) {
		t.Helper()
		for _, req := range cReqs {
			res, err := connectors.Reconcile(ctx, req)
			if err != nil || (!wantReady && res.RequeueAfter <= 0) {
				t.Fatalf("connector reconcile: %+v, %v", res, err)
			}
			var got faberv1beta1.Connector
			if err := cl.Get(ctx, req.NamespacedName, &got); err != nil || got.Status.Ready != wantReady {
				t.Fatalf("connector Ready = %t, %v, want %t", got.Status.Ready, err, wantReady)
			}
		}
		for _, req := range rReqs {
			res, err := repositories.Reconcile(ctx, req)
			if err != nil || (!wantReady && res.RequeueAfter <= 0) {
				t.Fatalf("repository reconcile: %+v, %v", res, err)
			}
			var got faberv1beta1.Repository
			if err := cl.Get(ctx, req.NamespacedName, &got); err != nil || got.Status.Ready != wantReady {
				t.Fatalf("repository Ready = %t, %v, want %t", got.Status.Ready, err, wantReady)
			}
		}
	}

	check([]ctrl.Request{{NamespacedName: client.ObjectKeyFromObject(conn)}}, []ctrl.Request{
		{NamespacedName: client.ObjectKeyFromObject(tokenRepo)}, {NamespacedName: client.ObjectKeyFromObject(appRepo)},
	}, false)
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: ref.Name, Namespace: namespace}, Data: map[string][]byte{ref.Key: []byte("test-credential")}}
	if err := cl.Create(ctx, secret); err != nil {
		t.Fatal(err)
	}
	cReqs, rReqs := connectors.requestsForSecret(ctx, secret), repositories.requestsForSecret(ctx, secret)
	if len(cReqs) != 1 || cReqs[0].Namespace != namespace || len(rReqs) != 2 {
		t.Fatalf("unexpected Secret watch requests: %v, %v", cReqs, rReqs)
	}
	check(cReqs, rReqs, true)
	secret.Data[ref.Key] = nil
	if err := cl.Update(ctx, secret); err != nil {
		t.Fatal(err)
	}
	check(connectors.requestsForSecret(ctx, secret), repositories.requestsForSecret(ctx, secret), false)
	if err := cl.Delete(ctx, secret); err != nil {
		t.Fatal(err)
	}
	check(connectors.requestsForSecret(ctx, secret), repositories.requestsForSecret(ctx, secret), false)

	secret.Namespace = other.Namespace
	if len(connectors.requestsForSecret(ctx, secret)) != 0 || len(repositories.requestsForSecret(ctx, secret)) != 0 {
		t.Fatal("Secret outside the release namespace enqueued a reconciliation")
	}
}

func TestSecretRecheckDelayBacksOff(t *testing.T) {
	now := time.Now()
	for _, tc := range []struct{ elapsed, delay time.Duration }{
		{0, 10 * time.Second}, {10 * time.Second, 20 * time.Second}, {time.Minute, 40 * time.Second}, {time.Hour, 5 * time.Minute},
	} {
		conditions := []metav1.Condition{{Type: conditionTypeReady, Reason: reasonSecretUnavailable, LastTransitionTime: metav1.NewTime(now.Add(-tc.elapsed))}}
		if got := secretRecheckDelay(conditions, now); got != tc.delay {
			t.Errorf("recheck after %s = %s, want %s", tc.elapsed, got, tc.delay)
		}
	}
}
