// Package hookstest tests scripts/hooks against throwaway repositories.
package hookstest

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const zero = "0000000000000000000000000000000000000000"

// env is the environment without anything an outer run passes down:
// FAST (the hook's own switch), and GIT_* variables, which inside a git
// hook could point these commands at the real repository.
func env(extra ...string) []string {
	var out []string
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "GIT_") || strings.HasPrefix(kv, "FAST=") {
			continue
		}
		out = append(out, kv)
	}
	return append(out, extra...)
}

// repo makes a repository with a stub Makefile whose check and fuzz
// targets say they ran (check fails when FAILCHECK exists).
func repo(t *testing.T) (string, func(args ...string) string) {
	t.Helper()
	dir := t.TempDir()
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = env("GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com",
			"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com", "GIT_CONFIG_GLOBAL=/dev/null")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
		}
		return strings.TrimSpace(string(out))
	}
	git("init", "-q", "-b", "feature")
	mk := "check:\n\t@echo CHECK-RAN; test ! -e FAILCHECK\nfuzz:\n\t@echo FUZZ-RAN\n"
	if err := os.WriteFile(filepath.Join(dir, "Makefile"), []byte(mk), 0o644); err != nil {
		t.Fatal(err)
	}
	git("add", ".")
	git("commit", "-q", "-m", "feat: start")
	return dir, git
}

// push runs the hook as git would for pushing sha to remote ref.
func push(t *testing.T, dir, ref, sha string, extra ...string) (string, error) {
	t.Helper()
	return pushLine(t, dir, "refs/heads/x "+sha+" "+ref+" "+zero, extra...)
}

