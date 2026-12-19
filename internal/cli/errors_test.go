package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"testing"
)

// Commands on things that do not exist say so, naming them: no empty
// tables, no lost ids. Context keys must be usable names.
func TestMissingThingsReported(t *testing.T) {
	base := t.TempDir()
	for k, v := range map[string]string{"MCPD_CONFIG_DIR": base + "/c", "MCPD_STATE_DIR": base + "/s", "MCPD_CACHE_DIR": base + "/k",
		"MCPD_RUNTIME_DIR": base + "/r", "MCPD_SECRET_KEY": "", "CREDENTIALS_DIRECTORY": ""} {
		t.Setenv(k, v)
	}
	mcpd := func(args ...string) (int, string) {
		var out, errb bytes.Buffer
		code := runCLIContext(context.Background(), append([]string{"mcpd"}, args...), strings.NewReader(""), &out, &errb)
		return code, out.String() + errb.String()
	}
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"run", "show", "999"}, `run "999": not found`},
		{[]string{"state", "show", "nope"}, `plan "nope": not found`},
		{[]string{"state", "history", "nope"}, `plan "nope": not found`},
		{[]string{"plugin", "remove", "mcp"}, "built-in provider"},
		{[]string{"context", "set", "_", "", "x"}, "context key is empty"},
		{[]string{"context", "set", "_", "two words", "x"}, "no spaces"},
		{[]string{"secret", "set", "pin", "--value", "123"}, "can't be scrubbed"},
	} {
		code, out := mcpd(c.args...)
		if code == 0 || !strings.Contains(out, c.want) {
			t.Errorf("mcpd %s: exit %d, want %q in:\n%s", strings.Join(c.args, " "), code, c.want, out)
		}
	}
	if code, out := mcpd("context", "set", "_", "oncall", "ops"); code != 0 {
		t.Fatalf("plain key refused: %s", out)
	}
}

// Destructive commands ask first and refuse without a terminal unless
// --yes is given; destroy of a missing plan fails; context values read
// as plain text; listen and metrics_listen cannot share an address.
func TestCLIConsistency(t *testing.T) {
	base := t.TempDir()
	for k, v := range map[string]string{"MCPD_CONFIG_DIR": base + "/c", "MCPD_STATE_DIR": base + "/s", "MCPD_CACHE_DIR": base + "/k",
		"MCPD_RUNTIME_DIR": base + "/r", "MCPD_SECRET_KEY": "", "CREDENTIALS_DIRECTORY": ""} {
		t.Setenv(k, v)
	}
	mcpd := func(stdin string, args ...string) (int, string) {
		var out, errb bytes.Buffer
		code := runCLIContext(context.Background(), append([]string{"mcpd"}, args...), strings.NewReader(stdin), &out, &errb)
		return code, out.String() + errb.String()
	}
	must := func(args ...string) string {
		t.Helper()
		code, out := mcpd("", args...)
		if code != 0 {
			t.Fatalf("mcpd %s: %s", strings.Join(args, " "), out)
		}
		return out
	}
	if code, out := mcpd("", "plan", "destroy", "nope"); code == 0 || !strings.Contains(out, `plan "nope": not found`) {
		t.Errorf("destroy of a missing plan: %d %s", code, out)
	}

	must("secret", "set", "tok", "--value", "s3cret-value")
	if code, out := mcpd("", "secret", "delete", "tok"); code == 0 || !strings.Contains(out, "not confirmed") {
		t.Errorf("secret delete without --yes and no terminal: %d %s", code, out)
	}
	must("secret", "get", "tok")
	if code, out := mcpd("y\n", "secret", "delete", "tok"); code != 0 || !strings.Contains(out, "deleted tok") {
		t.Errorf("secret delete answered yes: %d %s", code, out)
	}

	must("context", "set", "_", "region", "us-east-1")
	must("context", "set", "_", "conf", `{"a":1,"b":[1,2]}`)
	must("context", "set", "_", "z", "null")
	list := must("context", "list")
	if strings.Contains(list, `"`) || strings.Contains(list, "{") || !strings.Contains(list, "a=1, b=[1, 2]") || !strings.Contains(list, "us-east-1") {
		t.Errorf("context list shows raw values:\n%s", list)
	}
	if get := must("context", "get", "_", "z"); !strings.Contains(get, "(null)") {
		t.Errorf("null value hidden:\n%s", get)
	}
	if j := must("--json", "context", "get", "_", "z"); !strings.Contains(j, `"value": null`) || strings.Contains(j, "(null)") {
		t.Errorf("--json null value:\n%s", j)
	}
	if out := must("context", "delete", "_", "region", "--yes"); !strings.Contains(out, "deleted _.region") {
		t.Errorf("context delete: %s", out)
	}
	if h := must("context", "history", "_", "region"); !strings.Contains(h, "(deleted)") || strings.Contains(h, `"us-east-1"`) {
		t.Errorf("context history:\n%s", h)
	}
	if j := must("--json", "context", "history", "_", "region"); !strings.Contains(j, `"deleted": true`) || strings.Contains(j, "(deleted)") {
		t.Errorf("--json history:\n%s", j)
	}

	must("config", "set", "listen", "127.0.0.1:18999")
	if code, _ := mcpd("", "config", "set", "metrics_listen", "localhost:18999"); code == 0 {
		t.Error("metrics_listen on localhost at listen's loopback port accepted")
	}
	if code, out := mcpd("", "config", "set", "metrics_listen", "127.0.0.1:18999"); code == 0 || !strings.Contains(out, "already listen") {
		t.Errorf("metrics_listen on listen's address: %d %s", code, out)
	}
	if code, _ := mcpd("", "config", "set", "metrics_listen", "0.0.0.0:18999"); code == 0 {
		t.Error("metrics_listen on all interfaces at listen's port accepted")
	}
	must("config", "set", "metrics_listen", "127.0.0.1:19000")
	if code, _ := mcpd("", "config", "set", "listen", "127.0.0.1:19000"); code == 0 {
		t.Error("listen on metrics_listen's address accepted")
	}
	if out := must("config", "unset", "listen"); !strings.Contains(out, "(none)") {
		t.Errorf("unset: %s", out)
	}
}

