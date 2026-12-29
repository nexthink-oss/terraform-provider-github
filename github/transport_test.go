package github

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gofri/go-github-ratelimit/v2/github_ratelimit/github_primary_ratelimit"
	"github.com/google/go-github/v81/github"
)

func TestEtagTransport(t *testing.T) {
	ts := githubApiMock([]*mockResponse{
		{
			ExpectedUri: "/repos/test/blah",
			ExpectedHeaders: map[string]string{
				"If-None-Match": "something",
			},

			ResponseBody: `{"id": 1234}`,
			StatusCode:   200,
		},
	})
	defer ts.Close()

	httpClient := http.DefaultClient
	httpClient.Transport = NewEtagTransport(http.DefaultTransport)

	client := github.NewClient(httpClient)
	u, _ := url.Parse(ts.URL + "/")
	client.BaseURL = u

	ctx := context.WithValue(context.Background(), ctxEtag, "something")
	r, _, err := client.Repositories.Get(ctx, "test", "blah")
	if err != nil {
		t.Fatal(err)
	}

	if r.GetID() != 1234 {
		t.Fatalf("Expected ID to be 1234, got: %d", r.GetID())
	}
}

func githubApiMock(responseSequence []*mockResponse) *httptest.Server {
	position := github.Ptr(0)
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Server", "GitHub.com")

		bodyBytes, err := io.ReadAll(r.Body)
		if err != nil {
			log.Printf("[DEBUG] Error: %s", err)
		}
		log.Printf("[DEBUG] Mock server received %s request to %q; headers:\n%s\nrequest body: %q\n",
			r.Method, r.RequestURI, r.Header, string(bodyBytes))

		i := *position
		if len(responseSequence) < i+1 {
			w.WriteHeader(400)
			return
		}

		tc := responseSequence[i]

		headersMatch := func(h http.Header, expectedHeaders map[string]string) bool {
			for key, value := range expectedHeaders {
				if h.Get(key) != value {
					return false
				}
			}
			return true
		}

		if r.RequestURI != tc.ExpectedUri {
			log.Printf("[DEBUG] Error: expected URI: %q, given: %q", tc.ExpectedUri, r.RequestURI)
			w.WriteHeader(400)
			return
		}
		if !headersMatch(r.Header, tc.ExpectedHeaders) {
			log.Printf("[DEBUG] Error: expected headers: %q, given: %q", tc.ExpectedHeaders, r.Header)
			w.WriteHeader(400)
			return
		}
		if tc.ExpectedMethod != "" && r.Method != tc.ExpectedMethod {
			log.Printf("[DEBUG] Error: expected method: %q, given: %q", tc.ExpectedMethod, r.Method)
			w.WriteHeader(400)
			return
		}
		if len(tc.ExpectedBody) > 0 && string(bodyBytes) != string(tc.ExpectedBody) {
			log.Printf("[DEBUG] Error: expected body: %q, given: %q",
				string(tc.ExpectedBody), string(bodyBytes))
			w.WriteHeader(400)
			return
		}

		for key, value := range tc.ResponseHeaders {
			w.Header().Set(key, value)
		}
		w.WriteHeader(tc.StatusCode)
		fmt.Fprintln(w, tc.ResponseBody)

		// Treat response as disposable
		position = github.Ptr(i + 1)
	}))
}