// pushLine runs the hook with one line of git's pre-push input:
// "local_ref local_sha remote_ref remote_sha".
func pushLine(t *testing.T, dir, line string, extra ...string) (string, error) {
	t.Helper()
	hook, _ := filepath.Abs("../../scripts/hooks/pre-push")
	cmd := exec.Command(hook, "origin", "/dev/null")
	cmd.Dir = dir
	cmd.Env = env(append(extra, "GIT_CONFIG_GLOBAL=/dev/null", "TMPDIR="+t.TempDir())...)
	cmd.Stdin = strings.NewReader(line + "\n")
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func TestPrePush(t *testing.T) {
	if _, err := exec.LookPath("make"); err != nil {
		t.Skip("make not installed")
	}
	dir, git := repo(t)
	head := git("rev-parse", "HEAD")

	if out, err := push(t, dir, "refs/heads/feature/x", head); err != nil || !strings.Contains(out, "CHECK-RAN") || !strings.Contains(out, "FUZZ-RAN") {
		t.Fatalf("clean push: %v\n%s", err, out)
	}
	if out, err := push(t, dir, "refs/heads/feature/x", head, "FAST=1"); err != nil || !strings.Contains(out, "CHECK-RAN") || strings.Contains(out, "FUZZ-RAN") {
		t.Fatalf("FAST=1 push: %v\n%s", err, out)
	}
	for _, ref := range []string{"refs/heads/main", "refs/heads/develop"} {
		if out, err := push(t, dir, ref, head); err == nil || !strings.Contains(out, "direct push") {
			t.Errorf("push to %s: %v\n%s", ref, err, out)
		}
	}
	if out, err := push(t, dir, "refs/tags/v1.0.0", head); err != nil || strings.Contains(out, "CHECK-RAN") {
		t.Errorf("tag push: %v\n%s", err, out)
	}

	git("config", "hooks.denyword", "Forbiddenword")
	for msg, want := range map[string]string{
		"feat: x\n\nCo-authored-by: Someone <s@example.com>": "Co-authored-by",
		"feat: x\n\nGenerated with a tool":                   "generated with",
		"feat: mention forbiddenword here":                   "hooks.denyword",
		"wip":                                                "subject",
		"WIP: half done":                                     "subject",
		"fixup! feat: start":                                 "subject",
		"squash! feat: start":                                "subject",
	} {
		git("commit", "-q", "--allow-empty", "-m", msg)
		if out, err := push(t, dir, "refs/heads/feature/x", git("rev-parse", "HEAD")); err == nil || !strings.Contains(out, want) || strings.Contains(out, "CHECK-RAN") {
			t.Errorf("%q: %v\n%s", msg, err, out)
		}
		git("reset", "-q", "--hard", head)
	}
	git("commit", "-q", "--allow-empty", "-m", "feat: wipe the cache") // "wipe" is not "wip"
	if out, err := push(t, dir, "refs/heads/feature/x", git("rev-parse", "HEAD"), "FAST=1"); err != nil {
		t.Errorf("wipe subject: %v\n%s", err, out)
	}

	if err := os.WriteFile(filepath.Join(dir, "FAILCHECK"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	git("add", "FAILCHECK")
	git("commit", "-q", "-m", "feat: break the gate")
	if out, err := push(t, dir, "refs/heads/feature/x", git("rev-parse", "HEAD"), "FAST=1"); err == nil || !strings.Contains(out, "make check failed") {
		t.Errorf("failing gate: %v\n%s", err, out)
	}
	if wt := git("worktree", "list"); strings.Count(wt, "\n") != 0 {
		t.Errorf("worktrees left behind:\n%s", wt)
	}
}

// A force push over commits this clone does not have still checks every
// commit being pushed.
func TestPrePushForceUnknownRemote(t *testing.T) {
	dir, git := repo(t)
	git("commit", "-q", "--allow-empty", "-m", "feat: x\n\nCo-authored-by: Someone <s@example.com>")
	unknown := "1234567890abcdef1234567890abcdef12345678"
	out, err := pushLine(t, dir, "refs/heads/x "+git("rev-parse", "HEAD")+" refs/heads/feature/x "+unknown, "FAST=1")
	if err == nil || !strings.Contains(out, "Co-authored-by") {
		t.Fatalf("force push over an unknown remote commit: %v\n%s", err, out)
	}
}

// A tag push skips the gate, never the message checks: not for the
// tagged commit, nor for an annotated tag's own message.
func TestPrePushTagMessages(t *testing.T) {
	dir, git := repo(t)
	clean := git("rev-parse", "HEAD")
	git("commit", "-q", "--allow-empty", "-m", "feat: x\n\nCo-authored-by: Someone <s@example.com>")
	if out, err := push(t, dir, "refs/tags/v1.0.0", git("rev-parse", "HEAD")); err == nil || !strings.Contains(out, "Co-authored-by") {
		t.Fatalf("tag on a commit with a trailer: %v\n%s", err, out)
	}
	git("tag", "-a", "v2.0.0", "-m", "release\n\nGenerated with a tool", clean)
	if out, err := push(t, dir, "refs/tags/v2.0.0", git("rev-parse", "v2.0.0")); err == nil || !strings.Contains(out, "generated with") {
		t.Fatalf("annotated tag message: %v\n%s", err, out)
	}
	git("tag", "-a", "v3.0.0", "-m", "release 3", clean)
	if out, err := push(t, dir, "refs/tags/v3.0.0", git("rev-parse", "v3.0.0")); err != nil || strings.Contains(out, "CHECK-RAN") {
		t.Fatalf("clean annotated tag: %v\n%s", err, out)
	}
}

// Deleting main or develop is refused; deleting another branch is not.
func TestPrePushDeleteProtected(t *testing.T) {
	dir, git := repo(t)
	head := git("rev-parse", "HEAD")
	for _, ref := range []string{"refs/heads/main", "refs/heads/develop"} {
		if out, err := pushLine(t, dir, "(delete) "+zero+" "+ref+" "+head); err == nil || !strings.Contains(out, "deleting") {
			t.Errorf("delete %s: %v\n%s", ref, err, out)
		}
	}
	if out, err := pushLine(t, dir, "(delete) "+zero+" refs/heads/feature/old "+head); err != nil {
		t.Errorf("delete a feature branch: %v\n%s", err, out)
	}
}
