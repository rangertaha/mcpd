package cli

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"
	"time"
)

// show prints any value as indented "key: value" text, or JSON with --json.
//
//mcpd:stdout
func (g *globals) show(v any) error {
	if g.json {
		return g.printJSON(v)
	}
	var generic any
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	d := json.NewDecoder(strings.NewReader(string(b)))
	d.UseNumber()
	if err := d.Decode(&generic); err != nil {
		return err
	}
	w := bufio.NewWriter(g.stdout)
	render(w, generic, 0)
	return w.Flush()
}

// done reports the result of a command that changed something: v as
// JSON with --json, else the message (format and args, plus a newline).
//
//mcpd:stdout
func (g *globals) done(v any, format string, args ...any) error {
	if g.json {
		return g.printJSON(v)
	}
	_, err := fmt.Fprintf(g.stdout, format+"\n", args...)
	return err
}

// human writes text for people: only where the --json case has already
// been handled (returned) above it.
//
//mcpd:stdout
func (g *globals) human(format string, args ...any) {
	fmt.Fprintf(g.stdout, format, args...)
}

// fields prints ordered key/value pairs, skipping empty values.
//
//mcpd:stdout
func (g *globals) fields(v any, pairs ...[2]string) error {
	if g.json {
		return g.printJSON(v)
	}
	width := 0
	for _, p := range pairs {
		if p[1] != "" && len(p[0]) > width {
			width = len(p[0])
		}
	}
	for _, p := range pairs {
		if p[1] != "" {
			fmt.Fprintf(g.stdout, "%-*s  %s\n", width+1, p[0]+":", p[1])
		}
	}
	return nil
}

func render(w io.Writer, v any, indent int) {
	pad := strings.Repeat("  ", indent)
	switch x := v.(type) {
	case map[string]any:
		keys := make([]string, 0, len(x))
		width := 0
		for k, val := range x {
			if empty(val) {
				continue
			}
			keys = append(keys, k)
			if len(k) > width {
				width = len(k)
			}
		}
		sort.Strings(keys)
		for _, k := range keys {
			val := x[k]
			if scalar(val) {
				fmt.Fprintf(w, "%s%-*s  %s\n", pad, width+1, label(k)+":", text(val, indent))
				continue
			}
			fmt.Fprintf(w, "%s%s:\n", pad, label(k))
			render(w, val, indent+1)
		}
	case []any:
		for _, e := range x {
			if scalar(e) {
				fmt.Fprintf(w, "%s- %s\n", pad, text(e, indent))
				continue
			}
			fmt.Fprintf(w, "%s-\n", pad)
			render(w, e, indent+1)
		}
	default:
		fmt.Fprintf(w, "%s%s\n", pad, text(v, indent))
	}
}

func label(k string) string { return strings.ReplaceAll(k, "_", " ") }

func empty(v any) bool {
	switch x := v.(type) {
	case nil:
		return true
	case string:
		return x == ""
	case map[string]any:
		return len(x) == 0
	case []any:
		return len(x) == 0
	}
	return false
}

func scalar(v any) bool {
	switch v.(type) {
	case map[string]any, []any:
		return false
	}
	return true
}

func text(v any, indent int) string {
	switch x := v.(type) {
	case nil:
		return "-"
	case bool:
		if x {
			return "yes"
		}
		return "no"
	case string:
		if t, err := time.Parse(time.RFC3339Nano, x); err == nil && len(x) >= 20 {
			if t.IsZero() {
				return "-"
			}
			return t.Local().Format("2006-01-02 15:04:05") + " (" + ago(t) + ")"
		}
		if strings.Contains(x, "\n") {
			pad := "\n" + strings.Repeat("  ", indent+1)
			return "|" + pad + strings.ReplaceAll(strings.TrimRight(x, "\n"), "\n", pad)
		}
		return x
	}
	return fmt.Sprint(v)
}

// decodeJSON turns stored JSON (state, context values) into plain values
// so show can render them.
func decodeJSON(s string) any {
	var v any
	d := json.NewDecoder(strings.NewReader(s))
	d.UseNumber()
	if d.Decode(&v) != nil {
		return s
	}
	return v
}

// inline renders a value on one line for a table cell, as plain text:
// text unquoted, lists as a, b, maps as key=value, null as (null).
func inline(v any) string { return inlineAt(v, 0) }

func inlineAt(v any, depth int) string {
	switch x := v.(type) {
	case nil:
		return "(null)"
	case string:
		return x
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	case []any:
		parts := make([]string, len(x))
		for i, e := range x {
			parts[i] = inlineAt(e, depth+1)
		}
		if depth > 0 {
			return "[" + strings.Join(parts, ", ") + "]"
		}
		return strings.Join(parts, ", ")
	case map[string]any:
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		parts := make([]string, len(keys))
		for i, k := range keys {
			parts[i] = k + "=" + inlineAt(x[k], depth+1)
		}
		if depth > 0 {
			return "{" + strings.Join(parts, ", ") + "}"
		}
		return strings.Join(parts, ", ")
	default:
		return fmt.Sprint(x)
	}
}

// cell shortens s to fit a table column.
func cell(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n-3]) + "..."
	}
	return s
}