func TestRateLimitTransport_abuseLimit_get(t *testing.T) {
	ts := githubApiMock([]*mockResponse{
		{
			ExpectedUri: "/repos/test/blah",
			ResponseBody: `{
  "message": "You have triggered an abuse detection mechanism and have been temporarily blocked from content creation. Please retry your request again later.",
  "documentation_url": "https://developer.github.com/v3/#abuse-rate-limits"
}`,
			StatusCode: 403,
			ResponseHeaders: map[string]string{
				"Retry-After": "0.1",
			},
		},
		{
			ExpectedUri: "/repos/test/blah",
			ResponseBody: `{
  "message": "You have triggered an abuse detection mechanism and have been temporarily blocked from content creation. Please retry your request again later.",
  "documentation_url": "https://developer.github.com/v3/#abuse-rate-limits"
}`,
			StatusCode: 403,
			ResponseHeaders: map[string]string{
				"Retry-After": "0.1",
			},
		},
		{
			ExpectedUri:  "/repos/test/blah",
			ResponseBody: `{"id": 1234}`,
			StatusCode:   200,
		},
	})
	defer ts.Close()

	httpClient := http.DefaultClient
	httpClient.Transport = NewRateLimitTransport(http.DefaultTransport)

	client := github.NewClient(httpClient)
	u, _ := url.Parse(ts.URL + "/")
	client.BaseURL = u

	ctx := context.WithValue(context.Background(), ctxId, t.Name())
	r, _, err := client.Repositories.Get(ctx, "test", "blah")
	if err != nil {
		t.Fatal(err)
	}

	if r.GetID() != 1234 {
		t.Fatalf("Expected ID to be 1234, got: %d", r.GetID())
	}
}

func TestRateLimitTransport_abuseLimit_post(t *testing.T) {
	ts := githubApiMock([]*mockResponse{
		{
			ExpectedUri:    "/orgs/tada/repos",
			ExpectedMethod: "POST",
			ExpectedBody: []byte(`{"name":"radek-example-48","description":""}
`),
			ResponseBody: `{
  "message": "You have triggered an abuse detection mechanism and have been temporarily blocked from content creation. Please retry your request again later.",
  "documentation_url": "https://developer.github.com/v3/#abuse-rate-limits"
}`,
			StatusCode: 403,
			ResponseHeaders: map[string]string{
				"Retry-After": "0.1",
			},
		},
		{
			ExpectedUri:    "/orgs/tada/repos",
			ExpectedMethod: "POST",
			ExpectedBody: []byte(`{"name":"radek-example-48","description":""}
`),
			ResponseBody: `{"id": 1234}`,
			StatusCode:   200,
		},
	})
	defer ts.Close()

	httpClient := http.DefaultClient
	httpClient.Transport = NewRateLimitTransport(http.DefaultTransport)

	client := github.NewClient(httpClient)
	u, _ := url.Parse(ts.URL + "/")
	client.BaseURL = u

	ctx := context.WithValue(context.Background(), ctxId, t.Name())
	r, _, err := client.Repositories.Create(ctx, "tada", &github.Repository{
		Name:        github.Ptr("radek-example-48"),
		Description: github.Ptr(""),
	})
	if err != nil {
		t.Fatal(err)
	}

	if r.GetID() != 1234 {
		t.Fatalf("Expected ID to be 1234, got: %d", r.GetID())
	}
}

