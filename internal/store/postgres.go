package store

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/klauspost/compress/zstd"
)

//go:embed migrations_pg/*.sql
var pgMigrationsFS embed.FS

const (
	// pgEventsChannel is the PostgreSQL LISTEN/NOTIFY channel used for
	// cross-replica live SSE event fan-out.
	pgEventsChannel = "faber_run_events"
	// pgMigrationLockID is a fixed advisory lock key preventing concurrent HA
	// replicas from racing while applying embedded schema migrations at startup.
	pgMigrationLockID int64 = 732189401
	// maxPGNotifyPayloadBytes keeps NOTIFY payloads safely under PostgreSQL's
	// 8000-byte limit; oversized events fall back to an ID-only fetch notification.
	maxPGNotifyPayloadBytes = 7500

	pgListenInitialBackoff = 200 * time.Millisecond
	pgListenMaxBackoff     = 10 * time.Second
)

// PostgresOptions configures the PostgreSQL pgx/v5 HA store driver.
type PostgresOptions struct {
	// DSN is a PostgreSQL connection URL or libpq keyword/value string.
	DSN string
	// MaxConns optionally limits the pgxpool maximum connections.
	MaxConns int32
	// MinConns optionally sets the pgxpool minimum connections.
	MinConns int32
	// Logger receives operational logs such as LISTEN/NOTIFY reconnect warnings.
	Logger *slog.Logger
}

type pgNotifyPayload struct {
	Origin string    `json:"o"`
	Event  *RunEvent `json:"e,omitempty"`
	ID     int64     `json:"id,omitempty"`
}

// PostgresStore implements Store on PostgreSQL via pgxpool with embedded SQL
// migrations, zstd-compressed BYTEA blobs and cross-replica SSE fan-out over
// PostgreSQL LISTEN/NOTIFY.
type PostgresStore struct {
	pool       *pgxpool.Pool
	encoder    *zstd.Encoder
	decoder    *zstd.Decoder
	hub        *MemoryEventBus
	instanceID string
	logger     *slog.Logger

	listenCancel context.CancelFunc
	listenWG     sync.WaitGroup
	closeOnce    sync.Once
	closeErr     error
}

var _ Store = (*PostgresStore)(nil)

// OpenPostgres connects to PostgreSQL, applies embedded SQL migrations under an
// advisory lock, establishes the LISTEN/NOTIFY event subscriber and returns a
// ready-to-use PostgresStore.
func OpenPostgres(ctx context.Context, opts PostgresOptions) (*PostgresStore, error) {
	if strings.TrimSpace(opts.DSN) == "" {
		return nil, errors.New("store: postgres DSN is required")
	}
	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}

	poolCfg, err := pgxpool.ParseConfig(opts.DSN)
	if err != nil {
		return nil, fmt.Errorf("store: parse postgres config (%s): %w", RedactDSN(opts.DSN), err)
	}
	if opts.MaxConns > 0 {
		poolCfg.MaxConns = opts.MaxConns
	}
	if opts.MinConns > 0 {
		poolCfg.MinConns = opts.MinConns
	}

	pool, err := pgxpool.NewWithConfig(ctx, poolCfg)
	if err != nil {
		return nil, fmt.Errorf("store: create postgres pool: %w", err)
	}

	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("store: ping postgres: %w", err)
	}

	if err := runPostgresMigrations(ctx, pool); err != nil {
		pool.Close()
		return nil, err
	}

	enc, err := zstd.NewWriter(nil)
	if err != nil {
		pool.Close()
		return nil, fmt.Errorf("store: create zstd encoder: %w", err)
	}
	dec, err := zstd.NewReader(nil)
	if err != nil {
		pool.Close()
		return nil, errors.Join(fmt.Errorf("store: create zstd decoder: %w", err), enc.Close())
	}

	listenConn, err := dialPGListener(ctx, pool.Config().ConnConfig)
	if err != nil {
		dec.Close()
		pool.Close()
		return nil, errors.Join(fmt.Errorf("store: start postgres event listener: %w", err), enc.Close())
	}

	listenCtx, listenCancel := context.WithCancel(context.WithoutCancel(ctx))
	st := &PostgresStore{
		pool:         pool,
		encoder:      enc,
		decoder:      dec,
		hub:          NewMemoryEventBus(),
		instanceID:   uuid.NewString(),
		logger:       logger,
		listenCancel: listenCancel,
	}

	st.listenWG.Add(1)
	go st.listenLoop(listenCtx, listenConn)

	return st, nil
}

func dialPGListener(ctx context.Context, baseCfg *pgx.ConnConfig) (*pgx.Conn, error) {
	conn, err := pgx.ConnectConfig(ctx, baseCfg.Copy())
	if err != nil {
		return nil, fmt.Errorf("connect listener: %w", err)
	}
	if _, err := conn.Exec(ctx, "LISTEN "+pgEventsChannel); err != nil {
		closeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		defer cancel()
		return nil, errors.Join(fmt.Errorf("listen %s: %w", pgEventsChannel, err), conn.Close(closeCtx))
	}
	return conn, nil
}

func runPostgresMigrations(ctx context.Context, pool *pgxpool.Pool) (err error) {
	conn, err := pool.Acquire(ctx)
	if err != nil {
		return fmt.Errorf("store: acquire migration connection: %w", err)
	}
	defer conn.Release()

	if _, err := conn.Exec(ctx, `SELECT pg_advisory_lock($1)`, pgMigrationLockID); err != nil {
		return fmt.Errorf("store: acquire postgres migration lock: %w", err)
	}
	defer func() {
		unlockCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if _, unlockErr := conn.Exec(unlockCtx, `SELECT pg_advisory_unlock($1)`, pgMigrationLockID); unlockErr != nil {
			err = errors.Join(err, fmt.Errorf("store: release postgres migration lock: %w", unlockErr))
		}
	}()

	const createTable = `
CREATE TABLE IF NOT EXISTS schema_migrations (
	version    INTEGER PRIMARY KEY,
	name       TEXT NOT NULL,
	applied_at TIMESTAMPTZ NOT NULL
)`
	if _, err := conn.Exec(ctx, createTable); err != nil {
		return fmt.Errorf("store: ensure postgres schema_migrations: %w", err)
	}

	entries, err := fs.ReadDir(pgMigrationsFS, "migrations_pg")
	if err != nil {
		return fmt.Errorf("store: read embedded postgres migrations: %w", err)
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
		err = conn.QueryRow(ctx, `SELECT 1 FROM schema_migrations WHERE version = $1`, version).Scan(&exists)
		if err == nil {
			continue
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("store: check postgres migration %d: %w", version, err)
		}

		sqlBytes, err := pgMigrationsFS.ReadFile("migrations_pg/" + entry.Name())
		if err != nil {
			return fmt.Errorf("store: read postgres migration %s: %w", entry.Name(), err)
		}

		tx, err := conn.Begin(ctx)
		if err != nil {
			return fmt.Errorf("store: begin postgres migration %d: %w", version, err)
		}
		if _, err := tx.Exec(ctx, string(sqlBytes)); err != nil {
			return errors.Join(fmt.Errorf("store: apply postgres migration %s: %w", entry.Name(), err), rollbackPG(ctx, tx))
		}
		if _, err := tx.Exec(
			ctx,
			`INSERT INTO schema_migrations (version, name, applied_at) VALUES ($1, $2, $3)`,
			version,
			entry.Name(),
			time.Now().UTC(),
		); err != nil {
			return errors.Join(fmt.Errorf("store: record postgres migration %s: %w", entry.Name(), err), rollbackPG(ctx, tx))
		}
		if err := tx.Commit(ctx); err != nil {
			return fmt.Errorf("store: commit postgres migration %s: %w", entry.Name(), err)
		}
	}
	return nil
}

func rollbackPG(ctx context.Context, tx pgx.Tx) error {
	rbCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := tx.Rollback(rbCtx); err != nil && !errors.Is(err, pgx.ErrTxClosed) {
		return err
	}
	return nil
}

// Ping verifies PostgreSQL connectivity.
func (s *PostgresStore) Ping(ctx context.Context) error {
	return s.pool.Ping(ctx)
}

// Close stops the background LISTEN/NOTIFY listener, closes live SSE
// subscriptions, releases zstd codecs and closes the PostgreSQL pool.
func (s *PostgresStore) Close() error {
	s.closeOnce.Do(func() {
		s.listenCancel()
		s.listenWG.Wait()
		s.hub.Close()
		if s.decoder != nil {
			s.decoder.Close()
		}
		var encErr error
		if s.encoder != nil {
			encErr = s.encoder.Close()
		}
		if s.pool != nil {
			s.pool.Close()
		}
		s.closeErr = encErr
	})
	return s.closeErr
}

