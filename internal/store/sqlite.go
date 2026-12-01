package store

import (
	"context"
	"database/sql"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/klauspost/compress/zstd"
	_ "modernc.org/sqlite"
)

//go:embed migrations/*.sql
var migrationsFS embed.FS

// SQLiteOptions configures the pure-Go SQLite store driver.
type SQLiteOptions struct {
	// Path is the database file path or ":memory:" for an ephemeral in-memory store.
	Path string
	// BusyTimeout controls PRAGMA busy_timeout. Defaults to 5s when zero.
	BusyTimeout time.Duration
}

// SQLiteStore implements Store on pure-Go modernc.org/sqlite with WAL mode,
// foreign key enforcement, embedded migrations, zstd artifact compression and
// an in-process SSE event hub.
type SQLiteStore struct {
	db      *sql.DB
	encoder *zstd.Encoder
	decoder *zstd.Decoder
	hub     *MemoryEventBus
}

var _ Store = (*SQLiteStore)(nil)

// OpenSQLite opens or creates a SQLite database, enforces WAL, foreign keys and
// busy_timeout pragmas, and runs all embedded SQL migrations.
func OpenSQLite(ctx context.Context, opts SQLiteOptions) (*SQLiteStore, error) {
	if opts.Path == "" {
		return nil, errors.New("store: sqlite path is required")
	}
	busyTimeout := opts.BusyTimeout
	if busyTimeout <= 0 {
		busyTimeout = 5 * time.Second
	}

	dsn := buildSQLiteDSN(opts.Path, busyTimeout)
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("store: open sqlite: %w", err)
	}

	// Serialize writers cleanly inside one connection pool slot so concurrent
	// goroutines never contend on SQLite's single-writer lock while WAL still
	// permits external readers and kopiur backups without blocking.
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)

	if err := db.PingContext(ctx); err != nil {
		return nil, errors.Join(fmt.Errorf("store: ping sqlite: %w", err), db.Close())
	}

	if err := applyPragmas(ctx, db, opts.Path, busyTimeout); err != nil {
		return nil, errors.Join(err, db.Close())
	}

	if err := runMigrations(ctx, db); err != nil {
		return nil, errors.Join(err, db.Close())
	}

	enc, err := zstd.NewWriter(nil)
	if err != nil {
		return nil, errors.Join(fmt.Errorf("store: create zstd encoder: %w", err), db.Close())
	}
	dec, err := zstd.NewReader(nil)
	if err != nil {
		return nil, errors.Join(fmt.Errorf("store: create zstd decoder: %w", err), enc.Close(), db.Close())
	}

	return &SQLiteStore{
		db:      db,
		encoder: enc,
		decoder: dec,
		hub:     NewMemoryEventBus(),
	}, nil
}

func buildSQLiteDSN(path string, busyTimeout time.Duration) string {
	timeoutMs := busyTimeout.Milliseconds()
	params := url.Values{}
	params.Add("_pragma", "foreign_keys(ON)")
	params.Add("_pragma", fmt.Sprintf("busy_timeout(%d)", timeoutMs))
	params.Add("_pragma", "synchronous(NORMAL)")
	if path != ":memory:" && !strings.Contains(path, "mode=memory") {
		params.Add("_pragma", "journal_mode(WAL)")
	}
	sep := "?"
	if strings.Contains(path, "?") {
		sep = "&"
	}
	return path + sep + params.Encode()
}

func applyPragmas(ctx context.Context, db *sql.DB, path string, busyTimeout time.Duration) error {
	pragmas := []string{
		"PRAGMA foreign_keys = ON",
		fmt.Sprintf("PRAGMA busy_timeout = %d", busyTimeout.Milliseconds()),
		"PRAGMA synchronous = NORMAL",
	}
	if path != ":memory:" && !strings.Contains(path, "mode=memory") {
		pragmas = append([]string{"PRAGMA journal_mode = WAL"}, pragmas...)
	}
	for _, stmt := range pragmas {
		if _, err := db.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("store: exec %q: %w", stmt, err)
		}
	}
	return nil
}

func runMigrations(ctx context.Context, db *sql.DB) error {
	const createTable = `
CREATE TABLE IF NOT EXISTS schema_migrations (
	version    INTEGER PRIMARY KEY,
	name       TEXT NOT NULL,
	applied_at TEXT NOT NULL
)`
	if _, err := db.ExecContext(ctx, createTable); err != nil {
		return fmt.Errorf("store: ensure schema_migrations: %w", err)
	}

	entries, err := fs.ReadDir(migrationsFS, "migrations")
	if err != nil {
		return fmt.Errorf("store: read embedded migrations: %w", err)
	}
	sort.Slice(entries, func(i, j int) bool {
		return entries[i].Name() < entries[j].Name()
	})

	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".sql") {
			continue
		}
		version, err := parseMigrationVersion(entry.Name())
		if err != nil {
			return err
		}

		var exists int
		err = db.QueryRowContext(ctx, `SELECT 1 FROM schema_migrations WHERE version = ?`, version).Scan(&exists)
		if err == nil {
			continue
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("store: check migration %d: %w", version, err)
		}

		sqlBytes, err := migrationsFS.ReadFile("migrations/" + entry.Name())
		if err != nil {
			return fmt.Errorf("store: read migration %s: %w", entry.Name(), err)
		}

		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			return fmt.Errorf("store: begin migration %d: %w", version, err)
		}
		if _, err := tx.ExecContext(ctx, string(sqlBytes)); err != nil {
			return errors.Join(fmt.Errorf("store: apply migration %s: %w", entry.Name(), err), tx.Rollback())
		}
		if _, err := tx.ExecContext(
			ctx,
			`INSERT INTO schema_migrations (version, name, applied_at) VALUES (?, ?, ?)`,
			version,
			entry.Name(),
			formatTime(time.Now().UTC()),
		); err != nil {
			return errors.Join(fmt.Errorf("store: record migration %s: %w", entry.Name(), err), tx.Rollback())
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("store: commit migration %s: %w", entry.Name(), err)
		}
	}
	return nil
}

func parseMigrationVersion(filename string) (int, error) {
	prefix, _, ok := strings.Cut(filename, "_")
	if !ok {
		return 0, fmt.Errorf("store: invalid migration filename %q", filename)
	}
	v, err := strconv.Atoi(prefix)
	if err != nil {
		return 0, fmt.Errorf("store: parse migration version %q: %w", filename, err)
	}
	return v, nil
}

// Ping verifies database connectivity.
func (s *SQLiteStore) Ping(ctx context.Context) error {
	return s.db.PingContext(ctx)
}

// Close releases the event hub, zstd codecs and underlying SQLite database.
func (s *SQLiteStore) Close() error {
	s.hub.Close()
	if s.decoder != nil {
		s.decoder.Close()
	}
	var encErr error
	if s.encoder != nil {
		encErr = s.encoder.Close()
	}
	dbErr := s.db.Close()
	return errors.Join(encErr, dbErr)
}

// CreateRun inserts a new run record. Missing ID, StartedAt and UpdatedAt fields
// are populated automatically.
func (s *SQLiteStore) CreateRun(ctx context.Context, run *Run) error {
	if run == nil {
		return errors.New("store: run is nil")
	}
	now := time.Now().UTC()
	if run.ID == "" {
		run.ID = uuid.NewString()
	}
	if run.StartedAt.IsZero() {
		run.StartedAt = now
	}
	if run.UpdatedAt.IsZero() {
		run.UpdatedAt = now
	}

	const q = `
INSERT INTO runs (
	id, namespace, name, policy_name, repo_name, dedupe_key, target_path, root_cause,
	trigger_source, phase, tier, dry_run, input_json, output_json,
	model_primary, model_verifier, steps,
	input_tokens, cached_tokens, output_tokens, reasoning_tokens, cost_usd,
	pr_url, pr_number, pr_branch, pr_commit_sha, pr_verified, pr_state,
	lesson, suggested_rule, error, started_at, finished_at, updated_at
) VALUES (
	?, ?, ?, ?, ?, ?, ?, ?,
	?, ?, ?, ?, ?, ?,
	?, ?, ?,
	?, ?, ?, ?, ?,
	?, ?, ?, ?, ?, ?,
	?, ?, ?, ?, ?, ?
)`
	_, err := s.db.ExecContext(ctx, q,
		run.ID, run.Namespace, run.Name, run.PolicyName, run.RepoName, run.DedupeKey, run.TargetPath, run.RootCause,
		run.TriggerSource, run.Phase, run.Tier, boolToInt(run.DryRun), run.InputJSON, run.OutputJSON,
		run.ModelPrimary, run.ModelVerifier, run.Steps,
		run.InputTokens, run.CachedTokens, run.OutputTokens, run.ReasoningTokens, run.CostUSD,
		run.PRURL, run.PRNumber, run.PRBranch, run.PRCommitSHA, boolToInt(run.PRVerified), run.PRState,
		run.Lesson, run.SuggestedRule, run.Error, formatTime(run.StartedAt), formatNullTime(run.FinishedAt), formatTime(run.UpdatedAt),
	)
	if err != nil {
		return fmt.Errorf("store: create run %q: %w", run.ID, err)
	}
	return nil
}

