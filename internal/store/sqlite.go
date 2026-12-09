package store

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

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
	sqlStore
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
		sqlStore: sqlStore{b: sqliteBackend{db: db, enc: enc, dec: dec}},
		db:       db,
		encoder:  enc,
		decoder:  dec,
		hub:      NewMemoryEventBus(),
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
	txBackend := sqliteBackend{db: s.db, tx: tx, enc: s.encoder, dec: s.decoder}
	for rows.Next() {
		cp, scanErr := scanCheckpointWith(txBackend, rows)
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

// FinalizeRun atomically transitions a nonterminal run to a terminal phase,
// optionally appends a final step, and persists any supplied events in the
// same SQLite transaction.
func (s *SQLiteStore) FinalizeRun(ctx context.Context, run *Run, step *RunStep, events ...RunEvent) (transitioned bool, err error) {
	now := s.b.now()
	prepared, err := prepareFinalizeRunEvents(run, now, events)
	if err != nil {
		return false, err
	}
	preparedStep, err := prepareFinalizeRunStep(run, now, step)
	if err != nil {
		return false, err
	}
	run.UpdatedAt = now

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("store: begin finalize run %q: %w", run.ID, err)
	}
	defer func() {
		if rbErr := tx.Rollback(); rbErr != nil && !errors.Is(rbErr, sql.ErrTxDone) {
			err = errors.Join(err, rbErr)
		}
	}()

	res, err := tx.ExecContext(ctx, finalizeRunUpdateSQL, updateRunArgs(s.b, run)...)
	if err != nil {
		return false, fmt.Errorf("store: finalize run %q: %w", run.ID, err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("store: finalize run rows affected %q: %w", run.ID, err)
	}
	if affected == 0 {
		var exists int
		if err := tx.QueryRowContext(ctx, `SELECT 1 FROM runs WHERE id = ?`, run.ID).Scan(&exists); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return false, ErrNotFound
			}
			return false, fmt.Errorf("store: check finalized run %q: %w", run.ID, err)
		}
		return false, nil
	}

	if preparedStep != nil {
		if preparedStep.Seq <= 0 {
			var nextSeq int
			if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(seq), 0) + 1 FROM run_steps WHERE run_id = ?`, run.ID).Scan(&nextSeq); err != nil {
				return false, fmt.Errorf("store: allocate finalize step seq for run %q: %w", run.ID, err)
			}
			preparedStep.Seq = nextSeq
		}
		if _, err := tx.ExecContext(ctx, insertRunStepSQL, insertRunStepArgs(s.b, preparedStep)...); err != nil {
			return false, fmt.Errorf("store: append finalize step for run %q: %w", run.ID, err)
		}
	}

	const insertEventQ = `
INSERT INTO run_events (run_id, policy_name, type, payload_json, created_at)
VALUES (?, ?, ?, ?, ?)`
	for i := range prepared {
		evRes, err := tx.ExecContext(ctx, insertEventQ,
			prepared[i].RunID, prepared[i].PolicyName, prepared[i].Type, prepared[i].PayloadJSON, formatTime(prepared[i].CreatedAt),
		)
		if err != nil {
			return false, fmt.Errorf("store: publish finalize event for run %q: %w", run.ID, err)
		}
		id, err := evRes.LastInsertId()
		if err != nil {
			return false, fmt.Errorf("store: finalize event last insert id: %w", err)
		}
		prepared[i].ID = id
	}

	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("store: commit finalize run %q: %w", run.ID, err)
	}

	if step != nil && preparedStep != nil {
		step.ID = preparedStep.ID
		step.Seq = preparedStep.Seq
		step.CreatedAt = preparedStep.CreatedAt
	}
	for _, ev := range prepared {
		s.hub.Broadcast(ev)
	}
	return true, nil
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

// Subscribe subscribes to live published RunEvents matching filter.
func (s *SQLiteStore) Subscribe(ctx context.Context, filter EventFilter) (<-chan RunEvent, func()) {
	return s.hub.Subscribe(ctx, filter)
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

func formatNullSortableTime(t *time.Time) sql.NullString {
	if t == nil || t.IsZero() {
		return sql.NullString{}
	}
	return sql.NullString{String: formatSortableTime(*t), Valid: true}
}

func parseTime(s string) (time.Time, error) {
	return time.Parse(time.RFC3339Nano, s)
}