// CreateRun inserts a new run record. Missing ID, StartedAt and UpdatedAt fields
// are populated automatically.
func (s *PostgresStore) CreateRun(ctx context.Context, run *Run) error {
	if run == nil {
		return errors.New("store: run is nil")
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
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
	trigger_source, phase, tier, dry_run, input_json, output_json,
	model_primary, model_verifier, steps,
	input_tokens, cached_tokens, output_tokens, reasoning_tokens, cost_usd,
	pr_url, pr_number, pr_branch, pr_commit_sha, pr_verified, pr_state,
	lesson, suggested_rule, error, started_at, finished_at, updated_at
) VALUES (
	$1, $2, $3, $4, $5, $6, $7, $8,
	$9, $10, $11, $12, $13, $14,
	$15, $16, $17,
	$18, $19, $20, $21, $22,
	$23, $24, $25, $26, $27, $28,
	$29, $30, $31, $32, $33, $34
)`
	_, err := s.pool.Exec(ctx, q,
		run.ID, run.Namespace, run.Name, run.PolicyName, run.RepoName, run.DedupeKey, run.TargetPath, run.RootCause,
		run.TriggerSource, run.Phase, run.Tier, run.DryRun, run.InputJSON, run.OutputJSON,
		run.ModelPrimary, run.ModelVerifier, run.Steps,
		run.InputTokens, run.CachedTokens, run.OutputTokens, run.ReasoningTokens, run.CostUSD,
		run.PRURL, run.PRNumber, run.PRBranch, run.PRCommitSHA, run.PRVerified, run.PRState,
		run.Lesson, run.SuggestedRule, run.Error, run.StartedAt, nullTimeUTC(run.FinishedAt), run.UpdatedAt,
	)
	if err != nil {
		return fmt.Errorf("store: create run %q: %w", run.ID, err)
	}
	return nil
}

// UpdateRun updates mutable fields on an existing run record.
func (s *PostgresStore) UpdateRun(ctx context.Context, run *Run) error {
	if run == nil || run.ID == "" {
		return errors.New("store: run id is required")
	}
	run.UpdatedAt = time.Now().UTC().Truncate(time.Microsecond)

	const q = `
UPDATE runs SET
	dedupe_key = $1,
	target_path = $2,
	root_cause = $3,
	phase = $4,
	tier = $5,
	dry_run = $6,
	input_json = $7,
	output_json = $8,
	model_primary = $9,
	model_verifier = $10,
	steps = $11,
	input_tokens = $12,
	cached_tokens = $13,
	output_tokens = $14,
	reasoning_tokens = $15,
	cost_usd = $16,
	pr_url = $17,
	pr_number = $18,
	pr_branch = $19,
	pr_commit_sha = $20,
	pr_verified = $21,
	pr_state = $22,
	lesson = $23,
	suggested_rule = $24,
	error = $25,
	finished_at = $26,
	updated_at = $27
WHERE id = $28`
	tag, err := s.pool.Exec(ctx, q,
		run.DedupeKey,
		run.TargetPath,
		run.RootCause,
		run.Phase,
		run.Tier,
		run.DryRun,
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
		run.PRVerified,
		run.PRState,
		run.Lesson,
		run.SuggestedRule,
		run.Error,
		nullTimeUTC(run.FinishedAt),
		run.UpdatedAt,
		run.ID,
	)
	if err != nil {
		return fmt.Errorf("store: update run %q: %w", run.ID, err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// GetRun retrieves a single run by ID.
func (s *PostgresStore) GetRun(ctx context.Context, id string) (*Run, error) {
	row := s.pool.QueryRow(ctx, `SELECT `+runSelectColumns+` FROM runs WHERE id = $1`, id)
	run, err := scanPGRun(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("store: get run %q: %w", id, err)
	}
	return run, nil
}

// GetRunByNamespacedName retrieves a single run by Kubernetes namespace and name.
func (s *PostgresStore) GetRunByNamespacedName(ctx context.Context, namespace, name string) (*Run, error) {
	row := s.pool.QueryRow(
		ctx,
		`SELECT `+runSelectColumns+` FROM runs WHERE namespace = $1 AND name = $2`,
		namespace,
		name,
	)
	run, err := scanPGRun(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("store: get run %s/%s: %w", namespace, name, err)
	}
	return run, nil
}

// ListRuns returns runs ordered by newest started_at first, matching filter.
func (s *PostgresStore) ListRuns(ctx context.Context, filter RunFilter) ([]Run, error) {
	var (
		clauses []string
		args    []any
	)
	addClause := func(col string, val any) {
		args = append(args, val)
		clauses = append(clauses, fmt.Sprintf("%s $%d", col, len(args)))
	}

	if len(filter.Namespaces) > 0 {
		placeholders := make([]string, 0, len(filter.Namespaces))
		for _, ns := range filter.Namespaces {
			if trimmed := strings.TrimSpace(ns); trimmed != "" {
				args = append(args, trimmed)
				placeholders = append(placeholders, fmt.Sprintf("$%d", len(args)))
			}
		}
		if len(placeholders) > 0 {
			clauses = append(clauses, "namespace IN ("+strings.Join(placeholders, ", ")+")")
		}
	}
	if filter.PolicyName != "" {
		addClause("policy_name =", filter.PolicyName)
	}
	if filter.Phase != "" {
		addClause("phase =", filter.Phase)
	}
	if filter.DedupeKey != "" {
		addClause("dedupe_key =", filter.DedupeKey)
	}
	if filter.PRState != "" {
		addClause("pr_state =", filter.PRState)
	}
	if filter.Tier != nil {
		addClause("tier =", *filter.Tier)
	}
	if filter.Since != nil {
		addClause("started_at >=", filter.Since.UTC())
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
	args = append(args, limit)
	fmt.Fprintf(&b, " LIMIT $%d", len(args))
	if filter.Offset > 0 {
		args = append(args, filter.Offset)
		fmt.Fprintf(&b, " OFFSET $%d", len(args))
	}

	rows, err := s.pool.Query(ctx, b.String(), args...)
	if err != nil {
		return nil, fmt.Errorf("store: list runs: %w", err)
	}
	defer rows.Close()

	var out []Run
	for rows.Next() {
		run, scanErr := scanPGRun(rows)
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
func (s *PostgresStore) ListRecentByDedupeKey(ctx context.Context, policyName, dedupeKey string, limit int) ([]RunHistoryRecord, error) {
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
WHERE policy_name = $1
  AND dedupe_key = $2
  AND finished_at IS NOT NULL
ORDER BY finished_at DESC, id DESC
LIMIT $3`

	rows, err := s.pool.Query(ctx, q, policyName, dedupeKey, limit)
	if err != nil {
		return nil, fmt.Errorf("store: list recent runs for %s/%s: %w", policyName, dedupeKey, err)
	}
	defer rows.Close()

	var out []RunHistoryRecord
	for rows.Next() {
		var (
			rec        RunHistoryRecord
			finishedAt time.Time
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
		rec.FinishedAt = finishedAt.UTC()
		out = append(out, rec)
	}
	if iterErr := rows.Err(); iterErr != nil {
		return nil, fmt.Errorf("store: iterate run history: %w", iterErr)
	}
	return out, nil
}

// AppendStep appends one chronological step to run_steps.
func (s *PostgresStore) AppendStep(ctx context.Context, step *RunStep) (err error) {
	if step == nil || step.RunID == "" {
		return errors.New("store: step run_id is required")
	}
	if step.ID == "" {
		step.ID = uuid.NewString()
	}
	if step.CreatedAt.IsZero() {
		step.CreatedAt = time.Now().UTC().Truncate(time.Microsecond)
	} else {
		step.CreatedAt = step.CreatedAt.UTC()
	}

	const insertQ = `
INSERT INTO run_steps (
	id, run_id, seq, kind, model, name, payload_json, truncated, raw_blob_id,
	duration_ms, input_tokens, cached_tokens, output_tokens, cost_usd, created_at
) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15)`

	if step.Seq > 0 {
		_, err = s.pool.Exec(ctx, insertQ,
			step.ID, step.RunID, step.Seq, string(step.Kind), step.Model, step.Name,
			step.PayloadJSON, step.Truncated, step.RawBlobID,
			step.DurationMs, step.InputTokens, step.CachedTokens, step.OutputTokens,
			step.CostUSD, step.CreatedAt,
		)
		if err != nil {
			return fmt.Errorf("store: append step for run %q: %w", step.RunID, err)
		}
		return nil
	}

	// Auto-allocate monotonic sequence per run inside a transaction using a
	// row-level lock on the parent run so concurrent appends never collide.
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("store: begin append step for run %q: %w", step.RunID, err)
	}
	defer func() {
		if rbErr := rollbackPG(ctx, tx); rbErr != nil {
			err = errors.Join(err, rbErr)
		}
	}()

	var lockedID string
	if lockErr := tx.QueryRow(ctx, `SELECT id FROM runs WHERE id = $1 FOR UPDATE`, step.RunID).Scan(&lockedID); lockErr != nil && !errors.Is(lockErr, pgx.ErrNoRows) {
		return fmt.Errorf("store: lock run %q for step seq: %w", step.RunID, lockErr)
	}

	var nextSeq int
	if seqErr := tx.QueryRow(ctx, `SELECT COALESCE(MAX(seq), 0) + 1 FROM run_steps WHERE run_id = $1`, step.RunID).Scan(&nextSeq); seqErr != nil {
		return fmt.Errorf("store: allocate next step seq for run %q: %w", step.RunID, seqErr)
	}
	step.Seq = nextSeq

	if _, execErr := tx.Exec(ctx, insertQ,
		step.ID, step.RunID, step.Seq, string(step.Kind), step.Model, step.Name,
		step.PayloadJSON, step.Truncated, step.RawBlobID,
		step.DurationMs, step.InputTokens, step.CachedTokens, step.OutputTokens,
		step.CostUSD, step.CreatedAt,
	); execErr != nil {
		return fmt.Errorf("store: append step for run %q: %w", step.RunID, execErr)
	}
	if commitErr := tx.Commit(ctx); commitErr != nil {
		return fmt.Errorf("store: commit step for run %q: %w", step.RunID, commitErr)
	}
	return nil
}

