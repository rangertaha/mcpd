package tfplugin

import (
	"context"
	"errors"
	"strconv"

	"github.com/hashicorp/go-plugin"
	"google.golang.org/grpc"

	pb "github.com/rangertaha/mcpd/internal/tfproto/tfplugin6"
)

// grpcPlugin6 is the go-plugin side of protocol 6.
type grpcPlugin6 struct{ plugin.NetRPCUnsupportedPlugin }

func (grpcPlugin6) GRPCServer(*plugin.GRPCBroker, *grpc.Server) error {
	return errors.New("mcpd does not serve providers")
}

func (grpcPlugin6) GRPCClient(_ context.Context, _ *plugin.GRPCBroker, c *grpc.ClientConn) (any, error) {
	return &client6{pb.NewProviderClient(c)}, nil
}

type client6 struct{ c pb.ProviderClient }

var caps6 = &pb.ClientCapabilities{WriteOnlyAttributesAllowed: true}

func dv6(b []byte) *pb.DynamicValue { return &pb.DynamicValue{Msgpack: b} }

func undv6(d *pb.DynamicValue) []byte {
	if d == nil {
		return nil
	}
	if len(d.Msgpack) == 0 && len(d.Json) > 0 {
		return d.Json // decode tells the two apart
	}
	return d.Msgpack
}

func diags6(in []*pb.Diagnostic) Diagnostics {
	out := make(Diagnostics, 0, len(in))
	for _, d := range in {
		out = append(out, Diagnostic{
			Error:   d.Severity == pb.Diagnostic_ERROR,
			Summary: d.Summary,
			Detail:  d.Detail,
			Path:    path6(d.Attribute),
		})
	}
	return out
}

func path6(p *pb.AttributePath) []string {
	if p == nil {
		return nil
	}
	var out []string
	for _, s := range p.Steps {
		switch sel := s.Selector.(type) {
		case *pb.AttributePath_Step_AttributeName:
			out = append(out, sel.AttributeName)
		case *pb.AttributePath_Step_ElementKeyString:
			out = append(out, sel.ElementKeyString)
		case *pb.AttributePath_Step_ElementKeyInt:
			out = append(out, strconv.FormatInt(sel.ElementKeyInt, 10))
		}
	}
	return out
}

func schema6(s *pb.Schema) (*Schema, error) {
	if s == nil {
		return &Schema{Block: &Block{}}, nil
	}
	b, err := block6(s.Block)
	if err != nil {
		return nil, err
	}
	return &Schema{Version: s.Version, Block: b}, nil
}

func block6(b *pb.Schema_Block) (*Block, error) {
	out := &Block{Attributes: map[string]*Attribute{}, BlockTypes: map[string]*NestedBlock{}}
	if b == nil {
		return out, nil
	}
	out.Description, out.Deprecated = b.Description, b.Deprecated
	for _, a := range b.Attributes {
		attr, err := attribute6(a)
		if err != nil {
			return nil, err
		}
		out.Attributes[a.Name] = attr
	}
	for _, nb := range b.BlockTypes {
		inner, err := block6(nb.Block)
		if err != nil {
			return nil, err
		}
		out.BlockTypes[nb.TypeName] = &NestedBlock{Block: inner, Nesting: Nesting(nb.Nesting), MinItems: nb.MinItems, MaxItems: nb.MaxItems}
	}
	return out, nil
}

func attribute6(a *pb.Schema_Attribute) (*Attribute, error) {
	ty, err := parseType(a.Type)
	if err != nil {
		return nil, err
	}
	out := &Attribute{
		Type: ty, Description: a.Description, Required: a.Required, Optional: a.Optional,
		Computed: a.Computed, Sensitive: a.Sensitive, WriteOnly: a.WriteOnly, Deprecated: a.Deprecated,
	}
	if a.NestedType != nil {
		obj, err := object6(a.NestedType)
		if err != nil {
			return nil, err
		}
		out.Nested = obj
	}
	out.TypeName = typeName(out.impliedType())
	return out, nil
}

func (c *client6) getSchema(ctx context.Context) (*ProviderSchema, Diagnostics, error) {
	r, err := c.c.GetProviderSchema(ctx, &pb.GetProviderSchema_Request{}, grpc.MaxCallRecvMsgSize(256<<20))
	if err != nil {
		return nil, nil, err
	}
	ds := diags6(r.Diagnostics)
	if err := ds.Err(); err != nil {
		return nil, ds, err
	}
	out := &ProviderSchema{Resources: map[string]*Schema{}, DataSources: map[string]*Schema{}}
	if out.Provider, err = schema6(r.Provider); err != nil {
		return nil, ds, err
	}
	for name, s := range r.ResourceSchemas {
		if out.Resources[name], err = schema6(s); err != nil {
			return nil, ds, err
		}
	}
	for name, s := range r.DataSourceSchemas {
		if out.DataSources[name], err = schema6(s); err != nil {
			return nil, ds, err
		}
	}
	return out, ds, nil
}

