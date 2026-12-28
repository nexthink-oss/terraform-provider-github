package github

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/go-github/v81/github"
	"github.com/hashicorp/terraform-plugin-sdk/v2/helper/schema"
	"github.com/hashicorp/terraform-plugin-sdk/v2/terraform"
)

// tgGrant is how the fake GitHub lists one team of a repository.
type tgGrant struct {
	Team       int64  `json:"id"`
	Permission string `json:"permission"`
	Source     string `json:"access_source,omitempty"`
}

// tgHold lets a test act while a listing is in flight, without guessing how long that takes.
type tgHold struct {
	arrived chan struct{} // receives one value per listing that reached the server
	release func()
	done    chan struct{}
}

// holdListings makes the server hold its listings until release is called.
func (s *tgServer) holdListings(t *testing.T) *tgHold {
	t.Helper()
	done := make(chan struct{})
	h := &tgHold{arrived: make(chan struct{}, 10), done: done, release: sync.OnceFunc(func() { close(done) })}
	t.Cleanup(h.release)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.hold = h
	return h
}

// tgWait returns the next value of ch, or fails the test when it does not come.
func tgWait[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
		panic("unreachable")
	}
}

// tgServer stands in for GitHub: the team listing of a repository and the endpoint of a single grant. The single
// endpoint always answers with the role `triage`, so a test can tell which of the two a read used.
type tgServer struct {
	*httptest.Server

	mu         sync.Mutex
	grants     map[string][]tgGrant
	perPage    int
	listStatus int
	listDelay  time.Duration
	hold       *tgHold // when set, listings do not answer until it is released
	limited    int     // listings to refuse because the primary rate limit is exhausted, for up to 2 s
	renamed    map[string]string
	single     int // status of the single endpoint, 200 when 0
	repoStatus int // status of the repository endpoint, 200 when 0
	teamStatus int // status of the team endpoint, 200 when 0
	deleteCode int
	deleteMsg  string
	deletable  string // repository whose grants can be deleted whatever deleteCode says
	lists      map[string]int
	singles    int
	deletes    []string
	puts       []string
}

func newTGServer(t *testing.T) *tgServer {
	t.Helper()
	s := &tgServer{grants: map[string][]tgGrant{}, renamed: map[string]string{}, lists: map[string]int{}, perPage: 100}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /repos/org/{repo}/teams", func(w http.ResponseWriter, r *http.Request) {
		repo := r.PathValue("repo")
		s.mu.Lock()
		s.lists[repo]++
		status, delay, to, all, perPage := s.listStatus, s.listDelay, s.renamed[repo], s.grants[repo], s.perPage
		limited, hold := s.limited > 0, s.hold
		s.limited--
		s.mu.Unlock()
		time.Sleep(delay)
		if hold != nil {
			hold.arrived <- struct{}{}
			select {
			case <-hold.done:
			case <-r.Context().Done():
				return
			}
		}
		if limited {
			w.Header().Set("X-RateLimit-Limit", "1")
			w.Header().Set("X-RateLimit-Remaining", "0")
			w.Header().Set("X-RateLimit-Reset", strconv.FormatInt(time.Now().Unix()+2, 10))
			http.Error(w, `{"message":"API rate limit exceeded"}`, http.StatusForbidden)
			return
		}
		if r.Header.Get("If-None-Match") != "" {
			http.Error(w, `{"message":"the list has no ETag in the state"}`, http.StatusBadRequest)
			return
		}
		if to != "" {
			http.Redirect(w, r, "/repos/org/"+to+"/teams", http.StatusMovedPermanently)
			return
		}
		if status != 0 {
			http.Error(w, `{"message":"refused"}`, status)
			return
		}
		page, _ := strconv.Atoi(r.URL.Query().Get("page"))
		page = max(page, 1)
		from, end := min((page-1)*perPage, len(all)), min(page*perPage, len(all))
		if end < len(all) {
			w.Header().Set("Link", fmt.Sprintf(`<%s%s?page=%d>; rel="next"`, s.URL, r.URL.Path, page+1))
		}
		_ = json.NewEncoder(w).Encode(all[from:end])
	})
	mux.HandleFunc("GET /repos/org/{repo}", func(w http.ResponseWriter, r *http.Request) {
		if to := s.renamed[r.PathValue("repo")]; to != "" {
			http.Redirect(w, r, "/repos/org/"+to, http.StatusMovedPermanently)
			return
		}
		if s.repoStatus != 0 {
			http.Error(w, `{"message":"repository"}`, s.repoStatus)
			return
		}
		fmt.Fprintf(w, `{"name":%q}`, r.PathValue("repo"))
	})
	mux.HandleFunc("GET /organizations/1/team/{team}", func(w http.ResponseWriter, r *http.Request) {
		if s.teamStatus != 0 {
			http.Error(w, `{"message":"team"}`, s.teamStatus)
			return
		}
		fmt.Fprintf(w, `{"id":%s}`, r.PathValue("team"))
	})
	mux.HandleFunc("/organizations/1/team/{team}/repos/org/{repo}", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		switch r.Method {
		case http.MethodPut:
			s.puts = append(s.puts, r.PathValue("repo"))
			w.WriteHeader(http.StatusNoContent)
		case http.MethodDelete:
			s.deletes = append(s.deletes, r.PathValue("repo"))
			if s.deleteCode != 0 && r.PathValue("repo") != s.deletable {
				http.Error(w, fmt.Sprintf(`{"message":%q}`, s.deleteMsg), s.deleteCode)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		default:
			s.singles++
			if s.single != 0 {
				http.Error(w, `{"message":"single"}`, s.single)
				return
			}
			if r.Header.Get("If-None-Match") == "old" {
				w.WriteHeader(http.StatusNotModified)
				return
			}
			w.Header().Set("ETag", "new")
			fmt.Fprintf(w, `{"name":%q,"role_name":"triage"}`, r.PathValue("repo"))
		}
	})
	s.Server = httptest.NewServer(mux)
	t.Cleanup(s.Close)
	return s
}

