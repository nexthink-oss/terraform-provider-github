package github

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"

	"github.com/google/go-github/v81/github"
	"github.com/hashicorp/terraform-plugin-sdk/v2/diag"
	"github.com/hashicorp/terraform-plugin-sdk/v2/helper/schema"
)

func resourceGithubTeamRepository() *schema.Resource {
	return &schema.Resource{
		Description: "Manages the associations between teams and repositories.",
		Create:      resourceGithubTeamRepositoryCreate,
		// Without the 20 minutes of ReadContext: a wait for the rate limit can take an hour.
		ReadWithoutTimeout: resourceGithubTeamRepositoryRead,
		Update:             resourceGithubTeamRepositoryUpdate,
		Delete:             resourceGithubTeamRepositoryDelete,
		Importer: &schema.ResourceImporter{
			State: func(d *schema.ResourceData, meta any) ([]*schema.ResourceData, error) {
				teamIdString, username, err := parseTwoPartID(d.Id(), "team_id", "username")
				if err != nil {
					return nil, err
				}

				teamId, err := getTeamID(teamIdString, meta)
				if err != nil {
					return nil, err
				}

				d.SetId(buildTwoPartID(strconv.FormatInt(teamId, 10), username))
				return []*schema.ResourceData{d}, nil
			},
		},

		Schema: map[string]*schema.Schema{
			"team_id": {
				Type:        schema.TypeString,
				Required:    true,
				ForceNew:    true,
				Description: "ID or slug of team",
			},
			"repository": {
				Type:     schema.TypeString,
				Required: true,
				ForceNew: true,
				// GitHub ignores the case. A replacement with create_before_destroy would grant the access and then revoke it.
				DiffSuppressFunc: caseInsensitive(),
				Description:      "The repository to add to the team.",
			},
			"permission": {
				Type:        schema.TypeString,
				Optional:    true,
				Default:     "pull",
				Description: "The permissions of team members regarding the repository. Must be one of 'pull', 'triage', 'push', 'maintain', 'admin' or the name of an existing custom repository role within the organisation.",
			},
			"etag": {
				Type:     schema.TypeString,
				Computed: true,
			},
		},
	}
}

func resourceGithubTeamRepositoryCreate(d *schema.ResourceData, meta any) error {
	err := checkOrganization(meta)
	if err != nil {
		return err
	}

	client := meta.(*Owner).v3client
	orgId := meta.(*Owner).id

	// The given team id could be an id or a slug
	givenTeamId := d.Get("team_id").(string)
	teamId, err := getTeamID(givenTeamId, meta)
	if err != nil {
		return err
	}

	orgName := meta.(*Owner).name
	repoName := d.Get("repository").(string)
	permission := d.Get("permission").(string)
	ctx := context.Background()

	// GitHub may lead a write on the old name of a renamed repository to the new one, which can be the grant of another
	// instance.
	name, err := currentRepositoryName(ctx, client, orgName, repoName)
	if err != nil {
		return err
	}
	if !strings.EqualFold(name, repoName) {
		return fmt.Errorf("the repository %s is now called %s, so team %s was not added to it: use the new name", repoName, name, givenTeamId)
	}

	meta.(*Owner).teamGrants.disable(repoName)
	resp, err := client.Teams.AddTeamRepoByID(ctx, //nolint:staticcheck
		orgId,
		teamId,
		orgName,
		repoName,
		&github.TeamAddTeamRepoOptions{
			Permission: permission,
		},
	)
	if err = checkWritten(http.MethodPut, resp, err); err != nil {
		return err
	}

	d.SetId(buildTwoPartID(strconv.FormatInt(teamId, 10), repoName))
	meta.(*Owner).teamGrants.markCreated(repoName, teamId)

	// The grant exists. An error would taint it, and the next apply would delete and create it again.
	if err = readTeamRepositoryAfterWrite(ctx, d, meta); err != nil {
		log.Printf("[WARN] Created team repository association %s but could not read it back, the next refresh will: %s", d.Id(), err)
	}
	return nil
}