// ListSteps returns all steps for a run in sequence order.
func (s *PostgresStore) ListSteps(ctx context.Context, runID string) ([]RunStep, error) {
	const q = `
SELECT
	id, run_id, seq, kind, model, name, payload_json, truncated, raw_blob_id,
	duration_ms, input_tokens, cached_tokens, output_tokens, cost_usd, created_at
FROM run_steps
WHERE run_id = $1
ORDER BY seq ASC, id ASC`
	rows, err := s.pool.Query(ctx, q, runID)
	if err != nil {
		return nil, fmt.Errorf("store: list steps for run %q: %w", runID, err)
	}
	defer rows.Close()

	var out []RunStep
	for rows.Next() {
		var (
			st        RunStep
			kind      string
			createdAt time.Time
		)
		if scanErr := rows.Scan(
			&st.ID, &st.RunID, &st.Seq, &kind, &st.Model, &st.Name, &st.PayloadJSON,
			&st.Truncated, &st.RawBlobID, &st.DurationMs, &st.InputTokens, &st.CachedTokens,
			&st.OutputTokens, &st.CostUSD, &createdAt,
		); scanErr != nil {
			return nil, fmt.Errorf("store: scan step: %w", scanErr)
		}
		st.Kind = StepKind(kind)
		st.CreatedAt = createdAt.UTC()
		out = append(out, st)
	}
	if iterErr := rows.Err(); iterErr != nil {
		return nil, fmt.Errorf("store: iterate steps: %w", iterErr)
	}
	return out, nil
}

// PutArtifact compresses artifact.Body using zstd and stores it in artifacts.
func (s *PostgresStore) PutArtifact(ctx context.Context, artifact *Artifact) error {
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
		artifact.CreatedAt = time.Now().UTC().Truncate(time.Microsecond)
	} else {
		artifact.CreatedAt = artifact.CreatedAt.UTC()
	}
	artifact.SizeBytes = int64(len(artifact.Body))
	compressed := s.encoder.EncodeAll(artifact.Body, nil)

	const q = `
INSERT INTO artifacts (id, run_id, kind, content_type, size_bytes, body, created_at)
VALUES ($1, $2, $3, $4, $5, $6, $7)`
	_, err := s.pool.Exec(ctx, q,
		artifact.ID, artifact.RunID, string(artifact.Kind), artifact.ContentType,
		artifact.SizeBytes, compressed, artifact.CreatedAt,
	)
	if err != nil {
		return fmt.Errorf("store: put artifact %q: %w", artifact.ID, err)
	}
	return nil
}

// GetArtifact loads and zstd-decompresses an artifact by ID.
func (s *PostgresStore) GetArtifact(ctx context.Context, id string) (*Artifact, error) {
	const q = `
SELECT id, run_id, kind, content_type, size_bytes, body, created_at
FROM artifacts
WHERE id = $1`
	var (
		art        Artifact
		kind       string
		compressed []byte
		createdAt  time.Time
	)
	err := s.pool.QueryRow(ctx, q, id).Scan(
		&art.ID, &art.RunID, &kind, &art.ContentType, &art.SizeBytes, &compressed, &createdAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("store: get artifact %q: %w", id, err)
	}
	decoded, err := s.decoder.DecodeAll(compressed, nil)
	if err != nil {
		return nil, fmt.Errorf("store: decompress artifact %q: %w", id, err)
	}
	art.Kind = ArtifactKind(kind)
	art.Body = decoded
	art.CreatedAt = createdAt.UTC()
	return &art, nil
}

// ListArtifacts returns metadata for all artifacts attached to a run without
// decompressing their payloads.
func (s *PostgresStore) ListArtifacts(ctx context.Context, runID string) ([]ArtifactMeta, error) {
	const q = `
SELECT id, run_id, kind, content_type, size_bytes, created_at
FROM artifacts
WHERE run_id = $1
ORDER BY created_at ASC, id ASC`
	rows, err := s.pool.Query(ctx, q, runID)
	if err != nil {
		return nil, fmt.Errorf("store: list artifacts for run %q: %w", runID, err)
	}
	defer rows.Close()

	var out []ArtifactMeta
	for rows.Next() {
		var (
			meta      ArtifactMeta
			kind      string
			createdAt time.Time
		)
		if scanErr := rows.Scan(
			&meta.ID, &meta.RunID, &kind, &meta.ContentType, &meta.SizeBytes, &createdAt,
		); scanErr != nil {
			return nil, fmt.Errorf("store: scan artifact meta: %w", scanErr)
		}
		meta.Kind = ArtifactKind(kind)
		meta.CreatedAt = createdAt.UTC()
		out = append(out, meta)
	}
	if iterErr := rows.Err(); iterErr != nil {
		return nil, fmt.Errorf("store: iterate artifacts: %w", iterErr)
	}
	return out, nil
}

// SaveCheckpoint compresses cp.CheckpointBlob using zstd and stores a checkpoint row.
func (s *PostgresStore) SaveCheckpoint(ctx context.Context, cp *Checkpoint) error {
	if cp == nil || cp.RunID == "" {
		return errors.New("store: checkpoint run_id is required")
	}
	if cp.PolicyName == "" {
		return errors.New("store: checkpoint policy_name is required")
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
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
) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14)`
	_, err = s.pool.Exec(ctx, q,
		cp.RunID, cp.PolicyNamespace, cp.PolicyName, cp.RepoName, compressed,
		string(cp.Decision), cp.DecidedBy, nullTimeUTC(cp.DecidedAt),
		cp.Comment, approvalsJSON, cp.RequiredApprovals,
		cp.ExpiresAt, cp.CreatedAt, cp.UpdatedAt,
	)
	if err != nil {
		return fmt.Errorf("store: save checkpoint %q: %w", cp.RunID, err)
	}
	return nil
}

// GetCheckpoint loads and zstd-decompresses a checkpoint by run ID.
func (s *PostgresStore) GetCheckpoint(ctx context.Context, runID string) (*Checkpoint, error) {
	row := s.pool.QueryRow(ctx, `SELECT `+checkpointSelectColumns+` FROM run_checkpoints WHERE run_id = $1`, runID)
	cp, err := s.scanPGCheckpoint(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("store: get checkpoint %q: %w", runID, err)
	}
	return cp, nil
}

// DecideCheckpoint atomically transitions a checkpoint from pending to approved,
// rejected or expired. Returns ErrNotFound if missing and ErrConflict if already decided.
func (s *PostgresStore) DecideCheckpoint(
	ctx context.Context,
	runID string,
	decision ApprovalDecision,
	actor, comment string,
	decidedAt time.Time,
) (*Checkpoint, error) {
	if runID == "" {
		return nil, errors.New("store: checkpoint run_id is required")
	}
	switch decision {
	case ApprovalDecisionApproved, ApprovalDecisionRejected, ApprovalDecisionExpired:
	default:
		return nil, fmt.Errorf("store: invalid checkpoint decision %q", decision)
	}
	if decidedAt.IsZero() {
		decidedAt = time.Now().UTC().Truncate(time.Microsecond)
	} else {
		decidedAt = decidedAt.UTC()
	}

	const updateQ = `
UPDATE run_checkpoints
SET decision = $1, decided_by = $2, decided_at = $3, comment = $4, updated_at = $5
WHERE run_id = $6 AND decision = $7
RETURNING ` + checkpointSelectColumns

	cp, err := s.scanPGCheckpoint(s.pool.QueryRow(ctx, updateQ,
		string(decision), actor, decidedAt, comment, decidedAt,
		runID, string(ApprovalDecisionPending),
	))
	if err == nil {
		return cp, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("store: decide checkpoint %q: %w", runID, err)
	}

	var exists int
	checkErr := s.pool.QueryRow(ctx, `SELECT 1 FROM run_checkpoints WHERE run_id = $1`, runID).Scan(&exists)
	if errors.Is(checkErr, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if checkErr != nil {
		return nil, fmt.Errorf("store: check checkpoint existence %q: %w", runID, checkErr)
	}
	return nil, ErrConflict
}

// RecordApprovalVote atomically records an approval vote on a pending checkpoint.
// Duplicate votes from the same actor are rejected with ErrAlreadyVoted. Once the
// vote count reaches required, Decision transitions atomically to approved.
func (s *PostgresStore) RecordApprovalVote(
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
		vote.DecidedAt = time.Now().UTC().Truncate(time.Microsecond)
	} else {
		vote.DecidedAt = vote.DecidedAt.UTC()
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, false, fmt.Errorf("store: begin record approval vote %q: %w", runID, err)
	}
	defer func() {
		if rbErr := rollbackPG(ctx, tx); rbErr != nil {
			err = errors.Join(err, rbErr)
		}
	}()

	cp, err := s.scanPGCheckpoint(tx.QueryRow(ctx, `SELECT `+checkpointSelectColumns+` FROM run_checkpoints WHERE run_id = $1 FOR UPDATE`, runID))
	if errors.Is(err, pgx.ErrNoRows) {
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

	var updated *Checkpoint
	if completed {
		const completeQ = `
UPDATE run_checkpoints
SET decision = $1, decided_by = $2, decided_at = $3, comment = $4,
    approvals_json = $5, required_approvals = $6, updated_at = $7
WHERE run_id = $8 AND decision = $9
RETURNING ` + checkpointSelectColumns
		updated, err = s.scanPGCheckpoint(tx.QueryRow(ctx, completeQ,
			string(ApprovalDecisionApproved), vote.Actor, vote.DecidedAt, vote.Comment,
			approvalsJSON, effectiveRequired, vote.DecidedAt,
			runID, string(ApprovalDecisionPending),
		))
	} else {
		const voteQ = `