func (s *tgServer) owner() *Owner {
	client := github.NewClient(nil)
	client.BaseURL, _ = url.Parse(s.URL + "/")
	return &Owner{name: "org", id: 1, IsOrganization: true, v3client: client, teamGrants: &teamGrantsCache{}}
}

// ownerWithTransport uses the transport of the provider: ETag, rate limit and retries.
func (s *tgServer) ownerWithTransport() *Owner {
	owner := s.owner()
	httpClient := &http.Client{Transport: http.DefaultTransport.(*http.Transport).Clone()}
	client := github.NewClient(LegacyRateLimitedHTTPClient(httpClient, 0, 0, 0, true, map[int]bool{http.StatusForbidden: true}, 1))
	client.BaseURL = owner.v3client.BaseURL
	owner.v3client = client
	return owner
}

// counts returns how many listings and single reads were served.
func (s *tgServer) counts() (lists, singles int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, n := range s.lists {
		lists += n
	}
	return lists, s.singles
}

func (s *tgServer) wantCounts(t *testing.T, lists, singles int) {
	t.Helper()
	if l, n := s.counts(); l != lists || n != singles {
		t.Errorf("got %d listings and %d single reads, want %d and %d", l, n, lists, singles)
	}
}

func tgState(team int64, repo string) *terraform.InstanceState {
	id := fmt.Sprintf("%d:%s", team, repo)
	return &terraform.InstanceState{ID: id, Attributes: map[string]string{
		"id": id, "team_id": strconv.FormatInt(team, 10), "repository": repo, "permission": "state", "etag": "old",
	}}
}

// tgRefresh refreshes a grant as Terraform does and returns its permission, or "" when it left the state.
func tgRefresh(ctx context.Context, owner *Owner, team int64, repo string) (string, error) {
	state, diags := resourceGithubTeamRepository().RefreshWithoutUpgrade(ctx, tgState(team, repo), owner)
	if diags.HasError() {
		return "", fmt.Errorf("%s", diags[0].Summary)
	}
	if state == nil || state.ID == "" {
		return "", nil
	}
	return state.Attributes["permission"], nil
}

