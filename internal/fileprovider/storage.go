package fileprovider

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/Azure/azure-sdk-for-go/sdk/azidentity"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/container"
	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"gocloud.dev/blob"
	"gocloud.dev/blob/azureblob"
	"gocloud.dev/blob/fileblob"
	"gocloud.dev/blob/gcsblob"
	"gocloud.dev/blob/s3blob"
	"gocloud.dev/gcerrors"
	"gocloud.dev/gcp"
	"golang.org/x/oauth2/google"
	"google.golang.org/api/googleapi"
)

// Storage backends.
const (
	storageLocal = "local"
	storageS3    = "s3"
	storageGCS   = "gcs"
	storageAzure = "azure"
)

// settings is the provider configuration: where downloads are stored.
type settings struct {
	storage, directory, bucket, prefix, region, endpoint string
	accessKeyID, secretAccessKey, sessionToken           string // s3
	credentialsJSON                                      string // gcs
	accountName, accountKey, sasToken                    string // azure
}

// uses lists the settings each backend takes; giving another one is an
// error, so a bucket without storage = "s3" does not quietly mean local.
var uses = map[string]map[string]bool{
	storageLocal: {"directory": true},
	storageS3:    {"bucket": true, "prefix": true, "region": true, "endpoint": true, "access_key_id": true, "secret_access_key": true, "session_token": true},
	storageGCS:   {"bucket": true, "prefix": true, "credentials_json": true},
	storageAzure: {"bucket": true, "prefix": true, "endpoint": true, "account_name": true, "account_key": true, "sas_token": true},
}

func (s settings) validate() error {
	allowed, ok := uses[s.storage]
	if !ok {
		return fmt.Errorf("storage %q: want local, s3, gcs or azure", s.storage)
	}
	for _, f := range []struct{ name, val string }{
		{"directory", s.directory}, {"bucket", s.bucket}, {"prefix", s.prefix}, {"region", s.region}, {"endpoint", s.endpoint},
		{"access_key_id", s.accessKeyID}, {"secret_access_key", s.secretAccessKey}, {"session_token", s.sessionToken},
		{"credentials_json", s.credentialsJSON}, {"account_name", s.accountName}, {"account_key", s.accountKey}, {"sas_token", s.sasToken},
	} {
		if f.val != "" && !allowed[f.name] {
			return fmt.Errorf("%s does not apply to %s storage", f.name, s.storage)
		}
	}
	if s.storage == storageLocal {
		if s.directory != "" && !filepath.IsAbs(s.directory) {
			return fmt.Errorf("directory %q: want an absolute path", s.directory)
		}
		return nil
	}
	if s.bucket == "" {
		return fmt.Errorf("%s storage needs a bucket", s.storage)
	}
	if s.prefix != "" {
		if err := checkName(strings.TrimSuffix(s.prefix, "/")); err != nil {
			return fmt.Errorf("prefix: %w", err)
		}
	}
	if s.endpoint != "" {
		u, err := url.Parse(s.endpoint)
		if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.User != nil || u.RawQuery != "" {
			return errors.New("endpoint: want an http or https URL without credentials or a query")
		}
	}
	if (s.accessKeyID == "") != (s.secretAccessKey == "") || (s.sessionToken != "" && s.accessKeyID == "") {
		return errors.New("give access_key_id and secret_access_key together")
	}
	if s.storage == storageAzure {
		if s.accountName == "" {
			return errors.New("azure storage needs an account_name")
		}
		if s.accountKey != "" && s.sasToken != "" {
			return errors.New("give account_key or sas_token, not both")
		}
		if s.endpoint != "" && s.accountKey == "" && s.sasToken == "" {
			// The machine's identity is a bearer token: whoever runs the
			// endpoint could use it.
			return errors.New("an azure endpoint needs account_key or sas_token")
		}
	}
	return nil
}

// stored is the open storage.
type stored struct {
	b    *blob.Bucket
	root string // local directory, or "" for a bucket
	base string // URL of the storage, ending in /; names follow
}

