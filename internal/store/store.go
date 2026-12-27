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
	"os"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"syscall"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// ErrNotFound is returned when a record does not exist.
var ErrNotFound = errors.New("not found")

// Store is an open state database.
type Store struct {
	db *gorm.DB
	// Reserved reports names no plugin record may take (the built-in
	// providers): every path that writes a record is refused them.
	Reserved func(name string) bool
	// ModulesOf returns the plans a spec uses as modules. The store
	// never parses plan specs itself (one owner per format: the engine);
	// whoever opens the store sets this, and a spec is not written
	// without it.
	ModulesOf func(spec string) ([]string, error)
	// MigrateSpec, from the same owner, returns a stored spec as the
	// current parser reads it with the meaning it had when it was saved
	// (changed true if rewritten), or an error if that isn't possible.
	MigrateSpec func(spec string) (canonical string, changed bool, err error)
}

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
	if path, _, ok := sqlitePath(dsn); ok && path != ":memory:" && path != "" {
		// State can hold generated passwords and keys: owner-only, also
		// when the directory or file was made with a looser mode. SQLite
		// gives its -wal and -shm files the database file's mode.
		if err := private(path); err != nil {
			return nil, err
		}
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
	if err := db.WithContext(ctx).AutoMigrate(&Plugin{}, &Secret{}, &Plan{}, &Resource{}, &Run{}, &Change{}, &Edge{}, &Entry{}, &EntryRevision{}, &ProviderLock{}, &CatalogEntry{}, &Profile{}, &ForwardSet{}, &Counter{}, &PlanModule{}); err != nil {
		s.Close()
		return nil, fmt.Errorf("migrate %s: %w", redact(dsn), err)
	}
	s.optimize()
	return s, nil
}

// sqlitePath splits a SQLite dsn into its file path and the query the
// user gave, if the dsn names SQLite. A plain path (mcpd's default) is a
// path, every character of it; only a sqlite:// URL takes a query.
func sqlitePath(dsn string) (path, query string, ok bool) {
	scheme, rest, found := strings.Cut(dsn, "://")
	if !found {
		return dsn, "", true
	}
	if scheme != "sqlite" && scheme != "file" {
		return "", "", false
	}
	path, query, _ = strings.Cut(rest, "?")
	return path, query, true
}

// DatabaseFile is the absolute path of the file dsn names, or "".
func DatabaseFile(dsn string) string {
	path, _, ok := sqlitePath(dsn)
	if !ok || path == "" {
		return ""
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return ""
	}
	return abs
}

// private keeps the database files from other users: it creates the
// database file owner-only, so SQLite does not make it with the umask,
// and takes world access off files that have it. Group access, if the
// owner gave it (a shared database), is kept; a file mcpd cannot change
// (another user's, or on a read-only mount) is left as it is. (The
// directory is mcpd's to tighten, in paths.Ensure: a configured path may
// sit in a directory mcpd does not own.)
func private(path string) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err == nil {
		f.Close()
	} else if !errors.Is(err, os.ErrExist) {
		return err
	}
	for _, p := range []string{path, path + "-wal", path + "-shm", path + "-journal"} {
		fi, err := os.Stat(p)
		if err != nil || fi.Mode().Perm()&0o007 == 0 {
			continue
		}
		if err := os.Chmod(p, fi.Mode().Perm()&^0o007); err != nil && !errors.Is(err, os.ErrPermission) && !errors.Is(err, syscall.EROFS) {
			return err
		}
	}
	return nil
}

// CheckDSN reports whether dsn names a database mcpd can open (an empty
// one is the built-in SQLite file), without opening it.
func CheckDSN(dsn string) error {
	if dsn == "" {
		return nil
	}
	_, err := dialect(dsn)
	return err
}

func dialect(dsn string) (gorm.Dialector, error) {
	scheme, _, ok := strings.Cut(dsn, "://")
	if !ok {
		scheme = "sqlite"
	}
	switch scheme {
	case "sqlite", "file":
		path, query, _ := sqlitePath(dsn)
		// A URI filename: '#', '?' and '%' in the path are escaped, so a
		// directory like C# or 100% opens the right file.
		uri := "file:" + (&url.URL{Path: path}).EscapedPath()
		// WAL lets readers run alongside the single writer; NORMAL sync is
		// crash-safe in WAL mode and avoids an fsync per commit. The
		// user's own query (mode=ro, ...) is kept.
		uri += "?_pragma=journal_mode(WAL)&_pragma=busy_timeout(10000)" +
			"&_pragma=synchronous(NORMAL)&_pragma=cache_size(-65536)&_pragma=temp_store(MEMORY)" +
			"&_pragma=mmap_size(268435456)&_txlock=immediate"
		if query != "" {
			uri += "&" + query
		}
		return sqlite.Open(uri), nil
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
