package upgrades

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
)

func TestScanFilesAllManagersAndSurgicalPatching(t *testing.T) {
	t.Parallel()

	oldSHA := "1111111111111111111111111111111111111111"
	newSHA := "2222222222222222222222222222222222222222"
	oldDigest := "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	newDigest := "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"

	files := map[string][]byte{
		"kubernetes/flux/repositories/helm/bjw-s.yaml": []byte(`apiVersion: source.toolkit.fluxcd.io/v1
kind: HelmRepository
metadata:
  name: bjw-s
  namespace: flux-system
spec:
  url: https://bjw-s-labs.github.io/helm-charts
`),
		"kubernetes/flux/repositories/oci/app-template.yaml": []byte(`apiVersion: source.toolkit.fluxcd.io/v1
kind: OCIRepository
metadata:
  name: app-template
  namespace: flux-system
spec:
  url: oci://ghcr.io/bjw-s-labs/helm/app-template
  ref:
    tag: 3.7.2
`),
		"kubernetes/apps/media/demo-app/helmrelease.yaml": []byte(`apiVersion: helm.toolkit.fluxcd.io/v2
kind: HelmRelease
metadata:
  name: demo-app
  namespace: media
spec:
  chartRef:
    kind: OCIRepository
    name: app-template
    namespace: flux-system
  values:
    controllers:
      demo:
        containers:
          app:
            image:
              repository: ghcr.io/example/demo-app
              tag: v1.4.2@` + oldDigest + `
            env:
              TZ: UTC
              DEMO_DB_URL: postgres://db:5432/demo
    dashboards:
      overview:
        gnetId: 1860
        revision: 37
`),
		"kubernetes/apps/cert-manager/helmrelease.yaml": []byte(`apiVersion: helm.toolkit.fluxcd.io/v2
kind: HelmRelease
metadata:
  name: cert-manager
  namespace: cert-manager
spec:
  chart:
    spec:
      chart: cert-manager
      version: v1.16.1
      sourceRef:
        kind: HelmRepository
        name: bjw-s
        namespace: flux-system
`),
		"charts/custom/Chart.yaml": []byte(`apiVersion: v2
name: custom
version: 0.2.0
sources:
  - https://github.com/example/custom-app
dependencies:
  - name: common
    version: 1.5.0
    repository: oci://ghcr.io/example/charts
`),
		"kubernetes/apps/web/deployment.yaml": []byte(`apiVersion: apps/v1
kind: Deployment
metadata:
  name: web
  namespace: web
spec:
  template:
    spec:
      containers:
        - name: web
          image: ghcr.io/example/web:2.3.1-alpine
          env:
            - name: WEB_LISTEN_ADDR
              value: ":8080"
          args:
            - "--metrics-addr=:9090"
`),
		"Dockerfile": []byte(`FROM golang:1.26.0-alpine AS builder
WORKDIR /src
FROM builder AS intermediate
FROM gcr.io/distroless/static:nonroot
FROM scratch
`),
		".github/workflows/ci.yaml": []byte(`name: CI
on: [push]
jobs:
  test:
    runs-on: ubuntu-latest
    steps:
      - uses: actions/checkout@` + oldSHA + ` # v4.2.1
      - uses: ./local/action
`),
		"scripts/tools.yaml": []byte(`# renovate: datasource=github-releases depName=fluxcd/flux2
flux_version: v2.4.0
# faber: datasource=custom.grafana-dashboards depName=15757
dashboard_revision: 42
`),
		".mise.toml": []byte(`[tools]
"github:jqlang/jq" = "1.7.1"
"aqua:mikefarah/yq" = { version = "v4.44.3" }
`),
		"aqua/aqua.yaml": []byte(`packages:
  - name: kubernetes-sigs/kustomize@v5.5.0
  - name: helm/helm
    version: v3.16.2
`),
		"kubernetes/monitoring/dashboard.yaml": []byte(`apiVersion: grafana.integreatly.org/v1beta1
kind: GrafanaDashboard
metadata:
  name: node-exporter
  namespace: monitoring
spec:
  grafanaCom:
    id: 1860
    revision: 37
`),
		"talos/talconfig.yaml": []byte(`talosVersion: v1.9.1
kubernetesVersion: v1.32.0
nodes:
  - hostname: node-0
    talosImageURL: factory.talos.dev/installer/abc123:v1.9.1
`),
	}

	deps, err := ScanFiles(files, ScanOptions{})
	if err != nil {
		t.Fatalf("ScanFiles: %v", err)
	}

	findDep := func(manager faberv1beta1.DependencyManager, pkg string) *Dependency {
		for i := range deps {
			if deps[i].Manager == manager && deps[i].PackageName == pkg {
				return &deps[i]
			}
		}
		return nil
	}

	// Verify Flux OCIRepository + consumer fan-out enrichment.
	ociDep := findDep(faberv1beta1.DependencyManagerFluxOCI, "ghcr.io/bjw-s-labs/helm/app-template")
	if ociDep == nil || ociDep.CurrentValue != "3.7.2" {
		t.Fatalf("missing or wrong Flux OCIRepository dep: %+v", ociDep)
	}
	if !slices.Contains(ociDep.AffectedReleases, "media/demo-app") {
		t.Fatalf("expected OCIRepository AffectedReleases to contain media/demo-app, got %v", ociDep.AffectedReleases)
	}

	// Verify Flux HelmRelease + resolved HelmRepository URL.
	helmDep := findDep(faberv1beta1.DependencyManagerFluxHelm, "cert-manager")
	if helmDep == nil || helmDep.CurrentValue != "v1.16.1" || helmDep.RegistryURL != "https://bjw-s-labs.github.io/helm-charts" {
		t.Fatalf("missing or wrong Flux HelmRelease dep: %+v", helmDep)
	}

	// Verify Helm Chart.yaml dependency and sources.
	chartDep := findDep(faberv1beta1.DependencyManagerHelmChart, "ghcr.io/example/charts/common")
	if chartDep == nil || chartDep.CurrentValue != "1.5.0" || len(chartDep.ChartSources) != 1 {
		t.Fatalf("missing or wrong Chart.yaml dep: %+v", chartDep)
	}

	// Verify HelmRelease container image + tag+digest + deployed env keys.
	hrImg := findDep(faberv1beta1.DependencyManagerK8sImage, "ghcr.io/example/demo-app")
	if hrImg == nil || hrImg.CurrentValue != "v1.4.2" || hrImg.CurrentDigest != oldDigest {
		t.Fatalf("missing or wrong HelmRelease container image dep: %+v", hrImg)
	}
	if !slices.Contains(hrImg.DeployedEnvKeys, "DEMO_DB_URL") || !slices.Contains(hrImg.DeployedEnvKeys, "TZ") {
		t.Fatalf("expected DEMO_DB_URL and TZ in DeployedEnvKeys, got %v", hrImg.DeployedEnvKeys)
	}

	// Verify K8s Deployment image + env + CLI flag detection.
	webImg := findDep(faberv1beta1.DependencyManagerK8sImage, "ghcr.io/example/web")
	if webImg == nil || webImg.CurrentValue != "2.3.1-alpine" {
		t.Fatalf("missing or wrong Deployment image dep: %+v", webImg)
	}
	if !slices.Contains(webImg.DeployedEnvKeys, "WEB_LISTEN_ADDR") || !slices.Contains(webImg.DeployedEnvKeys, "--metrics-addr") {
		t.Fatalf("expected WEB_LISTEN_ADDR and --metrics-addr in DeployedEnvKeys, got %v", webImg.DeployedEnvKeys)
	}

	// Verify Dockerfile (ignores scratch & stage alias).
	dockerDep := findDep(faberv1beta1.DependencyManagerDockerfile, "golang")
	if dockerDep == nil || dockerDep.CurrentValue != "1.26.0-alpine" {
		t.Fatalf("missing or wrong Dockerfile dep: %+v", dockerDep)
	}
	if findDep(faberv1beta1.DependencyManagerDockerfile, "builder") != nil {
		t.Fatal("Dockerfile build stage alias should not be extracted")
	}

	// Verify GitHub Actions SHA + version comment.
	ghaDep := findDep(faberv1beta1.DependencyManagerGitHubActions, "actions/checkout")
	if ghaDep == nil || ghaDep.CurrentValue != "v4.2.1" || ghaDep.CurrentDigest != oldSHA || ghaDep.DigestSpan == nil {
		t.Fatalf("missing or wrong GitHub Actions dep: %+v", ghaDep)
	}

	// Verify inline # renovate: and # faber: annotations.
	annDep := findDep(faberv1beta1.DependencyManagerInlineAnnotations, "fluxcd/flux2")
	if annDep == nil || annDep.CurrentValue != "v2.4.0" || annDep.Datasource != "github-releases" {
		t.Fatalf("missing or wrong inline renovate dep: %+v", annDep)
	}
	faberGraf := findDep(faberv1beta1.DependencyManagerGrafanaDashboard, "15757")
	if faberGraf == nil || faberGraf.CurrentValue != "42" || faberGraf.Datasource != "grafana-dashboards" {
		t.Fatalf("missing or wrong inline faber grafana dep: %+v", faberGraf)
	}

	// Verify Mise and Aqua.
	miseJQ := findDep(faberv1beta1.DependencyManagerMise, "jqlang/jq")
	if miseJQ == nil || miseJQ.CurrentValue != "1.7.1" {
		t.Fatalf("missing or wrong mise jq dep: %+v", miseJQ)
	}
	miseYQ := findDep(faberv1beta1.DependencyManagerMise, "mikefarah/yq")
	if miseYQ == nil || miseYQ.CurrentValue != "v4.44.3" {
		t.Fatalf("missing or wrong mise yq dep: %+v", miseYQ)
	}
	aquaKust := findDep(faberv1beta1.DependencyManagerAqua, "kubernetes-sigs/kustomize")
	if aquaKust == nil || aquaKust.CurrentValue != "v5.5.0" {
		t.Fatalf("missing or wrong aqua kustomize dep: %+v", aquaKust)
	}
	aquaHelm := findDep(faberv1beta1.DependencyManagerAqua, "helm/helm")
	if aquaHelm == nil || aquaHelm.CurrentValue != "v3.16.2" {
		t.Fatalf("missing or wrong aqua helm dep: %+v", aquaHelm)
	}

	// Verify GrafanaDashboard CRD + Talos.
	grafCRD := findDep(faberv1beta1.DependencyManagerGrafanaDashboard, "1860")
	if grafCRD == nil || grafCRD.CurrentValue != "37" {
		t.Fatalf("missing or wrong Grafana dashboard dep: %+v", grafCRD)
	}
	talosDep := findDep(faberv1beta1.DependencyManagerTalos, "siderolabs/talos")
	if talosDep == nil || talosDep.CurrentValue != "v1.9.1" {
		t.Fatalf("missing or wrong talosVersion dep: %+v", talosDep)
	}
	k8sDep := findDep(faberv1beta1.DependencyManagerTalos, "kubernetes/kubernetes")
	if k8sDep == nil || k8sDep.CurrentValue != "v1.32.0" {
		t.Fatalf("missing or wrong kubernetesVersion dep: %+v", k8sDep)
	}

	// Verify surgical patching preserves formatting, comments, SHA pins, and dual tag+digest.
	patches, err := BuildFilePatches(files, []VersionChange{
		{Dependency: *ghaDep, NewVersion: "v4.2.2", NewDigest: newSHA},
		{Dependency: *hrImg, NewVersion: "v1.4.3", NewDigest: newDigest},
		{Dependency: *annDep, NewVersion: "v2.4.1"},
	})
	if err != nil {
		t.Fatalf("BuildFilePatches: %v", err)
	}
	if len(patches) != 3 {
		t.Fatalf("expected 3 file patches, got %d", len(patches))
	}
	byFile := make(map[string]string, len(patches))
	for _, p := range patches {
		byFile[p.File] = string(p.Updated)
	}
	if !strings.Contains(byFile[".github/workflows/ci.yaml"], "uses: actions/checkout@"+newSHA+" # v4.2.2") {
		t.Fatalf("GitHub Action SHA+comment patch unexpected:\n%s", byFile[".github/workflows/ci.yaml"])
	}
	if !strings.Contains(byFile["kubernetes/apps/media/demo-app/helmrelease.yaml"], "tag: v1.4.3@"+newDigest) {
		t.Fatalf("HelmRelease tag+digest patch unexpected:\n%s", byFile["kubernetes/apps/media/demo-app/helmrelease.yaml"])
	}
	if !strings.Contains(byFile["scripts/tools.yaml"], "# renovate: datasource=github-releases depName=fluxcd/flux2\nflux_version: v2.4.1") {
		t.Fatalf("inline annotation patch did not preserve comment:\n%s", byFile["scripts/tools.yaml"])
	}
}

