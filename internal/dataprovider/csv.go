package dataprovider

import (
	"bufio"
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/zclconf/go-cty/cty"

	"github.com/rangertaha/mcpd/internal/provkit"
	"github.com/rangertaha/mcpd/internal/tfplugin"
)

const (
	defaultPreview = 10
	maxPreview     = 1000
)

func csvAttrs(more map[string]*tfplugin.Attribute) map[string]*tfplugin.Attribute {
	m := map[string]*tfplugin.Attribute{
		"delimiter": provkit.Attr(cty.String, "optional", "Character between fields, or tab (default: tab for .tsv and .tab files, a comma for others)."),
		"header":    provkit.Attr(cty.Bool, "optional", "Whether the first line has the column names (default true). Without one they are column_1, column_2 and so on."),
		"types":     provkit.Attr(cty.Map(cty.String), "optional", "Types of columns by name: integer, real or text. Others are found from the data: a column is a number only if every value in it is."),
	}
	for k, a := range more {
		m[k] = a
	}
	return m
}

func csvKinds() map[string]kind {
	b := &tfplugin.Block{Description: "The records of a CSV or TSV file, as a file of JSON lines that dataframe and sqlite resources read. An empty field is null in a number column and an empty string in a text one.",
		Attributes: csvAttrs(map[string]*tfplugin.Attribute{
			"columns": provkit.Attr(cty.List(columnType), "computed", "Names and types of the columns, for the columns of the next step."),
			"rows":    provkit.Attr(cty.Number, "computed", "Number of records."),
		})}
	return map[string]kind{"csv_records": fileKind(b, func(n string) string { return swapExt(n, ".jsonl") },
		func(cfg cty.Value) error { _, err := csvOptions(cfg); return err }, extract)}
}

func csvData() map[string]*tfplugin.Schema {
	return map[string]*tfplugin.Schema{"csv_preview": {Block: &tfplugin.Block{Description: "The first records of a CSV or TSV file.", Attributes: csvAttrs(map[string]*tfplugin.Attribute{
		"source":  provkit.Attr(cty.String, "required", "Absolute path of the file."),
		"limit":   provkit.Attr(cty.Number, "optional", "Most records to return (default 10, at most 1000)."),
		"columns": provkit.Attr(cty.List(columnType), "computed", "Names and types of the columns, going by the records returned."),
		"records": provkit.Attr(cty.List(cty.Map(cty.String)), "computed", "The records, by column."),
	})}}}
}

// csvOpts is how to read a CSV file.
type csvOpts struct {
	comma  rune
	header bool
	types  map[string]string
}

func csvOptions(cfg cty.Value) (csvOpts, error) {
	o := csvOpts{comma: ',', header: cfg.GetAttr("header").IsNull() || provkit.IsTrue(cfg, "header"), types: map[string]string{}}
	if s := strings.ToLower(provkit.Str(cfg, "source")); strings.HasSuffix(s, ".tsv") || strings.HasSuffix(s, ".tab") {
		o.comma = '\t'
	}
	if d := provkit.Str(cfg, "delimiter"); d == "tab" || d == `\t` {
		o.comma = '\t'
	} else if d != "" {
		r, n := utf8.DecodeRuneInString(d)
		if n != len(d) || r == utf8.RuneError || strings.ContainsRune("\"\r\n", r) {
			return o, fmt.Errorf("delimiter %q: want one character, or tab", d)
		}
		o.comma = r
	}
	if t := cfg.GetAttr("types"); !t.IsNull() {
		for k, v := range t.AsValueMap() {
			if v.IsNull() {
				continue
			}
			if err := checkType(v.AsString()); err != nil {
				return o, fmt.Errorf("types: %s: %w", k, err)
			}
			o.types[k] = v.AsString()
		}
	}
	return o, nil
}

// scan reads the header of r and calls fn with each record after it.
func (o csvOpts) scan(r io.Reader, fn func(line int, rec []string) error) (names []string, err error) {
	b := bufio.NewReaderSize(r, 1<<16)
	if bom, _ := b.Peek(3); bytes.Equal(bom, []byte("\xef\xbb\xbf")) {
		_, _ = b.Discard(3)
	}
	c := csv.NewReader(b)
	c.Comma, c.ReuseRecord = o.comma, true
	for first := true; ; first = false {
		rec, err := c.Read()
		if errors.Is(err, io.EOF) {
			if names == nil {
				return nil, errors.New("the file is empty")
			}
			return names, nil
		}
		if err != nil {
			return nil, err // names the line
		}
		line, _ := c.FieldPos(0)
		for _, f := range rec {
			if !utf8.ValidString(f) {
				return nil, fmt.Errorf("line %d is not UTF-8 text; convert the file first", line)
			}
		}
		if first {
			if names, err = o.names(rec); err != nil {
				return nil, err
			}
			if o.header {
				continue
			}
		}
		if err := fn(line, rec); err != nil {
			return names, err
		}
	}
}

