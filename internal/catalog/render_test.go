package catalog

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRenderPackSubstitutionProvenanceAndRBAC(t *testing.T) {
	t.Parallel()

	bundle := validRWRecipeBundle()
	bundle.Pack.Spec.Parameters = append(bundle.Pack.Spec.Parameters, PackParameter{
		Name:     "env",
		Required: true,
		Enum:     []string{"staging", "prod"},
	})
	bundle.TemplateYAML = strings.Replace(
		bundle.TemplateYAML,
		"name: silent-db-pool-healer",
		"name: silent-db-pool-healer-{{ .env }}",
		1,
	)

	// Missing required parameter without default must fail clearly.
	if _, err := RenderPack(bundle, map[string]string{
		"targetNamespace": "billing",
		"appLabel":        "invoicer",
	}, "oci://ghcr.io/faberops/catalog/recipes/silent-db-pool-healer:1.0.0", "abcd1234"); err == nil || !strings.Contains(err.Error(), "env") {
		t.Fatalf("expected missing required parameter error mentioning env, got: %v", err)
	}

	// Invalid enum value must fail clearly.
	if _, err := RenderPack(bundle, map[string]string{
		"targetNamespace": "billing",
		"appLabel":        "invoicer",
		"env":             "dev",
	}, "oci://ghcr.io/faberops/catalog/recipes/silent-db-pool-healer:1.0.0", "abcd1234"); err == nil || !strings.Contains(err.Error(), "allowed") {
		t.Fatalf("expected invalid enum error, got: %v", err)
	}

	// Unknown parameter must fail clearly.
	if _, err := RenderPack(bundle, map[string]string{
		"env":   "prod",
		"extra": "bad",
	}, "", ""); err == nil || !strings.Contains(err.Error(), "unknown parameter") {
		t.Fatalf("expected unknown parameter error, got: %v", err)
	}

	// Newline injection in parameter value must be rejected.
	if _, err := RenderPack(bundle, map[string]string{
		"env":             "prod",
		"targetNamespace": "billing\n  evil: true",
	}, "", ""); err == nil {
		t.Fatal("expected newline injection in parameter to be rejected")
	}

	// Successful render applies defaults, substitutes params, stamps header + annotations, and builds RBACDelta.
	res, err := RenderPack(
		bundle,
		map[string]string{"env": "prod", "appLabel": "ledger"},
		"ghcr.io/faberops/catalog/recipes/silent-db-pool-healer:1.0.0",
		"1111222233334444555566667777888899990000aaaabbbbccccddddeeeeffff",
	)
	if err != nil {
		t.Fatalf("RenderPack: %v", err)
	}

	wantPinned := "oci://ghcr.io/faberops/catalog/recipes/silent-db-pool-healer:1.0.0@sha256:1111222233334444555566667777888899990000aaaabbbbccccddddeeeeffff"
	if res.PinnedRef != wantPinned {
		t.Fatalf("PinnedRef = %q, want %q", res.PinnedRef, wantPinned)
	}
	if !strings.HasPrefix(res.YAML, "# faber-catalog: "+wantPinned+"\n") {
		t.Fatalf("rendered YAML missing pinned header:\n%s", res.YAML)
	}
	if !strings.Contains(res.YAML, CatalogSourceAnnotation+": "+wantPinned) {
		t.Fatalf("rendered YAML missing %s annotation:\n%s", CatalogSourceAnnotation, res.YAML)
	}
	if !strings.Contains(res.YAML, "name: silent-db-pool-healer-prod") {
		t.Fatalf("rendered YAML missing substituted env param:\n%s", res.YAML)
	}
	if !strings.Contains(res.YAML, "namespace: faber") {
		t.Fatalf("rendered YAML missing default namespace param:\n%s", res.YAML)
	}
	if len(res.RBACDelta.Read) != 1 || len(res.RBACDelta.Write) != 1 {
		t.Fatalf("unexpected RBACDelta counts: read=%d write=%d", len(res.RBACDelta.Read), len(res.RBACDelta.Write))
	}
	if !strings.Contains(res.RBACDelta.HelmRBACValues, "extraRules:") || !strings.Contains(res.RBACDelta.HelmRBACValues, "writeRules:") {
		t.Fatalf("expected both extraRules and writeRules in HelmRBACValues:\n%s", res.RBACDelta.HelmRBACValues)
	}

	// ParseProvenance round-trips pack ID, version, digest, and saved params.
	prov, err := ParseProvenance(res.YAML)
	if err != nil {
		t.Fatalf("ParseProvenance: %v", err)
	}
	if prov.PackID != "recipes/silent-db-pool-healer" || prov.Version != "1.0.0" || prov.Params["appLabel"] != "ledger" {
		t.Fatalf("unexpected provenance: %+v", prov)
	}
}

