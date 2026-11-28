package main

import (
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"

	faberv1alpha1 "github.com/janpuc/faber/api/v1alpha1"
)

func TestParseFlagsDefaults(t *testing.T) {
	cfg, err := parseFlags(nil)
	if err != nil {
		t.Fatalf("parseFlags(nil) failed: %v", err)
	}
	if cfg.healthProbeAddr != ":8081" {
		t.Errorf("healthProbeAddr = %q, want :8081", cfg.healthProbeAddr)
	}
	if cfg.metricsAddr != ":9090" {
		t.Errorf("metricsAddr = %q, want :9090", cfg.metricsAddr)
	}
	if cfg.apiAddr != ":8080" {
		t.Errorf("apiAddr = %q, want :8080", cfg.apiAddr)
	}
	if cfg.leaderElectionID != "faber.janpuc.com" {
		t.Errorf("leaderElectionID = %q", cfg.leaderElectionID)
	}
	if cfg.prSyncInterval != 10*time.Minute {
		t.Errorf("prSyncInterval = %v, want 10m", cfg.prSyncInterval)
	}

	disabledCfg, err := parseFlags([]string{"--pr-sync-interval=0"})
	if err != nil {
		t.Fatalf("parseFlags(--pr-sync-interval=0) failed: %v", err)
	}
	if disabledCfg.prSyncInterval != 0 {
		t.Errorf("disabled prSyncInterval = %v, want 0", disabledCfg.prSyncInterval)
	}
}

func TestSchemeRegistersFaberCRDs(t *testing.T) {
	for _, kind := range []string{"GitOpsRepository", "MaintenancePolicy", "RemediationRun"} {
		gvk := faberv1alpha1.GroupVersion.WithKind(kind)
		if !scheme.Recognizes(gvk) {
			t.Errorf("controller scheme missing %s", gvk)
		}
	}
}

func TestManagerOptionsDisablesSecretAndConfigMapCache(t *testing.T) {
	cfg, err := parseFlags(nil)
	if err != nil {
		t.Fatalf("parseFlags: %v", err)
	}
	opts := newManagerOptions(cfg)
	if opts.Client.Cache == nil {
		t.Fatal("expected Client.Cache options to be configured")
	}
	var hasSecret, hasConfigMap bool
	for _, obj := range opts.Client.Cache.DisableFor {
		switch obj.(type) {
		case *corev1.Secret:
			hasSecret = true
		case *corev1.ConfigMap:
			hasConfigMap = true
		}
	}
	if !hasSecret || !hasConfigMap {
		t.Fatalf("DisableFor missing required uncached types: secret=%v configMap=%v", hasSecret, hasConfigMap)
	}
}