func TestScanDirAndDriftProtection(t *testing.T) {
	t.Parallel()

	tmp := t.TempDir()
	path := filepath.Join(tmp, "Dockerfile")
	orig := []byte("FROM alpine:3.20.1\n")
	if err := os.WriteFile(path, orig, 0o600); err != nil {
		t.Fatalf("write Dockerfile: %v", err)
	}
	deps, err := ScanDir(context.Background(), tmp, ScanOptions{
		Managers: []faberv1beta1.DependencyManager{faberv1beta1.DependencyManagerDockerfile},
	})
	if err != nil {
		t.Fatalf("ScanDir: %v", err)
	}
	if len(deps) != 1 || deps[0].PackageName != "alpine" || deps[0].CurrentValue != "3.20.1" {
		t.Fatalf("unexpected ScanDir result: %+v", deps)
	}

	// Drift fails closed.
	drifted := []byte("FROM alpine:3.20.2\n")
	edits, err := EditsForChange(VersionChange{Dependency: deps[0], NewVersion: "3.20.3"})
	if err != nil {
		t.Fatalf("EditsForChange: %v", err)
	}
	if _, err := ApplyPatch(drifted, edits); err == nil {
		t.Fatal("expected ApplyPatch to fail closed on drifted content")
	}
}

func TestVersionClassificationAndDockerFlavorMatching(t *testing.T) {
	t.Parallel()

	if got := ClassifyUpdate("v1.2.3", "", "v1.2.4", "", "semver"); got != UpdateTypePatch {
		t.Fatalf("patch classification = %q, want patch", got)
	}
	if got := ClassifyUpdate("v1.2.3", "", "v1.3.0", "", "semver"); got != UpdateTypeMinor {
		t.Fatalf("minor classification = %q, want minor", got)
	}
	if got := ClassifyUpdate("v1.2.3", "", "v2.0.0", "", "semver"); got != UpdateTypeMajor {
		t.Fatalf("major classification = %q, want major", got)
	}
	if got := ClassifyUpdate("v1.2.3", "sha256:aaa", "v1.2.3", "sha256:bbb", "semver"); got != UpdateTypeDigest {
		t.Fatalf("digest classification = %q, want digest", got)
	}
	if got := ClassifyUpdate("12", "", "15", "", "integer"); got != UpdateTypePatch {
		t.Fatalf("integer classification = %q, want patch", got)
	}

	latest, ok := FindLatestCandidate("1.25.3-alpine", "docker", "", []string{
		"1.25.2-alpine",
		"1.25.4-alpine",
		"1.26.0-bullseye",
		"1.26.0-rc.1",
	})
	if !ok || latest != "1.25.4-alpine" {
		t.Fatalf("FindLatestCandidate docker flavor = (%q, %v), want (1.25.4-alpine, true)", latest, ok)
	}

	extracted, ok := ExtractVersionValue("chart-v2.3.4", `^chart-(?<version>v\d+\.\d+\.\d+)$`)
	if !ok || extracted != "v2.3.4" {
		t.Fatalf("ExtractVersionValue JS named group = (%q, %v), want (v2.3.4, true)", extracted, ok)
	}
}