UPDATE run_checkpoints
SET approvals_json = $1, required_approvals = $2, updated_at = $3
WHERE run_id = $4 AND decision = $5
RETURNING ` + checkpointSelectColumns
		updated, err = s.scanPGCheckpoint(tx.QueryRow(ctx, voteQ,
			approvalsJSON, effectiveRequired, vote.DecidedAt,
			runID, string(ApprovalDecisionPending),
		))
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, false, ErrConflict
	}
	if err != nil {
		return nil, false, fmt.Errorf("store: update approval vote %q: %w", runID, err)
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, false, fmt.Errorf("store: commit approval vote %q: %w", runID, err)
	}
	return updated, completed, nil
}

// ListPendingApprovals returns all pending checkpoints, optionally filtered by policyName,
// ordered by soonest expires_at first.
func (s *PostgresStore) ListPendingApprovals(ctx context.Context, policyName string) ([]Checkpoint, error) {
	var (
		q    string
		args []any
	)
	if strings.TrimSpace(policyName) != "" {
		q = `SELECT ` + checkpointSelectColumns + ` FROM run_checkpoints WHERE decision = $1 AND policy_name = $2 ORDER BY expires_at ASC, created_at ASC, run_id ASC`
		args = []any{string(ApprovalDecisionPending), policyName}
	} else {
		q = `SELECT ` + checkpointSelectColumns + ` FROM run_checkpoints WHERE decision = $1 ORDER BY expires_at ASC, created_at ASC, run_id ASC`
		args = []any{string(ApprovalDecisionPending)}
	}
	rows, err := s.pool.Query(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("store: list pending approvals: %w", err)
	}
	defer rows.Close()

	var out []Checkpoint
	for rows.Next() {
		cp, scanErr := s.scanPGCheckpoint(rows)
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
func (s *PostgresStore) ExpirePendingCheckpoints(ctx context.Context, now time.Time) ([]Checkpoint, error) {
	if now.IsZero() {
		now = time.Now().UTC().Truncate(time.Microsecond)
	} else {
		now = now.UTC()
	}

	const expireComment = "approval timed out without human decision"
	const q = `
UPDATE run_checkpoints
SET decision = $1, decided_by = $2, decided_at = $3, comment = $4, updated_at = $5
WHERE run_id IN (
	SELECT run_id
	FROM run_checkpoints
	WHERE decision = $6 AND expires_at <= $7
	ORDER BY expires_at ASC, run_id ASC
	FOR UPDATE SKIP LOCKED
)
RETURNING ` + checkpointSelectColumns

	rows, err := s.pool.Query(ctx, q,
		string(ApprovalDecisionExpired), "system", now, expireComment, now,
		string(ApprovalDecisionPending), now,
	)
	if err != nil {
		return nil, fmt.Errorf("store: expire pending checkpoints: %w", err)
	}
	defer rows.Close()

	expired := make([]Checkpoint, 0)
	for rows.Next() {
		cp, scanErr := s.scanPGCheckpoint(rows)
		if scanErr != nil {
			return nil, fmt.Errorf("store: scan expired checkpoint: %w", scanErr)
		}
		expired = append(expired, *cp)
	}
	if iterErr := rows.Err(); iterErr != nil {
		return nil, fmt.Errorf("store: iterate expired checkpoints: %w", iterErr)
	}

	sort.Slice(expired, func(i, j int) bool {
		if !expired[i].ExpiresAt.Equal(expired[j].ExpiresAt) {
			return expired[i].ExpiresAt.Before(expired[j].ExpiresAt)
		}
		return expired[i].RunID < expired[j].RunID
	})
	return expired, nil
}

func (s *PostgresStore) scanPGCheckpoint(row rowScanner) (*Checkpoint, error) {
	var (
		cp            Checkpoint
		compressed    []byte
		decision      string
		decidedAt     *time.Time
		approvalsJSON string
		expiresAt     time.Time
		createdAt     time.Time
		updatedAt     time.Time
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
	if decidedAt != nil {
		t := decidedAt.UTC()
		cp.DecidedAt = &t
	}
	cp.ExpiresAt = expiresAt.UTC()
	cp.CreatedAt = createdAt.UTC()
	cp.UpdatedAt = updatedAt.UTC()
	return &cp, nil
}

// Publish appends event to run_events, notifies peer replicas over PostgreSQL
// LISTEN/NOTIFY, and fans out the event immediately to local live subscribers.
func (s *PostgresStore) Publish(ctx context.Context, event RunEvent) (out RunEvent, err error) {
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
		event.CreatedAt = time.Now().UTC().Truncate(time.Microsecond)
	} else {
		event.CreatedAt = event.CreatedAt.UTC()
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return RunEvent{}, fmt.Errorf("store: begin publish event for run %q: %w", event.RunID, err)
	}
	defer func() {
		if rbErr := rollbackPG(ctx, tx); rbErr != nil {
			err = errors.Join(err, rbErr)
		}
	}()

	const insertQ = `
INSERT INTO run_events (run_id, policy_name, type, payload_json, created_at)
VALUES ($1, $2, $3, $4, $5)
RETURNING id`
	if err := tx.QueryRow(ctx, insertQ,
		event.RunID, event.PolicyName, event.Type, event.PayloadJSON, event.CreatedAt,
	).Scan(&event.ID); err != nil {
		return RunEvent{}, fmt.Errorf("store: publish event for run %q: %w", event.RunID, err)
	}

	notifyBytes, err := json.Marshal(pgNotifyPayload{
		Origin: s.instanceID,
		Event:  &event,
	})
	if err != nil {
		return RunEvent{}, fmt.Errorf("store: marshal notify payload: %w", err)
	}
	if len(notifyBytes) > maxPGNotifyPayloadBytes {
		notifyBytes, err = json.Marshal(pgNotifyPayload{
			Origin: s.instanceID,
			ID:     event.ID,
		})
		if err != nil {
			return RunEvent{}, fmt.Errorf("store: marshal compact notify payload: %w", err)
		}
	}

	if _, err := tx.Exec(ctx, `SELECT pg_notify($1, $2)`, pgEventsChannel, string(notifyBytes)); err != nil {
		return RunEvent{}, fmt.Errorf("store: pg_notify event %d: %w", event.ID, err)
	}

	if err := tx.Commit(ctx); err != nil {
		return RunEvent{}, fmt.Errorf("store: commit publish event %d: %w", event.ID, err)
	}

	s.hub.Broadcast(event)
	return event, nil
}

// ListEvents returns persisted events matching filter in ascending ID order.
func (s *PostgresStore) ListEvents(ctx context.Context, filter EventFilter) ([]RunEvent, error) {
	var (
		clauses []string
		args    []any
	)
	if filter.RunID != "" {
		args = append(args, filter.RunID)
		clauses = append(clauses, fmt.Sprintf("run_id = $%d", len(args)))
	}
	if filter.PolicyName != "" {
		args = append(args, filter.PolicyName)
		clauses = append(clauses, fmt.Sprintf("policy_name = $%d", len(args)))
	}
	if filter.AfterID > 0 {
		args = append(args, filter.AfterID)
		clauses = append(clauses, fmt.Sprintf("id > $%d", len(args)))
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
	args = append(args, limit)
	fmt.Fprintf(&b, " LIMIT $%d", len(args))

	rows, err := s.pool.Query(ctx, b.String(), args...)
	if err != nil {
		return nil, fmt.Errorf("store: list events: %w", err)
	}
	defer rows.Close()

	var out []RunEvent
	for rows.Next() {
		var (
			ev        RunEvent
			createdAt time.Time
		)
		if scanErr := rows.Scan(&ev.ID, &ev.RunID, &ev.PolicyName, &ev.Type, &ev.PayloadJSON, &createdAt); scanErr != nil {
			return nil, fmt.Errorf("store: scan event: %w", scanErr)
		}
		ev.CreatedAt = createdAt.UTC()
		out = append(out, ev)
	}
	if iterErr := rows.Err(); iterErr != nil {
		return nil, fmt.Errorf("store: iterate events: %w", iterErr)
	}
	return out, nil
}

// Subscribe subscribes to live RunEvents matching filter, receiving both local
// publishes and remote replica events fanned out over PostgreSQL LISTEN/NOTIFY.
func (s *PostgresStore) Subscribe(ctx context.Context, filter EventFilter) (<-chan RunEvent, func()) {
	return s.hub.Subscribe(ctx, filter)
}

func (s *PostgresStore) listenLoop(ctx context.Context, initialConn *pgx.Conn) {
	defer s.listenWG.Done()

	conn := initialConn
	backoff := pgListenInitialBackoff

	closeConn := func(parentCtx context.Context, c *pgx.Conn) {
		if c == nil {
			return
		}
		closeCtx, cancel := context.WithTimeout(context.WithoutCancel(parentCtx), 2*time.Second)
		defer cancel()
		if err := c.Close(closeCtx); err != nil && parentCtx.Err() == nil {
			s.logger.Debug("close postgres listener connection failed", slog.Any("error", err))
		}
	}
	defer func() {
		closeConn(ctx, conn)
	}()

	for {
		if ctx.Err() != nil {
			return
		}
		if conn == nil {
			dialCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			nextConn, err := dialPGListener(dialCtx, s.pool.Config().ConnConfig)
			cancel()
			if err != nil {
				if ctx.Err() != nil {
					return
				}
				s.logger.Warn("postgres LISTEN reconnect failed",
					slog.String("channel", pgEventsChannel),
					slog.Duration("retry_in", backoff),
					slog.Any("error", err),
				)
				if !sleepContext(ctx, backoff) {
					return
				}
				backoff = min(backoff*2, pgListenMaxBackoff)
				continue
			}
			conn = nextConn
			backoff = pgListenInitialBackoff
		}

		notification, err := conn.WaitForNotification(ctx)
		if err != nil {
			closeConn(ctx, conn)
			conn = nil
			if ctx.Err() != nil {
				return
			}
			s.logger.Warn("postgres LISTEN connection dropped; reconnecting",
				slog.String("channel", pgEventsChannel),
				slog.Duration("retry_in", backoff),
				slog.Any("error", err),
			)
			if !sleepContext(ctx, backoff) {
				return
			}
			backoff = min(backoff*2, pgListenMaxBackoff)
			continue
		}

		if notification != nil {
			s.handleNotification(ctx, notification.Payload)
		}
	}
}

func (s *PostgresStore) handleNotification(ctx context.Context, payload string) {
	var msg pgNotifyPayload
	if err := json.Unmarshal([]byte(payload), &msg); err != nil {
		s.logger.Warn("ignore malformed postgres event notification", slog.Any("error", err))
		return
	}
	if msg.Origin != "" && msg.Origin == s.instanceID {
		return
	}
	if msg.Event != nil {
		ev := *msg.Event
		ev.CreatedAt = ev.CreatedAt.UTC()
		s.hub.Broadcast(ev)
		return
	}
	if msg.ID <= 0 {
		return
	}

	fetchCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var (
		ev        RunEvent
		createdAt time.Time
	)
	const q = `SELECT id, run_id, policy_name, type, payload_json, created_at FROM run_events WHERE id = $1`
	if err := s.pool.QueryRow(fetchCtx, q, msg.ID).Scan(
		&ev.ID, &ev.RunID, &ev.PolicyName, &ev.Type, &ev.PayloadJSON, &createdAt,
	); err != nil {
		if ctx.Err() == nil {
			s.logger.Warn("load notified run event failed", slog.Int64("event_id", msg.ID), slog.Any("error", err))
		}
		return
	}
	ev.CreatedAt = createdAt.UTC()
	s.hub.Broadcast(ev)
}

func sleepContext(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// GetOverviewStats aggregates active runs, 7d and 30d run volumes by phase,
// PR outcomes, total USD spend, prompt cache-hit ratio, diff policy denial
// counts and per-policy health summaries.
func (s *PostgresStore) GetOverviewStats(ctx context.Context, now time.Time) (*OverviewStats, error) {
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

	rows, err := s.pool.Query(ctx, runsQuery)
	if err != nil {
		return nil, fmt.Errorf("store: query runs for overview: %w", err)
	}
	defer rows.Close()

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
			prVerified      bool
			prState         string
			startedAt       time.Time
		)
		if scanErr := rows.Scan(
			&policyName, &repoName, &phase, &tier,
			&inputTokens, &cachedTokens, &outputTokens, &reasoningTokens, &costUSD,
			&prURL, &prNumber, &prVerified, &prState, &startedAt,
		); scanErr != nil {
			return nil, fmt.Errorf("store: scan overview run: %w", scanErr)
		}
		startedAt = startedAt.UTC()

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

func (s *PostgresStore) accumulatePolicyDenials(ctx context.Context, out *OverviewStats, policyMap map[string]*PolicySummary) error {
	const q = `
