package upgrades

import (
	"fmt"
	"math/rand"
	"strings"
	"testing"
)

// Property test for commit cdd38a5: version matching must never change segment
// precision (for example 1.2.3 -> 2), never cross docker image flavor suffixes
// (for example -alpine -> -debian), and never upgrade a stable tag to a prerelease.
func TestPropertyVersionSegmentPrecisionAndFlavorIsolation(t *testing.T) {
	t.Parallel()

	rng := rand.New(rand.NewSource(38005))
	flavors := []string{"", "-alpine", "-debian", "-bookworm", "-distroless"}

	for i := 0; i < 250; i++ {
		maj := 1 + rng.Intn(5)
		min := rng.Intn(10)
		pat := rng.Intn(10)
		flavor := flavors[rng.Intn(len(flavors))]
		current := fmt.Sprintf("%d.%d.%d%s", maj, min, pat, flavor)

		wrongFlavor := flavors[(rng.Intn(len(flavors)-1)+1)%len(flavors)]
		if wrongFlavor == flavor {
			wrongFlavor = "-slim"
		}

		pool := []string{
			fmt.Sprintf("%d", maj+10),                                  // wrong precision (1 segment)
			fmt.Sprintf("%d.%d", maj+10, min+1),                        // wrong precision (2 segments)
			fmt.Sprintf("%d.%d.%d.%d", maj+10, min, pat, 1),            // wrong precision (4 segments)
			fmt.Sprintf("%d.%d.%d%s", maj+5, min, pat, wrongFlavor),    // wrong docker flavor
			fmt.Sprintf("%d.%d.%d-rc.1", maj+5, min+1, pat),            // prerelease
			fmt.Sprintf("%d.%d.%d-beta.2", maj+5, min+2, pat),          // prerelease
			fmt.Sprintf("%d.%d.%d%s", maj, min, pat+1, flavor),         // valid patch
			fmt.Sprintf("%d.%d.%d%s", maj, min+1, 0, flavor),           // valid minor
			fmt.Sprintf("%d.%d.%d%s", maj, min, max(0, pat-1), flavor), // older or equal
		}

		ranked := RankNewerCandidates(current, "docker", "", pool)
		if len(ranked) != 2 {
			t.Fatalf("current=%q pool=%v: expected 2 valid candidates, got %v", current, pool, ranked)
		}
		for _, cand := range ranked {
			if strings.Contains(cand, "-rc.") || strings.Contains(cand, "-beta.") {
				t.Fatalf("stable %q promoted to prerelease %q", current, cand)
			}
			if flavor != "" && !strings.HasSuffix(cand, flavor) {
				t.Fatalf("flavor %q crossed to %q", current, cand)
			}
		}
		best, ok := FindLatestCandidate(current, "docker", "", pool)
		if !ok || best != ranked[0] {
			t.Fatalf("FindLatestCandidate (%q, %v) != RankNewerCandidates[0] (%q)", best, ok, ranked[0])
		}
	}
}