func TestDiffAndUpgradeInstalledDir(t *testing.T) {
	t.Parallel()

	v1 := validRWRecipeBundle()
	v1.Pack.Metadata.Version = "1.0.0"
	v1.SourceRef = "oci://ghcr.io/faberops/catalog/recipes/silent-db-pool-healer:1.0.0"
	v1.Digest = ComputePackDigest(v1)

	v2 := validRWRecipeBundle()
	v2.Pack.Metadata.Version = "1.1.0"
	v2.TemplateYAML = strings.Replace(v2.TemplateYAML, "postCheckTimeout: 3m", "postCheckTimeout: 5m", 1)
	v2.SourceRef = "oci://ghcr.io/faberops/catalog/recipes/silent-db-pool-healer:1.1.0"
	v2.Digest = ComputePackDigest(v2)

	installDir := t.TempDir()
	renderedV1, err := RenderPack(v1, map[string]string{
		"targetNamespace": "payments",
		"appLabel":        "checkout",
	}, v1.SourceRef, v1.Digest)
	if err != nil {
		t.Fatalf("RenderPack v1: %v", err)
	}

	pinnedPath := filepath.Join(installDir, "silent-db-pool-healer.yaml")
	if err := os.WriteFile(pinnedPath, []byte(renderedV1.YAML), 0o600); err != nil {
		t.Fatalf("write pinned YAML: %v", err)
	}
	// Ordinary non-catalog YAML file must be ignored untouched.
	unrelatedPath := filepath.Join(installDir, "custom-policy.yaml")
	unrelatedContent := "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: unrelated\n"
	if err := os.WriteFile(unrelatedPath, []byte(unrelatedContent), 0o600); err != nil {
		t.Fatalf("write unrelated YAML: %v", err)
	}

	// Against v1 source: no upgrade available.
	snapV1 := &Snapshot{Bundles: []*PackBundle{v1}}
	diffsV1, err := DiffInstalledDir(context.Background(), installDir, snapV1)
	if err != nil {
		t.Fatalf("DiffInstalledDir v1: %v", err)
	}
	if len(diffsV1) != 1 || diffsV1[0].UpgradeAvailable {
		t.Fatalf("expected 1 up-to-date diff entry, got %+v", diffsV1)
	}

	// Against v2 source: upgrade detected with unified YAML diff.
	snapV2 := &Snapshot{Bundles: []*PackBundle{v2}}
	diffsV2, err := DiffInstalledDir(context.Background(), installDir, snapV2)
	if err != nil {
		t.Fatalf("DiffInstalledDir v2: %v", err)
	}
	if len(diffsV2) != 1 || !diffsV2[0].UpgradeAvailable {
		t.Fatalf("expected upgrade available against v2, got %+v", diffsV2)
	}
	if diffsV2[0].InstalledVersion != "1.0.0" || diffsV2[0].AvailableVersion != "1.1.0" {
		t.Fatalf("unexpected versions in diff: %+v", diffsV2[0])
	}
	if !strings.Contains(diffsV2[0].UnifiedDiff, "--- a/silent-db-pool-healer.yaml") ||
		!strings.Contains(diffsV2[0].UnifiedDiff, "-        postCheckTimeout: 3m") ||
		!strings.Contains(diffsV2[0].UnifiedDiff, "+        postCheckTimeout: 5m") {
		t.Fatalf("unexpected unified diff:\n%s", diffsV2[0].UnifiedDiff)
	}

	// Dry-run upgrade leaves disk unchanged.
	dryEntries, err := UpgradeInstalledDir(context.Background(), installDir, snapV2, UpgradeOptions{DryRun: true})
	if err != nil {
		t.Fatalf("UpgradeInstalledDir dry-run: %v", err)
	}
	if len(dryEntries) != 1 || dryEntries[0].Upgraded {
		t.Fatalf("expected DryRun to leave Upgraded=false, got %+v", dryEntries)
	}
	afterDry, err := os.ReadFile(pinnedPath)
	if err != nil {
		t.Fatalf("read after dry-run: %v", err)
	}
	if string(afterDry) != renderedV1.YAML {
		t.Fatal("DryRun modified file on disk")
	}

	// Real upgrade rewrites file atomically, preserves custom params, leaves unrelated file intact.
	upgraded, err := UpgradeInstalledDir(context.Background(), installDir, snapV2, UpgradeOptions{DryRun: false})
	if err != nil {
		t.Fatalf("UpgradeInstalledDir apply: %v", err)
	}
	if len(upgraded) != 1 || !upgraded[0].Upgraded {
		t.Fatalf("expected Upgraded=true, got %+v", upgraded)
	}
	afterApply, err := os.ReadFile(pinnedPath)
	if err != nil {
		t.Fatalf("read upgraded file: %v", err)
	}
	if !strings.Contains(string(afterApply), "postCheckTimeout: 5m") || !strings.Contains(string(afterApply), "app:checkout") {
		t.Fatalf("upgraded file lost new template or custom params:\n%s", string(afterApply))
	}
	unrelatedAfter, err := os.ReadFile(unrelatedPath)
	if err != nil {
		t.Fatalf("read unrelated file: %v", err)
	}
	if string(unrelatedAfter) != unrelatedContent {
		t.Fatal("UpgradeInstalledDir modified unrelated YAML file")
	}

	// Second diff after upgrade reports zero pending upgrades.
	diffsAfter, err := DiffInstalledDir(context.Background(), installDir, snapV2)
	if err != nil {
		t.Fatalf("DiffInstalledDir post-upgrade: %v", err)
	}
	if len(diffsAfter) != 1 || diffsAfter[0].UpgradeAvailable {
		t.Fatalf("expected zero pending upgrades after apply, got %+v", diffsAfter)
	}
}
