package provider

import (
	"context"
	"errors"
	"net/http"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-log/tflog"

	"github.com/toushun/terraform-provider-huggingface/internal/hub"
)

// addHubError reports a failed Hub call. The summary says what failed and,
// for the cases huggingface_hub tells apart, why; the detail is the whole
// error: request, status, X-Error-Code, request ID and the Hub's messages.
func addHubError(diags *diag.Diagnostics, action string, err error) {
	summary := action + " failed"
	var e *hub.APIError
	if errors.As(err, &e) {
		switch {
		case e.Kind == hub.KindRepoNotFound:
			summary = action + ": repository not found"
		case e.Kind == hub.KindGatedRepo:
			summary = action + ": gated repository"
		case e.Kind == hub.KindDisabledRepo:
			summary = action + ": repository disabled"
		case e.Kind == hub.KindForbidden:
			summary = action + ": permission denied"
		case e.Kind == hub.KindRateLimited:
			summary = action + ": rate limited by the Hub"
		case e.Kind == hub.KindBadRequest:
			summary = action + ": rejected by the Hub"
		case e.Status == http.StatusUnauthorized:
			summary = action + ": token rejected"
		}
	}
	diags.AddError(summary, err.Error())
}

// logWarning passes the Hub's X-HF-Warning messages to Terraform's log.
func logWarning(ctx context.Context, msg string) {
	tflog.Warn(ctx, "Hugging Face Hub: "+msg)
}
