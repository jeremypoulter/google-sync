// Package retry is an http.RoundTripper that waits and retries when Google
// says to slow down or has a passing server error.
//
// It retries:
//   - 429 Too Many Requests,
//   - 403 with reason rateLimitExceeded or userRateLimitExceeded (Google's
//     per-user and per-project rate limits),
//   - 500, 502, 503 and 504,
//   - network errors, for GET and HEAD only, since a POST (a Gmail import, a
//     Drive copy) may have succeeded before the connection dropped; the
//     callers' duplicate guards handle that case on the next run.
//
// It honours Retry-After, otherwise backs off exponentially with full
// jitter. It does not retry daily quota errors (dailyLimitExceeded,
// quotaExceeded), which would only fail again until the quota resets;
// callers detect those with IsDailyQuota so a run can stop with a clear
// message.
package retry

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"math/rand/v2"
	"net/http"
	"strconv"
	"time"

	"google.golang.org/api/googleapi"
)

// Transport retries requests on rate-limit and transient errors.
type Transport struct {
	// Base does the requests; nil means http.DefaultTransport.
	Base http.RoundTripper
	// MaxAttempts is the total number of tries (default 8).
	MaxAttempts int
	// Initial and Max bound the backoff (defaults 1s and 64s).
	Initial, Max time.Duration
	// OnWait, if set, is told before each wait, so a UI can show that the
	// run is waiting rather than stuck.
	OnWait func(Wait)
	// Sleep waits or returns early when ctx is done; tests replace it.
	Sleep func(ctx context.Context, d time.Duration) error
	// Rand returns a float in [0,1) for jitter; tests replace it.
	Rand func() float64
}

// Wait describes a pause before a retry.
type Wait struct {
	Attempt int           // the attempt that just failed, from 1
	Delay   time.Duration // how long until the next attempt
	Reason  string        // e.g. "429 rateLimitExceeded" or the network error
	URL     string
}

const (
	reasonRate     = "rateLimitExceeded"
	reasonUserRate = "userRateLimitExceeded"
)

// dailyReasons are 403/429 reasons that will not clear by waiting minutes.
var dailyReasons = map[string]bool{
	"dailyLimitExceeded":      true,
	"dailyLimitExceededUnreg": true,
	"quotaExceeded":           true,
	"storageQuotaExceeded":    true,
}

// storageReasons mean the account is out of storage space.
var storageReasons = map[string]bool{
	"storageQuotaExceeded": true,
	"quotaExceeded":        false,
}

func (t *Transport) base() http.RoundTripper {
	if t.Base != nil {
		return t.Base
	}
	return http.DefaultTransport
}

// RoundTrip implements http.RoundTripper.
func (t *Transport) RoundTrip(req *http.Request) (*http.Response, error) {
	maxAttempts := t.MaxAttempts
	if maxAttempts <= 0 {
		maxAttempts = 8
	}
	// A body we cannot replay means we cannot retry.
	replayable := req.Body == nil || req.Body == http.NoBody || req.GetBody != nil
	idempotent := req.Method == http.MethodGet || req.Method == http.MethodHead

	for attempt := 1; ; attempt++ {
		r := req
		if attempt > 1 && req.GetBody != nil {
			body, err := req.GetBody()
			if err != nil {
				return nil, err
			}
			r = req.Clone(req.Context())
			r.Body = body
		}
		resp, err := t.base().RoundTrip(r)

		var reason string
		var after time.Duration
		switch {
		case err != nil:
			if !idempotent || req.Context().Err() != nil {
				return nil, err
			}
			reason = err.Error()
		default:
			reason, after = classify(resp)
			if reason == "" {
				return resp, nil
			}
		}
		if attempt >= maxAttempts || !replayable {
			return resp, err
		}
		if resp != nil {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
			_ = resp.Body.Close()
		}
		delay := t.backoff(attempt)
		if after > delay {
			delay = after
		}
		if t.OnWait != nil {
			t.OnWait(Wait{Attempt: attempt, Delay: delay, Reason: reason, URL: req.URL.Redacted()})
		}
		if err := t.sleep(req.Context(), delay); err != nil {
			return nil, err
		}
	}
}

