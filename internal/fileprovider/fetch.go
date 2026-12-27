package fileprovider

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/net/html"

	"github.com/rangertaha/mcpd/internal/provkit"
)

// Limits used unless the resource sets its own.
const (
	defaultMaxSize  = 5 << 30
	defaultTimeout  = time.Hour
	defaultDepth    = 5
	defaultMaxFiles = 1000
	maxPage         = 16 << 20 // largest page read for links
)

// fetched is one downloaded file, spooled on disk.
type fetched struct {
	name        string // in the storage
	url         string
	tmp         string
	size        int64
	sha256      string
	contentType string
}

// fetcher downloads over HTTP into a spool directory.
type fetcher struct {
	client  *http.Client
	headers map[string]string
	origin  string // scheme://host the headers are for
	dir     string
	left    int64 // bytes still allowed
	max     int64
	n       int
}

func origin(u *url.URL) string { return strings.ToLower(u.Scheme + "://" + u.Host) }

func newFetcher(start *url.URL, dir string, headers map[string]string, maxSize int64) *fetcher {
	f := &fetcher{headers: headers, origin: origin(start), dir: dir, left: maxSize, max: maxSize}
	d := &net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second, Control: refuseLinkLocal}
	f.client = &http.Client{
		Transport: &http.Transport{
			Proxy: http.ProxyFromEnvironment, DialContext: d.DialContext, ForceAttemptHTTP2: true,
			TLSHandshakeTimeout: 30 * time.Second, ResponseHeaderTimeout: 2 * time.Minute, IdleConnTimeout: 30 * time.Second,
			DisableCompression: true, // store the bytes as served, so checksums match
		},
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return errors.New("too many redirects")
			}
			if req.URL.Scheme != "http" && req.URL.Scheme != "https" {
				return fmt.Errorf("redirected to a %s URL", req.URL.Scheme)
			}
			// net/http drops only the headers it knows are credentials.
			if origin(req.URL) != f.origin {
				for k := range f.headers {
					req.Header.Del(k)
				}
			}
			return nil
		},
	}
	return f
}

// refuseLinkLocal keeps downloads away from link-local addresses, where
// clouds serve a machine's credentials (169.254.169.254).
func refuseLinkLocal(_, address string, _ syscall.RawConn) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return err
	}
	host, _, _ = strings.Cut(host, "%")
	if ip := net.ParseIP(host); ip == nil || ip.IsLinkLocalUnicast() || ip.Equal(net.ParseIP("fd00:ec2::254")) {
		return fmt.Errorf("%s is a link-local address, which downloads may not reach", host)
	}
	return nil
}

// parseURL parses a website address to download from.
func parseURL(s string) (*url.URL, error) {
	u, err := url.Parse(s)
	if err != nil {
		return nil, errors.New("url: not a valid URL")
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, errors.New("url: want an http or https URL")
	}
	if u.User != nil {
		return nil, errors.New("url: credentials in a URL would be stored; give them in headers")
	}
	u.Fragment, u.RawFragment = "", ""
	return u, nil
}

// shown is u without its query, which may be a signature.
func shown(u *url.URL) string {
	c := *u
	c.RawQuery, c.User = "", nil
	return c.String()
}

// statusError is an answer other than 200.
type statusError struct {
	url    string
	code   int
	status string
}

func (e *statusError) Error() string { return fmt.Sprintf("%s: %s", e.url, e.status) }

// get downloads u into the spool. final is its URL after redirects.
func (f *fetcher) get(ctx context.Context, u *url.URL) (out fetched, final *url.URL, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return out, nil, fmt.Errorf("%s: invalid request", shown(u))
	}
	req.Header.Set("User-Agent", "mcpd")
	if origin(u) == f.origin {
		for k, v := range f.headers {
			req.Header.Set(k, v)
		}
	}
	resp, err := f.client.Do(req)
	if err != nil {
		var ue *url.Error // its text has the whole URL
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return out, nil, fmt.Errorf("%s: %w", shown(u), err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return out, nil, &statusError{shown(u), resp.StatusCode, resp.Status}
	}
	if resp.ContentLength > f.left {
		return out, nil, f.tooBig()
	}
	f.n++
	tmp, err := os.OpenFile(filepath.Join(f.dir, strconv.Itoa(f.n)), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return out, nil, err
	}
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(tmp, h), io.LimitReader(resp.Body, f.left+1))
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return out, nil, fmt.Errorf("%s: %w", shown(u), err)
	}
	if n > f.left {
		return out, nil, f.tooBig()
	}
	f.left -= n
	return fetched{url: shown(u), tmp: tmp.Name(), size: n, sha256: hex.EncodeToString(h.Sum(nil)),
		contentType: resp.Header.Get("Content-Type")}, resp.Request.URL, nil
}

func (f *fetcher) tooBig() error {
	return fmt.Errorf("the download is larger than max_size (%d bytes)", f.max)
}

// crawl is a folder download: every file linked below a URL.
type crawl struct {
	include, exclude []string
	depth, maxFiles  int
	listings         bool // also keep the pages of folders, as index.html
}

