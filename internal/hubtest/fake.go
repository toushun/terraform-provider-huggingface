// Package hubtest is an in-memory imitation of the Hub endpoints the
// provider uses, shaped after the official OpenAPI spec and real answers
// observed from unauthenticated public GETs (2026-12-13).
package hubtest

import (
	"cmp"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
)

type Repo struct {
	Visibility          string // public, private, protected; "" reads as public
	Gated               any    // false, "auto", "manual"
	DiscussionsDisabled bool
	SDK                 string
}

type Call struct {
	Method, Path string
	Body         map[string]any
}

type Fake struct {
	*httptest.Server
	Token string
	User  string
	Orgs  []string

	mu    sync.Mutex
	Repos map[string]*Repo // "type/org/name"
	// Moved maps a moved repo's old key to its new one; GETs of the old
	// name are redirected (307), as the Hub does.
	Moved map[string]string
	Calls []Call
	// Faults are answered, in order, before the real handler runs.
	Faults []Fault
	// WarnHeaders are sent as X-HF-Warning on every answer.
	WarnHeaders []string
	nreq        int
}

// Fault makes the next request that matches Method and PathPrefix fail.
// By default the answer looks like the Hub's: X-Error-Message and a
// {"error": ...} body; Code adds X-Error-Code, Body replaces the body.
type Fault struct {
	Method, PathPrefix string
	Status             int
	Header             map[string]string
	Code               string
	Error              string
	Body               string // sent verbatim when set, with Header's Content-Type
	Drop               bool   // close the connection without answering
}

func New() *Fake {
	f := &Fake{Token: "hf_fake", User: "example-user", Orgs: []string{"example-org", "other-org"}, Repos: map[string]*Repo{}, Moved: map[string]string{}}
	f.Server = httptest.NewServer(http.HandlerFunc(f.serve))
	return f
}

func (f *Fake) Get(key string) (Repo, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	r, ok := f.Repos[key]
	if !ok {
		return Repo{}, false
	}
	return *r, true
}

func (f *Fake) Put(key string, r Repo) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Repos[key] = &r
}

func (f *Fake) Delete(key string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.Repos, key)
}

// Move moves a repo the way POST /api/repos/move does, as if someone did it
// outside Terraform.
func (f *Fake) Move(fromKey, toKey string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Repos[toKey] = f.Repos[fromKey]
	delete(f.Repos, fromKey)
	f.Moved[fromKey] = toKey
}

func (f *Fake) AddFault(x Fault) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Faults = append(f.Faults, x)
}

// CallsTo counts recorded calls of a method on a path.
func (f *Fake) CallsTo(method, path string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.Calls {
		if c.Method == method && c.Path == path {
			n++
		}
	}
	return n
}