// open opens the storage. It makes no request to the backend.
func (s settings) open(ctx context.Context, defaultDir string, protected []string) (*stored, error) {
	prefix := strings.Trim(s.prefix, "/")
	if prefix != "" {
		prefix += "/"
	}
	var out *stored
	switch s.storage {
	case storageLocal:
		dir := s.directory
		if dir == "" {
			dir = defaultDir
		} else if err := outside(dir, protected); err != nil {
			return nil, err
		}
		dir = filepath.Clean(dir)
		if err := os.MkdirAll(dir, 0o750); err != nil {
			return nil, err
		}
		// Temporary files go next to the final ones, so the rename that
		// puts a file in place never crosses file systems.
		b, err := fileblob.OpenBucket(dir, &fileblob.Options{NoTempDir: true, DirFileMode: 0o750, Metadata: fileblob.MetadataDontWrite})
		if err != nil {
			return nil, err
		}
		u := url.URL{Scheme: "file", Path: strings.TrimSuffix(filepath.ToSlash(dir), "/") + "/"}
		return &stored{b: b, root: dir, base: u.String()}, nil
	case storageS3:
		var opts []func(*awsconfig.LoadOptions) error
		if s.region != "" {
			opts = append(opts, awsconfig.WithRegion(s.region))
		}
		if s.accessKeyID != "" {
			opts = append(opts, awsconfig.WithCredentialsProvider(credentials.NewStaticCredentialsProvider(s.accessKeyID, s.secretAccessKey, s.sessionToken)))
		}
		cfg, err := awsconfig.LoadDefaultConfig(ctx, opts...)
		if err != nil {
			return nil, err
		}
		if cfg.Region == "" {
			if s.endpoint == "" {
				return nil, errors.New("s3 storage needs a region")
			}
			cfg.Region = "us-east-1" // what S3-compatible servers expect
		}
		bo := &s3blob.Options{}
		client := s3.NewFromConfig(cfg, func(o *s3.Options) {
			o.DisableLogOutputChecksumValidationSkipped = true
			if s.endpoint != "" {
				o.BaseEndpoint = aws.String(s.endpoint)
				o.UsePathStyle = true
			}
		})
		base := "s3://" + s.bucket + "/"
		if s.endpoint != "" {
			// Many S3-compatible servers refuse the newer checksums.
			bo.RequestChecksumCalculation = aws.RequestChecksumCalculationWhenRequired
			base = strings.TrimSuffix(s.endpoint, "/") + "/" + s.bucket + "/"
		}
		b, err := s3blob.OpenBucket(ctx, client, s.bucket, bo)
		if err != nil {
			return nil, err
		}
		out = &stored{b: b, base: base}
	case storageGCS:
		var creds *google.Credentials
		var err error
		if s.credentialsJSON != "" {
			// Only a service account key: other kinds can name programs
			// to run and URLs to fetch.
			creds, err = google.CredentialsFromJSONWithType(ctx, []byte(s.credentialsJSON), google.ServiceAccount, "https://www.googleapis.com/auth/devstorage.read_write")
			if err != nil {
				return nil, errors.New("credentials_json: not a service account key")
			}
		} else if creds, err = gcp.DefaultCredentials(ctx); err != nil {
			return nil, err
		}
		client, err := gcp.NewHTTPClient(gcp.DefaultTransport(), gcp.CredentialsTokenSource(creds))
		if err != nil {
			return nil, err
		}
		b, err := gcsblob.OpenBucket(ctx, client, s.bucket, nil)
		if err != nil {
			return nil, err
		}
		out = &stored{b: b, base: "gs://" + s.bucket + "/"}
	case storageAzure:
		service := strings.TrimSuffix(s.endpoint, "/")
		if service == "" {
			service = "https://" + s.accountName + ".blob.core.windows.net"
		}
		addr := service + "/" + s.bucket
		var client *container.Client
		var err error
		switch {
		case s.accountKey != "":
			key, kerr := container.NewSharedKeyCredential(s.accountName, s.accountKey)
			if kerr != nil {
				return nil, errors.New("account_key: not a storage account key")
			}
			client, err = container.NewClientWithSharedKeyCredential(addr, key, nil)
		case s.sasToken != "":
			client, err = container.NewClientWithNoCredential(addr+"?"+strings.TrimPrefix(s.sasToken, "?"), nil)
		default:
			cred, cerr := azidentity.NewDefaultAzureCredential(nil)
			if cerr != nil {
				return nil, cerr
			}
			client, err = container.NewClient(addr, cred, nil)
		}
		if err != nil {
			return nil, err
		}
		b, err := azureblob.OpenBucket(ctx, client, nil)
		if err != nil {
			return nil, err
		}
		out = &stored{b: b, base: addr + "/"}
	default:
		return nil, s.validate()
	}
	if prefix != "" {
		out.b = blob.PrefixedBucket(out.b, prefix)
		out.base += prefix
	}
	return out, nil
}