func resourceGithubTeamRepositoryRead(ctx context.Context, d *schema.ResourceData, meta any) diag.Diagnostics {
	return diag.FromErr(readGithubTeamRepository(ctx, d, meta))
}

// readTeamRepositoryAfterWrite reads a grant that GitHub has just confirmed. A 404 then means that it is not visible
// yet, not that it is gone, so the grant stays in the state.
func readTeamRepositoryAfterWrite(ctx context.Context, d *schema.ResourceData, meta any) error {
	// The ETag belongs to the permission before the write. If this read fails, a later 304 would confirm the wrong value.
	if err := d.Set("etag", ""); err != nil {
		return err
	}
	id := d.Id()
	err := readGithubTeamRepository(ctx, d, meta)
	if d.Id() == "" {
		log.Printf("[WARN] Team repository association %s was written but is not visible yet, keeping it in the state", id)
		d.SetId(id)
	}
	return err
}

func readGithubTeamRepository(ctx context.Context, d *schema.ResourceData, meta any) error {
	err := checkOrganization(meta)
	if err != nil {
		return err
	}

	client := meta.(*Owner).v3client
	orgId := meta.(*Owner).id

	teamIdString, repoName, err := parseTwoPartID(d.Id(), "team_id", "repository")
	if err != nil {
		return err
	}
	teamId, err := getTeamID(teamIdString, meta)
	if err != nil {
		return err
	}
	orgName := meta.(*Owner).name
	ctx = context.WithValue(ctx, ctxId, d.Id())

	// The ID keeps the old name of a renamed repository, and another one may use that name now, so the name in the state
	// goes first. An import has none yet, and takes the single read below, which fills in every attribute.
	if name := d.Get("repository").(string); name != "" {
		repoName = name
		if permission, ok := meta.(*Owner).teamGrants.lookup(ctx, client, orgName, repoName, teamId); ok {
			permission = getPermission(permission)
			if permission != d.Get("permission") {
				// The ETag belongs to the old permission: a later 304 would confirm the wrong value.
				if err = d.Set("etag", ""); err != nil {
					return err
				}
			}
			return d.Set("permission", permission)
		}
	}

	if !d.IsNewResource() {
		ctx = context.WithValue(ctx, ctxEtag, d.Get("etag").(string))
	}

	repo, resp, repoErr := client.Teams.IsTeamRepoByID(ctx, orgId, teamId, orgName, repoName) //nolint:staticcheck
	if repoErr != nil {
		var ghErr *github.ErrorResponse
		if errors.As(repoErr, &ghErr) {
			if ghErr.Response.StatusCode == http.StatusNotModified {
				return nil
			}
			if ghErr.Response.StatusCode == http.StatusNotFound {
				log.Printf("[INFO] Removing team repository association %s from state because it no longer exists in GitHub",
					d.Id())
				d.SetId("")
				return nil
			}
		}
		return repoErr
	}

	if err = d.Set("etag", resp.Header.Get("ETag")); err != nil {
		return err
	}
	if d.Get("team_id") == "" {
		// If team_id is empty, that means we are importing the resource.
		// Set the team_id to be the id of the team.
		if err = d.Set("team_id", teamIdString); err != nil {
			return err
		}
	}
	if err = d.Set("repository", repo.GetName()); err != nil {
		return err
	}
	if err = d.Set("permission", getPermission(repo.GetRoleName())); err != nil {
		return err
	}

	return nil
}

func resourceGithubTeamRepositoryUpdate(d *schema.ResourceData, meta any) error {
	err := checkOrganization(meta)
	if err != nil {
		return err
	}

	client := meta.(*Owner).v3client
	orgId := meta.(*Owner).id

	teamIdString, _, err := parseTwoPartID(d.Id(), "team_id", "repository")
	if err != nil {
		return err
	}
	teamId, err := strconv.ParseInt(teamIdString, 10, 64)
	if err != nil {
		return unconvertibleIdErr(teamIdString, err)
	}
	orgName := meta.(*Owner).name
	// Not the name in the ID, which is the old one after a rename and may belong to another repository now.
	repoName := d.Get("repository").(string)
	permission := d.Get("permission").(string)
	ctx := context.WithValue(context.Background(), ctxId, d.Id())

	meta.(*Owner).teamGrants.disable(repoName)
	// the go-github library's AddTeamRepo method uses the add/update endpoint from GitHub API
	resp, err := client.Teams.AddTeamRepoByID(ctx, //nolint:staticcheck
		orgId,
		teamId,
		orgName,
		repoName,
		&github.TeamAddTeamRepoOptions{
			Permission: permission,
		},
	) //nolint:staticcheck
	if err = checkWritten(http.MethodPut, resp, err); err != nil {
		return err
	}

	return readTeamRepositoryAfterWrite(ctx, d, meta)
}

