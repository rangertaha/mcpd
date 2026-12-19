// Package mcpprovider is mcpd's built-in Terraform provider, "mcp". It
// lets plans use MCP servers as ordinary Terraform nodes:
//
//   - resource mcp_call: calls a tool on create (and again when its
//     server, tool, arguments or triggers change), and optionally a
//     cleanup tool on destroy. The result is kept as state.
//   - data mcp_read: calls a read-only tool; runs on every plan.
//   - data mcp_tools: lists a server's tools.
package mcpprovider

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/zclconf/go-cty/cty"

	"github.com/rangertaha/mcpd/internal/runtime"
	"github.com/rangertaha/mcpd/internal/tfplugin"
)

// Name is the built-in provider's name. A resource type starting with
// "mcp_" uses it.
const Name = "mcp"

// Caller calls MCP tools; runtime.Sessions implements it.
type Caller interface {
	Call(ctx context.Context, server, tool string, args map[string]any) (*runtime.ToolResult, error)
	Tools(ctx context.Context, server string) ([]*mcp.Tool, error)
}

// Provider is the built-in mcp provider.
type Provider struct {
	c      Caller
	schema *tfplugin.ProviderSchema
}

// New returns the provider, calling tools through c.
func New(c Caller) *Provider { return &Provider{c: c, schema: Schema()} }

func attr(t cty.Type, required, optional, computed bool, desc string) *tfplugin.Attribute {
	return &tfplugin.Attribute{Type: t, TypeName: t.FriendlyName(), Required: required, Optional: optional, Computed: computed, Description: desc}
}

func callAttrs() map[string]*tfplugin.Attribute {
	return map[string]*tfplugin.Attribute{
		"server":      attr(cty.String, true, false, false, "Installed MCP server (plugin name)."),
		"tool":        attr(cty.String, true, false, false, "Tool to call."),
		"arguments":   attr(cty.DynamicPseudoType, false, true, false, "Tool arguments, an object."),
		"allow_error": attr(cty.Bool, false, true, false, "Record a tool error as a result instead of failing."),
		"text":        attr(cty.String, false, false, true, "Text content of the result."),
		"structured":  attr(cty.DynamicPseudoType, false, false, true, "Structured content of the result."),
		"is_error":    attr(cty.Bool, false, false, true, "Whether the tool reported an error."),
	}
}

var toolType = cty.Object(map[string]cty.Type{"name": cty.String, "description": cty.String, "input_schema": cty.String})

// Schema returns the provider's schema.
func Schema() *tfplugin.ProviderSchema {
	call := callAttrs()
	call["id"] = attr(cty.String, false, false, true, "server/tool.")
	call["triggers"] = attr(cty.Map(cty.String), false, true, false, "Any change re-runs the call.")
	call["destroy_tool"] = attr(cty.String, false, true, false, "Tool to call when the resource is destroyed.")
	call["destroy_arguments"] = attr(cty.DynamicPseudoType, false, true, false, "Arguments for destroy_tool.")
	return &tfplugin.ProviderSchema{
		Provider: &tfplugin.Schema{Block: &tfplugin.Block{}},
		Resources: map[string]*tfplugin.Schema{
			"mcp_call": {Block: &tfplugin.Block{Attributes: call, Description: "Calls an MCP tool and keeps its result as state."}},
		},
		DataSources: map[string]*tfplugin.Schema{
			"mcp_read": {Block: &tfplugin.Block{Attributes: callAttrs(), Description: "Calls a read-only MCP tool on every plan."}},
			"mcp_tools": {Block: &tfplugin.Block{Description: "Lists an MCP server's tools.", Attributes: map[string]*tfplugin.Attribute{
				"server": attr(cty.String, true, false, false, "Installed MCP server (plugin name)."),
				"tools":  attr(cty.List(toolType), false, false, true, "The server's tools."),
			}}},
		},
	}
}

