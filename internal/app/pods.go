package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/rangertaha/mcpd/internal/connect"
	"github.com/rangertaha/mcpd/internal/k8scon"
)

func shQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// podExec runs a command in a pod through sh, with env and dir applied.
func (a *App) podExec(ctx context.Context, h Host, r HostExec) (*connect.ExecResult, error) {
	ref, err := h.pod()
	if err != nil {
		return nil, err
	}
	var pre strings.Builder
	keys := make([]string, 0, len(r.Env))
	for k := range r.Env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		fmt.Fprintf(&pre, "export %s=%s; ", k, shQuote(r.Env[k]))
	}
	if r.Dir != "" {
		fmt.Fprintf(&pre, "cd %s && ", shQuote(r.Dir))
	}
	var stdin *strings.Reader
	if r.Stdin != "" {
		stdin = strings.NewReader(r.Stdin)
	}
	start := time.Now()
	var res *k8scon.ExecResult
	if stdin != nil {
		res, err = a.K8s.RunMax(ctx, h.k8s, ref, pre.String()+r.Command, stdin, r.Timeout, r.MaxOutput)
	} else {
		res, err = a.K8s.RunMax(ctx, h.k8s, ref, pre.String()+r.Command, nil, r.Timeout, r.MaxOutput)
	}
	if res == nil {
		return nil, err
	}
	out := &connect.ExecResult{Target: h.Target + " " + res.Pod + "/" + res.Container, Command: r.Command, ExitCode: res.ExitCode,
		Stdout: res.Stdout, Stderr: res.Stderr, Truncated: res.Truncated, Millis: time.Since(start).Milliseconds()}
	if ctx.Err() == nil && err != nil && strings.Contains(err.Error(), "deadline") {
		out.TimedOut = true
	}
	if r.MaxOutput > 0 {
		if len(out.Stdout) > r.MaxOutput {
			out.Stdout, out.Truncated = out.Stdout[:r.MaxOutput], true
		}
		if len(out.Stderr) > r.MaxOutput {
			out.Stderr, out.Truncated = out.Stderr[:r.MaxOutput], true
		}
	}
	return out, err
}

func sum(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

func (a *App) podRead(ctx context.Context, h Host, path string, max int64) ([]byte, *connect.FileInfo, error) {
	ref, err := h.pod()
	if err != nil {
		return nil, nil, err
	}
	b, err := a.K8s.ReadFile(ctx, h.k8s, ref, path, int(max))
	if err != nil {
		return nil, nil, err
	}
	return b, &connect.FileInfo{Target: h.Target + " " + ref.String(), Path: path, Size: int64(len(b)), SHA256: sum(b)}, nil
}

func (a *App) podWrite(ctx context.Context, h Host, path string, content []byte, mode os.FileMode) (*connect.FileInfo, error) {
	ref, err := h.pod()
	if err != nil {
		return nil, err
	}
	if err := a.K8s.WriteFile(ctx, h.k8s, ref, path, content, uint32(mode.Perm())); err != nil {
		return nil, err
	}
	return &connect.FileInfo{Target: h.Target + " " + ref.String(), Path: path, Size: int64(len(content)), SHA256: sum(content)}, nil
}

// Pods lists the pods of a cluster host.
func (a *App) Pods(ctx context.Context, h Host, namespace, selector string) ([]k8scon.PodInfo, error) {
	if h.Kind != KindK8s {
		return nil, fmt.Errorf("%s is not a Kubernetes cluster", h.Ref)
	}
	return a.K8s.Pods(ctx, h.k8s, namespace, selector)
}
