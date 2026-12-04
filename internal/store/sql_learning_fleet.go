package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
)

// RecordLearningSignal persists an active learning signal idempotently by Fingerprint.
func (s *sqlStore) RecordLearningSignal(ctx context.Context, sig *LearningSignal) (bool, error) {
	b := s.b
	if sig == nil {
		return false, errors.New("store: learning signal is nil")
	}
	fp := strings.TrimSpace(sig.Fingerprint)
	if fp == "" {
		return false, errors.New("store: learning signal fingerprint is required")
	}
	sig.Fingerprint = fp
	if strings.TrimSpace(sig.ID) == "" {
		sig.ID = uuid.NewString()
	}
	if sig.CreatedAt.IsZero() {
		sig.CreatedAt = b.now()
	} else {
		sig.CreatedAt = sig.CreatedAt.UTC()
	}

	const q = `
INSERT INTO learning_signals (
	id, repo_namespace, repo_name, policy_name, run_id, source, pr_number,
	actor, summary, rule_candidate, fingerprint, created_at, consumed_by_proposal_id
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(fingerprint) DO NOTHING`
	affected, err := b.exec(ctx, q,
		sig.ID, sig.RepoNamespace, sig.RepoName, sig.PolicyName, sig.RunID, sig.Source, sig.PRNumber,
		sig.Actor, sig.Summary, sig.RuleCandidate, sig.Fingerprint, b.encodeSortableTime(sig.CreatedAt), sig.ConsumedByProposalID,
	)
	if err != nil {
		return false, fmt.Errorf("store: record learning signal %q: %w", sig.Fingerprint, err)
	}
	return affected > 0, nil
}

// ListLearningSignals returns persisted learning signals matching filter, ordered newest first.
func (s *sqlStore) ListLearningSignals(ctx context.Context, filter LearningSignalFilter) (out []LearningSignal, err error) {
	b := s.b
	var (
		clauses []string
		args    []any
	)
	if filter.RepoNamespace != "" {
		clauses = append(clauses, "repo_namespace = ?")
		args = append(args, filter.RepoNamespace)
	}
	if filter.RepoName != "" {
		clauses = append(clauses, "repo_name = ?")
		args = append(args, filter.RepoName)
	}
	if filter.UnconsumedOnly {
		clauses = append(clauses, "consumed_by_proposal_id = ''")
	}

	var q strings.Builder
	q.WriteString(`SELECT id, repo_namespace, repo_name, policy_name, run_id, source, pr_number, actor, summary, rule_candidate, fingerprint, created_at, consumed_by_proposal_id FROM learning_signals`)
	if len(clauses) > 0 {
		q.WriteString(` WHERE `)
		q.WriteString(strings.Join(clauses, ` AND `))
	}
	q.WriteString(` ORDER BY created_at DESC, id DESC LIMIT ?`)

	limit := filter.Limit
	if limit <= 0 {
		limit = defaultLearningListLimit
	}
	args = append(args, limit)

	rows, err := b.query(ctx, q.String(), args...)
	if err != nil {
		return nil, fmt.Errorf("store: list learning signals: %w", err)
	}
	defer func() {
		err = errors.Join(err, rows.Close())
	}()

	out = make([]LearningSignal, 0)
	for rows.Next() {
		var sig LearningSignal
		createdDest, parseCreated := b.newTimeDest()
		if scanErr := rows.Scan(
			&sig.ID, &sig.RepoNamespace, &sig.RepoName, &sig.PolicyName, &sig.RunID,
			&sig.Source, &sig.PRNumber, &sig.Actor, &sig.Summary, &sig.RuleCandidate,
			&sig.Fingerprint, createdDest, &sig.ConsumedByProposalID,
		); scanErr != nil {
			return nil, fmt.Errorf("store: scan learning signal: %w", scanErr)
		}
		createdAt, parseErr := parseCreated()
		if parseErr != nil {
			return nil, fmt.Errorf("store: parse learning signal created_at: %w", parseErr)
		}
		sig.CreatedAt = createdAt.UTC()
		out = append(out, sig)
	}
	if iterErr := rows.Err(); iterErr != nil {
		return nil, fmt.Errorf("store: iterate learning signals: %w", iterErr)
	}
	return out, nil
}