// help works at every level, unknown commands and providers say so, and
// --json output is always valid JSON with [] for empty lists and one
// shape for a context entry.
func TestHelpAndJSONShapes(t *testing.T) {
	base := t.TempDir()
	for k, v := range map[string]string{"MCPD_CONFIG_DIR": base + "/c", "MCPD_STATE_DIR": base + "/s", "MCPD_CACHE_DIR": base + "/k",
		"MCPD_RUNTIME_DIR": base + "/r", "MCPD_SECRET_KEY": "", "CREDENTIALS_DIRECTORY": ""} {
		t.Setenv(k, v)
	}
	mcpd := func(stdin string, args ...string) (int, string, string) {
		var out, errb bytes.Buffer
		code := runCLIContext(context.Background(), append([]string{"mcpd"}, args...), strings.NewReader(stdin), &out, &errb)
		return code, out.String(), errb.String()
	}
	for _, c := range [][]string{{"help"}, {"help", "config"}, {"plan", "help"}, {"help", "plan", "apply"}, {"plan"}, {"help", "p", "ssh"}, {"p", "ssh", "help"}, {"help", "help"}} {
		if code, out, errs := mcpd("", c...); code != 0 || !strings.Contains(out, "NAME:") {
			t.Errorf("mcpd %s: %d %s%s", strings.Join(c, " "), code, out, errs)
		}
	}
	for args, want := range map[string]string{
		"bogus":         `unknown command "bogus" (see mcpd --help)`,
		"provider list": `unknown provider "list"; see mcpd plugin list`,
		"p nosuch":      `unknown provider "nosuch"`,
		"help nope":     `unknown command "nope"`,
		"plan nope":     `unknown command "nope" (see mcpd plan --help)`,
	} {
		if code, _, errs := mcpd("", strings.Fields(args)...); code == 0 || !strings.Contains(errs, want) || strings.Contains(errs, "help topic") {
			t.Errorf("mcpd %s: %d %s", args, code, errs)
		}
	}

	jsonOf := func(args ...string) any {
		t.Helper()
		code, out, errs := mcpd("", append([]string{"--json"}, args...)...)
		var v any
		if code != 0 || json.Unmarshal([]byte(out), &v) != nil {
			t.Fatalf("mcpd --json %s: %d %q %s", strings.Join(args, " "), code, out, errs)
		}
		return v
	}
	if v := jsonOf("config", "get", "listen"); fmt.Sprint(v) != "map[default:<nil> key:listen value:<nil>]" {
		t.Errorf("config get unset: %v", v)
	}
	if code, _, errs := mcpd("", "config", "set", "listen", "127.0.0.1:18111"); code != 0 {
		t.Fatal(errs)
	}
	if v := jsonOf("config", "get", "listen").(map[string]any); v["value"] != "127.0.0.1:18111" {
		t.Errorf("config get: %v", v)
	}
	for _, c := range [][]string{{"context", "list"}, {"plugin", "list", "--kind", "mcp"}, {"secret", "list"}, {"forward", "list"}, {"run", "list"}, {"plan", "list"}} {
		if v, ok := jsonOf(c...).([]any); !ok || len(v) != 0 {
			t.Errorf("mcpd --json %s: %v, want []", strings.Join(c, " "), v)
		}
	}
	if code, _, errs := mcpd("{}", "plan", "create", "tiny", "-f", "-"); code != 0 {
		t.Fatal(errs)
	}
	if v := jsonOf("plan", "show", "tiny").(map[string]any); fmt.Sprint(v["nodes"]) != "[]" || v["nodes"] == nil {
		t.Errorf("plan show nodes: %v", v["nodes"])
	}
	if code, _, errs := mcpd("", "context", "set", "_", "k", "v", "--description", "d"); code != 0 {
		t.Fatal(errs)
	}
	keys := func(m map[string]any) string {
		var ks []string
		for k := range m {
			ks = append(ks, k)
		}
		sort.Strings(ks)
		return strings.Join(ks, ",")
	}
	got := jsonOf("context", "get", "_", "k").(map[string]any)
	listed := jsonOf("context", "list").([]any)[0].(map[string]any)
	if keys(got) != keys(listed) || got["description"] != "d" || listed["locked"] != false {
		t.Errorf("context get %v vs list %v", got, listed)
	}
}

