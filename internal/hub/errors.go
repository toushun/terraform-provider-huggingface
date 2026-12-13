package hub

// Error handling ported from huggingface_hub (Apache-2.0):
// utils/_http.py hf_raise_for_status and _format, errors.py. The Hub
// explains a failure in three places, all of which are kept:
//
//   - X-Error-Code: a machine-readable reason (RepoNotFound, GatedRepo, ...)
//   - X-Error-Message: a human-readable reason
//   - the JSON body: {"error": "..."}, {"error": [...]},
//     {"error": "...", "error_description": "..."} or {"errors": [{"message": "..."}]}
//
// and a request ID (X-Request-Id, else X-Amzn-Trace-Id, else X-Amz-Cf-Id)
// for support requests.

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
)

// Kind is what hf_raise_for_status would have raised.
type Kind int

const (
	// KindOther is a plain HfHubHTTPError.
	KindOther Kind = iota
	// KindRepoNotFound is RepositoryNotFoundError: X-Error-Code RepoNotFound,
	// or a 401 on /api/{models,datasets,spaces}/... that is not a rejected
	// token. The Hub answers 401 to anonymous callers for repos that are
	// missing, private or gated, so the three cannot be told apart.
	KindRepoNotFound
	// KindGatedRepo is GatedRepoError: X-Error-Code GatedRepo.
	KindGatedRepo
	// KindDisabledRepo is DisabledRepoError: the author disabled the repo.
	KindDisabledRepo
	// KindBadRequest is BadRequestError: any other 400.
	KindBadRequest
	// KindForbidden is a 403 that is neither gated nor disabled.
	KindForbidden
	// KindRateLimited is a 429.
	KindRateLimited
)

// The X-Error-Message the Hub sends when the token itself is rejected. A 401
// with this message is about the token, never about a repo.
const invalidCredentials = "Invalid credentials in Authorization header"

// The X-Error-Message of DisabledRepoError.
const disabledMessage = "Access to this resource is disabled."

// The create-repo race that huggingface_hub's create_repo retries on.
const conflictingOp = "Cannot create repo: another conflicting operation is in progress"

// repoAPIPath is REPO_API_REGEX's /api/{type}s/{repo_id} branch. Kernels are
// not a type this provider manages.
var repoAPIPath = regexp.MustCompile(`^/api/(models|datasets|spaces)/.+`)

// APIError is any non-2xx answer from the Hub.
type APIError struct {
	Method string
	URL    string // the request URL, without credentials (the token is a header)
	Path   string // the request path, for classification
	Status int
	Kind   Kind
	// Code is X-Error-Code, e.g. RepoNotFound; empty when not sent.
	Code string
	// ServerMessage is every distinct message the Hub gave (header first,
	// then body), one per line.
	ServerMessage string
	RequestID     string
	// RateLimit is set when a 429 came with RateLimit headers.
	RateLimit *RateLimit
	// Note is the caller's addition (append_to_message in the library).
	Note string
}

func (e *APIError) Error() string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s %s: HTTP %d", e.Method, e.URL, e.Status)
	if e.Code != "" {
		fmt.Fprintf(&b, " (%s)", e.Code)
	}
	if e.RequestID != "" {
		fmt.Fprintf(&b, " (Request ID: %s)", e.RequestID)
	}
	if hint := e.hint(); hint != "" {
		b.WriteString("\n\n" + hint)
	}
	if e.ServerMessage != "" && !strings.Contains(strings.ToLower(e.hint()), strings.ToLower(e.ServerMessage)) {
		b.WriteString("\n\n" + e.ServerMessage)
	}
	if e.Note != "" {
		b.WriteString("\n" + e.Note)
	}
	return b.String()
}

// hint is the explanation hf_raise_for_status adds for each kind.
func (e *APIError) hint() string {
	switch e.Kind {
	case KindRepoNotFound:
		return "Repository not found. Make sure the organization, name and type are correct.\n" +
			"If the repo is private or gated, make sure the token has the required permissions."
	case KindGatedRepo:
		return "Cannot access gated repo: the token's user is not on its authorized list."
	case KindDisabledRepo:
		return "Cannot access repository: " + disabledMessage
	case KindForbidden:
		return "Forbidden. Make sure the token has the correct permissions."
	case KindBadRequest:
		return "Bad request:"
	case KindRateLimited:
		if rl := e.RateLimit; rl != nil && rl.Remaining == 0 {
			s := fmt.Sprintf("Too Many Requests: you have reached your %q rate limit.\nRetry after %d seconds", rl.Resource, rl.ResetSeconds)
			if rl.Limit > 0 && rl.WindowSeconds > 0 {
				s += fmt.Sprintf(" (%d/%d requests remaining in current %ds window)", rl.Remaining, rl.Limit, rl.WindowSeconds)
			}
			return s + "."
		}
		return "Too Many Requests."
	}
	return ""
}

func kindOf(err error) Kind {
	var e *APIError
	if errors.As(err, &e) {
		return e.Kind
	}
	return KindOther
}

// IsNotFound reports RepositoryNotFoundError. Unlike huggingface_hub, a
// gated repo is not counted: a gated repo exists, and a caller that drops
// missing repos from its state must not drop it.
func IsNotFound(err error) bool { return kindOf(err) == KindRepoNotFound }

