package github

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gofri/go-github-ratelimit/v2/github_ratelimit/github_primary_ratelimit"
	"github.com/google/go-github/v81/github"
	"github.com/hashicorp/terraform-plugin-sdk/v2/helper/schema"
)

// cpServer stands in for GitHub: an organization listing of `repos` repositories paged by `perPage`, and the
// per-repository endpoint. Every repository has team=<name> set and an unset property `other` (null in the listing,
// absent from the per-repository answer), like the real endpoints.
type cpServer struct {
	*httptest.Server
	bulk, single atomic.Int64
	writes       atomic.Int64
	failBulk     atomic.Bool
	failPage     atomic.Int64
	bulkStatus   atomic.Int64
	failFirst    atomic.Int64
	cutFirst     atomic.Int64
	failOnce     atomic.Int64
	failedOnce   atomic.Bool
	repos        int
	perPage      int
	missing      map[string]bool
}

func newCPServer(t *testing.T, repos, perPage int) *cpServer {
	t.Helper()
	s := &cpServer{repos: repos, perPage: perPage, missing: map[string]bool{}}
	mux := http.NewServeMux()
	mux.HandleFunc("/orgs/org/properties/values", func(w http.ResponseWriter, r *http.Request) {
		n := s.bulk.Add(1)
		if status := int(s.bulkStatus.Load()); status != 0 {
			http.Error(w, `{"message":"refused"}`, status)
			return
		}
		if n <= s.failFirst.Load() {
			http.Error(w, `{"message":"boom"}`, http.StatusInternalServerError)
			return
		}
		if n <= s.cutFirst.Load() {
			w.Header().Set("Content-Length", "100000")
			_, _ = w.Write([]byte("[{"))
			return
		}
		if s.failBulk.Load() {
			http.Error(w, `{"message":"boom"}`, http.StatusInternalServerError)
			return
		}
		page, _ := strconv.Atoi(r.URL.Query().Get("page"))
		if page == 0 {
			page = 1
		}
		if int64(page) == s.failOnce.Load() && s.failedOnce.CompareAndSwap(false, true) {
			http.Error(w, `{"message":"boom"}`, http.StatusInternalServerError)
			return
		}
		if int64(page) == s.failPage.Load() {
			http.Error(w, `{"message":"boom"}`, http.StatusInternalServerError)
			return
		}
		var items []string
		for i := (page - 1) * s.perPage; i < page*s.perPage && i < s.repos; i++ {
			name := fmt.Sprintf("Repo-%d", i)
			if s.missing[strings.ToLower(name)] {
				continue
			}
			items = append(items, fmt.Sprintf(
				`{"repository_id":%d,"repository_name":%q,"repository_full_name":"org/%s","properties":[{"property_name":"team","value":%q},{"property_name":"tags","value":["a","b"]},{"property_name":"other","value":null}]}`,
				i, name, name, "team-"+name))
		}
		if page*s.perPage < s.repos {
			next := url.URL{Path: r.URL.Path, RawQuery: fmt.Sprintf("page=%d&per_page=%d", page+1, s.perPage)}
			w.Header().Set("Link", fmt.Sprintf(`<%s%s>; rel="next"`, s.URL, next.String()))
		}
		fmt.Fprintf(w, "[%s]", strings.Join(items, ","))
	})
	mux.HandleFunc("/orgs/org/properties/schema", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `[{"property_name":"team","value_type":"string"}]`)
	})
	mux.HandleFunc("/repos/org/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			s.writes.Add(1)
			w.WriteHeader(http.StatusNoContent)
			return
		}
		s.single.Add(1)
		name := strings.Split(r.URL.Path, "/")[3]
		fmt.Fprintf(w, `[{"property_name":"team","value":%q},{"property_name":"tags","value":["single"]}]`, "single-"+name)
	})
	s.Server = httptest.NewServer(mux)
	t.Cleanup(s.Close)
	return s
}

