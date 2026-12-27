package dataprovider

import (
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	_ "github.com/glebarez/go-sqlite" // the driver mcpd's own store uses
	"github.com/zclconf/go-cty/cty"

	"github.com/rangertaha/mcpd/internal/provkit"
	"github.com/rangertaha/mcpd/internal/tfplugin"
)

const (
	defaultQueryRows = 1000
	maxQueryBytes    = 1 << 20
	queryTimeout     = time.Minute
)

func sqliteKinds() map[string]kind {
	return map[string]kind{"sqlite_table": {
		schema: &tfplugin.Block{Description: "A table of a SQLite database, holding exactly the records of a file. When they change the whole table is loaded again in one transaction, so readers see the old records or the new ones. Destroying it drops the table, and the database file with its last table.",
			Attributes: attrs(map[string]*tfplugin.Attribute{
				"database":    provkit.Attr(cty.String, "required", "Name of the database file, folders allowed, such as warehouse/sales.db. It is created when missing."),
				"table":       provkit.Attr(cty.String, "required", "Name of the table."),
				"columns":     provkit.Attr(cty.List(columnType), "required", "Columns of source: ${resource.NAME.columns} of a csv_records, or result_columns of a dataframe resource."),
				"primary_key": provkit.Attr(cty.List(cty.String), "optional", "Columns that identify a record. Loading fails when two records have the same."),
				"rows":        provkit.Attr(cty.Number, "computed", "Number of records in the table."),
			})},
		place: []string{"database", "table"}, build: loadTable, remove: dropTable, read: readTable,
		check: func(cfg cty.Value) error { _, _, err := tableOf(cfg); return err },
	}}
}

func sqliteData() map[string]*tfplugin.Schema {
	return map[string]*tfplugin.Schema{"sqlite_query": {Block: &tfplugin.Block{Description: "The result of a SQL query. The database is opened read-only.", Attributes: map[string]*tfplugin.Attribute{
		"database": provkit.Attr(cty.String, "required", "Absolute path of the database: ${resource.NAME.path} of a sqlite_table."),
		"sql":      provkit.Attr(cty.String, "required", "One SELECT, WITH or VALUES statement. Use ? for values and give them in args."),
		"args":     provkit.Attr(cty.List(cty.String), "optional", "Values for each ? in sql, passed as text."),
		"max_rows": provkit.Attr(cty.Number, "optional", "Fail when there are more rows than this (default 1000)."),
		"columns":  provkit.Attr(cty.List(cty.String), "computed", "Names of the result's columns."),
		"rows":     provkit.Attr(cty.List(cty.Map(cty.String)), "computed", "The rows, by column: ${data.NAME.rows.0.total}."),
		"json":     provkit.Attr(cty.String, "computed", "The rows as a JSON list, with numbers as numbers."),
	}}}}
}

func quote(id string) string { return `"` + strings.ReplaceAll(id, `"`, `""`) + `"` }

func tableOf(cfg cty.Value) (cols []column, key []string, err error) {
	if err := provkit.CheckName(provkit.Str(cfg, "database")); err != nil {
		return nil, nil, fmt.Errorf("database: %w", err)
	}
	t := provkit.Str(cfg, "table")
	if t == "" || strings.ContainsRune(t, 0) || strings.HasPrefix(strings.ToLower(t), "sqlite_") {
		return nil, nil, fmt.Errorf("table %q: want a name that is not empty and does not start with sqlite_", t)
	}
	if cols, err = columnsOf(cfg); err != nil {
		return nil, nil, err
	}
	seen := map[string]bool{}
	for _, c := range cols {
		if low := strings.ToLower(c.name); seen[low] || strings.ContainsRune(low, 0) {
			return nil, nil, fmt.Errorf("columns: SQLite can't tell %q from another column; upper and lower case are the same to it", c.name)
		} else {
			seen[low] = true
		}
	}
	key = provkit.Strs(cfg, "primary_key")
	for _, k := range key {
		if _, err := indexOf(cols, k); err != nil {
			return nil, nil, fmt.Errorf("primary_key: %w", err)
		}
	}
	return cols, key, nil
}

