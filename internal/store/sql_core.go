package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
)

const runSelectColumns = `
	id, namespace, name, policy_name, repo_name, dedupe_key, target_path, root_cause,
	trigger_source, phase, tier, dry_run, trust_decision, input_json, output_json,
	model_primary, model_verifier, steps,
	input_tokens, cached_tokens, output_tokens, reasoning_tokens, cost_usd,
	pr_url, pr_number, pr_branch, pr_commit_sha, pr_verified, pr_state,
	lesson, suggested_rule, error, started_at, finished_at, updated_at`

const checkpointSelectColumns = `
	run_id, policy_namespace, policy_name, repo_name, checkpoint_blob,
	decision, decided_by, decided_at, comment, approvals_json, required_approvals,
	expires_at, created_at, updated_at`

func (s *sqlStore) CreateRun(ctx context.Context, run *Run) error {
	b := s.b
	if run == nil {
		return errors.New("store: run is nil")
	}
	now := b.now()
	if run.ID == "" {
		run.ID = uuid.NewString()
	}
	if run.StartedAt.IsZero() {
		run.StartedAt = now
	} else {
		run.StartedAt = run.StartedAt.UTC()
	}
	if run.UpdatedAt.IsZero() {
		run.UpdatedAt = now
	} else {
		run.UpdatedAt = run.UpdatedAt.UTC()
	}

	const q = `
INSERT INTO runs (
	id, namespace, name, policy_name, repo_name, dedupe_key, target_path, root_cause,
	trigger_source, phase, tier, dry_run, trust_decision, input_json, output_json,
	model_primary, model_verifier, steps,
	input_tokens, cached_tokens, output_tokens, reasoning_tokens, cost_usd,
	pr_url, pr_number, pr_branch, pr_commit_sha, pr_verified, pr_state,
	lesson, suggested_rule, error, started_at, finished_at, updated_at
) VALUES (
	?, ?, ?, ?, ?, ?, ?, ?,
	?, ?, ?, ?, ?, ?, ?,
	?, ?, ?,
	?, ?, ?, ?, ?,
	?, ?, ?, ?, ?, ?,
	?, ?, ?, ?, ?, ?
)`
	if _, err := b.exec(ctx, q,
		run.ID, run.Namespace, run.Name, run.PolicyName, run.RepoName, run.DedupeKey, run.TargetPath, run.RootCause,
		run.TriggerSource, run.Phase, run.Tier, b.encodeBool(run.DryRun), run.TrustDecision, run.InputJSON, run.OutputJSON,
		run.ModelPrimary, run.ModelVerifier, run.Steps,
		run.InputTokens, run.CachedTokens, run.OutputTokens, run.ReasoningTokens, run.CostUSD,
		run.PRURL, run.PRNumber, run.PRBranch, run.PRCommitSHA, b.encodeBool(run.PRVerified), run.PRState,
		run.Lesson, run.SuggestedRule, run.Error, b.encodeTime(run.StartedAt), b.encodeNullTime(run.FinishedAt), b.encodeTime(run.UpdatedAt),
	); err != nil {
		return fmt.Errorf("store: create run %q: %w", run.ID, err)
	}
	return nil
}

const (
	terminalRunPhasesSQL = "('Succeeded', 'Failed', 'Skipped', 'Cancelled')"

	updateRunSetClause = `
UPDATE runs SET
	dedupe_key = ?,
	target_path = ?,
	root_cause = ?,
	phase = ?,
	tier = ?,
	dry_run = ?,
	trust_decision = ?,
	input_json = ?,
	output_json = ?,
	model_primary = ?,
	model_verifier = ?,
	steps = ?,
	input_tokens = ?,
	cached_tokens = ?,
	output_tokens = ?,
	reasoning_tokens = ?,
	cost_usd = ?,
	pr_url = ?,
	pr_number = ?,
	pr_branch = ?,
	pr_commit_sha = ?,
	pr_verified = ?,
	pr_state = ?,
	lesson = ?,
	suggested_rule = ?,
	error = ?,
	finished_at = ?,
	updated_at = ?`
)

func isTerminalRunPhase(phase string) bool {
	switch phase {
	case "Succeeded", "Failed", "Skipped", "Cancelled":
		return true
	default:
		return false
	}
}

func updateRunArgs(b sqlBackend, run *Run) []any {
	return []any{
		run.DedupeKey,
		run.TargetPath,
		run.RootCause,
		run.Phase,
		run.Tier,
		b.encodeBool(run.DryRun),
		run.TrustDecision,
		run.InputJSON,
		run.OutputJSON,
		run.ModelPrimary,
		run.ModelVerifier,
		run.Steps,
		run.InputTokens,
		run.CachedTokens,
		run.OutputTokens,
		run.ReasoningTokens,
		run.CostUSD,
		run.PRURL,
		run.PRNumber,
		run.PRBranch,
		run.PRCommitSHA,
		b.encodeBool(run.PRVerified),
		run.PRState,
		run.Lesson,
		run.SuggestedRule,
		run.Error,
		b.encodeNullTime(run.FinishedAt),
		b.encodeTime(run.UpdatedAt),
		run.ID,
	}
}

func (s *sqlStore) UpdateRun(ctx context.Context, run *Run) error {
	b := s.b
	if run == nil || run.ID == "" {
		return errors.New("store: run id is required")
	}
	run.UpdatedAt = b.now()

	const q = updateRunSetClause + "\nWHERE id = ?"
	affected, err := b.exec(ctx, q, updateRunArgs(b, run)...)
	if err != nil {
		return fmt.Errorf("store: update run %q: %w", run.ID, err)
	}
	if affected == 0 {
		return ErrNotFound
	}
	return nil
}

const finalizeRunUpdateSQL = updateRunSetClause + "\nWHERE id = ? AND phase NOT IN " + terminalRunPhasesSQL

const insertRunStepSQL = `
INSERT INTO run_steps (
	id, run_id, seq, kind, model, name, payload_json, truncated, raw_blob_id,
	duration_ms, input_tokens, cached_tokens, output_tokens, cost_usd, created_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`

func insertRunStepArgs(b sqlBackend, step *RunStep) []any {
	return []any{
		step.ID, step.RunID, step.Seq, string(step.Kind), step.Model, step.Name,
		step.PayloadJSON, b.encodeBool(step.Truncated), step.RawBlobID,
		step.DurationMs, step.InputTokens, step.CachedTokens, step.OutputTokens,
		step.CostUSD, b.encodeTime(step.CreatedAt),
	}
}

func prepareFinalizeRunStep(run *Run, now time.Time, step *RunStep) (*RunStep, error) {
	if step == nil {
		return nil, nil
	}
	cp := *step
	if cp.RunID == "" {
		cp.RunID = run.ID
	}
	if cp.RunID != run.ID {
		return nil, fmt.Errorf("store: finalize step run_id %q does not match run %q", cp.RunID, run.ID)
	}
	if cp.ID == "" {
		cp.ID = uuid.NewString()
	}
	if cp.CreatedAt.IsZero() {
		cp.CreatedAt = now
	} else {
		cp.CreatedAt = cp.CreatedAt.UTC()
	}
	return &cp, nil
}

func prepareFinalizeRunEvents(run *Run, now time.Time, events []RunEvent) ([]RunEvent, error) {
	if run == nil || run.ID == "" {
		return nil, errors.New("store: run id is required")
	}
	if !isTerminalRunPhase(run.Phase) {
		return nil, fmt.Errorf("store: finalize run %q requires terminal phase, got %q", run.ID, run.Phase)
	}
	prepared := make([]RunEvent, len(events))
	for i, ev := range events {
		if ev.RunID == "" {
			ev.RunID = run.ID
		}
		if ev.RunID != run.ID {
			return nil, fmt.Errorf("store: finalize event run_id %q does not match run %q", ev.RunID, run.ID)
		}
		if ev.Type == "" {
			return nil, errors.New("store: event type is required")
		}
		if ev.PayloadJSON == "" {
			ev.PayloadJSON = "{}"
		}
		if ev.CreatedAt.IsZero() {
			ev.CreatedAt = now
		} else {
			ev.CreatedAt = ev.CreatedAt.UTC()
		}
		prepared[i] = ev
	}
	return prepared, nil
}