// plan create and update refuse module cycles and updates that would
// break plans using this one, unless --force.
func TestPlanModuleChecks(t *testing.T) {
	base := t.TempDir()
	for k, v := range map[string]string{"MCPD_CONFIG_DIR": base + "/c", "MCPD_STATE_DIR": base + "/s", "MCPD_CACHE_DIR": base + "/k",
		"MCPD_RUNTIME_DIR": base + "/r", "MCPD_SECRET_KEY": "", "CREDENTIALS_DIRECTORY": ""} {
		t.Setenv(k, v)
	}
	mcpd := func(stdin string, args ...string) (int, string) {
		var out, errb bytes.Buffer
		code := runCLIContext(context.Background(), append([]string{"mcpd"}, args...), strings.NewReader(stdin), &out, &errb)
		return code, out.String() + errb.String()
	}
	if code, out := mcpd(`{"modules":{"me":{"plan":"self"}}}`, "plan", "create", "self", "-f", "-"); code == 0 || !strings.Contains(out, "uses itself (self > self)") {
		t.Errorf("self-use: %d %s", code, out)
	}
	if code, out := mcpd(`{"inputs":{"name":{"type":"string"}}}`, "plan", "create", "base", "-f", "-"); code != 0 {
		t.Fatal(out)
	}
	if code, out := mcpd(`{"modules":{"b":{"plan":"base","inputs":{"name":"x"}}}}`, "plan", "create", "top", "-f", "-"); code != 0 {
		t.Fatal(out)
	}
	if code, out := mcpd(`{}`, "plan", "update", "base", "-f", "-"); code == 0 || !strings.Contains(out, "would break plan top") || !strings.Contains(out, "--force") {
		t.Errorf("breaking update: %d %s", code, out)
	}
	if code, out := mcpd(`{}`, "plan", "update", "base", "-f", "-", "--force"); code != 0 {
		t.Errorf("forced update: %s", out)
	}
}

