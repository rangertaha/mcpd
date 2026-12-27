package dataprovider

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/zclconf/go-cty/cty"

	"github.com/rangertaha/mcpd/internal/provkit"
	"github.com/rangertaha/mcpd/internal/tfplugin"
)

const defaultMaxRows = 5_000_000 // records are held in memory

// statCols are the columns of dataframe_stats.
var statCols = []column{{"column", typeText}, {"type", typeText}, {"count", typeInteger}, {"nulls", typeInteger}, {"distinct", typeInteger},
	{"min", typeReal}, {"max", typeReal}, {"mean", typeReal}, {"stddev", typeReal}, {"sum", typeReal}, {"p25", typeReal}, {"median", typeReal}, {"p75", typeReal}}

func ctyOf(typ string) cty.Type {
	if typ == typeText {
		return cty.String
	}
	return cty.Number
}

func statType() cty.Type {
	m := map[string]cty.Type{}
	for _, c := range statCols {
		m[c.name] = ctyOf(c.typ)
	}
	return cty.Object(m)
}

func frameAttrs(columns, out string, more map[string]*tfplugin.Attribute) map[string]*tfplugin.Attribute {
	m := map[string]*tfplugin.Attribute{
		"columns":        provkit.Attr(cty.List(columnType), "required", "Columns of source: ${resource.NAME."+columns+"} of the step before."),
		"max_rows":       provkit.Attr(cty.Number, "optional", "Fail when source has more records than this (default 5000000). They are held in memory."),
		"result_columns": provkit.Attr(cty.List(columnType), "computed", "Names and types of the columns "+out+", for the columns of the next step."),
		"rows":           provkit.Attr(cty.Number, "computed", "Number of records stored."),
	}
	for k, a := range more {
		m[k] = a
	}
	return m
}

func dataframeKinds() map[string]kind {
	stats := &tfplugin.Block{Description: "Statistics of every column of a records file, one record per column. Numbers get min, max, mean, stddev (of a sample), sum and quartiles; every column gets count, nulls and distinct.",
		Attributes: frameAttrs("columns", "of the statistics", map[string]*tfplugin.Attribute{
			"stats": provkit.Attr(cty.List(statType()), "computed", "The statistics, in column order: ${resource.NAME.stats.0.mean}."),
		})}
	summary := &tfplugin.Block{Description: "Records filtered, grouped and aggregated. Without group_by and aggregates it only filters.",
		Attributes: frameAttrs("columns", "of the result", map[string]*tfplugin.Attribute{
			"where":      provkit.Attr(cty.List(cty.String), "optional", "Conditions a record must all meet, such as qty >= 5 or state = NY. Operators: = != < <= > >=. A null meets none."),
			"group_by":   provkit.Attr(cty.List(cty.String), "optional", "Columns to group by."),
			"aggregates": provkit.Attr(cty.List(cty.String), "optional", "What to compute per group, such as sum(qty) as total or count(*). Functions: count, distinct, sum, mean, min, max, median, stddev. Nulls are left out."),
			"sort_by":    provkit.Attr(cty.List(cty.String), "optional", "Result columns to sort by; -total sorts from high to low."),
			"limit":      provkit.Attr(cty.Number, "optional", "Keep only this many records of the result."),
		})}
	return map[string]kind{
		"dataframe_stats": fileKind(stats, func(n string) string { return swapExt(n, ".stats.jsonl") },
			func(cfg cty.Value) error { _, _, err := frameOf(cfg); return err }, writeStats),
		"dataframe_summary": fileKind(summary, func(n string) string { return swapExt(n, ".summary.jsonl") },
			func(cfg cty.Value) error { _, err := summaryOf(cfg); return err }, writeSummary),
	}
}

func frameOf(cfg cty.Value) (cols []column, maxRows int64, err error) {
	if cols, err = columnsOf(cfg); err == nil {
		maxRows, err = provkit.Number(cfg, "max_rows", defaultMaxRows)
	}
	return cols, maxRows, err
}

// series is the values of one column of a group.
type series struct {
	typ         string
	nulls       int64
	count       int64
	nums        []float64 // number columns
	sum         int64     // integer columns
	overflow    bool
	min, max    any
	distinct    map[any]struct{}
	keepNumbers bool
}

func newSeries(typ string, distinct, numbers bool) *series {
	s := &series{typ: typ, keepNumbers: numbers && typ != typeText}
	if distinct {
		s.distinct = map[any]struct{}{}
	}
	return s
}

func compare(a, b any) int {
	switch x := a.(type) {
	case int64:
		return cmp.Compare(x, b.(int64))
	case float64:
		return cmp.Compare(x, b.(float64))
	default:
		return strings.Compare(a.(string), b.(string))
	}
}

