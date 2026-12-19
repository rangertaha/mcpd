package tfplugin

import (
	"context"
	"errors"
	"strconv"

	"github.com/hashicorp/go-plugin"
	"google.golang.org/grpc"

	pb "github.com/rangertaha/mcpd/internal/tfproto/tfplugin5"
)

// grpcPlugin5 is the go-plugin side of protocol 5.
type grpcPlugin5 struct{ plugin.NetRPCUnsupportedPlugin }

func (grpcPlugin5) GRPCServer(*plugin.GRPCBroker, *grpc.Server) error {
	return errors.New("mcpd does not serve providers")
}

func (grpcPlugin5) GRPCClient(_ context.Context, _ *plugin.GRPCBroker, c *grpc.ClientConn) (any, error) {
	return &client5{pb.NewProviderClient(c)}, nil
}

type client5 struct{ c pb.ProviderClient }

var caps5 = &pb.ClientCapabilities{WriteOnlyAttributesAllowed: true}

func dv5(b []byte) *pb.DynamicValue { return &pb.DynamicValue{Msgpack: b} }

func undv5(d *pb.DynamicValue) []byte {
	if d == nil {
		return nil
	}
	if len(d.Msgpack) == 0 && len(d.Json) > 0 {
		return d.Json // decode tells the two apart
	}
	return d.Msgpack
}

func diags5(in []*pb.Diagnostic) Diagnostics {
	out := make(Diagnostics, 0, len(in))
	for _, d := range in {
		out = append(out, Diagnostic{
			Error:   d.Severity == pb.Diagnostic_ERROR,
			Summary: d.Summary,
			Detail:  d.Detail,
			Path:    path5(d.Attribute),
		})
	}
	return out
}