func (s *cpServer) owner(t *testing.T) *Owner {
	t.Helper()
	client := github.NewClient(nil)
	base, _ := url.Parse(s.URL + "/")
	client.BaseURL = base
	return &Owner{name: "org", IsOrganization: true, v3client: client, cpCache: &customPropertiesCache{}}
}

// readTeamErr refreshes org:<repo> with a state that manages `team` and returns the value read ("" when the resource
// would be removed from the state). It never touches t, so goroutines other than the test's can call it.
func readTeamErr(owner *Owner, repo string, useSnapshot bool) (string, error) {
	return readTeamCtx(context.Background(), owner, repo, useSnapshot)
}

// readTeamCtx is readTeamErr with the context of the read.
func readTeamCtx(ctx context.Context, owner *Owner, repo string, useSnapshot bool) (string, error) {
	d := resourceGithubRepositoryCustomProperties().TestResourceData()
	d.SetId("org:" + repo)
	if err := d.Set("property", []any{map[string]any{"name": "team", "value": []any{"state"}}}); err != nil {
		return "", err
	}
	if err := readGithubRepositoryCustomProperties(ctx, d, owner, useSnapshot); err != nil {
		return "", fmt.Errorf("read %s: %w", repo, err)
	}
	if d.Id() == "" {
		return "", nil
	}
	props := d.Get("property").(interface{ List() []any }).List()
	values := props[0].(map[string]any)["value"].(interface{ List() []any }).List()
	return values[0].(string), nil
}

// readTeam is readTeamErr for the goroutine of the test: a failure ends it.
func readTeam(t *testing.T, owner *Owner, repo string, useSnapshot bool) string {
	t.Helper()
	got, err := readTeamErr(owner, repo, useSnapshot)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func TestCustomPropertiesSnapshotServesConcurrentReadsWithOneLoad(t *testing.T) {
	s := newCPServer(t, 250, 100)
	owner := s.owner(t)

	var wg sync.WaitGroup
	results := make([]string, 250)
	sem := make(chan struct{}, 10)
	for i := range results {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			got, err := readTeamErr(owner, fmt.Sprintf("Repo-%d", i), true)
			if err != nil {
				t.Error(err)
			}
			results[i] = got
		}()
	}
	wg.Wait()

	if got := s.bulk.Load(); got != 3 {
		t.Errorf("bulk requests = %d, want 3 pages for 250 repositories", got)
	}
	if got := s.single.Load(); got != 0 {
		t.Errorf("per-repository requests = %d, want 0", got)
	}
	for i, got := range results {
		if want := fmt.Sprintf("team-Repo-%d", i); got != want {
			t.Fatalf("repo %d read %q, want %q", i, got, want)
		}
	}
}

func TestCustomPropertiesSnapshotDropsUnsetProperties(t *testing.T) {
	s := newCPServer(t, 1, 100)
	owner := s.owner(t)

	d := resourceGithubRepositoryCustomProperties().TestResourceData()
	d.SetId("org:Repo-0")
	if err := d.Set("property", []any{map[string]any{"name": "other", "value": []any{"x"}}}); err != nil {
		t.Fatal(err)
	}
	if err := readGithubRepositoryCustomProperties(context.Background(), d, owner, true); err != nil {
		t.Fatalf("a null value must not fail the read: %v", err)
	}
	if d.Id() != "" {
		t.Errorf("id = %q, want the resource removed", d.Id())
	}
	if s.single.Load() != 0 {
		t.Errorf("served by %d per-repository requests, want the snapshot", s.single.Load())
	}
}