// locks has one lock per database, so tables loaded in parallel take
// turns instead of running into SQLite's lock timeout.
var locks = struct {
	sync.Mutex
	m map[string]chan struct{}
}{m: map[string]chan struct{}{}}

func lock(ctx context.Context, file string) (unlock func(), err error) {
	locks.Lock()
	c := locks.m[file]
	if c == nil {
		c = make(chan struct{}, 1)
		locks.m[file] = c
	}
	locks.Unlock()
	select {
	case c <- struct{}{}:
		return func() { <-c }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func openDB(file string, write bool) (*sql.DB, error) {
	u := url.URL{Scheme: "file", Path: filepath.ToSlash(file), RawQuery: "mode=ro&_pragma=query_only(1)&_pragma=busy_timeout(30000)"}
	if write {
		u.RawQuery = "_txlock=immediate&_pragma=busy_timeout(30000)"
	}
	db, err := sql.Open("sqlite", u.String())
	if err == nil {
		db.SetMaxOpenConns(1)
	}
	return db, err
}

// dbFile is the path of database name, which may not lead out of the
// output directory.
func (p *Provider) dbFile(name string) (string, error) {
	file := filepath.Join(p.dir, filepath.FromSlash(name))
	if !provkit.Within(provkit.Resolved(file), provkit.Resolved(p.dir)) {
		return "", fmt.Errorf("%s leads out of %s", file, p.dir)
	}
	if _, err := p.readable(file); err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	return file, nil
}

func loadTable(p *Provider, ctx context.Context, prior, cfg cty.Value) (vals map[string]cty.Value, _ tfplugin.Diagnostics, err error) {
	cols, key, err := tableOf(cfg)
	if err != nil {
		return nil, nil, err
	}
	name, table := provkit.Str(cfg, "database"), provkit.Str(cfg, "table")
	file, err := p.dbFile(name)
	if err != nil {
		return nil, nil, err
	}
	src, err := p.source(ctx, cfg)
	if err != nil {
		return nil, nil, err
	}
	defer src.Close()
	unlock, err := lock(ctx, file)
	if err != nil {
		return nil, nil, err
	}
	defer unlock()
	if err := os.MkdirAll(filepath.Dir(file), 0o750); err != nil {
		return nil, nil, err
	}
	if _, serr := os.Stat(file); errors.Is(serr, os.ErrNotExist) {
		defer func() {
			if err != nil {
				_ = p.removeDB(name)
			}
		}()
	}
	db, err := openDB(file, true)
	if err != nil {
		return nil, nil, err
	}
	defer db.Close()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return nil, nil, fmt.Errorf("%s: %w", file, err)
	}
	defer func() { _ = tx.Rollback() }()
	if prior.IsNull() {
		var n int
		if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_master WHERE name = ? COLLATE NOCASE", table).Scan(&n); err != nil {
			return nil, nil, fmt.Errorf("%s: %w", file, err)
		}
		if n > 0 {
			return nil, nil, fmt.Errorf("%s already has a table %s and this resource did not make it; choose another name or drop it", file, table)
		}
	}
	defs, marks := make([]string, len(cols)), make([]string, len(cols))
	for i, c := range cols {
		defs[i], marks[i] = quote(c.name)+" "+strings.ToUpper(c.typ), "?"
	}
	if len(key) > 0 {
		q := make([]string, len(key))
		for i, k := range key {
			q[i] = quote(k)
		}
		defs = append(defs, "PRIMARY KEY ("+strings.Join(q, ", ")+")")
	}
	for _, s := range []string{"DROP TABLE IF EXISTS " + quote(table), "CREATE TABLE " + quote(table) + " (" + strings.Join(defs, ", ") + ")"} {
		if _, err := tx.ExecContext(ctx, s); err != nil {
			return nil, nil, fmt.Errorf("table %s: %w", table, err)
		}
	}
	ins, err := tx.PrepareContext(ctx, "INSERT INTO "+quote(table)+" VALUES ("+strings.Join(marks, ", ")+")")
	if err != nil {
		return nil, nil, fmt.Errorf("table %s: %w", table, err)
	}
	defer ins.Close()
	var n int64
	err = readRecords(reader{ctx, src}, cols, func(rec []any) error {
		n++
		_, err := ins.ExecContext(ctx, rec...)
		return err
	})
	if err != nil {
		return nil, nil, fmt.Errorf("table %s: %w", table, err)
	}
	if err := tx.Commit(); err != nil {
		return nil, nil, err
	}
	return map[string]cty.Value{"id": cty.StringVal(file + "#" + table), "path": cty.StringVal(file), "rows": cty.NumberIntVal(n)}, nil, nil
}