func wantPermission(t *testing.T, owner *Owner, team int64, repo, want string) {
	t.Helper()
	got, err := tgRefresh(context.Background(), owner, team, repo)
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Errorf("team %d on %s: got permission %q, want %q", team, repo, got, want)
	}
}

func TestTeamGrantsListedOncePerRepository(t *testing.T) {
	s := newTGServer(t)
	s.grants["a"] = []tgGrant{{1, "push", "direct"}, {2, "Manage", "direct"}, {3, "pull", "direct"}}
	s.grants["b"] = []tgGrant{{1, "admin", "direct"}}
	owner := s.owner()

	wantPermission(t, owner, 1, "a", "push")
	wantPermission(t, owner, 2, "a", "Manage")
	wantPermission(t, owner, 3, "a", "pull")
	wantPermission(t, owner, 1, "b", "admin")
	s.wantCounts(t, 2, 0)
}

func TestTeamGrantsConcurrentReadersShareOneListing(t *testing.T) {
	s := newTGServer(t)
	s.listDelay = 50 * time.Millisecond
	for i := range int64(20) {
		s.grants["a"] = append(s.grants["a"], tgGrant{i + 1, "push", "direct"})
	}
	owner := s.owner()
	var wg sync.WaitGroup
	for i := range int64(20) {
		wg.Go(func() {
			if got, err := tgRefresh(context.Background(), owner, i+1, "a"); err != nil || got != "push" {
				t.Errorf("team %d: got %q, %v", i+1, got, err)
			}
		})
	}
	wg.Wait()
	s.wantCounts(t, 1, 0)
}

func TestTeamGrantsReadsEveryPage(t *testing.T) {
	s := newTGServer(t)
	s.perPage = 2
	s.grants["a"] = []tgGrant{{1, "push", "direct"}, {2, "push", "direct"}, {3, "pull", "direct"}}
	owner := s.owner()
	wantPermission(t, owner, 3, "a", "pull")
	wantPermission(t, owner, 1, "a", "push")
	s.wantCounts(t, 2, 0)
}

// Only a direct grant is what the resource manages: anything else is decided by the endpoint of the single grant.
func TestTeamGrantsFallBackToSingleRead(t *testing.T) {
	for name, listed := range map[string][]tgGrant{
		"not listed":        {{9, "push", "direct"}},
		"organization role": {{1, "push", "organization"}, {9, "push", "direct"}},
		"no permission":     {{1, "", "direct"}, {9, "push", "direct"}},
	} {
		t.Run(name, func(t *testing.T) {
			s := newTGServer(t)
			s.grants["a"] = listed
			owner := s.owner()
			wantPermission(t, owner, 1, "a", "triage")
			wantPermission(t, owner, 9, "a", "push")
			s.wantCounts(t, 1, 1)
		})
	}
}

func TestTeamGrantsGrantGoneIsRemovedFromState(t *testing.T) {
	s := newTGServer(t)
	s.grants["a"] = []tgGrant{{9, "push", "direct"}}
	s.single = http.StatusNotFound
	wantPermission(t, s.owner(), 1, "a", "")
}

// A server that does not report how a team got its access cannot be served from the listing.
func TestTeamGrantsWithoutAccessSource(t *testing.T) {
	s := newTGServer(t)
	s.grants["a"] = []tgGrant{{1, "push", ""}}
	wantPermission(t, s.owner(), 1, "a", "triage")
}

// GitHub redirects the old name of a renamed repository. Only the single read learns the new name.
func TestTeamGrantsRenamedRepositoryUsesSingleRead(t *testing.T) {
	s := newTGServer(t)
	s.renamed["old"] = "new"
	s.grants["new"] = []tgGrant{{1, "push", "direct"}}
	wantPermission(t, s.owner(), 1, "old", "triage")
}

// With retries, a refused listing costs several requests. It must not be tried for every repository.
func TestTeamGrantsStopsListingAfterRepeatedFailures(t *testing.T) {
	s := newTGServer(t)
	s.listStatus = http.StatusForbidden
	owner := s.owner()
	for i := range 10 {
		wantPermission(t, owner, 1, fmt.Sprintf("r%d", i), "triage")
	}
	s.wantCounts(t, 3, 10)
}

