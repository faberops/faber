package effective_test

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/faberops/faber/internal/operator/effective"
)

func int32Ptr(v int32) *int32 { return &v }
func boolPtr(v bool) *bool    { return &v }

func TestComputeVerdictDigestCanonicalAndSensitive(t *testing.T) {
	t.Parallel()

	base := effective.EvidenceInput{
		InputsDigest:      "sha256:" + strings.Repeat("1", 64),
		ModelDigest:       "sha256:" + strings.Repeat("2", 64),
		SandboxClaimName:  "faber-run-42",
		SandboxClass:      "gvisor",
		EgressHosts:       []string{"b.example.com", "A.Example.com", "b.example.com", "  "},
		ValidatorCommand:  "kubeconform -strict kubernetes/apps",
		ValidatorExitCode: 0,
		DryRunRequired:    true,
		DryRunPassed:      true,
		DiffFiles:         2,
		DiffLines:         14,
		SecretScanPassed:  true,
		DiffDigest:        "sha256:" + strings.Repeat("3", 64),
	}

	d1 := effective.ComputeVerdictDigest(base)
	if !strings.HasPrefix(d1, "sha256:") || len(d1) != 7+64 {
		t.Fatalf("unexpected verdict digest format: %q", d1)
	}

	// Reordering, case-varying, and duplicating egress hosts must yield the exact same digest.
	reordered := base
	reordered.EgressHosts = []string{"a.example.com", "B.EXAMPLE.COM"}
	if d2 := effective.ComputeVerdictDigest(reordered); d2 != d1 {
		t.Fatalf("expected canonical digest invariance for egressHosts order/case, got %q != %q", d2, d1)
	}

	// Mutating any security-relevant input must change the digest.
	mutations := []struct {
		name string
		edit func(*effective.EvidenceInput)
	}{
		{"validatorExitCode", func(in *effective.EvidenceInput) { in.ValidatorExitCode = 1 }},
		{"secretScanPassed", func(in *effective.EvidenceInput) { in.SecretScanPassed = false }},
		{"dryRunPassed", func(in *effective.EvidenceInput) { in.DryRunPassed = false }},
		{"egressHosts", func(in *effective.EvidenceInput) { in.EgressHosts = append(in.EgressHosts, "evil.example.com") }},
		{"diffLines", func(in *effective.EvidenceInput) { in.DiffLines = 15 }},
		{"validatorCommand", func(in *effective.EvidenceInput) { in.ValidatorCommand = "true" }},
	}

	for _, tc := range mutations {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			mutated := base
			mutated.EgressHosts = append([]string(nil), base.EgressHosts...)
			tc.edit(&mutated)
			if got := effective.ComputeVerdictDigest(mutated); got == d1 {
				t.Fatalf("mutating %s did not alter verdict digest", tc.name)
			}
		})
	}
}

