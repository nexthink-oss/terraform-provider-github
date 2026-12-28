package github

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"
	"time"
)

// A successful answer that leaves no requests must not make go-github refuse the next one: the legacy rate limiter waits
// for the reset, but only when the request reaches it. GitHub refuses it with a 403 or a 429.
func TestLegacyRateLimiterWaitsAfterTheLastRequest(t *testing.T) {
	for _, status := range []int{http.StatusForbidden, http.StatusTooManyRequests} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			t.Parallel()
			requests := 0
			var reset time.Time
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				requests++
				if requests == 1 {
					reset = time.Unix(time.Now().Unix()+2, 0)
				}
				w.Header().Set("X-RateLimit-Limit", "1")
				w.Header().Set("X-RateLimit-Remaining", "0")
				w.Header().Set("X-RateLimit-Reset", strconv.FormatInt(reset.Unix(), 10))
				if requests > 1 && time.Now().Before(reset) {
					http.Error(w, `{"message":"API rate limit exceeded"}`, status)
					return
				}
				_, _ = w.Write([]byte(`{"name":"a"}`))
			}))
			defer server.Close()

			config := Config{BaseURL: server.URL + "/", RateLimiter: "legacy", ParallelRequests: true}
			client, err := config.NewRESTClient(config.AnonymousHTTPClient())
			if err != nil {
				t.Fatal(err)
			}
			for i := range 2 {
				if _, _, err := client.Repositories.Get(context.Background(), "org", "a"); err != nil {
					t.Fatalf("request %d: %s", i+1, err)
				}
			}
			if time.Now().Before(reset) {
				t.Error("the second request did not wait for the reset")
			}
			if requests != 3 {
				t.Errorf("got %d requests, want 3: the last one allowed, the refused one and its repetition", requests)
			}
		})
	}
}

// Without both headers a 429 does not say how long to wait, so it is returned as before.
func TestLegacyRateLimiterReturnsA429WithoutAPrimaryLimit(t *testing.T) {
	future := strconv.FormatInt(time.Now().Add(time.Hour).Unix(), 10)
	for name, headers := range map[string]map[string]string{
		"requests left": {"X-RateLimit-Remaining": "10", "X-RateLimit-Reset": future},
		"no remaining":  {"X-RateLimit-Reset": future},
		"no reset":      {"X-RateLimit-Remaining": "0"},
		"invalid reset": {"X-RateLimit-Remaining": "0", "X-RateLimit-Reset": "soon"},
	} {
		t.Run(name, func(t *testing.T) {
			requests := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				requests++
				for k, v := range headers {
					w.Header().Set(k, v)
				}
				w.WriteHeader(http.StatusTooManyRequests)
			}))
			defer server.Close()

			config := Config{BaseURL: server.URL + "/", RateLimiter: "legacy", ParallelRequests: true}
			client, err := config.NewRESTClient(config.AnonymousHTTPClient())
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_, resp, err := client.Repositories.Get(ctx, "org", "a")
			if err == nil || resp == nil || resp.StatusCode != http.StatusTooManyRequests {
				t.Fatalf("got %v, want the 429", err)
			}
			if requests != 1 {
				t.Errorf("got %d requests, want 1", requests)
			}
		})
	}
}

// The reset alone can be too short a wait: it may have passed already, or GitHub may ask for more with Retry-After.
func TestLegacyRateLimiterDoesNotRepeatTooSoon(t *testing.T) {
	for _, status := range []int{http.StatusForbidden, http.StatusTooManyRequests} {
		for name, tc := range map[string]struct {
			reset      time.Duration
			retryAfter string
		}{
			"reset in the past":              {reset: -time.Minute},
			"Retry-After longer than reset":  {reset: time.Second, retryAfter: "60"},
			"Retry-After, reset in the past": {reset: -time.Minute, retryAfter: "60"},
		} {
			t.Run(strconv.Itoa(status)+" "+name, func(t *testing.T) {
				t.Parallel()
				var requests atomic.Int32
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					requests.Add(1)
					w.Header().Set("X-RateLimit-Remaining", "0")
					w.Header().Set("X-RateLimit-Reset", strconv.FormatInt(time.Now().Add(tc.reset).Unix(), 10))
					if tc.retryAfter != "" {
						w.Header().Set("Retry-After", tc.retryAfter)
					}
					w.WriteHeader(status)
				}))
				defer server.Close()

				config := Config{BaseURL: server.URL + "/", RateLimiter: "legacy", ParallelRequests: true}
				client, err := config.NewRESTClient(config.AnonymousHTTPClient())
				if err != nil {
					t.Fatal(err)
				}
				ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
				defer cancel()
				if _, _, err := client.Repositories.Get(ctx, "org", "a"); !errors.Is(err, context.DeadlineExceeded) {
					t.Errorf("got %v, want it to be waiting when the context ends", err)
				}
				if got := requests.Load(); got != 1 {
					t.Errorf("got %d requests, want 1", got)
				}
			})
		}
	}
}

// The modern rate limiter does not wait for the primary limit, so go-github keeps refusing requests without sending them.
func TestModernRateLimiterKeepsTheClientCheck(t *testing.T) {
	config := Config{BaseURL: "https://api.github.com/", RateLimiter: "modern"}
	client, err := config.NewRESTClient(config.AnonymousHTTPClient())
	if err != nil {
		t.Fatal(err)
	}
	if client.DisableRateLimitCheck {
		t.Error("the check must stay on")
	}
}
