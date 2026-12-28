package github

import (
	"context"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gofri/go-github-ratelimit/v2/github_ratelimit/github_primary_ratelimit"
	"github.com/google/go-github/v81/github"
)

const (
	// customPropertiesLoadAttempts is how many times a page of the listing is requested before the load is given up.
	// The load is never retried afterwards, so a transient error must not cost the whole run its snapshot. It counts
	// attempts of this loop: the retry transport of the provider (max_retries) sits below it and multiplies the
	// requests actually sent for 5xx answers.
	customPropertiesLoadAttempts = 3
	// customPropertiesLoadTimeout bounds the whole load, which does not follow the context of the reader that triggers it.
	// The HTTP client has no timeout of its own, so this is what stops a hung connection from blocking every reader.
	// A wait for a rate limit longer than this ends the load, with the modern rate limiter and with the legacy
	// transport (whose waits and retry backoff follow the context of the request), and the readers go to the
	// repository endpoint. The one wait it cannot end is the legacy serial lock: a request queued behind another one
	// that is sleeping on a rate limit keeps waiting for the lock.
	customPropertiesLoadTimeout = 10 * time.Minute
)

// customPropertiesRetryDelay is the wait before the given retry (1 for the first). A variable so tests do not sleep.
var customPropertiesRetryDelay = func(retry int) time.Duration { return time.Duration(retry) * 2 * time.Second }

// customPropertiesCache is a snapshot of the custom property values of every repository of the organization, read
// with one paginated call to GET /orgs/{org}/properties/values (100 repositories per request) instead of one
// GET /repos/{owner}/{repo}/properties/values per repository. It serves the refresh read of
// github_repository_custom_properties only.
//
// Rules that keep it equivalent to the per-repository read:
//   - It is loaded lazily, once per provider process: the first reader starts the load and every reader waits for it,
//     so concurrent refreshes cost one load and not one per worker.
//   - The load does not use the context of the reader that triggers it: that reader being cancelled must not leave
//     every other reader without a snapshot. Each reader stops waiting for the load with its own context.
//   - Entries whose value is null are dropped. The organization endpoint lists every organization property for every
//     repository (null when unset), while the repository endpoint lists only the properties that are set.
//   - It is a snapshot: any custom property write made through this provider disables it for the rest of the
//     process, and every later read goes to the repository endpoint. Create and Update read back with the
//     repository endpoint regardless.
//   - It is only a shortcut: a repository missing from the snapshot, a failed load, an owner other than the
//     organization of the provider, and a disabled cache all fall back to the per-repository read. Each fallback is
//     logged at [DEBUG], so a run that lost the shortcut can be told from one that never had it.
//
// The zero value is ready to use. A nil *customPropertiesCache means "no cache" (tests build Owner literals).
type customPropertiesCache struct {
	once     sync.Once
	loaded   chan struct{} // closed when the load is over; created by once, written to byRepo before it is closed
	byRepo   map[string][]*github.CustomPropertyValue
	disabled atomic.Bool
}

// disable stops serving reads from the snapshot. Call it before a custom property write.
func (c *customPropertiesCache) disable() {
	if c != nil {
		c.disabled.Store(true)
	}
}

// customPropertiesFromSnapshot returns the properties of a repository from the snapshot of the provider's
// organization. ok is false when the caller must read the repository itself.
func (o *Owner) customPropertiesFromSnapshot(ctx context.Context, client *github.Client, owner, repoName string) (props []*github.CustomPropertyValue, ok bool) {
	switch {
	case o.cpCache == nil:
		return nil, false
	case !o.IsOrganization:
		log.Printf("[DEBUG] Custom properties of %s/%s read from the repository: the provider owner %q is not known to be an organization", owner, repoName, o.name)
		return nil, false
	case !strings.EqualFold(owner, o.name):
		log.Printf("[DEBUG] Custom properties of %s/%s read from the repository: the owner is not the provider organization %q", owner, repoName, o.name)
		return nil, false
	}
	return o.cpCache.lookup(ctx, client, owner, repoName)
}

// lookup returns the properties of a repository from the snapshot, loading it on first use. c must not be nil:
// the caller (customPropertiesFromSnapshot) checks.
//
// ctx only bounds the wait of this reader: when it is done before the load is, lookup returns ok=false and the
// reader goes on to its own request, which fails at once with the error of ctx. The load itself is not affected and
// keeps serving the other readers.
func (c *customPropertiesCache) lookup(ctx context.Context, client *github.Client, org, repoName string) (props []*github.CustomPropertyValue, ok bool) {
	if c.disabled.Load() {
		log.Printf("[DEBUG] Custom properties of %s/%s read from the repository: the snapshot was disabled by a write", org, repoName)
		return nil, false
	}
	c.once.Do(func() {
		c.loaded = make(chan struct{})
		go func() {
			defer close(c.loaded)
			loadCtx, cancel := context.WithTimeout(context.Background(), customPropertiesLoadTimeout)
			defer cancel()
			c.byRepo = loadCustomPropertiesSnapshot(loadCtx, client, org)
		}()
	})
	select {
	case <-c.loaded:
	case <-ctx.Done():
		log.Printf("[DEBUG] Custom properties of %s/%s read from the repository: the read was cancelled while waiting for the snapshot to load", org, repoName)
		return nil, false
	}
	if c.byRepo == nil {
		return nil, false
	}
	if c.disabled.Load() {
		log.Printf("[DEBUG] Custom properties of %s/%s read from the repository: the snapshot was disabled by a write", org, repoName)
		return nil, false
	}
	props, ok = c.byRepo[strings.ToLower(repoName)]
	if !ok {
		log.Printf("[DEBUG] Custom properties of %s/%s read from the repository: it is not in the bulk snapshot", org, repoName)
	}
	return props, ok
}