func scanRunWith(b sqlBackend, row sqlScanner) (*Run, error) {
	var r Run
	dryRunDest, getDryRun := b.newBoolDest()
	prVerifiedDest, getPRVerified := b.newBoolDest()
	startedDest, parseStarted := b.newTimeDest()
	finishedDest, parseFinished := b.newNullTimeDest()
	updatedDest, parseUpdated := b.newTimeDest()

	err := row.Scan(
		&r.ID, &r.Namespace, &r.Name, &r.PolicyName, &r.RepoName, &r.DedupeKey, &r.TargetPath, &r.RootCause,
		&r.TriggerSource, &r.Phase, &r.Tier, dryRunDest, &r.TrustDecision, &r.InputJSON, &r.OutputJSON,
		&r.ModelPrimary, &r.ModelVerifier, &r.Steps,
		&r.InputTokens, &r.CachedTokens, &r.OutputTokens, &r.ReasoningTokens, &r.CostUSD,
		&r.PRURL, &r.PRNumber, &r.PRBranch, &r.PRCommitSHA, prVerifiedDest, &r.PRState,
		&r.Lesson, &r.SuggestedRule, &r.Error, startedDest, finishedDest, updatedDest,
	)
	if err != nil {
		return nil, err
	}
	r.DryRun = getDryRun()
	r.PRVerified = getPRVerified()

	var parseErr error
	if r.StartedAt, parseErr = parseStarted(); parseErr != nil {
		return nil, fmt.Errorf("parse started_at: %w", parseErr)
	}
	if r.FinishedAt, parseErr = parseFinished(); parseErr != nil {
		return nil, fmt.Errorf("parse finished_at: %w", parseErr)
	}
	if r.UpdatedAt, parseErr = parseUpdated(); parseErr != nil {
		return nil, fmt.Errorf("parse updated_at: %w", parseErr)
	}
	return &r, nil
}

func (s *sqlStore) GetRun(ctx context.Context, id string) (*Run, error) {
	b := s.b
	row := b.queryRow(ctx, `SELECT `+runSelectColumns+` FROM runs WHERE id = ?`, id)
	run, err := scanRunWith(b, row)
	if b.isNoRows(err) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("store: get run %q: %w", id, err)
	}
	return run, nil
}

func (s *sqlStore) GetRunByNamespacedName(ctx context.Context, namespace, name string) (*Run, error) {
	b := s.b
	row := b.queryRow(
		ctx,
		`SELECT `+runSelectColumns+` FROM runs WHERE namespace = ? AND name = ?`,
		namespace,
		name,
	)
	run, err := scanRunWith(b, row)
	if b.isNoRows(err) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("store: get run %s/%s: %w", namespace, name, err)
	}
	return run, nil
}

func (s *sqlStore) ListRuns(ctx context.Context, filter RunFilter) (out []Run, err error) {
	b := s.b
	var (
		clauses []string
		args    []any
	)
	if len(filter.Namespaces) > 0 {
		placeholders := make([]string, 0, len(filter.Namespaces))
		for _, ns := range filter.Namespaces {
			if trimmed := strings.TrimSpace(ns); trimmed != "" {
				placeholders = append(placeholders, "?")
				args = append(args, trimmed)
			}
		}
		if len(placeholders) > 0 {
			clauses = append(clauses, "namespace IN ("+strings.Join(placeholders, ", ")+")")
		}
	}
	if filter.PolicyName != "" {
		clauses = append(clauses, "policy_name = ?")
		args = append(args, filter.PolicyName)
	}
	if filter.Phase != "" {
		clauses = append(clauses, "phase = ?")
		args = append(args, filter.Phase)
	}
	if filter.DedupeKey != "" {
		clauses = append(clauses, "dedupe_key = ?")
		args = append(args, filter.DedupeKey)
	}
	if filter.PRState != "" {
		clauses = append(clauses, "pr_state = ?")
		args = append(args, filter.PRState)
	}
	if filter.Tier != nil {
		clauses = append(clauses, "tier = ?")
		args = append(args, *filter.Tier)
	}
	if filter.Since != nil {
		clauses = append(clauses, "started_at >= ?")
		args = append(args, b.encodeTime(filter.Since.UTC()))
	}

	var qb strings.Builder
	qb.WriteString("SELECT ")
	qb.WriteString(runSelectColumns)
	qb.WriteString(" FROM runs")
	if len(clauses) > 0 {
		qb.WriteString(" WHERE ")
		qb.WriteString(strings.Join(clauses, " AND "))
	}
	qb.WriteString(" ORDER BY started_at DESC, id DESC")

	limit := filter.Limit
	if limit <= 0 {
		limit = 50
	}
	qb.WriteString(" LIMIT ?")
	args = append(args, limit)
	if filter.Offset > 0 {
		qb.WriteString(" OFFSET ?")
		args = append(args, filter.Offset)
	}

	rows, err := b.query(ctx, qb.String(), args...)
	if err != nil {
		return nil, fmt.Errorf("store: list runs: %w", err)
	}
	defer func() {
		err = errors.Join(err, rows.Close())
	}()

	for rows.Next() {
		run, scanErr := scanRunWith(b, rows)
		if scanErr != nil {
			return nil, fmt.Errorf("store: scan run: %w", scanErr)
		}
		out = append(out, *run)
	}
	if iterErr := rows.Err(); iterErr != nil {
		return nil, fmt.Errorf("store: iterate runs: %w", iterErr)
	}
	return out, nil
}

func (s *sqlStore) ListRecentByDedupeKey(ctx context.Context, policyName, dedupeKey string, limit int) (out []RunHistoryRecord, err error) {
	b := s.b
	if policyName == "" || dedupeKey == "" {
		return nil, nil
	}
	if limit <= 0 {
		limit = 5
	}

	const q = `
SELECT
	id, policy_name, dedupe_key, target_path, phase, root_cause,
	pr_number, pr_state, lesson, suggested_rule, finished_at
FROM runs
WHERE policy_name = ?
  AND dedupe_key = ?
  AND finished_at IS NOT NULL
ORDER BY finished_at DESC, id DESC
LIMIT ?`

	rows, err := b.query(ctx, q, policyName, dedupeKey, limit)
	if err != nil {
		return nil, fmt.Errorf("store: list recent runs for %s/%s: %w", policyName, dedupeKey, err)
	}
	defer func() {
		err = errors.Join(err, rows.Close())
	}()

	for rows.Next() {
		var rec RunHistoryRecord
		finishedDest, parseFinished := b.newTimeDest()
		if scanErr := rows.Scan(
			&rec.RunID,
			&rec.PolicyName,
			&rec.DedupeKey,
			&rec.TargetPath,
			&rec.Phase,
			&rec.RootCause,
			&rec.PRNumber,
			&rec.PRState,
			&rec.Lesson,
			&rec.SuggestedRule,
			finishedDest,
		); scanErr != nil {
			return nil, fmt.Errorf("store: scan run history: %w", scanErr)
		}
		t, parseErr := parseFinished()
		if parseErr != nil {
			return nil, fmt.Errorf("store: parse finished_at: %w", parseErr)
		}
		rec.FinishedAt = t
		out = append(out, rec)
	}
	if iterErr := rows.Err(); iterErr != nil {
		return nil, fmt.Errorf("store: iterate run history: %w", iterErr)
	}
	return out, nil
}

