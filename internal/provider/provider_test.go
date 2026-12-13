package provider

// End-to-end tests: the real terraform CLI drives this provider in-process
// (terraform-plugin-testing), and the provider talks to the hubtest fake.
// No request leaves the machine; the token is a dummy the fake expects.

import (
	"cmp"
	"fmt"
	"regexp"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/providerserver"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"

	"github.com/toushun/terraform-provider-huggingface/internal/hubtest"
)

var factories = map[string]func() (tfprotov6.ProviderServer, error){
	"huggingface": providerserver.NewProtocol6WithError(New("test")()),
}

func providerBlock(f *hubtest.Fake) string {
	return fmt.Sprintf("provider \"huggingface\" {\n  endpoint = %q\n  token = %q\n}\n", f.URL, f.Token)
}

type repoCfg struct {
	Type, Org, Name, Gated, SDK string
	Visibility                  string
	Discussions                 bool
	Protect                     *bool
}

func (c repoCfg) hcl(f *hubtest.Fake) string {
	typ := c.Type
	if typ == "" {
		typ = "dataset"
	}
	org := c.Org
	if org == "" {
		org = "example-org"
	}
	s := providerBlock(f) + fmt.Sprintf(`
resource "huggingface_repo" "r" {
  type                 = %q
  organization         = %q
  name                 = %q
  visibility           = %q
  gated                = %q
  discussions_disabled = %t
`, typ, org, c.Name, cmp.Or(c.Visibility, "public"), c.Gated, c.Discussions)
	if c.SDK != "" {
		s += fmt.Sprintf("  space_sdk = %q\n", c.SDK)
	}
	if c.Protect != nil {
		s += fmt.Sprintf("  deletion_protection = %t\n", *c.Protect)
	}
	return s + "}\n"
}

var off = func() *bool { b := false; return &b }()

func fakeHas(f *hubtest.Fake, key string, want hubtest.Repo) resource.TestCheckFunc {
	return func(*terraform.State) error {
		got, ok := f.Get(key)
		if !ok {
			return fmt.Errorf("%s missing from the fake hub", key)
		}
		// "" means public, as the Hub defaults it.
		got.Visibility, want.Visibility = cmp.Or(got.Visibility, "public"), cmp.Or(want.Visibility, "public")
		if got != want {
			return fmt.Errorf("%s: fake hub has %+v, want %+v", key, got, want)
		}
		return nil
	}
}

func fakeLacks(f *hubtest.Fake, key string) func(*terraform.State) error {
	return func(*terraform.State) error {
		if _, ok := f.Get(key); ok {
			return fmt.Errorf("%s still on the fake hub", key)
		}
		return nil
	}
}

func TestRepoLifecycle(t *testing.T) {
	f := hubtest.New()
	defer f.Close()
	key := "dataset/example-org/seeds"
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		CheckDestroy:             fakeLacks(f, key),
		Steps: []resource.TestStep{
			{
				Config: repoCfg{Name: "seeds", Visibility: "private", Gated: "manual", Discussions: true, Protect: off}.hcl(f),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("huggingface_repo.r", "id", key),
					resource.TestCheckResourceAttr("huggingface_repo.r", "gated", "manual"),
					fakeHas(f, key, hubtest.Repo{Visibility: "private", Gated: "manual", DiscussionsDisabled: true}),
				),
			},
			{
				Config: repoCfg{Name: "seeds", Visibility: "public", Gated: "off", Discussions: false, Protect: off}.hcl(f),
				Check:  fakeHas(f, key, hubtest.Repo{Visibility: "public", Gated: false, DiscussionsDisabled: false}),
			},
			{
				ResourceName:      "huggingface_repo.r",
				ImportState:       true,
				ImportStateId:     key,
				ImportStateVerify: true,
				// Not readable from the Hub / state-only.
				ImportStateVerifyIgnore: []string{"discussions_disabled", "deletion_protection"},
			},
		},
	})
}

func TestDriftIsCorrected(t *testing.T) {
	f := hubtest.New()
	defer f.Close()
	key := "model/example-org/m"
	cfg := repoCfg{Type: "model", Name: "m", Visibility: "private", Gated: "auto", Protect: off}.hcl(f)
	want := hubtest.Repo{Visibility: "private", Gated: "auto"}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		CheckDestroy:             fakeLacks(f, key),
		Steps: []resource.TestStep{
			{Config: cfg, Check: fakeHas(f, key, want)},
			{
				// Someone flips settings in the web UI.
				PreConfig: func() { f.Put(key, hubtest.Repo{Visibility: "public", Gated: false}) },
				Config:    cfg,
				Check:     fakeHas(f, key, want),
			},
			{
				// Someone deletes the repo in the web UI: Read drops it, apply recreates it.
				PreConfig: func() { f.Delete(key) },
				Config:    cfg,
				Check:     fakeHas(f, key, want),
			},
		},
	})
}