func TestCustomDatasourceNormalizationAndUpstreamResolution(t *testing.T) {
	t.Parallel()

	files := map[string][]byte{
		"talos/talenv.yaml": []byte(`# renovate: datasource=custom.talos-factory depName=siderolabs/talos
talosVersion: v1.9.1
# renovate: datasource=custom.grafana-dashboards depName=1860
dashboardRevision: 37
`),
	}
	deps, err := ExtractRepository(files, ScanOptions{
		Managers: []faberv1beta1.DependencyManager{
			faberv1beta1.DependencyManagerInlineAnnotations,
			faberv1beta1.DependencyManagerGrafanaDashboard,
			faberv1beta1.DependencyManagerTalos,
		},
	})
	if err != nil {
		t.Fatalf("ExtractRepository: %v", err)
	}

	var talosDep, grafDep *Dependency
	for i := range deps {
		switch deps[i].PackageName {
		case "siderolabs/talos":
			talosDep = &deps[i]
		case "1860":
			grafDep = &deps[i]
		}
	}
	if talosDep == nil || talosDep.Datasource != "talos-factory" || talosDep.CurrentValue != "v1.9.1" {
		t.Fatalf("expected custom.talos-factory normalized to talos-factory, got %+v (all=%+v)", talosDep, deps)
	}
	if grafDep == nil || grafDep.Datasource != "grafana-dashboards" || grafDep.CurrentValue != "37" {
		t.Fatalf("expected custom.grafana-dashboards normalized to grafana-dashboards, got %+v (all=%+v)", grafDep, deps)
	}

	owner, repo, ok := ResolveUpstreamRepo(Dependency{
		Datasource:  "custom.talos-factory",
		PackageName: "siderolabs/talos",
	}, nil)
	if !ok || owner != "siderolabs" || repo != "talos" {
		t.Fatalf("ResolveUpstreamRepo(custom.talos-factory) = (%q, %q, %v), want (siderolabs, talos, true)", owner, repo, ok)
	}
}