func (s *sqlStore) AppendStep(ctx context.Context, step *RunStep) error {
	b := s.b
	if step == nil || step.RunID == "" {
		return errors.New("store: step run_id is required")
	}
	if step.ID == "" {
		step.ID = uuid.NewString()
	}
	if step.CreatedAt.IsZero() {
		step.CreatedAt = b.now()
	} else {
		step.CreatedAt = step.CreatedAt.UTC()
	}

	execInsert := func(target sqlBackend) error {
		if _, err := target.exec(ctx, insertRunStepSQL, insertRunStepArgs(target, step)...); err != nil {
			return fmt.Errorf("store: append step for run %q: %w", step.RunID, err)
		}
		return nil
	}

	if step.Seq > 0 {
		return execInsert(b)
	}

	return b.withTx(ctx, func(tx sqlBackend) error {
		if lockSuffix := tx.forUpdateSuffix(); lockSuffix != "" {
			var lockedID string
			if lockErr := tx.queryRow(ctx, `SELECT id FROM runs WHERE id = ?`+lockSuffix, step.RunID).Scan(&lockedID); lockErr != nil && !tx.isNoRows(lockErr) {
				return fmt.Errorf("store: lock run %q for step seq: %w", step.RunID, lockErr)
			}
		}
		var nextSeq int
		if seqErr := tx.queryRow(ctx, `SELECT COALESCE(MAX(seq), 0) + 1 FROM run_steps WHERE run_id = ?`, step.RunID).Scan(&nextSeq); seqErr != nil {
			return fmt.Errorf("store: allocate next step seq for run %q: %w", step.RunID, seqErr)
		}
		step.Seq = nextSeq
		return execInsert(tx)
	})
}

func (s *sqlStore) ListSteps(ctx context.Context, runID string) (out []RunStep, err error) {
	b := s.b
	const q = `
SELECT
	id, run_id, seq, kind, model, name, payload_json, truncated, raw_blob_id,
	duration_ms, input_tokens, cached_tokens, output_tokens, cost_usd, created_at
FROM run_steps
WHERE run_id = ?
ORDER BY seq ASC, id ASC`
	rows, err := b.query(ctx, q, runID)
	if err != nil {
		return nil, fmt.Errorf("store: list steps for run %q: %w", runID, err)
	}
	defer func() {
		err = errors.Join(err, rows.Close())
	}()

	for rows.Next() {
		var (
			st   RunStep
			kind string
		)
		truncDest, getTrunc := b.newBoolDest()
		createdDest, parseCreated := b.newTimeDest()
		if scanErr := rows.Scan(
			&st.ID, &st.RunID, &st.Seq, &kind, &st.Model, &st.Name, &st.PayloadJSON,
			truncDest, &st.RawBlobID, &st.DurationMs, &st.InputTokens, &st.CachedTokens,
			&st.OutputTokens, &st.CostUSD, createdDest,
		); scanErr != nil {
			return nil, fmt.Errorf("store: scan step: %w", scanErr)
		}
		t, parseErr := parseCreated()
		if parseErr != nil {
			return nil, fmt.Errorf("store: parse step created_at: %w", parseErr)
		}
		st.Kind = StepKind(kind)
		st.Truncated = getTrunc()
		st.CreatedAt = t
		out = append(out, st)
	}
	if iterErr := rows.Err(); iterErr != nil {
		return nil, fmt.Errorf("store: iterate steps: %w", iterErr)
	}
	return out, nil
}

func (s *sqlStore) PutArtifact(ctx context.Context, artifact *Artifact) error {
	b := s.b
	if artifact == nil || artifact.RunID == "" {
		return errors.New("store: artifact run_id is required")
	}
	if artifact.ID == "" {
		artifact.ID = uuid.NewString()
	}
	if artifact.ContentType == "" {
		artifact.ContentType = "application/octet-stream"
	}
	if artifact.CreatedAt.IsZero() {
		artifact.CreatedAt = b.now()
	} else {
		artifact.CreatedAt = artifact.CreatedAt.UTC()
	}
	artifact.SizeBytes = int64(len(artifact.Body))
	compressed := b.compress(artifact.Body)

	const q = `
INSERT INTO artifacts (id, run_id, kind, content_type, size_bytes, body, created_at)
VALUES (?, ?, ?, ?, ?, ?, ?)`
	if _, err := b.exec(ctx, q,
		artifact.ID, artifact.RunID, string(artifact.Kind), artifact.ContentType,
		artifact.SizeBytes, compressed, b.encodeTime(artifact.CreatedAt),
	); err != nil {
		return fmt.Errorf("store: put artifact %q: %w", artifact.ID, err)
	}
	return nil
}

func (s *sqlStore) GetArtifact(ctx context.Context, id string) (*Artifact, error) {
	b := s.b
	const q = `
SELECT id, run_id, kind, content_type, size_bytes, body, created_at
FROM artifacts
WHERE id = ?`
	var (
		art        Artifact
		kind       string
		compressed []byte
	)
	createdDest, parseCreated := b.newTimeDest()
	err := b.queryRow(ctx, q, id).Scan(
		&art.ID, &art.RunID, &kind, &art.ContentType, &art.SizeBytes, &compressed, createdDest,
	)
	if b.isNoRows(err) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("store: get artifact %q: %w", id, err)
	}
	decoded, err := b.decompress(compressed)
	if err != nil {
		return nil, fmt.Errorf("store: decompress artifact %q: %w", id, err)
	}
	t, err := parseCreated()
	if err != nil {
		return nil, fmt.Errorf("store: parse artifact created_at: %w", err)
	}
	art.Kind = ArtifactKind(kind)
	art.Body = decoded
	art.CreatedAt = t
	return &art, nil
}

func (s *sqlStore) ListArtifacts(ctx context.Context, runID string) (out []ArtifactMeta, err error) {
	b := s.b
	const q = `
SELECT id, run_id, kind, content_type, size_bytes, created_at
FROM artifacts
WHERE run_id = ?
ORDER BY created_at ASC, id ASC`
	rows, err := b.query(ctx, q, runID)
	if err != nil {
		return nil, fmt.Errorf("store: list artifacts for run %q: %w", runID, err)
	}
	defer func() {
		err = errors.Join(err, rows.Close())
	}()

	for rows.Next() {
		var (
			meta ArtifactMeta
			kind string
		)
		createdDest, parseCreated := b.newTimeDest()
		if scanErr := rows.Scan(
			&meta.ID, &meta.RunID, &kind, &meta.ContentType, &meta.SizeBytes, createdDest,
		); scanErr != nil {
			return nil, fmt.Errorf("store: scan artifact meta: %w", scanErr)
		}
		t, parseErr := parseCreated()
		if parseErr != nil {
			return nil, fmt.Errorf("store: parse artifact created_at: %w", parseErr)
		}
		meta.Kind = ArtifactKind(kind)
		meta.CreatedAt = t
		out = append(out, meta)
	}
	if iterErr := rows.Err(); iterErr != nil {
		return nil, fmt.Errorf("store: iterate artifacts: %w", iterErr)
	}
	return out, nil
}

func scanCheckpointWith(b sqlBackend, row sqlScanner) (*Checkpoint, error) {
	var (
		cp            Checkpoint
		compressed    []byte
		decision      string
		approvalsJSON string
	)
	decidedDest, parseDecided := b.newNullTimeDest()
	expiresDest, parseExpires := b.newTimeDest()
	createdDest, parseCreated := b.newTimeDest()
	updatedDest, parseUpdated := b.newTimeDest()

	err := row.Scan(
		&cp.RunID, &cp.PolicyNamespace, &cp.PolicyName, &cp.RepoName, &compressed,
		&decision, &cp.DecidedBy, decidedDest, &cp.Comment, &approvalsJSON, &cp.RequiredApprovals,
		expiresDest, createdDest, updatedDest,
	)
	if err != nil {
		return nil, err
	}
	decoded, err := b.decompress(compressed)
	if err != nil {
		return nil, fmt.Errorf("decompress checkpoint %q: %w", cp.RunID, err)
	}
	cp.CheckpointBlob = decoded
	cp.Decision = ApprovalDecision(decision)
	approvals, err := unmarshalApprovalVotes(approvalsJSON)
	if err != nil {
		return nil, err
	}
	cp.Approvals = approvals

	var parseErr error
	if cp.DecidedAt, parseErr = parseDecided(); parseErr != nil {
		return nil, fmt.Errorf("parse checkpoint decided_at: %w", parseErr)
	}
	if cp.ExpiresAt, parseErr = parseExpires(); parseErr != nil {
		return nil, fmt.Errorf("parse checkpoint expires_at: %w", parseErr)
	}
	if cp.CreatedAt, parseErr = parseCreated(); parseErr != nil {
		return nil, fmt.Errorf("parse checkpoint created_at: %w", parseErr)
	}
	if cp.UpdatedAt, parseErr = parseUpdated(); parseErr != nil {
		return nil, fmt.Errorf("parse checkpoint updated_at: %w", parseErr)
	}
	return &cp, nil
}

