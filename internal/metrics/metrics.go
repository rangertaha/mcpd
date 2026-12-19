// Package metrics measures mcpd for Prometheus. Terraform providers and
// MCP servers expose no metrics of their own, so mcpd times every call
// it makes to them.
package metrics

import (
	"context"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/zclconf/go-cty/cty"

	"github.com/rangertaha/mcpd/internal/tfplugin"
)

var buckets = []float64{.005, .01, .025, .05, .1, .25, .5, 1, 2.5, 5, 10, 30, 60, 120, 300}

// Registry holds mcpd's collectors.
var Registry = prometheus.NewRegistry()

var (
	ProviderRPC = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name: "mcpd_provider_rpc_seconds", Help: "Duration of Terraform provider RPCs.", Buckets: buckets,
	}, []string{"plugin", "rpc"})
	ProviderErrors = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "mcpd_provider_rpc_errors_total", Help: "Terraform provider RPCs that failed.",
	}, []string{"plugin", "rpc"})
	ProviderStarts = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "mcpd_provider_starts_total", Help: "Provider processes started.",
	}, []string{"plugin"})
	ProviderStartSeconds = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name: "mcpd_provider_start_seconds", Help: "Time to start a provider and load its schema.", Buckets: buckets,
	}, []string{"plugin"})
	PoolSize = prometheus.NewGauge(prometheus.GaugeOpts{Name: "mcpd_provider_pool_size", Help: "Warm providers in the pool."})
	MCPCall  = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name: "mcpd_mcp_call_seconds", Help: "Duration of MCP tool calls to managed servers.", Buckets: buckets,
	}, []string{"server"})
	MCPErrors = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "mcpd_mcp_call_errors_total", Help: "MCP tool calls that failed or returned an error result.",
	}, []string{"server"})
	RunSeconds = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name: "mcpd_run_seconds", Help: "Duration of plan runs.", Buckets: buckets,
	}, []string{"action", "status"})
	NodeSeconds = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name: "mcpd_node_seconds", Help: "Duration of plan nodes.", Buckets: buckets,
	}, []string{"action", "status"})
	RunsActive = prometheus.NewGauge(prometheus.GaugeOpts{Name: "mcpd_runs_running", Help: "Runs in progress."})
	AgentTool  = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name: "mcpd_tool_seconds", Help: "Duration of mcpd's own MCP tools, as agents call them.", Buckets: buckets,
	}, []string{"tool", "status"})
	ConnectOp = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name: "mcpd_connect_seconds", Help: "Duration of connector operations (dial, exec, shell, upload, download).", Buckets: buckets,
	}, []string{"op"})
	ConnectErrors = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "mcpd_connect_errors_total", Help: "Failed connector operations.",
	}, []string{"op"})
	Connections = prometheus.NewGauge(prometheus.GaugeOpts{Name: "mcpd_connections_open", Help: "Open SSH connections."})
)

func init() {
	Registry.MustRegister(ProviderRPC, ProviderErrors, ProviderStarts, ProviderStartSeconds, PoolSize,
		MCPCall, MCPErrors, RunSeconds, NodeSeconds, RunsActive, AgentTool, ConnectOp, ConnectErrors, Connections,
		collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))
}

func observe(plugin, rpc string, start time.Time, err error) {
	ProviderRPC.WithLabelValues(plugin, rpc).Observe(time.Since(start).Seconds())
	if err != nil {
		ProviderErrors.WithLabelValues(plugin, rpc).Inc()
	}
}

// Instrument wraps a provider so every RPC is timed.
func Instrument(plugin string, p tfplugin.Interface) tfplugin.Interface {
	return &instrumented{p: p, plugin: plugin}
}

type instrumented struct {
	p      tfplugin.Interface
	plugin string
}

func (i *instrumented) Schema() *tfplugin.ProviderSchema { return i.p.Schema() }
func (i *instrumented) Close()                           { i.p.Close() }

func (i *instrumented) Configure(ctx context.Context, cfg cty.Value) (tfplugin.Diagnostics, error) {
	t := time.Now()
	d, err := i.p.Configure(ctx, cfg)
	observe(i.plugin, "configure", t, err)
	return d, err
}

func (i *instrumented) Validate(ctx context.Context, what, typ string, cfg cty.Value) (tfplugin.Diagnostics, error) {
	t := time.Now()
	d, err := i.p.Validate(ctx, what, typ, cfg)
	observe(i.plugin, "validate", t, err)
	return d, err
}

func (i *instrumented) Plan(ctx context.Context, typ string, prior, config cty.Value, priv []byte) (tfplugin.PlanResult, error) {
	t := time.Now()
	r, err := i.p.Plan(ctx, typ, prior, config, priv)
	observe(i.plugin, "plan", t, err)
	return r, err
}

func (i *instrumented) Apply(ctx context.Context, typ string, prior, planned, config cty.Value, priv []byte) (tfplugin.StateResult, error) {
	t := time.Now()
	r, err := i.p.Apply(ctx, typ, prior, planned, config, priv)
	observe(i.plugin, "apply", t, err)
	return r, err
}

func (i *instrumented) Read(ctx context.Context, typ string, cur cty.Value, priv []byte) (tfplugin.StateResult, error) {
	t := time.Now()
	r, err := i.p.Read(ctx, typ, cur, priv)
	observe(i.plugin, "read", t, err)
	return r, err
}

func (i *instrumented) ReadData(ctx context.Context, typ string, cfg cty.Value) (tfplugin.StateResult, error) {
	t := time.Now()
	r, err := i.p.ReadData(ctx, typ, cfg)
	observe(i.plugin, "read_data", t, err)
	return r, err
}

func (i *instrumented) Upgrade(ctx context.Context, typ string, v int64, raw []byte) (tfplugin.StateResult, error) {
	t := time.Now()
	r, err := i.p.Upgrade(ctx, typ, v, raw)
	observe(i.plugin, "upgrade", t, err)
	return r, err
}

// Unwrap returns the wrapped provider.
func (i *instrumented) Unwrap() tfplugin.Interface { return i.p }