SELECT r.policy_name, rs.payload_json
FROM run_steps rs
INNER JOIN runs r ON r.id = rs.run_id
WHERE rs.kind = $1`

	rows, err := s.pool.Query(ctx, q, string(StepKindDiffGate))
	if err != nil {
		return fmt.Errorf("store: query diff_gate steps: %w", err)
	}
	defer rows.Close()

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
func (s *PostgresStore) SumCostSince(ctx context.Context, since time.Time) (float64, error) {
	var total float64
	if since.IsZero() {
		if err := s.pool.QueryRow(ctx, `SELECT COALESCE(SUM(cost_usd), 0) FROM runs`).Scan(&total); err != nil {
			return 0, fmt.Errorf("store: sum cost: %w", err)
		}
		return total, nil
	}
	cutoff := since.UTC()
	if err := s.pool.QueryRow(ctx, `SELECT COALESCE(SUM(cost_usd), 0) FROM runs WHERE started_at >= $1`, cutoff).Scan(&total); err != nil {
		return 0, fmt.Errorf("store: sum cost since %s: %w", cutoff.Format(time.RFC3339), err)
	}
	return total, nil
}

// SumCostSinceByNamespace returns the total estimated USD spend across runs in
// namespace started at or after since (or all runs in namespace when since is zero).
func (s *PostgresStore) SumCostSinceByNamespace(ctx context.Context, namespace string, since time.Time) (float64, error) {
	ns := strings.TrimSpace(namespace)
	if ns == "" {
		return 0, nil
	}
	var total float64
	if since.IsZero() {
		if err := s.pool.QueryRow(ctx, `SELECT COALESCE(SUM(cost_usd), 0) FROM runs WHERE namespace = $1`, ns).Scan(&total); err != nil {
			return 0, fmt.Errorf("store: sum namespace %q cost: %w", ns, err)
		}
		return total, nil
	}
	cutoff := since.UTC()
	if err := s.pool.QueryRow(ctx, `SELECT COALESCE(SUM(cost_usd), 0) FROM runs WHERE namespace = $1 AND started_at >= $2`, ns, cutoff).Scan(&total); err != nil {
		return 0, fmt.Errorf("store: sum namespace %q cost since %s: %w", ns, cutoff.Format(time.RFC3339), err)
	}
	return total, nil
}

// CountConsecutiveFailures counts trailing consecutive Failed runs or
// human-rejected Cancelled runs for policyName since the last Succeeded run.
// When since is non-zero, only runs with an effective timestamp at or after
// since are considered. It returns the streak length and the most recent
// failure timestamp (nil when count is zero).
func (s *PostgresStore) CountConsecutiveFailures(ctx context.Context, policyName string, since time.Time) (int, *time.Time, error) {
	if strings.TrimSpace(policyName) == "" {
		return 0, nil, nil
	}

	var sinceArg *time.Time
	if !since.IsZero() {
		u := since.UTC()
		sinceArg = &u
	}

	const q = `
SELECT
	r.phase, r.error, r.lesson,
	COALESCE(r.finished_at, r.started_at) AS effective_at,
	COALESCE(rc.decision, ''), COALESCE(rc.decided_by, '')
FROM runs r
LEFT JOIN run_checkpoints rc ON rc.run_id = r.id
WHERE r.policy_name = $1
  AND ($2::timestamptz IS NULL OR COALESCE(r.finished_at, r.started_at) >= $2)
ORDER BY COALESCE(r.finished_at, r.started_at) DESC, r.id DESC`

	rows, err := s.pool.Query(ctx, q, policyName, sinceArg)
	if err != nil {
		return 0, nil, fmt.Errorf("store: query consecutive failures for %q: %w", policyName, err)
	}
	defer rows.Close()

	var (
		count    int
		lastFail *time.Time
	)
	for rows.Next() {
		var (
			phase       string
			errMsg      string
			lesson      string
			effectiveAt time.Time
			cpDecision  string
			cpDecidedBy string
		)
		if scanErr := rows.Scan(&phase, &errMsg, &lesson, &effectiveAt, &cpDecision, &cpDecidedBy); scanErr != nil {
			return 0, nil, fmt.Errorf("store: scan consecutive failure row: %w", scanErr)
		}
		ts := effectiveAt.UTC()
		switch phase {
		case "Succeeded":
			return count, lastFail, nil
		case "Failed":
			count++
			if lastFail == nil {
				t := ts
				lastFail = &t
			}
		case "Cancelled":
			if isHumanRejectedCancellation(cpDecision, cpDecidedBy, lesson, errMsg) {
				count++
				if lastFail == nil {
					t := ts
					lastFail = &t
				}
			}
		}
	}
	if iterErr := rows.Err(); iterErr != nil {
		return 0, nil, fmt.Errorf("store: iterate consecutive failure rows: %w", iterErr)
	}
	return count, lastFail, nil
}

// PruneExpiredData deletes terminal runs older than olderThan and cascades
// their run_steps, artifacts, run_events and run_checkpoints rows.
func (s *PostgresStore) PruneExpiredData(ctx context.Context, olderThan time.Time) (stats PruneStats, err error) {
	cutoff := olderThan.UTC()

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return PruneStats{}, fmt.Errorf("store: begin prune expired data: %w", err)
	}
	defer func() {
		if rbErr := rollbackPG(ctx, tx); rbErr != nil {
			err = errors.Join(err, rbErr)
		}
	}()

	const selectQ = `
SELECT id
FROM runs
WHERE phase IN ('Succeeded', 'Failed', 'Skipped', 'Cancelled')
  AND COALESCE(finished_at, started_at) < $1