func (s *sqlStore) SaveCheckpoint(ctx context.Context, cp *Checkpoint) error {
	b := s.b
	if cp == nil || cp.RunID == "" {
		return errors.New("store: checkpoint run_id is required")
	}
	if cp.PolicyName == "" {
		return errors.New("store: checkpoint policy_name is required")
	}
	now := b.now()
	if cp.Decision == "" {
		cp.Decision = ApprovalDecisionPending
	}
	if cp.RequiredApprovals <= 0 {
		cp.RequiredApprovals = 1
	}
	if cp.CreatedAt.IsZero() {
		cp.CreatedAt = now
	} else {
		cp.CreatedAt = cp.CreatedAt.UTC()
	}
	if cp.UpdatedAt.IsZero() {
		cp.UpdatedAt = now
	} else {
		cp.UpdatedAt = cp.UpdatedAt.UTC()
	}
	if cp.ExpiresAt.IsZero() {
		cp.ExpiresAt = now.Add(24 * time.Hour)
	} else {
		cp.ExpiresAt = cp.ExpiresAt.UTC()
	}
	approvalsJSON, err := marshalApprovalVotes(cp.Approvals)
	if err != nil {
		return err
	}
	compressed := b.compress(cp.CheckpointBlob)

	const q = `
INSERT INTO run_checkpoints (
	run_id, policy_namespace, policy_name, repo_name, checkpoint_blob,
	decision, decided_by, decided_at, comment, approvals_json, required_approvals,
	expires_at, created_at, updated_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`
	if _, err := b.exec(ctx, q,
		cp.RunID, cp.PolicyNamespace, cp.PolicyName, cp.RepoName, compressed,
		string(cp.Decision), cp.DecidedBy, b.encodeNullSortableTime(cp.DecidedAt),
		cp.Comment, approvalsJSON, cp.RequiredApprovals,
		b.encodeSortableTime(cp.ExpiresAt), b.encodeSortableTime(cp.CreatedAt), b.encodeSortableTime(cp.UpdatedAt),
	); err != nil {
		return fmt.Errorf("store: save checkpoint %q: %w", cp.RunID, err)
	}
	return nil
}

func (s *sqlStore) GetCheckpoint(ctx context.Context, runID string) (*Checkpoint, error) {
	b := s.b
	row := b.queryRow(ctx, `SELECT `+checkpointSelectColumns+` FROM run_checkpoints WHERE run_id = ?`, runID)
	cp, err := scanCheckpointWith(b, row)
	if b.isNoRows(err) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("store: get checkpoint %q: %w", runID, err)
	}
	return cp, nil
}

