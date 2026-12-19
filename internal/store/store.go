// Package store keeps mcpd's state in a SQLite database through GORM:
// plugins, sealed secrets, plans, resource state, runs and the change
// history of every create, read, update and delete.
//
// The database runs in WAL mode so the daemon, the CLI and stdio MCP
// sessions can use it at the same time. The driver is pure Go, so mcpd
// builds with CGO_ENABLED=0.
package store

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	goruntime "runtime"
	"strings"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// ErrNotFound is returned when a record does not exist.
var ErrNotFound = errors.New("not found")

// Store is an open state database.
type Store struct{ db *gorm.DB }

// Open opens the database named by dsn and migrates it. A dsn without a
// URL scheme, or with sqlite://, is a SQLite file path, created if needed.
//
// The queries are portable GORM, so adding a PostgreSQL backend is a
// matter of registering gorm.io/driver/postgres for postgres:// here.
func Open(ctx context.Context, dsn string) (*Store, error) {
	dialector, err := dialect(dsn)
	if err != nil {
		return nil, err
	}
	db, err := gorm.Open(dialector, &gorm.Config{
		Logger:                 logger.Discard,
		SkipDefaultTransaction: true,
		TranslateError:         true,
		PrepareStmt:            true,
	})
	if err != nil {
		return nil, err
	}
	sqlDB, err := db.DB()
	if err != nil {
		return nil, err
	}
	sqlDB.SetMaxOpenConns(max(4, goruntime.NumCPU()))
	sqlDB.SetMaxIdleConns(max(4, goruntime.NumCPU()))
	s := &Store{db: db.WithContext(ctx)}
	if err := db.WithContext(ctx).AutoMigrate(&Plugin{}, &Secret{}, &Plan{}, &Resource{}, &Run{}, &Change{}, &Edge{}, &Entry{}, &EntryRevision{}, &ProviderLock{}, &CatalogEntry{}, &Profile{}, &ForwardSet{}); err != nil {
		s.Close()
		return nil, fmt.Errorf("migrate %s: %w", redact(dsn), err)
	}
	s.optimize()
	return s, nil
}

func dialect(dsn string) (gorm.Dialector, error) {
	scheme, rest, ok := strings.Cut(dsn, "://")
	if !ok {
		scheme, rest = "sqlite", dsn
	}
	switch scheme {
	case "sqlite", "file":
		// WAL lets readers run alongside the single writer; NORMAL sync is
		// crash-safe in WAL mode and avoids an fsync per commit.
		return sqlite.Open("file:" + rest + "?_pragma=journal_mode(WAL)&_pragma=busy_timeout(10000)" +
			"&_pragma=synchronous(NORMAL)&_pragma=cache_size(-65536)&_pragma=temp_store(MEMORY)" +
			"&_pragma=mmap_size(268435456)&_txlock=immediate"), nil
	default:
		return nil, fmt.Errorf("database %q: unsupported scheme %q (supported: sqlite)", redact(dsn), scheme)
	}
}

// redact hides a password in a database URL.
func redact(dsn string) string {
	if u, err := url.Parse(dsn); err == nil && u.User != nil {
		if _, ok := u.User.Password(); ok {
			u.User = url.UserPassword(u.User.Username(), "xxxxx")
			return u.String()
		}
	}
	return dsn
}

// optimize refreshes the query planner's statistics where it helps.
func (s *Store) optimize() {
	if s.db.Dialector.Name() == "sqlite" {
		s.db.Exec("PRAGMA optimize")
	}
}

// Close closes the database.
func (s *Store) Close() error {
	s.optimize()
	db, err := s.db.DB()
	if err != nil {
		return err
	}
	return db.Close()
}

func (s *Store) with(ctx context.Context) *gorm.DB { return s.db.WithContext(ctx) }

func notFound(err error, what, name string) error {
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return fmt.Errorf("%s %q: %w", what, name, ErrNotFound)
	}
	return err
}

func affected(tx *gorm.DB, what, name string) error {
	if tx.Error != nil {
		return tx.Error
	}
	if tx.RowsAffected == 0 {
		return fmt.Errorf("%s %q: %w", what, name, ErrNotFound)
	}
	return nil
}

// like escapes a user search term for a LIKE pattern.
func like(q string) string {
	out := make([]rune, 0, len(q)+2)
	out = append(out, '%')
	for _, r := range q {
		if r == '%' || r == '_' || r == '\\' {
			out = append(out, '\\')
		}
		out = append(out, r)
	}
	return string(append(out, '%'))
}

func qualified(scope, name string) string {
	if scope == "" {
		return name
	}
	return scope + "/" + name
}
