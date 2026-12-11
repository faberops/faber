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
	sqlStore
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
		sqlStore:     sqlStore{b: postgresBackend{pool: pool, enc: enc, dec: dec}},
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
	b := s.backend()
	for rows.Next() {
		cp, scanErr := scanCheckpointWith(b, rows)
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

func (s *PostgresStore) marshalPGNotifyPayload(event *RunEvent) (string, error) {
	notifyBytes, err := json.Marshal(pgNotifyPayload{
		Origin: s.instanceID,
		Event:  event,
	})
	if err != nil {
		return "", fmt.Errorf("store: marshal notify payload: %w", err)
	}
	if len(notifyBytes) > maxPGNotifyPayloadBytes {
		notifyBytes, err = json.Marshal(pgNotifyPayload{
			Origin: s.instanceID,
			ID:     event.ID,
		})
		if err != nil {
			return "", fmt.Errorf("store: marshal compact notify payload: %w", err)
		}
	}
	return string(notifyBytes), nil
}

// FinalizeRun atomically transitions a nonterminal run to a terminal phase,
// optionally appends a final step, and persists any supplied events in the
// same PostgreSQL transaction.
func (s *PostgresStore) FinalizeRun(ctx context.Context, run *Run, step *RunStep, events ...RunEvent) (transitioned bool, err error) {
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

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return false, fmt.Errorf("store: begin finalize run %q: %w", run.ID, err)
	}
	defer func() {
		if rbErr := rollbackPG(ctx, tx); rbErr != nil {
			err = errors.Join(err, rbErr)
		}
	}()

	tag, err := tx.Exec(ctx, rebindPostgresSQL(finalizeRunUpdateSQL), updateRunArgs(s.b, run)...)
	if err != nil {
		return false, fmt.Errorf("store: finalize run %q: %w", run.ID, err)
	}
	if tag.RowsAffected() == 0 {
		var exists int
		if err := tx.QueryRow(ctx, `SELECT 1 FROM runs WHERE id = $1`, run.ID).Scan(&exists); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return false, ErrNotFound
			}
			return false, fmt.Errorf("store: check finalized run %q: %w", run.ID, err)
		}
		return false, nil
	}

	if preparedStep != nil {
		if preparedStep.Seq <= 0 {
			var nextSeq int
			if err := tx.QueryRow(ctx, `SELECT COALESCE(MAX(seq), 0) + 1 FROM run_steps WHERE run_id = $1`, run.ID).Scan(&nextSeq); err != nil {
				return false, fmt.Errorf("store: allocate finalize step seq for run %q: %w", run.ID, err)
			}
			preparedStep.Seq = nextSeq
		}
		if _, err := tx.Exec(ctx, rebindPostgresSQL(insertRunStepSQL), insertRunStepArgs(s.b, preparedStep)...); err != nil {
			return false, fmt.Errorf("store: append finalize step for run %q: %w", run.ID, err)
		}
	}

	const insertEventQ = `
INSERT INTO run_events (run_id, policy_name, type, payload_json, created_at)
VALUES ($1, $2, $3, $4, $5)
RETURNING id, (SELECT namespace FROM runs WHERE id = run_events.run_id)`
	for i := range prepared {
		if err := tx.QueryRow(ctx, insertEventQ,
			prepared[i].RunID, prepared[i].PolicyName, prepared[i].Type, prepared[i].PayloadJSON, prepared[i].CreatedAt,
		).Scan(&prepared[i].ID, &prepared[i].Namespace); err != nil {
			return false, fmt.Errorf("store: publish finalize event for run %q: %w", run.ID, err)
		}
		notifyPayload, err := s.marshalPGNotifyPayload(&prepared[i])
		if err != nil {
			return false, err
		}
		if _, err := tx.Exec(ctx, `SELECT pg_notify($1, $2)`, pgEventsChannel, notifyPayload); err != nil {
			return false, fmt.Errorf("store: pg_notify finalize event %d: %w", prepared[i].ID, err)
		}
	}

	if err := tx.Commit(ctx); err != nil {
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
RETURNING id, (SELECT namespace FROM runs WHERE id = run_events.run_id)`
	if err := tx.QueryRow(ctx, insertQ,
		event.RunID, event.PolicyName, event.Type, event.PayloadJSON, event.CreatedAt,
	).Scan(&event.ID, &event.Namespace); err != nil {
		return RunEvent{}, fmt.Errorf("store: publish event for run %q: %w", event.RunID, err)
	}

	notifyPayload, err := s.marshalPGNotifyPayload(&event)
	if err != nil {
		return RunEvent{}, err
	}

	if _, err := tx.Exec(ctx, `SELECT pg_notify($1, $2)`, pgEventsChannel, notifyPayload); err != nil {
		return RunEvent{}, fmt.Errorf("store: pg_notify event %d: %w", event.ID, err)
	}

	if err := tx.Commit(ctx); err != nil {
		return RunEvent{}, fmt.Errorf("store: commit publish event %d: %w", event.ID, err)
	}

	s.hub.Broadcast(event)
	return event, nil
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
		if msg.Event.Namespace != "" {
			ev := *msg.Event
			ev.CreatedAt = ev.CreatedAt.UTC()
			s.hub.Broadcast(ev)
			return
		}
		// An older publisher may omit the namespace from its inline event.
		msg.ID = msg.Event.ID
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
	const q = `SELECT e.id, e.run_id, r.namespace, e.policy_name, e.type, e.payload_json, e.created_at
FROM run_events e JOIN runs r ON r.id = e.run_id WHERE e.id = $1`
	if err := s.pool.QueryRow(fetchCtx, q, msg.ID).Scan(
		&ev.ID, &ev.RunID, &ev.Namespace, &ev.PolicyName, &ev.Type, &ev.PayloadJSON, &createdAt,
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
