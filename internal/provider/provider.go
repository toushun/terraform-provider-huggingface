// Package provider is a minimal Terraform provider for Hugging Face Hub repos.
package provider

import (
	"context"
	"os"

	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/provider"
	"github.com/hashicorp/terraform-plugin-framework/provider/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/toushun/terraform-provider-huggingface/internal/hub"
)

const defaultEndpoint = "https://huggingface.co"

type hfProvider struct{ version string }

func New(version string) func() provider.Provider {
	return func() provider.Provider { return &hfProvider{version: version} }
}

type providerModel struct {
	Token    types.String `tfsdk:"token"`
	Endpoint types.String `tfsdk:"endpoint"`
}

func (p *hfProvider) Metadata(_ context.Context, _ provider.MetadataRequest, resp *provider.MetadataResponse) {
	resp.TypeName = "huggingface"
	resp.Version = p.version
}

func (p *hfProvider) Schema(_ context.Context, _ provider.SchemaRequest, resp *provider.SchemaResponse) {
	resp.Schema = schema.Schema{
		Description: "Manages Hugging Face Hub repositories (models, datasets and spaces): creation, " +
			"visibility, gating, discussions, renames and transfers, and deletion.",
		Attributes: map[string]schema.Attribute{
			"token": schema.StringAttribute{
				Optional: true, Sensitive: true,
				Description: "Hub access token. Falls back to the HF_TOKEN environment variable. It needs write " +
					"access to the namespaces whose repos it manages.",
			},
			"endpoint": schema.StringAttribute{
				Optional:    true,
				Description: "Hub base URL. Falls back to HF_ENDPOINT, then " + defaultEndpoint + ".",
			},
		},
	}
}

func (p *hfProvider) Configure(ctx context.Context, req provider.ConfigureRequest, resp *provider.ConfigureResponse) {
	var cfg providerModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &cfg)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if cfg.Token.IsUnknown() || cfg.Endpoint.IsUnknown() {
		// Values from not-yet-created resources; Terraform calls again at apply.
		return
	}
	token := cfg.Token.ValueString()
	if token == "" {
		token = os.Getenv("HF_TOKEN")
	}
	if token == "" {
		resp.Diagnostics.AddError("No Hugging Face token",
			"Set the provider's token argument or the HF_TOKEN environment variable.")
		return
	}
	endpoint := cfg.Endpoint.ValueString()
	if endpoint == "" {
		endpoint = os.Getenv("HF_ENDPOINT")
	}
	if endpoint == "" {
		endpoint = defaultEndpoint
	}
	c := hub.New(endpoint, token, "terraform-provider-huggingface/"+p.version)
	c.Warn = logWarning
	resp.ResourceData = c
	resp.DataSourceData = c
}

func (p *hfProvider) Resources(context.Context) []func() resource.Resource {
	return []func() resource.Resource{newRepoResource}
}

func (p *hfProvider) DataSources(context.Context) []func() datasource.DataSource {
	return []func() datasource.DataSource{newWhoAmIDataSource, newOrganizationDataSource}
}