// removeDB deletes a database file and the folders that leaves empty.
func (p *Provider) removeDB(name string) error {
	root, err := os.OpenRoot(p.dir)
	if err != nil {
		return err
	}
	defer root.Close()
	return removeFiles(root, []string{path.Clean(name)})
}

func dropTable(p *Provider, ctx context.Context, prior cty.Value) error {
	name := provkit.Str(prior, "database")
	file, err := p.dbFile(name)
	if err != nil {
		return err
	}
	unlock, err := lock(ctx, file)
	if err != nil {
		return err
	}
	defer unlock()
	if _, err := os.Stat(file); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	db, err := openDB(file, true)
	if err != nil {
		return err
	}
	var left int
	if _, err = db.ExecContext(ctx, "DROP TABLE IF EXISTS "+quote(provkit.Str(prior, "table"))); err == nil {
		err = db.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_master").Scan(&left)
	}
	if err = errors.Join(err, db.Close()); err != nil {
		return fmt.Errorf("%s: %w", file, err)
	}
	if left == 0 {
		return p.removeDB(name)
	}
	return nil
}

func readTable(p *Provider, ctx context.Context, cur cty.Value) (there, intact bool, err error) {
	file, err := p.dbFile(provkit.Str(cur, "database"))
	if err != nil {
		return false, false, err
	}
	if _, err := os.Stat(file); errors.Is(err, os.ErrNotExist) {
		return false, false, nil
	} else if err != nil {
		return false, false, err
	}
	db, err := openDB(file, false)
	if err != nil {
		return false, false, err
	}
	defer db.Close()
	table := provkit.Str(cur, "table")
	var n int64
	if err := db.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = ? COLLATE NOCASE", table).Scan(&n); err != nil {
		return false, false, fmt.Errorf("%s: %w", file, err)
	}
	if n == 0 {
		return false, false, nil
	}
	if err := db.QueryRowContext(ctx, "SELECT count(*) FROM "+quote(table)).Scan(&n); err != nil {
		return false, false, fmt.Errorf("%s: %w", file, err)
	}
	want, _ := cur.GetAttr("rows").AsBigFloat().Int64()
	return true, n == want, nil
}

// oneQuery accepts a single statement that only reads. The driver runs
// every statement it is given, and ATTACH would open other files, mcpd's
// database among them, whatever mode the first one was opened in.
func oneQuery(q string) error {
	word, ended := "", false
	for i := 0; i < len(q); {
		skip := func(end string, from int) int {
			if j := strings.Index(q[from:], end); j >= 0 {
				return from + j + len(end)
			}
			return len(q)
		}
		c := q[i]
		switch {
		case c == 0:
			return errors.New("sql has a zero byte")
		case strings.HasPrefix(q[i:], "--"):
			i = skip("\n", i)
			continue
		case strings.HasPrefix(q[i:], "/*"):
			i = skip("*/", i+2)
			continue
		case strings.IndexByte(" \t\r\n\f", c) >= 0:
			i++
			continue
		case ended:
			return errors.New("sql has more than one statement")
		case c == ';':
			ended = true
			i++
			continue
		}
		if word == "" {
			j := i
			for j < len(q) && (q[j]|0x20) >= 'a' && (q[j]|0x20) <= 'z' {
				j++
			}
			word = strings.ToUpper(q[i:j])
			if word != "SELECT" && word != "WITH" && word != "VALUES" {
				return errors.New("sql: want a SELECT, WITH or VALUES statement")
			}
			i = j
			continue
		}
		switch c {
		case '\'', '"', '`': // a doubled quote reads as two strings in a row
			i = skip(string(c), i+1)
		case '[':
			i = skip("]", i+1)
		default:
			i++
		}
	}
	if word == "" {
		return errors.New("sql is empty")
	}
	return nil
}

