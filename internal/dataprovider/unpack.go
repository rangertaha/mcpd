package dataprovider

import (
	"archive/tar"
	"archive/zip"
	"bufio"
	"bytes"
	"compress/bzip2"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"github.com/zclconf/go-cty/cty"

	"github.com/rangertaha/mcpd/internal/provkit"
	"github.com/rangertaha/mcpd/internal/tfplugin"
)

const (
	defaultMaxSize  = 5 << 30
	defaultMaxFiles = 10000
)

var unpackedType = cty.Object(map[string]cty.Type{"name": cty.String, "path": cty.String, "size": cty.Number, "sha256": cty.String})

func unpackKinds() map[string]kind {
	maxSize := func() *tfplugin.Attribute {
		return provkit.Attr(cty.Number, "optional", "Fail when there is more than this many bytes uncompressed (default 5 GiB).")
	}
	checkSize := func(cfg cty.Value) error {
		_, err := provkit.Number(cfg, "max_size", defaultMaxSize)
		return err
	}
	return map[string]kind{
		"unpack_file": fileKind(&tfplugin.Block{Description: "One file, uncompressed from a gzip or bzip2 file such as data.csv.gz.",
			Attributes: map[string]*tfplugin.Attribute{"max_size": maxSize()}}, stripExt, checkSize,
			func(ctx context.Context, src *os.File, cfg cty.Value, w io.Writer) (map[string]cty.Value, tfplugin.Diagnostics, error) {
				max, err := provkit.Number(cfg, "max_size", defaultMaxSize)
				if err != nil {
					return nil, nil, err
				}
				r, packed, err := uncompress(reader{ctx, src})
				if err != nil {
					return nil, nil, err
				}
				if !packed {
					return nil, nil, fmt.Errorf("%s is not a gzip or bzip2 file", src.Name())
				}
				_, err = (&budget{left: max, max: max}).copy(w, r)
				return nil, nil, err
			}),
		"unpack_archive": {
			schema: &tfplugin.Block{Description: "A folder with the files of a zip or tar archive; the tar may be compressed with gzip or bzip2. Links and devices are skipped.",
				Attributes: attrs(map[string]*tfplugin.Attribute{
					"name":      provkit.Attr(cty.String, "optional+computed", nameAttr),
					"max_size":  maxSize(),
					"max_files": provkit.Attr(cty.Number, "optional", "Fail when there are more files than this (default 10000)."),
					"files":     provkit.Attr(cty.List(unpackedType), "computed", "The files, by name: ${resource.NAME.files.0.path}."),
					"size":      provkit.Attr(cty.Number, "computed", "Size of all files in bytes."),
				})},
			place: []string{"name"}, ext: stripExt, remove: removeStored, read: readStored, build: unpackArchive,
			check: func(cfg cty.Value) error {
				if _, err := provkit.Number(cfg, "max_files", defaultMaxFiles); err != nil {
					return err
				}
				return checkSize(cfg)
			},
		},
	}
}

// stripExt drops the extensions of a compressed file. Others get .out, so
// the output is never the source.
func stripExt(name string) string {
	low := strings.ToLower(name)
	for _, e := range []string{".tar.gz", ".tar.bz2", ".tgz", ".tbz2", ".tar", ".zip", ".gz", ".bz2"} {
		if strings.HasSuffix(low, e) && len(path.Base(name)) > len(e) {
			return name[:len(name)-len(e)]
		}
	}
	return name + ".out"
}

// uncompress reads what r holds, going by its content and not its name.
func uncompress(r io.Reader) (io.Reader, bool, error) {
	b := bufio.NewReaderSize(r, 1<<16)
	head, err := b.Peek(3)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, false, err
	}
	switch {
	case bytes.HasPrefix(head, []byte{0x1f, 0x8b}):
		z, err := gzip.NewReader(b)
		return z, true, err
	case bytes.HasPrefix(head, []byte("BZh")):
		return bzip2.NewReader(b), true, nil
	}
	return b, false, nil
}

// budget limits how much is written, against archives made to fill a disk.
type budget struct{ left, max int64 }

func (b *budget) copy(w io.Writer, r io.Reader) (int64, error) {
	n, err := io.Copy(w, io.LimitReader(r, b.left+1))
	if err != nil {
		return n, err
	}
	if b.left -= n; b.left < 0 {
		return n, fmt.Errorf("more than %d bytes uncompressed; raise max_size to allow it", b.max)
	}
	return n, nil
}