func path5(p *pb.AttributePath) []string {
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

func schema5(s *pb.Schema) (*Schema, error) {
	if s == nil {
		return &Schema{Block: &Block{}}, nil
	}
	b, err := block5(s.Block)
	if err != nil {
		return nil, err
	}
	return &Schema{Version: s.Version, Block: b}, nil
}

func block5(b *pb.Schema_Block) (*Block, error) {
	out := &Block{Attributes: map[string]*Attribute{}, BlockTypes: map[string]*NestedBlock{}}
	if b == nil {
		return out, nil
	}
	out.Description, out.Deprecated = b.Description, b.Deprecated
	for _, a := range b.Attributes {
		attr, err := attribute5(a)
		if err != nil {
			return nil, err
		}
		out.Attributes[a.Name] = attr
	}
	for _, nb := range b.BlockTypes {
		inner, err := block5(nb.Block)
		if err != nil {
			return nil, err
		}
		out.BlockTypes[nb.TypeName] = &NestedBlock{Block: inner, Nesting: Nesting(nb.Nesting), MinItems: nb.MinItems, MaxItems: nb.MaxItems}
	}
	return out, nil
}

func attribute5(a *pb.Schema_Attribute) (*Attribute, error) {
	ty, err := parseType(a.Type)
	if err != nil {
		return nil, err
	}
	out := &Attribute{
		Type: ty, Description: a.Description, Required: a.Required, Optional: a.Optional,
		Computed: a.Computed, Sensitive: a.Sensitive, WriteOnly: a.WriteOnly, Deprecated: a.Deprecated,
	}

	out.TypeName = typeName(out.impliedType())
	return out, nil
}

func (c *client5) getSchema(ctx context.Context) (*ProviderSchema, Diagnostics, error) {
	r, err := c.c.GetSchema(ctx, &pb.GetProviderSchema_Request{}, grpc.MaxCallRecvMsgSize(256<<20))
	if err != nil {
		return nil, nil, err
	}
	ds := diags5(r.Diagnostics)
	if err := ds.Err(); err != nil {
		return nil, ds, err
	}
	out := &ProviderSchema{Resources: map[string]*Schema{}, DataSources: map[string]*Schema{}}
	if out.Provider, err = schema5(r.Provider); err != nil {
		return nil, ds, err
	}
	for name, s := range r.ResourceSchemas {
		if out.Resources[name], err = schema5(s); err != nil {
			return nil, ds, err
		}
	}
	for name, s := range r.DataSourceSchemas {
		if out.DataSources[name], err = schema5(s); err != nil {
			return nil, ds, err
		}
	}
	return out, ds, nil
}

func (c *client5) configure(ctx context.Context, cfg []byte) (Diagnostics, error) {
	r, err := c.c.Configure(ctx, &pb.Configure_Request{TerraformVersion: terraformVersion, Config: dv5(cfg), ClientCapabilities: caps5})
	if err != nil {
		return nil, err
	}
	return diags5(r.Diagnostics), nil
}

func (c *client5) validateResource(ctx context.Context, typ string, cfg []byte) (Diagnostics, error) {
	r, err := c.c.ValidateResourceTypeConfig(ctx, &pb.ValidateResourceTypeConfig_Request{TypeName: typ, Config: dv5(cfg), ClientCapabilities: caps5})
	if err != nil {
		return nil, err
	}
	return diags5(r.Diagnostics), nil
}

func (c *client5) validateData(ctx context.Context, typ string, cfg []byte) (Diagnostics, error) {
	r, err := c.c.ValidateDataSourceConfig(ctx, &pb.ValidateDataSourceConfig_Request{TypeName: typ, Config: dv5(cfg)})
	if err != nil {
		return nil, err
	}
	return diags5(r.Diagnostics), nil
}

func (c *client5) validateProvider(ctx context.Context, cfg []byte) (Diagnostics, error) {
	r, err := c.c.PrepareProviderConfig(ctx, &pb.PrepareProviderConfig_Request{Config: dv5(cfg)})
	if err != nil {
		return nil, err
	}
	return diags5(r.Diagnostics), nil
}

func (c *client5) plan(ctx context.Context, typ string, prior, proposed, cfg, priv []byte) (planResp, error) {
	r, err := c.c.PlanResourceChange(ctx, &pb.PlanResourceChange_Request{
		TypeName: typ, PriorState: dv5(prior), ProposedNewState: dv5(proposed), Config: dv5(cfg),
		PriorPrivate: priv, ClientCapabilities: caps5,
	})
	if err != nil {
		return planResp{}, err
	}
	out := planResp{planned: undv5(r.PlannedState), private: r.PlannedPrivate, diags: diags5(r.Diagnostics)}
	for _, p := range r.RequiresReplace {
		out.replace = append(out.replace, path5(p))
	}
	return out, nil
}

func (c *client5) apply(ctx context.Context, typ string, prior, planned, cfg, priv []byte) (stateResp, error) {
	r, err := c.c.ApplyResourceChange(ctx, &pb.ApplyResourceChange_Request{
		TypeName: typ, PriorState: dv5(prior), PlannedState: dv5(planned), Config: dv5(cfg), PlannedPrivate: priv,
	})
	if err != nil {
		return stateResp{}, err
	}
	return stateResp{state: undv5(r.NewState), private: r.Private, diags: diags5(r.Diagnostics)}, nil
}

func (c *client5) read(ctx context.Context, typ string, cur, priv []byte) (stateResp, error) {
	r, err := c.c.ReadResource(ctx, &pb.ReadResource_Request{TypeName: typ, CurrentState: dv5(cur), Private: priv, ClientCapabilities: caps5})
	if err != nil {
		return stateResp{}, err
	}
	return stateResp{state: undv5(r.NewState), private: r.Private, diags: diags5(r.Diagnostics)}, nil
}

func (c *client5) readData(ctx context.Context, typ string, cfg []byte) (stateResp, error) {
	r, err := c.c.ReadDataSource(ctx, &pb.ReadDataSource_Request{TypeName: typ, Config: dv5(cfg), ClientCapabilities: caps5})
	if err != nil {
		return stateResp{}, err
	}
	return stateResp{state: undv5(r.State), diags: diags5(r.Diagnostics)}, nil
}

func (c *client5) upgrade(ctx context.Context, typ string, version int64, rawJSON []byte) (stateResp, error) {
	r, err := c.c.UpgradeResourceState(ctx, &pb.UpgradeResourceState_Request{TypeName: typ, Version: version, RawState: &pb.RawState{Json: rawJSON}})
	if err != nil {
		return stateResp{}, err
	}
	return stateResp{state: undv5(r.UpgradedState), diags: diags5(r.Diagnostics)}, nil
}

func (c *client5) importState(ctx context.Context, typ, id string) ([]importedResp, Diagnostics, error) {
	r, err := c.c.ImportResourceState(ctx, &pb.ImportResourceState_Request{TypeName: typ, Id: id, ClientCapabilities: caps5})
	if err != nil {
		return nil, nil, err
	}
	var out []importedResp
	for _, ir := range r.ImportedResources {
		out = append(out, importedResp{typ: ir.TypeName, state: undv5(ir.State), private: ir.Private})
	}
	return out, diags5(r.Diagnostics), nil
}

func (c *client5) stop(ctx context.Context) error {
	r, err := c.c.Stop(ctx, &pb.Stop_Request{})
	if err != nil {
		return err
	}
	if r.Error != "" {
		return errors.New(r.Error)
	}
	return nil
}