// UpdateRun updates mutable fields on an existing run record.
func (s *SQLiteStore) UpdateRun(ctx context.Context, run *Run) error {
	if run == nil || run.ID == "" {
		return errors.New("store: run id is required")
	}
	run.UpdatedAt = time.Now().UTC()

	const q = `
UPDATE runs SET
	dedupe_key = ?,
	target_path = ?,
	root_cause = ?,
	phase = ?,
	tier = ?,
	dry_run = ?,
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
	updated_at = ?
WHERE id = ?`
	res, err := s.db.ExecContext(ctx, q,
		run.DedupeKey,
		run.TargetPath,
		run.RootCause,
		run.Phase,
		run.Tier,
		boolToInt(run.DryRun),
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
		boolToInt(run.PRVerified),
		run.PRState,
		run.Lesson,
		run.SuggestedRule,
		run.Error,
		formatNullTime(run.FinishedAt),
		formatTime(run.UpdatedAt),
		run.ID,
	)
	if err != nil {
		return fmt.Errorf("store: update run %q: %w", run.ID, err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("store: rows affected for run %q: %w", run.ID, err)
	}
	if affected == 0 {
		return ErrNotFound
	}
	return nil
}

const runSelectColumns = `
	id, namespace, name, policy_name, repo_name, dedupe_key, target_path, root_cause,
	trigger_source, phase, tier, dry_run, input_json, output_json,
	model_primary, model_verifier, steps,
	input_tokens, cached_tokens, output_tokens, reasoning_tokens, cost_usd,
	pr_url, pr_number, pr_branch, pr_commit_sha, pr_verified, pr_state,
	lesson, suggested_rule, error, started_at, finished_at, updated_at`

// GetRun retrieves a single run by ID.
func (s *SQLiteStore) GetRun(ctx context.Context, id string) (*Run, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+runSelectColumns+` FROM runs WHERE id = ?`, id)
	run, err := scanRun(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("store: get run %q: %w", id, err)
	}
	return run, nil
}

// GetRunByNamespacedName retrieves a single run by Kubernetes namespace and name.
func (s *SQLiteStore) GetRunByNamespacedName(ctx context.Context, namespace, name string) (*Run, error) {
	row := s.db.QueryRowContext(
		ctx,
		`SELECT `+runSelectColumns+` FROM runs WHERE namespace = ? AND name = ?`,
		namespace,
		name,
	)
	run, err := scanRun(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("store: get run %s/%s: %w", namespace, name, err)
	}
	return run, nil
}