func resourceGithubTeamRepositoryDelete(d *schema.ResourceData, meta any) error {
	err := checkOrganization(meta)
	if err != nil {
		return err
	}

	client := meta.(*Owner).v3client
	orgId := meta.(*Owner).id

	teamIdString, _, err := parseTwoPartID(d.Id(), "team_id", "repository")
	if err != nil {
		return err
	}
	teamId, err := strconv.ParseInt(teamIdString, 10, 64)
	if err != nil {
		return unconvertibleIdErr(teamIdString, err)
	}
	orgName := meta.(*Owner).name
	// Not the name in the ID, which is the old one after a rename and may belong to another repository now.
	repoName := d.Get("repository").(string)
	ctx := context.WithValue(context.Background(), ctxId, d.Id())

	// In a replacement with create_before_destroy the new instance has this same grant, so it must stay. Only this run
	// knows that. The first check needs no request that could fail and leave the delete for a later run.
	grants := meta.(*Owner).teamGrants
	if grants.isCreated(repoName, teamId) {
		log.Printf("[INFO] Keeping the access of team %s to repo %s, which was granted in this run", teamIdString, repoName)
		return nil
	}
	// Without a refresh the state has the old name of a renamed repository. Terraform then replaces the grant and starts
	// with this delete, so it must work. It goes to the new name, because net/http can turn a redirected one into a GET.
	name, err := currentRepositoryName(ctx, client, orgName, repoName)
	if err != nil {
		return err
	}
	if grants.isCreated(name, teamId) {
		log.Printf("[INFO] Keeping the access of team %s to repo %s, which was granted in this run", teamIdString, name)
		return nil
	}
	if !strings.EqualFold(name, repoName) {
		log.Printf("[INFO] Repo name has changed %s -> %s, removing team %s from the new name", repoName, name, teamIdString)
		repoName = name
	}

	// A 404 is an error too. It does not prove that the grant is gone: another repository may have the name now, or the
	// token may lack access. Forgetting a grant that still exists would leave the team with access that nobody manages. A
	// refresh removes from the state a grant that is really gone.
	meta.(*Owner).teamGrants.disable(repoName)
	resp, err := client.Teams.RemoveTeamRepoByID(ctx, orgId, teamId, orgName, repoName) //nolint:staticcheck
	return checkWritten(http.MethodDelete, resp, err)
}

// currentRepositoryName returns the name that a repository has now: GitHub redirects the old name of a renamed one.
func currentRepositoryName(ctx context.Context, client *github.Client, owner, repoName string) (string, error) {
	repo, _, err := client.Repositories.Get(ctx, owner, repoName)
	if err != nil {
		return "", fmt.Errorf("reading the repository %s before changing its teams: %w", repoName, err)
	}
	return repo.GetName(), nil
}

var errWriteRedirected = errors.New("GitHub redirected the request and nothing was changed: the repository may have been renamed, refresh the state or update its name")

// checkWritten returns the error of a write, or one of its own when the write did not happen: net/http follows a 301 or
// a 302 with a GET, whose success says nothing about the write.
func checkWritten(method string, resp *github.Response, err error) error {
	if err != nil {
		return err
	}
	if resp.Request != nil && resp.Request.Method != method {
		return errWriteRedirected
	}
	if resp.StatusCode != http.StatusNoContent {
		return fmt.Errorf("unexpected answer to %s: %s", method, resp.Status)
	}
	return nil
}
