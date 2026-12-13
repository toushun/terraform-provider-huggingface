package provider

import (
	"context"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/datasource/schema"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/toushun/terraform-provider-huggingface/internal/hub"
)

type whoAmIDataSource struct{ c *hub.Client }

func newWhoAmIDataSource() datasource.DataSource { return &whoAmIDataSource{} }

type whoAmIModel struct {
	Name      types.String `tfsdk:"name"`
	Fullname  types.String `tfsdk:"fullname"`
	Type      types.String `tfsdk:"type"`
	Orgs      types.Map    `tfsdk:"orgs"`
	TokenName types.String `tfsdk:"token_name"`
	TokenRole types.String `tfsdk:"token_role"`
}

func (d *whoAmIDataSource) Metadata(_ context.Context, req datasource.MetadataRequest, resp *datasource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_whoami"
}

func (d *whoAmIDataSource) Schema(_ context.Context, _ datasource.SchemaRequest, resp *datasource.SchemaResponse) {
	resp.Schema = schema.Schema{
		Description: "The identity behind the provider's token (GET /api/whoami-v2; heavily rate-limited by the Hub).",
		Attributes: map[string]schema.Attribute{
			"name":       schema.StringAttribute{Computed: true},
			"fullname":   schema.StringAttribute{Computed: true},
			"type":       schema.StringAttribute{Computed: true},
			"orgs":       schema.MapAttribute{Computed: true, ElementType: types.StringType, Description: "organization name -> role in it"},
			"token_name": schema.StringAttribute{Computed: true},
			"token_role": schema.StringAttribute{Computed: true, Description: "read, write or fineGrained"},
		},
	}
}

func (d *whoAmIDataSource) Configure(_ context.Context, req datasource.ConfigureRequest, _ *datasource.ConfigureResponse) {
	if req.ProviderData != nil {
		d.c = req.ProviderData.(*hub.Client)
	}
}

func (d *whoAmIDataSource) Read(ctx context.Context, _ datasource.ReadRequest, resp *datasource.ReadResponse) {
	w, err := d.c.WhoAmI(ctx)
	if err != nil {
		resp.Diagnostics.AddError("whoami failed", err.Error())
		return
	}
	orgs := map[string]attr.Value{}
	for _, o := range w.Orgs {
		orgs[o.Name] = types.StringValue(o.RoleInOrg)
	}
	m := whoAmIModel{
		Name: types.StringValue(w.Name), Fullname: types.StringValue(w.Fullname), Type: types.StringValue(w.Type),
		Orgs:      types.MapValueMust(types.StringType, orgs),
		TokenName: types.StringValue(w.TokenName), TokenRole: types.StringValue(w.TokenRole),
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, m)...)
}
