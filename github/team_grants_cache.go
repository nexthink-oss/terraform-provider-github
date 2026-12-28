package github

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"strings"
	"sync"

	"github.com/google/go-github/v81/github"
)

// teamGrantsMaxFailures is how many listings in a row may fail before the provider stops asking for them. The retry
// transport multiplies each failure (max_retries), so a token that cannot list the teams of a repository must not be
// tried for every repository.
const teamGrantsMaxFailures = 3

var errRepositoryRenamed = errors.New("the repository was renamed")

// teamGrantsCache holds the direct team grants of each repository, read with GET /repos/{owner}/{repo}/teams: one
// request per repository instead of one per team and repository. It serves the refresh read of github_team_repository.
//
// It is only a shortcut. The endpoint of the single grant decides whenever the listing does not show a direct grant:
// the team is missing (GitHub does not list a team that only inherits the access of its parent) or got its access from
// an organization role, the listing failed, the repository was renamed, or this provider changed a team grant of the repository.
//
// The zero value is ready to use. A nil *teamGrantsCache means "no cache" (tests build Owner literals).
type teamGrantsCache struct {
	mu       sync.Mutex
	repos    map[string]*repositoryTeamGrants
	failures int // listings refused in a row, see isListRefused
}

type repositoryTeamGrants struct {
	created  map[int64]bool   // teams granted access by this provider process, guarded by teamGrantsCache.mu
	loaded   chan struct{}    // closed when the listing is over; byTeam is written before that
	byTeam   map[int64]string // permission of each team with a direct grant, nil when the listing failed
	disabled bool             // guarded by teamGrantsCache.mu
}

// repositoryTeam is a team as listed for a repository. go-github v81 does not decode access_source.
type repositoryTeam struct {
	ID           int64  `json:"id"`
	Permission   string `json:"permission"`
	AccessSource string `json:"access_source"`
}

// disable stops serving the grants of a repository from its listing. Call it before changing any of them.
func (c *teamGrantsCache) disable(repoName string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.entry(repoName).disabled = true
}

// markCreated records that this process created the grant of a team, so that isCreated can tell it from an older one.
func (c *teamGrantsCache) markCreated(repoName string, teamID int64) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	entry := c.entry(repoName)
	if entry.created == nil {
		entry.created = make(map[int64]bool)
	}
	entry.created[teamID] = true
}

func (c *teamGrantsCache) isCreated(repoName string, teamID int64) bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.entry(repoName).created[teamID]
}

// entry returns the grants of a repository, creating them when needed. c.mu must be held.
func (c *teamGrantsCache) entry(repoName string) *repositoryTeamGrants {
	key := strings.ToLower(repoName)
	if c.repos == nil {
		c.repos = make(map[string]*repositoryTeamGrants)
	}
	if c.repos[key] == nil {
		c.repos[key] = &repositoryTeamGrants{}
	}
	return c.repos[key]
}

// lookup returns the permission of a direct grant. ok is false when the caller must read the grant itself.
//
// The first reader of a repository lists its teams and the others wait for it, each one with its own context.
func (c *teamGrantsCache) lookup(ctx context.Context, client *github.Client, owner, repoName string, teamID int64) (permission string, ok bool) {
	if c == nil {
		return "", false
	}

	c.mu.Lock()
	entry := c.entry(repoName)
	if entry.disabled {
		c.mu.Unlock()
		return "", false
	}
	first := entry.loaded == nil
	if first {
		if c.failures >= teamGrantsMaxFailures {
			c.mu.Unlock()
			return "", false
		}
		entry.loaded = make(chan struct{})
	}
	c.mu.Unlock()

	if first {
		c.load(ctx, client, owner, repoName, entry)
	}
	select {
	case <-entry.loaded:
	case <-ctx.Done():
		return "", false
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if entry.disabled {
		return "", false
	}
	permission = entry.byTeam[teamID]
	return permission, permission != ""
}

func (c *teamGrantsCache) load(ctx context.Context, client *github.Client, owner, repoName string, entry *repositoryTeamGrants) {
	defer close(entry.loaded)

	byTeam, err := listDirectTeamGrants(ctx, client, owner, repoName)
	refused := err != nil && isListRefused(ctx, client, owner, repoName, err)
	if ctx.Err() != nil {
		return // cancelled: it says nothing about the endpoint
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if err == nil {
		entry.byTeam = byTeam
		c.failures = 0
		return
	}
	log.Printf("[WARN] Listing the teams of %s/%s failed, reading its team grants one by one: %s", owner, repoName, err)
	if !refused {
		return
	}
	c.failures++
	if c.failures == teamGrantsMaxFailures {
		log.Printf("[WARN] Listing the teams of a repository failed %d times in a row, reading the remaining team grants one by one", c.failures)
	}
}

// isListRefused reports whether a failed listing suggests that the others will fail too. A renamed or deleted
// repository says nothing about them, and an outage or an exhausted rate limit passes.
//
// GitHub answers 404 both for a missing repository and for a token that may not list the teams, so a 404 needs a look
// at the repository.
func isListRefused(ctx context.Context, client *github.Client, owner, repoName string, err error) bool {
	if errors.Is(err, errRepositoryRenamed) {
		return false
	}
	if isNotFound(err) {
		var repo *github.Repository
		repo, _, err = client.Repositories.Get(ctx, owner, repoName)
		renamed := err == nil && !strings.EqualFold(repo.GetName(), repoName)
		if renamed || isNotFound(err) {
			return false
		}
	}
	return !isTransientListError(ctx, err) && !isRateLimitError(err)
}

func isNotFound(err error) bool {
	var ghErr *github.ErrorResponse
	return errors.As(err, &ghErr) && ghErr.Response.StatusCode == http.StatusNotFound
}

// listDirectTeamGrants returns the permission of every team with a direct grant on the repository.
func listDirectTeamGrants(ctx context.Context, client *github.Client, owner, repoName string) (map[int64]string, error) {
	byTeam := make(map[int64]string)
	for page := 1; page != 0; {
		req, err := client.NewRequest(http.MethodGet, fmt.Sprintf("repos/%s/%s/teams?per_page=100&page=%d", url.PathEscape(owner), url.PathEscape(repoName), page), nil)
		if err != nil {
			return nil, err
		}
		requested := req.URL.Path

		var teams []repositoryTeam
		resp, err := client.Do(ctx, req, &teams)
		if err != nil {
			return nil, err
		}
		// GitHub redirects the old name of a renamed repository, and only the single read reports the new one.
		if resp.Request != nil && resp.Request.URL.Path != requested {
			return nil, errRepositoryRenamed
		}
		for _, team := range teams {
			switch team.AccessSource {
			case "direct":
				byTeam[team.ID] = team.Permission
			case "":
				return nil, errors.New("the server does not report the access source of the teams")
			}
		}
		page = resp.NextPage
	}
	return byTeam, nil
}