// MarkSignalsConsumed marks the listed unconsumed signal IDs as consumed by proposalID.
func (s *sqlStore) MarkSignalsConsumed(ctx context.Context, signalIDs []string, proposalID string) error {
	b := s.b
	cleanIDs := dedupeNonEmptyStrings(signalIDs)
	if len(cleanIDs) == 0 {
		return nil
	}
	pid := strings.TrimSpace(proposalID)
	if pid == "" {
		return errors.New("store: learning proposal id is required")
	}

	placeholders := make([]string, len(cleanIDs))
	args := make([]any, 0, len(cleanIDs)+2)
	args = append(args, pid)
	for i, id := range cleanIDs {
		placeholders[i] = "?"
		args = append(args, id)
	}
	args = append(args, pid)

	var q strings.Builder
	q.WriteString(`UPDATE learning_signals SET consumed_by_proposal_id = ? WHERE id IN (`)
	q.WriteString(strings.Join(placeholders, `, `))
	q.WriteString(`) AND (consumed_by_proposal_id = '' OR consumed_by_proposal_id = ?)`)

	if _, err := b.exec(ctx, q.String(), args...); err != nil {
		return fmt.Errorf("store: mark learning signals consumed for proposal %q: %w", pid, err)
	}
	return nil
}

// CreateLearningProposal persists a new synthesized learning proposal.
func (s *sqlStore) CreateLearningProposal(ctx context.Context, prop *LearningProposal) error {
	b := s.b
	if prop == nil {
		return errors.New("store: learning proposal is nil")
	}
	if strings.TrimSpace(prop.ID) == "" {
		prop.ID = uuid.NewString()
	}
	if strings.TrimSpace(prop.Status) == "" {
		prop.Status = LearningProposalStatusPending
	}
	now := b.now()
	if prop.CreatedAt.IsZero() {
		prop.CreatedAt = now
	} else {
		prop.CreatedAt = prop.CreatedAt.UTC()
	}
	if prop.UpdatedAt.IsZero() {
		prop.UpdatedAt = prop.CreatedAt
	} else {
		prop.UpdatedAt = prop.UpdatedAt.UTC()
	}
	signalIDsJSON, err := marshalSignalIDs(prop.SignalIDs)
	if err != nil {
		return err
	}

	const q = `
INSERT INTO learning_proposals (
	id, repo_namespace, repo_name, rules_file, rules_markdown, signal_ids_json,
	pr_number, pr_url, status, created_at, updated_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`
	if _, err := b.exec(ctx, q,
		prop.ID, prop.RepoNamespace, prop.RepoName, prop.RulesFile, prop.RulesMarkdown,
		signalIDsJSON, prop.PRNumber, prop.PRURL, prop.Status,
		b.encodeSortableTime(prop.CreatedAt), b.encodeSortableTime(prop.UpdatedAt),
	); err != nil {
		return fmt.Errorf("store: create learning proposal %q: %w", prop.ID, err)
	}
	return nil
}