func TestRateLimitTransport_abuseLimit_post_error(t *testing.T) {
	ts := githubApiMock([]*mockResponse{
		{
			ExpectedUri:    "/orgs/tada/repos",
			ExpectedMethod: "POST",
			ExpectedBody: []byte(`{"name":"radek-example-48","description":""}
`),
			ResponseBody: `{
  "message": "You have triggered an abuse detection mechanism and have been temporarily blocked from content creation. Please retry your request again later.",
  "documentation_url": "https://developer.github.com/v3/#abuse-rate-limits"
}`,
			StatusCode: 403,
			ResponseHeaders: map[string]string{
				"Retry-After": "0.1",
			},
		},
		{
			ExpectedUri:    "/orgs/tada/repos",
			ExpectedMethod: "POST",
			ExpectedBody: []byte(`{"name":"radek-example-48","description":""}
`),
			ResponseBody: `{
  "message": "Repository creation failed.",
  "errors": [
    {
      "resource": "Repository",
      "code": "custom",
      "field": "name",
      "message": "name already exists on this account"
    }
  ],
  "documentation_url": "https://developer.github.com/v3/repos/#create"
}
`,
			StatusCode: 422,
		},
	})
	defer ts.Close()

	httpClient := http.DefaultClient
	httpClient.Transport = NewRateLimitTransport(http.DefaultTransport)

	client := github.NewClient(httpClient)
	u, _ := url.Parse(ts.URL + "/")
	client.BaseURL = u

	ctx := context.WithValue(context.Background(), ctxId, t.Name())
	_, _, err := client.Repositories.Create(ctx, "tada", &github.Repository{
		Name:        github.Ptr("radek-example-48"),
		Description: github.Ptr(""),
	})
	if err == nil {
		t.Fatal("Expected 422 error, got nil")
	}

	ghErr, ok := err.(*github.ErrorResponse)
	if !ok {
		t.Fatalf("Expected github.ErrorResponse, got: %#v", err)
	}

	expectedMessage := "Repository creation failed."
	if ghErr.Message != expectedMessage {
		t.Fatalf("Expected message %q, got: %q", expectedMessage, ghErr.Message)
	}
}
func TestRateLimitTransport_smart_lock(t *testing.T) {
	t.Run("With parallelRequests true it does not lock the rate limit transport", func(t *testing.T) {
		rlt := NewRateLimitTransport(http.DefaultTransport, WithParallelRequests(true))

		isSuccess := make(chan bool)
		go func() {
			rlt.m.Lock()
			rlt.smartLock(true)
			rlt.m.Unlock()
			isSuccess <- true
		}()
		select {
		case <-isSuccess:
		case <-time.After(100 * time.Millisecond):
			t.Fatalf("Expected to succeed instantly, waited 100 milliseconds unsuccessfully")
		}
	})

	t.Run("With parallelRequests true it should not unlock the rate limit transport", func(t *testing.T) {
		rlt := NewRateLimitTransport(http.DefaultTransport, WithParallelRequests(true))

		isSuccess := make(chan bool)
		go func() {
			rlt.m.Lock()
			rlt.smartLock(false)
			rlt.m.Unlock()
			isSuccess <- true
		}()
		select {
		case <-isSuccess:
		case <-time.After(100 * time.Millisecond):
			t.Fatalf("Expected to succeed instantly, waited 100 milliseconds unsuccessfully")
		}
	})

	t.Run("With parallelRequests false with a lock present it should get stuck waiting", func(t *testing.T) {
		rlt := NewRateLimitTransport(http.DefaultTransport, WithParallelRequests(false))

		isSuccess := make(chan bool)
		go func() {
			rlt.m.Lock()
			rlt.smartLock(true)
			isSuccess <- true
		}()
		select {
		case <-isSuccess:
			t.Fatalf("Expected get stuck waiting but it acquired the lock successfully")
		case <-time.After(100 * time.Millisecond):
		}
	})

	t.Run("With parallelRequests false and a lock present it should be able to unlock the rate limit transport", func(t *testing.T) {
		rlt := NewRateLimitTransport(http.DefaultTransport, WithParallelRequests(false))

		isSuccess := make(chan bool)
		go func() {
			rlt.m.Lock()
			rlt.smartLock(false)
			rlt.m.Lock()
			defer rlt.m.Unlock()
			isSuccess <- true
		}()
		select {
		case <-isSuccess:
		case <-time.After(100 * time.Millisecond):
			t.Fatalf("Expected to succeed instantly, waited 100 milliseconds unsuccessfully")
		}
	})
}

