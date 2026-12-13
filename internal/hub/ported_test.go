package hub

// These tests read the huggingface_hub source this client was ported from
// (testdata/huggingface_hub, refreshed by
// scripts/update-huggingface-hub-source.sh) and fail when the library and
// the port disagree: a request field added or dropped, a retry default
// changed, a regex or an error message rewritten. A failure is a prompt to
// port the change (or record why not in testdata/ported.json), not to
// silence the test.

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

func readSource(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile("testdata/huggingface_hub/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

type portedCall struct {
	Endpoint  string            `json:"endpoint"`
	Ported    []string          `json:"ported"`
	NotPorted map[string]string `json:"not_ported"`
	Extra     map[string]string `json:"extra"`
}

func readPorted(t *testing.T) map[string]portedCall {
	t.Helper()
	b, err := os.ReadFile("testdata/ported.json")
	if err != nil {
		t.Fatal(err)
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(b, &raw); err != nil {
		t.Fatal(err)
	}
	delete(raw, "comment")
	out := map[string]portedCall{}
	for fn, v := range raw {
		var c portedCall
		if err := json.Unmarshal(v, &c); err != nil {
			t.Fatalf("%s: %v", fn, err)
		}
		out[fn] = c
	}
	return out
}

// methodBody is one HfApi method's source, signature and code, without its
// docstring (whose examples hold dicts that are not request bodies).
func methodBody(t *testing.T, src, name string) string {
	t.Helper()
	start := strings.Index(src, "\n    def "+name+"(\n")
	if start < 0 {
		t.Fatalf("hf_api.py has no method %s", name)
	}
	end := len(src)
	if m := regexp.MustCompile(`\n    (?:def |@)`).FindStringIndex(src[start+1:]); m != nil {
		end = start + 1 + m[0]
	}
	body := src[start:end]
	if d := strings.Index(body, `"""`); d >= 0 {
		if e := strings.Index(body[d+3:], `"""`); e >= 0 {
			body = body[:d] + body[d+3+e+3:]
		}
	}
	return body
}

var (
	// payload["key"] = ... and json["key"] = ...
	subscriptKeyRe = regexp.MustCompile(`\b(?:payload|json)\["(\w+)"\]\s*=`)
	// payload = {"key": ...} and json: dict = {...}
	dictLiteralRe = regexp.MustCompile(`\b(?:payload|json)\b(?:\s*:\s*[^=\n]+)?\s*=\s*\{([^}]*)\}`)
	dictKeyRe     = regexp.MustCompile(`"(\w+)"\s*:`)
	// create_repo's space_args: ("space_hardware", "hardware", value)
	argTupleRe = regexp.MustCompile(`\(\s*"\w+"\s*,\s*"(\w+)"\s*,`)
)

// libraryFields is every request-body key one hf_api.py method sends.
func libraryFields(t *testing.T, src, method string) []string {
	body := methodBody(t, src, method)
	keys := map[string]bool{}
	for _, m := range subscriptKeyRe.FindAllStringSubmatch(body, -1) {
		keys[m[1]] = true
	}
	for _, lit := range dictLiteralRe.FindAllStringSubmatch(body, -1) {
		for _, m := range dictKeyRe.FindAllStringSubmatch(lit[1], -1) {
			keys[m[1]] = true
		}
	}
	for _, m := range argTupleRe.FindAllStringSubmatch(body, -1) {
		keys[m[1]] = true
	}
	return slices.Sorted(maps.Keys(keys))
}

func TestPortedFieldsMatchLibrary(t *testing.T) {
	src := readSource(t, "hf_api.py")
	ported := readPorted(t)
	if want := []string{"create_repo", "delete_repo", "move_repo", "update_repo_settings"}; !slices.Equal(slices.Sorted(maps.Keys(ported)), want) {
		t.Fatalf("ported.json covers %v, want %v", slices.Sorted(maps.Keys(ported)), want)
	}
	for fn, c := range ported {
		recorded := slices.Concat(c.Ported, slices.Collect(maps.Keys(c.NotPorted)))
		slices.Sort(recorded)
		got := libraryFields(t, src, fn)
		if !slices.Equal(got, recorded) {
			t.Errorf("%s: huggingface_hub sends %v; testdata/ported.json records %v (ported + not_ported).\n"+
				"Port the new fields or record why not.", fn, got, recorded)
		}
	}
}

// TestClientSendsPortedFields ties ported.json to the client: across every
// shape of each call, the client sends exactly ported + extra.
func TestClientSendsPortedFields(t *testing.T) {
	sent := map[string]map[string]bool{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		ep := r.Method + " " + r.URL.Path
		if strings.HasSuffix(r.URL.Path, "/settings") {
			ep = "PUT /api/{type}s/{namespace}/{repo}/settings"
		}
		if sent[ep] == nil {
			sent[ep] = map[string]bool{}
		}
		for k := range body {
			sent[ep][k] = true
		}
		w.Write([]byte("{}"))
	}))
	defer srv.Close()
	c := New(srv.URL, "t", "test")
	ctx := context.Background()
	for _, err := range []error{
		c.CreateRepo(ctx, Repo{Type: "model", Org: "o", Name: "n", Visibility: "private"}),
		c.CreateRepo(ctx, Repo{Type: "space", Org: "o", Name: "n", Visibility: "protected", SpaceSDK: "static"}),
		c.DeleteRepo(ctx, "dataset", "o", "n"),
		c.UpdateSettings(ctx, "dataset", "o", "n", Settings{Visibility: ptr("public"), Gated: ptr("auto"), DiscussionsDisabled: ptr(true)}),
		c.MoveRepo(ctx, "model", "o", "n", "o2", "n2"),
	} {
		if err != nil {
			t.Fatal(err)
		}
	}
	for fn, pc := range readPorted(t) {
		want := slices.Concat(pc.Ported, slices.Collect(maps.Keys(pc.Extra)))
		slices.Sort(want)
		if got := slices.Sorted(maps.Keys(sent[pc.Endpoint])); !slices.Equal(got, want) {
			t.Errorf("%s (%s): client sends %v, ported.json says %v", fn, pc.Endpoint, got, want)
		}
	}
}

func ptr[T any](v T) *T { return &v }

// mustFind returns a regexp's first submatch in src, failing if absent.
func mustFind(t *testing.T, src, file, re string) string {
	t.Helper()
	m := regexp.MustCompile(re).FindStringSubmatch(src)
	if m == nil {
		t.Fatalf("%s no longer matches %s: re-check the port", file, re)
	}
	return m[1]
}

func TestPortedRetryDefaults(t *testing.T) {
	src := readSource(t, "utils/_http.py")
	var codes []int
	for _, f := range strings.Split(mustFind(t, src, "_http.py", `_DEFAULT_RETRY_ON_STATUS_CODES: tuple\[int, \.\.\.\] = \(([^)]*)\)`), ",") {
		n, err := strconv.Atoi(strings.TrimSpace(f))
		if err != nil {
			t.Fatal(err)
		}
		codes = append(codes, n)
	}
	if got := slices.Sorted(maps.Keys(retryStatuses)); !slices.Equal(got, codes) {
		t.Errorf("retry statuses %v, huggingface_hub %v", got, codes)
	}
	sig := mustFind(t, src, "_http.py", `(?s)def _http_backoff_base\((.*?)\) ->`)
	c := New("http://x", "", "")
	for _, d := range []struct {
		re   string
		port string
	}{
		{`max_retries: int = (\d+),`, strconv.Itoa(c.Retries)},
		{`base_wait_time: float = (\d+),`, strconv.Itoa(int(c.BaseWait / time.Second))},
		{`max_wait_time: float = (\d+),`, strconv.Itoa(int(c.MaxWait / time.Second))},
	} {
		if lib := mustFind(t, sig, "_http_backoff_base", d.re); lib != d.port {
			t.Errorf("%s: huggingface_hub %s, port %s", d.re, lib, d.port)
		}
	}
	// The extra second on a wait the Hub asked for.
	mustFind(t, src, "_http.py", `(actual_sleep = float\(ratelimit_reset\) \+ 1)\b`)
	// The create race create_repo retries.
	api := readSource(t, "hf_api.py")
	if lib := mustFind(t, methodBody(t, api, "create_repo"), "create_repo", `r\.status_code == 409 and "([^"]+)" in r\.text`); lib != conflictingOp {
		t.Errorf("create race message: huggingface_hub %q, port %q", lib, conflictingOp)
	}
}

func TestPortedErrorRules(t *testing.T) {
	src := readSource(t, "utils/_http.py")
	for _, rule := range []string{
		fmt.Sprintf(`error_code == %q`, "GatedRepo"),
		fmt.Sprintf(`error_message == %q`, disabledMessage),
		fmt.Sprintf(`error_code == %q or (`, "RepoNotFound"),
		fmt.Sprintf(`and error_message != %q`, invalidCredentials),
		`/api/(models|datasets|spaces|kernels)/(.+)`, // REPO_API_REGEX
		`elif response.status_code == 400:`,
		`elif response.status_code == 403:`,
		`elif response.status_code == 429:`,
		`X_REQUEST_ID = "x-request-id"`,
		`X_AMZN_TRACE_ID = "X-Amzn-Trace-Id"`,
		`X_AMZ_CF_ID = "x-amz-cf-id"`,
		"(X_REQUEST_ID, \"Request ID\"),\n        (X_AMZN_TRACE_ID, \"Amzn Trace ID\"),\n        (X_AMZ_CF_ID, \"Amz CF ID\"),",
		`from_headers = response.headers.get("X-Error-Message")`,
		`error_description = data.get("error_description")`,
		`errors = data.get("errors")`,
	} {
		if !strings.Contains(src, rule) {
			t.Errorf("_http.py no longer has %q: re-check errors.go", rule)
		}
	}
	// The RateLimit regexes, named groups aside.
	unname := regexp.MustCompile(`\?P<\w+>`)
	for _, x := range []struct {
		name string
		port *regexp.Regexp
	}{{"_RATELIMIT_REGEX", rateLimitRe}, {"_RATELIMIT_POLICY_REGEX", rateLimitPolicyRe}} {
		lib := mustFind(t, src, "_http.py", x.name+` = re\.compile\(r"((?:[^"\\]|\\.)*)"\)`)
		lib = strings.ReplaceAll(unname.ReplaceAllString(lib, ""), `\"`, `"`)
		if lib != x.port.String() {
			t.Errorf("%s: huggingface_hub %s, port %s", x.name, lib, x.port)
		}
	}
}

func TestPortedValidation(t *testing.T) {
	src := readSource(t, "utils/_validators.py")
	// REPO_ID_REGEX is re.VERBOSE: drop comments and whitespace.
	verbose := mustFind(t, src, "_validators.py", `(?s)REPO_ID_REGEX = re\.compile\(\s*r"""(.*?)"""`)
	var lib strings.Builder
	for _, line := range strings.Split(verbose, "\n") {
		line, _, _ = strings.Cut(line, "#")
		lib.WriteString(strings.Join(strings.Fields(line), ""))
	}
	if port := strings.TrimSuffix(strings.TrimPrefix(repoIDRe.String(), "^"), "$"); lib.String() != port {
		t.Errorf("REPO_ID_REGEX: huggingface_hub %s, port %s", lib.String(), port)
	}
	mustFind(t, src, "_validators.py", `flags=(re\.VERBOSE \| re\.ASCII)`)
	for _, rule := range []string{
		`if repo_id.count("/") > 1:`,
		`if "--" in repo_id or ".." in repo_id:`,
		`if repo_id.endswith(".git"):`,
	} {
		if !strings.Contains(src, rule) {
			t.Errorf("_validators.py no longer has %q: re-check validate.go", rule)
		}
	}
}

func TestPortedValues(t *testing.T) {
	consts := readSource(t, "constants.py")
	api := readSource(t, "hf_api.py")
	list := func(s string) []string {
		var out []string
		for _, m := range regexp.MustCompile(`"([^"]+)"`).FindAllStringSubmatch(s, -1) {
			out = append(out, m[1])
		}
		return out
	}
	if lib := list(mustFind(t, consts, "constants.py", `SPACES_SDK_TYPES = \[([^\]]*)\]`)); !slices.Equal(lib, SpaceSDKs) {
		t.Errorf("SPACES_SDK_TYPES %v, port %v", lib, SpaceSDKs)
	}
	if lib := list(mustFind(t, api, "hf_api.py", `RepoVisibility_T = Literal\[([^\]]*)\]`)); !slices.Equal(lib, Visibilities) {
		t.Errorf("RepoVisibility_T %v, port %v", lib, Visibilities)
	}
	if lib := mustFind(t, consts, "constants.py", `REPO_TYPES = \[([^\]]*)\]`); lib != "None, REPO_TYPE_MODEL, REPO_TYPE_DATASET, REPO_TYPE_SPACE" {
		t.Errorf("REPO_TYPES is now [%s], port %v", lib, RepoTypes)
	}
	mustFind(t, api, "hf_api.py", `(if visibility == "protected" and repo_type != constants\.REPO_TYPE_SPACE:)`)
}

// TestOrganizationFields: GetOrganization reads every field of the
// library's Organization except is_following, which is about the token's
// user, not the organization.
func TestOrganizationFields(t *testing.T) {
	src := readSource(t, "hf_api.py")
	start := strings.Index(src, "\nclass Organization:")
	if start < 0 {
		t.Fatal("hf_api.py has no class Organization")
	}
	cls := src[start:]
	if end := regexp.MustCompile(`\n(?:@|class |def )`).FindStringIndex(cls[1:]); end != nil {
		cls = cls[:1+end[0]]
	}
	var lib []string
	for _, m := range regexp.MustCompile(`kwargs\.pop\("(\w+)"`).FindAllStringSubmatch(cls, -1) {
		lib = append(lib, m[1])
	}
	slices.Sort(lib)
	want := []string{"avatarUrl", "details", "fullname", "isFollowing", "isVerified", "name",
		"numDatasets", "numFollowers", "numModels", "numPapers", "numSpaces", "numUsers", "plan"}
	if !slices.Equal(lib, want) {
		t.Fatalf("Organization's fields are now %q, were %q: port the change to GetOrganization", lib, want)
	}
}