func TestDeletionProtection(t *testing.T) {
	f := hubtest.New()
	defer f.Close()
	key := "dataset/example-org/keep"
	protected := repoCfg{Name: "keep", Gated: "off"}.hcl(f) // deletion_protection defaults to true
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		CheckDestroy:             fakeLacks(f, key),
		Steps: []resource.TestStep{
			{Config: protected, Check: resource.TestCheckResourceAttr("huggingface_repo.r", "deletion_protection", "true")},
			{
				// A type change is a replacement, so it hits the guard too.
				Config:      repoCfg{Type: "model", Name: "keep", Gated: "off"}.hcl(f),
				ExpectError: regexp.MustCompile(`deletion_protection is on`),
			},
			{Config: protected, Destroy: true, ExpectError: regexp.MustCompile(`deletion_protection is on`)},
			{Config: protected, Check: fakeHas(f, key, hubtest.Repo{Gated: false})},
			// Lifting the guard is a state-only update; the final destroy then succeeds.
			{Config: repoCfg{Name: "keep", Gated: "off", Protect: off}.hcl(f)},
		},
	})
	if n := f.CallsTo("DELETE", "/api/repos/delete"); n != 1 {
		t.Fatalf("want exactly one delete call (the final destroy), got %d", n)
	}
}

func TestCreateConflictAndImport(t *testing.T) {
	f := hubtest.New()
	defer f.Close()
	key := "dataset/example-org/my-dataset"
	f.Put(key, hubtest.Repo{Gated: false, DiscussionsDisabled: false})
	cfg := repoCfg{Name: "my-dataset", Gated: "off", Discussions: true, Protect: off}.hcl(f)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{
			{Config: cfg, ExpectError: regexp.MustCompile(`terraform import <address> dataset/example-org/my-dataset`)},
			{
				Config: cfg, ResourceName: "huggingface_repo.r", ImportState: true, ImportStateId: key,
				ImportStatePersist: true,
				ImportStateCheck: func(s []*terraform.InstanceState) error {
					if a := s[0].Attributes; a["discussions_disabled"] != "" || a["deletion_protection"] != "true" || a["gated"] != "off" {
						return fmt.Errorf("imported attributes: %v", a)
					}
					return nil
				},
			},
			{
				// The first apply after import writes the unreadable setting.
				Config: cfg,
				Check:  fakeHas(f, key, hubtest.Repo{Gated: false, DiscussionsDisabled: true}),
			},
		},
	})
}

func TestSpace(t *testing.T) {
	f := hubtest.New()
	defer f.Close()
	key := "space/example-org/demo"
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		CheckDestroy:             fakeLacks(f, key),
		Steps: []resource.TestStep{
			{Config: repoCfg{Type: "space", Name: "demo", Gated: "off"}.hcl(f), ExpectError: regexp.MustCompile(`A space needs space_sdk`)},
			{Config: repoCfg{Type: "space", Name: "demo", Gated: "auto", SDK: "static"}.hcl(f), ExpectError: regexp.MustCompile(`Spaces cannot be gated`)},
			{Config: repoCfg{Name: "demo", Gated: "off", SDK: "static"}.hcl(f), ExpectError: regexp.MustCompile(`space_sdk only for spaces`)},
			{Config: repoCfg{Name: "demo", Gated: "off", Visibility: "protected"}.hcl(f), ExpectError: regexp.MustCompile(`Only Spaces can be 'protected'`)},
			{
				Config: repoCfg{Type: "space", Name: "demo", Gated: "off", SDK: "static", Discussions: true, Protect: off}.hcl(f),
				Check:  fakeHas(f, key, hubtest.Repo{Gated: false, DiscussionsDisabled: true, SDK: "static"}),
			},
			{
				// Spaces can be protected; the visibility expand reads it back.
				Config: repoCfg{Type: "space", Name: "demo", Gated: "off", SDK: "static", Visibility: "protected", Discussions: true, Protect: off}.hcl(f),
				Check:  fakeHas(f, key, hubtest.Repo{Visibility: "protected", Gated: false, DiscussionsDisabled: true, SDK: "static"}),
			},
			{ResourceName: "huggingface_repo.r", ImportState: true, ImportStateId: key, ImportStateVerify: true,
				ImportStateVerifyIgnore: []string{"discussions_disabled", "deletion_protection"}},
		},
	})
}

