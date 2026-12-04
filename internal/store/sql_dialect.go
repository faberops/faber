package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/klauspost/compress/zstd"
)

type sqlScanner interface {
	Scan(dest ...any) error
}

type sqlRows interface {
	Next() bool
	Scan(dest ...any) error
	Err() error
	Close() error
}

type sqlBackend interface {
	queryRow(ctx context.Context, query string, args ...any) sqlScanner
	query(ctx context.Context, query string, args ...any) (sqlRows, error)
	exec(ctx context.Context, query string, args ...any) (int64, error)
	withTx(ctx context.Context, fn func(tx sqlBackend) error) error
	isNoRows(err error) bool
	now() time.Time
	encodeTime(t time.Time) any
	encodeSortableTime(t time.Time) any
	encodeNullTime(t *time.Time) any
	encodeNullSortableTime(t *time.Time) any
	newTimeDest() (any, func() (time.Time, error))
	newNullTimeDest() (any, func() (*time.Time, error))
	encodeBool(b bool) any
	newBoolDest() (any, func() bool)
	forUpdateSuffix() string
	supportsSQLTimeFilter() bool
	compress(src []byte) []byte
	decompress(src []byte) ([]byte, error)
}

type sqlStore struct {
	b sqlBackend
}

func (s *SQLiteStore) backend() sqlBackend {
	return s.b
}

func (s *PostgresStore) backend() sqlBackend {
	return s.b
}

type sqliteBackend struct {
	db  *sql.DB
	tx  *sql.Tx
	enc *zstd.Encoder
	dec *zstd.Decoder
}

func (b sqliteBackend) queryRow(ctx context.Context, query string, args ...any) sqlScanner {
	if b.tx != nil {
		return b.tx.QueryRowContext(ctx, query, args...)
	}
	return b.db.QueryRowContext(ctx, query, args...)
}

func (b sqliteBackend) query(ctx context.Context, query string, args ...any) (sqlRows, error) {
	if b.tx != nil {
		return b.tx.QueryContext(ctx, query, args...)
	}
	return b.db.QueryContext(ctx, query, args...)
}

