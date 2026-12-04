package notify

import (
	"context"
	"fmt"
	"math/rand"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
)

// Property test for commit f8f6f73: NotifyEvent must ALWAYS skip non-notify
// connectors (llm, oci, datasource, prometheus, mcp, alertmanager) without
// returning an unsupported-connector error.
func TestPropertyNotifySkipsNonNotifyConnectors(t *testing.T) {
	t.Parallel()

	router, err := NewRouter(RouterConfig{PublicURL: "https://faber.example.com"})
	if err != nil {
		t.Fatalf("NewRouter: %v", err)
	}

	nonNotifyTypes := []faberv1beta1.ConnectorType{
		faberv1beta1.ConnectorTypeLLM,
		faberv1beta1.ConnectorTypeOCI,
		faberv1beta1.ConnectorTypeDatasource,
		faberv1beta1.ConnectorTypePrometheus,
		faberv1beta1.ConnectorTypeMCP,
		faberv1beta1.ConnectorTypeAlertmanager,
	}

	rng := rand.New(rand.NewSource(867300))
	ctx := context.Background()
	for i := 0; i < 80; i++ {
		count := 1 + rng.Intn(len(nonNotifyTypes))
		conns := make([]faberv1beta1.Connector, 0, count)
		for j := 0; j < count; j++ {
			ct := nonNotifyTypes[rng.Intn(len(nonNotifyTypes))]
			conns = append(conns, faberv1beta1.Connector{
				ObjectMeta: metav1.ObjectMeta{Namespace: "faber", Name: fmt.Sprintf("conn-%d-%d", i, j)},
				Spec: faberv1beta1.ConnectorSpec{
					Type: ct,
					URL:  "http://127.0.0.1:1/unreachable",
				},
			})
		}

		auto := &faberv1beta1.Automation{
			ObjectMeta: metav1.ObjectMeta{Namespace: "faber", Name: fmt.Sprintf("auto-%d", i)},
		}
		err := router.NotifyEvent(ctx, auto, conns, Notification{
			Event:     EventWaitingApproval,
			Policy:    auto.Name,
			RunID:     fmt.Sprintf("run-%d", i),
			Summary:   "Needs human approval",
			Timestamp: time.Date(2026, 12, 4, 21, 0, 0, 0, time.UTC),
		})
		if err != nil {
			t.Fatalf("iter %d: NotifyEvent failed on non-notify connectors: %v", i, err)
		}
	}
}