// ListRuns returns runs ordered by newest started_at first, matching filter.
func (s *SQLiteStore) ListRuns(ctx context.Context, filter RunFilter) (out []Run, err error) {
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
		args = append(args, formatTime(filter.Since.UTC()))
	}

	var b strings.Builder
	b.WriteString("SELECT ")
	b.WriteString(runSelectColumns)
	b.WriteString(" FROM runs")
	if len(clauses) > 0 {
		b.WriteString(" WHERE ")
		b.WriteString(strings.Join(clauses, " AND "))
	}
	b.WriteString(" ORDER BY started_at DESC, id DESC")

	limit := filter.Limit
	if limit <= 0 {
		limit = 50
	}
	b.WriteString(" LIMIT ?")
	args = append(args, limit)
	if filter.Offset > 0 {
		b.WriteString(" OFFSET ?")
		args = append(args, filter.Offset)
	}

	rows, err := s.db.QueryContext(ctx, b.String(), args...)
	if err != nil {
		return nil, fmt.Errorf("store: list runs: %w", err)
	}
	defer func() {
		err = errors.Join(err, rows.Close())
	}()

	for rows.Next() {
		run, scanErr := scanRun(rows)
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

// ListRecentByDedupeKey returns the last N completed runs for a given policy and
// dedupe key, ordered newest first, for deterministic layer 3 context injection.
func (s *SQLiteStore) ListRecentByDedupeKey(ctx context.Context, policyName, dedupeKey string, limit int) (out []RunHistoryRecord, err error) {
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

	rows, err := s.db.QueryContext(ctx, q, policyName, dedupeKey, limit)
	if err != nil {
		return nil, fmt.Errorf("store: list recent runs for %s/%s: %w", policyName, dedupeKey, err)
	}
	defer func() {
		err = errors.Join(err, rows.Close())
	}()

	for rows.Next() {
		var (
			rec        RunHistoryRecord
			finishedAt string
		)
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
			&finishedAt,
		); scanErr != nil {
			return nil, fmt.Errorf("store: scan run history: %w", scanErr)
		}
		t, parseErr := parseTime(finishedAt)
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

// AppendStep appends one chronological step to run_steps.
func (s *SQLiteStore) AppendStep(ctx context.Context, step *RunStep) error {
	if step == nil || step.RunID == "" {
		return errors.New("store: step run_id is required")
	}
	if step.ID == "" {
		step.ID = uuid.NewString()
	}
	if step.CreatedAt.IsZero() {
		step.CreatedAt = time.Now().UTC()
	}
	if step.Seq <= 0 {
		var nextSeq int
		if err := s.db.QueryRowContext(ctx, `SELECT COALESCE(MAX(seq), 0) + 1 FROM run_steps WHERE run_id = ?`, step.RunID).Scan(&nextSeq); err != nil {
			return fmt.Errorf("store: allocate next step seq for run %q: %w", step.RunID, err)
		}
		step.Seq = nextSeq
	}

	const q = `
INSERT INTO run_steps (
	id, run_id, seq, kind, model, name, payload_json, truncated, raw_blob_id,
	duration_ms, input_tokens, cached_tokens, output_tokens, cost_usd, created_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`
	_, err := s.db.ExecContext(ctx, q,
		step.ID, step.RunID, step.Seq, string(step.Kind), step.Model, step.Name,
		step.PayloadJSON, boolToInt(step.Truncated), step.RawBlobID,
		step.DurationMs, step.InputTokens, step.CachedTokens, step.OutputTokens,
		step.CostUSD, formatTime(step.CreatedAt),
	)
	if err != nil {
		return fmt.Errorf("store: append step for run %q: %w", step.RunID, err)
	}
	return nil
}

// ListSteps returns all steps for a run in sequence order.
func (s *SQLiteStore) ListSteps(ctx context.Context, runID string) (out []RunStep, err error) {
	const q = `
SELECT
	id, run_id, seq, kind, model, name, payload_json, truncated, raw_blob_id,
	duration_ms, input_tokens, cached_tokens, output_tokens, cost_usd, created_at
FROM run_steps
WHERE run_id = ?
ORDER BY seq ASC, id ASC`
	rows, err := s.db.QueryContext(ctx, q, runID)
	if err != nil {
		return nil, fmt.Errorf("store: list steps for run %q: %w", runID, err)
	}
	defer func() {
		err = errors.Join(err, rows.Close())
	}()

	for rows.Next() {
		var (
			st        RunStep
			kind      string
			truncated int
			createdAt string
		)
		if scanErr := rows.Scan(
			&st.ID, &st.RunID, &st.Seq, &kind, &st.Model, &st.Name, &st.PayloadJSON,
			&truncated, &st.RawBlobID, &st.DurationMs, &st.InputTokens, &st.CachedTokens,
			&st.OutputTokens, &st.CostUSD, &createdAt,
		); scanErr != nil {
			return nil, fmt.Errorf("store: scan step: %w", scanErr)
		}
		t, parseErr := parseTime(createdAt)
		if parseErr != nil {
			return nil, fmt.Errorf("store: parse step created_at: %w", parseErr)
		}
		st.Kind = StepKind(kind)
		st.Truncated = truncated != 0
		st.CreatedAt = t
		out = append(out, st)
	}
	if iterErr := rows.Err(); iterErr != nil {
		return nil, fmt.Errorf("store: iterate steps: %w", iterErr)
	}
	return out, nil
}

// PutArtifact compresses artifact.Body using zstd and stores it in artifacts.
func (s *SQLiteStore) PutArtifact(ctx context.Context, artifact *Artifact) error {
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
		artifact.CreatedAt = time.Now().UTC()
	}
	artifact.SizeBytes = int64(len(artifact.Body))
	compressed := s.encoder.EncodeAll(artifact.Body, nil)

	const q = `
INSERT INTO artifacts (id, run_id, kind, content_type, size_bytes, body, created_at)
VALUES (?, ?, ?, ?, ?, ?, ?)`
	_, err := s.db.ExecContext(ctx, q,
		artifact.ID, artifact.RunID, string(artifact.Kind), artifact.ContentType,
		artifact.SizeBytes, compressed, formatTime(artifact.CreatedAt),
	)
	if err != nil {
		return fmt.Errorf("store: put artifact %q: %w", artifact.ID, err)
	}
	return nil
}

// GetArtifact loads and zstd-decompresses an artifact by ID.
func (s *SQLiteStore) GetArtifact(ctx context.Context, id string) (*Artifact, error) {
	const q = `
SELECT id, run_id, kind, content_type, size_bytes, body, created_at
FROM artifacts
WHERE id = ?`
	var (
		art        Artifact
		kind       string
		compressed []byte
		createdAt  string
	)
	err := s.db.QueryRowContext(ctx, q, id).Scan(
		&art.ID, &art.RunID, &kind, &art.ContentType, &art.SizeBytes, &compressed, &createdAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("store: get artifact %q: %w", id, err)
	}
	decoded, err := s.decoder.DecodeAll(compressed, nil)
	if err != nil {
		return nil, fmt.Errorf("store: decompress artifact %q: %w", id, err)
	}
	t, err := parseTime(createdAt)
	if err != nil {
		return nil, fmt.Errorf("store: parse artifact created_at: %w", err)
	}
	art.Kind = ArtifactKind(kind)
	art.Body = decoded
	art.CreatedAt = t
	return &art, nil
}

// ListArtifacts returns metadata for all artifacts attached to a run without
// decompressing their payloads.
func (s *SQLiteStore) ListArtifacts(ctx context.Context, runID string) (out []ArtifactMeta, err error) {
	const q = `
SELECT id, run_id, kind, content_type, size_bytes, created_at
FROM artifacts
WHERE run_id = ?
ORDER BY created_at ASC, id ASC`
	rows, err := s.db.QueryContext(ctx, q, runID)
	if err != nil {
		return nil, fmt.Errorf("store: list artifacts for run %q: %w", runID, err)
	}
	defer func() {
		err = errors.Join(err, rows.Close())
	}()

	for rows.Next() {
		var (
			meta      ArtifactMeta
			kind      string
			createdAt string
		)
		if scanErr := rows.Scan(
			&meta.ID, &meta.RunID, &kind, &meta.ContentType, &meta.SizeBytes, &createdAt,
		); scanErr != nil {
			return nil, fmt.Errorf("store: scan artifact meta: %w", scanErr)
		}
		t, parseErr := parseTime(createdAt)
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

const checkpointSelectColumns = `
	run_id, policy_namespace, policy_name, repo_name, checkpoint_blob,
	decision, decided_by, decided_at, comment, approvals_json, required_approvals,
	expires_at, created_at, updated_at`

// SaveCheckpoint compresses cp.CheckpointBlob using zstd and stores a checkpoint row.
func (s *SQLiteStore) SaveCheckpoint(ctx context.Context, cp *Checkpoint) error {
	if cp == nil || cp.RunID == "" {
		return errors.New("store: checkpoint run_id is required")
	}
	if cp.PolicyName == "" {
		return errors.New("store: checkpoint policy_name is required")
	}
	now := time.Now().UTC()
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
	compressed := s.encoder.EncodeAll(cp.CheckpointBlob, nil)

	const q = `
INSERT INTO run_checkpoints (
	run_id, policy_namespace, policy_name, repo_name, checkpoint_blob,
	decision, decided_by, decided_at, comment, approvals_json, required_approvals,
	expires_at, created_at, updated_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`
	_, err = s.db.ExecContext(ctx, q,
		cp.RunID, cp.PolicyNamespace, cp.PolicyName, cp.RepoName, compressed,
		string(cp.Decision), cp.DecidedBy, formatNullSortableTime(cp.DecidedAt),
		cp.Comment, approvalsJSON, cp.RequiredApprovals,
		formatSortableTime(cp.ExpiresAt), formatSortableTime(cp.CreatedAt), formatSortableTime(cp.UpdatedAt),
	)
	if err != nil {
		return fmt.Errorf("store: save checkpoint %q: %w", cp.RunID, err)
	}
	return nil
}

// GetCheckpoint loads and zstd-decompresses a checkpoint by run ID.
func (s *SQLiteStore) GetCheckpoint(ctx context.Context, runID string) (*Checkpoint, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+checkpointSelectColumns+` FROM run_checkpoints WHERE run_id = ?`, runID)
	cp, err := s.scanCheckpoint(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("store: get checkpoint %q: %w", runID, err)
	}
	return cp, nil
}

// DecideCheckpoint atomically transitions a checkpoint from pending to approved,
// rejected or expired. Returns ErrNotFound if missing and ErrConflict if already decided.
func (s *SQLiteStore) DecideCheckpoint(
	ctx context.Context,
	runID string,
	decision ApprovalDecision,
	actor, comment string,
	decidedAt time.Time,
) (out *Checkpoint, err error) {
	if runID == "" {
		return nil, errors.New("store: checkpoint run_id is required")
	}
	switch decision {
	case ApprovalDecisionApproved, ApprovalDecisionRejected, ApprovalDecisionExpired:
	default:
		return nil, fmt.Errorf("store: invalid checkpoint decision %q", decision)
	}
	if decidedAt.IsZero() {
		decidedAt = time.Now().UTC()
	} else {
		decidedAt = decidedAt.UTC()
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("store: begin decide checkpoint %q: %w", runID, err)
	}
	defer func() {
		if rbErr := tx.Rollback(); rbErr != nil && !errors.Is(rbErr, sql.ErrTxDone) {
			err = errors.Join(err, rbErr)
		}
	}()

	const updateQ = `
UPDATE run_checkpoints
SET decision = ?, decided_by = ?, decided_at = ?, comment = ?, updated_at = ?
WHERE run_id = ? AND decision = ?`
	res, err := tx.ExecContext(ctx, updateQ,
		string(decision), actor, formatSortableTime(decidedAt), comment, formatSortableTime(decidedAt),
		runID, string(ApprovalDecisionPending),
	)
	if err != nil {
		return nil, fmt.Errorf("store: decide checkpoint %q: %w", runID, err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return nil, fmt.Errorf("store: decide checkpoint rows affected %q: %w", runID, err)
	}
	if affected == 0 {
		var exists int
		checkErr := tx.QueryRowContext(ctx, `SELECT 1 FROM run_checkpoints WHERE run_id = ?`, runID).Scan(&exists)
		if errors.Is(checkErr, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		if checkErr != nil {
			return nil, fmt.Errorf("store: check checkpoint existence %q: %w", runID, checkErr)
		}
		return nil, ErrConflict
	}

	cp, err := s.scanCheckpoint(tx.QueryRowContext(ctx, `SELECT `+checkpointSelectColumns+` FROM run_checkpoints WHERE run_id = ?`, runID))
	if err != nil {
		return nil, fmt.Errorf("store: reload decided checkpoint %q: %w", runID, err)
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("store: commit decide checkpoint %q: %w", runID, err)
	}
	return cp, nil
}

// RecordApprovalVote atomically records an approval vote on a pending checkpoint.
// Duplicate votes from the same actor are rejected with ErrAlreadyVoted. Once the
// vote count reaches required, Decision transitions atomically to approved.
func (s *SQLiteStore) RecordApprovalVote(
	ctx context.Context,
	runID string,
	vote ApprovalVote,
	required int,
) (checkpoint *RunCheckpoint, completed bool, err error) {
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
		vote.DecidedAt = time.Now().UTC()
	} else {
		vote.DecidedAt = vote.DecidedAt.UTC()
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, false, fmt.Errorf("store: begin record approval vote %q: %w", runID, err)
	}
	defer func() {
		if rbErr := tx.Rollback(); rbErr != nil && !errors.Is(rbErr, sql.ErrTxDone) {
			err = errors.Join(err, rbErr)
		}
	}()

	cp, err := s.scanCheckpoint(tx.QueryRowContext(ctx, `SELECT `+checkpointSelectColumns+` FROM run_checkpoints WHERE run_id = ?`, runID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, ErrNotFound
	}
	if err != nil {
		return nil, false, fmt.Errorf("store: load checkpoint %q for approval vote: %w", runID, err)
	}
	if cp.Decision != ApprovalDecisionPending {
		return nil, false, ErrConflict
	}
	for _, existing := range cp.Approvals {
		if strings.EqualFold(strings.TrimSpace(existing.Actor), vote.Actor) {
			return nil, false, ErrAlreadyVoted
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

	approvalsJSON, err := marshalApprovalVotes(approvals)
	if err != nil {
		return nil, false, err
	}
	completed = len(approvals) >= effectiveRequired
	nowStr := formatSortableTime(vote.DecidedAt)

	var res sql.Result
	if completed {
		const completeQ = `
UPDATE run_checkpoints
SET decision = ?, decided_by = ?, decided_at = ?, comment = ?,
    approvals_json = ?, required_approvals = ?, updated_at = ?
WHERE run_id = ? AND decision = ?`
		res, err = tx.ExecContext(ctx, completeQ,
			string(ApprovalDecisionApproved), vote.Actor, nowStr, vote.Comment,
			approvalsJSON, effectiveRequired, nowStr,
			runID, string(ApprovalDecisionPending),
		)
	} else {
		const voteQ = `
UPDATE run_checkpoints
SET approvals_json = ?, required_approvals = ?, updated_at = ?
WHERE run_id = ? AND decision = ?`
		res, err = tx.ExecContext(ctx, voteQ,
			approvalsJSON, effectiveRequired, nowStr,
			runID, string(ApprovalDecisionPending),
		)
	}
	if err != nil {
		return nil, false, fmt.Errorf("store: update approval vote %q: %w", runID, err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return nil, false, fmt.Errorf("store: approval vote rows affected %q: %w", runID, err)
	}
	if affected == 0 {
		return nil, false, ErrConflict
	}

	updated, err := s.scanCheckpoint(tx.QueryRowContext(ctx, `SELECT `+checkpointSelectColumns+` FROM run_checkpoints WHERE run_id = ?`, runID))
	if err != nil {
		return nil, false, fmt.Errorf("store: reload voted checkpoint %q: %w", runID, err)
	}
	if err := tx.Commit(); err != nil {
		return nil, false, fmt.Errorf("store: commit approval vote %q: %w", runID, err)
	}
	return updated, completed, nil
}

// ListPendingApprovals returns all pending checkpoints, optionally filtered by policyName,
// ordered by soonest expires_at first.
func (s *SQLiteStore) ListPendingApprovals(ctx context.Context, policyName string) (out []Checkpoint, err error) {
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
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("store: list pending approvals: %w", err)
	}
	defer func() {
		err = errors.Join(err, rows.Close())
	}()

	for rows.Next() {
		cp, scanErr := s.scanCheckpoint(rows)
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

// ExpirePendingCheckpoints atomically transitions all pending checkpoints whose
// expires_at <= now to expired and returns the newly expired checkpoints.
func (s *SQLiteStore) ExpirePendingCheckpoints(ctx context.Context, now time.Time) (out []Checkpoint, err error) {
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}
	nowStr := formatSortableTime(now)

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("store: begin expire checkpoints: %w", err)
	}
	defer func() {
		if rbErr := tx.Rollback(); rbErr != nil && !errors.Is(rbErr, sql.ErrTxDone) {
			err = errors.Join(err, rbErr)
		}
	}()

	const selectQ = `SELECT ` + checkpointSelectColumns + ` FROM run_checkpoints WHERE decision = ? AND expires_at <= ? ORDER BY expires_at ASC, run_id ASC`
	rows, err := tx.QueryContext(ctx, selectQ, string(ApprovalDecisionPending), nowStr)
	if err != nil {
		return nil, fmt.Errorf("store: query overdue checkpoints: %w", err)
	}
	var candidates []Checkpoint
	for rows.Next() {
		cp, scanErr := s.scanCheckpoint(rows)
		if scanErr != nil {
			return nil, errors.Join(fmt.Errorf("store: scan overdue checkpoint: %w", scanErr), rows.Close())
		}
		if cp.ExpiresAt.After(now) {
			continue
		}
		candidates = append(candidates, *cp)
	}
	iterErr := rows.Err()
	closeErr := rows.Close()
	if iterErr != nil {
		return nil, fmt.Errorf("store: iterate overdue checkpoints: %w", iterErr)
	}
	if closeErr != nil {
		return nil, fmt.Errorf("store: close overdue checkpoint rows: %w", closeErr)
	}

	const expireComment = "approval timed out without human decision"
	const updateQ = `
UPDATE run_checkpoints
SET decision = ?, decided_by = ?, decided_at = ?, comment = ?, updated_at = ?
WHERE run_id = ? AND decision = ?`

	expired := make([]Checkpoint, 0, len(candidates))
	for i := range candidates {
		cp := candidates[i]
		res, execErr := tx.ExecContext(ctx, updateQ,
			string(ApprovalDecisionExpired), "system", nowStr, expireComment, nowStr,
			cp.RunID, string(ApprovalDecisionPending),
		)
		if execErr != nil {
			return nil, fmt.Errorf("store: mark checkpoint %q expired: %w", cp.RunID, execErr)
		}
		affected, affErr := res.RowsAffected()
		if affErr != nil {
			return nil, fmt.Errorf("store: expire checkpoint rows affected %q: %w", cp.RunID, affErr)
		}
		if affected > 0 {
			decidedAt := now
			cp.Decision = ApprovalDecisionExpired
			cp.DecidedBy = "system"
			cp.DecidedAt = &decidedAt
			cp.Comment = expireComment
			cp.UpdatedAt = now
			expired = append(expired, cp)
		}
	}

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("store: commit expire checkpoints: %w", err)
	}
	return expired, nil
}

func (s *SQLiteStore) scanCheckpoint(row rowScanner) (*Checkpoint, error) {
	var (
		cp            Checkpoint
		compressed    []byte
		decision      string
		decidedAt     sql.NullString
		approvalsJSON string
		expiresAt     string
		createdAt     string
		updatedAt     string
	)
	err := row.Scan(
		&cp.RunID, &cp.PolicyNamespace, &cp.PolicyName, &cp.RepoName, &compressed,
		&decision, &cp.DecidedBy, &decidedAt, &cp.Comment, &approvalsJSON, &cp.RequiredApprovals,
		&expiresAt, &createdAt, &updatedAt,
	)
	if err != nil {
		return nil, err
	}
	decoded, err := s.decoder.DecodeAll(compressed, nil)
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

	if decidedAt.Valid && decidedAt.String != "" {
		t, parseErr := parseTime(decidedAt.String)
		if parseErr != nil {
			return nil, fmt.Errorf("parse checkpoint decided_at: %w", parseErr)
		}
		cp.DecidedAt = &t
	}
	var parseErr error
	if cp.ExpiresAt, parseErr = parseTime(expiresAt); parseErr != nil {
		return nil, fmt.Errorf("parse checkpoint expires_at: %w", parseErr)
	}
	if cp.CreatedAt, parseErr = parseTime(createdAt); parseErr != nil {
		return nil, fmt.Errorf("parse checkpoint created_at: %w", parseErr)
	}
	if cp.UpdatedAt, parseErr = parseTime(updatedAt); parseErr != nil {
		return nil, fmt.Errorf("parse checkpoint updated_at: %w", parseErr)
	}
	return &cp, nil
}

// Publish appends event to run_events and fans it out to matching live subscribers.
func (s *SQLiteStore) Publish(ctx context.Context, event RunEvent) (RunEvent, error) {
	if event.RunID == "" {
		return RunEvent{}, errors.New("store: event run_id is required")
	}
	if event.Type == "" {
		return RunEvent{}, errors.New("store: event type is required")
	}
	if event.PayloadJSON == "" {
		event.PayloadJSON = "{}"
	}
	if event.CreatedAt.IsZero() {
		event.CreatedAt = time.Now().UTC()
	}

	const q = `
INSERT INTO run_events (run_id, policy_name, type, payload_json, created_at)
VALUES (?, ?, ?, ?, ?)`
	res, err := s.db.ExecContext(ctx, q,
		event.RunID, event.PolicyName, event.Type, event.PayloadJSON, formatTime(event.CreatedAt),
	)
	if err != nil {
		return RunEvent{}, fmt.Errorf("store: publish event for run %q: %w", event.RunID, err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return RunEvent{}, fmt.Errorf("store: event last insert id: %w", err)
	}
	event.ID = id
	s.hub.Broadcast(event)
	return event, nil
}

// ListEvents returns persisted events matching filter in ascending ID order.
func (s *SQLiteStore) ListEvents(ctx context.Context, filter EventFilter) (out []RunEvent, err error) {
	var (
		clauses []string
		args    []any
	)
	if filter.RunID != "" {
		clauses = append(clauses, "run_id = ?")
		args = append(args, filter.RunID)
	}
	if filter.PolicyName != "" {
		clauses = append(clauses, "policy_name = ?")
		args = append(args, filter.PolicyName)
	}
	if filter.AfterID > 0 {
		clauses = append(clauses, "id > ?")
		args = append(args, filter.AfterID)
	}

	var b strings.Builder
	b.WriteString("SELECT id, run_id, policy_name, type, payload_json, created_at FROM run_events")
	if len(clauses) > 0 {
		b.WriteString(" WHERE ")
		b.WriteString(strings.Join(clauses, " AND "))
	}
	b.WriteString(" ORDER BY id ASC")

	limit := filter.Limit
	if limit <= 0 {
		limit = 200
	}
	b.WriteString(" LIMIT ?")
	args = append(args, limit)

	rows, err := s.db.QueryContext(ctx, b.String(), args...)
	if err != nil {
		return nil, fmt.Errorf("store: list events: %w", err)
	}
	defer func() {
		err = errors.Join(err, rows.Close())
	}()

	for rows.Next() {
		var (
			ev        RunEvent
			createdAt string
		)
		if scanErr := rows.Scan(&ev.ID, &ev.RunID, &ev.PolicyName, &ev.Type, &ev.PayloadJSON, &createdAt); scanErr != nil {
			return nil, fmt.Errorf("store: scan event: %w", scanErr)
		}
		t, parseErr := parseTime(createdAt)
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

// Subscribe subscribes to live published RunEvents matching filter.
func (s *SQLiteStore) Subscribe(ctx context.Context, filter EventFilter) (<-chan RunEvent, func()) {
	return s.hub.Subscribe(ctx, filter)
}

type diffGateStepPayload struct {
	Allowed    bool `json:"allowed"`
	Violations []struct {
		Reason string `json:"reason"`
	} `json:"violations"`
}

// GetOverviewStats aggregates active runs, 7d and 30d run volumes by phase,
// PR outcomes, total USD spend, prompt cache-hit ratio, diff policy denial
// counts and per-policy health summaries.
func (s *SQLiteStore) GetOverviewStats(ctx context.Context, now time.Time) (stats *OverviewStats, err error) {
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

	rows, err := s.db.QueryContext(ctx, runsQuery)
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
			prVerifiedInt   int
			prState         string
			startedAtRaw    string
		)
		if scanErr := rows.Scan(
			&policyName, &repoName, &phase, &tier,
			&inputTokens, &cachedTokens, &outputTokens, &reasoningTokens, &costUSD,
			&prURL, &prNumber, &prVerifiedInt, &prState, &startedAtRaw,
		); scanErr != nil {
			return nil, fmt.Errorf("store: scan overview run: %w", scanErr)
		}
		startedAt, parseErr := parseTime(startedAtRaw)
		if parseErr != nil {
			return nil, fmt.Errorf("store: parse overview started_at: %w", parseErr)
		}
		prVerified := prVerifiedInt != 0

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

	if err := s.accumulatePolicyDenials(ctx, out, policyMap); err != nil {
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

func (s *SQLiteStore) accumulatePolicyDenials(ctx context.Context, out *OverviewStats, policyMap map[string]*PolicySummary) (err error) {
	const q = `
SELECT r.policy_name, rs.payload_json
FROM run_steps rs
INNER JOIN runs r ON r.id = rs.run_id
WHERE rs.kind = ?`

	rows, err := s.db.QueryContext(ctx, q, string(StepKindDiffGate))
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

// SumCostSince returns the total estimated USD spend across all runs started
// at or after since (or across all runs when since is zero).
func (s *SQLiteStore) SumCostSince(ctx context.Context, since time.Time) (total float64, err error) {
	if since.IsZero() {
		if err := s.db.QueryRowContext(ctx, `SELECT COALESCE(SUM(cost_usd), 0) FROM runs`).Scan(&total); err != nil {
			return 0, fmt.Errorf("store: sum cost: %w", err)
		}
		return total, nil
	}

	cutoff := since.UTC()
	rows, err := s.db.QueryContext(ctx, `SELECT started_at, cost_usd FROM runs WHERE cost_usd > 0`)
	if err != nil {
		return 0, fmt.Errorf("store: sum cost since %s: %w", cutoff.Format(time.RFC3339), err)
	}
	defer func() {
		err = errors.Join(err, rows.Close())
	}()

	for rows.Next() {
		var (
			startedAtRaw string
			costUSD      float64
		)
		if scanErr := rows.Scan(&startedAtRaw, &costUSD); scanErr != nil {
			return 0, fmt.Errorf("store: scan cost row: %w", scanErr)
		}
		startedAt, parseErr := parseTime(startedAtRaw)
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

// SumCostSinceByNamespace returns the total estimated USD spend across runs in
// namespace started at or after since (or all runs in namespace when since is zero).
func (s *SQLiteStore) SumCostSinceByNamespace(ctx context.Context, namespace string, since time.Time) (total float64, err error) {
	ns := strings.TrimSpace(namespace)
	if ns == "" {
		return 0, nil
	}
	if since.IsZero() {
		if err := s.db.QueryRowContext(ctx, `SELECT COALESCE(SUM(cost_usd), 0) FROM runs WHERE namespace = ?`, ns).Scan(&total); err != nil {
			return 0, fmt.Errorf("store: sum namespace %q cost: %w", ns, err)
		}
		return total, nil
	}

	cutoff := since.UTC()
	rows, err := s.db.QueryContext(ctx, `SELECT started_at, cost_usd FROM runs WHERE namespace = ? AND cost_usd > 0`, ns)
	if err != nil {
		return 0, fmt.Errorf("store: sum namespace %q cost since %s: %w", ns, cutoff.Format(time.RFC3339), err)
	}
	defer func() {
		err = errors.Join(err, rows.Close())
	}()

	for rows.Next() {
		var (
			startedAtRaw string
			costUSD      float64
		)
		if scanErr := rows.Scan(&startedAtRaw, &costUSD); scanErr != nil {
			return 0, fmt.Errorf("store: scan namespace cost row: %w", scanErr)
		}
		startedAt, parseErr := parseTime(startedAtRaw)
		if parseErr != nil {
			return 0, fmt.Errorf("store: parse namespace cost row started_at: %w", parseErr)
		}
		if !startedAt.Before(cutoff) {
			total += costUSD
		}
	}
	if iterErr := rows.Err(); iterErr != nil {
		return 0, fmt.Errorf("store: iterate namespace cost rows: %w", iterErr)
	}
	return total, nil
}

type consecutiveFailureCandidate struct {
	id          string
	phase       string
	errMsg      string
	lesson      string
	effectiveAt time.Time
	cpDecision  string
	cpDecidedBy string
}

// CountConsecutiveFailures counts trailing consecutive Failed runs or
// human-rejected Cancelled runs for policyName since the last Succeeded run.
// When since is non-zero, only runs with an effective timestamp at or after
// since are considered. It returns the streak length and the most recent
// failure timestamp (nil when count is zero).
func (s *SQLiteStore) CountConsecutiveFailures(ctx context.Context, policyName string, since time.Time) (count int, lastFail *time.Time, err error) {
	if strings.TrimSpace(policyName) == "" {
		return 0, nil, nil
	}

	const q = `
SELECT
	r.id, r.phase, r.error, r.lesson, r.started_at, r.finished_at,
	COALESCE(rc.decision, ''), COALESCE(rc.decided_by, '')
FROM runs r
LEFT JOIN run_checkpoints rc ON rc.run_id = r.id
WHERE r.policy_name = ?`

	rows, err := s.db.QueryContext(ctx, q, policyName)
	if err != nil {
		return 0, nil, fmt.Errorf("store: query consecutive failures for %q: %w", policyName, err)
	}
	defer func() {
		err = errors.Join(err, rows.Close())
	}()

	var (
		cutoff     time.Time
		hasCutoff  = !since.IsZero()
		candidates []consecutiveFailureCandidate
	)
	if hasCutoff {
		cutoff = since.UTC()
	}

	for rows.Next() {
		var (
			c             consecutiveFailureCandidate
			startedAtRaw  string
			finishedAtRaw sql.NullString
		)
		if scanErr := rows.Scan(
			&c.id, &c.phase, &c.errMsg, &c.lesson, &startedAtRaw, &finishedAtRaw,
			&c.cpDecision, &c.cpDecidedBy,
		); scanErr != nil {
			return 0, nil, fmt.Errorf("store: scan consecutive failure row: %w", scanErr)
		}
		ts, parseErr := parseTime(startedAtRaw)
		if parseErr != nil {
			return 0, nil, fmt.Errorf("store: parse consecutive failure started_at: %w", parseErr)
		}
		if finishedAtRaw.Valid && finishedAtRaw.String != "" {
			fin, finErr := parseTime(finishedAtRaw.String)
			if finErr != nil {
				return 0, nil, fmt.Errorf("store: parse consecutive failure finished_at: %w", finErr)
			}
			ts = fin
		}
		c.effectiveAt = ts.UTC()
		if hasCutoff && c.effectiveAt.Before(cutoff) {
			continue
		}
		candidates = append(candidates, c)
	}
	if iterErr := rows.Err(); iterErr != nil {
		return 0, nil, fmt.Errorf("store: iterate consecutive failure rows: %w", iterErr)
	}

	sort.Slice(candidates, func(i, j int) bool {
		if !candidates[i].effectiveAt.Equal(candidates[j].effectiveAt) {
			return candidates[i].effectiveAt.After(candidates[j].effectiveAt)
		}
		return candidates[i].id > candidates[j].id
	})

	for _, c := range candidates {
		switch c.phase {
		case "Succeeded":
			return count, lastFail, nil
		case "Failed":
			count++
			if lastFail == nil {
				t := c.effectiveAt
				lastFail = &t
			}
		case "Cancelled":
			if isHumanRejectedCancellation(c.cpDecision, c.cpDecidedBy, c.lesson, c.errMsg) {
				count++
				if lastFail == nil {
					t := c.effectiveAt
					lastFail = &t
				}
			}
		}
	}
	return count, lastFail, nil
}

// PruneExpiredData deletes terminal runs older than olderThan and cascades
// their run_steps, artifacts, run_events and run_checkpoints rows.
func (s *SQLiteStore) PruneExpiredData(ctx context.Context, olderThan time.Time) (stats PruneStats, err error) {
	cutoff := olderThan.UTC()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return PruneStats{}, fmt.Errorf("store: begin prune expired data: %w", err)
	}
	defer func() {
		if rbErr := tx.Rollback(); rbErr != nil && !errors.Is(rbErr, sql.ErrTxDone) {
			err = errors.Join(err, rbErr)
		}
	}()

	const selectQ = `
SELECT id, started_at, finished_at
FROM runs
WHERE phase IN ('Succeeded', 'Failed', 'Skipped', 'Cancelled')`

	rows, err := tx.QueryContext(ctx, selectQ)
	if err != nil {
		return PruneStats{}, fmt.Errorf("store: query terminal runs for prune: %w", err)
	}
	var expiredIDs []string
	for rows.Next() {
		var (
			id            string
			startedAtRaw  string
			finishedAtRaw sql.NullString
		)
		if scanErr := rows.Scan(&id, &startedAtRaw, &finishedAtRaw); scanErr != nil {
			return PruneStats{}, errors.Join(fmt.Errorf("store: scan prune candidate: %w", scanErr), rows.Close())
		}
		ts, parseErr := parseTime(startedAtRaw)
		if parseErr != nil {
			return PruneStats{}, errors.Join(fmt.Errorf("store: parse prune started_at: %w", parseErr), rows.Close())
		}
		if finishedAtRaw.Valid && finishedAtRaw.String != "" {
			fin, finErr := parseTime(finishedAtRaw.String)
			if finErr != nil {
				return PruneStats{}, errors.Join(fmt.Errorf("store: parse prune finished_at: %w", finErr), rows.Close())
			}
			ts = fin
		}
		if ts.UTC().Before(cutoff) {
			expiredIDs = append(expiredIDs, id)
		}
	}
	iterErr := rows.Err()
	closeErr := rows.Close()
	if iterErr != nil {
		return PruneStats{}, fmt.Errorf("store: iterate prune candidates: %w", iterErr)
	}
	if closeErr != nil {
		return PruneStats{}, fmt.Errorf("store: close prune candidates: %w", closeErr)
	}

	if len(expiredIDs) == 0 {
		if commitErr := tx.Commit(); commitErr != nil {
			return PruneStats{}, fmt.Errorf("store: commit empty prune: %w", commitErr)
		}
		return PruneStats{}, nil
	}

	const chunkSize = 400
	for start := 0; start < len(expiredIDs); start += chunkSize {
		end := min(start+chunkSize, len(expiredIDs))
		chunk := expiredIDs[start:end]
		placeholders := strings.Repeat("?,", len(chunk)-1) + "?"
		args := make([]any, len(chunk))
		for i, id := range chunk {
			args[i] = id
		}

		var stepsCnt, artifactsCnt, eventsCnt, checkpointsCnt int64
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM run_steps WHERE run_id IN (`+placeholders+`)`, args...).Scan(&stepsCnt); err != nil {
			return PruneStats{}, fmt.Errorf("store: count expired run_steps: %w", err)
		}
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM artifacts WHERE run_id IN (`+placeholders+`)`, args...).Scan(&artifactsCnt); err != nil {
			return PruneStats{}, fmt.Errorf("store: count expired artifacts: %w", err)
		}
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM run_events WHERE run_id IN (`+placeholders+`)`, args...).Scan(&eventsCnt); err != nil {
			return PruneStats{}, fmt.Errorf("store: count expired run_events: %w", err)
		}
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM run_checkpoints WHERE run_id IN (`+placeholders+`)`, args...).Scan(&checkpointsCnt); err != nil {
			return PruneStats{}, fmt.Errorf("store: count expired run_checkpoints: %w", err)
		}

		// #nosec G202 -- placeholders contains only repeated ? SQL bind markers
		res, err := tx.ExecContext(ctx, `DELETE FROM runs WHERE id IN (`+placeholders+`)`, args...)
		if err != nil {
			return PruneStats{}, fmt.Errorf("store: delete expired runs: %w", err)
		}
		deleted, err := res.RowsAffected()
		if err != nil {
			return PruneStats{}, fmt.Errorf("store: expired runs rows affected: %w", err)
		}
		stats.RunsDeleted += deleted
		stats.StepsDeleted += stepsCnt
		stats.ArtifactsDeleted += artifactsCnt
		stats.EventsDeleted += eventsCnt
		stats.CheckpointsDeleted += checkpointsCnt
	}

	if err := tx.Commit(); err != nil {
		return PruneStats{}, fmt.Errorf("store: commit prune expired data: %w", err)
	}
	return stats, nil
}

// Compact runs PRAGMA wal_checkpoint(TRUNCATE) to checkpoint and truncate the
// SQLite write-ahead log file safely without blocking readers.
func (s *SQLiteStore) Compact(ctx context.Context) error {
	var busy, logPages, checkpointed int
	err := s.db.QueryRowContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`).Scan(&busy, &logPages, &checkpointed)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("store: sqlite wal checkpoint truncate: %w", err)
	}
	return nil
}

func isHumanRejectedCancellation(cpDecision, cpDecidedBy, lesson, errMsg string) bool {
	if strings.EqualFold(strings.TrimSpace(cpDecision), string(ApprovalDecisionRejected)) &&
		!strings.EqualFold(strings.TrimSpace(cpDecidedBy), "cancel") {
		return true
	}
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(lesson)), "human rejected") {
		return true
	}
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(errMsg)), "human rejected") {
		return true
	}
	return false
}

func isTerminalPhase(phase string) bool {
	switch phase {
	case "Succeeded", "Failed", "Skipped", "Cancelled":
		return true
	default:
		return false
	}
}

func computeCacheHitRatio(inputTokens, cachedTokens int64) float64 {
	if inputTokens <= 0 || cachedTokens <= 0 {
		return 0
	}
	ratio := float64(cachedTokens) / float64(inputTokens)
	if ratio > 1 {
		return 1
	}
	return ratio
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanRun(row rowScanner) (*Run, error) {
	var (
		r          Run
		dryRun     int
		prVerified int
		startedAt  string
		finishedAt sql.NullString
		updatedAt  string
	)
	err := row.Scan(
		&r.ID, &r.Namespace, &r.Name, &r.PolicyName, &r.RepoName, &r.DedupeKey, &r.TargetPath, &r.RootCause,
		&r.TriggerSource, &r.Phase, &r.Tier, &dryRun, &r.InputJSON, &r.OutputJSON,
		&r.ModelPrimary, &r.ModelVerifier, &r.Steps,
		&r.InputTokens, &r.CachedTokens, &r.OutputTokens, &r.ReasoningTokens, &r.CostUSD,
		&r.PRURL, &r.PRNumber, &r.PRBranch, &r.PRCommitSHA, &prVerified, &r.PRState,
		&r.Lesson, &r.SuggestedRule, &r.Error, &startedAt, &finishedAt, &updatedAt,
	)
	if err != nil {
		return nil, err
	}
	r.DryRun = dryRun != 0
	r.PRVerified = prVerified != 0

	var parseErr error
	if r.StartedAt, parseErr = parseTime(startedAt); parseErr != nil {
		return nil, fmt.Errorf("parse started_at: %w", parseErr)
	}
	if finishedAt.Valid && finishedAt.String != "" {
		t, err := parseTime(finishedAt.String)
		if err != nil {
			return nil, fmt.Errorf("parse finished_at: %w", err)
		}
		r.FinishedAt = &t
	}
	if r.UpdatedAt, parseErr = parseTime(updatedAt); parseErr != nil {
		return nil, fmt.Errorf("parse updated_at: %w", parseErr)
	}
	return &r, nil
}

// GetTriggerCursor returns the persisted cursor for key, or (nil, nil) if not found.
func (s *SQLiteStore) GetTriggerCursor(ctx context.Context, key string) (*TriggerCursor, error) {
	k := strings.TrimSpace(key)
	if k == "" {
		return nil, errors.New("store: trigger cursor key is required")
	}

	const q = `SELECT key, cursor, etag, updated_at FROM trigger_cursors WHERE key = ?`
	var (
		cur        TriggerCursor
		updatedRaw string
	)
	err := s.db.QueryRowContext(ctx, q, k).Scan(&cur.Key, &cur.Cursor, &cur.ETag, &updatedRaw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("store: get trigger cursor %q: %w", k, err)
	}
	parsed, err := parseTime(updatedRaw)
	if err != nil {
		return nil, fmt.Errorf("store: parse trigger cursor updated_at: %w", err)
	}
	cur.UpdatedAt = parsed.UTC()
	return &cur, nil
}

// UpsertTriggerCursor inserts or updates persistent polling cursor and ETag state.
func (s *SQLiteStore) UpsertTriggerCursor(ctx context.Context, cur TriggerCursor) error {
	k := strings.TrimSpace(cur.Key)
	if k == "" {
		return errors.New("store: trigger cursor key is required")
	}
	updatedAt := cur.UpdatedAt
	if updatedAt.IsZero() {
		updatedAt = time.Now().UTC()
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
	if _, err := s.db.ExecContext(ctx, q, k, cur.Cursor, cur.ETag, formatSortableTime(updatedAt)); err != nil {
		return fmt.Errorf("store: upsert trigger cursor %q: %w", k, err)
	}
	return nil
}

// GetSystemPauseState returns the persisted global kill switch state.
// When no state has been recorded yet, it returns an unpaused zero state.
func (s *SQLiteStore) GetSystemPauseState(ctx context.Context) (SystemPauseState, error) {
	const q = `SELECT paused, reason, actor, origin, updated_at FROM system_pause_state WHERE id = 1`
	var (
		state      SystemPauseState
		pausedInt  int
		updatedRaw string
	)
	err := s.db.QueryRowContext(ctx, q).Scan(&pausedInt, &state.Reason, &state.Actor, &state.Origin, &updatedRaw)
	if errors.Is(err, sql.ErrNoRows) {
		return SystemPauseState{}, nil
	}
	if err != nil {
		return SystemPauseState{}, fmt.Errorf("store: get system pause state: %w", err)
	}
	state.Paused = pausedInt != 0
	if updatedRaw != "" {
		parsed, parseErr := parseTime(updatedRaw)
		if parseErr != nil {
			return SystemPauseState{}, fmt.Errorf("store: parse system pause updated_at: %w", parseErr)
		}
		state.UpdatedAt = parsed.UTC()
	}
	return state, nil
}

// SetSystemPauseState persists the global kill switch state atomically.
func (s *SQLiteStore) SetSystemPauseState(ctx context.Context, state SystemPauseState) error {
	updatedAt := state.UpdatedAt
	if updatedAt.IsZero() {
		updatedAt = time.Now().UTC()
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
	if _, err := s.db.ExecContext(ctx, q, boolToInt(state.Paused), state.Reason, state.Actor, state.Origin, formatSortableTime(updatedAt)); err != nil {
		return fmt.Errorf("store: set system pause state: %w", err)
	}
	return nil
}

// GetShadowScorecard aggregates shadow-mode run counts, proposed actions and USD spend
// since the given timestamp, optionally restricted to namespaces.
func (s *SQLiteStore) GetShadowScorecard(ctx context.Context, since time.Time, namespaces []string) (out ShadowScorecard, err error) {
	nsFilter := normalizeNamespaceFilter(namespaces)
	var (
		queryBuilder strings.Builder
		args         []any
	)
	queryBuilder.WriteString(`SELECT id, namespace, policy_name, dry_run, output_json, cost_usd, steps, pr_verified, pr_state, started_at, finished_at FROM runs`)
	if len(nsFilter) > 0 {
		placeholders := make([]string, len(nsFilter))
		for i, ns := range nsFilter {
			placeholders[i] = "?"
			args = append(args, ns)
		}
		queryBuilder.WriteString(` WHERE namespace IN (`)
		queryBuilder.WriteString(strings.Join(placeholders, ","))
		queryBuilder.WriteString(`)`)
	}

	rows, err := s.db.QueryContext(ctx, queryBuilder.String(), args...)
	if err != nil {
		return ShadowScorecard{}, fmt.Errorf("store: query shadow scorecard runs: %w", err)
	}
	defer func() {
		err = errors.Join(err, rows.Close())
	}()

	cutoff := since.UTC()
	matchedRows := make([]shadowRunRow, 0)
	runIDSet := make(map[string]struct{})
	for rows.Next() {
		var (
			r             shadowRunRow
			dryRunInt     int
			prVerifiedInt int
			startedAtRaw  string
			finishedAtRaw sql.NullString
		)
		if scanErr := rows.Scan(
			&r.ID, &r.Namespace, &r.PolicyName, &dryRunInt, &r.OutputJSON,
			&r.CostUSD, &r.Steps, &prVerifiedInt, &r.PRState, &startedAtRaw, &finishedAtRaw,
		); scanErr != nil {
			return ShadowScorecard{}, fmt.Errorf("store: scan shadow scorecard run: %w", scanErr)
		}
		startedAt, parseErr := parseTime(startedAtRaw)
		if parseErr != nil {
			return ShadowScorecard{}, fmt.Errorf("store: parse shadow scorecard started_at: %w", parseErr)
		}
		if !since.IsZero() && startedAt.Before(cutoff) {
			continue
		}
		r.DryRun = dryRunInt != 0
		r.PRVerified = prVerifiedInt != 0
		r.StartedAt = startedAt
		if finishedAtRaw.Valid && strings.TrimSpace(finishedAtRaw.String) != "" {
			if ft, ftErr := parseTime(finishedAtRaw.String); ftErr == nil {
				r.FinishedAt = &ft
			}
		}
		matchedRows = append(matchedRows, r)
		runIDSet[r.ID] = struct{}{}
	}
	if iterErr := rows.Err(); iterErr != nil {
		return ShadowScorecard{}, fmt.Errorf("store: iterate shadow scorecard runs: %w", iterErr)
	}

	stepShadowCounts := make(map[string]int)
	preCheckSkipped := make(map[string]bool)
	if len(runIDSet) > 0 {
		stepRows, stepErr := s.db.QueryContext(ctx, `SELECT run_id, kind, name, payload_json FROM run_steps WHERE kind IN (?, ?)`, string(StepKindAction), string(StepKindPreCheck))
		if stepErr != nil {
			return ShadowScorecard{}, fmt.Errorf("store: query shadow scorecard steps: %w", stepErr)
		}
		defer func() {
			err = errors.Join(err, stepRows.Close())
		}()
		for stepRows.Next() {
			var runID, kind, name, payloadJSON string
			if scanErr := stepRows.Scan(&runID, &kind, &name, &payloadJSON); scanErr != nil {
				return ShadowScorecard{}, fmt.Errorf("store: scan shadow scorecard step: %w", scanErr)
			}
			if _, ok := runIDSet[runID]; !ok {
				continue
			}
			switch StepKind(kind) {
			case StepKindAction:
				if isShadowActionStep(payloadJSON) {
					stepShadowCounts[runID]++
				}
			case StepKindPreCheck:
				if isPreCheckSkipStep(name, payloadJSON) {
					preCheckSkipped[runID] = true
				}
			}
		}
		if iterErr := stepRows.Err(); iterErr != nil {
			return ShadowScorecard{}, fmt.Errorf("store: iterate shadow scorecard steps: %w", iterErr)
		}
	}

	return buildShadowScorecard(since, time.Now().UTC(), matchedRows, stepShadowCounts, preCheckSkipped), nil
}

// RecordLearningSignal persists an active learning signal idempotently by Fingerprint.
// Duplicate fingerprints return (false, nil) without modifying the existing row.
func (s *SQLiteStore) RecordLearningSignal(ctx context.Context, sig *LearningSignal) (bool, error) {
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
		sig.CreatedAt = time.Now().UTC()
	} else {
		sig.CreatedAt = sig.CreatedAt.UTC()
	}

	const q = `
INSERT INTO learning_signals (
	id, repo_namespace, repo_name, policy_name, run_id, source, pr_number,
	actor, summary, rule_candidate, fingerprint, created_at, consumed_by_proposal_id
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(fingerprint) DO NOTHING`
	res, err := s.db.ExecContext(ctx, q,
		sig.ID, sig.RepoNamespace, sig.RepoName, sig.PolicyName, sig.RunID, sig.Source, sig.PRNumber,
		sig.Actor, sig.Summary, sig.RuleCandidate, sig.Fingerprint, formatSortableTime(sig.CreatedAt), sig.ConsumedByProposalID,
	)
	if err != nil {
		return false, fmt.Errorf("store: record learning signal %q: %w", sig.Fingerprint, err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("store: record learning signal rows affected: %w", err)
	}
	return affected > 0, nil
}

// ListLearningSignals returns persisted learning signals matching filter, ordered newest first.
func (s *SQLiteStore) ListLearningSignals(ctx context.Context, filter LearningSignalFilter) (out []LearningSignal, err error) {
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

	var b strings.Builder
	b.WriteString(`SELECT id, repo_namespace, repo_name, policy_name, run_id, source, pr_number, actor, summary, rule_candidate, fingerprint, created_at, consumed_by_proposal_id FROM learning_signals`)
	if len(clauses) > 0 {
		b.WriteString(` WHERE `)
		b.WriteString(strings.Join(clauses, ` AND `))
	}
	b.WriteString(` ORDER BY created_at DESC, id DESC LIMIT ?`)

	limit := filter.Limit
	if limit <= 0 {
		limit = defaultLearningListLimit
	}
	args = append(args, limit)

	rows, err := s.db.QueryContext(ctx, b.String(), args...)
	if err != nil {
		return nil, fmt.Errorf("store: list learning signals: %w", err)
	}
	defer func() {
		err = errors.Join(err, rows.Close())
	}()

	out = make([]LearningSignal, 0)
	for rows.Next() {
		var (
			sig        LearningSignal
			createdRaw string
		)
		if scanErr := rows.Scan(
			&sig.ID, &sig.RepoNamespace, &sig.RepoName, &sig.PolicyName, &sig.RunID,
			&sig.Source, &sig.PRNumber, &sig.Actor, &sig.Summary, &sig.RuleCandidate,
			&sig.Fingerprint, &createdRaw, &sig.ConsumedByProposalID,
		); scanErr != nil {
			return nil, fmt.Errorf("store: scan learning signal: %w", scanErr)
		}
		createdAt, parseErr := parseTime(createdRaw)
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
func (s *SQLiteStore) MarkSignalsConsumed(ctx context.Context, signalIDs []string, proposalID string) error {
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

	var b strings.Builder
	b.WriteString(`UPDATE learning_signals SET consumed_by_proposal_id = ? WHERE id IN (`)
	b.WriteString(strings.Join(placeholders, `, `))
	b.WriteString(`) AND (consumed_by_proposal_id = '' OR consumed_by_proposal_id = ?)`)

	if _, err := s.db.ExecContext(ctx, b.String(), args...); err != nil {
		return fmt.Errorf("store: mark learning signals consumed for proposal %q: %w", pid, err)
	}
	return nil
}

// CreateLearningProposal persists a new synthesized learning proposal.
func (s *SQLiteStore) CreateLearningProposal(ctx context.Context, prop *LearningProposal) error {
	if prop == nil {
		return errors.New("store: learning proposal is nil")
	}
	if strings.TrimSpace(prop.ID) == "" {
		prop.ID = uuid.NewString()
	}
	if strings.TrimSpace(prop.Status) == "" {
		prop.Status = LearningProposalStatusPending
	}
	now := time.Now().UTC()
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
	if _, err := s.db.ExecContext(ctx, q,
		prop.ID, prop.RepoNamespace, prop.RepoName, prop.RulesFile, prop.RulesMarkdown,
		signalIDsJSON, prop.PRNumber, prop.PRURL, prop.Status,
		formatSortableTime(prop.CreatedAt), formatSortableTime(prop.UpdatedAt),
	); err != nil {
		return fmt.Errorf("store: create learning proposal %q: %w", prop.ID, err)
	}
	return nil
}

// ListLearningProposals returns persisted learning proposals matching filter, ordered newest first.
func (s *SQLiteStore) ListLearningProposals(ctx context.Context, filter LearningProposalFilter) (out []LearningProposal, err error) {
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

	var b strings.Builder
	b.WriteString(`SELECT id, repo_namespace, repo_name, rules_file, rules_markdown, signal_ids_json, pr_number, pr_url, status, created_at, updated_at FROM learning_proposals`)
	if len(clauses) > 0 {
		b.WriteString(` WHERE `)
		b.WriteString(strings.Join(clauses, ` AND `))
	}
	b.WriteString(` ORDER BY created_at DESC, id DESC LIMIT ?`)

	limit := filter.Limit
	if limit <= 0 {
		limit = defaultLearningListLimit
	}
	args = append(args, limit)

	rows, err := s.db.QueryContext(ctx, b.String(), args...)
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
			createdRaw    string
			updatedRaw    string
		)
		if scanErr := rows.Scan(
			&prop.ID, &prop.RepoNamespace, &prop.RepoName, &prop.RulesFile, &prop.RulesMarkdown,
			&signalIDsJSON, &prop.PRNumber, &prop.PRURL, &prop.Status, &createdRaw, &updatedRaw,
		); scanErr != nil {
			return nil, fmt.Errorf("store: scan learning proposal: %w", scanErr)
		}
		signalIDs, unmarshalErr := unmarshalSignalIDs(signalIDsJSON)
		if unmarshalErr != nil {
			return nil, unmarshalErr
		}
		createdAt, parseErr := parseTime(createdRaw)
		if parseErr != nil {
			return nil, fmt.Errorf("store: parse learning proposal created_at: %w", parseErr)
		}
		updatedAt, parseErr := parseTime(updatedRaw)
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

// UpdateLearningProposal updates a learning proposal status and PR metadata.
func (s *SQLiteStore) UpdateLearningProposal(ctx context.Context, proposalID, status string, prNumber int, prURL string) error {
	pid := strings.TrimSpace(proposalID)
	if pid == "" {
		return errors.New("store: learning proposal id is required")
	}
	status = strings.TrimSpace(status)
	prURL = strings.TrimSpace(prURL)
	now := time.Now().UTC()

	const q = `
UPDATE learning_proposals
SET status = CASE WHEN ? <> '' THEN ? ELSE status END,
    pr_number = CASE WHEN ? > 0 THEN ? ELSE pr_number END,
    pr_url = CASE WHEN ? <> '' THEN ? ELSE pr_url END,
    updated_at = ?
WHERE id = ?`
	res, err := s.db.ExecContext(ctx, q,
		status, status,
		prNumber, prNumber,
		prURL, prURL,
		formatSortableTime(now),
		pid,
	)
	if err != nil {
		return fmt.Errorf("store: update learning proposal %q: %w", pid, err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("store: update learning proposal rows affected: %w", err)
	}
	if affected == 0 {
		return ErrNotFound
	}
	return nil
}

// LastLearningProposalTime returns the creation timestamp of the most recent proposal
// for the given repository, or (nil, nil) when none exist.
func (s *SQLiteStore) LastLearningProposalTime(ctx context.Context, repoNamespace, repoName string) (*time.Time, error) {
	const q = `
SELECT created_at
FROM learning_proposals
WHERE repo_namespace = ? AND repo_name = ?
ORDER BY created_at DESC, id DESC
LIMIT 1`
	var createdRaw string
	err := s.db.QueryRowContext(ctx, q, repoNamespace, repoName).Scan(&createdRaw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("store: last learning proposal time for %s/%s: %w", repoNamespace, repoName, err)
	}
	t, parseErr := parseTime(createdRaw)
	if parseErr != nil {
		return nil, fmt.Errorf("store: parse last learning proposal created_at: %w", parseErr)
	}
	u := t.UTC()
	return &u, nil
}

// UpsertFleetCluster inserts or updates a federated spoke cluster heartbeat record.
func (s *SQLiteStore) UpsertFleetCluster(ctx context.Context, cluster *FleetCluster) error {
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
	now := time.Now().UTC()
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
	if _, err := s.db.ExecContext(ctx, q,
		cluster.ClusterID, cluster.DisplayName, cluster.Region, cluster.Version,
		cluster.Status, cluster.SummaryJSON,
		formatSortableTime(cluster.LastHeartbeatAt),
		formatSortableTime(cluster.CreatedAt),
		formatSortableTime(cluster.UpdatedAt),
	); err != nil {
		return fmt.Errorf("store: upsert fleet cluster %q: %w", cluster.ClusterID, err)
	}
	return nil
}

// ListFleetClusters returns all registered federated spoke clusters ordered by cluster_id.
func (s *SQLiteStore) ListFleetClusters(ctx context.Context) (out []FleetCluster, err error) {
	const q = `
SELECT cluster_id, display_name, region, version, status, summary_json,
       last_heartbeat_at, created_at, updated_at
FROM fleet_clusters
ORDER BY cluster_id ASC`
	rows, err := s.db.QueryContext(ctx, q)
	if err != nil {
		return nil, fmt.Errorf("store: list fleet clusters: %w", err)
	}
	defer func() {
		err = errors.Join(err, rows.Close())
	}()

	out = make([]FleetCluster, 0)
	for rows.Next() {
		var (
			c          FleetCluster
			hbRaw      string
			createdRaw string
			updatedRaw string
		)
		if scanErr := rows.Scan(
			&c.ClusterID, &c.DisplayName, &c.Region, &c.Version, &c.Status,
			&c.SummaryJSON, &hbRaw, &createdRaw, &updatedRaw,
		); scanErr != nil {
			return nil, fmt.Errorf("store: scan fleet cluster: %w", scanErr)
		}
		hb, parseErr := parseTime(hbRaw)
		if parseErr != nil {
			return nil, fmt.Errorf("store: parse fleet cluster last_heartbeat_at: %w", parseErr)
		}
		created, parseErr := parseTime(createdRaw)
		if parseErr != nil {
			return nil, fmt.Errorf("store: parse fleet cluster created_at: %w", parseErr)
		}
		updated, parseErr := parseTime(updatedRaw)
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
func (s *SQLiteStore) UpsertFleetRunSummaries(ctx context.Context, clusterID string, runs []FleetRunSummary) (err error) {
	clusterID = strings.TrimSpace(clusterID)
	if clusterID == "" {
		return errors.New("store: fleet cluster_id is required")
	}
	if len(runs) == 0 {
		return nil
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("store: begin upsert fleet runs for %q: %w", clusterID, err)
	}
	defer func() {
		if rbErr := tx.Rollback(); rbErr != nil && !errors.Is(rbErr, sql.ErrTxDone) {
			err = errors.Join(err, rbErr)
		}
	}()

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

	now := time.Now().UTC()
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
		if _, execErr := tx.ExecContext(ctx, q,
			clusterID, runID, r.Namespace, r.PolicyName, r.Phase, r.Tier, r.CostUSD,
			r.PRURL, r.ApprovalState, normalizeJSONObject(r.SummaryJSON),
			formatSortableTime(startedAt), formatSortableTime(updatedAt),
		); execErr != nil {
			return fmt.Errorf("store: upsert fleet run summary %s/%s: %w", clusterID, runID, execErr)
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store: commit upsert fleet runs for %q: %w", clusterID, err)
	}
	return nil
}

// ListFleetRuns returns rolled-up run summaries matching filter, ordered newest first.
func (s *SQLiteStore) ListFleetRuns(ctx context.Context, filter FleetRunFilter) (out []FleetRunSummary, err error) {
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

	var b strings.Builder
	b.WriteString(`SELECT cluster_id, run_id, namespace, policy_name, phase, tier, cost_usd, pr_url, approval_state, summary_json, started_at, updated_at FROM fleet_run_summaries`)
	if len(clauses) > 0 {
		b.WriteString(` WHERE `)
		b.WriteString(strings.Join(clauses, ` AND `))
	}
	b.WriteString(` ORDER BY started_at DESC, updated_at DESC, run_id DESC LIMIT ?`)

	limit := filter.Limit
	if limit <= 0 {
		limit = defaultFleetRunLimit
	}
	args = append(args, limit)

	rows, err := s.db.QueryContext(ctx, b.String(), args...)
	if err != nil {
		return nil, fmt.Errorf("store: list fleet runs: %w", err)
	}
	defer func() {
		err = errors.Join(err, rows.Close())
	}()

	out = make([]FleetRunSummary, 0)
	for rows.Next() {
		var (
			r          FleetRunSummary
			startedRaw string
			updatedRaw string
		)
		if scanErr := rows.Scan(
			&r.ClusterID, &r.RunID, &r.Namespace, &r.PolicyName, &r.Phase, &r.Tier,
			&r.CostUSD, &r.PRURL, &r.ApprovalState, &r.SummaryJSON, &startedRaw, &updatedRaw,
		); scanErr != nil {
			return nil, fmt.Errorf("store: scan fleet run summary: %w", scanErr)
		}
		startedAt, parseErr := parseTime(startedRaw)
		if parseErr != nil {
			return nil, fmt.Errorf("store: parse fleet run started_at: %w", parseErr)
		}
		updatedAt, parseErr := parseTime(updatedRaw)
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
func (s *SQLiteStore) EnqueueFleetCommand(ctx context.Context, cmd *FleetCommand) error {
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
		cmd.CreatedAt = time.Now().UTC()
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
	if _, err := s.db.ExecContext(ctx, q,
		cmd.ID, cmd.ClusterID, cmd.RunID, cmd.Action, cmd.Actor, cmd.GroupsJSON,
		cmd.Comment, cmd.Reason, cmd.Status, cmd.ResultMessage,
		formatSortableTime(cmd.CreatedAt), formatNullSortableTime(cmd.AckedAt),
	); err != nil {
		return fmt.Errorf("store: enqueue fleet command %q: %w", cmd.ID, err)
	}
	return nil
}

// ListPendingFleetCommands returns pending commands for clusterID in FIFO order.
func (s *SQLiteStore) ListPendingFleetCommands(ctx context.Context, clusterID string, limit int) (out []FleetCommand, err error) {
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
	rows, err := s.db.QueryContext(ctx, q, clusterID, FleetCommandStatusPending, limit)
	if err != nil {
		return nil, fmt.Errorf("store: list pending fleet commands for %q: %w", clusterID, err)
	}
	defer func() {
		err = errors.Join(err, rows.Close())
	}()

	out = make([]FleetCommand, 0)
	for rows.Next() {
		var (
			c          FleetCommand
			createdRaw string
			ackedRaw   sql.NullString
		)
		if scanErr := rows.Scan(
			&c.ID, &c.ClusterID, &c.RunID, &c.Action, &c.Actor, &c.GroupsJSON,
			&c.Comment, &c.Reason, &c.Status, &c.ResultMessage, &createdRaw, &ackedRaw,
		); scanErr != nil {
			return nil, fmt.Errorf("store: scan fleet command: %w", scanErr)
		}
		createdAt, parseErr := parseTime(createdRaw)
		if parseErr != nil {
			return nil, fmt.Errorf("store: parse fleet command created_at: %w", parseErr)
		}
		c.CreatedAt = createdAt.UTC()
		if ackedRaw.Valid && ackedRaw.String != "" {
			t, parseErr := parseTime(ackedRaw.String)
			if parseErr != nil {
				return nil, fmt.Errorf("store: parse fleet command acked_at: %w", parseErr)
			}
			u := t.UTC()
			c.AckedAt = &u
		}
		out = append(out, c)
	}
	if iterErr := rows.Err(); iterErr != nil {
		return nil, fmt.Errorf("store: iterate fleet commands: %w", iterErr)
	}
	return out, nil
}

// AckFleetCommand atomically marks a pending fleet command owned by clusterID as acked or failed.
// Returns ErrNotFound if missing or owned by another cluster, and ErrConflict if already acknowledged.
func (s *SQLiteStore) AckFleetCommand(ctx context.Context, commandID, clusterID, status, resultMsg string) error {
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

	nowStr := formatSortableTime(time.Now().UTC())
	const updateQ = `
UPDATE fleet_commands
SET status = ?, result_message = ?, acked_at = ?
WHERE id = ? AND cluster_id = ? AND status = ?`
	res, err := s.db.ExecContext(ctx, updateQ, status, resultMsg, nowStr, commandID, clusterID, FleetCommandStatusPending)
	if err != nil {
		return fmt.Errorf("store: ack fleet command %q: %w", commandID, err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("store: ack fleet command rows affected %q: %w", commandID, err)
	}
	if affected > 0 {
		return nil
	}

	var exists int
	checkErr := s.db.QueryRowContext(ctx, `SELECT 1 FROM fleet_commands WHERE id = ? AND cluster_id = ?`, commandID, clusterID).Scan(&exists)
	if errors.Is(checkErr, sql.ErrNoRows) {
		return ErrNotFound
	}
	if checkErr != nil {
		return fmt.Errorf("store: check fleet command %q: %w", commandID, checkErr)
	}
	return ErrConflict
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

const sortableTimeLayout = "2006-01-02T15:04:05.000000000Z"

func formatTime(t time.Time) string {
	return t.UTC().Format(time.RFC3339Nano)
}

func formatSortableTime(t time.Time) string {
	return t.UTC().Format(sortableTimeLayout)
}

func formatNullTime(t *time.Time) sql.NullString {
	if t == nil || t.IsZero() {
		return sql.NullString{}
	}
	return sql.NullString{String: formatTime(*t), Valid: true}
}

func formatNullSortableTime(t *time.Time) sql.NullString {
	if t == nil || t.IsZero() {
		return sql.NullString{}
	}
	return sql.NullString{String: formatSortableTime(*t), Valid: true}
}

func parseTime(s string) (time.Time, error) {
	return time.Parse(time.RFC3339Nano, s)
}