// ListLearningProposals returns persisted learning proposals matching filter, ordered newest first.
func (s *sqlStore) ListLearningProposals(ctx context.Context, filter LearningProposalFilter) (out []LearningProposal, err error) {
	b := s.b
	var (
		clauses []string
		args    []any
	)
	if filter.RepoNamespace != "" {
		clauses = append(clauses, "repo_namespace = ?")
		args = append(args, filter.RepoNamespace)
	}
	if filter.RepoName != "" {
		clauses = append(clauses, "repo_name = ?")
		args = append(args, filter.RepoName)
	}
	if filter.Status != "" {
		clauses = append(clauses, "status = ?")
		args = append(args, filter.Status)
	}

	var q strings.Builder
	q.WriteString(`SELECT id, repo_namespace, repo_name, rules_file, rules_markdown, signal_ids_json, pr_number, pr_url, status, created_at, updated_at FROM learning_proposals`)
	if len(clauses) > 0 {
		q.WriteString(` WHERE `)
		q.WriteString(strings.Join(clauses, ` AND `))
	}
	q.WriteString(` ORDER BY created_at DESC, id DESC LIMIT ?`)

	limit := filter.Limit
	if limit <= 0 {
		limit = defaultLearningListLimit
	}
	args = append(args, limit)

	rows, err := b.query(ctx, q.String(), args...)
	if err != nil {
		return nil, fmt.Errorf("store: list learning proposals: %w", err)
	}
	defer func() {
		err = errors.Join(err, rows.Close())
	}()

	out = make([]LearningProposal, 0)
	for rows.Next() {
		var (
			prop          LearningProposal
			signalIDsJSON string
		)
		createdDest, parseCreated := b.newTimeDest()
		updatedDest, parseUpdated := b.newTimeDest()
		if scanErr := rows.Scan(
			&prop.ID, &prop.RepoNamespace, &prop.RepoName, &prop.RulesFile, &prop.RulesMarkdown,
			&signalIDsJSON, &prop.PRNumber, &prop.PRURL, &prop.Status, createdDest, updatedDest,
		); scanErr != nil {
			return nil, fmt.Errorf("store: scan learning proposal: %w", scanErr)
		}
		signalIDs, unmarshalErr := unmarshalSignalIDs(signalIDsJSON)
		if unmarshalErr != nil {
			return nil, unmarshalErr
		}
		createdAt, parseErr := parseCreated()
		if parseErr != nil {
			return nil, fmt.Errorf("store: parse learning proposal created_at: %w", parseErr)
		}
		updatedAt, parseErr := parseUpdated()
		if parseErr != nil {
			return nil, fmt.Errorf("store: parse learning proposal updated_at: %w", parseErr)
		}
		prop.SignalIDs = signalIDs
		prop.CreatedAt = createdAt.UTC()
		prop.UpdatedAt = updatedAt.UTC()
		out = append(out, prop)
	}
	if iterErr := rows.Err(); iterErr != nil {
		return nil, fmt.Errorf("store: iterate learning proposals: %w", iterErr)
	}
	return out, nil
}

// LastLearningProposalTime returns the creation timestamp of the most recent proposal.
func (s *sqlStore) LastLearningProposalTime(ctx context.Context, repoNamespace, repoName string) (*time.Time, error) {
	b := s.b
	const q = `
SELECT created_at
FROM learning_proposals
WHERE repo_namespace = ? AND repo_name = ?
ORDER BY created_at DESC, id DESC
LIMIT 1`
	createdDest, parseCreated := b.newTimeDest()
	err := b.queryRow(ctx, q, repoNamespace, repoName).Scan(createdDest)
	if b.isNoRows(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("store: last learning proposal time for %s/%s: %w", repoNamespace, repoName, err)
	}
	t, parseErr := parseCreated()
	if parseErr != nil {
		return nil, fmt.Errorf("store: parse last learning proposal created_at: %w", parseErr)
	}
	u := t.UTC()
	return &u, nil
}