func TestRetryTransport_retry_post_error(t *testing.T) {
	ts := githubApiMock([]*mockResponse{
		{
			ExpectedUri:    "/orgs/tada/repos",
			ExpectedMethod: "POST",
			ExpectedBody: []byte(`{"name":"radek-example-48","description":""}
`),
			ResponseBody: `{
  "message": "internal server error"
}`,
			StatusCode: 500,
		},
		{
			ExpectedUri:    "/orgs/tada/repos",
			ExpectedMethod: "POST",
			ExpectedBody: []byte(`{"name":"radek-example-48","description":""}
`),
			ResponseBody: `{
  "message": "internal server error"
}`,
			StatusCode: 500,
		},
		{
			ExpectedUri:    "/orgs/tada/repos",
			ExpectedMethod: "POST",
			ExpectedBody: []byte(`{"name":"radek-example-48","description":""}
`),
			ResponseBody: `{
  "message": "internal server error"
}`,
			StatusCode: 201,
		},
	})
	defer ts.Close()

	httpClient := http.DefaultClient
	httpClient.Transport = NewRetryTransport(http.DefaultTransport, WithMaxRetries(1))

	client := github.NewClient(httpClient)
	u, _ := url.Parse(ts.URL + "/")
	client.BaseURL = u

	ctx := context.WithValue(context.Background(), ctxId, t.Name())
	_, _, err := client.Repositories.Create(ctx, "tada", &github.Repository{
		Name:        github.Ptr("radek-example-48"),
		Description: github.Ptr(""),
	})
	if err == nil {
		t.Fatal("Expected error not to be nil")
	}

	ghErr, ok := err.(*github.ErrorResponse)
	if !ok {
		t.Fatalf("Expected github.ErrorResponse, got: %#v", err)
	}

	expectedMessage := "internal server error"
	if ghErr.Message != expectedMessage {
		t.Fatalf("Expected message %q, got: %q", expectedMessage, ghErr.Message)
	}
}

func TestRetryTransport_retry_post_success(t *testing.T) {
	ts := githubApiMock([]*mockResponse{
		{
			ExpectedUri:    "/orgs/tada/repos",
			ExpectedMethod: "POST",
			ExpectedBody: []byte(`{"name":"radek-example-48","description":""}
`),
			ResponseBody: `{
  "message": "internal server error"
}`,
			StatusCode: 500,
		},
		{
			ExpectedUri:    "/orgs/tada/repos",
			ExpectedMethod: "POST",
			ExpectedBody: []byte(`{"name":"radek-example-48","description":""}
`),
			ResponseBody: `{
  "message": "internal server error"
}`,
			StatusCode: 500,
		},
		{
			ExpectedUri:    "/orgs/tada/repos",
			ExpectedMethod: "POST",
			ExpectedBody: []byte(`{"name":"radek-example-48","description":""}
`),
			ResponseBody: `{
  "message": "Resource created"
}`,
			StatusCode: 201,
		},
	})
	defer ts.Close()

	httpClient := http.DefaultClient
	httpClient.Transport = NewRetryTransport(http.DefaultTransport, WithMaxRetries(2), WithRetryDelay(time.Second))

	client := github.NewClient(httpClient)
	u, _ := url.Parse(ts.URL + "/")
	client.BaseURL = u

	ctx := context.WithValue(context.Background(), ctxId, t.Name())
	_, _, err := client.Repositories.Create(ctx, "tada", &github.Repository{
		Name:        github.Ptr("radek-example-48"),
		Description: github.Ptr(""),
	})
	if err != nil {
		t.Fatalf("Expected error to be nil, got %v", err)
	}

	ghErr, _ := err.(*github.ErrorResponse)
	if ghErr != nil {
		t.Fatalf("Expected successful github call, got: %q", ghErr.Message)
	}
}

type mockResponse struct {
	ExpectedUri     string
	ExpectedMethod  string
	ExpectedHeaders map[string]string
	ExpectedBody    []byte

	StatusCode      int
	ResponseHeaders map[string]string
	ResponseBody    string
}

