package tfplugin

import (
	"context"
	"fmt"
	"io"
	"os/exec"
	"time"

	"github.com/hashicorp/go-hclog"
	"github.com/hashicorp/go-plugin"
	"github.com/zclconf/go-cty/cty"
)

// The handshake every Terraform provider expects.
var handshake = plugin.HandshakeConfig{
	MagicCookieKey:   "TF_PLUGIN_MAGIC_COOKIE",
	MagicCookieValue: "d602bf8f470bc67ca7faa0386276bbdd4330efaf76d1a219cb4d6991ca9872b2",
}

// terraformVersion is the Terraform version mcpd reports to providers.
// Providers only use it in messages and feature checks; mcpd implements
// the protocol at this level.
const terraformVersion = "1.14.0"

// Options configures how a provider process starts.
type Options struct {
	Args   []string
	Env    []string     // KEY=VALUE pairs added to the provider's environment
	Logger hclog.Logger // provider logs; nil discards them
	Stderr io.Writer
}

// Provider is a running Terraform provider.
type Provider struct {
	client   *plugin.Client
	raw      rawClient
	schema   *ProviderSchema
	protocol int
}

// Start launches the provider at path and loads its schema.
func Start(ctx context.Context, path string, opts Options) (*Provider, error) {
	logger := opts.Logger
	if logger == nil {
		logger = hclog.NewNullLogger()
	}
	cmd := exec.Command(path, opts.Args...)
	cmd.Env = ChildEnv(opts.Env...)
	client := plugin.NewClient(&plugin.ClientConfig{
		HandshakeConfig: handshake,
		VersionedPlugins: map[int]plugin.PluginSet{
			5: {"provider": grpcPlugin5{}},
			6: {"provider": grpcPlugin6{}},
		},
		Cmd:              cmd,
		AllowedProtocols: []plugin.Protocol{plugin.ProtocolGRPC},
		Managed:          true,
		AutoMTLS:         true,
		Logger:           logger,
		StartTimeout:     time.Minute,
		SyncStderr:       opts.Stderr,
	})
	rpc, err := client.Client()
	if err != nil {
		client.Kill()
		return nil, fmt.Errorf("start provider %s: %w", path, err)
	}
	disp, err := rpc.Dispense("provider")
	if err != nil {
		client.Kill()
		return nil, fmt.Errorf("provider %s: %w", path, err)
	}
	raw, ok := disp.(rawClient)
	if !ok {
		client.Kill()
		return nil, fmt.Errorf("provider %s: unexpected client %T", path, disp)
	}
	p := &Provider{client: client, raw: raw, protocol: client.NegotiatedVersion()}
	s, _, err := raw.getSchema(ctx)
	if err != nil {
		client.Kill()
		return nil, fmt.Errorf("provider %s schema: %w", path, err)
	}
	p.schema = s
	return p, nil
}

// Protocol is the negotiated plugin protocol version, 5 or 6.
func (p *Provider) Protocol() int { return p.protocol }

// Schema returns the provider's schema.
func (p *Provider) Schema() *ProviderSchema { return p.schema }

// Close stops the provider gracefully, then kills it.
func (p *Provider) Close() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = p.raw.stop(ctx)
	p.client.Kill()
}

// ResourceSchema returns the schema of a resource type.
func (p *Provider) ResourceSchema(typ string) (*Schema, error) {
	s, ok := p.schema.Resources[typ]
	if !ok {
		return nil, fmt.Errorf("provider has no resource type %q", typ)
	}
	return s, nil
}

// DataSourceSchema returns the schema of a data source.
func (p *Provider) DataSourceSchema(typ string) (*Schema, error) {
	s, ok := p.schema.DataSources[typ]
	if !ok {
		return nil, fmt.Errorf("provider has no data source %q", typ)
	}
	return s, nil
}