func TestTeamGrantsKeepsListingAfterIsolatedFailures(t *testing.T) {
	s := newTGServer(t)
	owner := s.owner()
	for i := range 5 {
		s.mu.Lock()
		s.listStatus = http.StatusNotFound
		s.mu.Unlock()
		wantPermission(t, owner, 1, fmt.Sprintf("gone%d", i), "triage")

		repo := fmt.Sprintf("ok%d", i)
		s.mu.Lock()
		s.listStatus = 0
		s.grants[repo] = []tgGrant{{1, "push", "direct"}}
		s.mu.Unlock()
		wantPermission(t, owner, 1, repo, "push")
	}
	s.wantCounts(t, 10, 5)
}

// A renamed or deleted repository says nothing about the others, however many there are.
func TestTeamGrantsKeepsListingAfterRepositorySpecificFailures(t *testing.T) {
	for name, breakRepo := range map[string]func(*tgServer, string){
		"renamed": func(s *tgServer, repo string) { s.renamed[repo] = "new" },
		"deleted": func(s *tgServer, _ string) { s.listStatus, s.repoStatus = http.StatusNotFound, http.StatusNotFound },
	} {
		t.Run(name, func(t *testing.T) {
			s := newTGServer(t)
			owner := s.owner()
			for i := range 5 {
				repo := fmt.Sprintf("r%d", i)
				breakRepo(s, repo)
				wantPermission(t, owner, 1, repo, "triage")
			}
			s.listStatus, s.repoStatus = 0, 0
			s.grants["ok"] = []tgGrant{{1, "push", "direct"}}
			wantPermission(t, owner, 1, "ok", "push")
		})
	}
}

// An outage or an exhausted rate limit passes. Listings run in parallel, so one moment can fail several of them.
func TestTeamGrantsKeepsListingAfterTemporaryFailures(t *testing.T) {
	for name, fail := range map[string]func(*tgServer){
		"server error": func(s *tgServer) { s.listStatus = http.StatusBadGateway },
		"too many":     func(s *tgServer) { s.listStatus = http.StatusTooManyRequests },
		"rate limit":   func(s *tgServer) { s.limited = 5 },
	} {
		t.Run(name, func(t *testing.T) {
			s := newTGServer(t)
			owner := s.owner()
			owner.v3client.DisableRateLimitCheck = true // so that every request reaches the server
			fail(s)
			for i := range 5 {
				wantPermission(t, owner, 1, fmt.Sprintf("r%d", i), "triage")
			}
			s.listStatus, s.limited = 0, 0
			s.grants["ok"] = []tgGrant{{1, "push", "direct"}}
			wantPermission(t, owner, 1, "ok", "push")
		})
	}
}

// GitHub also answers 404 when the token may not list the teams of a repository that it can read.
func TestTeamGrantsStopsListingWhenTheListIsHidden(t *testing.T) {
	s := newTGServer(t)
	s.listStatus = http.StatusNotFound
	owner := s.owner()
	for i := range 10 {
		wantPermission(t, owner, 1, fmt.Sprintf("r%d", i), "triage")
	}
	s.wantCounts(t, 3, 10)
}

// The ETag belongs to the permission of the last single read. Kept with another permission, a later 304 would confirm
// a value that GitHub never sent with it.
func TestTeamGrantsClearsTheETagOfAChangedPermission(t *testing.T) {
	for listed, wantETag := range map[string]string{"push": "", "state": "old"} {
		t.Run(listed, func(t *testing.T) {
			s := newTGServer(t)
			s.grants["a"] = []tgGrant{{1, listed, "direct"}}
			state, diags := resourceGithubTeamRepository().RefreshWithoutUpgrade(context.Background(), tgState(1, "a"), s.owner())
			if diags.HasError() {
				t.Fatal(diags[0].Summary)
			}
			if got := state.Attributes["etag"]; got != wantETag {
				t.Errorf("got etag %q, want %q", got, wantETag)
			}
			s.wantCounts(t, 1, 0)
		})
	}
}