func (c *client6) configure(ctx context.Context, cfg []byte) (Diagnostics, error) {
	r, err := c.c.ConfigureProvider(ctx, &pb.ConfigureProvider_Request{TerraformVersion: terraformVersion, Config: dv6(cfg), ClientCapabilities: caps6})
	if err != nil {
		return nil, err
	}
	return diags6(r.Diagnostics), nil
}

func (c *client6) validateResource(ctx context.Context, typ string, cfg []byte) (Diagnostics, error) {
	r, err := c.c.ValidateResourceConfig(ctx, &pb.ValidateResourceConfig_Request{TypeName: typ, Config: dv6(cfg), ClientCapabilities: caps6})
	if err != nil {
		return nil, err
	}
	return diags6(r.Diagnostics), nil
}

func (c *client6) validateData(ctx context.Context, typ string, cfg []byte) (Diagnostics, error) {
	r, err := c.c.ValidateDataResourceConfig(ctx, &pb.ValidateDataResourceConfig_Request{TypeName: typ, Config: dv6(cfg)})
	if err != nil {
		return nil, err
	}
	return diags6(r.Diagnostics), nil
}

func (c *client6) validateProvider(ctx context.Context, cfg []byte) (Diagnostics, error) {
	r, err := c.c.ValidateProviderConfig(ctx, &pb.ValidateProviderConfig_Request{Config: dv6(cfg)})
	if err != nil {
		return nil, err
	}
	return diags6(r.Diagnostics), nil
}

func (c *client6) plan(ctx context.Context, typ string, prior, proposed, cfg, priv []byte) (planResp, error) {
	r, err := c.c.PlanResourceChange(ctx, &pb.PlanResourceChange_Request{
		TypeName: typ, PriorState: dv6(prior), ProposedNewState: dv6(proposed), Config: dv6(cfg),
		PriorPrivate: priv, ClientCapabilities: caps6,
	})
	if err != nil {
		return planResp{}, err
	}
	out := planResp{planned: undv6(r.PlannedState), private: r.PlannedPrivate, diags: diags6(r.Diagnostics)}
	for _, p := range r.RequiresReplace {
		out.replace = append(out.replace, path6(p))
	}
	return out, nil
}

func (c *client6) apply(ctx context.Context, typ string, prior, planned, cfg, priv []byte) (stateResp, error) {
	r, err := c.c.ApplyResourceChange(ctx, &pb.ApplyResourceChange_Request{
		TypeName: typ, PriorState: dv6(prior), PlannedState: dv6(planned), Config: dv6(cfg), PlannedPrivate: priv,
	})
	if err != nil {
		return stateResp{}, err
	}
	return stateResp{state: undv6(r.NewState), private: r.Private, diags: diags6(r.Diagnostics)}, nil
}

func (c *client6) read(ctx context.Context, typ string, cur, priv []byte) (stateResp, error) {
	r, err := c.c.ReadResource(ctx, &pb.ReadResource_Request{TypeName: typ, CurrentState: dv6(cur), Private: priv, ClientCapabilities: caps6})
	if err != nil {
		return stateResp{}, err
	}
	return stateResp{state: undv6(r.NewState), private: r.Private, diags: diags6(r.Diagnostics)}, nil
}

func (c *client6) readData(ctx context.Context, typ string, cfg []byte) (stateResp, error) {
	r, err := c.c.ReadDataSource(ctx, &pb.ReadDataSource_Request{TypeName: typ, Config: dv6(cfg), ClientCapabilities: caps6})
	if err != nil {
		return stateResp{}, err
	}
	return stateResp{state: undv6(r.State), diags: diags6(r.Diagnostics)}, nil
}

func (c *client6) upgrade(ctx context.Context, typ string, version int64, rawJSON []byte) (stateResp, error) {
	r, err := c.c.UpgradeResourceState(ctx, &pb.UpgradeResourceState_Request{TypeName: typ, Version: version, RawState: &pb.RawState{Json: rawJSON}})
	if err != nil {
		return stateResp{}, err
	}
	return stateResp{state: undv6(r.UpgradedState), diags: diags6(r.Diagnostics)}, nil
}

func (c *client6) importState(ctx context.Context, typ, id string) ([]importedResp, Diagnostics, error) {
	r, err := c.c.ImportResourceState(ctx, &pb.ImportResourceState_Request{TypeName: typ, Id: id, ClientCapabilities: caps6})
	if err != nil {
		return nil, nil, err
	}
	var out []importedResp
	for _, ir := range r.ImportedResources {
		out = append(out, importedResp{typ: ir.TypeName, state: undv6(ir.State), private: ir.Private})
	}
	return out, diags6(r.Diagnostics), nil
}

func (c *client6) stop(ctx context.Context) error {
	r, err := c.c.StopProvider(ctx, &pb.StopProvider_Request{})
	if err != nil {
		return err
	}
	if r.Error != "" {
		return errors.New(r.Error)
	}
	return nil
}

func object6(o *pb.Schema_Object) (*Object, error) {
	out := &Object{Attributes: map[string]*Attribute{}, Nesting: Nesting(o.Nesting)}
	for _, a := range o.Attributes {
		attr, err := attribute6(a)
		if err != nil {
			return nil, err
		}
		out.Attributes[a.Name] = attr
	}
	return out, nil
}