func unpackArchive(p *Provider, ctx context.Context, prior, cfg cty.Value) (map[string]cty.Value, tfplugin.Diagnostics, error) {
	src, err := p.source(ctx, cfg)
	if err != nil {
		return nil, nil, err
	}
	defer src.Close()
	st, err := p.stage()
	if err != nil {
		return nil, nil, err
	}
	defer st.close()
	max, err := provkit.Number(cfg, "max_size", defaultMaxSize)
	if err != nil {
		return nil, nil, err
	}
	maxFiles, err := provkit.Number(cfg, "max_files", defaultMaxFiles)
	if err != nil {
		return nil, nil, err
	}
	left := &budget{left: max, max: max}
	folder, seen, skipped := provkit.Str(cfg, "name"), map[string]bool{}, 0
	add := func(name string, r io.Reader) error {
		name = strings.TrimPrefix(name, "./")
		if err := provkit.CheckName(name); err != nil {
			return fmt.Errorf("archive: %w", err)
		}
		if seen[name] {
			return fmt.Errorf("archive: %s is in it twice", name)
		}
		if int64(len(seen)) == maxFiles {
			return fmt.Errorf("more than %d files; raise max_files to allow it", maxFiles)
		}
		seen[name] = true
		return st.add(folder+"/"+name, func(w io.Writer) error { _, err := left.copy(w, reader{ctx, r}); return err })
	}
	head := make([]byte, 4)
	if _, err := src.ReadAt(head, 0); err != nil && !errors.Is(err, io.EOF) {
		return nil, nil, err
	}
	if bytes.HasPrefix(head, []byte("PK")) {
		skipped, err = unzip(src, add)
	} else {
		skipped, err = untar(src, add)
	}
	if err != nil {
		return nil, nil, err
	}
	if len(st.files) == 0 {
		return nil, nil, errors.New("the archive has no files")
	}
	if err := st.commit(stored(prior)); err != nil {
		return nil, nil, err
	}

	sort.Slice(st.files, func(i, j int) bool { return st.files[i].name < st.files[j].name })
	list := make([]cty.Value, len(st.files))
	for i, f := range st.files {
		list[i] = cty.ObjectVal(map[string]cty.Value{"name": cty.StringVal(strings.TrimPrefix(f.name, folder+"/")),
			"path": cty.StringVal(filepath.Join(p.dir, filepath.FromSlash(f.name))), "size": cty.NumberIntVal(f.size), "sha256": cty.StringVal(f.sha256)})
	}
	dir := cty.StringVal(filepath.Join(p.dir, filepath.FromSlash(folder)))
	var diags tfplugin.Diagnostics
	if skipped > 0 {
		diags = tfplugin.Diagnostics{{Summary: fmt.Sprintf("%d links or devices in the archive were skipped", skipped)}}
	}
	return map[string]cty.Value{"id": dir, "path": dir, "size": cty.NumberIntVal(max - left.left), "files": cty.ListVal(list)}, diags, nil
}

func unzip(src *os.File, add func(string, io.Reader) error) (skipped int, err error) {
	st, err := src.Stat()
	if err != nil {
		return 0, err
	}
	z, err := zip.NewReader(src, st.Size())
	if err != nil {
		return 0, err
	}
	for _, f := range z.File {
		switch {
		case f.FileInfo().IsDir():
			continue
		case !f.Mode().IsRegular():
			skipped++
			continue
		}
		r, err := f.Open()
		if err != nil {
			return 0, fmt.Errorf("%s: %w", f.Name, err)
		}
		err = add(f.Name, r)
		r.Close()
		if err != nil {
			return 0, err
		}
	}
	return skipped, nil
}

func untar(src io.Reader, add func(string, io.Reader) error) (skipped int, err error) {
	r, _, err := uncompress(src)
	if err != nil {
		return 0, err
	}
	t := tar.NewReader(r)
	for {
		h, err := t.Next()
		if errors.Is(err, io.EOF) {
			return skipped, nil
		}
		if errors.Is(err, tar.ErrHeader) {
			return 0, errors.New("not a zip or tar archive")
		}
		if err != nil {
			return 0, err
		}
		switch h.Typeflag {
		case tar.TypeReg:
			if err := add(h.Name, t); err != nil {
				return 0, err
			}
		case tar.TypeDir, tar.TypeXGlobalHeader:
		default:
			skipped++
		}
	}
}