// Commands that change something print their result as JSON with --json.
func TestWriteResultsJSON(t *testing.T) {
	base := t.TempDir()
	for k, v := range map[string]string{"MCPD_CONFIG_DIR": base + "/c", "MCPD_STATE_DIR": base + "/s", "MCPD_CACHE_DIR": base + "/k",
		"MCPD_RUNTIME_DIR": base + "/r", "MCPD_SECRET_KEY": "", "CREDENTIALS_DIRECTORY": ""} {
		t.Setenv(k, v)
	}
	for _, c := range []struct {
		stdin string
		args  []string
		key   string
	}{
		{"", []string{"secret", "set", "tok", "--value", "s3cret-value"}, "stored"},
		{"", []string{"secret", "get", "tok"}, "value"},
		{"", []string{"secret", "delete", "tok", "--yes"}, "deleted"},
		{"", []string{"context", "set", "_", "k", "v"}, "version"},
		{"", []string{"context", "lock", "_", "k"}, "locked"},
		{"", []string{"context", "delete", "_", "k", "--yes"}, "deleted"},
		{"", []string{"config", "set", "listen", "127.0.0.1:18222"}, "value"},
		{"", []string{"config", "unset", "listen"}, "default"},
		{"{}", []string{"plan", "create", "p", "-f", "-"}, "created"},
		{"", []string{"plan", "unlock", "p"}, "released_run"},
		{"", []string{"plan", "delete", "p", "--yes"}, "deleted"},
	} {
		var out, errb bytes.Buffer
		code := runCLIContext(context.Background(), append([]string{"mcpd", "--json"}, c.args...), strings.NewReader(c.stdin), &out, &errb)
		var v map[string]any
		if code != 0 || json.Unmarshal(out.Bytes(), &v) != nil {
			t.Errorf("mcpd --json %s: %d %q %s", strings.Join(c.args, " "), code, out.String(), errb.String())
			continue
		}
		if _, ok := v[c.key]; !ok {
			t.Errorf("mcpd --json %s: no %q in %v", strings.Join(c.args, " "), c.key, v)
		}
	}
}

// plan validate checks a document as saving it would: a module naming a
// plan that does not exist, or a module cycle, is an error here too.
func TestPlanValidateLikeSave(t *testing.T) {
	base := t.TempDir()
	for k, v := range map[string]string{"MCPD_CONFIG_DIR": base + "/c", "MCPD_STATE_DIR": base + "/s", "MCPD_CACHE_DIR": base + "/k",
		"MCPD_RUNTIME_DIR": base + "/r", "MCPD_SECRET_KEY": "", "CREDENTIALS_DIRECTORY": ""} {
		t.Setenv(k, v)
	}
	run := func(stdin string, args ...string) (int, string) {
		var out, errb bytes.Buffer
		code := runCLIContext(context.Background(), append([]string{"mcpd"}, args...), strings.NewReader(stdin), &out, &errb)
		return code, out.String() + errb.String()
	}
	missing := `{"modules":{"m":{"plan":"nope"}}}`
	if code, out := run(missing, "plan", "validate", "-f", "-"); code == 0 {
		t.Fatalf("validate passed a module of a missing plan: %s", out)
	}
	if code, _ := run(missing, "plan", "create", "p", "-f", "-"); code == 0 {
		t.Fatal("create saved a module of a missing plan")
	}
	if code, out := run(`{"resources":{}}`, "plan", "validate", "-f", "-"); code != 0 {
		t.Fatalf("valid document: %d %s", code, out)
	}
	// A refused breaking update names the CLI's override.
	run(`{"inputs":{"name":{"type":"string"}}}`, "plan", "create", "c", "-f", "-")
	run(`{"modules":{"c":{"plan":"c","inputs":{"name":"x"}}}}`, "plan", "create", "b", "-f", "-")
	if code, out := run(`{}`, "plan", "update", "c", "-f", "-"); code == 0 || !strings.Contains(out, "would break plan b") || !strings.Contains(out, "--force") {
		t.Fatalf("breaking update: %d %s", code, out)
	}
}