func (s *sqlStore) DecideCheckpoint(ctx context.Context, runID string,
	decision ApprovalDecision,
	actor, comment string,
	decidedAt time.Time) (*Checkpoint, error) {
	b := s.b
	if runID == "" {
		return nil, errors.New("store: checkpoint run_id is required")
	}
	switch decision {
	case ApprovalDecisionApproved, ApprovalDecisionRejected, ApprovalDecisionExpired:
	default:
		return nil, fmt.Errorf("store: invalid checkpoint decision %q", decision)
	}
	if decidedAt.IsZero() {
		decidedAt = b.now()
	} else {
		decidedAt = decidedAt.UTC()
	}

	var out *Checkpoint
	err := b.withTx(ctx, func(tx sqlBackend) error {
		const updateQ = `
UPDATE run_checkpoints
SET decision = ?, decided_by = ?, decided_at = ?, comment = ?, updated_at = ?
WHERE run_id = ? AND decision = ?`
		ts := tx.encodeSortableTime(decidedAt)
		affected, execErr := tx.exec(ctx, updateQ,
			string(decision), actor, ts, comment, ts,
			runID, string(ApprovalDecisionPending),
		)
		if execErr != nil {
			return fmt.Errorf("store: decide checkpoint %q: %w", runID, execErr)
		}
		if affected == 0 {
			var exists int
			checkErr := tx.queryRow(ctx, `SELECT 1 FROM run_checkpoints WHERE run_id = ?`, runID).Scan(&exists)
			if tx.isNoRows(checkErr) {
				return ErrNotFound
			}
			if checkErr != nil {
				return fmt.Errorf("store: check checkpoint existence %q: %w", runID, checkErr)
			}
			return ErrConflict
		}
		cp, scanErr := scanCheckpointWith(tx, tx.queryRow(ctx, `SELECT `+checkpointSelectColumns+` FROM run_checkpoints WHERE run_id = ?`, runID))
		if scanErr != nil {
			return fmt.Errorf("store: reload decided checkpoint %q: %w", runID, scanErr)
		}
		out = cp
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (s *sqlStore) RecordApprovalVote(ctx context.Context, runID string,
	vote ApprovalVote,
	required int) (*RunCheckpoint, bool, error) {
	b := s.b
	runID = strings.TrimSpace(runID)
	if runID == "" {
		return nil, false, errors.New("store: checkpoint run_id is required")
	}
	actor := strings.TrimSpace(vote.Actor)
	if actor == "" {
		return nil, false, errors.New("store: approval vote actor is required")
	}
	vote.Actor = actor
	if vote.DecidedAt.IsZero() {
		vote.DecidedAt = b.now()
	} else {
		vote.DecidedAt = vote.DecidedAt.UTC()
	}

	var (
		updated   *Checkpoint
		completed bool
	)
	err := b.withTx(ctx, func(tx sqlBackend) error {
		cp, loadErr := scanCheckpointWith(tx, tx.queryRow(ctx, `SELECT `+checkpointSelectColumns+` FROM run_checkpoints WHERE run_id = ?`+tx.forUpdateSuffix(), runID))
		if tx.isNoRows(loadErr) {
			return ErrNotFound
		}
		if loadErr != nil {
			return fmt.Errorf("store: load checkpoint %q for approval vote: %w", runID, loadErr)
		}
		if cp.Decision != ApprovalDecisionPending {
			return ErrConflict
		}
		for _, existing := range cp.Approvals {
			if strings.EqualFold(strings.TrimSpace(existing.Actor), vote.Actor) {
				return ErrAlreadyVoted
			}
		}

		effectiveRequired := required
		if effectiveRequired <= 0 {
			if cp.RequiredApprovals > 0 {
				effectiveRequired = cp.RequiredApprovals
			} else {
				effectiveRequired = 1
			}
		}

		approvals := make([]ApprovalVote, len(cp.Approvals), len(cp.Approvals)+1)
		copy(approvals, cp.Approvals)
		approvals = append(approvals, vote)

		approvalsJSON, marshalErr := marshalApprovalVotes(approvals)
		if marshalErr != nil {
			return marshalErr
		}
		completed = len(approvals) >= effectiveRequired
		nowVal := tx.encodeSortableTime(vote.DecidedAt)

		var (
			affected int64
			execErr  error
		)
		if completed {
			const completeQ = `
UPDATE run_checkpoints
SET decision = ?, decided_by = ?, decided_at = ?, comment = ?,
    approvals_json = ?, required_approvals = ?, updated_at = ?
WHERE run_id = ? AND decision = ?`
			affected, execErr = tx.exec(ctx, completeQ,
				string(ApprovalDecisionApproved), vote.Actor, nowVal, vote.Comment,
				approvalsJSON, effectiveRequired, nowVal,
				runID, string(ApprovalDecisionPending),
			)
		} else {
			const voteQ = `
UPDATE run_checkpoints
SET approvals_json = ?, required_approvals = ?, updated_at = ?
WHERE run_id = ? AND decision = ?`
			affected, execErr = tx.exec(ctx, voteQ,
				approvalsJSON, effectiveRequired, nowVal,
				runID, string(ApprovalDecisionPending),
			)
		}
		if execErr != nil {
			return fmt.Errorf("store: update approval vote %q: %w", runID, execErr)
		}
		if affected == 0 {
			return ErrConflict
		}

		reloaded, scanErr := scanCheckpointWith(tx, tx.queryRow(ctx, `SELECT `+checkpointSelectColumns+` FROM run_checkpoints WHERE run_id = ?`, runID))
		if scanErr != nil {
			return fmt.Errorf("store: reload voted checkpoint %q: %w", runID, scanErr)
		}
		updated = reloaded
		return nil
	})
	if err != nil {
		return nil, false, err
	}
	return updated, completed, nil
}

func (s *sqlStore) ListPendingApprovals(ctx context.Context, policyName string) (out []Checkpoint, err error) {
	b := s.b
	var (
		q    string
		args []any
	)
	if strings.TrimSpace(policyName) != "" {
		q = `SELECT ` + checkpointSelectColumns + ` FROM run_checkpoints WHERE decision = ? AND policy_name = ? ORDER BY expires_at ASC, created_at ASC, run_id ASC`
		args = []any{string(ApprovalDecisionPending), policyName}
	} else {
		q = `SELECT ` + checkpointSelectColumns + ` FROM run_checkpoints WHERE decision = ? ORDER BY expires_at ASC, created_at ASC, run_id ASC`
		args = []any{string(ApprovalDecisionPending)}
	}
	rows, err := b.query(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("store: list pending approvals: %w", err)
	}
	defer func() {
		err = errors.Join(err, rows.Close())
	}()

	for rows.Next() {
		cp, scanErr := scanCheckpointWith(b, rows)
		if scanErr != nil {
			return nil, fmt.Errorf("store: scan pending checkpoint: %w", scanErr)
		}
		out = append(out, *cp)
	}
	if iterErr := rows.Err(); iterErr != nil {
		return nil, fmt.Errorf("store: iterate pending checkpoints: %w", iterErr)
	}
	return out, nil
}

const (
	listExpiredCheckpointsFirstPageSQL = `SELECT ` + checkpointSelectColumns + `
FROM run_checkpoints
WHERE decision = ? AND EXISTS (
	SELECT 1 FROM runs
	WHERE runs.id = run_checkpoints.run_id
	  AND phase NOT IN ` + terminalRunPhasesSQL + `
)
ORDER BY expires_at ASC, run_id ASC
LIMIT ?`

	listExpiredCheckpointsAfterCursorSQL = `SELECT ` + checkpointSelectColumns + `
FROM run_checkpoints
WHERE decision = ?
  AND (expires_at, run_id) > (?, ?)
  AND EXISTS (
	SELECT 1 FROM runs
	WHERE runs.id = run_checkpoints.run_id
	  AND phase NOT IN ` + terminalRunPhasesSQL + `
)
ORDER BY expires_at ASC, run_id ASC
LIMIT ?`
)

func (s *sqlStore) ListExpiredCheckpointsForFinalization(ctx context.Context, after *ExpiredCheckpointCursor, limit int) (out []Checkpoint, err error) {
	if limit <= 0 {
		return nil, errors.New("store: expired checkpoint limit must be positive")
	}
	b := s.b
	var rows sqlRows
	if after == nil || (after.ExpiresAt.IsZero() && after.RunID == "") {
		rows, err = b.query(ctx, listExpiredCheckpointsFirstPageSQL, string(ApprovalDecisionExpired), limit)
	} else {
		rows, err = b.query(ctx, listExpiredCheckpointsAfterCursorSQL, string(ApprovalDecisionExpired), b.encodeSortableTime(after.ExpiresAt), after.RunID, limit)
	}
	if err != nil {
		return nil, fmt.Errorf("store: list expired checkpoints for finalization: %w", err)
	}
	defer func() {
		err = errors.Join(err, rows.Close())
	}()
	for rows.Next() {
		cp, scanErr := scanCheckpointWith(b, rows)
		if scanErr != nil {
			return nil, fmt.Errorf("store: scan expired checkpoint for finalization: %w", scanErr)
		}
		out = append(out, *cp)
	}
	if iterErr := rows.Err(); iterErr != nil {
		return nil, fmt.Errorf("store: iterate expired checkpoints for finalization: %w", iterErr)
	}
	return out, nil
}

func (s *sqlStore) ListEvents(ctx context.Context, filter EventFilter) (out []RunEvent, err error) {
	b := s.b
	var (
		clauses []string
		args    []any
	)
	if filter.RunID != "" {
		clauses = append(clauses, "e.run_id = ?")
		args = append(args, filter.RunID)
	}
	if filter.PolicyName != "" {
		clauses = append(clauses, "e.policy_name = ?")
		args = append(args, filter.PolicyName)
	}
	if filter.AfterID > 0 {
		clauses = append(clauses, "e.id > ?")
		args = append(args, filter.AfterID)
	}

	if len(filter.Namespaces) > 0 {
		clauses = append(clauses, "r.namespace IN (?"+strings.Repeat(", ?", len(filter.Namespaces)-1)+")")
		for _, ns := range filter.Namespaces {
			args = append(args, ns)
		}
	}

	var qb strings.Builder
	qb.WriteString("SELECT e.id, e.run_id, r.namespace, e.policy_name, e.type, e.payload_json, e.created_at FROM run_events e JOIN runs r ON r.id = e.run_id")
	if len(clauses) > 0 {
		qb.WriteString(" WHERE ")
		qb.WriteString(strings.Join(clauses, " AND "))
	}
	qb.WriteString(" ORDER BY e.id ASC")

	limit := filter.Limit
	if limit <= 0 {
		limit = 200
	}
	qb.WriteString(" LIMIT ?")
	args = append(args, limit)

	rows, err := b.query(ctx, qb.String(), args...)
	if err != nil {
		return nil, fmt.Errorf("store: list events: %w", err)
	}
	defer func() {
		err = errors.Join(err, rows.Close())
	}()

	for rows.Next() {
		var ev RunEvent
		createdDest, parseCreated := b.newTimeDest()
		if scanErr := rows.Scan(&ev.ID, &ev.RunID, &ev.Namespace, &ev.PolicyName, &ev.Type, &ev.PayloadJSON, createdDest); scanErr != nil {
			return nil, fmt.Errorf("store: scan event: %w", scanErr)
		}
		t, parseErr := parseCreated()
		if parseErr != nil {
			return nil, fmt.Errorf("store: parse event created_at: %w", parseErr)
		}
		ev.CreatedAt = t
		out = append(out, ev)
	}
	if iterErr := rows.Err(); iterErr != nil {
		return nil, fmt.Errorf("store: iterate events: %w", iterErr)
	}
	return out, nil
}

type diffGateStepPayload struct {
	Allowed    bool `json:"allowed"`
	Violations []struct {
		Reason string `json:"reason"`
	} `json:"violations"`
}

func (s *sqlStore) GetOverviewStats(ctx context.Context, now time.Time) (stats *OverviewStats, err error) {
	b := s.b
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}

	cutoff7d := now.Add(-7 * 24 * time.Hour)
	cutoff30d := now.Add(-30 * 24 * time.Hour)

	out := &OverviewStats{
		GeneratedAt:   now,
		ActiveByTier:  map[string]int{},
		Runs7d:        WindowStats{ByPhase: map[string]int{}},
		Runs30d:       WindowStats{ByPhase: map[string]int{}},
		PolicyDenials: map[string]int{},
		Policies:      []PolicySummary{},
	}

	const runsQuery = `
SELECT
	policy_name, repo_name, phase, tier,
	input_tokens, cached_tokens, output_tokens, reasoning_tokens, cost_usd,
	pr_url, pr_number, pr_verified, pr_state, started_at
FROM runs
ORDER BY started_at DESC, id DESC`

	rows, err := b.query(ctx, runsQuery)
	if err != nil {
		return nil, fmt.Errorf("store: query runs for overview: %w", err)
	}
	defer func() {
		err = errors.Join(err, rows.Close())
	}()

	policyMap := map[string]*PolicySummary{}
	prAcc := newPRStatsAccumulator()
	ensurePolicy := func(policyName, repoName string) *PolicySummary {
		ps, ok := policyMap[policyName]
		if !ok {
			ps = &PolicySummary{
				PolicyName: policyName,
				RepoName:   repoName,
			}
			policyMap[policyName] = ps
		} else if ps.RepoName == "" && repoName != "" {
			ps.RepoName = repoName
		}
		return ps
	}

	for rows.Next() {
		var (
			policyName      string
			repoName        string
			phase           string
			tier            int
			inputTokens     int64
			cachedTokens    int64
			outputTokens    int64
			reasoningTokens int64
			costUSD         float64
			prURL           string
			prNumber        int
			prState         string
		)
		prVerifiedDest, getPRVerified := b.newBoolDest()
		startedDest, parseStarted := b.newTimeDest()
		if scanErr := rows.Scan(
			&policyName, &repoName, &phase, &tier,
			&inputTokens, &cachedTokens, &outputTokens, &reasoningTokens, &costUSD,
			&prURL, &prNumber, prVerifiedDest, &prState, startedDest,
		); scanErr != nil {
			return nil, fmt.Errorf("store: scan overview run: %w", scanErr)
		}
		startedAt, parseErr := parseStarted()
		if parseErr != nil {
			return nil, fmt.Errorf("store: parse overview started_at: %w", parseErr)
		}
		prVerified := getPRVerified()

		ps := ensurePolicy(policyName, repoName)
		if ps.LastRunAt == nil || startedAt.After(*ps.LastRunAt) {
			t := startedAt
			ps.LastRunAt = &t
			ps.LastPhase = phase
		}

		out.TotalRuns++
		out.TotalCostUSD += costUSD
		out.TotalInputTokens += inputTokens
		out.TotalCachedTokens += cachedTokens
		ps.InputTokens += inputTokens
		ps.CachedTokens += cachedTokens

		if !isTerminalPhase(phase) {
			out.ActiveRuns++
			tierKey := strconv.Itoa(tier)
			out.ActiveByTier[tierKey]++
			ps.ActiveRuns++
		}

		if !startedAt.Before(cutoff7d) {
			out.Runs7d.Total++
			out.Runs7d.ByPhase[phase]++
			out.Runs7d.CostUSD += costUSD
			out.Runs7d.InputTokens += inputTokens
			out.Runs7d.CachedTokens += cachedTokens
			out.Runs7d.OutputTokens += outputTokens
			out.Runs7d.ReasoningTokens += reasoningTokens
			ps.Runs7d++
			ps.CostUSD7d += costUSD
		}
		if !startedAt.Before(cutoff30d) {
			out.Runs30d.Total++
			out.Runs30d.ByPhase[phase]++
			out.Runs30d.CostUSD += costUSD
			out.Runs30d.InputTokens += inputTokens
			out.Runs30d.CachedTokens += cachedTokens
			out.Runs30d.OutputTokens += outputTokens
			out.Runs30d.ReasoningTokens += reasoningTokens
			ps.Runs30d++
			ps.CostUSD30d += costUSD
			switch phase {
			case "Succeeded":
				ps.Succeeded30d++
			case "Failed":
				ps.Failed30d++
			case "Skipped":
				ps.Skipped30d++
			}
		}

		prAcc.record(out, ps, repoName, prURL, prNumber, prVerified, prState)
	}
	if iterErr := rows.Err(); iterErr != nil {
		return nil, fmt.Errorf("store: iterate overview runs: %w", iterErr)
	}

	if err := sqlAccumulatePolicyDenials(ctx, b, out, policyMap); err != nil {
		return nil, err
	}

	out.CacheHitRatio = computeCacheHitRatio(out.TotalInputTokens, out.TotalCachedTokens)
	out.Runs7d.CacheHitRatio = computeCacheHitRatio(out.Runs7d.InputTokens, out.Runs7d.CachedTokens)
	out.Runs30d.CacheHitRatio = computeCacheHitRatio(out.Runs30d.InputTokens, out.Runs30d.CachedTokens)

	policyNames := make([]string, 0, len(policyMap))
	for name := range policyMap {
		policyNames = append(policyNames, name)
	}
	sort.Strings(policyNames)
	for _, name := range policyNames {
		ps := policyMap[name]
		ps.CacheHitRatio = computeCacheHitRatio(ps.InputTokens, ps.CachedTokens)
		out.Policies = append(out.Policies, *ps)
	}

	return out, nil
}

func sqlAccumulatePolicyDenials(ctx context.Context, b sqlBackend, out *OverviewStats, policyMap map[string]*PolicySummary) (err error) {
	const q = `
SELECT r.policy_name, rs.payload_json
FROM run_steps rs
INNER JOIN runs r ON r.id = rs.run_id
WHERE rs.kind = ?`

	rows, err := b.query(ctx, q, string(StepKindDiffGate))
	if err != nil {
		return fmt.Errorf("store: query diff_gate steps: %w", err)
	}
	defer func() {
		err = errors.Join(err, rows.Close())
	}()

	for rows.Next() {
		var (
			policyName  string
			payloadJSON string
		)
		if scanErr := rows.Scan(&policyName, &payloadJSON); scanErr != nil {
			return fmt.Errorf("store: scan diff_gate step: %w", scanErr)
		}
		if strings.TrimSpace(payloadJSON) == "" {
			continue
		}
		var parsed diffGateStepPayload
		if unmarshalErr := json.Unmarshal([]byte(payloadJSON), &parsed); unmarshalErr != nil {
			continue
		}
		if parsed.Allowed {
			continue
		}
		if len(parsed.Violations) == 0 {
			out.PolicyDenials["unknown"]++
			out.PolicyDenialsTotal++
			if ps, ok := policyMap[policyName]; ok {
				ps.PolicyDenials++
			}
			continue
		}
		for _, v := range parsed.Violations {
			reason := strings.TrimSpace(v.Reason)
			if reason == "" {
				reason = "unknown"
			}
			out.PolicyDenials[reason]++
			out.PolicyDenialsTotal++
			if ps, ok := policyMap[policyName]; ok {
				ps.PolicyDenials++
			}
		}
	}
	if iterErr := rows.Err(); iterErr != nil {
		return fmt.Errorf("store: iterate diff_gate steps: %w", iterErr)
	}
	return nil
}

func sqlSumCostSince(ctx context.Context, b sqlBackend, namespace string, since time.Time) (total float64, err error) {
	ns := strings.TrimSpace(namespace)
	hasNS := ns != ""

	if since.IsZero() {
		if hasNS {
			if err := b.queryRow(ctx, `SELECT COALESCE(SUM(cost_usd), 0) FROM runs WHERE namespace = ?`, ns).Scan(&total); err != nil {
				return 0, fmt.Errorf("store: sum namespace %q cost: %w", ns, err)
			}
			return total, nil
		}
		if err := b.queryRow(ctx, `SELECT COALESCE(SUM(cost_usd), 0) FROM runs`).Scan(&total); err != nil {
			return 0, fmt.Errorf("store: sum cost: %w", err)
		}
		return total, nil
	}

	cutoff := since.UTC()
	if b.supportsSQLTimeFilter() {
		if hasNS {
			if err := b.queryRow(ctx, `SELECT COALESCE(SUM(cost_usd), 0) FROM runs WHERE namespace = ? AND started_at >= ?`, ns, cutoff).Scan(&total); err != nil {
				return 0, fmt.Errorf("store: sum namespace %q cost since %s: %w", ns, cutoff.Format(time.RFC3339), err)
			}
			return total, nil
		}
		if err := b.queryRow(ctx, `SELECT COALESCE(SUM(cost_usd), 0) FROM runs WHERE started_at >= ?`, cutoff).Scan(&total); err != nil {
			return 0, fmt.Errorf("store: sum cost since %s: %w", cutoff.Format(time.RFC3339), err)
		}
		return total, nil
	}

	var rows sqlRows
	if hasNS {
		rows, err = b.query(ctx, `SELECT started_at, cost_usd FROM runs WHERE namespace = ? AND cost_usd > 0`, ns)
		if err != nil {
			return 0, fmt.Errorf("store: sum namespace %q cost since %s: %w", ns, cutoff.Format(time.RFC3339), err)
		}
	} else {
		rows, err = b.query(ctx, `SELECT started_at, cost_usd FROM runs WHERE cost_usd > 0`)
		if err != nil {
			return 0, fmt.Errorf("store: sum cost since %s: %w", cutoff.Format(time.RFC3339), err)
		}
	}
	defer func() {
		err = errors.Join(err, rows.Close())
	}()

	for rows.Next() {
		var costUSD float64
		startedDest, parseStarted := b.newTimeDest()
		if scanErr := rows.Scan(startedDest, &costUSD); scanErr != nil {
			return 0, fmt.Errorf("store: scan cost row: %w", scanErr)
		}
		startedAt, parseErr := parseStarted()
		if parseErr != nil {
			return 0, fmt.Errorf("store: parse cost row started_at: %w", parseErr)
		}
		if !startedAt.Before(cutoff) {
			total += costUSD
		}
	}
	if iterErr := rows.Err(); iterErr != nil {
		return 0, fmt.Errorf("store: iterate cost rows: %w", iterErr)
	}
	return total, nil
}

func (s *sqlStore) GetTriggerCursor(ctx context.Context, key string) (*TriggerCursor, error) {
	b := s.b
	k := strings.TrimSpace(key)
	if k == "" {
		return nil, errors.New("store: trigger cursor key is required")
	}

	const q = `SELECT key, cursor, etag, updated_at FROM trigger_cursors WHERE key = ?`
	var cur TriggerCursor
	updatedDest, parseUpdated := b.newTimeDest()
	err := b.queryRow(ctx, q, k).Scan(&cur.Key, &cur.Cursor, &cur.ETag, updatedDest)
	if b.isNoRows(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("store: get trigger cursor %q: %w", k, err)
	}
	parsed, err := parseUpdated()
	if err != nil {
		return nil, fmt.Errorf("store: parse trigger cursor updated_at: %w", err)
	}
	cur.UpdatedAt = parsed.UTC()
	return &cur, nil
}

func (s *sqlStore) UpsertTriggerCursor(ctx context.Context, cur TriggerCursor) error {
	b := s.b
	k := strings.TrimSpace(cur.Key)
	if k == "" {
		return errors.New("store: trigger cursor key is required")
	}
	updatedAt := cur.UpdatedAt
	if updatedAt.IsZero() {
		updatedAt = b.now()
	} else {
		updatedAt = updatedAt.UTC()
	}

	const q = `
INSERT INTO trigger_cursors (key, cursor, etag, updated_at)
VALUES (?, ?, ?, ?)
ON CONFLICT(key) DO UPDATE SET
	cursor = excluded.cursor,
	etag = excluded.etag,
	updated_at = excluded.updated_at`
	if _, err := b.exec(ctx, q, k, cur.Cursor, cur.ETag, b.encodeSortableTime(updatedAt)); err != nil {
		return fmt.Errorf("store: upsert trigger cursor %q: %w", k, err)
	}
	return nil
}

func (s *sqlStore) GetSystemPauseState(ctx context.Context) (SystemPauseState, error) {
	b := s.b
	const q = `SELECT paused, reason, actor, origin, updated_at FROM system_pause_state WHERE id = 1`
	var state SystemPauseState
	pausedDest, getPaused := b.newBoolDest()
	updatedDest, parseUpdated := b.newNullTimeDest()
	err := b.queryRow(ctx, q).Scan(pausedDest, &state.Reason, &state.Actor, &state.Origin, updatedDest)
	if b.isNoRows(err) {
		return SystemPauseState{}, nil
	}
	if err != nil {
		return SystemPauseState{}, fmt.Errorf("store: get system pause state: %w", err)
	}
	state.Paused = getPaused()
	parsed, parseErr := parseUpdated()
	if parseErr != nil {
		return SystemPauseState{}, fmt.Errorf("store: parse system pause updated_at: %w", parseErr)
	}
	if parsed != nil {
		state.UpdatedAt = parsed.UTC()
	}
	return state, nil
}

func (s *sqlStore) SetSystemPauseState(ctx context.Context, state SystemPauseState) error {
	b := s.b
	updatedAt := state.UpdatedAt
	if updatedAt.IsZero() {
		updatedAt = b.now()
	} else {
		updatedAt = updatedAt.UTC()
	}

	const q = `
INSERT INTO system_pause_state (id, paused, reason, actor, origin, updated_at)
VALUES (1, ?, ?, ?, ?, ?)
ON CONFLICT(id) DO UPDATE SET
	paused = excluded.paused,
	reason = excluded.reason,
	actor = excluded.actor,
	origin = excluded.origin,
	updated_at = excluded.updated_at`
	if _, err := b.exec(ctx, q, b.encodeBool(state.Paused), state.Reason, state.Actor, state.Origin, b.encodeSortableTime(updatedAt)); err != nil {
		return fmt.Errorf("store: set system pause state: %w", err)
	}
	return nil
}

func (s *sqlStore) ClaimReviewAnswer(ctx context.Context, key, token string, now, until time.Time) (string, bool, error) {
	const claim = `
INSERT INTO review_answer_dedup (dedup_key, marker, lease_token, lease_until)
VALUES (?, ?, ?, ?)
ON CONFLICT(dedup_key) DO UPDATE SET lease_token = excluded.lease_token, lease_until = excluded.lease_until
WHERE review_answer_dedup.confirmed = 0 AND review_answer_dedup.lease_until <= ?
RETURNING marker`
	var marker string
	err := s.b.queryRow(ctx, claim, key, token, token, until.UnixNano(), now.UnixNano()).Scan(&marker)
	if err == nil {
		return marker, false, nil
	}
	if !s.b.isNoRows(err) {
		return "", false, fmt.Errorf("store: claim review answer: %w", err)
	}
	var confirmed int
	if err := s.b.queryRow(ctx, `SELECT confirmed FROM review_answer_dedup WHERE dedup_key = ?`, key).Scan(&confirmed); err != nil {
		return "", false, fmt.Errorf("store: read review answer confirmation: %w", err)
	}
	return "", confirmed != 0, nil
}

func (s *sqlStore) FinishReviewAnswer(ctx context.Context, key, token string, delivered bool) error {
	confirmed := 0
	if delivered {
		confirmed = 1
	}
	const update = `UPDATE review_answer_dedup SET confirmed = ?, lease_until = 0, lease_token = '' WHERE dedup_key = ? AND lease_token = ?`
	n, err := s.b.exec(ctx, update, confirmed, key, token)
	if err != nil {
		return fmt.Errorf("store: finish review answer: %w", err)
	}
	if n == 0 {
		return errors.New("store: review answer lease no longer held")
	}
	return nil
}

const shadowRunSelect = `SELECT id, namespace, policy_name, phase, dry_run, trust_decision, output_json, cost_usd, steps, pr_verified, pr_state, started_at, finished_at FROM runs`

const shadowScorecardBatchSize = 400

func sqlShadowRuns(ctx context.Context, b sqlBackend, since time.Time, namespaces []string) ([]shadowRunRow, error) {
	var where string
	var args []any
	if filter := normalizeNamespaceFilter(namespaces); len(filter) != 0 {
		where = " WHERE namespace IN (" + strings.Repeat("?,", len(filter)-1) + "?)"
		for _, namespace := range filter {
			args = append(args, namespace)
		}
	}
	if since.IsZero() {
		return readShadowRunRows(ctx, b, shadowRunSelect+where, args)
	}
	if b.supportsSQLTimeFilter() {
		if where == "" {
			where = " WHERE started_at >= ?"
		} else {
			where += " AND started_at >= ?"
		}
		rows, err := readShadowRunRows(ctx, b, shadowRunSelect+where, append(args, since.UTC()))
		// PostgreSQL timestamps have microsecond resolution. Recheck the
		// boundary in Go if the cutoff had sub-microsecond precision.
		return slices.DeleteFunc(rows, func(row shadowRunRow) bool { return row.StartedAt.Before(since) }), err
	}

	// SQLite stores variable-width RFC3339 timestamps. Compare times in Go,
	// but only read the potentially large output JSON for matching runs.
	ids, err := readShadowRunIDsSince(ctx, b, where, args, since)
	if err != nil {
		return nil, err
	}
	matched := make([]shadowRunRow, 0, len(ids))
	for batch := range slices.Chunk(ids, shadowScorecardBatchSize) {
		batchArgs := make([]any, len(batch))
		for i, id := range batch {
			batchArgs[i] = id
		}
		rows, err := readShadowRunRows(ctx, b, shadowRunSelect+" WHERE id IN ("+strings.Repeat("?,", len(batch)-1)+"?)", batchArgs)
		if err != nil {
			return nil, err
		}
		matched = append(matched, rows...)
	}
	return matched, nil
}

func readShadowRunIDsSince(ctx context.Context, b sqlBackend, where string, args []any, since time.Time) (ids []string, err error) {
	rows, err := b.query(ctx, "SELECT id, started_at FROM runs"+where, args...)
	if err != nil {
		return nil, fmt.Errorf("store: query shadow scorecard run times: %w", err)
	}
	defer func() {
		err = errors.Join(err, rows.Close())
	}()
	for rows.Next() {
		var id string
		startedDest, parseStarted := b.newTimeDest()
		if err := rows.Scan(&id, startedDest); err != nil {
			return nil, fmt.Errorf("store: scan shadow scorecard run time: %w", err)
		}
		startedAt, err := parseStarted()
		if err != nil {
			return nil, fmt.Errorf("store: parse shadow scorecard started_at: %w", err)
		}
		if !startedAt.Before(since) {
			ids = append(ids, id)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: iterate shadow scorecard run times: %w", err)
	}
	return ids, nil
}

func readShadowRunRows(ctx context.Context, b sqlBackend, query string, args []any) (matchedRows []shadowRunRow, err error) {
	rows, err := b.query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("store: query shadow scorecard runs: %w", err)
	}
	defer func() {
		err = errors.Join(err, rows.Close())
	}()

	for rows.Next() {
		var r shadowRunRow
		dryRunDest, getDryRun := b.newBoolDest()
		prVerifiedDest, getPRVerified := b.newBoolDest()
		startedDest, parseStarted := b.newTimeDest()
		finishedDest, parseFinished := b.newNullTimeDest()
		if scanErr := rows.Scan(
			&r.ID, &r.Namespace, &r.PolicyName, &r.Phase, dryRunDest, &r.TrustDecision, &r.OutputJSON,
			&r.CostUSD, &r.Steps, prVerifiedDest, &r.PRState, startedDest, finishedDest,
		); scanErr != nil {
			return nil, fmt.Errorf("store: scan shadow scorecard run: %w", scanErr)
		}
		startedAt, parseErr := parseStarted()
		if parseErr != nil {
			return nil, fmt.Errorf("store: parse shadow scorecard started_at: %w", parseErr)
		}
		r.DryRun = getDryRun()
		r.PRVerified = getPRVerified()
		r.StartedAt = startedAt
		if ft, ftErr := parseFinished(); ftErr == nil {
			r.FinishedAt = ft
		}
		matchedRows = append(matchedRows, r)
	}
	if iterErr := rows.Err(); iterErr != nil {
		return nil, fmt.Errorf("store: iterate shadow scorecard runs: %w", iterErr)
	}
	return matchedRows, nil
}

func (s *sqlStore) GetShadowScorecard(ctx context.Context, since time.Time, namespaces []string) (ShadowScorecard, error) {
	b := s.b
	matchedRows, err := sqlShadowRuns(ctx, b, since, namespaces)
	if err != nil {
		return ShadowScorecard{}, err
	}

	stepShadowCounts := make(map[string]int)
	stepObserveRuns := make(map[string]bool)
	preCheckSkipped := make(map[string]bool)
	for batch := range slices.Chunk(matchedRows, shadowScorecardBatchSize) {
		placeholders := make([]string, len(batch))
		stepArgs := make([]any, 0, 2+len(batch))
		stepArgs = append(stepArgs, string(StepKindAction), string(StepKindPreCheck))
		for i, run := range batch {
			placeholders[i] = "?"
			stepArgs = append(stepArgs, run.ID)
		}
		var stepQuery strings.Builder
		stepQuery.WriteString(`SELECT run_id, kind, name, payload_json FROM run_steps WHERE kind IN (?, ?) AND run_id IN (`)
		stepQuery.WriteString(strings.Join(placeholders, ","))
		stepQuery.WriteString(`)`)
		stepRows, stepErr := b.query(ctx, stepQuery.String(), stepArgs...)
		if stepErr != nil {
			return ShadowScorecard{}, fmt.Errorf("store: query shadow scorecard steps: %w", stepErr)
		}
		for stepRows.Next() {
			var runID, kind, name, payloadJSON string
			if scanErr := stepRows.Scan(&runID, &kind, &name, &payloadJSON); scanErr != nil {
				closeErr := stepRows.Close()
				return ShadowScorecard{}, errors.Join(fmt.Errorf("store: scan shadow scorecard step: %w", scanErr), closeErr)
			}
			switch StepKind(kind) {
			case StepKindAction:
				if isShadowActionStep(payloadJSON) {
					stepShadowCounts[runID]++
				} else if isObserveTrustStep(payloadJSON) {
					stepObserveRuns[runID] = true
				}
			case StepKindPreCheck:
				if isPreCheckSkipStep(name, payloadJSON) {
					preCheckSkipped[runID] = true
				}
			}
		}
		iterErr := stepRows.Err()
		closeErr := stepRows.Close()
		if iterErr != nil {
			return ShadowScorecard{}, fmt.Errorf("store: iterate shadow scorecard steps: %w", iterErr)
		}
		if closeErr != nil {
			return ShadowScorecard{}, fmt.Errorf("store: close shadow scorecard steps: %w", closeErr)
		}
	}

	return buildShadowScorecard(since, time.Now().UTC(), matchedRows, stepShadowCounts, stepObserveRuns, preCheckSkipped), nil
}

func (s *sqlStore) SumCostSince(ctx context.Context, since time.Time) (float64, error) {
	return sqlSumCostSince(ctx, s.b, "", since)
}

func (s *sqlStore) SumCostSinceByNamespace(ctx context.Context, namespace string, since time.Time) (float64, error) {
	if strings.TrimSpace(namespace) == "" {
		return 0, nil
	}
	return sqlSumCostSince(ctx, s.b, namespace, since)
}