FOR UPDATE SKIP LOCKED`

	rows, err := tx.Query(ctx, selectQ, cutoff)
	if err != nil {
		return PruneStats{}, fmt.Errorf("store: query terminal runs for prune: %w", err)
	}
	var expiredIDs []string
	for rows.Next() {
		var id string
		if scanErr := rows.Scan(&id); scanErr != nil {
			rows.Close()
			return PruneStats{}, fmt.Errorf("store: scan prune candidate: %w", scanErr)
		}
		expiredIDs = append(expiredIDs, id)
	}
	if iterErr := rows.Err(); iterErr != nil {
		rows.Close()
		return PruneStats{}, fmt.Errorf("store: iterate prune candidates: %w", iterErr)
	}
	rows.Close()

	if len(expiredIDs) == 0 {
		if commitErr := tx.Commit(ctx); commitErr != nil {
			return PruneStats{}, fmt.Errorf("store: commit empty prune: %w", commitErr)
		}
		return PruneStats{}, nil
	}

	if err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM run_steps WHERE run_id = ANY($1)`, expiredIDs).Scan(&stats.StepsDeleted); err != nil {
		return PruneStats{}, fmt.Errorf("store: count expired run_steps: %w", err)
	}
	if err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM artifacts WHERE run_id = ANY($1)`, expiredIDs).Scan(&stats.ArtifactsDeleted); err != nil {
		return PruneStats{}, fmt.Errorf("store: count expired artifacts: %w", err)
	}
	if err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM run_events WHERE run_id = ANY($1)`, expiredIDs).Scan(&stats.EventsDeleted); err != nil {
		return PruneStats{}, fmt.Errorf("store: count expired run_events: %w", err)
	}
	if err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM run_checkpoints WHERE run_id = ANY($1)`, expiredIDs).Scan(&stats.CheckpointsDeleted); err != nil {
		return PruneStats{}, fmt.Errorf("store: count expired run_checkpoints: %w", err)
	}

	tag, err := tx.Exec(ctx, `DELETE FROM runs WHERE id = ANY($1)`, expiredIDs)
	if err != nil {
		return PruneStats{}, fmt.Errorf("store: delete expired runs: %w", err)
	}
	stats.RunsDeleted = tag.RowsAffected()

	if err := tx.Commit(ctx); err != nil {
		return PruneStats{}, fmt.Errorf("store: commit prune expired data: %w", err)
	}
	return stats, nil
}

// Compact is a no-op on PostgreSQL where autovacuum manages storage reclamation.
func (s *PostgresStore) Compact(_ context.Context) error {
	return nil
}

// GetTriggerCursor returns the persisted cursor for key, or (nil, nil) if not found.
func (s *PostgresStore) GetTriggerCursor(ctx context.Context, key string) (*TriggerCursor, error) {
	k := strings.TrimSpace(key)
	if k == "" {
		return nil, errors.New("store: trigger cursor key is required")
	}

	const q = `SELECT key, cursor, etag, updated_at FROM trigger_cursors WHERE key = $1`
	var (
		cur       TriggerCursor
		updatedAt time.Time
	)
	err := s.pool.QueryRow(ctx, q, k).Scan(&cur.Key, &cur.Cursor, &cur.ETag, &updatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("store: get trigger cursor %q: %w", k, err)
	}
	cur.UpdatedAt = updatedAt.UTC()
	return &cur, nil
}

// UpsertTriggerCursor inserts or updates persistent polling cursor and ETag state.
func (s *PostgresStore) UpsertTriggerCursor(ctx context.Context, cur TriggerCursor) error {
	k := strings.TrimSpace(cur.Key)
	if k == "" {
		return errors.New("store: trigger cursor key is required")
	}
	updatedAt := cur.UpdatedAt
	if updatedAt.IsZero() {
		updatedAt = time.Now().UTC().Truncate(time.Microsecond)
	} else {
		updatedAt = updatedAt.UTC()
	}

	const q = `
INSERT INTO trigger_cursors (key, cursor, etag, updated_at)
VALUES ($1, $2, $3, $4)
ON CONFLICT (key) DO UPDATE SET
	cursor = EXCLUDED.cursor,
	etag = EXCLUDED.etag,
	updated_at = EXCLUDED.updated_at`
	if _, err := s.pool.Exec(ctx, q, k, cur.Cursor, cur.ETag, updatedAt); err != nil {
		return fmt.Errorf("store: upsert trigger cursor %q: %w", k, err)
	}
	return nil
}

// GetSystemPauseState returns the persisted global kill switch state.
// When no state has been recorded yet, it returns an unpaused zero state.
func (s *PostgresStore) GetSystemPauseState(ctx context.Context) (SystemPauseState, error) {
	const q = `SELECT paused, reason, actor, origin, updated_at FROM system_pause_state WHERE id = 1`
	var (
		state     SystemPauseState
		updatedAt time.Time
	)
	err := s.pool.QueryRow(ctx, q).Scan(&state.Paused, &state.Reason, &state.Actor, &state.Origin, &updatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return SystemPauseState{}, nil
	}
	if err != nil {
		return SystemPauseState{}, fmt.Errorf("store: get system pause state: %w", err)
	}
	state.UpdatedAt = updatedAt.UTC()
	return state, nil
}

// SetSystemPauseState persists the global kill switch state atomically.
func (s *PostgresStore) SetSystemPauseState(ctx context.Context, state SystemPauseState) error {
	updatedAt := state.UpdatedAt
	if updatedAt.IsZero() {
		updatedAt = time.Now().UTC().Truncate(time.Microsecond)
	} else {
		updatedAt = updatedAt.UTC()
	}

	const q = `
INSERT INTO system_pause_state (id, paused, reason, actor, origin, updated_at)
VALUES (1, $1, $2, $3, $4, $5)
ON CONFLICT (id) DO UPDATE SET
	paused = EXCLUDED.paused,
	reason = EXCLUDED.reason,
	actor = EXCLUDED.actor,
	origin = EXCLUDED.origin,
	updated_at = EXCLUDED.updated_at`
	if _, err := s.pool.Exec(ctx, q, state.Paused, state.Reason, state.Actor, state.Origin, updatedAt); err != nil {
		return fmt.Errorf("store: set system pause state: %w", err)
	}
	return nil
}

// GetShadowScorecard aggregates shadow-mode run counts, proposed actions and USD spend
// since the given timestamp, optionally restricted to namespaces.
func (s *PostgresStore) GetShadowScorecard(ctx context.Context, since time.Time, namespaces []string) (ShadowScorecard, error) {
	nsFilter := normalizeNamespaceFilter(namespaces)
	var (
		clauses []string
		args    []any
		argIdx  = 1
	)
	if !since.IsZero() {
		clauses = append(clauses, fmt.Sprintf("started_at >= $%d", argIdx))
		args = append(args, since.UTC())
		argIdx++
	}
	if len(nsFilter) > 0 {
		clauses = append(clauses, fmt.Sprintf("namespace = ANY($%d)", argIdx))
		args = append(args, nsFilter)
	}

	var b strings.Builder
	b.WriteString(`SELECT id, namespace, policy_name, dry_run, output_json, cost_usd, steps, pr_verified, pr_state, started_at, finished_at FROM runs`)
	if len(clauses) > 0 {
		b.WriteString(` WHERE `)
		b.WriteString(strings.Join(clauses, " AND "))
	}

	rows, err := s.pool.Query(ctx, b.String(), args...)
	if err != nil {
		return ShadowScorecard{}, fmt.Errorf("store: query shadow scorecard runs: %w", err)
	}
	defer rows.Close()

	matchedRows := make([]shadowRunRow, 0)
	runIDs := make([]string, 0)
	for rows.Next() {
		var r shadowRunRow
		if scanErr := rows.Scan(
			&r.ID, &r.Namespace, &r.PolicyName, &r.DryRun, &r.OutputJSON,
			&r.CostUSD, &r.Steps, &r.PRVerified, &r.PRState, &r.StartedAt, &r.FinishedAt,
		); scanErr != nil {
			return ShadowScorecard{}, fmt.Errorf("store: scan shadow scorecard run: %w", scanErr)
		}
		matchedRows = append(matchedRows, r)
		runIDs = append(runIDs, r.ID)
	}
	if iterErr := rows.Err(); iterErr != nil {
		return ShadowScorecard{}, fmt.Errorf("store: iterate shadow scorecard runs: %w", iterErr)
	}

	stepShadowCounts := make(map[string]int)
	preCheckSkipped := make(map[string]bool)
	if len(runIDs) > 0 {
		stepRows, stepErr := s.pool.Query(ctx,
			`SELECT run_id, kind, name, payload_json FROM run_steps WHERE kind = ANY($1) AND run_id = ANY($2)`,
			[]string{string(StepKindAction), string(StepKindPreCheck)}, runIDs,
		)
		if stepErr != nil {
			return ShadowScorecard{}, fmt.Errorf("store: query shadow scorecard steps: %w", stepErr)
		}
		defer stepRows.Close()
		for stepRows.Next() {
			var runID, kind, name, payloadJSON string
			if scanErr := stepRows.Scan(&runID, &kind, &name, &payloadJSON); scanErr != nil {
				return ShadowScorecard{}, fmt.Errorf("store: scan shadow scorecard step: %w", scanErr)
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
func (s *PostgresStore) RecordLearningSignal(ctx context.Context, sig *LearningSignal) (bool, error) {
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
		sig.CreatedAt = time.Now().UTC().Truncate(time.Microsecond)
	} else {
		sig.CreatedAt = sig.CreatedAt.UTC()
	}

	const q = `
