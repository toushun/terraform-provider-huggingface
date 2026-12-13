// Package hub is a minimal client for the Hugging Face Hub HTTP API: the
// calls a repo resource and the whoami and organization data sources need,
// nothing else.
//
// Endpoints (from huggingface_hub hf_api.py and https://huggingface.co/.well-known/openapi.json):
//
//	POST   /api/repos/create                      {"name","organization","type","visibility"[,"sdk"]}
//	POST   /api/repos/move                        {"fromRepo","toRepo","type"}
//	DELETE /api/repos/delete                      {"name","organization","type"}
//	PUT    /api/{type}s/{namespace}/{repo}/settings {"visibility","gated","discussionsDisabled"}
//	GET    /api/{models,datasets}/{namespace}/{repo}?expand[]=private&expand[]=gated
//	GET    /api/spaces/{namespace}/{repo}?expand[]=visibility&expand[]=sdk
//
// The request bodies carry the fields huggingface_hub's create_repo,
// delete_repo, update_repo_settings and move_repo send, except
// discussionsDisabled, which the library does not send but the Hub's
// OpenAPI spec lists for the settings call. testdata/huggingface_hub holds
// the library source they were ported from; ported_test.go fails when it
// and this client disagree.
//
//	GET    /api/whoami-v2
//	GET    /api/organizations/{name}/overview
//
// Auth is "Authorization: Bearer <token>". Errors are read as huggingface_hub
// reads them; see errors.go.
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
	"slices"
	"strings"
	"sync"
	"time"
)

// Repo is the slice of a Hub repo that the provider manages.
type Repo struct {
	Type string // model, dataset, space
	Org  string
	Name string
	// Visibility is public or private; spaces can also be protected
	// (the app is public, the files are not).
	Visibility string
	Gated      string // off, auto, manual (the API says false, "auto", "manual")
	SpaceSDK   string // spaces only
}

