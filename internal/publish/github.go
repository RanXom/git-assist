package publish

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
)

// PRRequest is the payload for creating a draft pull request.
type PRRequest struct {
	Owner string
	Repo  string
	Title string
	Head  string
	Base  string
	Body  string
	Draft bool
}

// PRResult is the GitHub API response subset we care about.
type PRResult struct {
	Number int    `json:"number"`
	URL    string `json:"html_url"`
}

// GitHubClient is a minimal GitHub REST client for draft PR creation. The
// token is only sent in the Authorization header; it is never logged.
type GitHubClient struct {
	BaseURL    string // e.g. https://api.github.com
	Token      string
	APIVersion string
	HTTP       *http.Client
}

// CreateDraftPR opens a draft PR (or a regular one when req.Draft is false).
func (c *GitHubClient) CreateDraftPR(ctx context.Context, req PRRequest) (*PRResult, error) {
	if req.Owner == "" || req.Repo == "" {
		return nil, fmt.Errorf("github: owner and repo are required")
	}
	if req.Title == "" || req.Head == "" || req.Base == "" {
		return nil, fmt.Errorf("github: title, head and base are required")
	}
	baseURL := strings.TrimRight(c.BaseURL, "/")
	if baseURL == "" {
		baseURL = "https://api.github.com"
	}
	endpoint := fmt.Sprintf("%s/repos/%s/%s/pulls", baseURL, url.PathEscape(req.Owner), url.PathEscape(req.Repo))

	payload := map[string]any{
		"title": req.Title,
		"head":  req.Head,
		"base":  req.Base,
		"body":  req.Body,
		"draft": req.Draft,
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("github: encode request: %w", err)
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(raw))
	if err != nil {
		return nil, fmt.Errorf("github: build request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "application/vnd.github+json")
	httpReq.Header.Set("User-Agent", "git-assist")
	if c.APIVersion != "" {
		httpReq.Header.Set("X-GitHub-Api-Version", c.APIVersion)
	}
	if c.Token != "" {
		httpReq.Header.Set("Authorization", "Bearer "+c.Token)
	}
	client := c.HTTP
	if client == nil {
		client = &http.Client{}
	}
	resp, err := client.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("github: create PR request failed: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("github: read response: %w", err)
	}
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("github API %d: %s", resp.StatusCode, githubErrorMessage(body))
	}
	var out PRResult
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, fmt.Errorf("github: decode response: %w", err)
	}
	if out.URL == "" {
		return nil, fmt.Errorf("github: response did not include html_url")
	}
	return &out, nil
}

func githubErrorMessage(body []byte) string {
	var e struct {
		Message string `json:"message"`
		Errors  []struct {
			Message string `json:"message"`
			Field   string `json:"field"`
			Code    string `json:"code"`
		} `json:"errors"`
	}
	if err := json.Unmarshal(body, &e); err == nil && e.Message != "" {
		msg := e.Message
		for _, d := range e.Errors {
			part := ""
			switch {
			case d.Field != "" && d.Message != "":
				part = fmt.Sprintf("%s: %s", d.Field, d.Message)
			case d.Message != "":
				part = d.Message
			case d.Field != "" && d.Code != "":
				part = fmt.Sprintf("%s (%s)", d.Field, d.Code)
			case d.Field != "":
				part = d.Field
			case d.Code != "":
				part = d.Code
			}
			if part != "" {
				msg += "; " + part
			}
		}
		return msg
	}
	s := strings.TrimSpace(string(body))
	if len(s) > 300 {
		s = s[:300] + "…"
	}
	if s == "" {
		s = "(empty response)"
	}
	return s
}

// githubRemoteRe matches GitHub https/ssh remotes (https://github.com/o/r.git,
// git@github.com:o/r.git, ssh://git@github.com/o/r.git).
var githubRemoteRe = regexp.MustCompile(`^(?:https?://(?:[^@/\s]+@)?github\.com/|ssh://(?:[^@/\s]+@)?github\.com(?::\d+)?/|git@github\.com:)([A-Za-z0-9_.\-]+)/([A-Za-z0-9_.\-]+?)(?:\.git)?/?$`)

// ParseGitHubRemote extracts owner/repo from a GitHub remote URL.
func ParseGitHubRemote(remote string) (owner, repo string, ok bool) {
	m := githubRemoteRe.FindStringSubmatch(strings.TrimSpace(remote))
	if m == nil {
		return "", "", false
	}
	return m[1], m[2], true
}

// RedactRemote strips credentials from a remote URL for safe error messages.
func RedactRemote(remote string) string {
	schemeIdx := strings.Index(remote, "://")
	if schemeIdx < 0 {
		return remote
	}
	rest := remote[schemeIdx+3:]
	slash := strings.Index(rest, "/")
	at := strings.Index(rest, "@")
	if at >= 0 && (slash < 0 || at < slash) {
		return remote[:schemeIdx+3] + "***@" + rest[at+1:]
	}
	return remote
}
