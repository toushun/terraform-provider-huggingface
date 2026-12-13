package provider

import (
	"context"
	"fmt"
	"regexp"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/booldefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/toushun/terraform-provider-huggingface/internal/hub"
)

type repoResource struct{ c *hub.Client }

var (
	_ resource.ResourceWithImportState    = (*repoResource)(nil)
	_ resource.ResourceWithValidateConfig = (*repoResource)(nil)
	_ resource.ResourceWithConfigure      = (*repoResource)(nil)
)

func newRepoResource() resource.Resource { return &repoResource{} }

type repoModel struct {
	ID                  types.String `tfsdk:"id"`
	Type                types.String `tfsdk:"type"`
	Organization        types.String `tfsdk:"organization"`
	Name                types.String `tfsdk:"name"`
	Private             types.Bool   `tfsdk:"private"`
	Gated               types.String `tfsdk:"gated"`
	DiscussionsDisabled types.Bool   `tfsdk:"discussions_disabled"`
	SpaceSDK            types.String `tfsdk:"space_sdk"`
	DeletionProtection  types.Bool   `tfsdk:"deletion_protection"`
}

func (m repoModel) id() string {
	return m.Type.ValueString() + "/" + m.Organization.ValueString() + "/" + m.Name.ValueString()
}

func (r *repoResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_repo"
}

