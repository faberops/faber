package store

import (
	"context"
	"fmt"
	"log/slog"
	"net/url"
	"strings"
	"time"
)

const (
	// DriverSQLite selects the embedded pure-Go SQLite persistence driver.
	DriverSQLite = "sqlite"
	// DriverPostgres selects the PostgreSQL pgx/v5 HA persistence driver.
	DriverPostgres = "postgres"
)

// Config configures the persistence backend opened by Open.
type Config struct {
	// Driver selects the storage backend: "sqlite" (default) or "postgres".
	Driver string
	// SQLitePath is the database path when Driver is "sqlite".
	SQLitePath string
	// BusyTimeout controls SQLite PRAGMA busy_timeout.
	BusyTimeout time.Duration
	// PostgresDSN is the libpq URL or keyword/value DSN when Driver is "postgres".
	PostgresDSN string
	// MaxConns optionally limits the PostgreSQL connection pool size.
	MaxConns int32
	// MinConns optionally sets the minimum idle PostgreSQL pool connections.
	MinConns int32
	// Logger receives store operational warnings (such as listener reconnects).
	Logger *slog.Logger
}

// Open constructs a Store implementation for cfg.Driver ("sqlite" by default,
// or "postgres").
func Open(ctx context.Context, cfg Config) (Store, error) {
	driver := strings.ToLower(strings.TrimSpace(cfg.Driver))
	if driver == "" {
		driver = DriverSQLite
	}

	switch driver {
	case DriverSQLite:
		return OpenSQLite(ctx, SQLiteOptions{
			Path:        cfg.SQLitePath,
			BusyTimeout: cfg.BusyTimeout,
		})
	case DriverPostgres:
		return OpenPostgres(ctx, PostgresOptions{
			DSN:      cfg.PostgresDSN,
			MaxConns: cfg.MaxConns,
			MinConns: cfg.MinConns,
			Logger:   cfg.Logger,
		})
	default:
		return nil, fmt.Errorf("store: unsupported driver %q (expected %q or %q)", cfg.Driver, DriverSQLite, DriverPostgres)
	}
}

// RedactDSN removes password credentials from PostgreSQL URL or keyword/value
// DSNs so connection strings can be logged safely. Malformed strings that may
// contain credentials fail closed and return "<redacted>".
func RedactDSN(dsn string) string {
	trimmed := strings.TrimSpace(dsn)
	if trimmed == "" {
		return ""
	}
	if strings.Contains(trimmed, "://") {
		return redactURLDSN(trimmed)
	}
	if strings.Contains(trimmed, "=") {
		return redactKeywordDSN(trimmed)
	}
	return "<redacted>"
}

func redactURLDSN(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return "<redacted>"
	}
	if u.User != nil {
		if _, hasPass := u.User.Password(); hasPass {
			u.User = url.UserPassword(u.User.Username(), "REDACTED")
		}
	}
	if q := u.Query(); q.Has("password") {
		q.Set("password", "REDACTED")
		u.RawQuery = q.Encode()
	}
	return u.String()
}

func redactKeywordDSN(raw string) string {
	var out strings.Builder
	i := 0
	n := len(raw)

	for i < n {
		// Copy whitespace verbatim.
		wsStart := i
		for i < n && (raw[i] == ' ' || raw[i] == '\t' || raw[i] == '\n' || raw[i] == '\r') {
			i++
		}
		out.WriteString(raw[wsStart:i])
		if i >= n {
			break
		}

		// Parse key up to '=' or whitespace.
		keyStart := i
		for i < n && raw[i] != '=' && raw[i] != ' ' && raw[i] != '\t' && raw[i] != '\n' && raw[i] != '\r' {
			i++
		}
		key := raw[keyStart:i]
		if i >= n || raw[i] != '=' {
			return "<redacted>"
		}
		i++ // skip '='

		// Skip optional whitespace after '=' (valid in libpq).
		for i < n && (raw[i] == ' ' || raw[i] == '\t') {
			i++
		}

		valStart := i
		if i < n && raw[i] == '\'' {
			i++ // opening single quote
			closed := false
			for i < n {
				if raw[i] == '\\' && i+1 < n {
					i += 2
					continue
				}
				if raw[i] == '\'' {
					i++
					closed = true
					break
				}
				i++
			}
			if !closed {
				return "<redacted>"
			}
		} else {
			for i < n && raw[i] != ' ' && raw[i] != '\t' && raw[i] != '\n' && raw[i] != '\r' {
				i++
			}
		}
		val := raw[valStart:i]

		out.WriteString(key)
		out.WriteByte('=')
		if strings.EqualFold(key, "password") {
			out.WriteString("REDACTED")
		} else {
			out.WriteString(val)
		}
	}

	return out.String()
}