// Configure configures the provider.
func (p *Provider) Configure(ctx context.Context, cfg cty.Value) (Diagnostics, error) {
	b, err := encode(p.schema.Provider.Block, cfg)
	if err != nil {
		return nil, fmt.Errorf("provider config: %w", err)
	}
	ds, err := p.raw.configure(ctx, b)
	if err != nil {
		return ds, err
	}
	return ds, ds.Err()
}

// Validation targets.
const (
	ValidateProvider = "provider"
	ValidateResource = "resource"
	ValidateData     = "data"
)

// Validate asks the provider to check a provider, resource or data
// source configuration, as Terraform does before configuring, planning
// or reading. Rules that SDKv2 providers declare (Required,
// ConflictsWith, ValidateFunc...) only run here.
func (p *Provider) Validate(ctx context.Context, what, typ string, cfg cty.Value) (Diagnostics, error) {
	var block *Block
	switch what {
	case ValidateProvider:
		block = p.schema.Provider.Block
	case ValidateData:
		s, err := p.DataSourceSchema(typ)
		if err != nil {
			return nil, err
		}
		block = s.Block
	default:
		s, err := p.ResourceSchema(typ)
		if err != nil {
			return nil, err
		}
		block = s.Block
	}
	b, err := encode(block, cfg)
	if err != nil {
		return nil, err
	}
	var ds Diagnostics
	switch what {
	case ValidateProvider:
		ds, err = p.raw.validateProvider(ctx, b)
	case ValidateData:
		ds, err = p.raw.validateData(ctx, typ, b)
	default:
		ds, err = p.raw.validateResource(ctx, typ, b)
	}
	if err != nil {
		return ds, err
	}
	return ds, ds.Err()
}

// PlanResult is the provider's plan for one resource.
type PlanResult struct {
	Planned         cty.Value
	RequiresReplace [][]string
	Private         []byte
	Diagnostics     Diagnostics
}

// Plan asks the provider to plan a change from prior to config. A null
// config plans deletion.
func (p *Provider) Plan(ctx context.Context, typ string, prior, config cty.Value, priorPrivate []byte) (PlanResult, error) {
	s, err := p.ResourceSchema(typ)
	if err != nil {
		return PlanResult{}, err
	}
	proposed := ProposedNew(s.Block, prior, config)
	vals := make([][]byte, 3)
	for i, v := range []cty.Value{prior, proposed, config} {
		if vals[i], err = encode(s.Block, v); err != nil {
			return PlanResult{}, err
		}
	}
	r, err := p.raw.plan(ctx, typ, vals[0], vals[1], vals[2], priorPrivate)
	if err != nil {
		return PlanResult{}, err
	}
	out := PlanResult{RequiresReplace: r.replace, Private: r.private, Diagnostics: r.diags}
	if err := r.diags.Err(); err != nil {
		return out, err
	}
	if out.Planned, err = decode(s.Block, r.planned); err != nil {
		return out, fmt.Errorf("planned state: %w", err)
	}
	out.Planned = StripWriteOnly(s.Block, out.Planned)
	return out, nil
}

// StateResult is a resource state the provider returned.
type StateResult struct {
	State       cty.Value
	Private     []byte
	Diagnostics Diagnostics
}

// Apply carries out a planned change. A null planned value deletes.
func (p *Provider) Apply(ctx context.Context, typ string, prior, planned, config cty.Value, plannedPrivate []byte) (StateResult, error) {
	s, err := p.ResourceSchema(typ)
	if err != nil {
		return StateResult{}, err
	}
	vals := make([][]byte, 3)
	for i, v := range []cty.Value{prior, planned, config} {
		if vals[i], err = encode(s.Block, v); err != nil {
			return StateResult{}, err
		}
	}
	r, err := p.raw.apply(ctx, typ, vals[0], vals[1], vals[2], plannedPrivate)
	if err != nil {
		return StateResult{}, err
	}
	return p.state(s, r)
}

