// Package hub is a minimal client for the Hugging Face Hub HTTP API: the five
// calls a repo resource and a whoami data source need, nothing else.
//
// Endpoints (from huggingface_hub hf_api.py and https://huggingface.co/.well-known/openapi.json):
//
//	POST   /api/repos/create                      {"name","organization","type","visibility"[,"sdk"]}
//	POST   /api/repos/move                        {"fromRepo","toRepo","type"}
//	DELETE /api/repos/delete                      {"name","organization","type"}
//	PUT    /api/{type}s/{namespace}/{repo}/settings {"visibility","gated","discussionsDisabled"}
//	GET    /api/{type}s/{namespace}/{repo}?expand[]=private&expand[]=gated
//	GET    /api/whoami-v2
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
	"strings"
	"sync"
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
	if err := checkRepo(r.Type, r.Org, r.Name); err != nil {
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
	if err := checkRepo(typ, org, name); err != nil {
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