func fail(w http.ResponseWriter, status int, code, msg string) {
	if code != "" {
		w.Header().Set("X-Error-Code", code)
	}
	w.Header().Set("X-Error-Message", msg)
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

func ok(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	json.NewEncoder(w).Encode(v)
}

func (f *Fake) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()

	var body map[string]any
	if r.Body != nil && r.ContentLength != 0 {
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			fail(w, 400, "", "invalid JSON body")
			return
		}
	}
	f.Calls = append(f.Calls, Call{Method: r.Method, Path: r.URL.Path, Body: body})
	f.nreq++
	w.Header().Set("X-Request-Id", fmt.Sprintf("Root=1-fake-%d", f.nreq))
	for _, h := range f.WarnHeaders {
		w.Header().Add("X-HF-Warning", h)
	}
	w.Header().Set("RateLimit", `"api";r=999;t=100`)
	w.Header().Set("RateLimit-Policy", `"fixed window";"api";q=1000;w=300`)

	for i, x := range f.Faults {
		if x.Method == r.Method && strings.HasPrefix(r.URL.Path, x.PathPrefix) {
			f.Faults = append(f.Faults[:i:i], f.Faults[i+1:]...)
			if x.Drop {
				conn, _, err := w.(http.Hijacker).Hijack()
				if err == nil {
					conn.Close()
				}
				return
			}
			for k, v := range x.Header {
				w.Header().Set(k, v)
			}
			if x.Body != "" {
				if x.Error != "" {
					w.Header().Set("X-Error-Message", x.Error)
				}
				w.WriteHeader(x.Status)
				w.Write([]byte(x.Body))
				return
			}
			fail(w, x.Status, x.Code, x.Error)
			return
		}
	}

	auth := r.Header.Get("Authorization")
	authed := auth == "Bearer "+f.Token
	if auth != "" && !authed {
		fail(w, 401, "", "Invalid credentials in Authorization header")
		return
	}

	switch {
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/organizations/") && strings.HasSuffix(r.URL.Path, "/overview"):
		// Public: no token needed. A name that is no organization (a
		// user's too) is a plain 404, without X-Error-Code.
		name := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/api/organizations/"), "/overview")
		if !slices.Contains(f.Orgs, name) {
			fail(w, 404, "", "Sorry, we can't find the page you are looking for.")
			return
		}
		n := map[string]int{}
		for key := range f.Repos {
			if typ, rest, _ := strings.Cut(key, "/"); strings.HasPrefix(rest, name+"/") {
				n[typ]++
			}
		}
		ok(w, map[string]any{
			"_id": "0123456789abcdef0123456a", "avatarUrl": "https://example.invalid/" + name + ".png",
			"fullname": "Example Org (" + name + ")", "name": name, "details": "An organization of the fake Hub.",
			"isVerified": false, "isFollowing": false, "plan": "team",
			"numUsers": 1, "numModels": n["model"], "numSpaces": n["space"], "numDatasets": n["dataset"],
			"numKernels": 0, "numBuckets": 0, "numPapers": 0, "numFollowers": 3,
		})
	case r.Method == http.MethodGet && r.URL.Path == "/api/whoami-v2":
		if !authed {
			fail(w, 401, "", "Invalid username or password.")
			return
		}
		orgs := []map[string]any{}
		for _, o := range f.Orgs {
			orgs = append(orgs, map[string]any{"type": "org", "name": o, "roleInOrg": "admin"})
		}
		ok(w, map[string]any{
			"type": "user", "id": "0123456789abcdef01234567", "name": f.User, "fullname": "Example User",
			"orgs": orgs,
			"auth": map[string]any{"type": "access_token",
				"accessToken": map[string]any{"displayName": "terraform", "role": "fineGrained", "createdAt": "2026-12-01T00:00:00.000Z"}},
		})

	case r.Method == http.MethodPost && r.URL.Path == "/api/repos/create":
		if !authed {
			fail(w, 401, "", "Invalid username or password.")
			return
		}
		name, _ := body["name"].(string)
		org, _ := body["organization"].(string)
		typ, _ := body["type"].(string)
		if typ == "" {
			typ = "model"
		}
		if name == "" || !f.member(org) {
			fail(w, 403, "", "You don't have the rights to create a repo under the namespace \""+org+"\"")
			return
		}
		sdk, _ := body["sdk"].(string)
		if typ == "space" && sdk == "" {
			fail(w, 400, "", "sdk is required for spaces")
			return
		}
		key := typ + "/" + org + "/" + name
		url := "https://huggingface.co/" + prefix(typ) + org + "/" + name
		if _, exists := f.Repos[key]; exists {
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.WriteHeader(409)
			json.NewEncoder(w).Encode(map[string]string{"error": "You already created this " + typ + " repo", "url": url})
			return
		}
		vis, _ := body["visibility"].(string)
		if body["private"] == true {
			vis = "private"
		}
		f.Repos[key] = &Repo{Visibility: vis, Gated: false, SDK: sdk}
		delete(f.Moved, key) // a new repo takes the name back from a redirect
		ok(w, map[string]any{"url": url, "name": org + "/" + name, "id": "0123456789abcdef01234567"})

	case r.Method == http.MethodPost && r.URL.Path == "/api/repos/move":
		if !authed {
			fail(w, 401, "", "Invalid username or password.")
			return
		}
		from, _ := body["fromRepo"].(string)
		to, _ := body["toRepo"].(string)
		typ, _ := body["type"].(string)
		if typ == "" {
			typ = "model"
		}
		fromOrg, _, ok1 := strings.Cut(from, "/")
		toOrg, _, ok2 := strings.Cut(to, "/")
		if !ok1 || !ok2 {
			fail(w, 400, "", "Invalid repo name")
			return
		}
		fromKey, toKey := typ+"/"+from, typ+"/"+to
		repo, exists := f.Repos[fromKey]
		if !exists {
			fail(w, 404, "RepoNotFound", "Repository not found")
			return
		}
		if !f.member(fromOrg) || !f.member(toOrg) {
			fail(w, 403, "", "You don't have the rights to move this repo to "+toOrg)
			return
		}
		if _, taken := f.Repos[toKey]; taken {
			fail(w, 409, "", "You already have a "+typ+" repo named "+to)
			return
		}
		delete(f.Repos, fromKey)
		delete(f.Moved, toKey)
		f.Repos[toKey] = repo
		f.Moved[fromKey] = toKey
		for old, cur := range f.Moved {
			if cur == fromKey {
				f.Moved[old] = toKey
			}
		}
		ok(w, map[string]any{})

	case r.Method == http.MethodDelete && r.URL.Path == "/api/repos/delete":
		if !authed {
			fail(w, 401, "", "Invalid username or password.")
			return
		}
		name, _ := body["name"].(string)
		org, _ := body["organization"].(string)
		typ, _ := body["type"].(string)
		if typ == "" {
			typ = "model"
		}
		key := typ + "/" + org + "/" + name
		if _, exists := f.Repos[key]; !exists {
			fail(w, 404, "RepoNotFound", "Repository not found")
			return
		}
		delete(f.Repos, key)
		ok(w, map[string]any{})

	case strings.HasPrefix(r.URL.Path, "/api/"):
		typ, org, name, rest, good := splitRepoPath(r.URL.Path)
		if !good {
			fail(w, 404, "", "Not found")
			return
		}
		key := typ + "/" + org + "/" + name
		repo, exists := f.Repos[key]
		if to, moved := f.Moved[key]; !exists && moved && r.Method == http.MethodGet {
			u := *r.URL
			u.Path = "/api/" + to[:strings.Index(to, "/")] + "s/" + to[strings.Index(to, "/")+1:]
			if rest != "" {
				u.Path += "/" + rest
			}
			http.Redirect(w, r, u.RequestURI(), http.StatusTemporaryRedirect)
			return
		}
		if !exists || (repo.Visibility == "private" && !authed) {
			if !authed {
				// What the real Hub answers anonymous callers for a missing repo.
				fail(w, 401, "", "Invalid username or password.")
				return
			}
			fail(w, 404, "RepoNotFound", "Repository not found")
			return
		}
		switch {
		case r.Method == http.MethodGet && rest == "":
			out := map[string]any{"_id": "6b1eca019cbb374a78a1224a", "id": org + "/" + name}
			for _, e := range r.URL.Query()["expand[]"] {
				switch e {
				case "private":
					out["private"] = repo.Visibility == "private" || repo.Visibility == "protected"
				case "visibility":
					if typ != "space" {
						fail(w, 400, "", "Invalid option at expand[]")
						return
					}
					out["visibility"] = cmp.Or(repo.Visibility, "public")
				case "gated":
					if typ == "space" {
						fail(w, 400, "", "Invalid option at expand[]")
						return
					}
					out["gated"] = repo.Gated
				case "sdk":
					if typ != "space" {
						fail(w, 400, "", "Invalid option at expand[]")
						return
					}
					out["sdk"] = repo.SDK
				default:
					fail(w, 400, "", "Invalid option at expand[]")
					return
				}
			}
			ok(w, out)
		case r.Method == http.MethodPut && rest == "settings":
			if !authed {
				fail(w, 401, "", "Invalid username or password.")
				return
			}
			for k, v := range body {
				switch k {
				case "visibility":
					switch v {
					case "private", "public":
						repo.Visibility = v.(string)
					case "protected":
						if typ != "space" {
							fail(w, 400, "", "`protected` is only supported for Spaces")
							return
						}
						repo.Visibility = "protected"
					default:
						fail(w, 400, "", fmt.Sprintf("invalid visibility %v", v))
						return
					}
				case "private":
					b, isBool := v.(bool)
					if !isBool {
						fail(w, 400, "", "invalid private")
						return
					}
					repo.Visibility = "public"
					if b {
						repo.Visibility = "private"
					}
				case "gated":
					if v != false && v != "auto" && v != "manual" {
						fail(w, 400, "", fmt.Sprintf("invalid gated %v", v))
						return
					}
					repo.Gated = v
				case "discussionsDisabled":
					b, isBool := v.(bool)
					if !isBool {
						fail(w, 400, "", "invalid discussionsDisabled")
						return
					}
					repo.DiscussionsDisabled = b
				default:
					fail(w, 400, "", "unrecognized key "+k)
					return
				}
			}
			ok(w, map[string]any{"visibility": cmp.Or(repo.Visibility, "public"), "gated": repo.Gated, "discussionsDisabled": repo.DiscussionsDisabled})
		default:
			fail(w, 404, "", "Not found")
		}

	default:
		fail(w, 404, "", "Not found")
	}
}

func (f *Fake) member(org string) bool {
	if org == f.User {
		return true
	}
	for _, o := range f.Orgs {
		if o == org {
			return true
		}
	}
	return false
}

func prefix(typ string) string {
	switch typ {
	case "dataset":
		return "datasets/"
	case "space":
		return "spaces/"
	}
	return ""
}

// splitRepoPath reads /api/{type}s/{org}/{name}[/{rest}].
func splitRepoPath(p string) (typ, org, name, rest string, good bool) {
	parts := strings.SplitN(strings.TrimPrefix(p, "/api/"), "/", 4)
	if len(parts) < 3 {
		return
	}
	switch parts[0] {
	case "models", "datasets", "spaces":
		typ = strings.TrimSuffix(parts[0], "s")
	default:
		return
	}
	org, name = parts[1], parts[2]
	if len(parts) == 4 {
		rest = parts[3]
	}
	return typ, org, name, rest, true
}