func TestTeamGrantsReaderStopsWaitingWithItsContext(t *testing.T) {
	s := newTGServer(t)
	hold := s.holdListings(t)
	s.grants["a"] = []tgGrant{{1, "push", "direct"}, {2, "push", "direct"}}
	owner := s.owner()
	read := func(ctx context.Context, team int64) <-chan error {
		done := make(chan error, 1)
		go func() {
			_, err := tgRefresh(ctx, owner, team, "a")
			done <- err
		}()
		return done
	}

	first := read(context.Background(), 1)
	tgWait(t, hold.arrived, "the listing of the first reader")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := tgWait(t, read(ctx, 2), "the cancelled read, with the listing still in flight"); err == nil {
		t.Error("a cancelled read must fail")
	}
	hold.release()
	if err := tgWait(t, first, "the first reader"); err != nil {
		t.Errorf("the other reader must not be affected: %s", err)
	}
	s.wantCounts(t, 1, 0)
}

// After a write the listing is stale for that repository only.
func TestTeamGrantsWriteDisablesTheListingOfItsRepository(t *testing.T) {
	writes := map[string]func(*Owner) error{
		"update": func(o *Owner) error {
			r := resourceGithubTeamRepository()
			return resourceGithubTeamRepositoryUpdate(r.Data(tgState(1, "a")), o)
		},
		"create": func(o *Owner) error {
			r := resourceGithubTeamRepository()
			return resourceGithubTeamRepositoryCreate(r.Data(tgState(1, "a")), o)
		},
		"delete": func(o *Owner) error {
			r := resourceGithubTeamRepository()
			return resourceGithubTeamRepositoryDelete(r.Data(tgState(1, "a")), o)
		},
		"collaborators": func(o *Owner) error {
			return matchTeamCollaborators("a", nil, []teamCollaborator{{teamID: 1, permission: "push"}}, o)
		},
	}
	for name, write := range writes {
		t.Run(name, func(t *testing.T) {
			s := newTGServer(t)
			s.grants["a"] = []tgGrant{{1, "push", "direct"}, {2, "push", "direct"}}
			s.grants["b"] = []tgGrant{{1, "push", "direct"}}
			owner := s.owner()
			wantPermission(t, owner, 2, "a", "push")
			wantPermission(t, owner, 1, "b", "push")
			if err := write(owner); err != nil {
				t.Fatal(err)
			}
			wantPermission(t, owner, 2, "a", "triage")
			wantPermission(t, owner, 1, "b", "push")
		})
	}
}

// A wait for the rate limit can take an hour, longer than the default read timeout of the SDK (20 minutes).
func TestTeamRepositoryReadOutlastsTheReadTimeout(t *testing.T) {
	s := newTGServer(t)
	s.limited = 1
	s.grants["a"] = []tgGrant{{1, "push", "direct"}}
	r := resourceGithubTeamRepository()
	timeout := 100 * time.Millisecond
	prior := tgState(1, "a")
	if err := (&schema.ResourceTimeout{Read: &timeout}).StateEncode(prior); err != nil {
		t.Fatal(err)
	}
	state, diags := r.RefreshWithoutUpgrade(context.Background(), prior, s.ownerWithTransport())
	if diags.HasError() {
		t.Fatal(diags[0].Summary)
	}
	if got := state.Attributes["permission"]; got != "push" {
		t.Errorf("got permission %q, want push", got)
	}
	s.wantCounts(t, 2, 0)
}

// The ETag of the state goes with the single read only, and a 304 leaves the state as it is.
func TestTeamRepositoryReadSendsTheETagOfTheState(t *testing.T) {
	s := newTGServer(t)
	s.grants["a"] = []tgGrant{{9, "push", "direct"}}
	owner := s.ownerWithTransport()
	wantPermission(t, owner, 1, "a", "state")
	wantPermission(t, owner, 9, "a", "push")
	s.wantCounts(t, 1, 1)
}

// A refused listing is retried by the transport, and each retry reaches GitHub.
func TestTeamGrantsStopsListingWithRetries(t *testing.T) {
	s := newTGServer(t)
	s.listStatus = http.StatusForbidden
	owner := s.ownerWithTransport()
	for i := range 5 {
		wantPermission(t, owner, 1, fmt.Sprintf("r%d", i), "state")
	}
	s.wantCounts(t, 6, 5)
}