// Property test for commit 4837768: RankNewerCandidates must return strictly
// descending unique versions all strictly newer than current, matching
// FindLatestCandidate on index 0.
func TestPropertyRankNewerCandidatesStrictOrderAndFindLatestParity(t *testing.T) {
	t.Parallel()

	rng := rand.New(rand.NewSource(4837768))
	for i := 0; i < 200; i++ {
		current := fmt.Sprintf("v%d.%d.%d", 1+rng.Intn(3), rng.Intn(5), rng.Intn(5))
		pool := make([]string, 0, 20)
		for j := 0; j < 20; j++ {
			pool = append(pool, fmt.Sprintf("v%d.%d.%d", rng.Intn(6), rng.Intn(10), rng.Intn(10)))
		}

		ranked := RankNewerCandidates(current, "semver", "", pool)
		best, ok := FindLatestCandidate(current, "semver", "", pool)
		if len(ranked) == 0 {
			if ok {
				t.Fatalf("FindLatestCandidate returned %q when RankNewerCandidates was empty", best)
			}
			continue
		}
		if !ok || best != ranked[0] {
			t.Fatalf("FindLatestCandidate (%q, %v) != ranked[0] (%q)", best, ok, ranked[0])
		}

		seen := make(map[string]struct{}, len(ranked))
		for idx, cand := range ranked {
			if _, dup := seen[cand]; dup {
				t.Fatalf("duplicate candidate %q in ranked=%v", cand, ranked)
			}
			seen[cand] = struct{}{}
			if ClassifyUpdate(current, "", cand, "", "semver") == UpdateTypeNone {
				t.Fatalf("candidate %q is not newer than current %q", cand, current)
			}
			if idx > 0 {
				if ClassifyUpdate(cand, "", ranked[idx-1], "", "semver") == UpdateTypeNone {
					t.Fatalf("ranked list not strictly descending at %d: %v", idx, ranked)
				}
			}
		}
	}
}

// Property test for commits d942e3c and 2feca8a: deterministic patching of
// dual-pinned image manifests must update both tag and digest cleanly without
// corrupting surrounding YAML lines and round-trip cleanly through ExtractRepository.
func TestPropertyDeterministicPatchDualPinRoundTrip(t *testing.T) {
	t.Parallel()

	rng := rand.New(rand.NewSource(202612))
	hexChars := "0123456789abcdef"
	randDigest := func() string {
		var b strings.Builder
		b.WriteString("sha256:")
		for i := 0; i < 64; i++ {
			b.WriteByte(hexChars[rng.Intn(len(hexChars))])
		}
		return b.String()
	}

	for i := 0; i < 100; i++ {
		oldVer := fmt.Sprintf("1.%d.%d", rng.Intn(10), rng.Intn(10))
		newVer := fmt.Sprintf("1.%d.%d", 10+rng.Intn(10), rng.Intn(10))
		oldDig := randDigest()
		newDig := randDigest()
		comment := fmt.Sprintf("# preserve-comment-%d", i)

		yamlSrc := fmt.Sprintf(`apiVersion: helm.toolkit.fluxcd.io/v2
kind: HelmRelease
metadata:
  name: demo-%d
spec:
  values:
    %s
    controllers:
      main:
        containers:
          app:
            image:
              repository: ghcr.io/acme/demo
              tag: %s@%s
`, i, comment, oldVer, oldDig)

		files := map[string][]byte{"kubernetes/apps/default/demo/helmrelease.yaml": []byte(yamlSrc)}
		deps, err := ExtractRepository(files, ScanOptions{})
		if err != nil || len(deps) != 1 {
			t.Fatalf("iter %d: ExtractRepository got %d deps, err=%v", i, len(deps), err)
		}

		patches, err := BuildFilePatches(files, []VersionChange{
			{Dependency: deps[0], NewVersion: newVer, NewDigest: newDig},
		})
		if err != nil || len(patches) != 1 {
			t.Fatalf("iter %d: BuildFilePatches got %d patches, err=%v", i, len(patches), err)
		}
		if !strings.Contains(string(patches[0].Updated), comment) {
			t.Fatalf("iter %d: surrounding YAML comment lost after patch", i)
		}

		reDeps, err := ExtractRepository(map[string][]byte{patches[0].File: patches[0].Updated}, ScanOptions{})
		if err != nil || len(reDeps) != 1 {
			t.Fatalf("iter %d: re-extract got %d deps, err=%v", i, len(reDeps), err)
		}
		if reDeps[0].CurrentValue != newVer || reDeps[0].CurrentDigest != newDig {
			t.Fatalf("iter %d: round-trip mismatch got (%q, %q), want (%q, %q)",
				i, reDeps[0].CurrentValue, reDeps[0].CurrentDigest, newVer, newDig)
		}
	}
}
