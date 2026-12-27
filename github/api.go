package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// Repository is the subset of the GitHub API repository object we care
// about, plus the raw JSON kept verbatim for the metadata dump.
type Repository struct {
	Name          string `json:"name"`
	FullName      string `json:"full_name"`
	CloneURL      string `json:"clone_url"`
	DefaultBranch string `json:"default_branch"`
	Private       bool   `json:"private"`
	Fork          bool   `json:"fork"`
	Archived      bool   `json:"archived"`
	Size          int64  `json:"size"`

	raw json.RawMessage
}

func newRepository(raw json.RawMessage) (*Repository, error) {
	repo := &Repository{}
	if err := json.Unmarshal(raw, repo); err != nil {
		return nil, err
	}

	var err error
	repo.raw, err = withoutCredential(raw)
	return repo, err
}

// withoutCredential removes the short-lived credential that GitHub adds to
// the repositories of some answers.
func withoutCredential(raw json.RawMessage) (json.RawMessage, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, err
	}
	delete(fields, "temp_clone_token")
	for _, key := range []string{"parent", "source", "template_repository"} {
		if nested, ok := fields[key]; ok {
			var err error
			if fields[key], err = withoutCredential(nested); err != nil {
				return nil, err
			}
		}
	}
	return json.Marshal(fields)
}

// apiError is an answer other than 200 OK.
type apiError struct {
	path, status, body string
	code               int
}

func (e *apiError) Error() string {
	return fmt.Sprintf("github api %s: %s: %s", e.path, e.status, e.body)
}

func hasStatus(err error, code int) bool {
	var apiErr *apiError
	return errors.As(err, &apiErr) && apiErr.code == code
}

func (g *GithubImporter) apiRequest(ctx context.Context, path string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, g.apiURL+path, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	if cred, err := g.bearer(ctx); err != nil {
		return nil, err
	} else if cred != "" {
		req.Header.Set("Authorization", "Bearer "+cred)
	}

	resp, err := g.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, &apiError{path: path, status: resp.Status, body: strings.TrimSpace(string(body)), code: resp.StatusCode}
	}
	return body, nil
}

func parseRepos(data []byte) ([]*Repository, error) {
	var raws []json.RawMessage
	if err := json.Unmarshal(data, &raws); err != nil {
		return nil, err
	}
	repos := make([]*Repository, 0, len(raws))
	for _, raw := range raws {
		repo, err := newRepository(raw)
		if err != nil {
			return nil, err
		}
		repos = append(repos, repo)
	}
	return repos, nil
}

// listRepos enumerates all repositories of the configured owner, or the
// single configured repository. Tries the org endpoint first then falls
// back to the user endpoint if there is no such organization.
func (g *GithubImporter) listRepos(ctx context.Context) ([]*Repository, error) {
	if g.repo != "" {
		raw, err := g.apiRequest(ctx, "/repos/"+url.PathEscape(g.owner)+"/"+url.PathEscape(g.repo))
		if err != nil {
			return nil, err
		}
		repo, err := newRepository(raw)
		if err != nil {
			return nil, err
		}
		return []*Repository{repo}, nil
	}

	var all []*Repository
	var err error
	if g.app != nil {
		// installation tokens list exactly the repositories the App
		// installation was granted access to
		all, err = g.paginateInstallation(ctx)
	} else {
		all, err = g.paginate(ctx, "/orgs/"+url.PathEscape(g.owner)+"/repos?type=all&per_page=100&page=")
		if hasStatus(err, http.StatusNotFound) {
			all, err = g.listUserRepos(ctx)
		}
	}
	if err != nil {
		return nil, err
	}

	filtered := all[:0]
	for _, repo := range all {
		if repo.Fork && !g.includeForks {
			continue
		}
		if repo.Archived && !g.includeArchived {
			continue
		}
		filtered = append(filtered, repo)
	}
	return filtered, nil
}

func (g *GithubImporter) listUserRepos(ctx context.Context) ([]*Repository, error) {
	if g.token != "" {
		// /users/<name>/repos leaves private repositories out, even
		// for their owner. Some tokens belong to no user: 403.
		data, err := g.apiRequest(ctx, "/user")
		if err != nil && !hasStatus(err, http.StatusForbidden) {
			return nil, err
		}
		var user struct {
			Login string `json:"login"`
		}
		if err == nil {
			if err := json.Unmarshal(data, &user); err != nil {
				return nil, err
			}
		}
		if strings.EqualFold(user.Login, g.owner) {
			return g.paginate(ctx, "/user/repos?affiliation=owner&per_page=100&page=")
		}
	}
	return g.paginate(ctx, "/users/"+url.PathEscape(g.owner)+"/repos?type=all&per_page=100&page=")
}

func (g *GithubImporter) paginateInstallation(ctx context.Context) ([]*Repository, error) {
	var all []*Repository
	for page := 1; ; page++ {
		data, err := g.apiRequest(ctx, "/installation/repositories?per_page=100&page="+strconv.Itoa(page))
		if err != nil {
			return nil, err
		}
		var wrapper struct {
			Repositories []json.RawMessage `json:"repositories"`
		}
		if err := json.Unmarshal(data, &wrapper); err != nil {
			return nil, err
		}
		for _, raw := range wrapper.Repositories {
			repo, err := newRepository(raw)
			if err != nil {
				return nil, err
			}
			all = append(all, repo)
		}
		if len(wrapper.Repositories) < 100 {
			break
		}
	}
	return all, nil
}

func (g *GithubImporter) paginate(ctx context.Context, endpoint string) ([]*Repository, error) {
	var all []*Repository
	for page := 1; ; page++ {
		data, err := g.apiRequest(ctx, endpoint+strconv.Itoa(page))
		if err != nil {
			return nil, err
		}
		repos, err := parseRepos(data)
		if err != nil {
			return nil, err
		}
		all = append(all, repos...)
		if len(repos) < 100 {
			break
		}
	}
	return all, nil
}