func (s *series) add(v any) {
	if v == nil {
		s.nulls++
		return
	}
	s.count++
	if s.min == nil || compare(v, s.min) < 0 {
		s.min = v
	}
	if s.max == nil || compare(v, s.max) > 0 {
		s.max = v
	}
	if s.distinct != nil {
		s.distinct[v] = struct{}{}
	}
	if i, ok := v.(int64); ok {
		t := s.sum + i
		s.overflow = s.overflow || (t > s.sum) != (i > 0) && i != 0
		s.sum = t
	}
	if s.keepNumbers {
		switch x := v.(type) {
		case int64:
			s.nums = append(s.nums, float64(x))
		case float64:
			s.nums = append(s.nums, x)
		}
	}
}

// total adds up with Kahan's (Neumaier's) correction, so the order and
// number of records do not blur the result.
func total(xs []float64) float64 {
	var sum, c float64
	for _, x := range xs {
		t := sum + x
		if math.Abs(sum) >= math.Abs(x) {
			c += (sum - t) + x
		} else {
			c += (x - t) + sum
		}
		sum = t
	}
	return sum + c
}

// mean, stddev and quantile are nil when there is nothing to compute.
func (s *series) mean() any {
	if len(s.nums) == 0 {
		return nil
	}
	return total(s.nums) / float64(len(s.nums))
}

func (s *series) stddev() any {
	if len(s.nums) < 2 {
		return nil
	}
	m := s.mean().(float64)
	sq := make([]float64, len(s.nums))
	for i, x := range s.nums {
		sq[i] = (x - m) * (x - m)
	}
	return math.Sqrt(total(sq) / float64(len(s.nums)-1))
}

// quantile interpolates between the two nearest values. It sorts nums.
func (s *series) quantile(q float64) any {
	if len(s.nums) == 0 {
		return nil
	}
	if !sort.Float64sAreSorted(s.nums) {
		sort.Float64s(s.nums)
	}
	at := q * float64(len(s.nums)-1)
	lo := int(at)
	if lo+1 >= len(s.nums) {
		return s.nums[lo]
	}
	return s.nums[lo] + (at-float64(lo))*(s.nums[lo+1]-s.nums[lo])
}

// real is v as a number column of the statistics has it.
func real(v any) any {
	if i, ok := v.(int64); ok {
		return float64(i)
	}
	return v
}

// finite refuses results that are too large for a number, which could not
// be written.
func finite(vals []any) error {
	for _, v := range vals {
		if f, ok := v.(float64); ok && (math.IsInf(f, 0) || math.IsNaN(f)) {
			return errors.New("a result is too large to compute")
		}
	}
	return nil
}

func load(ctx context.Context, src io.Reader, cols []column, maxRows int64, fn func([]any) error) error {
	var n int64
	return readRecords(reader{ctx, src}, cols, func(rec []any) error {
		if n++; n > maxRows {
			return fmt.Errorf("source has more than %d records; raise max_rows to allow it", maxRows)
		}
		return fn(rec)
	})
}

