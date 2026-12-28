package github

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/go-github/v81/github"
)

// The first attempt consumes the body of a write, so the repetition needs a new one. net/http hides the mistake when it
// reuses the connection, so the server closes it, as can happen during a long wait.
func TestLegacyRateLimiterRepeatsAWriteWithItsBody(t *testing.T) {
	for name, tc := range map[string]struct {
		status  int
		headers map[string]string
		message string
	}{
		"primary limit, 403": {status: http.StatusForbidden, headers: map[string]string{"X-RateLimit-Remaining": "0"}},
		"primary limit, 429": {status: http.StatusTooManyRequests, headers: map[string]string{"X-RateLimit-Remaining": "0"}},
		"secondary limit": {
			status:  http.StatusForbidden,
			headers: map[string]string{"Retry-After": "1"},
			message: `{"message":"slow down","documentation_url":"https://docs.github.com/rest#secondary-rate-limits"}`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var requests atomic.Int32
			bodies := make(chan string, 10)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				bodies <- string(body)
				if requests.Add(1) > 1 {
					w.WriteHeader(http.StatusNoContent)
					return
				}
				w.Header().Set("Connection", "close")
				w.Header().Set("X-RateLimit-Reset", strconv.FormatInt(time.Now().Unix()+1, 10))
				for k, v := range tc.headers {
					w.Header().Set(k, v)
				}
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.message)
			}))
			defer server.Close()

			config := Config{BaseURL: server.URL + "/", RateLimiter: "legacy", ParallelRequests: true}
			client, err := config.NewRESTClient(config.AnonymousHTTPClient())
			if err != nil {
				t.Fatal(err)
			}
			_, err = client.Teams.AddTeamRepoBySlug(t.Context(), "org", "team", "org", "repo",
				&github.TeamAddTeamRepoOptions{Permission: "push"})
			if err != nil {
				t.Fatal(err)
			}
			if got := requests.Load(); got != 2 {
				t.Fatalf("got %d requests, want 2", got)
			}
			first, second := <-bodies, <-bodies
			if !strings.Contains(first, "push") || first != second {
				t.Errorf("the repetition sent %q, want %q", second, first)
			}
		})
	}
}

// A body that cannot be read again must not be repeated empty: the answer of GitHub is returned instead.
func TestLegacyRateLimiterDoesNotRepeatABodyItCannotReadAgain(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.Header().Set("X-RateLimit-Remaining", "0")
		w.Header().Set("X-RateLimit-Reset", strconv.FormatInt(time.Now().Unix()+1, 10))
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer server.Close()

	req, err := http.NewRequestWithContext(t.Context(), http.MethodPut, server.URL, io.NopCloser(strings.NewReader("body")))
	if err != nil {
		t.Fatal(err)
	}
	resp, err := (&http.Client{Transport: NewRateLimitTransport(http.DefaultTransport)}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusTooManyRequests || requests.Load() != 1 {
		t.Errorf("got status %d after %d requests, want the 429 after 1", resp.StatusCode, requests.Load())
	}
}