func TestTeamRepositoryImportUsesSingleRead(t *testing.T) {
	s := newTGServer(t)
	s.grants["a"] = []tgGrant{{1, "push", "direct"}}
	state, diags := resourceGithubTeamRepository().RefreshWithoutUpgrade(context.Background(), &terraform.InstanceState{ID: "1:a"}, s.ownerWithTransport())
	if diags.HasError() {
		t.Fatal(diags[0].Summary)
	}
	for key, want := range map[string]string{"team_id": "1", "repository": "a", "permission": "triage", "etag": "new"} {
		if got := state.Attributes[key]; got != want {
			t.Errorf("got %s %q, want %q", key, got, want)
		}
	}
	s.wantCounts(t, 0, 1)
}

// The first reader lists the teams for the others. When it is cancelled they read their own grant.
func TestTeamGrantsCancelledFirstReader(t *testing.T) {
	s := newTGServer(t)
	hold := s.holdListings(t)
	s.grants["a"] = []tgGrant{{1, "push", "direct"}, {2, "push", "direct"}}
	s.grants["b"] = []tgGrant{{1, "push", "direct"}}
	owner := s.owner()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	first := make(chan error, 1)
	go func() {
		_, err := tgRefresh(ctx, owner, 1, "a")
		first <- err
	}()
	tgWait(t, hold.arrived, "the listing of the first reader")
	cancel()
	// Whether this reader comes before or after the end of the cancelled listing, it must read its own grant.
	wantPermission(t, owner, 2, "a", "triage")
	if err := tgWait(t, first, "the cancelled reader"); err == nil {
		t.Error("a cancelled read must fail")
	}
	hold.release()
	wantPermission(t, owner, 1, "b", "push")
	if owner.teamGrants.failures != 0 {
		t.Error("a cancelled listing must not count as a failure")
	}
}

func TestTeamRepositoryReadReportsErrors(t *testing.T) {
	s := newTGServer(t)
	s.single = http.StatusInternalServerError
	owner := s.owner()
	owner.teamGrants = nil
	if _, err := tgRefresh(context.Background(), owner, 1, "a"); err == nil {
		t.Error("a failed read must be an error, not an unchanged state")
	}
}

