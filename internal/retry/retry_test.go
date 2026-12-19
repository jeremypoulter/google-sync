package retry

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/api/googleapi"
)

// server answers with the given statuses/bodies in turn, then 200 "ok".
func server(t *testing.T, replies ...func(w http.ResponseWriter)) (*httptest.Server, *atomic.Int32, *[]string) {
	t.Helper()
	var n atomic.Int32
	var bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		bodies = append(bodies, string(b))
		i := int(n.Add(1)) - 1
		if i < len(replies) {
			replies[i](w)
			return
		}
		_, _ = io.WriteString(w, "ok")
	}))
	t.Cleanup(srv.Close)
	return srv, &n, &bodies
}

func status(code int, reason string) func(http.ResponseWriter) {
	return func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_, _ = io.WriteString(w, `{"error":{"code":`+itoa(code)+`,"message":"x","errors":[{"reason":"`+reason+`"}]}}`)
	}
}

func itoa(i int) string { return strconv.Itoa(i) }

type recorder struct {
	waits  []Wait
	sleeps []time.Duration
}

func (r *recorder) transport() *Transport {
	return &Transport{
		OnWait: func(w Wait) { r.waits = append(r.waits, w) },
		Sleep: func(_ context.Context, d time.Duration) error {
			r.sleeps = append(r.sleeps, d)
			return nil
		},
		Rand: func() float64 { return 0 },
	}
}

func get(t *testing.T, tr *Transport, url string) (*http.Response, string) {
	t.Helper()
	resp, err := (&http.Client{Transport: tr}).Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return resp, string(b)
}

func TestRetriesRateLimitsAndServerErrors(t *testing.T) {
	for _, tc := range []struct {
		name  string
		reply func(http.ResponseWriter)
	}{
		{"429", status(429, "rateLimitExceeded")},
		{"403 userRateLimitExceeded", status(403, "userRateLimitExceeded")},
		{"403 rateLimitExceeded", status(403, "rateLimitExceeded")},
		{"500", status(500, "backendError")},
		{"503", status(503, "")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, n, _ := server(t, tc.reply, tc.reply)
			var rec recorder
			resp, body := get(t, rec.transport(), srv.URL)
			if resp.StatusCode != 200 || body != "ok" || n.Load() != 3 {
				t.Fatalf("status %d body %q calls %d", resp.StatusCode, body, n.Load())
			}
			if len(rec.waits) != 2 || rec.waits[0].Attempt != 1 || rec.waits[1].Attempt != 2 {
				t.Fatalf("waits %+v", rec.waits)
			}
			// Exponential: 1s then 2s steps, at least half of each.
			if rec.sleeps[0] != 500*time.Millisecond || rec.sleeps[1] != time.Second {
				t.Fatalf("sleeps %v", rec.sleeps)
			}
		})
	}
}

func TestDoesNotRetryOtherErrors(t *testing.T) {
	for _, tc := range []struct {
		name  string
		reply func(http.ResponseWriter)
		code  int
	}{
		{"403 forbidden", status(403, "insufficientPermissions"), 403},
		{"403 daily limit", status(403, "dailyLimitExceeded"), 403},
		{"429 quota exceeded", status(429, "quotaExceeded"), 429},
		{"404", status(404, "notFound"), 404},
		{"400", status(400, "invalid"), 400},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, n, _ := server(t, tc.reply)
			var rec recorder
			resp, body := get(t, rec.transport(), srv.URL)
			if resp.StatusCode != tc.code || n.Load() != 1 || len(rec.waits) != 0 {
				t.Fatalf("status %d calls %d waits %d", resp.StatusCode, n.Load(), len(rec.waits))
			}
			// The body is still readable by the client library.
			if !strings.Contains(body, `"reason"`) {
				t.Fatalf("body lost: %q", body)
			}
		})
	}
}