// Settings is a partial update; nil fields are left alone.
type Settings struct {
	Visibility          *string // public, private, protected (spaces only)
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

type Client struct {
	BaseURL   string // https://huggingface.co
	Token     string
	UserAgent string
	HTTP      *http.Client
	// Retries bounds how many times one call is re-sent; see retry.go.
	Retries int
	// BaseWait is the first exponential wait; it doubles up to MaxWait.
	BaseWait, MaxWait time.Duration
	// MaxRateLimitWait caps a wait the Hub asks for (RateLimit or
	// Retry-After). Its rate-limit window is 300 s.
	MaxRateLimitWait time.Duration
	// Sleep is swapped out by tests.
	Sleep func(context.Context, time.Duration) error
	// Warn receives what huggingface_hub logs as warnings: the Hub's
	// X-HF-Warning messages, the first one per topic only, and retries.
	Warn func(ctx context.Context, msg string)

	warnMu     sync.Mutex
	warnTopics map[string]bool
}

func New(baseURL, token, userAgent string) *Client {
	return &Client{
		BaseURL:   strings.TrimRight(baseURL, "/"),
		Token:     token,
		UserAgent: userAgent,
		HTTP:      &http.Client{Timeout: 60 * time.Second},
		// http_backoff's defaults.
		Retries:          5,
		BaseWait:         time.Second,
		MaxWait:          8 * time.Second,
		MaxRateLimitWait: 301 * time.Second,
		Sleep:            sleepCtx,
	}
}

// warn passes on "X-HF-Warning: topic; message" headers once per topic.
func (c *Client) warn(ctx context.Context, headers []string) {
	if c.Warn == nil {
		return
	}
	for _, h := range headers {
		topic, msg, ok := strings.Cut(h, ";")
		if !ok {
			topic, msg = "", h
		}
		topic, msg = strings.TrimSpace(topic), strings.TrimSpace(msg)
		c.warnMu.Lock()
		seen := c.warnTopics[topic]
		if !seen && msg != "" {
			if c.warnTopics == nil {
				c.warnTopics = map[string]bool{}
			}
			c.warnTopics[topic] = true
		}
		c.warnMu.Unlock()
		if !seen && msg != "" {
			c.Warn(ctx, msg)
		}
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

// The values huggingface_hub accepts (constants.py REPO_TYPES without
// kernels, SPACES_SDK_TYPES, hf_api.py RepoVisibility_T).
var (
	RepoTypes    = []string{"model", "dataset", "space"}
	SpaceSDKs    = []string{"gradio", "streamlit", "docker", "static"}
	Visibilities = []string{"public", "private", "protected"}
)

func checkType(t string) error {
	if !slices.Contains(RepoTypes, t) {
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
	if err := checkRepo(r.Type, r.Org, r.Name); err != nil {
		return err
	}
	if err := checkVisibility(r.Type, r.Visibility); err != nil {
		return err
	}
	body := map[string]any{
		"name":         r.Name,
		"organization": r.Org,
		"type":         r.Type,
		"visibility":   r.Visibility,
	}
	if r.Type == "space" {
		if !slices.Contains(SpaceSDKs, r.SpaceSDK) {
			return fmt.Errorf("Invalid space_sdk %q. Please choose one of %q.", r.SpaceSDK, SpaceSDKs)
		}
		body["sdk"] = r.SpaceSDK
	}
	return c.do(ctx, http.MethodPost, "/api/repos/create", nil, body, nil)
}

// DeleteRepo sends DELETE /api/repos/delete with a JSON body. Irreversible.
func (c *Client) DeleteRepo(ctx context.Context, typ, org, name string) error {
	if err := checkRepo(typ, org, name); err != nil {
		return err
	}
	body := map[string]any{"name": name, "organization": org, "type": typ}
	return c.do(ctx, http.MethodDelete, "/api/repos/delete", nil, body, nil)
}

// MoveRepo sends POST /api/repos/move: a rename, a transfer to another
// namespace, or both. The Hub redirects the old name to the new one until
// the old name is used again. The type cannot change.
func (c *Client) MoveRepo(ctx context.Context, typ, fromOrg, fromName, toOrg, toName string) error {
	if err := checkRepo(typ, fromOrg, fromName); err != nil {
		return err
	}
	if err := checkRepo(typ, toOrg, toName); err != nil {
		return err
	}
	body := map[string]any{"fromRepo": fromOrg + "/" + fromName, "toRepo": toOrg + "/" + toName, "type": typ}
	err := c.do(ctx, http.MethodPost, "/api/repos/move", nil, body, nil)
	var e *APIError
	if errors.As(err, &e) {
		e.Note = "For additional documentation please see https://hf.co/docs/hub/repositories-settings#renaming-or-transferring-a-repo."
	}
	return err
}

// UpdateSettings sends PUT /api/{type}s/{org}/{name}/settings with only the
// fields that are set. An empty update sends nothing.
func (c *Client) UpdateSettings(ctx context.Context, typ, org, name string, s Settings) error {
	if err := checkRepo(typ, org, name); err != nil {
		return err
	}
	body := map[string]any{}
	if s.Visibility != nil {
		if err := checkVisibility(typ, *s.Visibility); err != nil {
			return err
		}
		body["visibility"] = *s.Visibility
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
	if err := checkRepo(typ, org, name); err != nil {
		return Repo{}, err
	}
	// Only spaces have a "visibility" expand option (they can be protected);
	// only models and datasets have "gated".
	q := url.Values{"expand[]": {"private", "gated"}}
	if typ == "space" {
		q = url.Values{"expand[]": {"visibility", "sdk"}}
	}
	var out struct {
		ID         string          `json:"id"`
		Private    bool            `json:"private"`
		Visibility string          `json:"visibility"`
		Gated      json.RawMessage `json:"gated"`
		SDK        string          `json:"sdk"`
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
	vis := out.Visibility
	if typ != "space" {
		vis = "public"
		if out.Private {
			vis = "private"
		}
	}
	return Repo{Type: typ, Org: gotOrg, Name: gotName, Visibility: vis, Gated: gated, SpaceSDK: out.SDK}, nil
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

// Organization is huggingface_hub's Organization: an organization's public
// overview.
type Organization struct {
	Name         string
	Fullname     string
	Details      string
	AvatarURL    string
	Verified     bool
	Plan         string
	NumUsers     int64
	NumModels    int64
	NumDatasets  int64
	NumSpaces    int64
	NumFollowers int64
	NumPapers    int64
}

// GetOrganization sends GET /api/organizations/{name}/overview, as
// get_organization_overview does. The Hub answers a plain 404 (no
// X-Error-Code) for a name that is no organization, a user's included;
// that error says so.
func (c *Client) GetOrganization(ctx context.Context, name string) (Organization, error) {
	if err := ValidateNamespace(name); err != nil {
		return Organization{}, err
	}
	var out struct {
		Name         string `json:"name"`
		Fullname     string `json:"fullname"`
		Details      string `json:"details"`
		AvatarURL    string `json:"avatarUrl"`
		Verified     bool   `json:"isVerified"`
		Plan         string `json:"plan"`
		NumUsers     int64  `json:"numUsers"`
		NumModels    int64  `json:"numModels"`
		NumDatasets  int64  `json:"numDatasets"`
		NumSpaces    int64  `json:"numSpaces"`
		NumFollowers int64  `json:"numFollowers"`
		NumPapers    int64  `json:"numPapers"`
	}
	err := c.do(ctx, http.MethodGet, "/api/organizations/"+url.PathEscape(name)+"/overview", nil, nil, &out)
	var e *APIError
	if errors.As(err, &e) && e.Status == http.StatusNotFound {
		e.Note = fmt.Sprintf("No organization is named %q (a user's name is not one).", name)
	}
	if err != nil {
		return Organization{}, err
	}
	return Organization(out), nil
}

// checkVisibility is _resolve_repo_visibility's check.
func checkVisibility(typ, v string) error {
	switch {
	case v == "protected" && typ != "space":
		return fmt.Errorf("Only Spaces can be 'protected'. Please set visibility to 'public' or 'private'.")
	case !slices.Contains(Visibilities, v):
		return fmt.Errorf("visibility %q: want public, private or protected", v)
	}
	return nil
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
	retry := c.newRetryPolicy()
	for {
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
		var apiErr *APIError
		resp, netErr := c.HTTP.Do(req)
		if netErr == nil {
			body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
			resp.Body.Close()
			if err != nil {
				return err
			}
			c.warn(ctx, resp.Header.Values("X-HF-Warning"))
			if resp.StatusCode/100 == 2 {
				if out == nil || len(body) == 0 {
					return nil
				}
				if err := json.Unmarshal(body, out); err != nil {
					return fmt.Errorf("%s %s: decoding response: %w", method, path, err)
				}
				return nil
			}
			apiErr = newAPIError(req, resp, body)
		}
		wait, again := retry.next(ctx, method, resp, apiErr, netErr)
		if !again {
			if netErr != nil {
				return netErr
			}
			return apiErr
		}
		if c.Warn != nil {
			c.Warn(ctx, retry.describe(method, u, apiErr, netErr, wait))
		}
		if err := c.Sleep(ctx, wait); err != nil {
			return err
		}
	}
}