func TestValidateEvidenceForMutationHardGate(t *testing.T) {
	t.Parallel()

	validDigest := effective.ComputeVerdictDigest(effective.EvidenceInput{
		SandboxClaimName:  "faber-run-1",
		SandboxClass:      "gvisor",
		ValidatorCommand:  "kubeconform -strict kubernetes/apps",
		ValidatorExitCode: 0,
		DryRunRequired:    true,
		DryRunPassed:      true,
		DiffFiles:         1,
		DiffLines:         4,
		SecretScanPassed:  true,
	})

	cases := []struct {
		name    string
		rec     effective.EvidenceRecord
		wantErr error
	}{
		{
			name: "passing open_pr evidence allowed",
			rec: effective.EvidenceRecord{
				ActionKind:        "open_pr",
				VerdictDigest:     validDigest,
				ValidatorExitCode: int32Ptr(0),
				SecretScanPassed:  boolPtr(true),
				RecordedAt:        time.Now().UTC(),
			},
			wantErr: nil,
		},
		{
			name: "passing k8s_action evidence with dryRun=All allowed",
			rec: effective.EvidenceRecord{
				ActionKind:        "k8s_action",
				VerdictDigest:     validDigest,
				ValidatorExitCode: int32Ptr(0),
				SecretScanPassed:  boolPtr(true),
				DryRunPassed:      boolPtr(true),
			},
			wantErr: nil,
		},
		{
			name: "notify action exempt from mutation gate",
			rec: effective.EvidenceRecord{
				ActionKind: "notify",
			},
			wantErr: nil,
		},
		{
			name: "missing verdictDigest blocks mutation",
			rec: effective.EvidenceRecord{
				ActionKind:        "open_pr",
				ValidatorExitCode: int32Ptr(0),
				SecretScanPassed:  boolPtr(true),
			},
			wantErr: effective.ErrMissingVerdictDigest,
		},
		{
			name: "malformed verdictDigest blocks mutation",
			rec: effective.EvidenceRecord{
				ActionKind:        "open_pr",
				VerdictDigest:     "sha256:not-a-real-digest",
				ValidatorExitCode: int32Ptr(0),
				SecretScanPassed:  boolPtr(true),
			},
			wantErr: effective.ErrMissingVerdictDigest,
		},
		{
			name: "nil validatorExitCode blocks mutation",
			rec: effective.EvidenceRecord{
				ActionKind:       "open_pr",
				VerdictDigest:    validDigest,
				SecretScanPassed: boolPtr(true),
			},
			wantErr: effective.ErrValidationFailed,
		},
		{
			name: "non-zero validatorExitCode blocks mutation",
			rec: effective.EvidenceRecord{
				ActionKind:        "open_pr",
				VerdictDigest:     validDigest,
				ValidatorExitCode: int32Ptr(2),
				SecretScanPassed:  boolPtr(true),
			},
			wantErr: effective.ErrValidationFailed,
		},
		{
			name: "secretScanPassed false blocks mutation",
			rec: effective.EvidenceRecord{
				ActionKind:        "open_pr",
				VerdictDigest:     validDigest,
				ValidatorExitCode: int32Ptr(0),
				SecretScanPassed:  boolPtr(false),
			},
			wantErr: effective.ErrSecretScanFailed,
		},
		{
			name: "secretScanPassed nil blocks mutation",
			rec: effective.EvidenceRecord{
				ActionKind:        "open_pr",
				VerdictDigest:     validDigest,
				ValidatorExitCode: int32Ptr(0),
			},
			wantErr: effective.ErrSecretScanFailed,
		},
		{
			name: "k8s_action missing dryRunPassed blocks mutation",
			rec: effective.EvidenceRecord{
				ActionKind:        "k8s_action",
				VerdictDigest:     validDigest,
				ValidatorExitCode: int32Ptr(0),
				SecretScanPassed:  boolPtr(true),
			},
			wantErr: effective.ErrDryRunFailed,
		},
		{
			name: "k8s_action dryRunPassed false blocks mutation",
			rec: effective.EvidenceRecord{
				ActionKind:        "k8s_action",
				VerdictDigest:     validDigest,
				ValidatorExitCode: int32Ptr(0),
				SecretScanPassed:  boolPtr(true),
				DryRunPassed:      boolPtr(false),
			},
			wantErr: effective.ErrDryRunFailed,
		},
		{
			name: "dryRunRequired true with dryRunPassed false blocks open_pr",
			rec: effective.EvidenceRecord{
				ActionKind:        "open_pr",
				VerdictDigest:     validDigest,
				ValidatorExitCode: int32Ptr(0),
				SecretScanPassed:  boolPtr(true),
				DryRunRequired:    true,
				DryRunPassed:      boolPtr(false),
			},
			wantErr: effective.ErrDryRunFailed,
		},
		{
			name: "empty ActionKind fails closed when evidence missing",
			rec: effective.EvidenceRecord{
				VerdictDigest:     validDigest,
				ValidatorExitCode: int32Ptr(1),
				SecretScanPassed:  boolPtr(true),
			},
			wantErr: effective.ErrValidationFailed,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := effective.ValidateEvidenceForMutation(tc.rec)
			if tc.wantErr == nil {
				if err != nil {
					t.Fatalf("ValidateEvidenceForMutation() unexpected error: %v", err)
				}
				return
			}
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("ValidateEvidenceForMutation() error = %v, want %v", err, tc.wantErr)
			}
		})
	}
}
