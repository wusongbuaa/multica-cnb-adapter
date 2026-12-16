package cnb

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
	"time"

	"github.com/wusongbuaa/multica-cnb-adapter/internal/version"
)

const accept = "application/vnd.cnb.api+json"

// API is what the poller needs from CNB. The interface exists so the poller
// can be tested against fixtures.
type API interface {
	ListPulls(ctx context.Context, repo string, pageSize int) ([]json.RawMessage, error)
	GetPull(ctx context.Context, repo string, number int64) (Pull, error)
	CommitStatuses(ctx context.Context, repo string, number int64) (CommitStatuses, error)
	PullFiles(ctx context.Context, repo string, number int64) ([]PullFile, error)
	User(ctx context.Context, username string) (User, error)
}

// StatusError is a non-2xx answer from CNB.
type StatusError struct {
	Code int
	Path string
	Body string
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("HTTP %d for %s: %s", e.Code, e.Path, e.Body)
}

// IsRateLimited reports whether err is CNB's HTTP 429.
func IsRateLimited(err error) bool {
	var se *StatusError
	return errors.As(err, &se) && se.Code == http.StatusTooManyRequests
}

// Client talks to the CNB OpenAPI with a bearer token.
type Client struct {
	BaseURL string
	Token   string
	HTTP    *http.Client
}

// NewClient returns a client with a 30s request timeout.
func NewClient(baseURL, token string) *Client {
	return &Client{
		BaseURL: strings.TrimRight(baseURL, "/"),
		Token:   token,
		HTTP:    &http.Client{Timeout: 30 * time.Second},
	}
}

// escapeRepo keeps the slashes of a repository path (they are part of its
// identity) and escapes everything else.
func escapeRepo(repo string) string {
	parts := strings.Split(repo, "/")
	for i, p := range parts {
		parts[i] = url.PathEscape(p)
	}
	return strings.Join(parts, "/")
}

func (c *Client) get(ctx context.Context, path string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.BaseURL+path, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.Token)
	req.Header.Set("Accept", accept)
	req.Header.Set("User-Agent", version.UserAgent())
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		detail := strings.TrimSpace(string(body))
		if len(detail) > 200 {
			detail = detail[:200]
		}
		return &StatusError{Code: resp.StatusCode, Path: path, Body: detail}
	}
	if err := json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("%s: unexpected response: %w", path, err)
	}
	return nil
}

// ListPulls returns the most recently updated PRs of every state. Items are
// returned undecoded so one malformed PR cannot fail the whole page.
func (c *Client) ListPulls(ctx context.Context, repo string, pageSize int) ([]json.RawMessage, error) {
	var items []json.RawMessage
	path := "/" + escapeRepo(repo) + "/-/pulls?state=all&order_by=-updated_at&page_size=" + strconv.Itoa(pageSize)
	return items, c.get(ctx, path, &items)
}

// GetPull returns one PR, including the body that ListPulls leaves empty.
func (c *Client) GetPull(ctx context.Context, repo string, number int64) (Pull, error) {
	var p Pull
	return p, c.get(ctx, fmt.Sprintf("/%s/-/pulls/%d", escapeRepo(repo), number), &p)
}

// CommitStatuses returns the PR's overall check state and its checks.
func (c *Client) CommitStatuses(ctx context.Context, repo string, number int64) (CommitStatuses, error) {
	var s CommitStatuses
	return s, c.get(ctx, fmt.Sprintf("/%s/-/pulls/%d/commit-statuses", escapeRepo(repo), number), &s)
}

// PullFiles returns every changed file of the PR with its line counts. CNB
// does not paginate this endpoint.
func (c *Client) PullFiles(ctx context.Context, repo string, number int64) ([]PullFile, error) {
	var files []PullFile
	return files, c.get(ctx, fmt.Sprintf("/%s/-/pulls/%d/files", escapeRepo(repo), number), &files)
}

// User returns a CNB user profile; the pull endpoints omit the avatar.
func (c *Client) User(ctx context.Context, username string) (User, error) {
	var u User
	return u, c.get(ctx, "/users/"+url.PathEscape(username), &u)
}

// RepoPath returns the repository path in a clone or web URL on the CNB
// instance at webURL, e.g. https://cnb.cool/org/repo.git → org/repo. It
// reports false for any other host.
func RepoPath(webURL, raw string) (string, bool) {
	base, err := url.Parse(webURL)
	if err != nil {
		return "", false
	}
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || !strings.EqualFold(u.Host, base.Host) {
		return "", false
	}
	path := strings.TrimSuffix(strings.Trim(u.Path, "/"), ".git")
	return path, strings.Contains(path, "/")
}