// A response whose body is cut short must release the serial lock, or every later request of the provider waits
// for it forever.
func TestLegacyRateLimitTransportReleasesTheLockWhenTheBodyIsCutShort(t *testing.T) {
	var calls atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.Header().Set("Content-Length", "100000")
			_, _ = w.Write([]byte("[{"))
			return
		}
		_, _ = w.Write([]byte(`{"id": 1234}`))
	}))
	defer ts.Close()

	httpClient := LegacyRateLimitedHTTPClient(&http.Client{Transport: http.DefaultTransport}, 0, 0, 0, false, nil, 0)

	get := func() error {
		req, err := http.NewRequest(http.MethodGet, ts.URL, nil)
		if err != nil {
			return err
		}
		resp, err := httpClient.Do(req)
		if err != nil {
			return err
		}
		return resp.Body.Close()
	}

	if err := get(); err == nil {
		t.Fatal("the first request returned no error, want the cut body to fail it")
	}

	done := make(chan error, 1)
	go func() { done <- get() }()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("the second request failed: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the second request is blocked: the transport lock was not released after the cut body")
	}
}

func TestSleepCtx(t *testing.T) {
	t.Run("a context that is already done wins over a wait of zero", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		for i := 0; i < 100; i++ {
			if err := sleepCtx(ctx, 0); err != context.Canceled {
				t.Fatalf("got %v, want %v", err, context.Canceled)
			}
		}
	})

	t.Run("no wait is not an error", func(t *testing.T) {
		if err := sleepCtx(context.Background(), -time.Second); err != nil {
			t.Fatalf("got %v, want nil", err)
		}
	})

	t.Run("a cancellation ends the wait", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		start := time.Now()
		if err := sleepCtx(ctx, time.Minute); err != context.DeadlineExceeded {
			t.Fatalf("got %v, want %v", err, context.DeadlineExceeded)
		}
		if elapsed := time.Since(start); elapsed > 5*time.Second {
			t.Fatalf("the wait lasted %s", elapsed)
		}
	})
}

// runCancelledAfter runs do with a context that it cancels 100 ms after hit is signalled (at once after that pause
// when hit is nil), and returns what do returned. The cancellation is driven by the test and not by a deadline, so a
// slow machine cannot expire the context before the request is in the transport. Every wait has a guard, so a
// regression fails the test instead of hanging it.
func runCancelledAfter(t *testing.T, hit <-chan struct{}, do func(ctx context.Context) error) error {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan error, 1)
	go func() { done <- do(ctx) }()

	if hit != nil {
		select {
		case <-hit:
		case err := <-done:
			t.Fatalf("the request returned before it reached the server: %v", err)
		case <-time.After(5 * time.Second):
			t.Fatal("the request never reached the server")
		}
	}
	time.Sleep(100 * time.Millisecond)
	cancel()

	select {
	case err := <-done:
		return err
	case <-time.After(5 * time.Second):
		t.Fatal("the request is still waiting long after its context was cancelled")
		return nil
	}
}

func getWith(client *http.Client, url string) func(ctx context.Context) error {
	return func(ctx context.Context) error {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return err
		}
		resp, err := client.Do(req)
		if resp != nil {
			_ = resp.Body.Close()
		}
		return err
	}
}