func TestCustomPropertiesSnapshotFallsBackForMissingRepository(t *testing.T) {
	s := newCPServer(t, 3, 100)
	s.missing["repo-1"] = true
	owner := s.owner(t)

	if got := readTeam(t, owner, "Repo-0", true); got != "team-Repo-0" {
		t.Errorf("listed repo read %q", got)
	}
	if got := readTeam(t, owner, "Repo-1", true); got != "single-Repo-1" {
		t.Errorf("missing repo read %q, want the per-repository answer", got)
	}
	if s.bulk.Load() != 1 || s.single.Load() != 1 {
		t.Errorf("bulk=%d single=%d, want 1 and 1", s.bulk.Load(), s.single.Load())
	}
}

func TestCustomPropertiesSnapshotIsCaseInsensitive(t *testing.T) {
	s := newCPServer(t, 1, 100)
	owner := s.owner(t)
	if got := readTeam(t, owner, "repo-0", true); got != "team-Repo-0" {
		t.Errorf("read %q", got)
	}
	if s.single.Load() != 0 {
		t.Errorf("per-repository requests = %d, want 0", s.single.Load())
	}
}

func TestCustomPropertiesSnapshotLoadFailureFallsBackAndIsNotRetried(t *testing.T) {
	noSleep(t)
	s := newCPServer(t, 5, 100)
	s.failBulk.Store(true)
	owner := s.owner(t)

	for i := 0; i < 5; i++ {
		repo := fmt.Sprintf("Repo-%d", i)
		if got, want := readTeam(t, owner, repo, true), "single-"+repo; got != want {
			t.Errorf("read %q, want %q", got, want)
		}
	}
	if got := s.bulk.Load(); got != customPropertiesLoadAttempts {
		t.Errorf("bulk requests = %d, want %d attempts at the failing page and no later load", got, customPropertiesLoadAttempts)
	}
	if s.single.Load() != 5 {
		t.Errorf("per-repository requests = %d, want 5", s.single.Load())
	}
}

func TestCustomPropertiesSnapshotDiscardsAPartialLoad(t *testing.T) {
	noSleep(t)
	s := newCPServer(t, 250, 100)
	s.failPage.Store(2)
	owner := s.owner(t)

	if got := readTeam(t, owner, "Repo-0", true); got != "single-Repo-0" {
		t.Errorf("read %q: a partial snapshot must not be served", got)
	}
}

func TestCustomPropertiesSnapshotIsDisabledByWrites(t *testing.T) {
	s := newCPServer(t, 2, 100)
	owner := s.owner(t)

	if got := readTeam(t, owner, "Repo-0", true); got != "team-Repo-0" {
		t.Fatalf("read %q", got)
	}
	owner.cpCache.disable()
	if got := readTeam(t, owner, "Repo-1", true); got != "single-Repo-1" {
		t.Errorf("read %q after a write, want the per-repository answer", got)
	}
}

func TestCustomPropertiesReadBackNeverUsesSnapshot(t *testing.T) {
	s := newCPServer(t, 1, 100)
	owner := s.owner(t)
	if got := readTeam(t, owner, "Repo-0", false); got != "single-Repo-0" {
		t.Errorf("read %q", got)
	}
	if s.bulk.Load() != 0 {
		t.Errorf("bulk requests = %d, want 0", s.bulk.Load())
	}
}

func TestCustomPropertiesSnapshotOnlyForTheProviderOrganization(t *testing.T) {
	s := newCPServer(t, 1, 100)

	other := s.owner(t)
	other.name = "other-org"
	d := resourceGithubRepositoryCustomProperties().TestResourceData()
	d.SetId("org:Repo-0")
	_ = d.Set("property", []any{map[string]any{"name": "team", "value": []any{"x"}}})
	if err := readGithubRepositoryCustomProperties(context.Background(), d, other, true); err != nil {
		t.Fatal(err)
	}
	if got := d.Get("property").(interface{ List() []any }).List()[0].(map[string]any)["value"].(interface{ List() []any }).List()[0]; got != "single-Repo-0" {
		t.Errorf("other organization read %q, want the per-repository answer", got)
	}

	user := s.owner(t)
	user.IsOrganization = false
	if got := readTeam(t, user, "Repo-0", true); got != "single-Repo-0" {
		t.Errorf("user account read %q", got)
	}

	noCache := s.owner(t)
	noCache.cpCache = nil
	if got := readTeam(t, noCache, "Repo-0", true); got != "single-Repo-0" {
		t.Errorf("nil cache read %q", got)
	}

	if s.bulk.Load() != 0 {
		t.Errorf("bulk requests = %d, want 0", s.bulk.Load())
	}
}