// A grant may leave the state only when GitHub confirms that it is gone.
func TestTeamRepositoryDelete(t *testing.T) {
	const notFound = "Not Found"
	other := tgGrant{9, "push", "direct"}
	for name, tc := range map[string]struct {
		setup       func(*tgServer)
		wantErr     string
		wantDeletes string
	}{
		"deleted": {setup: func(*tgServer) {}},
		"already gone": {setup: func(s *tgServer) {
			s.deleteCode, s.deleteMsg = http.StatusNotFound, notFound
			s.grants["a"] = []tgGrant{other}
		}},
		// GitHub lists only the teams that the token can see: a secret team may be missing and still have access.
		"team not visible": {wantErr: notFound, setup: func(s *tgServer) {
			s.deleteCode, s.deleteMsg = http.StatusNotFound, notFound
			s.grants["a"] = []tgGrant{other}
			s.teamStatus = http.StatusNotFound
		}},
		"team unreadable": {wantErr: notFound, setup: func(s *tgServer) {
			s.deleteCode, s.deleteMsg = http.StatusNotFound, notFound
			s.grants["a"] = []tgGrant{other}
			s.teamStatus = http.StatusInternalServerError
		}},
		"still granted": {wantErr: notFound, setup: func(s *tgServer) {
			s.deleteCode, s.deleteMsg = http.StatusNotFound, notFound
			s.grants["a"] = []tgGrant{other, {1, "push", "direct"}}
		}},
		"listed with other access": {wantErr: notFound, setup: func(s *tgServer) {
			s.deleteCode, s.deleteMsg = http.StatusNotFound, notFound
			s.grants["a"] = []tgGrant{other, {1, "push", "organization"}}
		}},
		"list refused": {wantErr: notFound, setup: func(s *tgServer) {
			s.deleteCode, s.deleteMsg = http.StatusNotFound, notFound
			s.listStatus = http.StatusForbidden
		}},
		"repository not found": {wantErr: notFound, setup: func(s *tgServer) {
			s.deleteCode, s.deleteMsg = http.StatusNotFound, notFound
			s.repoStatus = http.StatusNotFound
		}},
		"repository unreadable": {wantErr: notFound, setup: func(s *tgServer) {
			s.deleteCode, s.deleteMsg = http.StatusNotFound, notFound
			s.repoStatus = http.StatusInternalServerError
		}},
		"renamed": {wantDeletes: "a new", setup: func(s *tgServer) {
			s.deleteCode, s.deleteMsg = http.StatusNotFound, notFound
			s.renamed["a"], s.deletable = "new", "new"
		}},
		"renamed and already gone": {wantDeletes: "a new", setup: func(s *tgServer) {
			s.deleteCode, s.deleteMsg = http.StatusNotFound, notFound
			s.renamed["a"] = "new"
			s.grants["new"] = []tgGrant{other}
		}},
		"renamed and still granted": {wantErr: notFound, wantDeletes: "a new", setup: func(s *tgServer) {
			s.deleteCode, s.deleteMsg = http.StatusNotFound, notFound
			s.renamed["a"] = "new"
			s.grants["new"] = []tgGrant{{1, "push", "direct"}}
		}},
		"archived": {wantErr: "archived", setup: func(s *tgServer) {
			s.deleteCode, s.deleteMsg = http.StatusForbidden, "Repository was archived so is read-only."
		}},
		"refused": {wantErr: "Must have admin rights", setup: func(s *tgServer) {
			s.deleteCode, s.deleteMsg = http.StatusForbidden, "Must have admin rights"
		}},
	} {
		t.Run(name, func(t *testing.T) {
			s := newTGServer(t)
			tc.setup(s)
			r := resourceGithubTeamRepository()
			err := resourceGithubTeamRepositoryDelete(r.Data(tgState(1, "a")), s.owner())
			if tc.wantErr == "" && err != nil {
				t.Fatalf("unexpected error: %s", err)
			}
			if tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
				t.Fatalf("got error %v, want one with %q", err, tc.wantErr)
			}
			if got, want := strings.Join(s.deletes, " "), cmp.Or(tc.wantDeletes, "a"); got != want {
				t.Errorf("got deletes on %q, want %q", got, want)
			}
		})
	}
	t.Run("no response", func(t *testing.T) {
		s := newTGServer(t)
		owner := s.owner()
		s.Close()
		r := resourceGithubTeamRepository()
		if err := resourceGithubTeamRepositoryDelete(r.Data(tgState(1, "a")), owner); err == nil {
			t.Error("a connection error must be returned")
		}
	})
}

// tgRenamedState is a grant of a repository renamed from old to new: the ID keeps the old name. The tests below give
// the old name to another repository.
func tgRenamedState() *terraform.InstanceState {
	state := tgState(1, "old")
	state.Attributes["repository"] = "new"
	return state
}

func TestTeamRepositoryRefreshAndDeleteOfAReusedName(t *testing.T) {
	for name, tc := range map[string]struct {
		listed []tgGrant // teams of the renamed repository
		want   string
	}{
		"from the list": {listed: []tgGrant{{1, "push", "direct"}}, want: "push"},
		"single read":   {listed: []tgGrant{{1, "push", "organization"}}, want: "triage"},
	} {
		t.Run(name, func(t *testing.T) {
			s := newTGServer(t)
			s.grants["old"] = []tgGrant{{1, "admin", "direct"}}
			s.grants["new"] = tc.listed
			owner := s.owner()
			state, diags := resourceGithubTeamRepository().RefreshWithoutUpgrade(context.Background(), tgRenamedState(), owner)
			if diags.HasError() {
				t.Fatal(diags[0].Summary)
			}
			if repo, permission := state.Attributes["repository"], state.Attributes["permission"]; repo != "new" || permission != tc.want {
				t.Errorf("got permission %q on %q, want %s on new", permission, repo, tc.want)
			}
			if err := resourceGithubTeamRepositoryDelete(resourceGithubTeamRepository().Data(state), owner); err != nil {
				t.Fatal(err)
			}
			if got := strings.Join(s.deletes, " "); got != "new" {
				t.Errorf("got deletes on %q, want new", got)
			}
		})
	}
}