// UpsertFleetCluster inserts or updates a federated spoke cluster heartbeat record.
func (s *sqlStore) UpsertFleetCluster(ctx context.Context, cluster *FleetCluster) error {
	b := s.b
	if cluster == nil {
		return errors.New("store: fleet cluster is nil")
	}
	clusterID := strings.TrimSpace(cluster.ClusterID)
	if clusterID == "" {
		return errors.New("store: fleet cluster_id is required")
	}
	cluster.ClusterID = clusterID
	if strings.TrimSpace(cluster.Status) == "" {
		cluster.Status = FleetClusterStatusOnline
	}
	if !isValidFleetClusterStatus(cluster.Status) {
		return fmt.Errorf("store: invalid fleet cluster status %q", cluster.Status)
	}
	cluster.SummaryJSON = normalizeJSONObject(cluster.SummaryJSON)
	now := b.now()
	if cluster.LastHeartbeatAt.IsZero() {
		cluster.LastHeartbeatAt = now
	} else {
		cluster.LastHeartbeatAt = cluster.LastHeartbeatAt.UTC()
	}
	if cluster.CreatedAt.IsZero() {
		cluster.CreatedAt = now
	} else {
		cluster.CreatedAt = cluster.CreatedAt.UTC()
	}
	if cluster.UpdatedAt.IsZero() {
		cluster.UpdatedAt = now
	} else {
		cluster.UpdatedAt = cluster.UpdatedAt.UTC()
	}

	const q = `
INSERT INTO fleet_clusters (
	cluster_id, display_name, region, version, status, summary_json,
	last_heartbeat_at, created_at, updated_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(cluster_id) DO UPDATE SET
	display_name = CASE WHEN excluded.display_name <> '' THEN excluded.display_name ELSE fleet_clusters.display_name END,
	region = CASE WHEN excluded.region <> '' THEN excluded.region ELSE fleet_clusters.region END,
	version = CASE WHEN excluded.version <> '' THEN excluded.version ELSE fleet_clusters.version END,
	status = excluded.status,
	summary_json = excluded.summary_json,
	last_heartbeat_at = excluded.last_heartbeat_at,
	updated_at = excluded.updated_at`
	if _, err := b.exec(ctx, q,
		cluster.ClusterID, cluster.DisplayName, cluster.Region, cluster.Version,
		cluster.Status, cluster.SummaryJSON,
		b.encodeSortableTime(cluster.LastHeartbeatAt),
		b.encodeSortableTime(cluster.CreatedAt),
		b.encodeSortableTime(cluster.UpdatedAt),
	); err != nil {
		return fmt.Errorf("store: upsert fleet cluster %q: %w", cluster.ClusterID, err)
	}
	return nil
}

// ListFleetClusters returns all registered federated spoke clusters ordered by cluster_id.
func (s *sqlStore) ListFleetClusters(ctx context.Context) (out []FleetCluster, err error) {
	b := s.b
	const q = `
SELECT cluster_id, display_name, region, version, status, summary_json,
       last_heartbeat_at, created_at, updated_at
FROM fleet_clusters
ORDER BY cluster_id ASC`
	rows, err := b.query(ctx, q)
	if err != nil {
		return nil, fmt.Errorf("store: list fleet clusters: %w", err)
	}
	defer func() {
		err = errors.Join(err, rows.Close())
	}()

	out = make([]FleetCluster, 0)
	for rows.Next() {
		var c FleetCluster
		hbDest, parseHB := b.newTimeDest()
		createdDest, parseCreated := b.newTimeDest()
		updatedDest, parseUpdated := b.newTimeDest()
		if scanErr := rows.Scan(
			&c.ClusterID, &c.DisplayName, &c.Region, &c.Version, &c.Status,
			&c.SummaryJSON, hbDest, createdDest, updatedDest,
		); scanErr != nil {
			return nil, fmt.Errorf("store: scan fleet cluster: %w", scanErr)
		}
		hb, parseErr := parseHB()
		if parseErr != nil {
			return nil, fmt.Errorf("store: parse fleet cluster last_heartbeat_at: %w", parseErr)
		}
		created, parseErr := parseCreated()
		if parseErr != nil {
			return nil, fmt.Errorf("store: parse fleet cluster created_at: %w", parseErr)
		}
		updated, parseErr := parseUpdated()
		if parseErr != nil {
			return nil, fmt.Errorf("store: parse fleet cluster updated_at: %w", parseErr)
		}
		c.LastHeartbeatAt = hb.UTC()
		c.CreatedAt = created.UTC()
		c.UpdatedAt = updated.UTC()
		out = append(out, c)
	}
	if iterErr := rows.Err(); iterErr != nil {
		return nil, fmt.Errorf("store: iterate fleet clusters: %w", iterErr)
	}
	return out, nil
}