// noSleep makes the retries of the load immediate for the duration of a test.
func noSleep(t *testing.T) {
	t.Helper()
	old := customPropertiesRetryDelay
	customPropertiesRetryDelay = func(int) time.Duration { return 0 }
	t.Cleanup(func() { customPropertiesRetryDelay = old })
}

func TestCustomPropertiesSnapshotRetriesATransientPageError(t *testing.T) {
	noSleep(t)
	s := newCPServer(t, 250, 100)
	s.failFirst.Store(2)
	owner := s.owner(t)

	for _, i := range []int{0, 120, 249} {
		repo := fmt.Sprintf("Repo-%d", i)
		if got, want := readTeam(t, owner, repo, true), "team-"+repo; got != want {
			t.Errorf("read %q, want %q", got, want)
		}
	}
	if got := s.bulk.Load(); got != 5 {
		t.Errorf("bulk requests = %d, want 5 (2 failed attempts + 3 pages)", got)
	}
	if s.single.Load() != 0 {
		t.Errorf("per-repository requests = %d, want 0", s.single.Load())
	}
}

func TestCustomPropertiesSnapshotDoesNotRetryRefusals(t *testing.T) {
	noSleep(t)
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			s := newCPServer(t, 3, 100)
			s.bulkStatus.Store(int64(status))
			owner := s.owner(t)

			for i := 0; i < 3; i++ {
				repo := fmt.Sprintf("Repo-%d", i)
				if got, want := readTeam(t, owner, repo, true), "single-"+repo; got != want {
					t.Errorf("read %q, want the per-repository answer %q", got, want)
				}
			}
			if s.bulk.Load() != 1 {
				t.Errorf("bulk requests = %d, want 1: a refusal is not transient", s.bulk.Load())
			}
			if s.single.Load() != 3 {
				t.Errorf("per-repository requests = %d, want 3", s.single.Load())
			}
		})
	}
}

// The load takes no context from its caller (see customPropertiesCache), so a reader being cancelled cannot reach
// it. What can still happen is that the load itself is cut off, and it must then give nothing rather than a part.
func TestCustomPropertiesCancelledLoadIsNeverPartial(t *testing.T) {
	s := newCPServer(t, 250, 100)
	owner := s.owner(t)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if got := loadCustomPropertiesSnapshot(ctx, owner.v3client, "org"); got != nil {
		t.Errorf("a cancelled load returned %d repositories, want nil", len(got))
	}
}

func TestCustomPropertiesSnapshotServesMultiSelectValues(t *testing.T) {
	s := newCPServer(t, 1, 100)
	owner := s.owner(t)

	d := resourceGithubRepositoryCustomProperties().TestResourceData()
	d.SetId("org:Repo-0")
	if err := d.Set("property", []any{map[string]any{"name": "tags", "value": []any{"x"}}}); err != nil {
		t.Fatal(err)
	}
	if err := readGithubRepositoryCustomProperties(context.Background(), d, owner, true); err != nil {
		t.Fatal(err)
	}
	values := d.Get("property").(interface{ List() []any }).List()[0].(map[string]any)["value"].(interface{ List() []any }).List()
	if len(values) != 2 || values[0] == values[1] {
		t.Errorf("multi_select value = %v, want the two values of the snapshot", values)
	}
	if s.single.Load() != 0 {
		t.Errorf("per-repository requests = %d, want 0", s.single.Load())
	}
}

