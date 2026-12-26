package cli

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A small ETL pipeline: extract a file from a website, transform it and
// load the result. It follows the source when told to, and destroying it
// removes what it stored.
func TestFileETL(t *testing.T) {
	e := newEnv(t)
	e.ok("", "init", "--yes")
	e.ok("", "plugin", "install", buildTestProvider(t), "--name", "mcpdtest")
	body := "id,qty\n1,2\n"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(body)) }))
	defer srv.Close()
	out := filepath.Join(t.TempDir(), "out.txt")
	save := func(day string) {
		spec, err := json.Marshal(map[string]any{
			"resources": map[string]any{
				"extract": map[string]any{"type": "file_download", "config": map[string]any{"url": srv.URL + "/orders.csv", "triggers": map[string]any{"day": day}}},
				"load":    map[string]any{"type": "mcpdtest_file", "config": map[string]any{"filename": out, "content": "${data.transform.output}"}},
			},
			"data": map[string]any{
				"raw":       map[string]any{"type": "file_content", "config": map[string]any{"name": "${resource.extract.name}"}},
				"transform": map[string]any{"type": "mcpdtest_echo", "config": map[string]any{"input": "${data.raw.content}"}},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		verb := "update"
		if day == "1" {
			verb = "create"
		}
		e.ok(string(spec), "plan", verb, "etl", "-f", "-")
		e.ok("", "plan", "apply", "etl", "--yes")
	}
	loaded := func(want string) {
		t.Helper()
		if b, err := os.ReadFile(out); err != nil || string(b) != want {
			t.Fatalf("loaded %q %v, want %q", b, err, want)
		}
	}
	save("1")
	loaded("echo: id,qty\n1,2\n")
	stored := filepath.Join(e.base, "s", "files", "orders.csv")
	if _, err := os.Stat(stored); err != nil {
		t.Fatal(err)
	}
	body = "id,qty\n1,3\n"
	save("2")
	loaded("echo: id,qty\n1,3\n")
	e.ok("", "plan", "destroy", "etl", "--yes")
	if _, err := os.Stat(stored); !os.IsNotExist(err) {
		t.Fatalf("still stored: %v", err)
	}
}

// The README's commands: downloads by flag, and a bucket kept as a profile
// with its key given as a secret.
func TestFileCommands(t *testing.T) {
	e := newEnv(t)
	e.ok("", "init", "--yes")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/logs/" {
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte(`<a href="a.gz">a</a><a href="b.txt">b</a>`))
			return
		}
		_, _ = w.Write([]byte("x"))
	}))
	defer srv.Close()
	e.ok("", "p", "file", "download", "create", "--ref", "data", "--url", srv.URL+"/data.csv")
	e.ok("", "p", "file", "folder", "create", "--ref", "logs", "--url", srv.URL+"/logs/", "--include", "*.gz")
	if fs, _ := os.ReadDir(filepath.Join(e.base, "s", "files", "logs")); len(fs) != 1 || fs[0].Name() != "a.gz" {
		t.Fatalf("stored: %v", fs)
	}

	var got []string
	s3 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = append(got, r.Method+" "+r.URL.Path)
		if r.Method == http.MethodHead {
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer s3.Close()
	e.ok("sk-0123456789", "secret", "set", "file/aws_key")
	bucket := []string{"--storage", "s3", "--bucket", "b", "--region", "us-east-1", "--endpoint", s3.URL, "--access-key-id", "AKIA", "--secret-access-key", "secret://aws_key"}
	e.ok("", append(append([]string{"p", "file", "--profile", "lake"}, bucket...), "configure")...)
	e.ok("", "p", "file", "--profile", "lake", "download", "create", "--ref", "big", "--url", srv.URL+"/big.zip")
	if s := strings.Join(got, ","); !strings.Contains(s, "PUT /b/big.zip") {
		t.Fatalf("requests: %s", s)
	}

	// Without --profile it becomes the default, for plans too.
	e.ok("", append(append([]string{"p", "file"}, bucket...), "configure")...)
	e.ok("", "p", "file", "download", "create", "--ref", "two", "--url", srv.URL+"/two.zip")
	e.ok(`{"resources": {"d": {"type": "file_download", "config": {"url": "`+srv.URL+`/three.zip"}}}}`, "plan", "create", "dl", "-f", "-")
	e.ok("", "plan", "apply", "dl", "--yes")
	if s := strings.Join(got, ","); !strings.Contains(s, "PUT /b/two.zip") || !strings.Contains(s, "PUT /b/three.zip") {
		t.Fatalf("requests: %s", s)
	}
}