// IsForbidden reports a 403 that is about permissions.
func IsForbidden(err error) bool { return kindOf(err) == KindForbidden }

// IsConflict: 409 from repos/create or repos/move means the target name is
// taken. The create race ("another conflicting operation is in progress")
// is also a 409 but is not a name clash.
func IsConflict(err error) bool {
	var e *APIError
	return errors.As(err, &e) && e.Status == http.StatusConflict && !strings.Contains(e.ServerMessage, conflictingOp)
}

// newAPIError reads a failed response the way hf_raise_for_status does.
func newAPIError(req *http.Request, resp *http.Response, body []byte) *APIError {
	u := *req.URL
	u.User = nil
	e := &APIError{
		Method: req.Method, URL: u.String(), Path: req.URL.Path, Status: resp.StatusCode,
		Code:          resp.Header.Get("X-Error-Code"),
		ServerMessage: serverMessage(resp, body),
		RateLimit:     parseRateLimit(resp.Header),
	}
	for _, h := range []string{"X-Request-Id", "X-Amzn-Trace-Id", "X-Amz-Cf-Id"} {
		if v := resp.Header.Get(h); v != "" {
			e.RequestID = v
			break
		}
	}
	msg := resp.Header.Get("X-Error-Message")
	switch {
	case e.Code == "GatedRepo":
		e.Kind = KindGatedRepo
	case msg == disabledMessage:
		e.Kind = KindDisabledRepo
	case e.Code == "RepoNotFound" ||
		(e.Status == http.StatusUnauthorized && msg != invalidCredentials && repoAPIPath.MatchString(e.Path)):
		e.Kind = KindRepoNotFound
	case e.Status == http.StatusBadRequest:
		e.Kind = KindBadRequest
	case e.Status == http.StatusForbidden:
		e.Kind = KindForbidden
	case e.Status == http.StatusTooManyRequests:
		e.Kind = KindRateLimited
	}
	return e
}

// serverMessage is _format's server_errors: the X-Error-Message header, then
// whatever the JSON body says, trimmed and de-duplicated in order. A body that
// is not JSON is used as-is unless it is HTML.
func serverMessage(resp *http.Response, body []byte) string {
	var msgs []string
	if h := resp.Header.Get("X-Error-Message"); h != "" {
		msgs = append(msgs, h)
	}
	var data struct {
		Error            json.RawMessage `json:"error"`
		ErrorDescription *string         `json:"error_description"`
		Errors           []struct {
			Message *string `json:"message"`
		} `json:"errors"`
	}
	if err := json.Unmarshal(body, &data); err != nil {
		if len(body) > 0 && !strings.Contains(strings.ToLower(resp.Header.Get("Content-Type")), "html") {
			msgs = append(msgs, string(body))
		}
	} else {
		hasError := len(data.Error) > 0 && string(data.Error) != "null"
		one := string(data.Error) // a non-string error is shown as its JSON
		json.Unmarshal(data.Error, &one)
		var many []string
		switch {
		case hasError && json.Unmarshal(data.Error, &many) == nil:
			msgs = append(msgs, many...)
		case hasError && data.ErrorDescription != nil:
			msgs = append(msgs, one+": "+*data.ErrorDescription) // OAuth style
		case hasError:
			msgs = append(msgs, one)
		case data.ErrorDescription != nil:
			msgs = append(msgs, *data.ErrorDescription)
		}
		for _, x := range data.Errors {
			if x.Message != nil {
				msgs = append(msgs, *x.Message)
			}
		}
	}
	seen := map[string]bool{}
	var out []string
	for _, m := range msgs {
		m = strings.TrimSpace(m)
		if m != "" && !seen[m] {
			seen[m] = true
			out = append(out, m)
		}
	}
	return strings.Join(out, "\n")
}

// RateLimit is the Hub's RateLimit / RateLimit-Policy headers (IETF
// draft-ietf-httpapi-ratelimit-headers-09), as parse_ratelimit_headers reads
// them: `"api";r=0;t=55` and `"fixed window";"api";q=500;w=300`.
type RateLimit struct {
	Resource      string
	Remaining     int
	ResetSeconds  int
	Limit         int // 0 when no policy header
	WindowSeconds int // 0 when no policy header
}

var (
	rateLimitRe       = regexp.MustCompile(`"(\w+)"\s*;\s*r\s*=\s*(\d+)\s*;\s*t\s*=\s*(\d+)`)
	rateLimitPolicyRe = regexp.MustCompile(`q\s*=\s*(\d+).*?w\s*=\s*(\d+)`)
)

func parseRateLimit(h http.Header) *RateLimit {
	m := rateLimitRe.FindStringSubmatch(h.Get("RateLimit"))
	if m == nil {
		return nil
	}
	rl := &RateLimit{Resource: m[1]}
	rl.Remaining, _ = strconv.Atoi(m[2])
	rl.ResetSeconds, _ = strconv.Atoi(m[3])
	if p := rateLimitPolicyRe.FindStringSubmatch(h.Get("RateLimit-Policy")); p != nil {
		rl.Limit, _ = strconv.Atoi(p[1])
		rl.WindowSeconds, _ = strconv.Atoi(p[2])
	}
	return rl
}