// Schema returns the provider's schema.
func (p *Provider) Schema() *tfplugin.ProviderSchema { return p.schema }

// Configure does nothing: the provider has no settings.
func (p *Provider) Configure(context.Context, cty.Value) (tfplugin.Diagnostics, error) {
	return nil, nil
}

// Validate checks nothing beyond what the engine checks from the schema.
func (p *Provider) Validate(context.Context, string, string, cty.Value) (tfplugin.Diagnostics, error) {
	return nil, nil
}

// Close does nothing; sessions belong to the caller.
func (p *Provider) Close() {}

func (p *Provider) block(typ string) (*tfplugin.Block, error) {
	s, ok := p.schema.Resources[typ]
	if !ok {
		return nil, fmt.Errorf("provider mcp has no resource type %q", typ)
	}
	return s.Block, nil
}

// replaceKeys are the mcp_call attributes whose change re-runs the call.
var replaceKeys = []string{"server", "tool", "arguments", "triggers"}

// Plan plans an mcp_call change.
func (p *Provider) Plan(_ context.Context, typ string, prior, config cty.Value, _ []byte) (tfplugin.PlanResult, error) {
	b, err := p.block(typ)
	if err != nil {
		return tfplugin.PlanResult{}, err
	}
	if config.IsNull() {
		return tfplugin.PlanResult{Planned: cty.NullVal(b.ImpliedType())}, nil
	}
	if prior.IsNull() {
		return tfplugin.PlanResult{Planned: withUnknownResult(config)}, nil
	}
	var replace [][]string
	for _, k := range replaceKeys {
		if !prior.GetAttr(k).RawEquals(config.GetAttr(k)) {
			replace = append(replace, []string{k})
		}
	}
	if len(replace) > 0 {
		return tfplugin.PlanResult{Planned: withUnknownResult(config), RequiresReplace: replace}, nil
	}
	m := config.AsValueMap()
	for _, k := range []string{"id", "text", "structured", "is_error"} {
		m[k] = prior.GetAttr(k)
	}
	return tfplugin.PlanResult{Planned: cty.ObjectVal(m)}, nil
}

func withUnknownResult(config cty.Value) cty.Value {
	m := config.AsValueMap()
	m["id"] = cty.UnknownVal(cty.String)
	m["text"] = cty.UnknownVal(cty.String)
	m["structured"] = cty.DynamicVal
	m["is_error"] = cty.UnknownVal(cty.Bool)
	return cty.ObjectVal(m)
}

// Apply carries out an mcp_call change.
func (p *Provider) Apply(ctx context.Context, typ string, prior, planned, _ cty.Value, _ []byte) (tfplugin.StateResult, error) {
	b, err := p.block(typ)
	if err != nil {
		return tfplugin.StateResult{}, err
	}
	if planned.IsNull() {
		dt := prior.GetAttr("destroy_tool")
		if !dt.IsNull() {
			res, err := p.call(ctx, prior.GetAttr("server").AsString(), dt.AsString(), prior.GetAttr("destroy_arguments"))
			if err != nil {
				return tfplugin.StateResult{}, err
			}
			if res.IsError && !isTrue(prior.GetAttr("allow_error")) {
				return tfplugin.StateResult{}, fmt.Errorf("destroy tool %s failed: %s", dt.AsString(), res.Text)
			}
		}
		return tfplugin.StateResult{State: cty.NullVal(b.ImpliedType())}, nil
	}
	if !prior.IsNull() && planned.GetAttr("id").IsKnown() {
		return tfplugin.StateResult{State: planned}, nil // in-place update, no call
	}
	m, err := p.run(ctx, planned)
	if err != nil {
		return tfplugin.StateResult{}, err
	}
	m["id"] = cty.StringVal(planned.GetAttr("server").AsString() + "/" + planned.GetAttr("tool").AsString())
	return tfplugin.StateResult{State: cty.ObjectVal(m)}, nil
}