func TestTeamRepositoryDeleteOfAReusedName(t *testing.T) {
	s := newTGServer(t)
	s.deleteCode, s.deleteMsg = http.StatusNotFound, "Not Found"
	s.grants["old"] = []tgGrant{{9, "push", "direct"}}
	s.grants["new"] = []tgGrant{{1, "push", "direct"}}
	err := resourceGithubTeamRepositoryDelete(resourceGithubTeamRepository().Data(tgRenamedState()), s.owner())
	if err == nil {
		t.Error("the grant still exists in the renamed repository, so the 404 must be returned")
	}
	if got := strings.Join(s.deletes, " "); got != "new" {
		t.Errorf("got deletes on %q, want new", got)
	}
}

func TestTeamRepositoryUpdateOfAReusedName(t *testing.T) {
	s := newTGServer(t)
	d := resourceGithubTeamRepository().Data(tgRenamedState())
	if err := resourceGithubTeamRepositoryUpdate(d, s.owner()); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(s.puts, " "); got != "new" {
		t.Errorf("got updates on %q, want new", got)
	}
	if d.Id() != "1:new" {
		t.Errorf("got ID %q, want 1:new", d.Id())
	}
}

// The write was confirmed, so a read that fails or does not see the grant yet must not lose or taint it.
func TestTeamRepositoryWriteSurvivesTheReadAfterIt(t *testing.T) {
	r := resourceGithubTeamRepository()
	for name, tc := range map[string]struct {
		write   func(*schema.ResourceData, any) error
		single  int
		wantErr bool
	}{
		"create, read fails":      {write: resourceGithubTeamRepositoryCreate, single: http.StatusInternalServerError},
		"create, not visible yet": {write: resourceGithubTeamRepositoryCreate, single: http.StatusNotFound},
		// An error from update does not taint the grant.
		"update, read fails":      {write: resourceGithubTeamRepositoryUpdate, single: http.StatusInternalServerError, wantErr: true},
		"update, not visible yet": {write: resourceGithubTeamRepositoryUpdate, single: http.StatusNotFound},
	} {
		t.Run(name, func(t *testing.T) {
			s := newTGServer(t)
			s.single = tc.single
			d := r.Data(tgState(1, "a"))
			if err := d.Set("permission", "push"); err != nil {
				t.Fatal(err)
			}
			if err := tc.write(d, s.owner()); (err != nil) != tc.wantErr {
				t.Errorf("got error %v, want one: %v", err, tc.wantErr)
			}
			if d.Id() != "1:a" || d.Get("repository") != "a" || d.Get("permission") != "push" {
				t.Errorf("got ID %q, %q on %q, want 1:a, push on a", d.Id(), d.Get("permission"), d.Get("repository"))
			}
			if got := d.Get("etag"); got != "" {
				t.Errorf("got etag %q, want none: it belongs to the permission before the write", got)
			}
		})
	}
}

// The permission changes from A to B with Terraform and back to A outside it, so GitHub sends the ETag of A again.
func TestTeamRepositoryWriteDropsTheOldETag(t *testing.T) {
	s := newTGServer(t)
	owner := s.ownerWithTransport()
	r := resourceGithubTeamRepository()
	d := r.Data(tgState(1, "a"))
	if err := d.Set("permission", "push"); err != nil {
		t.Fatal(err)
	}
	s.single = http.StatusNotFound
	if err := resourceGithubTeamRepositoryUpdate(d, owner); err != nil {
		t.Fatal(err)
	}
	s.single = 0
	state, diags := r.RefreshWithoutUpgrade(context.Background(), d.State(), owner)
	if diags.HasError() {
		t.Fatal(diags[0].Summary)
	}
	if got := state.Attributes["permission"]; got != "triage" {
		t.Errorf("got permission %q, want triage, the one in GitHub", got)
	}
}
