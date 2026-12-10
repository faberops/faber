package sandbox_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	openshellv1 "github.com/ai-openshell/sdk-go/openshell/v1"
	openshelltypes "github.com/ai-openshell/sdk-go/openshell/v1/types"

	"github.com/faberops/faber/internal/engine/sandbox"
	"github.com/faberops/faber/internal/observability"
)

func TestOpenShellEgressAndCredentialBrokerageLive(t *testing.T) {
	endpoint := strings.TrimSpace(os.Getenv("OPENSHELL_LIVE_GATEWAY"))
	if endpoint == "" {
		t.Skip("set OPENSHELL_LIVE_GATEWAY to run against a live OpenShell gateway")
	}

	var tlsCfg *openshelltypes.TLSConfig
	if mtlsDir := strings.TrimSpace(os.Getenv("OPENSHELL_MTLS_DIR")); mtlsDir != "" {
		tlsCfg = &openshelltypes.TLSConfig{
			CAFile:   filepath.Join(mtlsDir, "ca.crt"),
			CertFile: filepath.Join(mtlsDir, "tls.crt"),
			KeyFile:  filepath.Join(mtlsDir, "tls.key"),
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	client, err := openshellv1.NewClient(openshellv1.Config{
		Address: endpoint,
		TLS:     tlsCfg,
	})
	if err != nil {
		t.Fatalf("dial gateway: %v", err)
	}
	defer func() {
		if cerr := client.Close(); cerr != nil {
			t.Errorf("close gateway client: %v", cerr)
		}
	}()

	const (
		workspace    = "default"
		profileID    = "faber-demo-registry"
		providerName = "faber-demo-broker"
		realSecret   = "faber-broker-sentinel-98765"
	)

	if _, delErr := client.Providers().Delete(ctx, workspace, providerName); delErr != nil {
		t.Logf("pre-clean provider %q: %v", providerName, delErr)
	}
	if _, delErr := client.Providers().Profiles().Delete(ctx, workspace, profileID); delErr != nil {
		t.Logf("pre-clean profile %q: %v", profileID, delErr)
	}

	impRes, err := client.Providers().Profiles().Import(ctx, workspace, []openshellv1.ProfileImportItem{
		{
			Source: "faber-demo-registry.yaml",
			Profile: openshellv1.ProviderProfile{
				ID:          profileID,
				DisplayName: "Faber Demo Registry Broker",
				Description: "Test profile proving OpenShell credential brokerage",
				Category:    openshellv1.ProfileCategoryOther,
				Credentials: []openshellv1.ProfileCredential{
					{
						Name:       "REGISTRY_TOKEN",
						EnvVars:    []string{"REGISTRY_TOKEN"},
						Required:   true,
						Secret:     true,
						AuthStyle:  "bearer",
						HeaderName: "Authorization",
					},
				},
				Endpoints: []openshellv1.NetworkEndpoint{
					{
						Host:        "httpbin.org",
						Port:        443,
						Protocol:    "rest",
						Enforcement: openshelltypes.NetworkEnforcementModeEnforce,
						Access:      openshelltypes.NetworkAccessPresetReadOnly,
					},
				},
				Binaries: []openshellv1.NetworkBinary{
					{Path: "/usr/bin/openssl"},
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("import profile: %v", err)
	}
	t.Logf("imported profile: imported=%v diagnostics=%+v", impRes.Imported, impRes.Diagnostics)
	defer func() {
		if _, delErr := client.Providers().Delete(context.Background(), workspace, providerName); delErr != nil {
			t.Logf("cleanup provider %q: %v", providerName, delErr)
		}
		if _, delErr := client.Providers().Profiles().Delete(context.Background(), workspace, profileID); delErr != nil {
			t.Logf("cleanup profile %q: %v", profileID, delErr)
		}
	}()

	createdProv, err := client.Providers().Create(ctx, workspace, &openshellv1.Provider{
		Name: providerName,
		Type: profileID,
		Spec: openshellv1.ProviderSpec{
			ProfileWorkspace: workspace,
			Credentials: map[string]string{
				"REGISTRY_TOKEN": realSecret,
			},
		},
	})
	if err != nil {
		t.Fatalf("create provider: %v", err)
	}
	t.Logf("created provider %q (handles=%d)", createdProv.Name, len(createdProv.Spec.CredentialHandles))

	image := strings.TrimSpace(os.Getenv("OPENSHELL_EGRESS_IMAGE"))
	if image == "" {
		image = "ghcr.io/faberops/faber-sandbox:v2.4.9"
	}

	prov, err := sandbox.NewOpenShellProvider(sandbox.OpenShellConfig{
		Client:          client,
		Workspace:       workspace,
		WorkspaceDir:    "/workspace",
		Image:           image,
		Providers:       []string{providerName},
		EgressAllowlist: []string{"registry.npmjs.org"},
		PolicyName:      "openshell-egress-broker-proof",
		Timeout:         45 * time.Second,
		ReadyTimeout:    120 * time.Second,
		Metrics:         observability.NewMetrics(),
	})
	if err != nil {
		t.Fatalf("NewOpenShellProvider: %v", err)
	}

	rawSess, err := prov.Acquire(ctx, "egress-broker-1")
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	sess, ok := rawSess.(sandbox.Tier1Session)
	if !ok {
		t.Fatalf("expected sandbox.Tier1Session, got %T", rawSess)
	}
	defer func() {
		if cerr := sess.Close(context.Background()); cerr != nil {
			t.Errorf("close openshell sandbox: %v", cerr)
		}
	}()
	t.Logf("acquired sandbox %s", sess.ClaimName())

	envRes, err := sess.RunValidation(ctx, []string{"env | sort"})
	if err != nil {
		t.Fatalf("env check err: %v", err)
	}
	t.Logf("sandbox env check (passed=%v):\n%s", envRes.Passed, envRes.Log)
	if strings.Contains(envRes.Log, realSecret) {
		t.Fatalf("LEAK: raw secret %q appeared in sandbox env!", realSecret)
	}

	// Use openssl s_client with timeout built into ghcr.io/faberops/faber-sandbox:v2.4.9.
	allowCmd := `(printf "GET /-/ping HTTP/1.1\r\nHost: registry.npmjs.org\r\nUser-Agent: faber-test\r\nConnection: close\r\n\r\n"; sleep 2) | timeout 10 openssl s_client -quiet -no_ign_eof -connect registry.npmjs.org:443 -servername registry.npmjs.org -CAfile "$SSL_CERT_FILE" 2>&1 || true`
	allowRes, err := sess.RunValidation(ctx, []string{allowCmd})
	if err != nil {
		t.Fatalf("allowed registry check err: %v", err)
	}
	t.Logf("allowed registry.npmjs.org:\n%s", allowRes.Log)
	if !strings.Contains(allowRes.Log, "HTTP/1.1 200") && !strings.Contains(allowRes.Log, "200 OK") {
		t.Fatalf("expected HTTP 200 from allowlisted registry.npmjs.org, got:\n%s", allowRes.Log)
	}

	denyCmd := `(printf "GET / HTTP/1.1\r\nHost: example.com\r\nConnection: close\r\n\r\n"; sleep 1) | timeout 8 openssl s_client -quiet -no_ign_eof -connect example.com:443 -servername example.com -CAfile "$SSL_CERT_FILE" 2>&1 || true`
	denyRes, err := sess.RunValidation(ctx, []string{denyCmd})
	if err != nil {
		t.Fatalf("disallowed host check err: %v", err)
	}
	t.Logf("disallowed example.com:\n%s", denyRes.Log)
	if strings.Contains(denyRes.Log, "HTTP/1.1 200") {
		t.Fatalf("expected disallowed example.com to be blocked, got HTTP 200:\n%s", denyRes.Log)
	}

	brokerCmd := `(printf "GET /headers HTTP/1.1\r\nHost: httpbin.org\r\nAuthorization: Bearer %s\r\nUser-Agent: faber-test\r\nConnection: close\r\n\r\n" "$REGISTRY_TOKEN"; sleep 2) | timeout 12 openssl s_client -quiet -no_ign_eof -connect httpbin.org:443 -servername httpbin.org -CAfile "$SSL_CERT_FILE" 2>&1 || true`
	brokerRes, err := sess.RunValidation(ctx, []string{brokerCmd})
	if err != nil {
		t.Fatalf("brokered call err: %v", err)
	}
	t.Logf("brokered httpbin.org/headers:\n%s", brokerRes.Log)
	if !strings.Contains(brokerRes.Log, "Bearer "+realSecret) {
		t.Fatalf("expected OpenShell supervisor to broker real secret on wire to httpbin.org, got:\n%s", brokerRes.Log)
	}
}
