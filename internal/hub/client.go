// Package hub is a minimal client for the Hugging Face Hub HTTP API: the five
// calls a repo resource and a whoami data source need, nothing else.
//
// Endpoints (from huggingface_hub hf_api.py and https://huggingface.co/.well-known/openapi.json):
//
//	POST   /api/repos/create                      {"name","organization","type","visibility"[,"sdk"]}
//	DELETE /api/repos/delete                      {"name","organization","type"}
//	PUT    /api/{type}s/{namespace}/{repo}/settings {"visibility","gated","discussionsDisabled"}
//	GET    /api/{type}s/{namespace}/{repo}?expand[]=private&expand[]=gated
//	GET    /api/whoami-v2
//
// Auth is "Authorization: Bearer <token>". Errors carry X-Error-Code
// (e.g. RepoNotFound) and X-Error-Message headers and a {"error": "..."} body.
package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Repo is the slice of a Hub repo that the provider manages.
type Repo struct {
	Type     string // model, dataset, space
	Org      string
	Name     string
	Private  bool
	Gated    string // off, auto, manual (the API says false, "auto", "manual")
	SpaceSDK string // spaces only
}

// Settings is a partial update; nil fields are left alone.
type Settings struct {
	Private             *bool
	Gated               *string // off, auto, manual
	DiscussionsDisabled *bool
}

type WhoAmI struct {
	Type      string
	Name      string
	Fullname  string
	Orgs      []Org
	TokenName string
	TokenRole string
}

type Org struct {
	Name      string
	RoleInOrg string
}

// APIError is any non-2xx answer from the Hub.
type APIError struct {
	Status  int
	Code    string // X-Error-Code, e.g. RepoNotFound
	Message string // X-Error-Message or the body's "error"
	Method  string
	Path    string
}

func (e *APIError) Error() string {
	msg := e.Message
	if e.Code != "" {
		msg = e.Code + ": " + msg
	}
	return fmt.Sprintf("%s %s: HTTP %d: %s", e.Method, e.Path, e.Status, msg)
}

// IsNotFound: the Hub answers 404 for a repo that does not exist or that the
// token cannot see; the two are indistinguishable by design.
func IsNotFound(err error) bool {
	var e *APIError
	return errors.As(err, &e) && e.Status == http.StatusNotFound
}

// IsConflict: 409 from repos/create means the repo already exists.
func IsConflict(err error) bool {
	var e *APIError
	return errors.As(err, &e) && e.Status == http.StatusConflict
}

type Client struct {
	BaseURL   string // https://huggingface.co
	Token     string
	UserAgent string
	HTTP      *http.Client
	// Retries bounds how many times one call is re-sent after 429, 5xx, or
	// the create-repo "conflicting operation" 409.
	Retries int
	// MaxWait caps one wait between retries.
	MaxWait time.Duration
	// Sleep is swapped out by tests.
	Sleep func(context.Context, time.Duration) error
}