func (o csvOpts) names(rec []string) ([]string, error) {
	out, seen := make([]string, len(rec)), map[string]bool{}
	for i, f := range rec {
		if out[i] = strings.TrimSpace(f); !o.header || out[i] == "" {
			out[i] = fmt.Sprintf("column_%d", i+1)
		}
		if seen[out[i]] {
			return nil, fmt.Errorf("two columns are called %q", out[i])
		}
		seen[out[i]] = true
	}
	for t := range o.types {
		if !seen[t] {
			return nil, fmt.Errorf("types: there is no column %q; the file has %s", t, strings.Join(out, ", "))
		}
	}
	return out, nil
}

// Only plain numbers count: 007, 1e5 and +1 are more likely codes, and
// would not come back as they were.
var (
	integerRE = regexp.MustCompile(`^(0|-?[1-9][0-9]{0,17})$`)
	realRE    = regexp.MustCompile(`^-?(0|[1-9][0-9]*)\.[0-9]+$`)
)

const maxDigits = 15 // what a real always keeps exactly

// guess narrows the type of a column down as its values go by.
type guess struct{ some, text, real, long bool }

func (g *guess) see(f string) {
	switch {
	case f == "":
	case integerRE.MatchString(f):
		g.some, g.long = true, g.long || len(f) > maxDigits
	case realRE.MatchString(f) && len(f) <= maxDigits:
		g.some, g.real = true, true
	default:
		g.text = true
	}
}

func (g guess) typ() string {
	switch {
	case g.text || !g.some || g.real && g.long:
		return typeText
	case g.real:
		return typeReal
	}
	return typeInteger
}

func (o csvOpts) columns(names []string, gs []guess) []column {
	out := make([]column, len(names))
	for i, n := range names {
		out[i] = column{n, o.types[n]}
		if out[i].typ == "" {
			out[i].typ = typeText
			if i < len(gs) {
				out[i].typ = gs[i].typ()
			}
		}
	}
	return out
}

func see(gs []guess, rec []string) []guess {
	if gs == nil {
		gs = make([]guess, len(rec))
	}
	for i, f := range rec {
		gs[i].see(f)
	}
	return gs
}

// fieldValue is field f as a value of type typ.
func fieldValue(f, typ string) (any, error) {
	switch {
	case typ == typeText:
		return f, nil
	case f == "":
		return nil, nil
	case typ == typeInteger:
		if i, err := strconv.ParseInt(strings.TrimSpace(f), 10, 64); err == nil {
			return i, nil
		}
	default:
		if realRE.MatchString(f) {
			if _, ok := parseReal(f); ok {
				return json.Number(f), nil // as written
			}
		}
		if x, ok := parseReal(strings.TrimSpace(f)); ok {
			return x, nil
		}
	}
	return nil, fmt.Errorf("%.60q is not of type %s", f, typ)
}

// extract writes the records of a CSV file. It reads the file twice: to
// find the types, then to convert.
func extract(ctx context.Context, src *os.File, cfg cty.Value, w io.Writer) (map[string]cty.Value, tfplugin.Diagnostics, error) {
	o, err := csvOptions(cfg)
	if err != nil {
		return nil, nil, err
	}
	var gs []guess
	names, err := o.scan(reader{ctx, src}, func(_ int, rec []string) error { gs = see(gs, rec); return nil })
	if err != nil {
		return nil, nil, err
	}
	cols := o.columns(names, gs)
	if _, err := src.Seek(0, io.SeekStart); err != nil {
		return nil, nil, err
	}
	out, err := newRecordWriter(w, cols)
	if err != nil {
		return nil, nil, err
	}
	vals := make([]any, len(cols))
	_, err = o.scan(reader{ctx, src}, func(line int, rec []string) error {
		for i, f := range rec {
			var err error
			if vals[i], err = fieldValue(f, cols[i].typ); err != nil {
				return fmt.Errorf("line %d: %s: %w", line, cols[i].name, err)
			}
		}
		return out.write(vals)
	})
	if err == nil {
		err = out.w.Flush()
	}
	return map[string]cty.Value{"columns": columnsVal(cols), "rows": cty.NumberIntVal(out.n)}, nil, err
}

var errEnough = errors.New("enough")

func (p *Provider) preview(ctx context.Context, cfg cty.Value) (map[string]cty.Value, error) {
	o, err := csvOptions(cfg)
	if err != nil {
		return nil, err
	}
	limit, err := provkit.Number(cfg, "limit", defaultPreview)
	if err != nil {
		return nil, err
	}
	if limit > maxPreview {
		return nil, fmt.Errorf("limit: at most %d; use a csv_records resource for the whole file", maxPreview)
	}
	f, err := p.open(provkit.Str(cfg, "source"))
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var gs []guess
	var recs [][]string
	names, err := o.scan(reader{ctx, f}, func(_ int, rec []string) error {
		if int64(len(recs)) == limit {
			return errEnough
		}
		gs = see(gs, rec)
		recs = append(recs, append([]string(nil), rec...))
		return nil
	})
	if err != nil && !errors.Is(err, errEnough) {
		return nil, err
	}
	rows := make([]cty.Value, len(recs))
	for i, rec := range recs {
		m := map[string]cty.Value{}
		for j, f := range rec {
			m[names[j]] = cty.StringVal(f)
		}
		rows[i] = cty.MapVal(m)
	}
	return map[string]cty.Value{"columns": columnsVal(o.columns(names, gs)), "records": provkit.ListOf(cty.Map(cty.String), rows)}, nil
}