// Every wait of the legacy transport must end with the context of the request: a Retry-After or a reset time of
// the rate limit can be far longer than the deadline of the caller. The serial lock must be free afterwards.
func TestLegacyRateLimitTransportWaitsFollowTheRequestContext(t *testing.T) {
	abuse := func(w http.ResponseWriter) {
		w.Header().Set("Retry-After", "60")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"message":"limited","documentation_url":"https://docs.github.com/rest/overview/rate-limits-for-the-rest-api#about-secondary-rate-limits"}`))
	}
	primary := func(w http.ResponseWriter) {
		w.Header().Set("X-RateLimit-Limit", "5000")
		w.Header().Set("X-RateLimit-Remaining", "0")
		w.Header().Set("X-RateLimit-Reset", fmt.Sprint(time.Now().Add(time.Hour).Unix()))
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"message":"API rate limit exceeded"}`))
	}

	for _, limit := range []struct {
		name  string
		write func(http.ResponseWriter)
	}{{"secondary rate limit", abuse}, {"primary rate limit", primary}} {
		for _, mode := range []struct {
			name     string
			parallel bool
			retries  int
		}{{"parallel", true, 0}, {"parallel with retries", true, 3}, {"serial", false, 0}, {"serial with retries", false, 3}} {
			t.Run(limit.name+"/"+mode.name, func(t *testing.T) {
				var limited atomic.Int32
				hit := make(chan struct{}, 1)
				mux := http.NewServeMux()
				mux.HandleFunc("/limited", func(w http.ResponseWriter, r *http.Request) {
					limited.Add(1)
					select {
					case hit <- struct{}{}:
					default:
					}
					limit.write(w)
				})
				mux.HandleFunc("/ok", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(`{}`)) })
				ts := httptest.NewServer(mux)
				defer ts.Close()

				httpClient := LegacyRateLimitedHTTPClient(&http.Client{Transport: &http.Transport{}}, 0, 0, time.Second, mode.parallel, map[int]bool{500: true}, mode.retries)

				err := runCancelledAfter(t, hit, getWith(httpClient, ts.URL+"/limited"))
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("got %v, want an error wrapping %v", err, context.Canceled)
				}
				if got := limited.Load(); got != 1 {
					t.Errorf("the limited endpoint was requested %d times, want 1", got)
				}

				// The lock of the serial mode must have been released, and the transport must still work.
				next := make(chan error, 1)
				go func() {
					resp, err := httpClient.Get(ts.URL + "/ok")
					if err == nil {
						err = resp.Body.Close()
					}
					next <- err
				}()
				select {
				case err := <-next:
					if err != nil {
						t.Errorf("the request after the cancelled one failed: %v", err)
					}
				case <-time.After(5 * time.Second):
					t.Fatal("the request after the cancelled one is blocked: the transport lock was not released")
				}
			})
		}
	}
}

// The delay between two operations is a wait like any other.
func TestLegacyRateLimitTransportDelayBetweenRequestsFollowsTheRequestContext(t *testing.T) {
	var calls atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		_, _ = w.Write([]byte(`{}`))
	}))
	defer ts.Close()

	for _, parallel := range []bool{true, false} {
		t.Run(fmt.Sprintf("parallel=%t", parallel), func(t *testing.T) {
			calls.Store(0)
			httpClient := LegacyRateLimitedHTTPClient(&http.Client{Transport: &http.Transport{}}, 0, time.Minute, 0, parallel, nil, 0)
			resp, err := httpClient.Get(ts.URL)
			if err != nil {
				t.Fatal(err)
			}
			_ = resp.Body.Close()

			// The delay of a minute set by the first request is now pending, so the next one only waits.
			if err := runCancelledAfter(t, nil, getWith(httpClient, ts.URL)); !errors.Is(err, context.Canceled) {
				t.Fatalf("got %v, want an error wrapping %v", err, context.Canceled)
			}
			if !parallel {
				// The cancelled request released the lock: the next one gets through it and waits on the delay too,
				// instead of queueing behind a lock nobody will release.
				if err := runCancelledAfter(t, nil, getWith(httpClient, ts.URL)); !errors.Is(err, context.Canceled) {
					t.Fatalf("got %v, want an error wrapping %v", err, context.Canceled)
				}
			}
			if got := calls.Load(); got != 1 {
				t.Errorf("the server got %d requests, want only the first one", got)
			}
		})
	}
}

type closeTrackingBody struct {
	io.Reader
	closed atomic.Bool
}

func (b *closeTrackingBody) Close() error {
	b.closed.Store(true)
	return nil
}

// stubRoundTripper answers every call with a 5xx and a new body that tracks its closing. onCall, when set, runs
// before the answer with the number of the call (1 for the first).
type stubRoundTripper struct {
	calls  atomic.Int32
	status int
	onCall func(n int32)
	bodies []*closeTrackingBody
}