// UpsertFleetRunSummaries atomically upserts a batch of rolled-up run summaries for clusterID.
func (s *sqlStore) UpsertFleetRunSummaries(ctx context.Context, clusterID string, runs []FleetRunSummary) error {
	b := s.b
	clusterID = strings.TrimSpace(clusterID)
	if clusterID == "" {
		return errors.New("store: fleet cluster_id is required")
	}
	if len(runs) == 0 {
		return nil
	}

	const q = `
INSERT INTO fleet_run_summaries (
	cluster_id, run_id, namespace, policy_name, phase, tier, cost_usd,
	pr_url, approval_state, summary_json, started_at, updated_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(cluster_id, run_id) DO UPDATE SET
	namespace = excluded.namespace,
	policy_name = excluded.policy_name,
	phase = excluded.phase,
	tier = excluded.tier,
	cost_usd = excluded.cost_usd,
	pr_url = excluded.pr_url,
	approval_state = excluded.approval_state,
	summary_json = excluded.summary_json,
	started_at = excluded.started_at,
	updated_at = excluded.updated_at`

	return b.withTx(ctx, func(tx sqlBackend) error {
		now := tx.now()
		for i := range runs {
			r := runs[i]
			runID := strings.TrimSpace(r.RunID)
			if runID == "" {
				return errors.New("store: fleet run summary run_id is required")
			}
			if r.ClusterID != "" && strings.TrimSpace(r.ClusterID) != clusterID {
				return fmt.Errorf("store: fleet run summary %q cluster_id %q does not match %q", runID, r.ClusterID, clusterID)
			}
			startedAt := r.StartedAt
			if startedAt.IsZero() {
				startedAt = now
			} else {
				startedAt = startedAt.UTC()
			}
			updatedAt := r.UpdatedAt
			if updatedAt.IsZero() {
				updatedAt = now
			} else {
				updatedAt = updatedAt.UTC()
			}
			if _, execErr := tx.exec(ctx, q,
				clusterID, runID, r.Namespace, r.PolicyName, r.Phase, r.Tier, r.CostUSD,
				r.PRURL, r.ApprovalState, normalizeJSONObject(r.SummaryJSON),
				tx.encodeSortableTime(startedAt), tx.encodeSortableTime(updatedAt),
			); execErr != nil {
				return fmt.Errorf("store: upsert fleet run summary %s/%s: %w", clusterID, runID, execErr)
			}
		}
		return nil
	})
}

