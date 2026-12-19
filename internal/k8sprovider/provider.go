// Package k8sprovider is mcpd's built-in "k8s" provider: Kubernetes
// clusters agents and people can reach for shells, commands, files and
// port forwards into pods. It records how to reach a cluster and pins its
// API server certificate; managing Kubernetes objects is left to the
// Terraform kubernetes and helm providers.
package k8sprovider

import (
	"context"
	"fmt"
	"time"

	"github.com/zclconf/go-cty/cty"

	"github.com/rangertaha/mcpd/internal/k8scon"
	"github.com/rangertaha/mcpd/internal/tfplugin"
)

// Name is the provider's name in plans.
const Name = "k8s"

// Provider implements tfplugin.Interface in process.
type Provider struct {
	m      *k8scon.Manager
	schema *tfplugin.ProviderSchema
}

// New returns the provider, connecting through m.
func New(m *k8scon.Manager) *Provider { return &Provider{m: m, schema: Schema()} }

func attr(t cty.Type, use, desc string) *tfplugin.Attribute {
	a := &tfplugin.Attribute{Type: t, TypeName: t.FriendlyName(), Description: desc}
	switch use {
	case "required":
		a.Required = true
	case "optional":
		a.Optional = true
	case "computed":
		a.Computed = true
	case "optional+computed":
		a.Optional, a.Computed = true, true
	}
	return a
}

var podType = cty.Object(map[string]cty.Type{
	"namespace": cty.String, "name": cty.String, "phase": cty.String, "ready": cty.Bool,
	"containers": cty.List(cty.String), "node": cty.String, "ip": cty.String,
})

// Schema is the provider's schema.
func Schema() *tfplugin.ProviderSchema {
	return &tfplugin.ProviderSchema{
		Provider: &tfplugin.Schema{Block: &tfplugin.Block{}},
		Resources: map[string]*tfplugin.Schema{
			"k8s_cluster": {Block: &tfplugin.Block{Description: "A Kubernetes cluster to reach pods in: shells, commands, files and port forwards. The API server certificate is pinned on first contact. Agents use it by name.",
				Attributes: map[string]*tfplugin.Attribute{
					"kubeconfig":         attr(cty.String, "optional", "Path of a kubeconfig file (or give server and credentials)."),
					"context":            attr(cty.String, "optional", "Kubeconfig context (default: its current context)."),
					"server":             attr(cty.String, "optional", "API server URL (https://...), instead of a kubeconfig."),
					"ca_cert_secret":     attr(cty.String, "optional", "Name of the secret holding the cluster CA (PEM)."),
					"token_secret":       attr(cty.String, "optional", "Name of the secret holding a bearer token."),
					"client_cert_secret": attr(cty.String, "optional", "Name of the secret holding a client certificate (PEM)."),
					"client_key_secret":  attr(cty.String, "optional", "Name of the secret holding the client key (PEM)."),
					"namespace":          attr(cty.String, "optional+computed", "Default namespace (default: the kubeconfig context's, or default)."),
					"cert_pin":           attr(cty.String, "optional+computed", "Pinned API server certificate (sha256:HEX). Empty: pinned on first contact."),
					"insecure":           attr(cty.Bool, "optional", "Allow an unpinned API server (not recommended)."),
					"allow_exec_plugin":  attr(cty.Bool, "optional", "Allow kubeconfig credential plugins, which run other programs."),
					"timeout":            attr(cty.String, "optional", "Time limit for API calls, such as 30s (default)."),
					"id":                 attr(cty.String, "computed", "Identifier."),
					"version":            attr(cty.String, "computed", "Kubernetes version of the API server."),
					"connection":         attr(k8scon.Type, "computed", "How to reach the cluster, for other resources."),
				}}},
		},
		DataSources: map[string]*tfplugin.Schema{
			"k8s_pods": {Block: &tfplugin.Block{Description: "Lists pods in a cluster.", Attributes: map[string]*tfplugin.Attribute{
				"connection": attr(k8scon.Type, "required", "Where: ${resource.CLUSTER.connection} of a k8s_cluster."),
				"namespace":  attr(cty.String, "optional", "Namespace (default: the cluster's; * for all)."),
				"selector":   attr(cty.String, "optional", "Label selector, such as app=api."),
				"pods":       attr(cty.List(podType), "computed", "The pods."),
			}}},
		},
	}
}

// Schema implements tfplugin.Interface.
func (p *Provider) Schema() *tfplugin.ProviderSchema { return p.schema }

// Configure does nothing: the provider has no settings.
func (p *Provider) Configure(context.Context, cty.Value) (tfplugin.Diagnostics, error) {
	return nil, nil
}