INSERT INTO learning_signals (
	id, repo_namespace, repo_name, policy_name, run_id, source, pr_number,
	actor, summary, rule_candidate, fingerprint, created_at, consumed_by_proposal_id
) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13)
ON CONFLICT (fingerprint) DO NOTHING`
	tag, err := s.pool.Exec(ctx, q,
		sig.ID, sig.RepoNamespace, sig.RepoName, sig.PolicyName, sig.RunID, sig.Source, sig.PRNumber,
		sig.Actor, sig.Summary, sig.RuleCandidate, sig.Fingerprint, sig.CreatedAt, sig.ConsumedByProposalID,
	)
	if err != nil {
		return false, fmt.Errorf("store: record learning signal %q: %w", sig.Fingerprint, err)
	}
	return tag.RowsAffected() > 0, nil
}

// ListLearningSignals returns persisted learning signals matching filter, ordered newest first.
func (s *PostgresStore) ListLearningSignals(ctx context.Context, filter LearningSignalFilter) ([]LearningSignal, error) {
	var (
		clauses []string
		args    []any
		argIdx  = 1
	)
	if filter.RepoNamespace != "" {
		clauses = append(clauses, fmt.Sprintf("repo_namespace = $%d", argIdx))
		args = append(args, filter.RepoNamespace)
		argIdx++
	}
	if filter.RepoName != "" {
		clauses = append(clauses, fmt.Sprintf("repo_name = $%d", argIdx))
		args = append(args, filter.RepoName)
		argIdx++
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
	fmt.Fprintf(&b, ` ORDER BY created_at DESC, id DESC LIMIT $%d`, argIdx)

	limit := filter.Limit
	if limit <= 0 {
		limit = defaultLearningListLimit
	}
	args = append(args, limit)

	rows, err := s.pool.Query(ctx, b.String(), args...)
	if err != nil {
		return nil, fmt.Errorf("store: list learning signals: %w", err)
	}
	defer rows.Close()

	out := make([]LearningSignal, 0)
	for rows.Next() {
		var (
			sig       LearningSignal
			createdAt time.Time
		)
		if scanErr := rows.Scan(
			&sig.ID, &sig.RepoNamespace, &sig.RepoName, &sig.PolicyName, &sig.RunID,
			&sig.Source, &sig.PRNumber, &sig.Actor, &sig.Summary, &sig.RuleCandidate,
			&sig.Fingerprint, &createdAt, &sig.ConsumedByProposalID,
		); scanErr != nil {
			return nil, fmt.Errorf("store: scan learning signal: %w", scanErr)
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
func (s *PostgresStore) MarkSignalsConsumed(ctx context.Context, signalIDs []string, proposalID string) error {
	cleanIDs := dedupeNonEmptyStrings(signalIDs)
	if len(cleanIDs) == 0 {
		return nil
	}
	pid := strings.TrimSpace(proposalID)
	if pid == "" {
		return errors.New("store: learning proposal id is required")
	}

	const q = `
UPDATE learning_signals
SET consumed_by_proposal_id = $1
WHERE id = ANY($2) AND (consumed_by_proposal_id = '' OR consumed_by_proposal_id = $1)`
	if _, err := s.pool.Exec(ctx, q, pid, cleanIDs); err != nil {
		return fmt.Errorf("store: mark learning signals consumed for proposal %q: %w", pid, err)
	}
	return nil
}

// CreateLearningProposal persists a new synthesized learning proposal.
func (s *PostgresStore) CreateLearningProposal(ctx context.Context, prop *LearningProposal) error {
	if prop == nil {
		return errors.New("store: learning proposal is nil")
	}
	if strings.TrimSpace(prop.ID) == "" {
		prop.ID = uuid.NewString()
	}
	if strings.TrimSpace(prop.Status) == "" {
		prop.Status = LearningProposalStatusPending
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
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
) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)`
	if _, err := s.pool.Exec(ctx, q,
		prop.ID, prop.RepoNamespace, prop.RepoName, prop.RulesFile, prop.RulesMarkdown,
		signalIDsJSON, prop.PRNumber, prop.PRURL, prop.Status,
		prop.CreatedAt, prop.UpdatedAt,
	); err != nil {
		return fmt.Errorf("store: create learning proposal %q: %w", prop.ID, err)
	}
	return nil
}

