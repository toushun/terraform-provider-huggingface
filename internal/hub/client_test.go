package hub_test

import (
	"context"
	"errors"
	"net/http"
	"strings"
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
	if !errors.As(err, &e) || e.Status != 401 || e.ServerMessage != "Invalid credentials in Authorization header" {
		t.Fatalf("bad token: %v", err)
	}
	// A rejected token is never "not found", even on a repo path: a Read
	// that took it for one would drop every repo from the state.
	if _, err := bad.GetRepo(ctx, "dataset", "example-org", "nope"); hub.IsNotFound(err) || err == nil {
		t.Fatalf("bad token on a repo path: %v", err)
	}
	// The Hub answers anonymous reads of a missing repo with 401 "Invalid
	// username or password."; huggingface_hub reads that as RepoNotFound.
	anon, _ := client(f, "")
	if _, err := anon.GetRepo(ctx, "dataset", "example-org", "nope"); !hub.IsNotFound(err) {
		t.Fatalf("anonymous read of a missing repo: want RepoNotFound, got %v", err)
	}
	// ...but only on repo paths.
	if _, err := anon.WhoAmI(ctx); hub.IsNotFound(err) || err == nil {
		t.Fatalf("anonymous whoami: %v", err)
	}
	if err := anon.CreateRepo(ctx, hub.Repo{Type: "dataset", Org: "example-org", Name: "x"}); !errors.As(err, &e) || e.Status != 401 || hub.IsNotFound(err) {
		t.Fatalf("anon create: %v", err)
	}
	good, _ := client(f, f.Token)
	if err := good.CreateRepo(ctx, hub.Repo{Type: "dataset", Org: "someone-else", Name: "x"}); !hub.IsForbidden(err) ||
		!strings.Contains(err.Error(), "Make sure the token has the correct permissions") {
		t.Fatalf("foreign org create: %v", err)
	}
}