func (p *Provider) query(ctx context.Context, cfg cty.Value) (map[string]cty.Value, error) {
	q := provkit.Str(cfg, "sql")
	if err := oneQuery(q); err != nil {
		return nil, err
	}
	maxRows, err := provkit.Number(cfg, "max_rows", defaultQueryRows)
	if err != nil {
		return nil, err
	}
	src, err := p.open(provkit.Str(cfg, "database"))
	if err != nil {
		return nil, fmt.Errorf("database: %w", err)
	}
	src.Close()
	db, err := openDB(src.Name(), false)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	var args []any
	if a := cfg.GetAttr("args"); !a.IsNull() {
		for _, v := range a.AsValueSlice() {
			if v.IsNull() {
				args = append(args, nil)
			} else {
				args = append(args, v.AsString())
			}
		}
	}
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	res, err := db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("query: %w", err)
	}
	defer res.Close()
	names, err := res.Columns()
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	cols, colVals := make([]column, len(names)), make([]cty.Value, len(names))
	for i, n := range names {
		if seen[n] {
			return nil, fmt.Errorf("two result columns are called %q; name one with AS", n)
		}
		seen[n], cols[i], colVals[i] = true, column{name: n}, cty.StringVal(n)
	}
	var text strings.Builder
	w, err := newRecordWriter(&text, cols)
	if err != nil {
		return nil, err
	}
	var rows []cty.Value
	vals, ptrs := make([]any, len(names)), make([]any, len(names))
	for i := range vals {
		ptrs[i] = &vals[i]
	}
	size := 0
	for res.Next() {
		if int64(len(rows)) == maxRows {
			return nil, fmt.Errorf("query: more than %d rows; add a LIMIT, or raise max_rows", maxRows)
		}
		if err := res.Scan(ptrs...); err != nil {
			return nil, err
		}
		row := map[string]cty.Value{}
		for i, v := range vals {
			var s string
			switch x := v.(type) {
			case nil:
				row[names[i]] = cty.NullVal(cty.String)
				continue
			case int64:
				s = strconv.FormatInt(x, 10)
			case float64:
				s = strconv.FormatFloat(x, 'g', -1, 64)
			case []byte:
				s = base64.StdEncoding.EncodeToString(x)
				vals[i] = s
			case time.Time: // columns other programs declared as dates
				s = x.Format(time.RFC3339Nano)
				vals[i] = s
			default:
				s = fmt.Sprint(x)
			}
			if !utf8.ValidString(s) {
				return nil, fmt.Errorf("query: column %s has text that is not UTF-8", names[i])
			}
			size += len(s)
			row[names[i]] = cty.StringVal(s)
		}
		if size > maxQueryBytes {
			return nil, fmt.Errorf("query: the result is over %d bytes; select less", maxQueryBytes)
		}
		if err := finite(vals); err != nil {
			return nil, err
		}
		if err := w.write(vals); err != nil {
			return nil, err
		}
		rows = append(rows, cty.MapVal(row))
	}
	if err := errors.Join(res.Err(), w.w.Flush()); err != nil {
		return nil, fmt.Errorf("query: %w", err)
	}
	js := "[" + strings.ReplaceAll(strings.TrimSuffix(text.String(), "\n"), "\n", ",\n") + "]"
	return map[string]cty.Value{"columns": cty.ListVal(colVals), "rows": provkit.ListOf(cty.Map(cty.String), rows), "json": cty.StringVal(js)}, nil
}