// TestCustomPropertiesWritesDisableTheSnapshot runs every write path of the provider against a loaded snapshot. The
// wiring is what is under test: deleting the disable() call of any of them must fail here.
func TestCustomPropertiesWritesDisableTheSnapshot(t *testing.T) {
	plural := func() *schema.ResourceData {
		d := resourceGithubRepositoryCustomProperties().TestResourceData()
		d.SetId("org:Repo-0")
		_ = d.Set("repository_name", "Repo-0")
		_ = d.Set("property", []any{map[string]any{"name": "team", "value": []any{"x"}}})
		return d
	}
	singular := func() *schema.ResourceData {
		d := resourceGithubRepositoryCustomProperty().TestResourceData()
		d.SetId("org:Repo-0:team")
		_ = d.Set("repository", "Repo-0")
		_ = d.Set("property_name", "team")
		_ = d.Set("property_type", "string")
		_ = d.Set("property_value", []any{"x"})
		return d
	}
	writes := map[string]func(owner *Owner) error{
		"repository_custom_properties create/update": func(o *Owner) error {
			return resourceGithubRepositoryCustomPropertiesCreateOrUpdate(plural(), o)
		},
		"repository_custom_properties delete": func(o *Owner) error {
			return resourceGithubRepositoryCustomPropertiesDelete(plural(), o)
		},
		"repository_custom_property create": func(o *Owner) error {
			return resourceGithubRepositoryCustomPropertyCreate(singular(), o)
		},
		"repository_custom_property delete": func(o *Owner) error {
			return resourceGithubRepositoryCustomPropertyDelete(singular(), o)
		},
	}

	for name, write := range writes {
		t.Run(name, func(t *testing.T) {
			s := newCPServer(t, 2, 100)
			owner := s.owner(t)
			if got := readTeam(t, owner, "Repo-1", true); got != "team-Repo-1" {
				t.Fatalf("before the write read %q, want the snapshot", got)
			}

			if err := write(owner); err != nil {
				t.Fatal(err)
			}
			if s.writes.Load() != 1 {
				t.Fatalf("writes = %d, want 1", s.writes.Load())
			}

			if got := readTeam(t, owner, "Repo-1", true); got != "single-Repo-1" {
				t.Errorf("after the write read %q, want the per-repository answer", got)
			}
		})
	}
}

// TestCustomPropertiesDisableWhileReading is for -race: writes land while other workers are reading.
func TestCustomPropertiesDisableWhileReading(t *testing.T) {
	s := newCPServer(t, 100, 100)
	owner := s.owner(t)

	var wg sync.WaitGroup
	for i := 0; i < 100; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			repo := fmt.Sprintf("Repo-%d", i)
			got, err := readTeamErr(owner, repo, true)
			if err != nil {
				t.Error(err)
				return
			}
			if got != "team-"+repo && got != "single-"+repo {
				t.Errorf("read %q for %s, want the snapshot or the per-repository answer", got, repo)
			}
		}()
		if i == 50 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				owner.cpCache.disable()
			}()
		}
	}
	wg.Wait()

	if got := readTeam(t, owner, "Repo-7", true); got != "single-Repo-7" {
		t.Errorf("read %q after the disable, want the per-repository answer", got)
	}
}

func TestCustomPropertiesSnapshotRetriesATransientErrorOnALaterPage(t *testing.T) {
	noSleep(t)
	s := newCPServer(t, 250, 100)
	s.failOnce.Store(2)
	owner := s.owner(t)

	if got := readTeam(t, owner, "Repo-249", true); got != "team-Repo-249" {
		t.Errorf("read %q, want the snapshot", got)
	}
	if s.bulk.Load() != 4 || s.single.Load() != 0 {
		t.Errorf("bulk=%d single=%d, want 4 and 0", s.bulk.Load(), s.single.Load())
	}
}

