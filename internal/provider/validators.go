package provider

import (
	"context"

	"github.com/hashicorp/terraform-plugin-framework/schema/validator"

	"github.com/toushun/terraform-provider-huggingface/internal/hub"
)

// hubIDValidator runs one of hub's validate_repo_id ports at plan time.
type hubIDValidator struct {
	what, summary string
	check         func(string) error
}

var (
	validName      = hubIDValidator{"a Hub repo name", "Invalid repo name", hub.ValidateName}
	validNamespace = hubIDValidator{"a Hub namespace", "Invalid namespace", hub.ValidateNamespace}
)

func (v hubIDValidator) Description(context.Context) string {
	return "must be " + v.what + ": 1-96 ASCII letters, digits, '-', '_' or '.'; not starting or ending with '-' or '.'; no '--' or '..'"
}

func (v hubIDValidator) MarkdownDescription(ctx context.Context) string { return v.Description(ctx) }

func (v hubIDValidator) ValidateString(_ context.Context, req validator.StringRequest, resp *validator.StringResponse) {
	if req.ConfigValue.IsNull() || req.ConfigValue.IsUnknown() {
		return
	}
	if err := v.check(req.ConfigValue.ValueString()); err != nil {
		resp.Diagnostics.AddAttributeError(req.Path, v.summary, err.Error())
	}
}
