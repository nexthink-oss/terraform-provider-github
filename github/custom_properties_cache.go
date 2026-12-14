package github

import (
	"context"
	"log"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/google/go-github/v81/github"
)

// customPropertiesCache is a snapshot of the custom property values of every repository of the organization, read
// with one paginated call to GET /orgs/{org}/properties/values (100 repositories per request) instead of one
// GET /repos/{owner}/{repo}/properties/values per repository. It serves the refresh read of
// github_repository_custom_properties only.
//
// Rules that keep it equivalent to the per-repository read:
//   - It is loaded lazily, once per provider process: the first reader loads it while the other readers wait on
//     sync.Once, so concurrent refreshes cost one load and not one per worker.
//   - Entries whose value is null are dropped. The organization endpoint lists every organization property for every
//     repository (null when unset), while the repository endpoint lists only the properties that are set.
//   - It is a snapshot: any custom property write made through this provider disables it for the rest of the
//     process, and every later read goes to the repository endpoint. Create and Update read back with the
//     repository endpoint regardless.
//   - It is only a shortcut: a repository missing from the snapshot, a failed load, an owner other than the
//     organization of the provider, and a disabled cache all fall back to the per-repository read.
//
// The zero value is ready to use. A nil *customPropertiesCache means "no cache" (tests build Owner literals).
type customPropertiesCache struct {
	once     sync.Once
	byRepo   map[string][]*github.CustomPropertyValue
	disabled atomic.Bool
}

// disable stops serving reads from the snapshot. Call it before a custom property write.
func (c *customPropertiesCache) disable() {
	if c != nil {
		c.disabled.Store(true)
	}
}

// lookup returns the properties of a repository from the snapshot. ok is false when the caller must read the
// repository itself.
func (c *customPropertiesCache) lookup(ctx context.Context, client *github.Client, org, repoName string) (props []*github.CustomPropertyValue, ok bool) {
	if c == nil || c.disabled.Load() {
		return nil, false
	}
	c.once.Do(func() { c.byRepo = loadCustomPropertiesSnapshot(ctx, client, org) })
	if c.byRepo == nil || c.disabled.Load() {
		return nil, false
	}
	props, ok = c.byRepo[strings.ToLower(repoName)]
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
		repos, resp, err := client.Organizations.ListCustomPropertyValues(ctx, org, opts)
		if err != nil {
			log.Printf("[WARN] Reading the custom properties of the organization %s in bulk failed after %d pages, reading them repository by repository: %s", org, pages, err)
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