func TestCustomPropertiesSnapshotRetriesABodyCutShort(t *testing.T) {
	noSleep(t)
	s := newCPServer(t, 3, 100)
	s.cutFirst.Store(1)
	owner := s.owner(t)

	if got := readTeam(t, owner, "Repo-2", true); got != "team-Repo-2" {
		t.Errorf("read %q, want the snapshot", got)
	}
	if s.bulk.Load() != 2 || s.single.Load() != 0 {
		t.Errorf("bulk=%d single=%d, want 2 and 0", s.bulk.Load(), s.single.Load())
	}
}

func TestCustomPropertiesSnapshotRetriesTooManyRequests(t *testing.T) {
	noSleep(t)
	s := newCPServer(t, 3, 100)
	s.bulkStatus.Store(http.StatusTooManyRequests)
	owner := s.owner(t)

	if got := readTeam(t, owner, "Repo-0", true); got != "single-Repo-0" {
		t.Errorf("read %q, want the per-repository answer", got)
	}
	if got := s.bulk.Load(); got != customPropertiesLoadAttempts {
		t.Errorf("bulk requests = %d, want %d attempts", got, customPropertiesLoadAttempts)
	}
}

// roundTripFunc lets a test stand in for the rate limit middleware of the provider.
type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestCustomPropertiesSnapshotDoesNotRetryAnExhaustedPrimaryRateLimit(t *testing.T) {
	noSleep(t)
	s := newCPServer(t, 3, 100)
	owner := s.owner(t)

	var attempts atomic.Int64
	client := github.NewClient(&http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if strings.HasPrefix(r.URL.Path, "/orgs/") {
			attempts.Add(1)
			return nil, &github_primary_ratelimit.RateLimitReachedError{Request: r}
		}
		return http.DefaultTransport.RoundTrip(r)
	})})
	client.BaseURL = owner.v3client.BaseURL
	owner.v3client = client

	if got := readTeam(t, owner, "Repo-0", true); got != "single-Repo-0" {
		t.Errorf("read %q, want the per-repository answer", got)
	}
	if attempts.Load() != 1 {
		t.Errorf("listing requests = %d, want 1: waiting does not lift a primary rate limit", attempts.Load())
	}
}

// With the legacy transport a Retry-After of the bulk endpoint must not keep the load, and with it every reader,
// waiting past the deadline of the load: the load gives up and the readers go to the per-repository endpoint.
func TestLoadCustomPropertiesSnapshotLegacyTransportHonoursTheDeadline(t *testing.T) {
	for _, tc := range []struct {
		name     string
		parallel bool
		retries  int
	}{{"parallel", true, 0}, {"parallel with retries", true, 3}, {"serial with retries", false, 3}} {
		t.Run(tc.name, func(t *testing.T) {
			var bulk, single atomic.Int64
			hit := make(chan struct{}, 1)
			mux := http.NewServeMux()
			mux.HandleFunc("/api/v3/orgs/org/properties/values", func(w http.ResponseWriter, r *http.Request) {
				bulk.Add(1)
				select {
				case hit <- struct{}{}:
				default:
				}
				w.Header().Set("Retry-After", "60")
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`{"message":"limited","documentation_url":"https://docs.github.com/rest/overview/rate-limits-for-the-rest-api#about-secondary-rate-limits"}`))
			})
			mux.HandleFunc("/api/v3/repos/org/r/properties/values", func(w http.ResponseWriter, r *http.Request) {
				single.Add(1)
				_, _ = w.Write([]byte(`[{"property_name":"team","value":"r"}]`))
			})
			ts := httptest.NewServer(mux)
			defer ts.Close()

			httpClient := LegacyRateLimitedHTTPClient(&http.Client{Transport: &http.Transport{}}, 0, 0, time.Second, tc.parallel, map[int]bool{500: true}, tc.retries)
			cfg := Config{BaseURL: ts.URL + "/"}
			client, err := cfg.NewRESTClient(httpClient)
			if err != nil {
				t.Fatal(err)
			}

			// The deadline of the load is simulated by cancelling its context once the bulk endpoint has answered.
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			loaded := make(chan map[string][]*github.CustomPropertyValue, 1)
			go func() { loaded <- loadCustomPropertiesSnapshot(ctx, client, "org") }()
			select {
			case <-hit:
			case <-time.After(5 * time.Second):
				t.Fatal("the load never reached the bulk endpoint")
			}
			time.Sleep(100 * time.Millisecond)
			cancel()
			select {
			case snapshot := <-loaded:
				if snapshot != nil {
					t.Fatalf("got a snapshot of %d repositories, want none", len(snapshot))
				}
			case <-time.After(5 * time.Second):
				t.Fatal("the load is still waiting for the rate limit long after its deadline")
			}
			if got := bulk.Load(); got != 1 {
				t.Errorf("the bulk endpoint was requested %d times, want 1", got)
			}

			// The fallback of the readers is not held back by the cancelled load, nor by a lock it left behind.
			type read struct {
				props []*github.CustomPropertyValue
				err   error
			}
			fallback := make(chan read, 1)
			go func() {
				props, _, err := client.Repositories.GetAllCustomPropertyValues(context.Background(), "org", "r")
				fallback <- read{props, err}
			}()
			select {
			case got := <-fallback:
				if got.err != nil || len(got.props) != 1 || single.Load() != 1 {
					t.Errorf("per-repository read: props=%v err=%v requests=%d", got.props, got.err, single.Load())
				}
			case <-time.After(5 * time.Second):
				t.Fatal("the per-repository read after the cancelled load is blocked: the transport lock was not released")
			}
		})
	}
}