// loadCustomPropertiesSnapshot pages through the organization endpoint. It returns nil on any error (a partial
// snapshot is never used and the load is not retried): the readers then use the per-repository endpoint, which
// costs what it cost before the cache existed.
//
// The listing is not ordered by name and is paged by offset, so a repository created or deleted while it runs can
// be skipped or listed twice. A duplicate overwrites itself in the map and a skipped repository falls back to the
// per-repository read, so neither changes what is read.
func loadCustomPropertiesSnapshot(ctx context.Context, client *github.Client, org string) map[string][]*github.CustomPropertyValue {
	snapshot := make(map[string][]*github.CustomPropertyValue)
	opts := &github.ListCustomPropertyValuesOptions{ListOptions: github.ListOptions{PerPage: 100}}
	pages := 0

	for {
		repos, resp, err := listCustomPropertiesPage(ctx, client, org, opts)
		if err != nil {
			log.Printf("[WARN] Reading the custom properties of the organization %s in bulk failed after %d pages, reading them repository by repository (one request each): %s%s", org, pages, err, customPropertiesPermissionHint(err))
			return nil
		}
		pages++

		for _, repo := range repos {
			if repo == nil {
				continue
			}
			set := make([]*github.CustomPropertyValue, 0, len(repo.Properties))
			for _, prop := range repo.Properties {
				if prop != nil && prop.Value != nil {
					set = append(set, prop)
				}
			}
			snapshot[strings.ToLower(repo.RepositoryName)] = set
		}

		if resp == nil || resp.NextPage == 0 {
			break
		}
		opts.Page = resp.NextPage
	}

	log.Printf("[INFO] Read the custom properties of %d repositories of the organization %s in %d requests", len(snapshot), org, pages)
	return snapshot
}

// listCustomPropertiesPage requests one page of the listing, retrying the errors that can be transient.
func listCustomPropertiesPage(ctx context.Context, client *github.Client, org string, opts *github.ListCustomPropertyValuesOptions) ([]*github.RepoCustomPropertyValue, *github.Response, error) {
	for attempt := 1; ; attempt++ {
		repos, resp, err := client.Organizations.ListCustomPropertyValues(ctx, org, opts)
		if err == nil || attempt >= customPropertiesLoadAttempts || !isTransientListError(ctx, err) {
			return repos, resp, err
		}
		delay := customPropertiesRetryDelay(attempt)
		log.Printf("[WARN] Reading page %d of the custom properties of the organization %s failed (attempt %d of %d), retrying in %s: %s", max(opts.Page, 1), org, attempt, customPropertiesLoadAttempts, delay, err)
		select {
		case <-ctx.Done():
			return nil, nil, ctx.Err()
		case <-time.After(delay):
		}
	}
}

// isTransientListError tells errors a second request can fix (a server error, too many requests, a broken
// connection) from those it cannot (no permission, not found, an exhausted rate limit, a body that does not parse).
func isTransientListError(ctx context.Context, err error) bool {
	if ctx.Err() != nil {
		return false
	}
	if isRateLimitError(err) {
		return false
	}
	var apiErr *github.ErrorResponse
	if errors.As(err, &apiErr) && apiErr.Response != nil {
		return apiErr.Response.StatusCode >= http.StatusInternalServerError || apiErr.Response.StatusCode == http.StatusTooManyRequests
	}
	var transportErr *url.Error
	var netErr net.Error
	return errors.As(err, &transportErr) || errors.As(err, &netErr) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF)
}

// isRateLimitError reports whether GitHub, go-github or the rate limiter refused a request because of a rate limit.
func isRateLimitError(err error) bool {
	var primary *github_primary_ratelimit.RateLimitReachedError
	var rateLimit *github.RateLimitError
	var abuse *github.AbuseRateLimitError
	return errors.As(err, &primary) || errors.As(err, &rateLimit) || errors.As(err, &abuse)
}

// customPropertiesPermissionHint points at the likely cause when the listing is refused or not found, which is the
// failure that silently brings back one request per repository.
func customPropertiesPermissionHint(err error) string {
	var apiErr *github.ErrorResponse
	if errors.As(err, &apiErr) && apiErr.Response != nil {
		switch apiErr.Response.StatusCode {
		case http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound:
			return " (the token may lack the organization custom properties read permission)"
		}
	}
	return ""
}
