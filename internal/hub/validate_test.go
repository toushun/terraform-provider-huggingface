package hub_test

import (
	"context"
	"strings"
	"testing"

	"github.com/toushun/terraform-provider-huggingface/internal/hub"
	"github.com/toushun/terraform-provider-huggingface/internal/hubtest"
)

// The examples are validate_repo_id's own docstring and tests, plus edges.
func TestValidateRepoID(t *testing.T) {
	long := strings.Repeat("a", 96)
	for _, id := range []string{"foo", "foo/bar", "123", "Foo-BAR_foo.bar123", "_foo", "foo_", "a",
		long, long + "/" + long, "a.b-c_d/e.f-g_h", "foo.gitx"} {
		if err := hub.ValidateRepoID(id); err != nil {
			t.Errorf("%q: %v", id, err)
		}
	}
	for id, want := range map[string]string{
		"datasets/foo/bar": "must be in the form 'repo_name' or 'namespace/repo_name'",
		".repo_id":         "cannot start or end with '-' or '.'",
		"repo_id.":         "cannot start or end with '-' or '.'",
		"-foo":             "cannot start or end with '-' or '.'",
		"foo-":             "cannot start or end with '-' or '.'",
		"foo-/bar":         "cannot start or end with '-' or '.'",
		"foo/.bar":         "cannot start or end with '-' or '.'",
		"café":             "alphanumeric chars",
		"文件夹":              "alphanumeric chars",
		"foo bar":          "alphanumeric chars",
		"":                 "alphanumeric chars",
		"foo/":             "alphanumeric chars",
		"/foo":             "alphanumeric chars",
		long + "a":         "maximum length is 96",
		"foo--bar":         "Cannot have -- or ..",
		"other..repo..id":  "Cannot have -- or ..",
		"foo.git":          "cannot end by '.git'",
		"org/foo.git":      "cannot end by '.git'",
	} {
		err := hub.ValidateRepoID(id)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: got %v, want %q", id, err, want)
		}
	}
	if err := hub.ValidateName("org/name"); err == nil {
		t.Error("a name with '/' was accepted")
	}
	if err := hub.ValidateNamespace("org.git"); err != nil {
		t.Errorf("'.git' is only forbidden at the end of the whole id: %v", err)
	}
	for _, ns := range []string{"-org", "org.", "o--rg", "a/b", ""} {
		if err := hub.ValidateNamespace(ns); err == nil {
			t.Errorf("namespace %q accepted", ns)
		}
	}
}

// A name that would change the URL path never reaches the Hub.
func TestClientRejectsBadIDs(t *testing.T) {
	f := hubtest.New()
	defer f.Close()
	c, _ := client(f, f.Token)
	ctx := context.Background()
	if _, err := c.GetRepo(ctx, "model", "example-org", "../../whoami-v2"); err == nil {
		t.Error("GetRepo accepted a path")
	}
	if err := c.DeleteRepo(ctx, "model", "example-org/x", "y"); err == nil {
		t.Error("DeleteRepo accepted a namespace with '/'")
	}
	if err := c.UpdateSettings(ctx, "model", "example-org", "x--y", hub.Settings{Visibility: ptr("private")}); err == nil {
		t.Error("UpdateSettings accepted '--'")
	}
	if err := c.CreateRepo(ctx, hub.Repo{Type: "model", Org: "-x", Name: "y", Visibility: "public"}); err == nil {
		t.Error("CreateRepo accepted a bad namespace")
	}
	if len(f.Calls) != 0 {
		t.Fatalf("requests were sent: %+v", f.Calls)
	}
}
