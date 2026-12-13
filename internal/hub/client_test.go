package hub_test

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/toushun/terraform-provider-huggingface/internal/hub"
	"github.com/toushun/terraform-provider-huggingface/internal/hubtest"
)

func client(f *hubtest.Fake, token string) (*hub.Client, *[]time.Duration) {
	c := hub.New(f.URL, token, "test")
	var slept []time.Duration
	c.Sleep = func(_ context.Context, d time.Duration) error { slept = append(slept, d); return nil }
	return c, &slept
}

func ptr[T any](v T) *T { return &v }

func TestRepoLifecycle(t *testing.T) {
	f := hubtest.New()
	defer f.Close()
	c, _ := client(f, f.Token)
	ctx := context.Background()

	if err := c.CreateRepo(ctx, hub.Repo{Type: "dataset", Org: "example-org", Name: "seeds", Private: true}); err != nil {
		t.Fatal(err)
	}
	if err := c.CreateRepo(ctx, hub.Repo{Type: "dataset", Org: "example-org", Name: "seeds"}); !hub.IsConflict(err) {
		t.Fatalf("second create: want 409, got %v", err)
	}
	r, err := c.GetRepo(ctx, "dataset", "example-org", "seeds")
	if err != nil {
		t.Fatal(err)
	}
	if want := (hub.Repo{Type: "dataset", Org: "example-org", Name: "seeds", Private: true, Gated: "off"}); r != want {
		t.Fatalf("got %+v want %+v", r, want)
	}
	if err := c.UpdateSettings(ctx, "dataset", "example-org", "seeds",
		hub.Settings{Private: ptr(false), Gated: ptr("manual"), DiscussionsDisabled: ptr(true)}); err != nil {
		t.Fatal(err)
	}
	got, _ := f.Get("dataset/example-org/seeds")
	if got.Private || got.Gated != "manual" || !got.DiscussionsDisabled {
		t.Fatalf("fake state after update: %+v", got)
	}
	r, _ = c.GetRepo(ctx, "dataset", "example-org", "seeds")
	if r.Gated != "manual" || r.Private {
		t.Fatalf("read after update: %+v", r)
	}
	if err := c.UpdateSettings(ctx, "dataset", "example-org", "seeds", hub.Settings{Gated: ptr("off")}); err != nil {
		t.Fatal(err)
	}
	if got, _ := f.Get("dataset/example-org/seeds"); got.Gated != false {
		t.Fatalf("gated off must be sent as JSON false, fake has %#v", got.Gated)
	}
	if err := c.DeleteRepo(ctx, "dataset", "example-org", "seeds"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.GetRepo(ctx, "dataset", "example-org", "seeds"); !hub.IsNotFound(err) {
		t.Fatalf("get after delete: want 404, got %v", err)
	}
	if err := c.DeleteRepo(ctx, "dataset", "example-org", "seeds"); !hub.IsNotFound(err) {
		t.Fatalf("second delete: want 404, got %v", err)
	}
}

func TestRequestShapes(t *testing.T) {
	f := hubtest.New()
	defer f.Close()
	c, _ := client(f, f.Token)
	ctx := context.Background()
	if err := c.CreateRepo(ctx, hub.Repo{Type: "space", Org: "example-org", Name: "demo", SpaceSDK: "static"}); err != nil {
		t.Fatal(err)
	}
	c.UpdateSettings(ctx, "space", "example-org", "demo", hub.Settings{DiscussionsDisabled: ptr(true)})
	c.GetRepo(ctx, "space", "example-org", "demo")
	c.DeleteRepo(ctx, "space", "example-org", "demo")
	want := []hubtest.Call{
		{Method: "POST", Path: "/api/repos/create", Body: map[string]any{"name": "demo", "organization": "example-org", "type": "space", "visibility": "public", "sdk": "static"}},
		{Method: "PUT", Path: "/api/spaces/example-org/demo/settings", Body: map[string]any{"discussionsDisabled": true}},
		{Method: "GET", Path: "/api/spaces/example-org/demo"},
		{Method: "DELETE", Path: "/api/repos/delete", Body: map[string]any{"name": "demo", "organization": "example-org", "type": "space"}},
	}
	if len(f.Calls) != len(want) {
		t.Fatalf("calls: %+v", f.Calls)
	}
	for i := range want {
		g, w := f.Calls[i], want[i]
		if g.Method != w.Method || g.Path != w.Path || len(g.Body) != len(w.Body) {
			t.Fatalf("call %d: got %+v want %+v", i, g, w)
		}
		for k, v := range w.Body {
			if g.Body[k] != v {
				t.Fatalf("call %d body %s: got %v want %v", i, k, g.Body[k], v)
			}
		}
	}
}

func TestEmptyUpdateSendsNothing(t *testing.T) {
	f := hubtest.New()
	defer f.Close()
	c, _ := client(f, f.Token)
	if err := c.UpdateSettings(context.Background(), "dataset", "example-org", "x", hub.Settings{}); err != nil {
		t.Fatal(err)
	}
	if len(f.Calls) != 0 {
		t.Fatalf("calls: %+v", f.Calls)
	}
}

func TestAuthErrors(t *testing.T) {
	f := hubtest.New()
	defer f.Close()
	ctx := context.Background()
	bad, _ := client(f, "hf_wrong")
	_, err := bad.WhoAmI(ctx)
	var e *hub.APIError
	if !asAPI(err, &e) || e.Status != 401 || e.Message != "Invalid credentials in Authorization header" {
		t.Fatalf("bad token: %v", err)
	}
	anon, _ := client(f, "")
	if _, err := anon.GetRepo(ctx, "dataset", "example-org", "nope"); hub.IsNotFound(err) {
		t.Fatalf("anonymous read of a missing repo is 401 on the Hub, not 404: %v", err)
	}
	if err := anon.CreateRepo(ctx, hub.Repo{Type: "dataset", Org: "example-org", Name: "x"}); !asAPI(err, &e) || e.Status != 401 {
		t.Fatalf("anon create: %v", err)
	}
	good, _ := client(f, f.Token)
	if err := good.CreateRepo(ctx, hub.Repo{Type: "dataset", Org: "someone-else", Name: "x"}); !asAPI(err, &e) || e.Status != 403 {
		t.Fatalf("foreign org create: %v", err)
	}
}

func asAPI(err error, e **hub.APIError) bool {
	x, ok := err.(*hub.APIError)
	*e = x
	return ok
}

func TestWhoAmI(t *testing.T) {
	f := hubtest.New()
	defer f.Close()
	c, _ := client(f, f.Token)
	w, err := c.WhoAmI(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if w.Name != "example-user" || w.Type != "user" || w.TokenRole != "fineGrained" || w.TokenName != "terraform" ||
		len(w.Orgs) != 1 || w.Orgs[0] != (hub.Org{Name: "example-org", RoleInOrg: "admin"}) {
		t.Fatalf("%+v", w)
	}
}

func TestRetries(t *testing.T) {
	f := hubtest.New()
	defer f.Close()
	c, slept := client(f, f.Token)
	ctx := context.Background()

	// 429 with RateLimit r=0: wait t+1 seconds, then succeed.
	f.AddFault(hubtest.Fault{Method: "GET", PathPrefix: "/api/whoami-v2", Status: 429, Error: "rate limited",
		Header: map[string]string{"RateLimit": `"api";r=0;t=42`}})
	if _, err := c.WhoAmI(ctx); err != nil {
		t.Fatal(err)
	}
	if len(*slept) != 1 || (*slept)[0] != 43*time.Second {
		t.Fatalf("slept %v", *slept)
	}

	// The create-repo race that huggingface_hub also retries.
	*slept = nil
	f.AddFault(hubtest.Fault{Method: "POST", PathPrefix: "/api/repos/create", Status: 409,
		Error: "Cannot create repo: another conflicting operation is in progress"})
	if err := c.CreateRepo(ctx, hub.Repo{Type: "model", Org: "example-org", Name: "m"}); err != nil {
		t.Fatal(err)
	}
	if len(*slept) != 1 || f.CallsTo("POST", "/api/repos/create") != 2 {
		t.Fatalf("slept %v, calls %d", *slept, f.CallsTo("POST", "/api/repos/create"))
	}

	// 503 on POST create is not retried (the create may have happened).
	f.AddFault(hubtest.Fault{Method: "POST", PathPrefix: "/api/repos/create", Status: 503, Error: "unavailable"})
	if err := c.CreateRepo(ctx, hub.Repo{Type: "model", Org: "example-org", Name: "m2"}); err == nil {
		t.Fatal("503 on create must fail")
	}
	// ...but 503 on an idempotent PUT is.
	f.AddFault(hubtest.Fault{Method: "PUT", PathPrefix: "/api/models/example-org/m/settings", Status: 503, Error: "unavailable"})
	if err := c.UpdateSettings(ctx, "model", "example-org", "m", hub.Settings{Private: ptr(true)}); err != nil {
		t.Fatal(err)
	}

	// Retries are bounded.
	c.Retries = 2
	for i := 0; i < 3; i++ {
		f.AddFault(hubtest.Fault{Method: "GET", PathPrefix: "/api/whoami-v2", Status: 429, Error: "rate limited",
			Header: map[string]string{"Retry-After": "7"}})
	}
	_, err := c.WhoAmI(ctx)
	var e *hub.APIError
	if !asAPI(err, &e) || e.Status != http.StatusTooManyRequests {
		t.Fatalf("want 429 after exhausting retries, got %v", err)
	}
}

func TestBadInput(t *testing.T) {
	c := hub.New("http://127.0.0.1:1", "x", "test")
	ctx := context.Background()
	if err := c.CreateRepo(ctx, hub.Repo{Type: "bucket", Org: "o", Name: "n"}); err == nil {
		t.Fatal("bad type accepted")
	}
	if err := c.UpdateSettings(ctx, "dataset", "o", "n", hub.Settings{Gated: ptr("maybe")}); err == nil {
		t.Fatal("bad gated accepted")
	}
}
