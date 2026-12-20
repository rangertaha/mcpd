// Command testprovider is a small Terraform provider used by mcpd's tests.
// It serves protocol 6, or protocol 5 when TESTPROVIDER_PROTOCOL=5.
//
// Resource mcpdtest_file writes a file; data source mcpdtest_echo returns
// its input. The provider's "prefix" setting is prepended to file content.
package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/datasource"
	dschema "github.com/hashicorp/terraform-plugin-framework/datasource/schema"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/provider"
	pschema "github.com/hashicorp/terraform-plugin-framework/provider/schema"
	"github.com/hashicorp/terraform-plugin-framework/providerserver"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	rschema "github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

func main() {
	opts := providerserver.ServeOpts{Address: "registry.terraform.io/rangertaha/mcpdtest"}
	var err error
	if os.Getenv("TESTPROVIDER_PROTOCOL") == "5" {
		opts.ProtocolVersion = 5
	}
	err = providerserver.Serve(context.Background(), func() provider.Provider { return &prov{} }, opts)
	if err != nil {
		log.Fatal(err)
	}
}

type prov struct{ prefix string }

type provModel struct {
	Prefix   types.String `tfsdk:"prefix"`
	Endpoint types.String `tfsdk:"endpoint"`
}

func (p *prov) Metadata(_ context.Context, _ provider.MetadataRequest, r *provider.MetadataResponse) {
	r.TypeName = "mcpdtest"
}

func (p *prov) Schema(_ context.Context, _ provider.SchemaRequest, r *provider.SchemaResponse) {
	r.Schema = pschema.Schema{Attributes: map[string]pschema.Attribute{
		"prefix":   pschema.StringAttribute{Optional: true, Sensitive: true},
		"endpoint": pschema.StringAttribute{Optional: true}, // unused: a setting that is not a secret
	}}
}

func (p *prov) Configure(ctx context.Context, req provider.ConfigureRequest, r *provider.ConfigureResponse) {
	var m provModel
	r.Diagnostics.Append(req.Config.Get(ctx, &m)...)
	p.prefix = m.Prefix.ValueString()
	// Test hook: refuse the configuration, echoing it (a bad credential).
	if strings.HasPrefix(p.prefix, "fail-configure") {
		r.Diagnostics.AddError("configure failed", "rejected credential "+p.prefix)
		return
	}
	r.ResourceData, r.DataSourceData = p, p
}

func (p *prov) Resources(context.Context) []func() resource.Resource {
	return []func() resource.Resource{func() resource.Resource { return &fileRes{} }}
}

func (p *prov) DataSources(context.Context) []func() datasource.DataSource {
	return []func() datasource.DataSource{func() datasource.DataSource { return &echo{} }}
}

type fileRes struct{ p *prov }

type fileModel struct {
	ID       types.String `tfsdk:"id"`
	Filename types.String `tfsdk:"filename"`
	Content  types.String `tfsdk:"content"`
	Written  types.String `tfsdk:"written"`
	Tags     types.Map    `tfsdk:"tags"`
	SecretWO types.String `tfsdk:"secret_wo"`
	Password types.String `tfsdk:"password"`
}

func (f *fileRes) Metadata(_ context.Context, _ resource.MetadataRequest, r *resource.MetadataResponse) {
	r.TypeName = "mcpdtest_file"
}

func (f *fileRes) Schema(_ context.Context, _ resource.SchemaRequest, r *resource.SchemaResponse) {
	r.Schema = rschema.Schema{Attributes: map[string]rschema.Attribute{
		"id": rschema.StringAttribute{Computed: true, PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()}},
		"filename": rschema.StringAttribute{Required: true,
			PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()}},
		"content": rschema.StringAttribute{Required: true},
		"written": rschema.StringAttribute{Computed: true},
		"tags":    rschema.MapAttribute{Optional: true, ElementType: types.StringType},
		// Write-only: the provider sees it in config and writes it next to
		// the file; it never comes back in state.
		"secret_wo": rschema.StringAttribute{Optional: true, WriteOnly: true},
		// Sensitive (stored, but must be given as a secret reference).
		"password": rschema.StringAttribute{Optional: true, Sensitive: true},
	}}
}

func (f *fileRes) Configure(_ context.Context, req resource.ConfigureRequest, _ *resource.ConfigureResponse) {
	if p, ok := req.ProviderData.(*prov); ok {
		f.p = p
	}
}