// classify says whether a response should be retried, and why. It may read
// and restore the body of a 403 to find the reason.
func classify(resp *http.Response) (reason string, retryAfter time.Duration) {
	retryAfter = parseRetryAfter(resp.Header.Get("Retry-After"))
	switch resp.StatusCode {
	case http.StatusTooManyRequests:
		r := peekReason(resp)
		if dailyReasons[r] {
			return "", 0
		}
		return "429 " + r, retryAfter
	case http.StatusForbidden:
		r := peekReason(resp)
		if r == reasonRate || r == reasonUserRate {
			return "403 " + r, retryAfter
		}
		return "", 0
	case http.StatusInternalServerError, http.StatusBadGateway,
		http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return strconv.Itoa(resp.StatusCode), retryAfter
	}
	return "", 0
}

// peekReason reads the first error reason from a Google JSON error body
// and puts the body back so the client library can still parse it.
func peekReason(resp *http.Response) string {
	if resp.Body == nil {
		return ""
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	_ = resp.Body.Close()
	resp.Body = io.NopCloser(bytes.NewReader(b))
	if err != nil {
		return ""
	}
	var e struct {
		Error struct {
			Errors []struct {
				Reason string `json:"reason"`
			} `json:"errors"`
			Status  string `json:"status"`
			Details []struct {
				Reason string `json:"reason"`
			} `json:"details"`
		} `json:"error"`
	}
	if json.Unmarshal(b, &e) != nil {
		return ""
	}
	for _, x := range e.Error.Errors {
		if x.Reason != "" {
			return x.Reason
		}
	}
	for _, x := range e.Error.Details {
		if x.Reason != "" {
			return x.Reason
		}
	}
	return e.Error.Status
}

func parseRetryAfter(v string) time.Duration {
	if v == "" {
		return 0
	}
	if s, err := strconv.Atoi(v); err == nil && s >= 0 {
		return time.Duration(s) * time.Second
	}
	if t, err := http.ParseTime(v); err == nil {
		if d := time.Until(t); d > 0 {
			return d
		}
	}
	return 0
}

func (t *Transport) backoff(attempt int) time.Duration {
	initial, maxDelay := t.Initial, t.Max
	if initial <= 0 {
		initial = time.Second
	}
	if maxDelay <= 0 {
		maxDelay = 64 * time.Second
	}
	ceiling := initial << (attempt - 1)
	if ceiling > maxDelay || ceiling <= 0 {
		ceiling = maxDelay
	}
	rnd := t.Rand
	if rnd == nil {
		rnd = rand.Float64
	}
	// Full jitter, but never less than half the step, so retries do spread
	// out rather than hammering immediately.
	return ceiling/2 + time.Duration(rnd()*float64(ceiling/2))
}

func (t *Transport) sleep(ctx context.Context, d time.Duration) error {
	if t.Sleep != nil {
		return t.Sleep(ctx, d)
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// IsStorageFull reports whether err says the account has run out of
// storage space. IsDailyQuota is also true for these, since waiting does
// not help, but the advice differs: free up space or buy more.
func IsStorageFull(err error) bool {
	var gerr *googleapi.Error
	if !errors.As(err, &gerr) {
		return false
	}
	for _, e := range gerr.Errors {
		if storageReasons[e.Reason] {
			return true
		}
	}
	return false
}

// IsDailyQuota reports whether err is a Google API error for a daily quota
// or storage limit, which waiting a few minutes will not fix. A run that
// gets one should stop and say when to try again, not fail item by item.
func IsDailyQuota(err error) bool {
	var gerr *googleapi.Error
	if !errors.As(err, &gerr) {
		return false
	}
	for _, e := range gerr.Errors {
		if dailyReasons[e.Reason] {
			return true
		}
	}
	return false
}