// Close does nothing; clients belong to the manager.
func (p *Provider) Close() {}

func str(v cty.Value, n string) string {
	a := v.GetAttr(n)
	if a.IsNull() || !a.IsKnown() {
		return ""
	}
	return a.AsString()
}

func isTrue(v cty.Value, n string) bool {
	a := v.GetAttr(n)
	return !a.IsNull() && a.IsKnown() && a.True()
}

func targetOf(cfg cty.Value) (k8scon.Target, error) {
	t := k8scon.Target{Kubeconfig: str(cfg, "kubeconfig"), Context: str(cfg, "context"), Server: str(cfg, "server"),
		CACertSecret: str(cfg, "ca_cert_secret"), TokenSecret: str(cfg, "token_secret"), ClientCertSecret: str(cfg, "client_cert_secret"),
		ClientKeySecret: str(cfg, "client_key_secret"), Namespace: str(cfg, "namespace"), CertPin: str(cfg, "cert_pin"),
		Insecure: isTrue(cfg, "insecure"), AllowExecPlugin: isTrue(cfg, "allow_exec_plugin")}
	if d := str(cfg, "timeout"); d != "" {
		v, err := time.ParseDuration(d)
		if err != nil {
			return t, fmt.Errorf("timeout %q: %w", d, err)
		}
		t.Timeout = v
	}
	return t, t.Validate()
}

func connection(t k8scon.Target) cty.Value {
	s := func(v string) cty.Value {
		if v == "" {
			return cty.NullVal(cty.String)
		}
		return cty.StringVal(v)
	}
	timeout := cty.NullVal(cty.Number)
	if t.Timeout > 0 {
		timeout = cty.NumberFloatVal(t.Timeout.Seconds())
	}
	return cty.ObjectVal(map[string]cty.Value{
		"kubeconfig": s(t.Kubeconfig), "context": s(t.Context), "server": s(t.Server),
		"ca_cert_secret": s(t.CACertSecret), "token_secret": s(t.TokenSecret), "client_cert_secret": s(t.ClientCertSecret),
		"client_key_secret": s(t.ClientKeySecret), "namespace": s(t.Namespace), "cert_pin": s(t.CertPin),
		"insecure": cty.BoolVal(t.Insecure), "allow_exec_plugin": cty.BoolVal(t.AllowExecPlugin), "timeout": timeout,
	})
}

// Validate checks a configuration.
func (p *Provider) Validate(_ context.Context, what, typ string, cfg cty.Value) (tfplugin.Diagnostics, error) {
	if what != tfplugin.ValidateResource || typ != "k8s_cluster" || !cfg.IsWhollyKnown() {
		return nil, nil
	}
	if _, err := targetOf(cfg); err != nil {
		return tfplugin.Diagnostics{{Error: true, Summary: err.Error()}}, nil
	}
	return nil, nil
}

func set(v cty.Value, vals map[string]cty.Value) cty.Value {
	m := v.AsValueMap()
	for k, x := range vals {
		m[k] = x
	}
	return cty.ObjectVal(m)
}

var endpointAttrs = []string{"kubeconfig", "context", "server"}

// Plan plans a change. A pinned certificate is kept while the cluster's
// address is the same.
func (p *Provider) Plan(_ context.Context, typ string, prior, config cty.Value, _ []byte) (tfplugin.PlanResult, error) {
	if typ != "k8s_cluster" {
		return tfplugin.PlanResult{}, fmt.Errorf("provider k8s has no resource type %q", typ)
	}
	b := p.schema.Resources[typ].Block
	if config.IsNull() {
		return tfplugin.PlanResult{Planned: cty.NullVal(b.ImpliedType())}, nil
	}
	same := !prior.IsNull()
	for _, k := range endpointAttrs {
		same = same && prior.GetAttr(k).RawEquals(config.GetAttr(k))
	}
	pin := config.GetAttr("cert_pin")
	if pin.IsNull() {
		pin = cty.UnknownVal(cty.String)
		if same && !prior.GetAttr("cert_pin").IsNull() {
			pin = prior.GetAttr("cert_pin")
		}
	}
	ns := config.GetAttr("namespace")
	if ns.IsNull() {
		ns = cty.UnknownVal(cty.String)
		if same {
			ns = prior.GetAttr("namespace")
		}
	}
	planned := set(config, map[string]cty.Value{"cert_pin": pin, "namespace": ns,
		"id": cty.UnknownVal(cty.String), "version": cty.UnknownVal(cty.String), "connection": cty.UnknownVal(k8scon.Type)})
	if same {
		planned = set(planned, map[string]cty.Value{"id": prior.GetAttr("id")})
		if planned.RawEquals(set(prior, map[string]cty.Value{"version": cty.UnknownVal(cty.String), "connection": cty.UnknownVal(k8scon.Type)})) {
			planned = prior // nothing to change
		}
	}
	return tfplugin.PlanResult{Planned: planned}, nil
}