func (s *stubRoundTripper) RoundTrip(*http.Request) (*http.Response, error) {
	n := s.calls.Add(1)
	if s.onCall != nil {
		s.onCall(n)
	}
	body := &closeTrackingBody{Reader: strings.NewReader("{}")}
	s.bodies = append(s.bodies, body)
	return &http.Response{StatusCode: s.status, Body: body}, nil
}

// The backoff of the retry transport ends with the context of the request, and it hands back an error alone, never
// a response together with it, after closing the body of the response it drops.
func TestRetryTransportBackoffFollowsTheRequestContext(t *testing.T) {
	stub := &stubRoundTripper{status: http.StatusInternalServerError}
	rt := NewRetryTransport(stub, WithMaxRetries(3), WithRetryDelay(time.Minute), WithRetryableErrors(map[int]bool{500: true}))

	req, err := http.NewRequest(http.MethodGet, "http://example.invalid/", nil)
	if err != nil {
		t.Fatal(err)
	}
	err = runCancelledAfter(t, nil, func(ctx context.Context) error {
		resp, err := rt.RoundTrip(req.WithContext(ctx))
		if resp != nil {
			t.Errorf("got a response together with the error: %v", resp.Status)
		}
		return err
	})
	if !errors.Is(err, context.Canceled) {
		t.Errorf("got %v, want %v", err, context.Canceled)
	}
	if got := stub.calls.Load(); got != 1 {
		t.Errorf("the transport was called %d times, want 1", got)
	}
	if !stub.bodies[0].closed.Load() {
		t.Error("the body of the dropped response was not closed")
	}
}

// After the last attempt there is nothing left to retry, so its answer is handed back at once: a context that is
// done by then must not replace what GitHub answered with a context error.
func TestRetryTransportLastAnswerIsNotLostToTheContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	stub := &stubRoundTripper{status: http.StatusServiceUnavailable}
	// The context is done by the time the last attempt answers, which is when the old code started a last backoff.
	stub.onCall = func(n int32) {
		if n == 2 {
			cancel()
		}
	}
	rt := NewRetryTransport(stub, WithMaxRetries(1), WithRetryDelay(time.Millisecond), WithRetryableErrors(map[int]bool{503: true}))

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://example.invalid/", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := rt.RoundTrip(req)
	if err != nil {
		t.Fatalf("got the error %v, want the last response", err)
	}
	if resp == nil || resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("got %v, want the 503 of the last attempt", resp)
	}
	if got := stub.calls.Load(); got != 2 {
		t.Errorf("the transport was called %d times, want 2", got)
	}
	if !stub.bodies[0].closed.Load() {
		t.Error("the body of the retried response was not closed")
	}
	if stub.bodies[1].closed.Load() {
		t.Error("the body of the response handed back was closed")
	}
}

// limitReachedRoundTripper refuses every call the way the modern rate limiter does once the primary limit is reached:
// with an error and no response.
type limitReachedRoundTripper struct {
	calls atomic.Int32
}

func (l *limitReachedRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	l.calls.Add(1)
	return nil, &github_primary_ratelimit.RateLimitReachedError{Request: req}
}

// A request that the rate limiter refuses fails at once: retrying it would only add the delay of every retry.
func TestRetryTransportDoesNotRetryWhatTheRateLimiterRefuses(t *testing.T) {
	limiter := &limitReachedRoundTripper{}
	rt := NewRetryTransport(limiter, WithMaxRetries(3), WithRetryDelay(time.Millisecond))

	req, err := http.NewRequest(http.MethodGet, "http://example.invalid/", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := rt.RoundTrip(req)
	if resp != nil {
		t.Errorf("got the response %v, want none", resp.Status)
	}
	var limitErr *github_primary_ratelimit.RateLimitReachedError
	if !errors.As(err, &limitErr) {
		t.Errorf("got the error %v, want the one of the rate limiter", err)
	}
	if got := limiter.calls.Load(); got != 1 {
		t.Errorf("the transport was called %d times, want 1", got)
	}
}