func New(baseURL, token, userAgent string) *Client {
	return &Client{
		BaseURL:   strings.TrimRight(baseURL, "/"),
		Token:     token,
		UserAgent: userAgent,
		HTTP:      &http.Client{Timeout: 60 * time.Second},
		Retries:   5,
		MaxWait:   5 * time.Minute, // the Hub's rate-limit window is 300 s
		Sleep:     sleepCtx,
	}
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

var repoTypes = map[string]bool{"model": true, "dataset": true, "space": true}

func checkType(t string) error {
	if !repoTypes[t] {
		return fmt.Errorf("repo type %q: want model, dataset or space", t)
	}
	return nil
}

// repoPath is /api/{type}s/{org}/{name}; the Hub pluralises the type.
func repoPath(typ, org, name string) string {
	return "/api/" + typ + "s/" + url.PathEscape(org) + "/" + url.PathEscape(name)
}

// CreateRepo sends POST /api/repos/create. Gating and discussions are not
// create-time options; callers follow up with UpdateSettings.
func (c *Client) CreateRepo(ctx context.Context, r Repo) error {
	if err := checkType(r.Type); err != nil {
		return err
	}
	body := map[string]any{
		"name":         r.Name,
		"organization": r.Org,
		"type":         r.Type,
		"visibility":   visibility(r.Private),
	}
	if r.Type == "space" {
		body["sdk"] = r.SpaceSDK
	}
	return c.do(ctx, http.MethodPost, "/api/repos/create", nil, body, nil)
}

// DeleteRepo sends DELETE /api/repos/delete with a JSON body. Irreversible.
func (c *Client) DeleteRepo(ctx context.Context, typ, org, name string) error {
	if err := checkType(typ); err != nil {
		return err
	}
	body := map[string]any{"name": name, "organization": org, "type": typ}
	return c.do(ctx, http.MethodDelete, "/api/repos/delete", nil, body, nil)
}

// UpdateSettings sends PUT /api/{type}s/{org}/{name}/settings with only the
// fields that are set. An empty update sends nothing.
func (c *Client) UpdateSettings(ctx context.Context, typ, org, name string, s Settings) error {
	if err := checkType(typ); err != nil {
		return err
	}
	body := map[string]any{}
	if s.Private != nil {
		body["visibility"] = visibility(*s.Private)
	}
	if s.Gated != nil {
		g, err := gatedToAPI(*s.Gated)
		if err != nil {
			return err
		}
		body["gated"] = g
	}
	if s.DiscussionsDisabled != nil {
		body["discussionsDisabled"] = *s.DiscussionsDisabled
	}
	if len(body) == 0 {
		return nil
	}
	return c.do(ctx, http.MethodPut, repoPath(typ, org, name)+"/settings", nil, body, nil)
}

// GetRepo sends GET /api/{type}s/{org}/{name} with expand[] so the Hub
// returns only what we compare. discussionsDisabled is not an expand option
// and is in no read response: the Hub only lets it be written.
func (c *Client) GetRepo(ctx context.Context, typ, org, name string) (Repo, error) {
	if err := checkType(typ); err != nil {
		return Repo{}, err
	}
	q := url.Values{"expand[]": {"private"}}
	if typ == "space" {
		q.Add("expand[]", "sdk") // spaces have no "gated" expand option
	} else {
		q.Add("expand[]", "gated")
	}
	var out struct {
		ID      string          `json:"id"`
		Private bool            `json:"private"`
		Gated   json.RawMessage `json:"gated"`
		SDK     string          `json:"sdk"`
	}
	if err := c.do(ctx, http.MethodGet, repoPath(typ, org, name), q, nil, &out); err != nil {
		return Repo{}, err
	}
	gated := "off"
	if typ != "space" {
		var err error
		if gated, err = gatedFromAPI(out.Gated); err != nil {
			return Repo{}, err
		}
	}
	// The Hub resolves a moved repo's old name to the new one. Report the
	// name the Hub answered with so the caller can see the move.
	gotOrg, gotName, ok := strings.Cut(out.ID, "/")
	if !ok {
		gotOrg, gotName = org, name
	}
	return Repo{Type: typ, Org: gotOrg, Name: gotName, Private: out.Private, Gated: gated, SpaceSDK: out.SDK}, nil
}

// WhoAmI sends GET /api/whoami-v2. The Hub rate-limits this endpoint hard.
func (c *Client) WhoAmI(ctx context.Context) (WhoAmI, error) {
	var out struct {
		Type     string `json:"type"`
		Name     string `json:"name"`
		Fullname string `json:"fullname"`
		Orgs     []struct {
			Name      string `json:"name"`
			RoleInOrg string `json:"roleInOrg"`
		} `json:"orgs"`
		Auth struct {
			AccessToken struct {
				DisplayName string `json:"displayName"`
				Role        string `json:"role"`
			} `json:"accessToken"`
		} `json:"auth"`
	}
	if err := c.do(ctx, http.MethodGet, "/api/whoami-v2", nil, nil, &out); err != nil {
		return WhoAmI{}, err
	}
	w := WhoAmI{Type: out.Type, Name: out.Name, Fullname: out.Fullname,
		TokenName: out.Auth.AccessToken.DisplayName, TokenRole: out.Auth.AccessToken.Role}
	for _, o := range out.Orgs {
		w.Orgs = append(w.Orgs, Org{Name: o.Name, RoleInOrg: o.RoleInOrg})
	}
	return w, nil
}

func visibility(private bool) string {
	if private {
		return "private"
	}
	return "public"
}

func gatedToAPI(g string) (any, error) {
	switch g {
	case "off":
		return false, nil
	case "auto", "manual":
		return g, nil
	}
	return nil, fmt.Errorf("gated %q: want off, auto or manual", g)
}

func gatedFromAPI(raw json.RawMessage) (string, error) {
	switch string(raw) {
	case "", "null", "false":
		return "off", nil
	case `"auto"`:
		return "auto", nil
	case `"manual"`:
		return "manual", nil
	}
	return "", fmt.Errorf("unexpected gated value from the Hub: %s", raw)
}

// The create-repo race huggingface_hub also retries on.
const conflictingOp = "another conflicting operation is in progress"

func (c *Client) do(ctx context.Context, method, path string, q url.Values, in, out any) error {
	var payload []byte
	if in != nil {
		var err error
		if payload, err = json.Marshal(in); err != nil {
			return err
		}
	}
	u := c.BaseURL + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	for attempt := 0; ; attempt++ {
		req, err := http.NewRequestWithContext(ctx, method, u, bytes.NewReader(payload))
		if err != nil {
			return err
		}
		if in != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		req.Header.Set("Accept", "application/json")
		if c.Token != "" {
			req.Header.Set("Authorization", "Bearer "+c.Token)
		}
		if c.UserAgent != "" {
			req.Header.Set("User-Agent", c.UserAgent)
		}
		resp, err := c.HTTP.Do(req)
		if err != nil {
			return err
		}
		body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
		resp.Body.Close()
		if err != nil {
			return err
		}
		if resp.StatusCode/100 == 2 {
			if out == nil || len(body) == 0 {
				return nil
			}
			if err := json.Unmarshal(body, out); err != nil {
				return fmt.Errorf("%s %s: decoding response: %w", method, path, err)
			}
			return nil
		}
		apiErr := &APIError{Status: resp.StatusCode, Code: resp.Header.Get("X-Error-Code"),
			Message: resp.Header.Get("X-Error-Message"), Method: method, Path: path}
		var eb struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(body, &eb) == nil && eb.Error != "" {
			apiErr.Message = eb.Error
		} else if apiErr.Message == "" {
			apiErr.Message = strings.TrimSpace(string(body))
		}
		wait, retry := c.retryAfter(resp, apiErr, attempt)
		if !retry {
			return apiErr
		}
		if err := c.Sleep(ctx, wait); err != nil {
			return err
		}
	}
}

// RateLimit: "api";r=<remaining>;t=<seconds until reset> (IETF draft 09).
var rateLimitRe = regexp.MustCompile(`"\w+"\s*;\s*r\s*=\s*(\d+)\s*;\s*t\s*=\s*(\d+)`)

func (c *Client) retryAfter(resp *http.Response, e *APIError, attempt int) (time.Duration, bool) {
	if attempt >= c.Retries {
		return 0, false
	}
	backoff := time.Duration(1<<attempt) * time.Second
	var wait time.Duration
	switch {
	case e.Status == http.StatusTooManyRequests:
		wait = backoff
		if m := rateLimitRe.FindStringSubmatch(resp.Header.Get("RateLimit")); m != nil && m[1] == "0" {
			s, _ := strconv.Atoi(m[2])
			wait = time.Duration(s+1) * time.Second
		} else if s, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil {
			wait = time.Duration(s) * time.Second
		}
	case e.Status == http.StatusConflict && strings.Contains(e.Message, conflictingOp):
		wait = backoff
	case e.Method != http.MethodPost && (e.Status == http.StatusBadGateway ||
		e.Status == http.StatusServiceUnavailable || e.Status == http.StatusGatewayTimeout):
		// Not for POST: a create that failed upstream may still have happened,
		// and the re-send would then see 409 "already exists".
		wait = backoff
	default:
		return 0, false
	}
	if wait > c.MaxWait {
		wait = c.MaxWait
	}
	return wait, true
}