// ListFleetRuns returns rolled-up run summaries matching filter, ordered newest first.
func (s *sqlStore) ListFleetRuns(ctx context.Context, filter FleetRunFilter) (out []FleetRunSummary, err error) {
	b := s.b
	var (
		clauses []string
		args    []any
	)
	if cid := strings.TrimSpace(filter.ClusterID); cid != "" {
		clauses = append(clauses, "cluster_id = ?")
		args = append(args, cid)
	}
	if phase := strings.TrimSpace(filter.Phase); phase != "" {
		clauses = append(clauses, "phase = ?")
		args = append(args, phase)
	}
	if approvalState := strings.TrimSpace(filter.ApprovalState); approvalState != "" {
		clauses = append(clauses, "approval_state = ?")
		args = append(args, approvalState)
	}

	var q strings.Builder
	q.WriteString(`SELECT cluster_id, run_id, namespace, policy_name, phase, tier, cost_usd, pr_url, approval_state, summary_json, started_at, updated_at FROM fleet_run_summaries`)
	if len(clauses) > 0 {
		q.WriteString(` WHERE `)
		q.WriteString(strings.Join(clauses, ` AND `))
	}
	q.WriteString(` ORDER BY started_at DESC, updated_at DESC, run_id DESC LIMIT ?`)

	limit := filter.Limit
	if limit <= 0 {
		limit = defaultFleetRunLimit
	}
	args = append(args, limit)

	rows, err := b.query(ctx, q.String(), args...)
	if err != nil {
		return nil, fmt.Errorf("store: list fleet runs: %w", err)
	}
	defer func() {
		err = errors.Join(err, rows.Close())
	}()

	out = make([]FleetRunSummary, 0)
	for rows.Next() {
		var r FleetRunSummary
		startedDest, parseStarted := b.newTimeDest()
		updatedDest, parseUpdated := b.newTimeDest()
		if scanErr := rows.Scan(
			&r.ClusterID, &r.RunID, &r.Namespace, &r.PolicyName, &r.Phase, &r.Tier,
			&r.CostUSD, &r.PRURL, &r.ApprovalState, &r.SummaryJSON, startedDest, updatedDest,
		); scanErr != nil {
			return nil, fmt.Errorf("store: scan fleet run summary: %w", scanErr)
		}
		startedAt, parseErr := parseStarted()
		if parseErr != nil {
			return nil, fmt.Errorf("store: parse fleet run started_at: %w", parseErr)
		}
		updatedAt, parseErr := parseUpdated()
		if parseErr != nil {
			return nil, fmt.Errorf("store: parse fleet run updated_at: %w", parseErr)
		}
		r.StartedAt = startedAt.UTC()
		r.UpdatedAt = updatedAt.UTC()
		out = append(out, r)
	}
	if iterErr := rows.Err(); iterErr != nil {
		return nil, fmt.Errorf("store: iterate fleet runs: %w", iterErr)
	}
	return out, nil
}

// EnqueueFleetCommand persists a new hub-to-spoke command for outbound pickup.
func (s *sqlStore) EnqueueFleetCommand(ctx context.Context, cmd *FleetCommand) error {
	b := s.b
	if cmd == nil {
		return errors.New("store: fleet command is nil")
	}
	clusterID := strings.TrimSpace(cmd.ClusterID)
	if clusterID == "" {
		return errors.New("store: fleet command cluster_id is required")
	}
	cmd.ClusterID = clusterID
	if !isValidFleetCommandAction(cmd.Action) {
		return fmt.Errorf("store: invalid fleet command action %q", cmd.Action)
	}
	if strings.TrimSpace(cmd.ID) == "" {
		cmd.ID = uuid.NewString()
	}
	if strings.TrimSpace(cmd.Status) == "" {
		cmd.Status = FleetCommandStatusPending
	}
	if !isValidFleetCommandStatus(cmd.Status) {
		return fmt.Errorf("store: invalid fleet command status %q", cmd.Status)
	}
	cmd.GroupsJSON = normalizeJSONArray(cmd.GroupsJSON)
	if cmd.CreatedAt.IsZero() {
		cmd.CreatedAt = b.now()
	} else {
		cmd.CreatedAt = cmd.CreatedAt.UTC()
	}
	if cmd.AckedAt != nil {
		t := cmd.AckedAt.UTC()
		cmd.AckedAt = &t
	}

	const q = `
INSERT INTO fleet_commands (
	id, cluster_id, run_id, action, actor, groups_json, comment, reason,
	status, result_message, created_at, acked_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`
	if _, err := b.exec(ctx, q,
		cmd.ID, cmd.ClusterID, cmd.RunID, cmd.Action, cmd.Actor, cmd.GroupsJSON,
		cmd.Comment, cmd.Reason, cmd.Status, cmd.ResultMessage,
		b.encodeSortableTime(cmd.CreatedAt), b.encodeNullSortableTime(cmd.AckedAt),
	); err != nil {
		return fmt.Errorf("store: enqueue fleet command %q: %w", cmd.ID, err)
	}
	return nil
}