// A reader whose context is done stops waiting for the load of the snapshot and goes on to its own request, which
// fails with the error of its context; the load goes on and the other readers get the snapshot.
func TestCustomPropertiesSnapshotReaderStopsWaitingWhenItsContextIsDone(t *testing.T) {
	release := make(chan struct{})
	hit := make(chan struct{}, 1)
	var bulk, single atomic.Int64
	mux := http.NewServeMux()
	mux.HandleFunc("/orgs/org/properties/values", func(w http.ResponseWriter, r *http.Request) {
		bulk.Add(1)
		select {
		case hit <- struct{}{}:
		default:
		}
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		fmt.Fprint(w, `[{"repository_id":1,"repository_name":"Repo-1","repository_full_name":"org/Repo-1","properties":[{"property_name":"team","value":"snapshot"}]}]`)
	})
	mux.HandleFunc("/repos/org/", func(w http.ResponseWriter, r *http.Request) {
		single.Add(1)
		fmt.Fprint(w, `[{"property_name":"team","value":"single"}]`)
	})
	ts := httptest.NewServer(mux)
	defer ts.Close()
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()

	client := github.NewClient(nil)
	base, _ := url.Parse(ts.URL + "/")
	client.BaseURL = base
	owner := &Owner{name: "org", IsOrganization: true, v3client: client, cpCache: &customPropertiesCache{}}

	type result struct {
		team string
		err  error
	}
	read := func(ctx context.Context) <-chan result {
		out := make(chan result, 1)
		go func() {
			team, err := readTeamCtx(ctx, owner, "Repo-1", true)
			out <- result{team, err}
		}()
		return out
	}

	cancelled, cancel := context.WithCancel(context.Background())
	defer cancel()
	first := read(cancelled)
	select {
	case <-hit:
	case <-time.After(5 * time.Second):
		t.Fatal("the load never reached the bulk endpoint")
	}
	patient := read(context.Background())
	time.Sleep(100 * time.Millisecond)
	cancel()

	select {
	case got := <-first:
		if !errors.Is(got.err, context.Canceled) {
			t.Fatalf("the cancelled reader got team=%q err=%v, want an error wrapping %v", got.team, got.err, context.Canceled)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the cancelled reader is still waiting for the load")
	}
	select {
	case got := <-patient:
		t.Fatalf("the other reader did not wait for the load: team=%q err=%v", got.team, got.err)
	default:
	}

	close(release)
	select {
	case got := <-patient:
		if got.err != nil || got.team != "snapshot" {
			t.Errorf("the other reader got team=%q err=%v, want the value of the snapshot", got.team, got.err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the other reader never got the snapshot")
	}
	if got := bulk.Load(); got != 1 {
		t.Errorf("bulk requests = %d, want the one shared load", got)
	}
	if got := single.Load(); got != 0 {
		t.Errorf("per-repository requests = %d, want 0", got)
	}
}

// With the legacy serial transport the load of the snapshot holds the transport lock for as long as its request is
// in flight, and that transport takes the lock before it looks at the context. A reader cancelled meanwhile must
// return without sending its own request, or it would queue behind the load and stay blocked.
func TestCustomPropertiesSnapshotCancelledReaderDoesNotQueueBehindTheLoadOnTheLegacySerialTransport(t *testing.T) {
	release := make(chan struct{})
	var once sync.Once
	releaseLoad := func() { once.Do(func() { close(release) }) }
	hit := make(chan struct{}, 1)
	var bulk, single atomic.Int64
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v3/orgs/org/properties/values", func(w http.ResponseWriter, r *http.Request) {
		bulk.Add(1)
		select {
		case hit <- struct{}{}:
		default:
		}
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		fmt.Fprint(w, `[{"repository_id":1,"repository_name":"Repo-1","repository_full_name":"org/Repo-1","properties":[{"property_name":"team","value":"snapshot"}]}]`)
	})
	mux.HandleFunc("/api/v3/repos/org/", func(w http.ResponseWriter, r *http.Request) {
		single.Add(1)
		fmt.Fprint(w, `[{"property_name":"team","value":"single"}]`)
	})
	ts := httptest.NewServer(mux)
	defer ts.Close()
	defer releaseLoad()

	httpClient := LegacyRateLimitedHTTPClient(&http.Client{Transport: &http.Transport{}}, 0, 0, 0, false, nil, 0)
	cfg := Config{BaseURL: ts.URL + "/"}
	client, err := cfg.NewRESTClient(httpClient)
	if err != nil {
		t.Fatal(err)
	}
	owner := &Owner{name: "org", IsOrganization: true, v3client: client, cpCache: &customPropertiesCache{}}

	type result struct {
		team string
		err  error
	}
	read := func(ctx context.Context) <-chan result {
		out := make(chan result, 1)
		go func() {
			team, err := readTeamCtx(ctx, owner, "Repo-1", true)
			out <- result{team, err}
		}()
		return out
	}

	cancelled, cancel := context.WithCancel(context.Background())
	defer cancel()
	first := read(cancelled)
	select {
	case <-hit:
	case <-time.After(5 * time.Second):
		t.Fatal("the load never reached the bulk endpoint")
	}
	patient := read(context.Background())
	time.Sleep(100 * time.Millisecond)
	cancel()

	select {
	case got := <-first:
		if !errors.Is(got.err, context.Canceled) {
			t.Fatalf("the cancelled reader got team=%q err=%v, want an error wrapping %v", got.team, got.err, context.Canceled)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the cancelled reader is still blocked behind the load, which holds the lock of the transport")
	}
	if got := single.Load(); got != 0 {
		t.Errorf("per-repository requests = %d, want the cancelled reader to send none", got)
	}

	releaseLoad()
	select {
	case got := <-patient:
		if got.err != nil || got.team != "snapshot" {
			t.Errorf("the other reader got team=%q err=%v, want the value of the snapshot", got.team, got.err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the other reader never got the snapshot")
	}
	if got := bulk.Load(); got != 1 {
		t.Errorf("bulk requests = %d, want the one shared load", got)
	}
}