func TestBadImportID(t *testing.T) {
	f := hubtest.New()
	defer f.Close()
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{{
			Config:        repoCfg{Name: "x", Gated: "off"}.hcl(f),
			ResourceName:  "huggingface_repo.r",
			ImportState:   true,
			ImportStateId: "example-org/x",
			ExpectError:   regexp.MustCompile(`Want type/organization/name`),
		}},
	})
}

func TestWhoAmI(t *testing.T) {
	f := hubtest.New()
	defer f.Close()
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{{
			Config: providerBlock(f) + `data "huggingface_whoami" "me" {}`,
			Check: resource.ComposeAggregateTestCheckFunc(
				resource.TestCheckResourceAttr("data.huggingface_whoami.me", "name", "example-user"),
				resource.TestCheckResourceAttr("data.huggingface_whoami.me", "orgs.example-org", "admin"),
				resource.TestCheckResourceAttr("data.huggingface_whoami.me", "token_role", "fineGrained"),
			),
		}},
	})
}

func TestOrganization(t *testing.T) {
	f := hubtest.New()
	defer f.Close()
	f.Put("model/example-org/m", hubtest.Repo{})
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		// The good step last: the test's closing destroy runs its config.
		Steps: []resource.TestStep{{
			Config:      providerBlock(f) + `data "huggingface_organization" "org" { name = "-bad" }`,
			ExpectError: regexp.MustCompile(`Invalid namespace`),
		}, {
			Config:      providerBlock(f) + `data "huggingface_organization" "org" { name = "example-user" }`,
			ExpectError: regexp.MustCompile(`No organization is named "example-user"`),
		}, {
			Config: providerBlock(f) + `data "huggingface_organization" "org" { name = "example-org" }`,
			Check: resource.ComposeAggregateTestCheckFunc(
				resource.TestCheckResourceAttr("data.huggingface_organization.org", "fullname", "Example Org (example-org)"),
				resource.TestCheckResourceAttr("data.huggingface_organization.org", "num_models", "1"),
				resource.TestCheckResourceAttr("data.huggingface_organization.org", "verified", "false"),
				resource.TestCheckResourceAttr("data.huggingface_organization.org", "plan", "team"),
			),
		}},
	})
}

func TestBadToken(t *testing.T) {
	f := hubtest.New()
	defer f.Close()
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{{
			Config:      fmt.Sprintf("provider \"huggingface\" {\n  endpoint = %q\n  token = \"hf_wrong\"\n}\n", f.URL) + `data "huggingface_whoami" "me" {}`,
			ExpectError: regexp.MustCompile(`Invalid credentials in Authorization header`),
		}},
	})
}

// TestRefreshErrors: a Hub error while refreshing fails the plan with a
// diagnostic that says why, and never drops the repo from the state. Only
// RepoNotFound does that (TestDriftIsCorrected).
func TestRefreshErrors(t *testing.T) {
	f := hubtest.New()
	defer f.Close()
	key := "model/example-org/m"
	cfg := repoCfg{Type: "model", Name: "m", Gated: "off", Protect: off}.hcl(f)
	fault := func(x hubtest.Fault) func() {
		return func() {
			x.Method, x.PathPrefix = "GET", "/api/models/example-org/m"
			f.AddFault(x)
		}
	}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		CheckDestroy:             fakeLacks(f, key),
		Steps: []resource.TestStep{
			{Config: cfg},
			{
				PreConfig:   fault(hubtest.Fault{Status: 401, Error: "Invalid credentials in Authorization header"}),
				Config:      cfg,
				ExpectError: regexp.MustCompile(`Reading repo: token rejected`),
			},
			{
				PreConfig:   fault(hubtest.Fault{Status: 403, Code: "GatedRepo", Error: "you are not in the authorized list"}),
				Config:      cfg,
				ExpectError: regexp.MustCompile(`Reading repo: gated repository`),
			},
			{
				PreConfig:   fault(hubtest.Fault{Status: 403, Error: "Access to this resource is disabled."}),
				Config:      cfg,
				ExpectError: regexp.MustCompile(`Reading repo: repository disabled`),
			},
			{
				PreConfig:   fault(hubtest.Fault{Status: 403, Error: "no"}),
				Config:      cfg,
				ExpectError: regexp.MustCompile(`(?s)Reading repo: permission denied.*Request ID: Root=1-fake-`),
			},
			{
				// Still in state: this plan is empty, nothing was re-created.
				Config:   cfg,
				PlanOnly: true,
			},
		},
	})
	if n := f.CallsTo("POST", "/api/repos/create"); n != 1 {
		t.Fatalf("want one create, got %d", n)
	}
}

