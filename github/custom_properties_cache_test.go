package github

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/google/go-github/v81/github"
)

// cpServer stands in for GitHub: an organization listing of `repos` repositories paged by `perPage`, and the
// per-repository endpoint. Every repository has team=<name> set and an unset property `other` (null in the listing,
// absent from the per-repository answer), like the real endpoints.
type cpServer struct {
	*httptest.Server
	bulk, single atomic.Int64
	failBulk     atomic.Bool
	failPage     atomic.Int64 // listing page that fails, 0 for none
	repos        int
	perPage      int
	missing      map[string]bool // repositories left out of the listing
}

func newCPServer(t *testing.T, repos, perPage int) *cpServer {
	t.Helper()
	s := &cpServer{repos: repos, perPage: perPage, missing: map[string]bool{}}
	mux := http.NewServeMux()
	mux.HandleFunc("/orgs/org/properties/values", func(w http.ResponseWriter, r *http.Request) {
		s.bulk.Add(1)
		if s.failBulk.Load() {
			http.Error(w, `{"message":"boom"}`, http.StatusInternalServerError)
			return
		}
		page, _ := strconv.Atoi(r.URL.Query().Get("page"))
		if page == 0 {
			page = 1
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
				`{"repository_id":%d,"repository_name":%q,"repository_full_name":"org/%s","properties":[{"property_name":"team","value":%q},{"property_name":"other","value":null}]}`,
				i, name, name, "team-"+name))
		}
		if page*s.perPage < s.repos {
			next := url.URL{Path: r.URL.Path, RawQuery: fmt.Sprintf("page=%d&per_page=%d", page+1, s.perPage)}
			w.Header().Set("Link", fmt.Sprintf(`<%s%s>; rel="next"`, s.URL, next.String()))
		}
		fmt.Fprintf(w, "[%s]", strings.Join(items, ","))
	})
	mux.HandleFunc("/repos/org/", func(w http.ResponseWriter, r *http.Request) {
		s.single.Add(1)
		name := strings.Split(r.URL.Path, "/")[3]
		fmt.Fprintf(w, `[{"property_name":"team","value":%q}]`, "single-"+name)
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

// readTeam refreshes org:<repo> with a state that manages `team` and returns the value read ("" when the resource
// would be removed from the state).
func readTeam(t *testing.T, owner *Owner, repo string, useSnapshot bool) string {
	t.Helper()
	d := resourceGithubRepositoryCustomProperties().TestResourceData()
	d.SetId("org:" + repo)
	if err := d.Set("property", []any{map[string]any{"name": "team", "value": []any{"state"}}}); err != nil {
		t.Fatal(err)
	}
	if err := readGithubRepositoryCustomProperties(d, owner, useSnapshot); err != nil {
		t.Fatalf("read %s: %v", repo, err)
	}
	if d.Id() == "" {
		return ""
	}
	props := d.Get("property").(interface{ List() []any }).List()
	values := props[0].(map[string]any)["value"].(interface{ List() []any }).List()
	return values[0].(string)
}

func TestCustomPropertiesSnapshotServesConcurrentReadsWithOneLoad(t *testing.T) {
	s := newCPServer(t, 250, 100)
	owner := s.owner(t)

	var wg sync.WaitGroup
	results := make([]string, 250)
	sem := make(chan struct{}, 10) // Terraform's default parallelism
	for i := range results {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			results[i] = readTeam(t, owner, fmt.Sprintf("Repo-%d", i), true)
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

	// A managed property that is null in the listing must behave like one the per-repository endpoint omits: the
	// resource disappears from the state instead of failing to parse a nil value.
	d := resourceGithubRepositoryCustomProperties().TestResourceData()
	d.SetId("org:Repo-0")
	if err := d.Set("property", []any{map[string]any{"name": "other", "value": []any{"x"}}}); err != nil {
		t.Fatal(err)
	}
	if err := readGithubRepositoryCustomProperties(d, owner, true); err != nil {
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
	s := newCPServer(t, 5, 100)
	s.failBulk.Store(true)
	owner := s.owner(t)

	for i := 0; i < 5; i++ {
		repo := fmt.Sprintf("Repo-%d", i)
		if got, want := readTeam(t, owner, repo, true), "single-"+repo; got != want {
			t.Errorf("read %q, want %q", got, want)
		}
	}
	if s.bulk.Load() != 1 {
		t.Errorf("bulk requests = %d, want the failed load tried once", s.bulk.Load())
	}
	if s.single.Load() != 5 {
		t.Errorf("per-repository requests = %d, want 5", s.single.Load())
	}
}

func TestCustomPropertiesSnapshotDiscardsAPartialLoad(t *testing.T) {
	s := newCPServer(t, 250, 100)
	s.failPage.Store(2)
	owner := s.owner(t)

	// Repo-0 is on the first page, which loaded fine: it still must not be served from a partial snapshot.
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
	if err := readGithubRepositoryCustomProperties(d, other, true); err != nil {
		t.Fatal(err)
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