func writeStats(ctx context.Context, src *os.File, cfg cty.Value, w io.Writer) (map[string]cty.Value, tfplugin.Diagnostics, error) {
	cols, maxRows, err := frameOf(cfg)
	if err != nil {
		return nil, nil, err
	}
	all := make([]*series, len(cols))
	for i, c := range cols {
		all[i] = newSeries(c.typ, true, true)
	}
	err = load(ctx, src, cols, maxRows, func(rec []any) error {
		for i, v := range rec {
			all[i].add(v)
		}
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	recs := make([][]any, len(cols))
	list := make([]cty.Value, len(cols))
	for i, s := range all {
		rec := []any{cols[i].name, s.typ, s.count, s.nulls, int64(len(s.distinct)), nil, nil, nil, nil, nil, nil, nil, nil}
		if len(s.nums) > 0 {
			copy(rec[5:], []any{real(s.min), real(s.max), s.mean(), s.stddev(), total(s.nums), s.quantile(0.25), s.quantile(0.5), s.quantile(0.75)})
		}
		if err := finite(rec); err != nil {
			return nil, nil, fmt.Errorf("%s: %w", cols[i].name, err)
		}
		recs[i], list[i] = rec, recordVal(statCols, rec)
	}
	vals, err := writeRecords(w, statCols, recs)
	if err != nil {
		return nil, nil, err
	}
	vals["stats"] = cty.ListVal(list)
	return vals, nil, nil
}

func recordVal(cols []column, rec []any) cty.Value {
	m := map[string]cty.Value{}
	for i, c := range cols {
		switch x := rec[i].(type) {
		case int64:
			m[c.name] = cty.NumberIntVal(x)
		case float64:
			m[c.name] = cty.NumberFloatVal(x)
		case string:
			m[c.name] = cty.StringVal(x)
		default:
			m[c.name] = cty.NullVal(ctyOf(c.typ))
		}
	}
	return cty.ObjectVal(m)
}

func writeRecords(w io.Writer, cols []column, recs [][]any) (map[string]cty.Value, error) {
	out, err := newRecordWriter(w, cols)
	if err != nil {
		return nil, err
	}
	for _, r := range recs {
		if err := out.write(r); err != nil {
			return nil, err
		}
	}
	return map[string]cty.Value{"result_columns": columnsVal(cols), "rows": cty.NumberIntVal(out.n)}, out.w.Flush()
}

type condition struct {
	col   int
	op    string
	value any
}

func (c condition) met(rec []any) bool {
	if rec[c.col] == nil {
		return false
	}
	d := compare(rec[c.col], c.value)
	switch c.op {
	case "=":
		return d == 0
	case "!=":
		return d != 0
	case "<":
		return d < 0
	case "<=":
		return d <= 0
	case ">":
		return d > 0
	}
	return d >= 0
}

type aggregate struct {
	fn  string
	col int // -1 for count(*)
	typ string
}

// summary is a dataframe_summary's configuration, checked.
type summary struct {
	cols    []column
	maxRows int64
	where   []condition
	group   []int
	aggs    []aggregate
	out     []column
	sort    []int // of out
	desc    []bool
	limit   int64
}

var (
	whereRE = regexp.MustCompile(`^\s*(.+?)\s*(<=|>=|!=|=|<|>)\s*(.*?)\s*$`)
	aggRE   = regexp.MustCompile(`^\s*([a-z]+)\s*\(\s*(.+?)\s*\)\s*(?:(?i:as)\s+(.+?)\s*)?$`)
)

func indexOf(cols []column, name string) (int, error) {
	names := make([]string, len(cols))
	for i, c := range cols {
		if c.name == name {
			return i, nil
		}
		names[i] = c.name
	}
	return -1, fmt.Errorf("there is no column %q; there are %s", name, strings.Join(names, ", "))
}

func summaryOf(cfg cty.Value) (s summary, err error) {
	if s.cols, s.maxRows, err = frameOf(cfg); err != nil {
		return s, err
	}
	for _, w := range provkit.Strs(cfg, "where") {
		m := whereRE.FindStringSubmatch(w)
		if m == nil {
			return s, fmt.Errorf("where %q: want COLUMN OPERATOR VALUE, such as qty >= 5", w)
		}
		c := condition{op: m[2], value: m[3]}
		if c.col, err = indexOf(s.cols, m[1]); err != nil {
			return s, fmt.Errorf("where: %w", err)
		}
		switch s.cols[c.col].typ {
		case typeInteger:
			c.value, err = strconv.ParseInt(m[3], 10, 64)
		case typeReal:
			f, ok := parseReal(m[3])
			if c.value = f; !ok {
				err = errors.New("not a number")
			}
		}
		if err != nil {
			return s, fmt.Errorf("where %q: %q is not of type %s", w, m[3], s.cols[c.col].typ)
		}
		s.where = append(s.where, c)
	}
	for _, g := range provkit.Strs(cfg, "group_by") {
		i, err := indexOf(s.cols, g)
		if err != nil {
			return s, fmt.Errorf("group_by: %w", err)
		}
		s.group, s.out = append(s.group, i), append(s.out, s.cols[i])
	}
	for _, a := range provkit.Strs(cfg, "aggregates") {
		if err := s.aggregate(a); err != nil {
			return s, fmt.Errorf("aggregates %q: %w", a, err)
		}
	}
	if len(s.group) > 0 && len(s.aggs) == 0 {
		return s, errors.New("group_by needs aggregates")
	}
	if len(s.aggs) == 0 {
		s.out = s.cols
	}
	seen := map[string]bool{}
	for _, c := range s.out {
		if seen[c.name] {
			return s, fmt.Errorf("two result columns are called %q; name one with as", c.name)
		}
		seen[c.name] = true
	}
	for _, n := range provkit.Strs(cfg, "sort_by") {
		i, err := indexOf(s.out, n)
		desc := false
		if err != nil && strings.HasPrefix(n, "-") {
			i, err = indexOf(s.out, n[1:])
			desc = true
		}
		if err != nil {
			return s, fmt.Errorf("sort_by: %w", err)
		}
		s.sort, s.desc = append(s.sort, i), append(s.desc, desc)
	}
	s.limit, err = provkit.Number(cfg, "limit", math.MaxInt64)
	return s, err
}

func (s *summary) aggregate(text string) error {
	m := aggRE.FindStringSubmatch(text)
	if m == nil {
		return errors.New("want FUNCTION(COLUMN) as NAME, such as sum(qty) as total")
	}
	a, as := aggregate{fn: m[1], col: -1, typ: typeReal}, m[3]
	in := typeText
	if m[2] != "*" {
		var err error
		if a.col, err = indexOf(s.cols, m[2]); err != nil {
			return err
		}
		in = s.cols[a.col].typ
		if as == "" {
			as = a.fn + "_" + m[2]
		}
	} else if a.fn != "count" {
		return errors.New("only count takes *")
	} else if as == "" {
		as = "count"
	}
	switch a.fn {
	case "count", "distinct":
		a.typ = typeInteger
	case "min", "max":
		a.typ = in
	case "sum", "mean", "median", "stddev":
		if in == typeText {
			return fmt.Errorf("%s needs a number column", a.fn)
		}
		if a.fn == "sum" {
			a.typ = in
		}
	default:
		return errors.New("want count, distinct, sum, mean, min, max, median or stddev")
	}
	s.aggs, s.out = append(s.aggs, a), append(s.out, column{as, a.typ})
	return nil
}

func (a aggregate) result(rows int64, s *series) (any, error) {
	switch a.fn {
	case "count":
		if a.col < 0 {
			return rows, nil
		}
		return s.count, nil
	case "distinct":
		return int64(len(s.distinct)), nil
	case "min":
		return s.min, nil
	case "max":
		return s.max, nil
	case "mean":
		return s.mean(), nil
	case "median":
		return s.quantile(0.5), nil
	case "stddev":
		return s.stddev(), nil
	}
	switch {
	case s.count == 0:
		return nil, nil
	case s.typ == typeReal:
		return total(s.nums), nil
	case s.overflow:
		return nil, errors.New("the sum is too large for an integer")
	}
	return s.sum, nil
}

type group struct {
	key  []any
	rows int64
	in   []*series // per aggregate
}

func (s summary) newGroup(key []any) *group {
	g := &group{key: key}
	for _, a := range s.aggs {
		typ := typeText
		if a.col >= 0 {
			typ = s.cols[a.col].typ
		}
		numbers := a.fn == "mean" || a.fn == "median" || a.fn == "stddev" || a.fn == "sum" && typ == typeReal
		g.in = append(g.in, newSeries(typ, a.fn == "distinct", numbers))
	}
	return g
}

func (s summary) run(ctx context.Context, src io.Reader) ([][]any, error) {
	var recs [][]any
	groups, order := map[string]*group{}, []*group{}
	if len(s.aggs) > 0 && len(s.group) == 0 {
		groups["[]"] = s.newGroup(nil) // one result, even of no records
		order = append(order, groups["[]"])
	}
	err := load(ctx, src, s.cols, s.maxRows, func(rec []any) error {
		for _, c := range s.where {
			if !c.met(rec) {
				return nil
			}
		}
		if len(s.aggs) == 0 {
			recs = append(recs, rec)
			return nil
		}
		key := make([]any, len(s.group))
		for i, c := range s.group {
			key[i] = rec[c]
		}
		id, err := jsonOf(key)
		if err != nil {
			return err
		}
		g := groups[string(id)]
		if g == nil {
			g = s.newGroup(key)
			groups[string(id)], order = g, append(order, g)
		}
		g.rows++
		for i, a := range s.aggs {
			if a.col >= 0 {
				g.in[i].add(rec[a.col])
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	for _, g := range order {
		rec := append([]any(nil), g.key...)
		for i, a := range s.aggs {
			v, err := a.result(g.rows, g.in[i])
			if err != nil {
				return nil, fmt.Errorf("%s: %w", s.out[len(s.group)+i].name, err)
			}
			rec = append(rec, v)
		}
		if err := finite(rec); err != nil {
			return nil, err
		}
		recs = append(recs, rec)
	}
	// Nulls go last either way.
	sort.SliceStable(recs, func(i, j int) bool {
		for k, c := range s.sort {
			a, b := recs[i][c], recs[j][c]
			if a == nil || b == nil {
				if (a == nil) != (b == nil) {
					return b == nil
				}
				continue
			}
			if d := compare(a, b); d != 0 {
				return (d < 0) != s.desc[k]
			}
		}
		return false
	})
	if int64(len(recs)) > s.limit {
		recs = recs[:s.limit]
	}
	return recs, nil
}

func writeSummary(ctx context.Context, src *os.File, cfg cty.Value, w io.Writer) (map[string]cty.Value, tfplugin.Diagnostics, error) {
	s, err := summaryOf(cfg)
	if err != nil {
		return nil, nil, err
	}
	recs, err := s.run(ctx, src)
	if err != nil {
		return nil, nil, err
	}
	vals, err := writeRecords(w, s.out, recs)
	return vals, nil, err
}
