package effective

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

// Sentinel errors returned by ValidateEvidenceForMutation when the hard
// pre-mutation evidence gate blocks execution.
var (
	ErrMissingVerdictDigest = errors.New("evidence gate blocked: missing or malformed verdictDigest")
	ErrValidationFailed     = errors.New("evidence gate blocked: sandbox validation did not pass")
	ErrSecretScanFailed     = errors.New("evidence gate blocked: secret scan did not pass")
	ErrDryRunFailed         = errors.New("evidence gate blocked: kubernetes server-side dryRun=All did not pass")
)

// EvidenceInput holds the canonical validation, sandbox, egress, secret scan,
// and dry-run fields hashed into an AutomationRun status.evidence.verdictDigest.
type EvidenceInput struct {
	InputsDigest      string
	ModelDigest       string
	SandboxClaimName  string
	SandboxClass      string
	EgressHosts       []string
	ValidatorCommand  string
	ValidatorExitCode int32
	DryRunRequired    bool
	DryRunPassed      bool
	DiffFiles         int32
	DiffLines         int32
	SecretScanPassed  bool
	DiffDigest        string
	ImpersonatedActor string
}

type canonicalEvidencePayload struct {
	Version           int      `json:"v"`
	InputsDigest      string   `json:"inputsDigest"`
	ModelDigest       string   `json:"modelDigest"`
	SandboxClaimName  string   `json:"sandboxClaimName"`
	SandboxClass      string   `json:"sandboxClass"`
	EgressHosts       []string `json:"egressHosts"`
	ValidatorCommand  string   `json:"validatorCommand"`
	ValidatorExitCode int32    `json:"validatorExitCode"`
	DryRunRequired    bool     `json:"dryRunRequired"`
	DryRunPassed      bool     `json:"dryRunPassed"`
	DiffFiles         int32    `json:"diffFiles"`
	DiffLines         int32    `json:"diffLines"`
	SecretScanPassed  bool     `json:"secretScanPassed"`
	DiffDigest        string   `json:"diffDigest"`
	ImpersonatedActor string   `json:"impersonatedActor,omitempty"`
}

// ComputeVerdictDigest computes the deterministic canonical SHA-256 verdict digest
// in "sha256:<64-hex>" format over all normalized fields of EvidenceInput.
// EgressHosts are trimmed, sorted, and deduplicated so slice order never alters the digest.
func ComputeVerdictDigest(in EvidenceInput) string {
	hosts := normalizeEgressHosts(in.EgressHosts)
	payload := canonicalEvidencePayload{
		Version:           1,
		InputsDigest:      strings.TrimSpace(in.InputsDigest),
		ModelDigest:       strings.TrimSpace(in.ModelDigest),
		SandboxClaimName:  strings.TrimSpace(in.SandboxClaimName),
		SandboxClass:      strings.TrimSpace(in.SandboxClass),
		EgressHosts:       hosts,
		ValidatorCommand:  strings.TrimSpace(in.ValidatorCommand),
		ValidatorExitCode: in.ValidatorExitCode,
		DryRunRequired:    in.DryRunRequired,
		DryRunPassed:      in.DryRunPassed,
		DiffFiles:         in.DiffFiles,
		DiffLines:         in.DiffLines,
		SecretScanPassed:  in.SecretScanPassed,
		DiffDigest:        strings.TrimSpace(in.DiffDigest),
		ImpersonatedActor: strings.TrimSpace(in.ImpersonatedActor),
	}

	raw, err := json.Marshal(payload)
	if err != nil {
		// canonicalEvidencePayload contains only primitive JSON-safe fields.
		panic(fmt.Sprintf("effective: marshal canonical evidence payload: %v", err))
	}
	sum := sha256.Sum256(raw)
	return "sha256:" + hex.EncodeToString(sum[:])
}

func normalizeEgressHosts(hosts []string) []string {
	if len(hosts) == 0 {
		return []string{}
	}
	cleaned := make([]string, 0, len(hosts))
	for _, h := range hosts {
		norm := strings.ToLower(strings.TrimSpace(h))
		if norm == "" {
			continue
		}
		cleaned = append(cleaned, norm)
	}
	slices.Sort(cleaned)
	return slices.Compact(cleaned)
}

// EvidenceRecord captures the sealed evidence evaluated by ValidateEvidenceForMutation
// immediately before executing any mutating action.
type EvidenceRecord struct {
	ActionKind        string
	VerdictDigest     string
	SandboxClaimName  string
	SandboxClass      string
	EgressHosts       []string
	ValidatorCommand  string
	ValidatorExitCode *int32
	DryRunRequired    bool
	DryRunPassed      *bool
	DiffFiles         int32
	DiffLines         int32
	SecretScanPassed  *bool
	RecordedAt        time.Time
}

// ValidateEvidenceForMutation enforces the Faber v2 hard pre-mutation evidence gate.
// Non-mutating notify and observe actions are exempt. Every mutating action (and any
// record with an unset ActionKind, failing closed) is blocked unless:
//   - VerdictDigest is present and matches sha256:<64 lowercase hex chars>
//   - ValidatorExitCode is present and equals 0
//   - SecretScanPassed is present and true
//   - For k8s_action (or when DryRunRequired is true or DryRunPassed is explicitly set),
//     DryRunPassed is present and true
func ValidateEvidenceForMutation(rec EvidenceRecord) error {
	switch strings.ToLower(strings.TrimSpace(rec.ActionKind)) {
	case "notify", "observe":
		return nil
	}

	if !isValidSHA256Digest(rec.VerdictDigest) {
		return fmt.Errorf("%w: got %q", ErrMissingVerdictDigest, rec.VerdictDigest)
	}

	if rec.ValidatorExitCode == nil {
		return fmt.Errorf("%w: validatorExitCode is not recorded", ErrValidationFailed)
	}
	if *rec.ValidatorExitCode != 0 {
		return fmt.Errorf("%w: validator exited with code %d", ErrValidationFailed, *rec.ValidatorExitCode)
	}

	if rec.SecretScanPassed == nil || !*rec.SecretScanPassed {
		return ErrSecretScanFailed
	}

	needsDryRun := rec.DryRunRequired || strings.EqualFold(strings.TrimSpace(rec.ActionKind), "k8s_action")
	if needsDryRun {
		if rec.DryRunPassed == nil || !*rec.DryRunPassed {
			return ErrDryRunFailed
		}
	} else if rec.DryRunPassed != nil && !*rec.DryRunPassed {
		return ErrDryRunFailed
	}

	return nil
}

func isValidSHA256Digest(digest string) bool {
	trimmed := strings.TrimSpace(digest)
	hexPart, ok := strings.CutPrefix(trimmed, "sha256:")
	if !ok || len(hexPart) != 64 {
		return false
	}
	for i := range len(hexPart) {
		c := hexPart[i]
		isHex := (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')
		if !isHex {
			return false
		}
	}
	return true
}