func TestFindLatestCandidateRejectsMismatchedSegmentPrecision(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name       string
		current    string
		versioning string
		candidates []string
		want       string
		wantOK     bool
	}{
		{
			name:       "atuin rejects 7-digit git build tag",
			current:    "18.24.4",
			versioning: "docker",
			candidates: []string{"18.24.4", "7019697", "18.25.0"},
			want:       "18.25.0",
			wantOK:     true,
		},
		{
			name:       "jellyfin rejects YYYYMMDDNN date tag",
			current:    "10.11.11",
			versioning: "docker",
			candidates: []string{"10.11.11", "2024091605"},
			want:       "",
			wantOK:     false,
		},
		{
			name:       "radarr 4-part pin rejects 3-part floating tag",
			current:    "7.0.1.10859",
			versioning: "docker",
			candidates: []string{"7.0.1.10859", "7.0.2"},
			want:       "",
			wantOK:     false,
		},
		{
			name:       "plex-next 4-part pin selects 4-part over 3-part",
			current:    "1.43.5.11079",
			versioning: "docker",
			candidates: []string{"1.43.5.11079", "1.43.6", "1.43.6.11212"},
			want:       "1.43.6.11212",
			wantOK:     true,
		},
		{
			name:       "unpackerr 3-part v-prefix rejects 2-part and prefers v-prefix on tie",
			current:    "v1.0.1",
			versioning: "docker",
			candidates: []string{"v1.0.1", "1.1", "1.1.0", "v1.1.0"},
			want:       "v1.1.0",
			wantOK:     true,
		},
		{
			name:       "manga-maid 3-part rejects 2-part floating tag",
			current:    "2.2.1",
			versioning: "docker",
			candidates: []string{"2.2.1", "2.4"},
			want:       "",
			wantOK:     false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := FindLatestCandidate(tc.current, tc.versioning, "", tc.candidates)
			if ok != tc.wantOK || got != tc.want {
				t.Fatalf("FindLatestCandidate(%q, %q, %v) = (%q, %v), want (%q, %v)",
					tc.current, tc.versioning, tc.candidates, got, ok, tc.want, tc.wantOK)
			}
		})
	}
}