func (p *Provider) apply(ctx context.Context, v cty.Value) (cty.Value, error) {
	t, err := targetOf(set(v, map[string]cty.Value{"cert_pin": known(v.GetAttr("cert_pin")), "namespace": known(v.GetAttr("namespace"))}))
	if err != nil {
		return cty.NilVal, err
	}
	info, err := p.m.Check(ctx, t)
	if err != nil {
		return cty.NilVal, err
	}
	t.CertPin, t.Namespace = info.CertPin, info.Namespace
	id := t.Server
	if id == "" {
		id = t.Kubeconfig + "#" + t.Context
	}
	return set(v, map[string]cty.Value{"cert_pin": cty.StringVal(info.CertPin), "namespace": cty.StringVal(info.Namespace),
		"id": cty.StringVal(id), "version": cty.StringVal(info.Version), "connection": connection(t)}), nil
}

func known(v cty.Value) cty.Value {
	if !v.IsKnown() {
		return cty.NullVal(v.Type())
	}
	return v
}

// Apply records the cluster, pinning its certificate on first contact.
func (p *Provider) Apply(ctx context.Context, typ string, prior, planned, _ cty.Value, _ []byte) (tfplugin.StateResult, error) {
	if planned.IsNull() {
		if !prior.IsNull() {
			if t, err := targetOf(prior); err == nil {
				p.m.Disconnect(t)
			}
		}
		return tfplugin.StateResult{State: planned}, nil
	}
	st, err := p.apply(ctx, planned)
	if err != nil {
		return tfplugin.StateResult{}, err
	}
	return tfplugin.StateResult{State: st}, nil
}

// Read checks the cluster is still reachable with the pinned certificate.
func (p *Provider) Read(ctx context.Context, _ string, current cty.Value, private []byte) (tfplugin.StateResult, error) {
	if current.IsNull() {
		return tfplugin.StateResult{State: current, Private: private}, nil
	}
	t, err := targetOf(current)
	if err != nil {
		return tfplugin.StateResult{}, err
	}
	info, err := p.m.Check(ctx, t)
	if err != nil {
		return tfplugin.StateResult{}, err
	}
	return tfplugin.StateResult{State: set(current, map[string]cty.Value{"version": cty.StringVal(info.Version)}), Private: private}, nil
}

// Upgrade decodes stored state.
func (p *Provider) Upgrade(_ context.Context, typ string, _ int64, stateJSON []byte) (tfplugin.StateResult, error) {
	s, ok := p.schema.Resources[typ]
	if !ok {
		return tfplugin.StateResult{}, fmt.Errorf("provider k8s has no resource type %q", typ)
	}
	v, err := tfplugin.ValueFromState(s.Block, stateJSON)
	return tfplugin.StateResult{State: v}, err
}

// ReadData lists pods.
func (p *Provider) ReadData(ctx context.Context, typ string, cfg cty.Value) (tfplugin.StateResult, error) {
	if typ != "k8s_pods" {
		return tfplugin.StateResult{}, fmt.Errorf("provider k8s has no data source %q", typ)
	}
	t, err := k8scon.FromValue(cfg.GetAttr("connection"))
	if err != nil {
		return tfplugin.StateResult{}, err
	}
	pods, err := p.m.Pods(ctx, t, str(cfg, "namespace"), str(cfg, "selector"))
	if err != nil {
		return tfplugin.StateResult{}, err
	}
	vals := make([]cty.Value, 0, len(pods))
	for _, pi := range pods {
		cs := make([]cty.Value, len(pi.Containers))
		for i, c := range pi.Containers {
			cs[i] = cty.StringVal(c)
		}
		list := cty.ListValEmpty(cty.String)
		if len(cs) > 0 {
			list = cty.ListVal(cs)
		}
		vals = append(vals, cty.ObjectVal(map[string]cty.Value{"namespace": cty.StringVal(pi.Namespace), "name": cty.StringVal(pi.Name),
			"phase": cty.StringVal(pi.Phase), "ready": cty.BoolVal(pi.Ready), "containers": list,
			"node": cty.StringVal(pi.Node), "ip": cty.StringVal(pi.IP)}))
	}
	l := cty.ListValEmpty(podType)
	if len(vals) > 0 {
		l = cty.ListVal(vals)
	}
	return tfplugin.StateResult{State: set(cfg, map[string]cty.Value{"pods": l})}, nil
}

// Ensure interface compliance.
var _ tfplugin.Interface = (*Provider)(nil)