func (f *fileRes) write(m *fileModel) error {
	text := f.p.prefix + m.Content.ValueString()
	if err := os.MkdirAll(filepath.Dir(m.Filename.ValueString()), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(m.Filename.ValueString(), []byte(text), 0o644); err != nil {
		return err
	}
	m.ID, m.Written = m.Filename, types.StringValue(text)
	return nil
}

// writeOnly saves the write-only value from config beside the file.
func (f *fileRes) writeOnly(ctx context.Context, cfg tfsdk.Config, m *fileModel) error {
	var wo types.String
	if d := cfg.GetAttribute(ctx, path.Root("secret_wo"), &wo); d.HasError() {
		return fmt.Errorf("secret_wo: %v", d)
	}
	m.SecretWO = types.StringNull()
	if wo.IsNull() || wo.IsUnknown() {
		return nil
	}
	return os.WriteFile(m.Filename.ValueString()+".wo", []byte(wo.ValueString()), 0o600)
}

func (f *fileRes) Create(ctx context.Context, req resource.CreateRequest, r *resource.CreateResponse) {
	var m fileModel
	r.Diagnostics.Append(req.Plan.Get(ctx, &m)...)
	if err := f.writeOnly(ctx, req.Config, &m); err != nil {
		r.Diagnostics.AddError("write-only", err.Error())
		return
	}
	if err := f.write(&m); err != nil {
		r.Diagnostics.AddError("write failed", err.Error())
		return
	}
	r.Diagnostics.Append(r.State.Set(ctx, &m)...)
	// Test hook: fail after creating, returning the partial object.
	if strings.HasPrefix(m.Content.ValueString(), "partial-fail") {
		r.Diagnostics.AddError("create failed part way", "test hook")
	}
}

// ImportState adopts an existing file by path.
func (f *fileRes) ImportState(ctx context.Context, req resource.ImportStateRequest, r *resource.ImportStateResponse) {
	// Test hook: fail echoing the provider's prefix (a bad credential).
	if strings.HasPrefix(req.ID, "fail-import") {
		r.Diagnostics.AddError("import failed", "bad credentials for "+f.p.prefix)
		return
	}
	r.Diagnostics.Append(r.State.SetAttribute(ctx, path.Root("id"), req.ID)...)
	r.Diagnostics.Append(r.State.SetAttribute(ctx, path.Root("filename"), req.ID)...)
}

func (f *fileRes) Read(ctx context.Context, req resource.ReadRequest, r *resource.ReadResponse) {
	var m fileModel
	r.Diagnostics.Append(req.State.Get(ctx, &m)...)
	b, err := os.ReadFile(m.Filename.ValueString())
	if os.IsNotExist(err) {
		r.State.RemoveResource(ctx)
		return
	}
	if err != nil {
		r.Diagnostics.AddError("read failed", err.Error())
		return
	}
	m.Written = types.StringValue(string(b))
	if m.Content.IsNull() {
		m.Content = types.StringValue(strings.TrimPrefix(string(b), f.p.prefix)) // imported
	}
	r.Diagnostics.Append(r.State.Set(ctx, &m)...)
}

func (f *fileRes) Update(ctx context.Context, req resource.UpdateRequest, r *resource.UpdateResponse) {
	var m fileModel
	r.Diagnostics.Append(req.Plan.Get(ctx, &m)...)
	// Test hook: fail keeping the prior state, with an error that echoes
	// the provider's prefix (as an API echoes a bad credential).
	if strings.HasPrefix(m.Content.ValueString(), "update-fail") {
		var prior fileModel
		r.Diagnostics.Append(req.State.Get(ctx, &prior)...)
		r.Diagnostics.Append(r.State.Set(ctx, &prior)...)
		r.Diagnostics.AddError("update failed", "bad credentials for "+f.p.prefix)
		return
	}
	if err := f.writeOnly(ctx, req.Config, &m); err != nil {
		r.Diagnostics.AddError("write-only", err.Error())
		return
	}
	if err := f.write(&m); err != nil {
		r.Diagnostics.AddError("write failed", err.Error())
		return
	}
	r.Diagnostics.Append(r.State.Set(ctx, &m)...)
}

func (f *fileRes) Delete(ctx context.Context, req resource.DeleteRequest, r *resource.DeleteResponse) {
	var m fileModel
	r.Diagnostics.Append(req.State.Get(ctx, &m)...)
	if strings.Contains(m.Content.ValueString(), "sticky") { // test hook
		r.Diagnostics.AddError("delete failed", "test hook")
		return
	}
	if err := os.Remove(m.Filename.ValueString()); err != nil && !os.IsNotExist(err) {
		r.Diagnostics.AddError("delete failed", err.Error())
	}
}

type echo struct{}

type echoModel struct {
	Input  types.String `tfsdk:"input"`
	Output types.String `tfsdk:"output"`
}

func (e *echo) Metadata(_ context.Context, _ datasource.MetadataRequest, r *datasource.MetadataResponse) {
	r.TypeName = "mcpdtest_echo"
}

func (e *echo) Schema(_ context.Context, _ datasource.SchemaRequest, r *datasource.SchemaResponse) {
	r.Schema = dschema.Schema{Attributes: map[string]dschema.Attribute{
		"input":  dschema.StringAttribute{Required: true},
		"output": dschema.StringAttribute{Computed: true},
	}}
}

func (e *echo) Read(ctx context.Context, req datasource.ReadRequest, r *datasource.ReadResponse) {
	var m echoModel
	r.Diagnostics.Append(req.Config.Get(ctx, &m)...)
	m.Output = types.StringValue(fmt.Sprintf("echo: %s", m.Input.ValueString()))
	if k, ok := strings.CutPrefix(m.Input.ValueString(), "env:"); ok { // test hook: the process env
		m.Output = types.StringValue(os.Getenv(k))
	}
	if f, ok := strings.CutPrefix(m.Input.ValueString(), "file:"); ok { // test hook: read a file
		b, err := os.ReadFile(f)
		if err != nil {
			r.Diagnostics.AddError("read failed", err.Error())
			return
		}
		m.Output = types.StringValue(string(b))
	}
	r.Diagnostics.Append(r.State.Set(ctx, &m)...)
}

// ModifyPlan is a test hook: content starting with "plan-fail" fails at
// plan time.
func (f *fileRes) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, r *resource.ModifyPlanResponse) {
	if req.Plan.Raw.IsNull() {
		return
	}
	var m fileModel
	r.Diagnostics.Append(req.Plan.Get(ctx, &m)...)
	if strings.HasPrefix(m.Content.ValueString(), "plan-fail") {
		r.Diagnostics.AddError("plan failed", "test hook")
	}
}

var _ resource.ResourceWithModifyPlan = (*fileRes)(nil)