// Hub repo names: letters, digits, '-', '_', '.'; at most 96 characters.
var nameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,95}$`)

func (r *repoResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	replace := []planmodifier.String{stringplanmodifier.RequiresReplace()}
	resp.Schema = schema.Schema{
		Description: "A model, dataset or space repository on the Hugging Face Hub.",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				Computed:      true,
				Description:   "type/organization/name; also the import ID.",
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"type": schema.StringAttribute{
				Required: true, PlanModifiers: replace,
				Validators:  []validator.String{stringvalidator.OneOf("model", "dataset", "space")},
				Description: "model, dataset or space. The Hub cannot change a repo's type: changing it replaces the repo.",
			},
			"organization": schema.StringAttribute{
				Required: true, PlanModifiers: replace,
				Description: "Owning namespace (organization or user). Changing it replaces the repo.",
			},
			"name": schema.StringAttribute{
				Required: true, PlanModifiers: replace,
				Validators:  []validator.String{stringvalidator.RegexMatches(nameRe, "letters, digits, '-', '_', '.', at most 96")},
				Description: "Repo name. Changing it replaces the repo.",
			},
			"private": schema.BoolAttribute{Required: true},
			"gated": schema.StringAttribute{
				Required:    true,
				Validators:  []validator.String{stringvalidator.OneOf("off", "auto", "manual")},
				Description: "Access requests: off, auto (approved automatically) or manual. Spaces: off only.",
			},
			"discussions_disabled": schema.BoolAttribute{
				Required: true,
				Description: "The Hub accepts this setting but never returns it, so drift made outside " +
					"Terraform is not detected; every apply after an import writes it once.",
			},
			"space_sdk": schema.StringAttribute{
				Optional: true, PlanModifiers: replace,
				Validators:  []validator.String{stringvalidator.OneOf("gradio", "streamlit", "docker", "static")},
				Description: "Spaces only, and required for them. Changing it replaces the space.",
			},
			"deletion_protection": schema.BoolAttribute{
				Optional: true, Computed: true, Default: booldefault.StaticBool(true),
				Description: "While true, destroy (and therefore replacement) fails instead of deleting the repo " +
					"and its data. Set false and apply before destroying.",
			},
		},
	}
}

func (r *repoResource) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	var m repoModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &m)...)
	if resp.Diagnostics.HasError() || m.Type.IsUnknown() || m.SpaceSDK.IsUnknown() {
		return
	}
	isSpace := m.Type.ValueString() == "space"
	switch {
	case isSpace && m.SpaceSDK.IsNull():
		resp.Diagnostics.AddAttributeError(path.Root("space_sdk"), "space_sdk required", "A space needs space_sdk.")
	case !isSpace && !m.SpaceSDK.IsNull():
		resp.Diagnostics.AddAttributeError(path.Root("space_sdk"), "space_sdk only for spaces", "Remove space_sdk.")
	}
	if isSpace && !m.Gated.IsUnknown() && m.Gated.ValueString() != "off" {
		resp.Diagnostics.AddAttributeError(path.Root("gated"), "Spaces cannot be gated", `Set gated = "off".`)
	}
}

func (r *repoResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	if req.ProviderData != nil {
		r.c = req.ProviderData.(*hub.Client)
	}
}

func (r *repoResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan repoModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	typ, org, name := plan.Type.ValueString(), plan.Organization.ValueString(), plan.Name.ValueString()
	err := r.c.CreateRepo(ctx, hub.Repo{Type: typ, Org: org, Name: name,
		Private: plan.Private.ValueBool(), SpaceSDK: plan.SpaceSDK.ValueString()})
	if hub.IsConflict(err) {
		resp.Diagnostics.AddError("Repo already exists",
			fmt.Sprintf("%s already exists on the Hub. Adopt it with: terraform import <address> %s", plan.id(), plan.id()))
		return
	}
	if err != nil {
		resp.Diagnostics.AddError("Creating repo failed", err.Error())
		return
	}
	plan.ID = types.StringValue(plan.id())
	// Gating and discussions are not create options: a second call sets them.
	// If it fails, the state saved here makes Terraform taint the repo; with
	// deletion_protection on, the fix is `terraform untaint` and apply again.
	resp.Diagnostics.Append(resp.State.Set(ctx, plan)...)
	s := hub.Settings{DiscussionsDisabled: plan.DiscussionsDisabled.ValueBoolPointer()}
	if typ != "space" {
		s.Gated = plan.Gated.ValueStringPointer()
	}
	if err := r.c.UpdateSettings(ctx, typ, org, name, s); err != nil {
		resp.Diagnostics.AddError("Repo created, but setting gated/discussions_disabled failed", err.Error())
	}
}

func (r *repoResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var st repoModel
	resp.Diagnostics.Append(req.State.Get(ctx, &st)...)
	if resp.Diagnostics.HasError() {
		return
	}
	got, err := r.c.GetRepo(ctx, st.Type.ValueString(), st.Organization.ValueString(), st.Name.ValueString())
	if hub.IsNotFound(err) {
		// Deleted outside Terraform (or no longer visible to this token).
		resp.State.RemoveResource(ctx)
		return
	}
	if err != nil {
		resp.Diagnostics.AddError("Reading repo failed", err.Error())
		return
	}
	if !strings.EqualFold(got.Org+"/"+got.Name, st.Organization.ValueString()+"/"+st.Name.ValueString()) {
		resp.Diagnostics.AddWarning("Repo was moved",
			fmt.Sprintf("%s now resolves to %s/%s; treating the declared repo as gone.", st.ID.ValueString(), got.Org, got.Name))
		resp.State.RemoveResource(ctx)
		return
	}
	st.ID = types.StringValue(st.id())
	st.Private = types.BoolValue(got.Private)
	st.Gated = types.StringValue(got.Gated)
	if got.Type == "space" {
		st.SpaceSDK = types.StringValue(got.SpaceSDK)
	}
	// discussions_disabled: not readable, keep what state says.
	resp.Diagnostics.Append(resp.State.Set(ctx, st)...)
}

func (r *repoResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, st repoModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &st)...)
	if resp.Diagnostics.HasError() {
		return
	}
	var s hub.Settings
	if !plan.Private.Equal(st.Private) {
		s.Private = plan.Private.ValueBoolPointer()
	}
	if !plan.Gated.Equal(st.Gated) {
		s.Gated = plan.Gated.ValueStringPointer()
	}
	if !plan.DiscussionsDisabled.Equal(st.DiscussionsDisabled) {
		s.DiscussionsDisabled = plan.DiscussionsDisabled.ValueBoolPointer()
	}
	// deletion_protection lives only in state: no call for it.
	if err := r.c.UpdateSettings(ctx, plan.Type.ValueString(), plan.Organization.ValueString(), plan.Name.ValueString(), s); err != nil {
		resp.Diagnostics.AddError("Updating repo settings failed", err.Error())
		return
	}
	plan.ID = types.StringValue(plan.id())
	resp.Diagnostics.Append(resp.State.Set(ctx, plan)...)
}

func (r *repoResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var st repoModel
	resp.Diagnostics.Append(req.State.Get(ctx, &st)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if st.DeletionProtection.ValueBool() {
		resp.Diagnostics.AddError("deletion_protection is on",
			fmt.Sprintf("Refusing to delete %s and all its files. Set deletion_protection = false and apply first "+
				"(a change to type, organization, name or space_sdk also needs this: it replaces the repo).", st.ID.ValueString()))
		return
	}
	err := r.c.DeleteRepo(ctx, st.Type.ValueString(), st.Organization.ValueString(), st.Name.ValueString())
	if err != nil && !hub.IsNotFound(err) {
		resp.Diagnostics.AddError("Deleting repo failed", err.Error())
	}
}

func (r *repoResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	parts := strings.Split(req.ID, "/")
	if len(parts) != 3 || parts[1] == "" || parts[2] == "" ||
		(parts[0] != "model" && parts[0] != "dataset" && parts[0] != "space") {
		resp.Diagnostics.AddError("Bad import ID", "Want type/organization/name, e.g. dataset/example-org/my-dataset; got "+req.ID)
		return
	}
	for attr, v := range map[string]string{"id": req.ID, "type": parts[0], "organization": parts[1], "name": parts[2]} {
		resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root(attr), v)...)
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("deletion_protection"), true)...)
	// discussions_disabled stays null: the next plan writes the configured value.
}