// TestErrors checks hf_raise_for_status's classification and _format's
// message assembly, one Hub answer at a time.
func TestErrors(t *testing.T) {
	for _, tc := range []struct {
		name  string
		fault hubtest.Fault
		kind  hub.Kind
		want  []string // substrings of Error()
		not   []string
	}{
		{
			name:  "RepoNotFound code",
			fault: hubtest.Fault{Status: 404, Code: "RepoNotFound", Error: "Repository not found"},
			kind:  hub.KindRepoNotFound,
			want:  []string{"HTTP 404 (RepoNotFound) (Request ID: Root=1-fake-1)", "Repository not found. Make sure the organization, name and type are correct."},
		},
		{
			name:  "404 without a code is not RepoNotFound",
			fault: hubtest.Fault{Status: 404, Error: "Sorry, we can't find the page you are looking for."},
			kind:  hub.KindOther,
			want:  []string{"HTTP 404", "Sorry, we can't find the page you are looking for."},
		},
		{
			name:  "GatedRepo",
			fault: hubtest.Fault{Status: 403, Code: "GatedRepo", Error: "Access to model example-org/m is restricted and you are not in the authorized list."},
			kind:  hub.KindGatedRepo,
			want:  []string{"Cannot access gated repo", "you are not in the authorized list"},
		},
		{
			name:  "disabled",
			fault: hubtest.Fault{Status: 403, Error: "Access to this resource is disabled."},
			kind:  hub.KindDisabledRepo,
			want:  []string{"Cannot access repository: Access to this resource is disabled."},
		},
		{
			name:  "403",
			fault: hubtest.Fault{Status: 403, Error: "You don't have the rights"},
			kind:  hub.KindForbidden,
			want:  []string{"Forbidden. Make sure the token has the correct permissions.", "You don't have the rights"},
		},
		{
			name:  "400",
			fault: hubtest.Fault{Status: 400, Error: "Invalid option at expand[]"},
			kind:  hub.KindBadRequest,
			want:  []string{"Bad request:", "Invalid option at expand[]"},
		},
		{
			name: "429 with RateLimit headers",
			fault: hubtest.Fault{Status: 429, Error: "rate limited", Header: map[string]string{
				"RateLimit": `"api";r=0;t=42`, "RateLimit-Policy": `"fixed window";"api";q=500;w=300`}},
			kind: hub.KindRateLimited,
			want: []string{`you have reached your "api" rate limit.`, "Retry after 42 seconds (0/500 requests remaining in current 300s window)."},
		},
		{
			name:  "429 without exhausted RateLimit",
			fault: hubtest.Fault{Status: 429, Error: "slow down"},
			kind:  hub.KindRateLimited,
			want:  []string{"Too Many Requests.", "slow down"},
			not:   []string{"rate limit."},
		},
		{
			name: "list of errors, header first, de-duplicated",
			fault: hubtest.Fault{Status: 422, Error: "first", Body: `{"error":["first","second"," second "]}`,
				Header: map[string]string{"Content-Type": "application/json"}},
			want: []string{"first\nsecond"},
			not:  []string{"second\nsecond"},
		},
		{
			name:  "OAuth-style error",
			fault: hubtest.Fault{Status: 422, Body: `{"error":"invalid_grant","error_description":"expired"}`},
			want:  []string{"invalid_grant: expired"},
		},
		{
			name:  "errors[].message",
			fault: hubtest.Fault{Status: 422, Body: `{"errors":[{"message":"a"},{"message":"b"}]}`},
			want:  []string{"a\nb"},
		},
		{
			name:  "plain-text body",
			fault: hubtest.Fault{Status: 500, Body: "upstream exploded", Header: map[string]string{"Content-Type": "text/plain"}},
			want:  []string{"upstream exploded"},
		},
		{
			name:  "HTML body is dropped",
			fault: hubtest.Fault{Status: 500, Body: "<html>oops</html>", Header: map[string]string{"Content-Type": "text/html"}},
			not:   []string{"oops"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := hubtest.New()
			defer f.Close()
			c, _ := client(f, f.Token)
			c.Retries = 0
			tc.fault.Method, tc.fault.PathPrefix = "GET", "/api/models/"
			f.AddFault(tc.fault)
			_, err := c.GetRepo(context.Background(), "model", "example-org", "m")
			var e *hub.APIError
			if !errors.As(err, &e) {
				t.Fatalf("want *hub.APIError, got %T %v", err, err)
			}
			if e.Kind != tc.kind {
				t.Errorf("kind %v, want %v", e.Kind, tc.kind)
			}
			msg := err.Error()
			for _, w := range tc.want {
				if !strings.Contains(msg, w) {
					t.Errorf("error lacks %q:\n%s", w, err)
				}
			}
			for _, w := range tc.not {
				if strings.Contains(msg, w) {
					t.Errorf("error has %q:\n%s", w, err)
				}
			}
			if !strings.HasPrefix(msg, "GET "+f.URL+"/api/models/example-org/m?expand") {
				t.Errorf("error does not start with the request: %s", msg)
			}
		})
	}
}

func TestConflicts(t *testing.T) {
	f := hubtest.New()
	defer f.Close()
	c, _ := client(f, f.Token)
	c.Retries = 0
	ctx := context.Background()
	f.AddFault(hubtest.Fault{Method: "POST", PathPrefix: "/api/repos/create", Status: 409,
		Error: "Cannot create repo: another conflicting operation is in progress"})
	if err := c.CreateRepo(ctx, hub.Repo{Type: "model", Org: "example-org", Name: "m"}); err == nil || hub.IsConflict(err) {
		t.Fatalf("the create race is not a name clash: %v", err)
	}
	if err := c.CreateRepo(ctx, hub.Repo{Type: "model", Org: "example-org", Name: "m"}); err != nil {
		t.Fatal(err)
	}
	if err := c.CreateRepo(ctx, hub.Repo{Type: "model", Org: "example-org", Name: "m"}); !hub.IsConflict(err) {
		t.Fatalf("want a name clash, got %v", err)
	}
}

func TestWarnings(t *testing.T) {
	f := hubtest.New()
	defer f.Close()
	c, _ := client(f, f.Token)
	var got []string
	c.Warn = func(_ context.Context, msg string) { got = append(got, msg) }
	f.WarnHeaders = []string{"deprecation; this endpoint is old", "deprecation; said twice", "; no topic", "empty;"}
	c.WhoAmI(context.Background())
	c.WhoAmI(context.Background())
	if want := []string{"this endpoint is old", "no topic"}; strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("warnings %q, want %q", got, want)
	}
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
	if !errors.As(err, &e) || e.Status != http.StatusTooManyRequests {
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
