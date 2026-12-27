package cli

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const pipelineSpec = `{
  "resources": {
    "raw":      {"type": "file_download", "config": {"url": "URL/orders.csv.gz", "name": "raw/orders/orders.csv.gz", "detect_changes": true}},
    "csv":      {"type": "unpack_file", "config": {"source": "${resource.raw.path}", "source_sha256": "${resource.raw.sha256}", "name": "staged/orders/orders.csv"}},
    "records":  {"type": "csv_records", "config": {"source": "${resource.csv.path}", "source_sha256": "${resource.csv.sha256}"}},
    "orders":   {"type": "sqlite_table", "config": {"database": "warehouse/sales.db", "table": "orders", "source": "${resource.records.path}", "source_sha256": "${resource.records.sha256}", "columns": "${resource.records.columns}"}},
    "stats":    {"type": "dataframe_stats", "config": {"source": "${resource.records.path}", "source_sha256": "${resource.records.sha256}", "columns": "${resource.records.columns}"}},
    "by_state": {"type": "dataframe_summary", "config": {"source": "${resource.records.path}", "source_sha256": "${resource.records.sha256}", "columns": "${resource.records.columns}",
                 "group_by": ["state"], "aggregates": ["sum(qty) as total", "mean(qty) as average"], "sort_by": ["-total"]}},
    "stats_table":   {"type": "sqlite_table", "config": {"database": "warehouse/sales.db", "table": "order_stats", "source": "${resource.stats.path}", "source_sha256": "${resource.stats.sha256}", "columns": "${resource.stats.result_columns}"}},
    "summary_table": {"type": "sqlite_table", "config": {"database": "warehouse/sales.db", "table": "orders_by_state", "primary_key": ["state"], "source": "${resource.by_state.path}", "source_sha256": "${resource.by_state.sha256}", "columns": "${resource.by_state.result_columns}"}}
  },
  "data": {
    "top":  {"type": "sqlite_query", "config": {"database": "${resource.summary_table.path}", "sql": "SELECT state, total FROM orders_by_state ORDER BY total DESC LIMIT 1"}},
    "mean": {"type": "sqlite_query", "config": {"database": "${resource.stats_table.path}", "sql": "SELECT min, max, mean FROM order_stats WHERE \"column\" = ?", "args": ["qty"]}}
  },
  "outputs": {"top": {"value": "${data.top.json}"}, "stats": {"value": "${data.mean.json}"}, "mean": {"value": "${resource.stats.stats.1.mean}"}}
}`

// Download, uncompress, extract, load, analyse and query; then the same
// again when the file on the website changes.
func TestPipeline(t *testing.T) {
	e := newEnv(t)
	e.ok("", "init", "--yes")
	body := "state,qty\nNY,1\nCA,5\nNY,3\n"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		var b bytes.Buffer
		z := gzip.NewWriter(&b)
		_, _ = z.Write([]byte(body))
		_ = z.Close()
		_, _ = w.Write(b.Bytes())
	}))
	defer srv.Close()
	e.ok(strings.ReplaceAll(pipelineSpec, "URL", srv.URL), "plan", "create", "etl", "-f", "-")
	run := func(what string) string {
		t.Helper()
		var rep struct {
			Outputs map[string]any
			Nodes   []struct{ Address, Action string }
		}
		out := e.ok("", "--json", "plan", "apply", "etl", "--yes")
		if err := json.Unmarshal([]byte(out), &rep); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
		for _, n := range rep.Nodes {
			if strings.HasPrefix(n.Address, "resource.") && n.Action != what {
				t.Fatalf("%s: %s, want %s", n.Address, n.Action, what)
			}
		}
		b, _ := json.Marshal(rep.Outputs)
		return string(b)
	}
	want := func(got, want string) {
		t.Helper()
		if got != want {
			t.Fatalf("outputs %s, want %s", got, want)
		}
	}
	e.ok("", "plan", "preview", "etl")
	want(run("create"), `{"mean":3,"stats":"[{\"min\":1,\"max\":5,\"mean\":3}]","top":"[{\"state\":\"CA\",\"total\":5}]"}`)
	files := filepath.Join(e.base, "s", "files")
	for _, f := range []string{"raw/orders/orders.csv.gz", "staged/orders/orders.csv", "staged/orders/orders.jsonl", "warehouse/sales.db"} {
		if _, err := os.Stat(filepath.Join(files, f)); err != nil {
			t.Error(err)
		}
	}
	run("no-op")

	body += "NY,7\n"
	if out := e.ok("", "--json", "plan", "preview", "etl"); !strings.Contains(out, "changed on the website") {
		t.Fatalf("change not shown: %s", out)
	}
	want(run("update"), `{"mean":4,"stats":"[{\"min\":1,\"max\":7,\"mean\":4}]","top":"[{\"state\":\"NY\",\"total\":11}]"}`)
	run("no-op")

	e.ok("", "plan", "destroy", "etl", "--yes")
	if left, _ := os.ReadDir(files); len(left) > 0 {
		t.Fatalf("left after destroy: %v", left)
	}
}

// file_content waits for a download it depends on in a preview.
func TestPreviewContent(t *testing.T) {
	e := newEnv(t)
	e.ok("", "init", "--yes")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("x")) }))
	defer srv.Close()
	e.ok(`{"resources": {"f": {"type": "file_download", "config": {"url": "`+srv.URL+`/f%20%25.txt"}}},
		"data": {"c": {"type": "file_content", "config": {"name": "${resource.f.location}"}}}}`, "plan", "create", "p", "-f", "-")
	e.ok("", "plan", "preview", "p")
	e.ok("", "plan", "apply", "p", "--yes")
}

// sqlite_query cannot read mcpd's state, wherever its database is.
func TestQueryOwnDatabase(t *testing.T) {
	e := newEnv(t)
	e.ok("", "init", "--yes")
	db := filepath.Join(t.TempDir(), "elsewhere.db")
	if err := os.WriteFile(filepath.Join(e.base, "c", "config.hcl"), []byte(`database = "sqlite://`+db+`"`), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{db, filepath.Join(e.base, "s", "mcpd.db")} {
		if out, errs, code := e.run("", "p", "sqlite", "query", "read", "--database", f, "--sql", "SELECT name FROM secrets"); code == 0 || !strings.Contains(errs+out, "is mcpd's own") {
			t.Errorf("%s: exit %d: %s%s", f, code, out, errs)
		}
	}
}