func (b sqliteBackend) exec(ctx context.Context, query string, args ...any) (int64, error) {
	var (
		res sql.Result
		err error
	)
	if b.tx != nil {
		res, err = b.tx.ExecContext(ctx, query, args...)
	} else {
		res, err = b.db.ExecContext(ctx, query, args...)
	}
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

func (b sqliteBackend) withTx(ctx context.Context, fn func(tx sqlBackend) error) (err error) {
	if b.tx != nil {
		return fn(b)
	}
	tx, err := b.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() {
		if rbErr := tx.Rollback(); rbErr != nil && !errors.Is(rbErr, sql.ErrTxDone) {
			err = errors.Join(err, rbErr)
		}
	}()
	if err = fn(sqliteBackend{db: b.db, tx: tx, enc: b.enc, dec: b.dec}); err != nil {
		return err
	}
	return tx.Commit()
}

func (b sqliteBackend) isNoRows(err error) bool {
	return errors.Is(err, sql.ErrNoRows)
}

func (b sqliteBackend) now() time.Time {
	return time.Now().UTC()
}

func (b sqliteBackend) encodeTime(t time.Time) any {
	return formatTime(t.UTC())
}

func (b sqliteBackend) encodeSortableTime(t time.Time) any {
	return formatSortableTime(t.UTC())
}

func (b sqliteBackend) encodeNullTime(t *time.Time) any {
	if t == nil || t.IsZero() {
		return sql.NullString{}
	}
	return sql.NullString{String: formatTime(t.UTC()), Valid: true}
}

func (b sqliteBackend) encodeNullSortableTime(t *time.Time) any {
	return formatNullSortableTime(t)
}

func (b sqliteBackend) newTimeDest() (any, func() (time.Time, error)) {
	var raw string
	return &raw, func() (time.Time, error) {
		return parseTime(raw)
	}
}

func (b sqliteBackend) newNullTimeDest() (any, func() (*time.Time, error)) {
	var ns sql.NullString
	return &ns, func() (*time.Time, error) {
		if !ns.Valid || strings.TrimSpace(ns.String) == "" {
			return nil, nil
		}
		t, err := parseTime(ns.String)
		if err != nil {
			return nil, err
		}
		return &t, nil
	}
}

func (b sqliteBackend) encodeBool(v bool) any {
	return boolToInt(v)
}

func (b sqliteBackend) newBoolDest() (any, func() bool) {
	var raw int
	return &raw, func() bool {
		return raw != 0
	}
}

func (b sqliteBackend) forUpdateSuffix() string {
	return ""
}

func (b sqliteBackend) supportsSQLTimeFilter() bool {
	return false
}

func (b sqliteBackend) compress(src []byte) []byte {
	return b.enc.EncodeAll(src, nil)
}

func (b sqliteBackend) decompress(src []byte) ([]byte, error) {
	return b.dec.DecodeAll(src, nil)
}

type pgxRowsAdapter struct {
	rows pgx.Rows
}

func (a pgxRowsAdapter) Next() bool             { return a.rows.Next() }
func (a pgxRowsAdapter) Scan(dest ...any) error { return a.rows.Scan(dest...) }
func (a pgxRowsAdapter) Err() error             { return a.rows.Err() }
func (a pgxRowsAdapter) Close() error           { a.rows.Close(); return nil }

type postgresBackend struct {
	pool *pgxpool.Pool
	tx   pgx.Tx
	enc  *zstd.Encoder
	dec  *zstd.Decoder
}

func (b postgresBackend) queryRow(ctx context.Context, query string, args ...any) sqlScanner {
	q := rebindPostgresSQL(query)
	if b.tx != nil {
		return b.tx.QueryRow(ctx, q, args...)
	}
	return b.pool.QueryRow(ctx, q, args...)
}

func (b postgresBackend) query(ctx context.Context, query string, args ...any) (sqlRows, error) {
	q := rebindPostgresSQL(query)
	var (
		rows pgx.Rows
		err  error
	)
	if b.tx != nil {
		rows, err = b.tx.Query(ctx, q, args...)
	} else {
		rows, err = b.pool.Query(ctx, q, args...)
	}
	if err != nil {
		return nil, err
	}
	return pgxRowsAdapter{rows: rows}, nil
}

func (b postgresBackend) exec(ctx context.Context, query string, args ...any) (int64, error) {
	q := rebindPostgresSQL(query)
	if b.tx != nil {
		tag, err := b.tx.Exec(ctx, q, args...)
		if err != nil {
			return 0, err
		}
		return tag.RowsAffected(), nil
	}
	tag, err := b.pool.Exec(ctx, q, args...)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

func (b postgresBackend) withTx(ctx context.Context, fn func(tx sqlBackend) error) (err error) {
	if b.tx != nil {
		return fn(b)
	}
	tx, err := b.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() {
		if rbErr := rollbackPG(ctx, tx); rbErr != nil {
			err = errors.Join(err, rbErr)
		}
	}()
	if err = fn(postgresBackend{pool: b.pool, tx: tx, enc: b.enc, dec: b.dec}); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (b postgresBackend) isNoRows(err error) bool {
	return errors.Is(err, pgx.ErrNoRows) || errors.Is(err, sql.ErrNoRows)
}

func (b postgresBackend) now() time.Time {
	return time.Now().UTC().Truncate(time.Microsecond)
}

func (b postgresBackend) encodeTime(t time.Time) any {
	return t.UTC().Truncate(time.Microsecond)
}

func (b postgresBackend) encodeSortableTime(t time.Time) any {
	return t.UTC().Truncate(time.Microsecond)
}

func (b postgresBackend) encodeNullTime(t *time.Time) any {
	if t == nil || t.IsZero() {
		return sql.NullTime{}
	}
	return sql.NullTime{Time: t.UTC().Truncate(time.Microsecond), Valid: true}
}

func (b postgresBackend) encodeNullSortableTime(t *time.Time) any {
	return b.encodeNullTime(t)
}

func (b postgresBackend) newTimeDest() (any, func() (time.Time, error)) {
	var ts time.Time
	return &ts, func() (time.Time, error) {
		return ts.UTC(), nil
	}
}

func (b postgresBackend) newNullTimeDest() (any, func() (*time.Time, error)) {
	var nt sql.NullTime
	return &nt, func() (*time.Time, error) {
		if !nt.Valid {
			return nil, nil
		}
		t := nt.Time.UTC()
		return &t, nil
	}
}

func (b postgresBackend) encodeBool(v bool) any {
	return v
}

func (b postgresBackend) newBoolDest() (any, func() bool) {
	var raw bool
	return &raw, func() bool {
		return raw
	}
}

func (b postgresBackend) forUpdateSuffix() string {
	return " FOR UPDATE"
}

func (b postgresBackend) supportsSQLTimeFilter() bool {
	return true
}

func (b postgresBackend) compress(src []byte) []byte {
	return b.enc.EncodeAll(src, nil)
}

func (b postgresBackend) decompress(src []byte) ([]byte, error) {
	return b.dec.DecodeAll(src, nil)
}

// rebindPostgresSQL converts positional '?' placeholders outside single-quoted
// SQL string literals into PostgreSQL '$1', '$2', ... parameters.
func rebindPostgresSQL(query string) string {
	var b strings.Builder
	b.Grow(len(query) + 16)
	inSingleQuote := false
	param := 0
	for i := 0; i < len(query); i++ {
		ch := query[i]
		if ch == '\'' {
			inSingleQuote = !inSingleQuote
			b.WriteByte(ch)
			continue
		}
		if ch == '?' && !inSingleQuote {
			param++
			b.WriteByte('$')
			b.WriteString(strconv.Itoa(param))
			continue
		}
		b.WriteByte(ch)
	}
	return b.String()
}

func scanPackageObservationWith(b sqlBackend, scanner sqlScanner) (PackageObservation, error) {
	var (
		obs      PackageObservation
		metaJSON string
	)
	firstDest, parseFirst := b.newTimeDest()
	pubDest, parsePub := b.newNullTimeDest()
	updDest, parseUpd := b.newTimeDest()

	if err := scanner.Scan(
		&obs.TenantNamespace,
		&obs.Repo,
		&obs.Manager,
		&obs.PackageName,
		&obs.Version,
		&obs.Digest,
		firstDest,
		pubDest,
		updDest,
		&metaJSON,
	); err != nil {
		return PackageObservation{}, err
	}
	var err error
	if obs.FirstSeenAt, err = parseFirst(); err != nil {
		return PackageObservation{}, fmt.Errorf("store: parse observation first_seen_at: %w", err)
	}
	if obs.UpdatedAt, err = parseUpd(); err != nil {
		return PackageObservation{}, fmt.Errorf("store: parse observation updated_at: %w", err)
	}
	if obs.ReleasePublishedAt, err = parsePub(); err != nil {
		return PackageObservation{}, fmt.Errorf("store: parse observation release_published_at: %w", err)
	}
	meta, err := decodePackageObservationMetadata(metaJSON)
	if err != nil {
		return PackageObservation{}, err
	}
	obs.Metadata = meta
	return obs, nil
}

func scanVersionQuarantineWith(b sqlBackend, scanner sqlScanner) (VersionQuarantine, error) {
	var q VersionQuarantine
	createdDest, parseCreated := b.newTimeDest()
	expiresDest, parseExpires := b.newNullTimeDest()

	if err := scanner.Scan(
		&q.ID,
		&q.TenantNamespace,
		&q.Repo,
		&q.PackageName,
		&q.Version,
		&q.Reason,
		&q.RunID,
		createdDest,
		expiresDest,
	); err != nil {
		return VersionQuarantine{}, err
	}
	var err error
	if q.CreatedAt, err = parseCreated(); err != nil {
		return VersionQuarantine{}, fmt.Errorf("store: parse quarantine created_at: %w", err)
	}
	if q.ExpiresAt, err = parseExpires(); err != nil {
		return VersionQuarantine{}, fmt.Errorf("store: parse quarantine expires_at: %w", err)
	}
	return q, nil
}
