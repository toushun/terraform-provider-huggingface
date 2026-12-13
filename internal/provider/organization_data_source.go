package provider

import (
	"context"

	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/datasource/schema"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/toushun/terraform-provider-huggingface/internal/hub"
)

// The Hub API cannot create, rename or delete an organization (that is
// done on the website), so an organization is read, never managed: this
// data source fails when the organization does not exist, which makes it
// a check that a namespace is an organization before repos go into it.
type organizationDataSource struct{ c *hub.Client }

func newOrganizationDataSource() datasource.DataSource { return &organizationDataSource{} }

type organizationModel struct {
	Name         types.String `tfsdk:"name"`
	Fullname     types.String `tfsdk:"fullname"`
	Details      types.String `tfsdk:"details"`
	AvatarURL    types.String `tfsdk:"avatar_url"`
	Verified     types.Bool   `tfsdk:"verified"`
	Plan         types.String `tfsdk:"plan"`
	NumUsers     types.Int64  `tfsdk:"num_users"`
	NumModels    types.Int64  `tfsdk:"num_models"`
	NumDatasets  types.Int64  `tfsdk:"num_datasets"`
	NumSpaces    types.Int64  `tfsdk:"num_spaces"`
	NumFollowers types.Int64  `tfsdk:"num_followers"`
	NumPapers    types.Int64  `tfsdk:"num_papers"`
}

func (d *organizationDataSource) Metadata(_ context.Context, req datasource.MetadataRequest, resp *datasource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_organization"
}

func (d *organizationDataSource) Schema(_ context.Context, _ datasource.SchemaRequest, resp *datasource.SchemaResponse) {
	count := func(what string) schema.Int64Attribute {
		return schema.Int64Attribute{Computed: true, Description: "Number of " + what + "."}
	}
	resp.Schema = schema.Schema{
		Description: "An existing organization's public overview (GET /api/organizations/{name}/overview). " +
			"Fails if no organization has the name (a user's name included). " +
			"Organizations are created on the website: the Hub API cannot create, rename or delete one.",
		Attributes: map[string]schema.Attribute{
			"name": schema.StringAttribute{Required: true, Description: "The organization's name: the namespace of its repos.",
				Validators: []validator.String{validNamespace}},
			"fullname":      schema.StringAttribute{Computed: true, Description: "Display name."},
			"details":       schema.StringAttribute{Computed: true, Description: "Description; empty if none."},
			"avatar_url":    schema.StringAttribute{Computed: true, Description: "URL of the avatar image."},
			"verified":      schema.BoolAttribute{Computed: true, Description: "Whether the Hub has verified the organization."},
			"plan":          schema.StringAttribute{Computed: true, Description: "Paid plan, e.g. team or enterprise; empty if none."},
			"num_users":     count("members"),
			"num_models":    count("models"),
			"num_datasets":  count("datasets"),
			"num_spaces":    count("Spaces"),
			"num_followers": count("followers"),
			"num_papers":    count("papers"),
		},
	}
}

func (d *organizationDataSource) Configure(_ context.Context, req datasource.ConfigureRequest, _ *datasource.ConfigureResponse) {
	if req.ProviderData != nil {
		d.c = req.ProviderData.(*hub.Client)
	}
}

func (d *organizationDataSource) Read(ctx context.Context, req datasource.ReadRequest, resp *datasource.ReadResponse) {
	var m organizationModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &m)...)
	if resp.Diagnostics.HasError() {
		return
	}
	o, err := d.c.GetOrganization(ctx, m.Name.ValueString())
	if err != nil {
		addHubError(&resp.Diagnostics, "Reading organization", err)
		return
	}
	m = organizationModel{
		Name: types.StringValue(o.Name), Fullname: types.StringValue(o.Fullname), Details: types.StringValue(o.Details),
		AvatarURL: types.StringValue(o.AvatarURL), Verified: types.BoolValue(o.Verified), Plan: types.StringValue(o.Plan),
		NumUsers: types.Int64Value(o.NumUsers), NumModels: types.Int64Value(o.NumModels),
		NumDatasets: types.Int64Value(o.NumDatasets), NumSpaces: types.Int64Value(o.NumSpaces),
		NumFollowers: types.Int64Value(o.NumFollowers), NumPapers: types.Int64Value(o.NumPapers),
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, m)...)
}