func TestDailyQuotaIsDetectable(t *testing.T) {
	srv, _, _ := server(t, status(403, "dailyLimitExceeded"))
	var rec recorder
	resp, err := (&http.Client{Transport: rec.transport()}).Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	apiErr := googleapi.CheckResponse(resp)
	if !IsDailyQuota(apiErr) {
		t.Fatalf("IsDailyQuota(%v) = false", apiErr)
	}
	if IsStorageFull(apiErr) {
		t.Fatal("daily limit is not storage full")
	}
	full := &googleapi.Error{Code: 403, Errors: []googleapi.ErrorItem{{Reason: "storageQuotaExceeded"}}}
	if !IsStorageFull(full) || !IsDailyQuota(full) {
		t.Fatal("storageQuotaExceeded should be storage full and not retried")
	}
	if IsDailyQuota(errors.New("x")) {
		t.Fatal("plain error is not a quota error")
	}
}

func TestGivesUpAfterMaxAttempts(t *testing.T) {
	r := status(503, "")
	srv, n, _ := server(t, r, r, r, r, r)
	var rec recorder
	tr := rec.transport()
	tr.MaxAttempts = 3
	resp, _ := get(t, tr, srv.URL)
	if resp.StatusCode != 503 || n.Load() != 3 || len(rec.waits) != 2 {
		t.Fatalf("status %d calls %d waits %d", resp.StatusCode, n.Load(), len(rec.waits))
	}
}

func TestHonoursRetryAfterAndCapsBackoff(t *testing.T) {
	srv, _, _ := server(t, func(w http.ResponseWriter) {
		w.Header().Set("Retry-After", "30")
		w.WriteHeader(429)
	})
	var rec recorder
	get(t, rec.transport(), srv.URL)
	if rec.sleeps[0] != 30*time.Second {
		t.Fatalf("sleep %v, want 30s", rec.sleeps[0])
	}

	tr := &Transport{Rand: func() float64 { return 0.999 }}
	if d := tr.backoff(30); d > 64*time.Second || d < 32*time.Second {
		t.Fatalf("backoff(30) = %v, want within [32s, 64s]", d)
	}
}

func TestReplaysPostBody(t *testing.T) {
	srv, n, bodies := server(t, status(429, "rateLimitExceeded"))
	var rec recorder
	resp, err := (&http.Client{Transport: rec.transport()}).Post(srv.URL, "text/plain", strings.NewReader("payload"))
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if n.Load() != 2 || (*bodies)[0] != "payload" || (*bodies)[1] != "payload" {
		t.Fatalf("calls %d bodies %q", n.Load(), *bodies)
	}
}

type failingRT struct{ n int }

func (f *failingRT) RoundTrip(*http.Request) (*http.Response, error) {
	f.n++
	return nil, errors.New("connection reset")
}

func TestNetworkErrorsRetriedOnlyForGet(t *testing.T) {
	var rec recorder
	base := &failingRT{}
	tr := rec.transport()
	tr.Base = base
	tr.MaxAttempts = 3

	req, _ := http.NewRequest(http.MethodGet, "http://example.invalid/", nil)
	if _, err := tr.RoundTrip(req); err == nil || base.n != 3 {
		t.Fatalf("GET: err %v, tries %d, want 3", err, base.n)
	}
	base.n = 0
	req, _ = http.NewRequest(http.MethodPost, "http://example.invalid/", strings.NewReader("x"))
	if _, err := tr.RoundTrip(req); err == nil || base.n != 1 {
		t.Fatalf("POST: err %v, tries %d, want 1", err, base.n)
	}
}

func TestStopsWhenContextCancelled(t *testing.T) {
	srv, n, _ := server(t, status(503, ""), status(503, ""))
	ctx, cancel := context.WithCancel(context.Background())
	tr := &Transport{Rand: func() float64 { return 0 }, OnWait: func(Wait) { cancel() }}
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL, nil)
	_, err := (&http.Client{Transport: tr}).Do(req)
	if !errors.Is(err, context.Canceled) || n.Load() != 1 {
		t.Fatalf("err %v calls %d", err, n.Load())
	}
}
