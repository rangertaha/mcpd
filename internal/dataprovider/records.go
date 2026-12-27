package dataprovider

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"strconv"

	"github.com/zclconf/go-cty/cty"

	"github.com/rangertaha/mcpd/internal/provkit"
)

// Column types, as SQLite names them.
const (
	typeInteger = "integer"
	typeReal    = "real"
	typeText    = "text"
)

// column is a named, typed column of a records file.
type column struct{ name, typ string }

var columnType = cty.Object(map[string]cty.Type{"name": cty.String, "type": cty.String})

func columnsOf(cfg cty.Value) ([]column, error) {
	v := cfg.GetAttr("columns")
	if v.IsNull() || v.LengthInt() == 0 {
		return nil, errors.New("columns: give at least one")
	}
	var out []column
	seen := map[string]bool{}
	for _, c := range v.AsValueSlice() {
		if c.IsNull() {
			return nil, errors.New("columns: a column is null")
		}
		col := column{provkit.Str(c, "name"), provkit.Str(c, "type")}
		if col.name == "" || seen[col.name] {
			return nil, fmt.Errorf("columns: name %q is empty or given twice", col.name)
		}
		seen[col.name] = true
		if err := checkType(col.typ); err != nil {
			return nil, fmt.Errorf("columns: %s: %w", col.name, err)
		}
		out = append(out, col)
	}
	return out, nil
}

func checkType(t string) error {
	if t != typeInteger && t != typeReal && t != typeText {
		return fmt.Errorf("type %q: want integer, real or text", t)
	}
	return nil
}

func columnsVal(cols []column) cty.Value {
	out := make([]cty.Value, len(cols))
	for i, c := range cols {
		out[i] = cty.ObjectVal(map[string]cty.Value{"name": cty.StringVal(c.name), "type": cty.StringVal(c.typ)})
	}
	return provkit.ListOf(columnType, out)
}

// recordWriter writes records as JSON lines, keys in column order.
type recordWriter struct {
	w    *bufio.Writer
	keys [][]byte
	n    int64
}

func newRecordWriter(w io.Writer, cols []column) (*recordWriter, error) {
	out := &recordWriter{w: bufio.NewWriterSize(w, 1<<16)}
	for _, c := range cols {
		k, err := jsonOf(c.name)
		if err != nil {
			return nil, err
		}
		out.keys = append(out.keys, append(k, ':'))
	}
	return out, nil
}

func jsonOf(v any) ([]byte, error) {
	var b bytes.Buffer
	e := json.NewEncoder(&b)
	e.SetEscapeHTML(false)
	err := e.Encode(v)
	return bytes.TrimRight(b.Bytes(), "\n"), err
}

// write writes one record: int64, float64, string, json.Number or nil per
// column.
func (r *recordWriter) write(vals []any) error {
	sep := byte('{')
	for i, v := range vals {
		b, err := jsonOf(v)
		if err != nil {
			return err
		}
		_ = r.w.WriteByte(sep) // bufio keeps the first error for Flush
		_, _ = r.w.Write(r.keys[i])
		_, _ = r.w.Write(b)
		sep = ','
	}
	r.n++
	_, err := r.w.WriteString("}\n")
	return err
}

// readRecords calls fn with each record of r, its values converted to the
// types of cols: int64, float64, string or nil.
func readRecords(r io.Reader, cols []column, fn func([]any) error) error {
	at := map[string]int{}
	for i, c := range cols {
		at[c.name] = i
	}
	d := json.NewDecoder(bufio.NewReaderSize(r, 1<<16))
	d.UseNumber()
	for n := 1; ; n++ {
		var rec map[string]any
		if err := d.Decode(&rec); errors.Is(err, io.EOF) {
			return nil
		} else if err != nil {
			return fmt.Errorf("record %d: %w", n, err)
		}
		if rec == nil {
			return fmt.Errorf("record %d is null", n)
		}
		vals := make([]any, len(cols))
		for k, v := range rec {
			i, ok := at[k]
			if !ok {
				return fmt.Errorf("record %d has %q, which is not in columns", n, k)
			}
			var err error
			if vals[i], err = convert(v, cols[i].typ); err != nil {
				return fmt.Errorf("record %d: %s: %w", n, k, err)
			}
		}
		if err := fn(vals); err != nil {
			return fmt.Errorf("record %d: %w", n, err)
		}
	}
}

func convert(v any, typ string) (any, error) {
	if v == nil {
		return nil, nil
	}
	switch typ {
	case typeInteger:
		if n, ok := v.(json.Number); ok {
			if i, err := n.Int64(); err == nil {
				return i, nil
			}
		}
	case typeReal:
		if n, ok := v.(json.Number); ok {
			if f, err := n.Float64(); err == nil {
				return f, nil
			}
		}
	default:
		switch x := v.(type) {
		case string:
			return x, nil
		case json.Number:
			return x.String(), nil
		}
		b, err := jsonOf(v) // nested values are kept as JSON
		return string(b), err
	}
	b, err := jsonOf(v)
	if len(b) > 60 {
		b = append(b[:60], "..."...)
	}
	return nil, errors.Join(fmt.Errorf("%s is not of type %s", b, typ), err)
}

// parseReal parses a finite number.
func parseReal(s string) (float64, bool) {
	f, err := strconv.ParseFloat(s, 64)
	return f, err == nil && !math.IsInf(f, 0) && !math.IsNaN(f)
}
