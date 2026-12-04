package controller

import (
	"fmt"
	"math/rand"
	"testing"
	"time"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/store"
)

// Property test for commits d81a096 and e550ef3: ExtractModelVendor must map
// the same vendor identically across Bedrock regional prefixes, slash prefixes,
// and mixed case so same-vendor AITL pairs are always blocked fail-closed.
func TestPropertyAITLSameVendorDetectionAcrossRegionalPrefixes(t *testing.T) {
	t.Parallel()

	rng := rand.New(rand.NewSource(120401))
	regions := []string{"", "eu.", "us.", "apac.", "global.", "EU."}
	vendorPairs := []struct {
		vendor string
		forms  []string
	}{
		{"anthropic", []string{"anthropic.claude-sonnet-4-5-v1:0", "anthropic/claude-opus-4-6", "claude-sonnet-4-5"}},
		{"mistral", []string{"mistral.devstral-2-123b", "mistral/mistral-large", "devstral-2-123b"}},
		{"nvidia", []string{"nvidia.nemotron-super-3-120b", "nvidia/nemotron-3-super", "nemotron-super-3"}},
		{"openai", []string{"openai.gpt-oss-120b-1:0", "openai/gpt-5.2", "gpt-5.2"}},
		{"alibaba", []string{"qwen.qwen3-coder-30b-a3b-v1:0", "qwen/qwen4-35b-a3b", "qwen4-35b-a3b"}},
		{"amazon", []string{"amazon.nova-pro-v1:0", "amazon.nova-2-lite-v1:0"}},
	}

	for i := 0; i < 200; i++ {
		vp := vendorPairs[rng.Intn(len(vendorPairs))]
		m1 := regions[rng.Intn(len(regions))] + vp.forms[rng.Intn(len(vp.forms))]
		m2 := regions[rng.Intn(len(regions))] + vp.forms[rng.Intn(len(vp.forms))]

		v1 := ExtractModelVendor(m1)
		v2 := ExtractModelVendor(m2)
		if v1 != vp.vendor || v2 != vp.vendor {
			t.Fatalf("vendor mismatch for (%q -> %q, %q -> %q), want %q", m1, v1, m2, v2, vp.vendor)
		}
		if v1 != v2 {
			t.Fatalf("same-vendor models (%q, %q) resolved to different vendors (%q, %q)", m1, m2, v1, v2)
		}
	}
}

// Property test for commits f4a75b7, f4cb536, and 52d8cda: hydrating an
// AutomationRun status from a pending RunCheckpoint must preserve steps, usage,
// output, evidence, and open PR state, and must be idempotent across repeated syncs.
func TestPropertyCheckpointHydrationIdempotentAndLossless(t *testing.T) {
	t.Parallel()

	rng := rand.New(rand.NewSource(407507))
	baseNow := time.Date(2026, 12, 4, 21, 0, 0, 0, time.UTC)

	for i := 0; i < 150; i++ {
		steps := 1 + rng.Intn(20)
		inTok := int64(rng.Intn(50000))
		outTok := int64(rng.Intn(10000))
		cost := float64(rng.Intn(5000)) / 100000.0
		prNum := int32(1 + rng.Intn(9999))

		payload := &RunCheckpoint{
			Steps:     steps,
			StartedAt: baseNow.Add(-time.Duration(i) * time.Minute),
			Output:    []byte(fmt.Sprintf(`{"action":"open_pr","summary":"run-%d"}`, i)),
			Usage: CheckpointUsage{
				InputTokens:  inTok,
				OutputTokens: outTok,
				CostUSD:      cost,
			},
			Evidence: &faberv1beta1.EvidenceStatus{
				VerdictDigest: fmt.Sprintf("sha256:%064x", i+1),
			},
			PR: &faberv1beta1.PullRequestStatus{
				Number:    prNum,
				URL:       fmt.Sprintf("https://github.com/acme/repo/pull/%d", prNum),
				State:     faberv1beta1.PullRequestStateOpen,
				CommitSHA: fmt.Sprintf("commit-%d", i),
			},
		}
		cp := &store.Checkpoint{RunID: fmt.Sprintf("run-id-%d", i)}

		run := &faberv1beta1.AutomationRun{}
		hydrateStatusFromCheckpoint(run, payload, cp)
		snap1 := run.Status.DeepCopy()

		// Hydrating a second time must be strictly idempotent.
		hydrateStatusFromCheckpoint(run, payload, cp)

		if int(run.Status.Steps) != steps {
			t.Fatalf("iter %d: steps=%d want %d", i, run.Status.Steps, steps)
		}
		if run.Status.TranscriptRef != cp.RunID {
			t.Fatalf("iter %d: transcriptRef=%q want %q", i, run.Status.TranscriptRef, cp.RunID)
		}
		if run.Status.Usage == nil || run.Status.Usage.InputTokens != inTok || run.Status.Usage.OutputTokens != outTok {
			t.Fatalf("iter %d: usage lost: %+v", i, run.Status.Usage)
		}
		if run.Status.Evidence == nil || run.Status.Evidence.VerdictDigest != payload.Evidence.VerdictDigest {
			t.Fatalf("iter %d: evidence lost: %+v", i, run.Status.Evidence)
		}
		if run.Status.PR == nil || run.Status.PR.Number != prNum || run.Status.PR.State != faberv1beta1.PullRequestStateOpen {
			t.Fatalf("iter %d: PR status lost: %+v", i, run.Status.PR)
		}
		if run.Status.Usage.CostUSD != snap1.Usage.CostUSD || run.Status.PR.Number != snap1.PR.Number {
			t.Fatalf("iter %d: second hydration mutated status", i)
		}
	}
}
