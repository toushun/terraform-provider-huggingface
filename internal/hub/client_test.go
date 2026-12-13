package hub_test

import (
	"context"
	"errors"
	"fmt"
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

	if err := c.CreateRepo(ctx, hub.Repo{Type: "dataset", Org: "example-org", Name: "seeds", Visibility: "private"}); err != nil {
		t.Fatal(err)
	}
	if err := c.CreateRepo(ctx, hub.Repo{Type: "dataset", Org: "example-org", Name: "seeds", Visibility: "public"}); !hub.IsConflict(err) {
		t.Fatalf("second create: want 409, got %v", err)
	}
	r, err := c.GetRepo(ctx, "dataset", "example-org", "seeds")
	if err != nil {
		t.Fatal(err)
	}
	if want := (hub.Repo{Type: "dataset", Org: "example-org", Name: "seeds", Visibility: "private", Gated: "off"}); r != want {
		t.Fatalf("got %+v want %+v", r, want)
	}
	if err := c.UpdateSettings(ctx, "dataset", "example-org", "seeds",
		hub.Settings{Visibility: ptr("public"), Gated: ptr("manual"), DiscussionsDisabled: ptr(true)}); err != nil {
		t.Fatal(err)
	}
	got, _ := f.Get("dataset/example-org/seeds")
	if got.Visibility != "public" || got.Gated != "manual" || !got.DiscussionsDisabled {
		t.Fatalf("fake state after update: %+v", got)
	}
	r, _ = c.GetRepo(ctx, "dataset", "example-org", "seeds")
	if r.Gated != "manual" || r.Visibility != "public" {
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
	if err := c.CreateRepo(ctx, hub.Repo{Type: "space", Org: "example-org", Name: "demo", SpaceSDK: "static", Visibility: "public"}); err != nil {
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
	if err := anon.CreateRepo(ctx, hub.Repo{Type: "dataset", Org: "example-org", Name: "x", Visibility: "public"}); !errors.As(err, &e) || e.Status != 401 || hub.IsNotFound(err) {
		t.Fatalf("anon create: %v", err)
	}
	good, _ := client(f, f.Token)
	if err := good.CreateRepo(ctx, hub.Repo{Type: "dataset", Org: "someone-else", Name: "x", Visibility: "public"}); !hub.IsForbidden(err) ||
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
	if err := c.CreateRepo(ctx, hub.Repo{Type: "model", Org: "example-org", Name: "m", Visibility: "public"}); err == nil || hub.IsConflict(err) {
		t.Fatalf("the create race is not a name clash: %v", err)
	}
	if err := c.CreateRepo(ctx, hub.Repo{Type: "model", Org: "example-org", Name: "m", Visibility: "public"}); err != nil {
		t.Fatal(err)
	}
	if err := c.CreateRepo(ctx, hub.Repo{Type: "model", Org: "example-org", Name: "m", Visibility: "public"}); !hub.IsConflict(err) {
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
		len(w.Orgs) != 2 || w.Orgs[0] != (hub.Org{Name: "example-org", RoleInOrg: "admin"}) {
		t.Fatalf("%+v", w)
	}
}

// TestRetries follows http_backoff: which answers are re-sent, how often,
// and how long each wait is.
func TestRetries(t *testing.T) {
	sec := func(n ...int) []time.Duration {
		var d []time.Duration
		for _, x := range n {
			d = append(d, time.Duration(x)*time.Second)
		}
		return d
	}
	model := hub.Repo{Type: "model", Org: "example-org", Name: "m", Visibility: "public"}
	get := func(c *hub.Client) error {
		_, err := c.GetRepo(context.Background(), "model", "example-org", "m")
		return err
	}
	put := func(c *hub.Client) error {
		return c.UpdateSettings(context.Background(), "model", "example-org", "m", hub.Settings{Visibility: ptr("private")})
	}
	del := func(c *hub.Client) error { return c.DeleteRepo(context.Background(), "model", "example-org", "m") }
	create := func(c *hub.Client) error {
		c.DeleteRepo(context.Background(), "model", "example-org", "m")
		return c.CreateRepo(context.Background(), model)
	}
	for _, tc := range []struct {
		name   string
		faults []hubtest.Fault // Method and PathPrefix default to the call's
		call   func(*hub.Client) error
		method string
		fail   int             // status the call must end with; 0 for success
		slept  []time.Duration // every wait, in order
	}{
		{
			name: "429 with RateLimit r=0 waits t+1",
			faults: []hubtest.Fault{{Status: 429, Header: map[string]string{
				"RateLimit": `"api";r=0;t=42`, "RateLimit-Policy": `"fixed window";"api";q=500;w=300`}}},
			call: get, method: "GET", slept: sec(43),
		},
		{
			name:   "429 with Retry-After waits it+1",
			faults: []hubtest.Fault{{Status: 429, Header: map[string]string{"Retry-After": "7"}}},
			call:   get, method: "GET", slept: sec(8),
		},
		{
			name: "429 with RateLimit r>0 is not a rate-limit wait",
			faults: []hubtest.Fault{{Status: 429, Header: map[string]string{
				"RateLimit": `"api";r=3;t=42`}}},
			call: get, method: "GET", slept: sec(1),
		},
		{
			name:   "Hub waits are capped",
			faults: []hubtest.Fault{{Status: 429, Header: map[string]string{"RateLimit": `"api";r=0;t=100000`}}},
			call:   get, method: "GET", slept: sec(301),
		},
		{
			name:   "503 with Retry-After",
			faults: []hubtest.Fault{{Status: 503, Header: map[string]string{"Retry-After": "3"}}},
			call:   get, method: "GET", slept: sec(4),
		},
		{
			name:   "an HTTP-date Retry-After is ignored",
			faults: []hubtest.Fault{{Status: 503, Header: map[string]string{"Retry-After": "Wed, 21 Oct 2015 07:28:00 GMT"}}},
			call:   get, method: "GET", slept: sec(1),
		},
		{
			name:   "exponential backoff 1, 2, 4, 8, 8",
			faults: []hubtest.Fault{{Status: 500}, {Status: 502}, {Status: 503}, {Status: 504}, {Status: 408}},
			call:   get, method: "GET", slept: sec(1, 2, 4, 8, 8),
		},
		{
			name:   "at most five retries",
			faults: []hubtest.Fault{{Status: 500}, {Status: 500}, {Status: 500}, {Status: 500}, {Status: 500}, {Status: 500}},
			call:   get, method: "GET", fail: 500, slept: sec(1, 2, 4, 8, 8),
		},
		{
			name:   "PUT is retried",
			faults: []hubtest.Fault{{Status: 408}, {Status: 503}},
			call:   put, method: "PUT", slept: sec(1, 2),
		},
		{
			name:   "DELETE is retried",
			faults: []hubtest.Fault{{Status: 504}},
			call:   del, method: "DELETE", slept: sec(1),
		},
		{
			name:   "4xx is not retried",
			faults: []hubtest.Fault{{Status: 400}},
			call:   get, method: "GET", fail: 400,
		},
		{
			name:   "a dropped connection is retried on GET",
			faults: []hubtest.Fault{{Drop: true}, {Drop: true}},
			call:   get, method: "GET", slept: sec(1, 2),
		},
		{
			name:   "the create race is retried",
			faults: []hubtest.Fault{{Status: 409, Error: "Cannot create repo: another conflicting operation is in progress"}},
			call:   create, method: "POST", slept: sec(1),
		},
		{
			name:   "429 on create is retried",
			faults: []hubtest.Fault{{Status: 429, Header: map[string]string{"Retry-After": "2"}}},
			call:   create, method: "POST", slept: sec(3),
		},
		{
			name:   "5xx on create is not retried",
			faults: []hubtest.Fault{{Status: 503}},
			call:   create, method: "POST", fail: 503,
		},
		{
			name:   "a dropped connection on create is not retried",
			faults: []hubtest.Fault{{Drop: true}},
			call:   create, method: "POST", fail: -1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := hubtest.New()
			defer f.Close()
			f.Put("model/example-org/m", hubtest.Repo{Gated: false})
			c, slept := client(f, f.Token)
			var warned []string
			c.Warn = func(_ context.Context, msg string) { warned = append(warned, msg) }
			for _, x := range tc.faults {
				x.Method = tc.method
				if x.PathPrefix == "" {
					x.PathPrefix = "/api/"
				}
				f.AddFault(x)
			}
			err := tc.call(c)
			var e *hub.APIError
			switch {
			case tc.fail == 0 && err != nil:
				t.Fatalf("want success, got %v", err)
			case tc.fail > 0 && (!errors.As(err, &e) || e.Status != tc.fail):
				t.Fatalf("want HTTP %d, got %v", tc.fail, err)
			case tc.fail < 0 && (err == nil || errors.As(err, &e)):
				t.Fatalf("want a transport error, got %v", err)
			}
			if fmt.Sprint(*slept) != fmt.Sprint(tc.slept) {
				t.Fatalf("slept %v, want %v", *slept, tc.slept)
			}
			if len(warned) != len(tc.slept) {
				t.Fatalf("retry warnings %q", warned)
			}
			for i, w := range warned {
				if want := fmt.Sprintf("[retry %d/5]", i+1); !strings.Contains(w, want) {
					t.Fatalf("retry warning %q lacks %q", w, want)
				}
			}
		})
	}
}

func TestRetryStopsWithContext(t *testing.T) {
	f := hubtest.New()
	defer f.Close()
	c := hub.New(f.URL, f.Token, "test")
	c.BaseWait = time.Hour
	ctx, cancel := context.WithCancel(context.Background())
	f.AddFault(hubtest.Fault{Method: "GET", PathPrefix: "/api/whoami-v2", Status: 503})
	go func() {
		for f.CallsTo("GET", "/api/whoami-v2") == 0 {
			time.Sleep(time.Millisecond)
		}
		cancel()
	}()
	if _, err := c.WhoAmI(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("want context.Canceled, got %v", err)
	}
}

func TestBadInput(t *testing.T) {
	c := hub.New("http://127.0.0.1:1", "x", "test")
	ctx := context.Background()
	if err := c.CreateRepo(ctx, hub.Repo{Type: "bucket", Org: "o", Name: "n", Visibility: "public"}); err == nil {
		t.Fatal("bad type accepted")
	}
	if err := c.UpdateSettings(ctx, "dataset", "o", "n", hub.Settings{Gated: ptr("maybe")}); err == nil {
		t.Fatal("bad gated accepted")
	}
	if err := c.CreateRepo(ctx, hub.Repo{Type: "space", Org: "o", Name: "n", Visibility: "public"}); err == nil {
		t.Fatal("space without an sdk accepted")
	}
	if err := c.CreateRepo(ctx, hub.Repo{Type: "space", Org: "o", Name: "n", Visibility: "public", SpaceSDK: "flask"}); err == nil {
		t.Fatal("bad sdk accepted")
	}
	if err := c.CreateRepo(ctx, hub.Repo{Type: "model", Org: "o", Name: "n"}); err == nil {
		t.Fatal("empty visibility accepted")
	}
	if err := c.UpdateSettings(ctx, "model", "o", "n", hub.Settings{Visibility: ptr("protected")}); err == nil ||
		err.Error() != "Only Spaces can be 'protected'. Please set visibility to 'public' or 'private'." {
		t.Fatalf("protected model: %v", err)
	}
}

func TestMoveRepo(t *testing.T) {
	f := hubtest.New()
	defer f.Close()
	c, _ := client(f, f.Token)
	ctx := context.Background()
	if err := c.CreateRepo(ctx, hub.Repo{Type: "space", Org: "example-org", Name: "a", SpaceSDK: "static", Visibility: "public"}); err != nil {
		t.Fatal(err)
	}
	if err := c.MoveRepo(ctx, "space", "example-org", "a", "other-org", "b"); err != nil {
		t.Fatal(err)
	}
	last := f.Calls[len(f.Calls)-1]
	if last.Method != "POST" || last.Path != "/api/repos/move" || fmt.Sprint(last.Body) != fmt.Sprint(map[string]any{
		"fromRepo": "example-org/a", "toRepo": "other-org/b", "type": "space"}) {
		t.Fatalf("move request: %+v", last)
	}
	// The old name redirects; GetRepo follows and reports where the repo is.
	r, err := c.GetRepo(ctx, "space", "example-org", "a")
	if err != nil || r.Org != "other-org" || r.Name != "b" || r.SpaceSDK != "static" {
		t.Fatalf("read via the old name: %+v, %v", r, err)
	}
	err = c.MoveRepo(ctx, "space", "example-org", "a", "other-org", "c")
	if !hub.IsNotFound(err) || !strings.HasSuffix(err.Error(),
		"\nFor additional documentation please see https://hf.co/docs/hub/repositories-settings#renaming-or-transferring-a-repo.") {
		t.Fatalf("move of a missing repo: %v", err)
	}
	if err := c.MoveRepo(ctx, "space", "other-org", "b", "other-org", "b--c"); err == nil {
		t.Fatal("bad target name accepted")
	}
	// A POST: not re-sent after a 5xx, since the move may have happened.
	f.AddFault(hubtest.Fault{Method: "POST", PathPrefix: "/api/repos/move", Status: 502})
	n := f.CallsTo("POST", "/api/repos/move")
	if err := c.MoveRepo(ctx, "space", "other-org", "b", "other-org", "c"); err == nil {
		t.Fatal("502 on move must fail")
	}
	if f.CallsTo("POST", "/api/repos/move") != n+1 {
		t.Fatal("move was re-sent after a 502")
	}
}

func TestGetOrganization(t *testing.T) {
	f := hubtest.New()
	defer f.Close()
	f.Put("dataset/example-org/d", hubtest.Repo{})
	f.Put("model/other-org/m", hubtest.Repo{})
	anon, _ := client(f, "")
	ctx := context.Background()
	o, err := anon.GetOrganization(ctx, "example-org")
	if err != nil {
		t.Fatal(err)
	}
	if o.Name != "example-org" || o.Fullname != "Example Org (example-org)" || o.Plan != "team" ||
		o.NumUsers != 1 || o.NumDatasets != 1 || o.NumModels != 0 || o.NumFollowers != 3 || o.Verified {
		t.Fatalf("%+v", o)
	}
	// A user's name is no organization: a plain 404, with a note saying so.
	_, err = anon.GetOrganization(ctx, "example-user")
	var e *hub.APIError
	if !errors.As(err, &e) || e.Status != 404 || !strings.Contains(err.Error(), `No organization is named "example-user"`) {
		t.Fatalf("got %v", err)
	}
	// A bad name never reaches the Hub.
	n := len(f.Calls)
	if _, err := anon.GetOrganization(ctx, "../x"); err == nil || len(f.Calls) != n {
		t.Fatalf("got %v after %d calls", err, len(f.Calls)-n)
	}
}
