package catalog

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestEmbeddedCoreCatalog(t *testing.T) {
	t.Parallel()

	snap := EmbeddedCoreCatalog()
	if snap == nil || snap.Index == nil {
		t.Fatal("EmbeddedCoreCatalog returned nil snapshot or index")
	}
	if snap.Index.SchemaVersion != IndexSchemaVersion {
		t.Fatalf("schemaVersion = %q, want %q", snap.Index.SchemaVersion, IndexSchemaVersion)
	}
	if len(snap.Bundles) != len(snap.Index.Packs) {
		t.Fatalf("bundles len %d != index packs len %d", len(snap.Bundles), len(snap.Index.Packs))
	}

	// Verify all 5 built-in starter recipes are present.
	starterRecipes := []string{
		"cert-and-secret-watch",
		"flux-failure-fixer",
		"argocd-sync-fixer",
		"ops-hygiene",
		"renovate-cochange-fixer",
	}
	for _, name := range starterRecipes {
		id := "recipes/" + name
		b, ok := snap.Get(id)
		if !ok {
			t.Fatalf("embedded catalog missing starter recipe %q", id)
		}
		if strings.TrimSpace(b.Pack.Metadata.Title) == "" {
			t.Errorf("%s has empty title", id)
		}
		if !strings.HasPrefix(b.Digest, "sha256:") {
			t.Errorf("%s digest = %q, want sha256: prefix", id, b.Digest)
		}
		if strings.TrimSpace(b.TemplateYAML) == "" {
			t.Errorf("%s has empty TemplateYAML", id)
		}
	}

	// Verify all 4 categories are represented offline.
	counts := map[Category]int{}
	for _, entry := range snap.Index.Packs {
		counts[entry.Category]++
	}
	for _, cat := range AllCategories() {
		if counts[cat] == 0 {
			t.Errorf("embedded catalog has zero packs in category %q", cat)
		}
	}

	// Bare-name lookup works when unambiguous and returns an isolated clone.
	b1, ok := snap.Get("flux-failure-fixer")
	if !ok {
		t.Fatal("expected bare name lookup for flux-failure-fixer to succeed")
	}
	b1.Pack.Metadata.Title = "mutated"
	b2, _ := snap.Get("recipes/flux-failure-fixer")
	if b2.Pack.Metadata.Title == "mutated" {
		t.Fatal("Snapshot.Get did not return an isolated clone")
	}
}

func TestParsePackStrictAndRoundTrip(t *testing.T) {
	t.Parallel()

	validYAML := []byte(`apiVersion: catalog.faberops.dev/v1alpha1
kind: CatalogPack
metadata:
  name: sample-pack
  category: recipes
  version: 1.2.3
  title: Sample Pack
  description: Example catalog pack for parser testing.
  tags: [test, sample]
  maintainers: [faberops]
spec:
  minFaberVersion: v1.4.0
  tier: readonly
  defaultTrustMode: Observe
  parameters:
    - name: namespace
      default: faber
  requiredRBAC:
    read:
      - apiGroups: [""]
        resources: ["pods"]
        verbs: ["get", "list"]
  requiredSecrets: []
`)
	pack, err := ParsePack(validYAML)
	if err != nil {
		t.Fatalf("ParsePack valid: %v", err)
	}
	if pack.ID() != "recipes/sample-pack" {
		t.Fatalf("ID() = %q, want recipes/sample-pack", pack.ID())
	}

	marshaled, err := MarshalPack(*pack)
	if err != nil {
		t.Fatalf("MarshalPack: %v", err)
	}
	roundTripped, err := ParsePack(marshaled)
	if err != nil {
		t.Fatalf("ParsePack round-trip: %v", err)
	}
	if roundTripped.Metadata.Version != "1.2.3" || roundTripped.Spec.Tier != TierReadOnly {
		t.Fatalf("unexpected round-trip pack: %+v", roundTripped)
	}

	// Unknown field must be rejected strictly.
	badUnknown := append(append([]byte(nil), validYAML...), []byte("unknownTopField: true\n")...)
	if _, err := ParsePack(badUnknown); err == nil {
		t.Fatal("expected ParsePack to reject unknown field")
	}

	// Empty payload must fail.
	if _, err := ParsePack([]byte("   \n")); err == nil {
		t.Fatal("expected ParsePack to reject empty input")
	}

	// Multiple YAML documents in pack.yaml must fail.
	multiDoc := append(append([]byte(nil), validYAML...), []byte("---\napiVersion: v1\n")...)
	if _, err := ParsePack(multiDoc); err == nil {
		t.Fatal("expected ParsePack to reject multi-document pack.yaml")
	}
}

func TestLoadCatalogDirWriteAndParseIndex(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	if err := InitCatalogRepo(root, "unit-catalog"); err != nil {
		t.Fatalf("InitCatalogRepo: %v", err)
	}

	bundles, idx, err := LoadCatalogDir(root)
	if err != nil {
		t.Fatalf("LoadCatalogDir: %v", err)
	}
	if len(bundles) != 1 || len(idx.Packs) != 1 {
		t.Fatalf("expected 1 bundle and 1 index entry, got %d / %d", len(bundles), len(idx.Packs))
	}

	// Digest must be deterministic across repeated loads.
	d1 := ComputePackDigest(bundles[0])
	d2 := ComputePackDigest(bundles[0].Clone())
	if d1 != d2 || !strings.HasPrefix(d1, "sha256:") {
		t.Fatalf("nondeterministic or malformed digest: %q vs %q", d1, d2)
	}

	rawIdx, err := os.ReadFile(filepath.Join(root, "index.json"))
	if err != nil {
		t.Fatalf("read index.json: %v", err)
	}
	parsedIdx, err := ParseIndex(rawIdx)
	if err != nil {
		t.Fatalf("ParseIndex: %v", err)
	}
	if parsedIdx.CatalogName != "unit-catalog" || len(parsedIdx.Packs) != 1 {
		t.Fatalf("unexpected parsed index: %+v", parsedIdx)
	}
}