// run calls the tool a config names and returns the config with results.
func (p *Provider) run(ctx context.Context, cfg cty.Value) (map[string]cty.Value, error) {
	server, tool := cfg.GetAttr("server").AsString(), cfg.GetAttr("tool").AsString()
	res, err := p.call(ctx, server, tool, cfg.GetAttr("arguments"))
	if err != nil {
		return nil, err
	}
	if res.IsError && !isTrue(cfg.GetAttr("allow_error")) {
		return nil, fmt.Errorf("tool %s/%s failed: %s", server, tool, res.Text)
	}
	structured, err := tfplugin.FromJSONValue(res.Structured)
	if err != nil {
		return nil, fmt.Errorf("tool %s/%s structured result: %w", server, tool, err)
	}
	m := cfg.AsValueMap()
	m["text"] = cty.StringVal(res.Text)
	m["structured"] = structured
	m["is_error"] = cty.BoolVal(res.IsError)
	return m, nil
}

func (p *Provider) call(ctx context.Context, server, tool string, args cty.Value) (*runtime.ToolResult, error) {
	var m map[string]any
	if !args.IsNull() {
		if !args.IsWhollyKnown() {
			return nil, fmt.Errorf("tool %s/%s: arguments are not known yet", server, tool)
		}
		var ok bool
		if m, ok = tfplugin.ToGo(args).(map[string]any); !ok {
			return nil, fmt.Errorf("tool %s/%s: arguments must be an object, got %s", server, tool, args.Type().FriendlyName())
		}
	}
	return p.c.Call(ctx, server, tool, m)
}

func isTrue(v cty.Value) bool { return !v.IsNull() && v.IsKnown() && v.True() }

// Read returns the recorded state: a tool call result cannot be re-read.
func (p *Provider) Read(_ context.Context, _ string, current cty.Value, private []byte) (tfplugin.StateResult, error) {
	return tfplugin.StateResult{State: current, Private: private}, nil
}

// Upgrade decodes stored state; the schema has one version.
func (p *Provider) Upgrade(_ context.Context, typ string, _ int64, stateJSON []byte) (tfplugin.StateResult, error) {
	b, err := p.block(typ)
	if err != nil {
		return tfplugin.StateResult{}, err
	}
	v, err := tfplugin.ValueFromState(b, stateJSON)
	return tfplugin.StateResult{State: v}, err
}

// ReadData reads mcp_read or mcp_tools.
func (p *Provider) ReadData(ctx context.Context, typ string, cfg cty.Value) (tfplugin.StateResult, error) {
	switch typ {
	case "mcp_read":
		m, err := p.run(ctx, cfg)
		if err != nil {
			return tfplugin.StateResult{}, err
		}
		return tfplugin.StateResult{State: cty.ObjectVal(m)}, nil
	case "mcp_tools":
		server := cfg.GetAttr("server").AsString()
		tools, err := p.c.Tools(ctx, server)
		if err != nil {
			return tfplugin.StateResult{}, err
		}
		vals := make([]cty.Value, 0, len(tools))
		for _, t := range tools {
			schema, _ := json.Marshal(t.InputSchema)
			vals = append(vals, cty.ObjectVal(map[string]cty.Value{
				"name": cty.StringVal(t.Name), "description": cty.StringVal(strings.TrimSpace(t.Description)),
				"input_schema": cty.StringVal(string(schema)),
			}))
		}
		list := cty.ListValEmpty(toolType)
		if len(vals) > 0 {
			list = cty.ListVal(vals)
		}
		return tfplugin.StateResult{State: cty.ObjectVal(map[string]cty.Value{"server": cfg.GetAttr("server"), "tools": list})}, nil
	}
	return tfplugin.StateResult{}, fmt.Errorf("provider mcp has no data source %q", typ)
}

var _ tfplugin.Interface = (*Provider)(nil)