// ListLearningProposals returns persisted learning proposals matching filter, ordered newest first.
func (s *PostgresStore) ListLearningProposals(ctx context.Context, filter LearningProposalFilter) ([]LearningProposal, error) {
	var (
		clauses []string
		args    []any
		argIdx  = 1
	)
	if filter.RepoNamespace != "" {
		clauses = append(clauses, fmt.Sprintf("repo_namespace = $%d", argIdx))
		args = append(args, filter.RepoNamespace)
		argIdx++
	}
	if filter.RepoName != "" {
		clauses = append(clauses, fmt.Sprintf("repo_name = $%d", argIdx))
		args = append(args, filter.RepoName)
		argIdx++
	}
	if filter.Status != "" {
		clauses = append(clauses, fmt.Sprintf("status = $%d", argIdx))
		args = append(args, filter.Status)
		argIdx++
	}

	var b strings.Builder
	b.WriteString(`SELECT id, repo_namespace, repo_name, rules_file, rules_markdown, signal_ids_json, pr_number, pr_url, status, created_at, updated_at FROM learning_proposals`)
	if len(clauses) > 0 {
		b.WriteString(` WHERE `)
		b.WriteString(strings.Join(clauses, ` AND `))
	}
	fmt.Fprintf(&b, ` ORDER BY created_at DESC, id DESC LIMIT $%d`, argIdx)

	limit := filter.Limit
	if limit <= 0 {
		limit = defaultLearningListLimit
	}
	args = append(args, limit)

	rows, err := s.pool.Query(ctx, b.String(), args...)
	if err != nil {
		return nil, fmt.Errorf("store: list learning proposals: %w", err)
	}
	defer rows.Close()

	out := make([]LearningProposal, 0)
	for rows.Next() {
		var (
			prop          LearningProposal
			signalIDsJSON string
			createdAt     time.Time
			updatedAt     time.Time
		)
		if scanErr := rows.Scan(
			&prop.ID, &prop.RepoNamespace, &prop.RepoName, &prop.RulesFile, &prop.RulesMarkdown,
			&signalIDsJSON, &prop.PRNumber, &prop.PRURL, &prop.Status, &createdAt, &updatedAt,
		); scanErr != nil {
			return nil, fmt.Errorf("store: scan learning proposal: %w", scanErr)
		}
		signalIDs, unmarshalErr := unmarshalSignalIDs(signalIDsJSON)
		if unmarshalErr != nil {
			return nil, unmarshalErr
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
func (s *PostgresStore) UpdateLearningProposal(ctx context.Context, proposalID, status string, prNumber int, prURL string) error {
	pid := strings.TrimSpace(proposalID)
	if pid == "" {
		return errors.New("store: learning proposal id is required")
	}
	status = strings.TrimSpace(status)
	prURL = strings.TrimSpace(prURL)
	now := time.Now().UTC().Truncate(time.Microsecond)

	const q = `
UPDATE learning_proposals
SET status = CASE WHEN $1 <> '' THEN $1 ELSE status END,
    pr_number = CASE WHEN $2 > 0 THEN $2 ELSE pr_number END,
    pr_url = CASE WHEN $3 <> '' THEN $3 ELSE pr_url END,
    updated_at = $4
WHERE id = $5`
	tag, err := s.pool.Exec(ctx, q, status, prNumber, prURL, now, pid)
	if err != nil {
		return fmt.Errorf("store: update learning proposal %q: %w", pid, err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// LastLearningProposalTime returns the creation timestamp of the most recent proposal
// for the given repository, or (nil, nil) when none exist.
func (s *PostgresStore) LastLearningProposalTime(ctx context.Context, repoNamespace, repoName string) (*time.Time, error) {
	const q = `
SELECT created_at
FROM learning_proposals
WHERE repo_namespace = $1 AND repo_name = $2
ORDER BY created_at DESC, id DESC
LIMIT 1`
	var createdAt time.Time
	err := s.pool.QueryRow(ctx, q, repoNamespace, repoName).Scan(&createdAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("store: last learning proposal time for %s/%s: %w", repoNamespace, repoName, err)
	}
	u := createdAt.UTC()
	return &u, nil
}

// UpsertFleetCluster inserts or updates a federated spoke cluster heartbeat record.
func (s *PostgresStore) UpsertFleetCluster(ctx context.Context, cluster *FleetCluster) error {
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
	now := time.Now().UTC().Truncate(time.Microsecond)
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
) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
ON CONFLICT (cluster_id) DO UPDATE SET
	display_name = CASE WHEN EXCLUDED.display_name <> '' THEN EXCLUDED.display_name ELSE fleet_clusters.display_name END,
	region = CASE WHEN EXCLUDED.region <> '' THEN EXCLUDED.region ELSE fleet_clusters.region END,
	version = CASE WHEN EXCLUDED.version <> '' THEN EXCLUDED.version ELSE fleet_clusters.version END,
	status = EXCLUDED.status,
	summary_json = EXCLUDED.summary_json,
	last_heartbeat_at = EXCLUDED.last_heartbeat_at,
	updated_at = EXCLUDED.updated_at`
	if _, err := s.pool.Exec(ctx, q,
		cluster.ClusterID, cluster.DisplayName, cluster.Region, cluster.Version,
		cluster.Status, cluster.SummaryJSON,
		cluster.LastHeartbeatAt, cluster.CreatedAt, cluster.UpdatedAt,
	); err != nil {
		return fmt.Errorf("store: upsert fleet cluster %q: %w", cluster.ClusterID, err)
	}
	return nil
}

// ListFleetClusters returns all registered federated spoke clusters ordered by cluster_id.
func (s *PostgresStore) ListFleetClusters(ctx context.Context) ([]FleetCluster, error) {
	const q = `
SELECT cluster_id, display_name, region, version, status, summary_json,
       last_heartbeat_at, created_at, updated_at
FROM fleet_clusters
ORDER BY cluster_id ASC`
	rows, err := s.pool.Query(ctx, q)
	if err != nil {
		return nil, fmt.Errorf("store: list fleet clusters: %w", err)
	}
	defer rows.Close()

	out := make([]FleetCluster, 0)
	for rows.Next() {
		var (
			c         FleetCluster
			hb        time.Time
			createdAt time.Time
			updatedAt time.Time
		)
		if scanErr := rows.Scan(
			&c.ClusterID, &c.DisplayName, &c.Region, &c.Version, &c.Status,
			&c.SummaryJSON, &hb, &createdAt, &updatedAt,
		); scanErr != nil {
			return nil, fmt.Errorf("store: scan fleet cluster: %w", scanErr)
		}
		c.LastHeartbeatAt = hb.UTC()
		c.CreatedAt = createdAt.UTC()
		c.UpdatedAt = updatedAt.UTC()
		out = append(out, c)
	}
	if iterErr := rows.Err(); iterErr != nil {
		return nil, fmt.Errorf("store: iterate fleet clusters: %w", iterErr)
	}
	return out, nil
}

// UpsertFleetRunSummaries atomically upserts a batch of rolled-up run summaries for clusterID.
func (s *PostgresStore) UpsertFleetRunSummaries(ctx context.Context, clusterID string, runs []FleetRunSummary) (err error) {
	clusterID = strings.TrimSpace(clusterID)
	if clusterID == "" {
		return errors.New("store: fleet cluster_id is required")
	}
	if len(runs) == 0 {
		return nil
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("store: begin upsert fleet runs for %q: %w", clusterID, err)
	}
	defer func() {
		if rbErr := rollbackPG(ctx, tx); rbErr != nil {
			err = errors.Join(err, rbErr)
		}
	}()

	const q = `
INSERT INTO fleet_run_summaries (
	cluster_id, run_id, namespace, policy_name, phase, tier, cost_usd,
	pr_url, approval_state, summary_json, started_at, updated_at
) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)
ON CONFLICT (cluster_id, run_id) DO UPDATE SET
	namespace = EXCLUDED.namespace,
	policy_name = EXCLUDED.policy_name,
	phase = EXCLUDED.phase,
	tier = EXCLUDED.tier,
	cost_usd = EXCLUDED.cost_usd,
	pr_url = EXCLUDED.pr_url,
	approval_state = EXCLUDED.approval_state,
	summary_json = EXCLUDED.summary_json,
	started_at = EXCLUDED.started_at,
	updated_at = EXCLUDED.updated_at`

	now := time.Now().UTC().Truncate(time.Microsecond)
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
		if _, execErr := tx.Exec(ctx, q,
			clusterID, runID, r.Namespace, r.PolicyName, r.Phase, r.Tier, r.CostUSD,
			r.PRURL, r.ApprovalState, normalizeJSONObject(r.SummaryJSON),
			startedAt, updatedAt,
		); execErr != nil {
			return fmt.Errorf("store: upsert fleet run summary %s/%s: %w", clusterID, runID, execErr)
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("store: commit upsert fleet runs for %q: %w", clusterID, err)
	}
	return nil
}

// ListFleetRuns returns rolled-up run summaries matching filter, ordered newest first.
func (s *PostgresStore) ListFleetRuns(ctx context.Context, filter FleetRunFilter) ([]FleetRunSummary, error) {
	var (
		clauses []string
		args    []any
		argIdx  = 1
	)
	if cid := strings.TrimSpace(filter.ClusterID); cid != "" {
		clauses = append(clauses, fmt.Sprintf("cluster_id = $%d", argIdx))
		args = append(args, cid)
		argIdx++
	}
	if phase := strings.TrimSpace(filter.Phase); phase != "" {
		clauses = append(clauses, fmt.Sprintf("phase = $%d", argIdx))
		args = append(args, phase)
		argIdx++
	}
	if approvalState := strings.TrimSpace(filter.ApprovalState); approvalState != "" {
		clauses = append(clauses, fmt.Sprintf("approval_state = $%d", argIdx))
		args = append(args, approvalState)
		argIdx++
	}

	var b strings.Builder
	b.WriteString(`SELECT cluster_id, run_id, namespace, policy_name, phase, tier, cost_usd, pr_url, approval_state, summary_json, started_at, updated_at FROM fleet_run_summaries`)
	if len(clauses) > 0 {
		b.WriteString(` WHERE `)
		b.WriteString(strings.Join(clauses, ` AND `))
	}
	fmt.Fprintf(&b, ` ORDER BY started_at DESC, updated_at DESC, run_id DESC LIMIT $%d`, argIdx)

	limit := filter.Limit
	if limit <= 0 {
		limit = defaultFleetRunLimit
	}
	args = append(args, limit)

	rows, err := s.pool.Query(ctx, b.String(), args...)
	if err != nil {
		return nil, fmt.Errorf("store: list fleet runs: %w", err)
	}
	defer rows.Close()

	out := make([]FleetRunSummary, 0)
	for rows.Next() {
		var (
			r         FleetRunSummary
			startedAt time.Time
			updatedAt time.Time
		)
		if scanErr := rows.Scan(
			&r.ClusterID, &r.RunID, &r.Namespace, &r.PolicyName, &r.Phase, &r.Tier,
			&r.CostUSD, &r.PRURL, &r.ApprovalState, &r.SummaryJSON, &startedAt, &updatedAt,
		); scanErr != nil {
			return nil, fmt.Errorf("store: scan fleet run summary: %w", scanErr)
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
func (s *PostgresStore) EnqueueFleetCommand(ctx context.Context, cmd *FleetCommand) error {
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
		cmd.CreatedAt = time.Now().UTC().Truncate(time.Microsecond)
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
) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)`
	if _, err := s.pool.Exec(ctx, q,
		cmd.ID, cmd.ClusterID, cmd.RunID, cmd.Action, cmd.Actor, cmd.GroupsJSON,
		cmd.Comment, cmd.Reason, cmd.Status, cmd.ResultMessage,
		cmd.CreatedAt, nullTimeUTC(cmd.AckedAt),
	); err != nil {
		return fmt.Errorf("store: enqueue fleet command %q: %w", cmd.ID, err)
	}
	return nil
}

// ListPendingFleetCommands returns pending commands for clusterID in FIFO order.
func (s *PostgresStore) ListPendingFleetCommands(ctx context.Context, clusterID string, limit int) ([]FleetCommand, error) {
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
WHERE cluster_id = $1 AND status = $2
ORDER BY created_at ASC, id ASC
LIMIT $3`
	rows, err := s.pool.Query(ctx, q, clusterID, FleetCommandStatusPending, limit)
	if err != nil {
		return nil, fmt.Errorf("store: list pending fleet commands for %q: %w", clusterID, err)
	}
	defer rows.Close()

	out := make([]FleetCommand, 0)
	for rows.Next() {
		var (
			c         FleetCommand
			createdAt time.Time
			ackedAt   *time.Time
		)
		if scanErr := rows.Scan(
			&c.ID, &c.ClusterID, &c.RunID, &c.Action, &c.Actor, &c.GroupsJSON,
			&c.Comment, &c.Reason, &c.Status, &c.ResultMessage, &createdAt, &ackedAt,
		); scanErr != nil {
			return nil, fmt.Errorf("store: scan fleet command: %w", scanErr)
		}
		c.CreatedAt = createdAt.UTC()
		if ackedAt != nil {
			u := ackedAt.UTC()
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
func (s *PostgresStore) AckFleetCommand(ctx context.Context, commandID, clusterID, status, resultMsg string) error {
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

	now := time.Now().UTC().Truncate(time.Microsecond)
	const updateQ = `
UPDATE fleet_commands
SET status = $1, result_message = $2, acked_at = $3
WHERE id = $4 AND cluster_id = $5 AND status = $6`
	tag, err := s.pool.Exec(ctx, updateQ, status, resultMsg, now, commandID, clusterID, FleetCommandStatusPending)
	if err != nil {
		return fmt.Errorf("store: ack fleet command %q: %w", commandID, err)
	}
	if tag.RowsAffected() > 0 {
		return nil
	}

	var exists int
	checkErr := s.pool.QueryRow(ctx, `SELECT 1 FROM fleet_commands WHERE id = $1 AND cluster_id = $2`, commandID, clusterID).Scan(&exists)
	if errors.Is(checkErr, pgx.ErrNoRows) {
		return ErrNotFound
	}
	if checkErr != nil {
		return fmt.Errorf("store: check fleet command %q: %w", commandID, checkErr)
	}
	return ErrConflict
}

func scanPGRun(row rowScanner) (*Run, error) {
	var (
		r          Run
		startedAt  time.Time
		finishedAt *time.Time
		updatedAt  time.Time
	)
	err := row.Scan(
		&r.ID, &r.Namespace, &r.Name, &r.PolicyName, &r.RepoName, &r.DedupeKey, &r.TargetPath, &r.RootCause,
		&r.TriggerSource, &r.Phase, &r.Tier, &r.DryRun, &r.InputJSON, &r.OutputJSON,
		&r.ModelPrimary, &r.ModelVerifier, &r.Steps,
		&r.InputTokens, &r.CachedTokens, &r.OutputTokens, &r.ReasoningTokens, &r.CostUSD,
		&r.PRURL, &r.PRNumber, &r.PRBranch, &r.PRCommitSHA, &r.PRVerified, &r.PRState,
		&r.Lesson, &r.SuggestedRule, &r.Error, &startedAt, &finishedAt, &updatedAt,
	)
	if err != nil {
		return nil, err
	}
	r.StartedAt = startedAt.UTC()
	if finishedAt != nil {
		t := finishedAt.UTC()
		r.FinishedAt = &t
	}
	r.UpdatedAt = updatedAt.UTC()
	return &r, nil
}

func nullTimeUTC(t *time.Time) *time.Time {
	if t == nil || t.IsZero() {
		return nil
	}
	u := t.UTC()
	return &u
}