// Read refreshes a resource's state from the real infrastructure. A null
// result means the resource no longer exists.
func (p *Provider) Read(ctx context.Context, typ string, current cty.Value, private []byte) (StateResult, error) {
	s, err := p.ResourceSchema(typ)
	if err != nil {
		return StateResult{}, err
	}
	b, err := encode(s.Block, current)
	if err != nil {
		return StateResult{}, err
	}
	r, err := p.raw.read(ctx, typ, b, private)
	if err != nil {
		return StateResult{}, err
	}
	return p.state(s, r)
}

// ReadData reads a data source.
func (p *Provider) ReadData(ctx context.Context, typ string, config cty.Value) (StateResult, error) {
	s, err := p.DataSourceSchema(typ)
	if err != nil {
		return StateResult{}, err
	}
	b, err := encode(s.Block, config)
	if err != nil {
		return StateResult{}, err
	}
	r, err := p.raw.readData(ctx, typ, b)
	if err != nil {
		return StateResult{}, err
	}
	return p.state(s, r)
}

// Upgrade converts stored JSON state written at version to the current
// schema. Terraform calls it on every state read, and so does mcpd.
func (p *Provider) Upgrade(ctx context.Context, typ string, version int64, stateJSON []byte) (StateResult, error) {
	s, err := p.ResourceSchema(typ)
	if err != nil {
		return StateResult{}, err
	}
	r, err := p.raw.upgrade(ctx, typ, version, stateJSON)
	if err != nil {
		return StateResult{}, err
	}
	return p.state(s, r)
}

// Imported is a resource returned by an import.
type Imported struct {
	Type    string
	State   cty.Value
	Private []byte
}

// Import imports an existing object by its provider-specific id.
func (p *Provider) Import(ctx context.Context, typ, id string) ([]Imported, Diagnostics, error) {
	rs, ds, err := p.raw.importState(ctx, typ, id)
	if err != nil {
		return nil, ds, err
	}
	if err := ds.Err(); err != nil {
		return nil, ds, err
	}
	var out []Imported
	for _, r := range rs {
		s, err := p.ResourceSchema(r.typ)
		if err != nil {
			return nil, ds, err
		}
		v, err := decode(s.Block, r.state)
		if err != nil {
			return nil, ds, err
		}
		out = append(out, Imported{Type: r.typ, State: StripWriteOnly(s.Block, v), Private: r.private})
	}
	return out, ds, nil
}

func (p *Provider) state(s *Schema, r stateResp) (StateResult, error) {
	out := StateResult{Private: r.private, Diagnostics: r.diags}
	// State comes back with errors too: a create that failed part way
	// returns the object it made, which must be tracked, as Terraform does.
	v, err := decode(s.Block, r.state)
	if derr := r.diags.Err(); derr != nil {
		if err == nil {
			out.State = StripWriteOnly(s.Block, v)
		}
		return out, derr
	}
	if err != nil {
		return out, fmt.Errorf("decode state: %w", err)
	}
	out.State = StripWriteOnly(s.Block, v)
	return out, nil
}

// Interface is what the engine needs from a provider. Provider (an
// external plugin) and mcpd's built-in providers implement it.
type Interface interface {
	Schema() *ProviderSchema
	Configure(ctx context.Context, cfg cty.Value) (Diagnostics, error)
	Validate(ctx context.Context, what, typ string, cfg cty.Value) (Diagnostics, error)
	Plan(ctx context.Context, typ string, prior, config cty.Value, priorPrivate []byte) (PlanResult, error)
	Apply(ctx context.Context, typ string, prior, planned, config cty.Value, plannedPrivate []byte) (StateResult, error)
	Read(ctx context.Context, typ string, current cty.Value, private []byte) (StateResult, error)
	ReadData(ctx context.Context, typ string, config cty.Value) (StateResult, error)
	Upgrade(ctx context.Context, typ string, version int64, stateJSON []byte) (StateResult, error)
	Close()
}

var _ Interface = (*Provider)(nil)

// StopAll stops every provider process this process started that is
// still running. For the end of the program only: it stops providers in
// use too.
func StopAll() { plugin.CleanupClients() }