// ListPendingFleetCommands returns pending commands for clusterID in FIFO order.
func (s *sqlStore) ListPendingFleetCommands(ctx context.Context, clusterID string, limit int) (out []FleetCommand, err error) {
	b := s.b
	clusterID = strings.TrimSpace(clusterID)
	if clusterID == "" {
		return nil, errors.New("store: fleet cluster_id is required")
	}
	if limit <= 0 {
		limit = defaultFleetCommandLimit
	}

	const q = `
SELECT id, cluster_id, run_id, action, actor, groups_json, comment, reason,
       status, result_message, created_at, acked_at
FROM fleet_commands
WHERE cluster_id = ? AND status = ?
ORDER BY created_at ASC, id ASC
LIMIT ?`
	rows, err := b.query(ctx, q, clusterID, FleetCommandStatusPending, limit)
	if err != nil {
		return nil, fmt.Errorf("store: list pending fleet commands for %q: %w", clusterID, err)
	}
	defer func() {
		err = errors.Join(err, rows.Close())
	}()

	out = make([]FleetCommand, 0)
	for rows.Next() {
		var c FleetCommand
		createdDest, parseCreated := b.newTimeDest()
		ackedDest, parseAcked := b.newNullTimeDest()
		if scanErr := rows.Scan(
			&c.ID, &c.ClusterID, &c.RunID, &c.Action, &c.Actor, &c.GroupsJSON,
			&c.Comment, &c.Reason, &c.Status, &c.ResultMessage, createdDest, ackedDest,
		); scanErr != nil {
			return nil, fmt.Errorf("store: scan fleet command: %w", scanErr)
		}
		createdAt, parseErr := parseCreated()
		if parseErr != nil {
			return nil, fmt.Errorf("store: parse fleet command created_at: %w", parseErr)
		}
		c.CreatedAt = createdAt.UTC()
		ackedAt, parseErr := parseAcked()
		if parseErr != nil {
			return nil, fmt.Errorf("store: parse fleet command acked_at: %w", parseErr)
		}
		c.AckedAt = ackedAt
		out = append(out, c)
	}
	if iterErr := rows.Err(); iterErr != nil {
		return nil, fmt.Errorf("store: iterate fleet commands: %w", iterErr)
	}
	return out, nil
}

// AckFleetCommand atomically marks a pending fleet command owned by clusterID as acked or failed.
func (s *sqlStore) AckFleetCommand(ctx context.Context, commandID, clusterID, status, resultMsg string) error {
	b := s.b
	commandID = strings.TrimSpace(commandID)
	clusterID = strings.TrimSpace(clusterID)
	status = strings.TrimSpace(status)
	if commandID == "" {
		return errors.New("store: fleet command id is required")
	}
	if clusterID == "" {
		return errors.New("store: fleet cluster_id is required")
	}
	if !isValidFleetAckStatus(status) {
		return fmt.Errorf("store: invalid fleet command ack status %q", status)
	}

	const updateQ = `
UPDATE fleet_commands
SET status = ?, result_message = ?, acked_at = ?
WHERE id = ? AND cluster_id = ? AND status = ?`
	affected, err := b.exec(ctx, updateQ, status, resultMsg, b.encodeSortableTime(b.now()), commandID, clusterID, FleetCommandStatusPending)
	if err != nil {
		return fmt.Errorf("store: ack fleet command %q: %w", commandID, err)
	}
	if affected > 0 {
		return nil
	}

	var exists int
	checkErr := b.queryRow(ctx, `SELECT 1 FROM fleet_commands WHERE id = ? AND cluster_id = ?`, commandID, clusterID).Scan(&exists)
	if b.isNoRows(checkErr) {
		return ErrNotFound
	}
	if checkErr != nil {
		return fmt.Errorf("store: check fleet command %q: %w", commandID, checkErr)
	}
	return ErrConflict
}
