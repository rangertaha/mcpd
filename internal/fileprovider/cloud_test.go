package fileprovider

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/zclconf/go-cty/cty"

	"github.com/rangertaha/mcpd/internal/provkit"
)

// bucketServer is an object store holding one bucket, "b", that speaks
// enough of a cloud's API for the provider.
type bucketServer struct {
	mu   sync.Mutex
	objs map[string]string
	auth func(*http.Request) bool
}

func (b *bucketServer) put(w http.ResponseWriter, key, body string, fresh bool) bool {
	if _, ok := b.objs[key]; ok && fresh {
		w.WriteHeader(http.StatusPreconditionFailed)
		return false
	}
	b.objs[key] = body
	return true
}

func (b *bucketServer) keys(prefix string) []string {
	var out []string
	for k := range b.objs {
		if strings.HasPrefix(k, prefix) {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}

func (b *bucketServer) serve(t *testing.T, h func(w http.ResponseWriter, r *http.Request, body string)) string {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		b.mu.Lock()
		defer b.mu.Unlock()
		if b.auth != nil && !b.auth(r) {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		h(w, r, string(body))
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

const modified = "Fri, 25 Dec 2026 10:00:00 GMT"

// object answers GET and HEAD of one object the way S3 and Azure do.
func (b *bucketServer) object(w http.ResponseWriter, r *http.Request, key, code string) {
	body, ok := b.objs[key]
	if !ok {
		w.Header().Set("x-ms-error-code", code)
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(http.StatusNotFound)
		if r.Method != http.MethodHead {
			fmt.Fprintf(w, "<Error><Code>%s</Code></Error>", code)
		}
		return
	}
	w.Header().Set("Last-Modified", modified)
	w.Header().Set("ETag", `"e"`)
	w.Header().Set("x-ms-creation-time", modified)
	w.Header().Set("Content-Length", fmt.Sprint(len(body)))
	if r.Method != http.MethodHead {
		io.WriteString(w, body)
	}
}

func fakeS3(t *testing.T, b *bucketServer) map[string]cty.Value {
	b.auth = func(r *http.Request) bool {
		return strings.Contains(r.Header.Get("Authorization"), "Credential=AKID/")
	}
	u := b.serve(t, func(w http.ResponseWriter, r *http.Request, body string) {
		key := strings.TrimPrefix(strings.TrimPrefix(r.URL.Path, "/b"), "/")
		switch {
		case r.Method == http.MethodPut:
			if b.put(w, key, body, r.Header.Get("If-None-Match") == "*") {
				w.Header().Set("ETag", `"e"`)
			}
		case r.Method == http.MethodDelete:
			delete(b.objs, key)
			w.WriteHeader(http.StatusNoContent)
		case key == "":
			w.Header().Set("Content-Type", "application/xml")
			fmt.Fprint(w, `<ListBucketResult>`)
			for _, k := range b.keys(r.URL.Query().Get("prefix")) {
				fmt.Fprintf(w, `<Contents><Key>%s</Key><Size>%d</Size><LastModified>2026-12-25T10:00:00Z</LastModified><ETag>"e"</ETag></Contents>`, k, len(b.objs[k]))
			}
			fmt.Fprint(w, `</ListBucketResult>`)
		default:
			b.object(w, r, key, "NoSuchKey")
		}
	})
	return map[string]cty.Value{"storage": s("s3"), "endpoint": s(u), "access_key_id": s("AKID"), "secret_access_key": s("sk")}
}

func fakeAzure(t *testing.T, b *bucketServer) map[string]cty.Value {
	b.auth = func(r *http.Request) bool {
		return strings.HasPrefix(r.Header.Get("Authorization"), "SharedKey acct:")
	}
	blocks := map[string]string{}
	u := b.serve(t, func(w http.ResponseWriter, r *http.Request, body string) {
		key := strings.TrimPrefix(strings.TrimPrefix(r.URL.Path, "/b"), "/")
		q := r.URL.Query()
		switch {
		case r.Method == http.MethodPut && q.Get("comp") == "block":
			blocks[q.Get("blockid")] = body
			w.WriteHeader(http.StatusCreated)
		case r.Method == http.MethodPut:
			if q.Get("comp") == "blocklist" {
				ids := strings.Split(body, "<Latest>")[1:]
				body = ""
				for _, id := range ids {
					id, _, _ = strings.Cut(id, "<")
					body += blocks[id]
				}
			}
			if b.put(w, key, body, r.Header.Get("If-None-Match") == "*") {
				w.WriteHeader(http.StatusCreated)
			}
		case r.Method == http.MethodDelete:
			delete(b.objs, key)
			w.WriteHeader(http.StatusAccepted)
		case key == "":
			w.Header().Set("Content-Type", "application/xml")
			fmt.Fprint(w, `<?xml version="1.0"?><EnumerationResults><Blobs>`)
			for _, k := range b.keys(q.Get("prefix")) {
				fmt.Fprintf(w, `<Blob><Name>%s</Name><Properties><Last-Modified>%s</Last-Modified><Etag>e</Etag><Content-Length>%d</Content-Length></Properties></Blob>`, k, modified, len(b.objs[k]))
			}
			fmt.Fprint(w, `</Blobs><NextMarker/></EnumerationResults>`)
		default:
			b.object(w, r, key, "BlobNotFound")
		}
	})
	return map[string]cty.Value{"storage": s("azure"), "endpoint": s(u), "account_name": s("acct"),
		"account_key": s(base64.StdEncoding.EncodeToString([]byte("key")))}
}

func fakeGCS(t *testing.T, b *bucketServer) map[string]cty.Value {
	// The storage client sends no credentials to an emulator, so this
	// covers the requests but not the sign-in.
	meta := func(k string) map[string]any {
		return map[string]any{"kind": "storage#object", "bucket": "b", "name": k, "size": fmt.Sprint(len(b.objs[k])),
			"updated": "2026-12-25T10:00:00Z", "generation": "1", "metageneration": "1", "etag": "e"}
	}
	u := b.serve(t, func(w http.ResponseWriter, r *http.Request, body string) {
		q := r.URL.Query()
		w.Header().Set("Content-Type", "application/json")
		_, key, isObj := strings.Cut(r.URL.EscapedPath(), "/b/b/o/")
		if isObj {
			key, _ = url.PathUnescape(key)
		} else if k, ok := strings.CutPrefix(r.URL.Path, "/b/"); ok && !strings.HasPrefix(r.URL.Path, "/b/b/o") {
			b.object(w, r, k, "NoSuchKey") // the download address: /BUCKET/OBJECT
			return
		}
		switch {
		case r.URL.Path == "/token":
			fmt.Fprint(w, `{"access_token":"tok","token_type":"Bearer","expires_in":3600}`)
		case r.Method == http.MethodPost:
			_, params, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
			mr := multipart.NewReader(strings.NewReader(body), params["boundary"])
			var parts []string
			for {
				p, err := mr.NextPart()
				if err != nil {
					break
				}
				c, _ := io.ReadAll(p)
				parts = append(parts, string(c))
			}
			var m struct{ Name string }
			if len(parts) != 2 || json.Unmarshal([]byte(parts[0]), &m) != nil {
				t.Errorf("gcs upload: %q", parts)
				return
			}
			if m.Name == "" {
				m.Name = q.Get("name")
			}
			if b.put(w, m.Name, parts[1], q.Get("ifGenerationMatch") == "0") {
				_ = json.NewEncoder(w).Encode(meta(m.Name))
			}
		case !isObj:
			items := []any{}
			for _, k := range b.keys(q.Get("prefix")) {
				items = append(items, meta(k))
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"kind": "storage#objects", "items": items})
		case b.objs[key] == "":
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprint(w, `{"error":{"code":404,"message":"No such object"}}`)
		case r.Method == http.MethodDelete:
			delete(b.objs, key)
			w.WriteHeader(http.StatusNoContent)
		case q.Get("alt") == "media":
			b.object(w, r, key, "NoSuchKey")
		default:
			_ = json.NewEncoder(w).Encode(meta(key))
		}
	})
	t.Setenv("STORAGE_EMULATOR_HOST", strings.TrimPrefix(u, "http://"))
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	der, _ := x509.MarshalPKCS8PrivateKey(key)
	creds, _ := json.Marshal(map[string]string{"type": "service_account", "client_email": "a@b", "token_uri": u + "/token",
		"private_key": string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))})
	return map[string]cty.Value{"storage": s("gcs"), "credentials_json": s(string(creds))}
}

// Every bucket backend stores, reads, lists, protects and deletes files
// through its real client.
func TestBuckets(t *testing.T) {
	for name, fake := range map[string]func(*testing.T, *bucketServer) map[string]cty.Value{"s3": fakeS3, "gcs": fakeGCS, "azure": fakeAzure} {
		t.Run(name, func(t *testing.T) {
			b := &bucketServer{objs: map[string]string{"in/taken": "theirs"}}
			cfg := fake(t, b)
			cfg["bucket"], cfg["prefix"] = s("b"), s("in")
			x := open(t, cfg)
			srv := site(t, map[string]string{"/f.txt": "one", "/d/": `<a href="a">a</a><a href="s/b">b</a>`, "/d/a": "A", "/d/s/b": "BB"})

			st := x.must(download, cty.NilVal, map[string]cty.Value{"url": s(srv.URL + "/f.txt")})
			if b.objs["in/f.txt"] != "one" || !st.GetAttr("path").IsNull() || !strings.HasSuffix(provkit.Str(st, "location"), "b/in/f.txt") {
				t.Fatalf("stored %v, state %#v", b.objs, st)
			}
			if got := x.read(download, st); !got.RawEquals(st) {
				t.Fatalf("read: %#v", got)
			}
			_, err := x.apply(download, cty.NilVal, map[string]cty.Value{"url": s(srv.URL + "/f.txt"), "name": s("taken")})
			x.refused(err, "already exists")
			if err := x.p.st.put(context.Background(), "taken", "provider.go", "", true); err == nil || b.objs["in/taken"] != "theirs" {
				t.Fatalf("overwrote another's file: %v", err)
			}

			res, err := x.p.ReadData(context.Background(), "file_content", object(x.p.schema.DataSources["file_content"].Block, map[string]cty.Value{"name": s("f.txt")}))
			if err != nil || provkit.Str(res.State, "content") != "one" {
				t.Fatalf("content: %#v %v", res.State, err)
			}

			dir := x.must(folder, cty.NilVal, map[string]cty.Value{"url": s(srv.URL + "/d/")})
			if b.objs["in/d/a"] != "A" || b.objs["in/d/s/b"] != "BB" {
				t.Fatalf("stored %v", b.objs)
			}
			if got := x.read(folder, dir); !got.RawEquals(dir) {
				t.Fatalf("read: %#v", got)
			}
			res, err = x.p.ReadData(context.Background(), "file_list", object(x.p.schema.DataSources["file_list"].Block, map[string]cty.Value{"folder": s("d")}))
			if err != nil || res.State.GetAttr("files").LengthInt() != 2 {
				t.Fatalf("list: %#v %v", res.State, err)
			}

			// Losing access is an error, not a lost file.
			auth := b.auth
			b.mu.Lock()
			b.auth = func(*http.Request) bool { return false }
			b.mu.Unlock()
			if res, err := x.p.Read(context.Background(), download, st, nil); err == nil {
				t.Fatalf("read without access: %#v", res.State)
			}
			if res, err := x.p.Read(context.Background(), folder, dir, nil); err == nil {
				t.Fatalf("read without access: %#v", res.State)
			}
			if _, err := x.apply(download, st, nil); err == nil {
				t.Fatal("delete without access reported as done")
			}
			b.mu.Lock()
			b.auth = auth
			b.mu.Unlock()

			// The folder now belongs to another storage: replace it, and
			// leave the old files rather than delete the wrong ones.
			other := open(t, nil)
			vals := object(x.p.schema.Resources[folder].Block, map[string]cty.Value{"url": s(srv.URL + "/d/")})
			pl, err := other.p.Plan(context.Background(), folder, dir, vals, nil)
			if err != nil || len(pl.RequiresReplace) != 1 {
				t.Fatalf("storage change: %+v %v", pl, err)
			}

			x.must(folder, dir, nil)
			x.must(download, st, nil)
			if len(b.objs) != 1 {
				t.Fatalf("left: %v", b.objs)
			}
			if !x.read(download, st).IsNull() || !x.read(folder, dir).IsNull() {
				t.Fatal("deleted files still in state")
			}
		})
	}
}