// outside refuses a directory that holds, or is in, one of mcpd's own:
// file_content could read its secret key and database back.
func outside(dir string, protected []string) error {
	dir = resolved(dir)
	for _, p := range protected {
		p = resolved(p)
		if within(dir, p) || within(p, dir) {
			return fmt.Errorf("directory %s overlaps mcpd's own directory %s; choose another, or leave it out for the default", dir, p)
		}
	}
	return nil
}

func within(p, dir string) bool {
	rel, err := filepath.Rel(dir, p)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// resolved follows symlinks in the part of p that exists.
func resolved(p string) string {
	p = filepath.Clean(p)
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	if parent := filepath.Dir(p); parent != p {
		return filepath.Join(resolved(parent), filepath.Base(p))
	}
	return p
}

// checkName accepts a relative slash-separated name that means the same
// thing in a directory and in a bucket.
func checkName(name string) error {
	if name == "" || path.Clean("/"+name) != "/"+name {
		return fmt.Errorf("name %q: want a relative path without empty, . or .. parts", name)
	}
	for _, r := range name {
		if r < 32 || r == 127 || r == '\\' || r == '\uFFFD' {
			return fmt.Errorf("name %q has a character that can't be used in a file name", name)
		}
	}
	return nil
}

// location is the URL of name in the storage.
func (s *stored) location(name string) string {
	return s.base + (&url.URL{Path: name}).EscapedPath()
}

// localPath is the path of name on this machine, or "" in a bucket.
func (s *stored) localPath(name string) string {
	if s.root == "" {
		return ""
	}
	return filepath.Join(s.root, filepath.FromSlash(name))
}

// notFound reports whether err says an object is not there. The gcs client
// says so for a refused request too, which must not pass for a lost file.
func notFound(err error) bool {
	var ge *googleapi.Error
	if errors.As(err, &ge) && ge.Code == http.StatusForbidden {
		return false
	}
	return gcerrors.Code(err) == gcerrors.NotFound
}

// put stores the file at src as name. With fresh it never replaces a file
// that is already there.
func (s *stored) put(ctx context.Context, name, src, contentType string, fresh bool) error {
	f, err := os.Open(src)
	if err != nil {
		return err
	}
	defer f.Close()
	wctx, cancel := context.WithCancel(ctx)
	defer cancel()
	w, err := s.b.NewWriter(wctx, name, &blob.WriterOptions{ContentType: contentType, IfNotExist: fresh})
	if err != nil {
		return err
	}
	if _, err := io.Copy(w, f); err != nil {
		cancel() // Close then drops the partial file instead of storing it
		_ = w.Close()
		return err
	}
	err = w.Close()
	if gcerrors.Code(err) == gcerrors.FailedPrecondition {
		return s.taken(name)
	}
	return err
}

func (s *stored) taken(name string) error {
	return fmt.Errorf("%s already exists and this resource did not put it there; choose another name or remove it", s.location(name))
}

// remove deletes names; ones already gone are fine. In a directory it
// also removes the folders this leaves empty.
func (s *stored) remove(ctx context.Context, names []string) error {
	var errs []error
	for _, n := range names {
		if err := s.b.Delete(ctx, n); err != nil && !notFound(err) {
			errs = append(errs, fmt.Errorf("delete %s: %w", s.location(n), err))
			continue
		}
		if s.root == "" {
			continue
		}
		for d := path.Dir(n); d != "."; d = path.Dir(d) {
			if os.Remove(s.localPath(d)) != nil {
				break // not empty
			}
		}
	}
	return errors.Join(errs...)
}
