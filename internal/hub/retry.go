package hub

// Retries ported from huggingface_hub's http_backoff (utils/_http.py,
// Apache-2.0), plus create_repo's own retry of the create race:
//
//   - Statuses 408, 429, 500, 502, 503 and 504 are retried, at most
//     Retries times (5) after the first attempt.
//   - The wait is the Hub's: a 429 whose RateLimit header says r=0 waits
//     its t seconds, else a Retry-After of N seconds waits N; both plus one
//     second "to avoid rounding issues".
//   - Otherwise the wait starts at 1 s and doubles, capped at 8 s.
//   - Timeouts and network errors are retried like the statuses.
//
// One deliberate difference: a POST (create, move) is not re-sent after a
// 408, a 5xx or a network error. The Hub may have acted on it anyway, and
// the re-send would then fail as a name clash or a missing source repo.
// A 429 and create's 409 "another conflicting operation is in progress" are
// refusals, so those POSTs are re-sent.

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

var retryStatuses = map[int]bool{408: true, 429: true, 500: true, 502: true, 503: true, 504: true}

// retryPolicy is one call's backoff state.
type retryPolicy struct {
	c     *Client
	tries int           // attempts made so far
	sleep time.Duration // the next exponential wait
}

func (c *Client) newRetryPolicy() *retryPolicy {
	return &retryPolicy{c: c, sleep: c.BaseWait}
}

// next decides whether to re-send after a failed attempt (an error answer
// or a transport error) and how long to wait first.
func (p *retryPolicy) next(ctx context.Context, method string, resp *http.Response, apiErr *APIError, netErr error) (time.Duration, bool) {
	p.tries++
	if ctx.Err() != nil || p.tries > p.c.Retries {
		return 0, false
	}
	idempotent := method != http.MethodPost
	hubWait := -1 // seconds the Hub asked for; -1 for none
	switch {
	case netErr != nil:
		// http_backoff's retry_on_exceptions: timeouts, network and protocol
		// errors. A cancelled context was caught above.
		if !idempotent {
			return 0, false
		}
	case apiErr.Status == http.StatusConflict && strings.Contains(apiErr.ServerMessage, conflictingOp):
		// create_repo's race: the create was refused, re-send it.
	case apiErr.Status == http.StatusTooManyRequests:
		if rl := apiErr.RateLimit; rl != nil && rl.Remaining == 0 {
			hubWait = rl.ResetSeconds
		} else {
			hubWait = retryAfter(resp.Header)
		}
	case retryStatuses[apiErr.Status] && idempotent:
		hubWait = retryAfter(resp.Header)
	default:
		return 0, false
	}
	wait := p.sleep
	if hubWait >= 0 {
		wait = time.Duration(hubWait+1) * time.Second
		if wait > p.c.MaxRateLimitWait {
			wait = p.c.MaxRateLimitWait
		}
	}
	p.sleep = min(p.c.MaxWait, p.sleep*2)
	return wait, true
}

// retryAfter reads a Retry-After of delay-seconds; an HTTP-date is not
// supported (as in _parse_retry_after). -1 when absent or unreadable.
func retryAfter(h http.Header) int {
	v := strings.TrimSpace(h.Get("Retry-After"))
	if n, err := strconv.Atoi(v); err == nil && n >= 0 {
		return n
	}
	return -1
}

func (p *retryPolicy) describe(method, u string, apiErr *APIError, netErr error, wait time.Duration) string {
	why := fmt.Sprint(netErr)
	if apiErr != nil {
		why = fmt.Sprintf("HTTP %d", apiErr.Status)
	}
	return fmt.Sprintf("%s %s: %s; retrying in %s [retry %d/%d]", method, u, why, wait, p.tries, p.c.Retries)
}