// TestNameValidation: validate_repo_id's rules fail the plan, before any
// request.
func TestNameValidation(t *testing.T) {
	f := hubtest.New()
	defer f.Close()
	withOrg := func(org, name string) string { return repoCfg{Org: org, Name: name, Gated: "off"}.hcl(f) }
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{
			{Config: withOrg("example-org", "foo--bar"), PlanOnly: true, ExpectError: regexp.MustCompile(`Cannot have -- or .. in repo_id: 'foo--bar'`)},
			{Config: withOrg("example-org", "foo.git"), PlanOnly: true, ExpectError: regexp.MustCompile(`Repo_id cannot end by '.git'`)},
			{Config: withOrg("example-org", "a/b"), PlanOnly: true, ExpectError: regexp.MustCompile(`A repo name cannot contain '/'`)},
			{Config: withOrg("example-org", "-x"), PlanOnly: true, ExpectError: regexp.MustCompile(`Invalid repo name`)},
			{Config: withOrg("-org", "x"), PlanOnly: true, ExpectError: regexp.MustCompile(`Invalid namespace`)},
			{
				Config: withOrg("example-org", "x"), ResourceName: "huggingface_repo.r", ImportState: true,
				ImportStateId: "dataset/example-org/x--y", ExpectError: regexp.MustCompile(`Cannot have -- or ..`),
			},
		},
	})
	if len(f.Calls) != 0 {
		t.Fatalf("requests were sent: %+v", f.Calls)
	}
}

// TestMove: a change of name or organization moves the repo in place
// (POST /api/repos/move), even under deletion_protection, which only
// guards against deletion.
func TestMove(t *testing.T) {
	f := hubtest.New()
	defer f.Close()
	f.Put("dataset/example-org/taken", hubtest.Repo{Gated: false})
	update := plancheck.ExpectResourceAction("huggingface_repo.r", plancheck.ResourceActionUpdate)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		CheckDestroy:             fakeLacks(f, "dataset/other-org/b"),
		Steps: []resource.TestStep{
			{Config: repoCfg{Name: "a", Gated: "off"}.hcl(f)},
			{
				// Rename and a settings change in one apply.
				Config:           repoCfg{Name: "b", Gated: "manual"}.hcl(f),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{update}},
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("huggingface_repo.r", "id", "dataset/example-org/b"),
					fakeHas(f, "dataset/example-org/b", hubtest.Repo{Gated: "manual"}),
					fakeLacks(f, "dataset/example-org/a"),
				),
			},
			{
				// Transfer to another organization.
				Config:           repoCfg{Org: "other-org", Name: "b", Gated: "manual"}.hcl(f),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{update}},
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("huggingface_repo.r", "id", "dataset/other-org/b"),
					fakeHas(f, "dataset/other-org/b", hubtest.Repo{Gated: "manual"}),
				),
			},
			{
				// Moved outside Terraform: the Hub redirects the old name, the
				// refresh follows it, and the apply moves the repo back.
				PreConfig:        func() { f.Move("dataset/other-org/b", "dataset/example-org/c") },
				Config:           repoCfg{Org: "other-org", Name: "b", Gated: "manual"}.hcl(f),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{update}},
				Check: resource.ComposeAggregateTestCheckFunc(
					fakeHas(f, "dataset/other-org/b", hubtest.Repo{Gated: "manual"}),
					fakeLacks(f, "dataset/example-org/c"),
				),
			},
			{
				Config:      repoCfg{Name: "taken", Gated: "manual"}.hcl(f),
				ExpectError: regexp.MustCompile(`Cannot move repo: the new name is taken`),
			},
			{
				Config:      repoCfg{Org: "someone-else", Name: "b", Gated: "manual"}.hcl(f),
				ExpectError: regexp.MustCompile(`(?s)Moving repo: permission denied.*renaming-or-transferring-a-repo`),
			},
			{
				// The failed moves left the state as it was: nothing to do.
				Config:   repoCfg{Org: "other-org", Name: "b", Gated: "manual"}.hcl(f),
				PlanOnly: true,
			},
			{Config: repoCfg{Org: "other-org", Name: "b", Gated: "manual", Protect: off}.hcl(f)},
		},
	})
	if n := f.CallsTo("POST", "/api/repos/create"); n != 1 {
		t.Fatalf("want one create, got %d", n)
	}
	if n := f.CallsTo("POST", "/api/repos/move"); n != 5 {
		t.Fatalf("want 5 move calls (3 good, 2 refused), got %d", n)
	}
}