// wanted applies include and exclude to a file's path in the folder. A
// pattern without a slash matches the file name in any folder.
func (c crawl) wanted(rel string) bool {
	match := func(pats []string) bool {
		for _, p := range pats {
			t := rel
			if !strings.Contains(p, "/") {
				t = path.Base(rel)
			}
			if ok, _ := path.Match(p, t); ok {
				return true
			}
		}
		return false
	}
	return (len(c.include) == 0 || match(c.include)) && !match(c.exclude)
}

// run follows links breadth first from start, staying below it on the
// same site. skipped lists links that no longer work (4xx answers).
func (c crawl) run(ctx context.Context, f *fetcher, start *url.URL) (files []fetched, skipped []string, err error) {
	type item struct {
		u     *url.URL
		depth int
	}
	root := start
	queue := []item{{start, 0}}
	seen := map[string]bool{start.EscapedPath(): true}
	for len(queue) > 0 {
		it := queue[0]
		queue = queue[1:]
		isStart := it.u == start
		rel := strings.TrimPrefix(it.u.Path, root.Path)
		folder := isStart || strings.HasSuffix(it.u.Path, "/")
		if !folder {
			// Pages are fetched for their links even if not wanted, but
			// only what looks like a page.
			if ext := strings.ToLower(path.Ext(rel)); !c.wanted(rel) && ext != "" && ext != ".html" && ext != ".htm" {
				continue
			}
		}
		got, final, err := f.get(ctx, it.u)
		if err != nil {
			var se *statusError
			if !isStart && errors.As(err, &se) && se.code >= 400 && se.code < 500 && se.code != http.StatusTooManyRequests {
				skipped = append(skipped, se.Error())
				continue
			}
			return nil, nil, err
		}
		if isStart {
			// The site may have moved the folder (http to https, say).
			root = &url.URL{Scheme: final.Scheme, Host: final.Host, Path: final.Path}
			if !strings.HasSuffix(root.Path, "/") {
				root.Path = path.Dir(root.Path)
				if root.Path != "/" {
					root.Path += "/"
				}
			}
			seen[root.EscapedPath()] = true
			rel = ""
		}
		mt, _, _ := mime.ParseMediaType(got.contentType)
		page := mt == "text/html" || mt == "application/xhtml+xml"
		if isStart && !page {
			return nil, nil, fmt.Errorf("%s is not a web page with links (%s); use file_download for one file", shown(it.u), mt)
		}
		if page && it.depth < c.depth && origin(final) == origin(root) && strings.HasPrefix(final.Path, root.Path) {
			links, err := linksIn(got.tmp, final)
			if err != nil {
				return nil, nil, fmt.Errorf("%s: %w", shown(it.u), err)
			}
			for _, l := range links {
				// Links with a query are the sort orders of a listing, or
				// pages made on request without end.
				if origin(l) != origin(root) || !strings.HasPrefix(l.Path, root.Path) || l.RawQuery != "" || seen[l.EscapedPath()] {
					continue
				}
				seen[l.EscapedPath()] = true
				queue = append(queue, item{l, it.depth + 1})
			}
		}
		if folder {
			if !c.listings {
				_ = os.Remove(got.tmp)
				continue
			}
			rel += "index.html"
		}
		if !c.wanted(rel) {
			_ = os.Remove(got.tmp)
			continue
		}
		if err := provkit.CheckName(rel); err != nil {
			return nil, nil, fmt.Errorf("%s: %w", shown(it.u), err)
		}
		if len(files) >= c.maxFiles {
			return nil, nil, fmt.Errorf("the folder has more than max_files (%d) files", c.maxFiles)
		}
		got.name = rel
		files = append(files, got)
	}
	names := map[string]bool{}
	for _, x := range files {
		if names[x.name] {
			return nil, nil, fmt.Errorf("two links are both stored as %s", x.name)
		}
		names[x.name] = true
	}
	return files, skipped, nil
}

// linksIn returns the addresses a page links to or includes, resolved
// against its own.
func linksIn(file string, base *url.URL) ([]*url.URL, error) {
	fh, err := os.Open(file)
	if err != nil {
		return nil, err
	}
	defer fh.Close()
	var out []*url.URL
	z := html.NewTokenizer(io.LimitReader(fh, maxPage))
	for {
		switch z.Next() {
		case html.ErrorToken:
			if err := z.Err(); !errors.Is(err, io.EOF) {
				return nil, err
			}
			return out, nil
		case html.StartTagToken, html.SelfClosingTagToken:
			t := z.Token()
			for _, a := range t.Attr {
				link := a.Key == "href" && (t.Data == "a" || t.Data == "link" || t.Data == "base") ||
					a.Key == "src" && (t.Data == "img" || t.Data == "script" || t.Data == "source" || t.Data == "video" || t.Data == "audio")
				if !link {
					continue
				}
				u, err := base.Parse(strings.TrimSpace(a.Val))
				if err != nil {
					continue
				}
				if t.Data == "base" {
					base = u
					continue
				}
				if u.Path == "" {
					u.Path = "/"
				}
				u.Fragment, u.RawFragment = "", ""
				out = append(out, u)
			}
		}
	}
}
