package server

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/wusongbuaa/multica-cnb-adapter/internal/config"
	"github.com/wusongbuaa/multica-cnb-adapter/internal/poller"
)

type fakePoller struct {
	opts []poller.Options
	diff map[string]poller.DiffStats
}

func (f *fakePoller) Watched() []string { return []string{"org/group/Repo"} }

func (f *fakePoller) RunOnce(_ context.Context, o poller.Options) poller.Stats {
	f.opts = append(f.opts, o)
	return poller.Stats{MREvents: 3, Errors: []string{}}
}

func (f *fakePoller) Last() *poller.Stats { return nil }

func (f *fakePoller) DiffStats(repo string, number int64) (poller.DiffStats, bool) {
	s, ok := f.diff[strings.ToLower(repo)+"#"+strconv.FormatInt(number, 10)]
	return s, ok
}

func newServer(mutate func(*config.Config)) (*httptest.Server, *fakePoller) {
	cfg := config.Config{
		Repos:                []string{"org/group/Repo"},
		GitLabUsername:       "bot",
		CNBWebURL:            "https://cnb.cool",
		MulticaWebhookURL:    "https://m.example.com/api/webhooks/vcs/0d8e7f6a-5b4c-3d2e-1f0a-9b8c7d6e5f4a",
		MulticaWebhookSecret: "hook-secret",
		CNBToken:             "cnb-secret",
	}
	if mutate != nil {
		mutate(&cfg)
	}
	fp := &fakePoller{}
	s := &Server{Config: cfg, Poller: fp, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	return httptest.NewServer(s.Handler()), fp
}

func do(t *testing.T, method, url string, headers map[string]string) (int, map[string]any, string) {
	t.Helper()
	req, _ := http.NewRequest(method, url, nil)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var m map[string]any
	_ = json.Unmarshal(raw, &m)
	return resp.StatusCode, m, string(raw)
}

func TestUserAnswersTheConfiguredUsername(t *testing.T) {
	srv, _ := newServer(nil)
	defer srv.Close()
	code, body, _ := do(t, "GET", srv.URL+"/api/v4/user", nil)
	if code != 200 || body["username"] != "bot" {
		t.Fatalf("%d %v", code, body)
	}
}

func TestGitLabTokenIsEnforcedWhenSet(t *testing.T) {
	srv, _ := newServer(func(c *config.Config) { c.GitLabToken = "glpat" })
	defer srv.Close()
	if code, _, _ := do(t, "GET", srv.URL+"/api/v4/user", nil); code != 401 {
		t.Fatalf("no token: %d", code)
	}
	if code, _, _ := do(t, "GET", srv.URL+"/api/v4/user", map[string]string{"PRIVATE-TOKEN": "wrong"}); code != 401 {
		t.Fatalf("wrong token: %d", code)
	}
	if code, _, _ := do(t, "GET", srv.URL+"/api/v4/user", map[string]string{"PRIVATE-TOKEN": "glpat"}); code != 200 {
		t.Fatalf("right token: %d", code)
	}
}

func TestProjectProbeMatchesWatchedReposExactly(t *testing.T) {
	srv, _ := newServer(nil)
	defer srv.Close()
	// Multica sends url.PathEscape(owner + "/" + name): slashes as %2F.
	code, body, _ := do(t, "GET", srv.URL+"/api/v4/projects/org%2Fgroup%2FRepo", nil)
	if code != 200 || body["path_with_namespace"] != "org/group/Repo" || body["name"] != "Repo" {
		t.Fatalf("%d %v", code, body)
	}
	for _, path := range []string{"org%2Fgroup%2Frepo", "org%2Fother", "1/merge_requests"} {
		if code, _, _ := do(t, "GET", srv.URL+"/api/v4/projects/"+path, nil); code != 404 {
			t.Errorf("%s: %d", path, code)
		}
	}
}

func TestHealthzRevealsNoSecrets(t *testing.T) {
	srv, _ := newServer(nil)
	defer srv.Close()
	code, _, raw := do(t, "GET", srv.URL+"/healthz", nil)
	if code != 200 {
		t.Fatal(code)
	}
	for _, secret := range []string{"hook-secret", "cnb-secret", "0d8e7f6a", "m.example.com"} {
		if strings.Contains(raw, secret) {
			t.Errorf("healthz leaks %q: %s", secret, raw)
		}
	}
}

func TestAdminPollNeedsTheAdminToken(t *testing.T) {
	srv, fp := newServer(nil)
	if code, _, _ := do(t, "POST", srv.URL+"/admin/poll", nil); code != 404 {
		t.Fatalf("disabled without a token: %d", code)
	}
	srv.Close()

	srv, fp = newServer(func(c *config.Config) { c.AdminToken = "adm" })
	defer srv.Close()
	if code, _, _ := do(t, "POST", srv.URL+"/admin/poll", map[string]string{"Authorization": "Bearer nope"}); code != 401 {
		t.Fatalf("wrong token: %d", code)
	}
	code, body, _ := do(t, "POST", srv.URL+"/admin/poll?force=1&dry_run=true", map[string]string{"Authorization": "Bearer adm"})
	if code != 200 || body["mr_events"] != float64(3) {
		t.Fatalf("%d %v", code, body)
	}
	if len(fp.opts) != 1 || !fp.opts[0].Force || !fp.opts[0].DryRun {
		t.Fatalf("options: %+v", fp.opts)
	}
}

func TestUnknownPathsAreAGitLabShaped404(t *testing.T) {
	srv, _ := newServer(nil)
	defer srv.Close()
	code, body, _ := do(t, "GET", srv.URL+"/api/v4/groups", nil)
	if code != 404 || body["message"] != "404 Not Found" {
		t.Fatalf("%d %v", code, body)
	}
}

// Multica's request, as gitlabProvider.PullRequestStats builds it.
const statsQuery = `query($path: ID!, $iid: String!) {
  project(fullPath: $path) { mergeRequest(iid: $iid) { diffStatsSummary { additions deletions fileCount } } }
}`

func graphql(t *testing.T, url, token string, body any) (int, string) {
	t.Helper()
	raw, _ := json.Marshal(body)
	req, _ := http.NewRequest("POST", url+"/api/graphql", bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, strings.TrimSpace(string(out))
}

func statsRequest(path string, iid any) map[string]any {
	return map[string]any{"query": statsQuery, "variables": map[string]any{"path": path, "iid": iid}}
}

func TestGraphQLAnswersDiffStatsSummary(t *testing.T) {
	srv, fp := newServer(func(c *config.Config) { c.GitLabToken = "glpat" })
	defer srv.Close()
	fp.diff = map[string]poller.DiffStats{"org/group/repo#42": {Additions: 26, Deletions: 2, Files: 3}}

	if code, _ := graphql(t, srv.URL, "wrong", statsRequest("org/group/Repo", "42")); code != 401 {
		t.Fatalf("wrong token: %d", code)
	}
	cases := []struct {
		name, path string
		iid        any
		want       string
	}{
		{"recorded", "org/group/Repo", "42", `{"data":{"project":{"mergeRequest":{"diffStatsSummary":{"additions":26,"deletions":2,"fileCount":3}}}}}`},
		{"numeric iid", "org/group/Repo", 42, `{"data":{"project":{"mergeRequest":{"diffStatsSummary":{"additions":26,"deletions":2,"fileCount":3}}}}}`},
		{"not recorded", "org/group/Repo", "7", `{"data":{"project":{"mergeRequest":{"diffStatsSummary":null}}}}`},
		{"unwatched repo", "org/other", "42", `{"data":{"project":null}}`},
	}
	for _, tc := range cases {
		code, body := graphql(t, srv.URL, "glpat", statsRequest(tc.path, tc.iid))
		if code != 200 || body != tc.want {
			t.Errorf("%s: %d %s", tc.name, code, body)
		}
	}
}

func TestGraphQLRejectsOtherQueries(t *testing.T) {
	srv, _ := newServer(nil)
	defer srv.Close()
	for name, req := range map[string]any{
		"other query": map[string]any{"query": "{ currentUser { username } }"},
		"no iid":      statsRequest("org/group/Repo", nil),
		"bad iid":     statsRequest("org/group/Repo", "abc"),
	} {
		code, body := graphql(t, srv.URL, "", req)
		if code != 200 || !strings.Contains(body, `"errors"`) || strings.Contains(body, `"data"`) {
			t.Errorf("%s: %d %s", name, code, body)
		}
	}
}

// Multica's lookup has a fixed shape. Anything else that reaches the
// endpoint is not answered as GraphQL: it is a 400, and no more than 64 KiB
// of it is read.
func TestGraphQLRefusesABodyItCannotRead(t *testing.T) {
	srv, _ := newServer(nil)
	defer srv.Close()
	for name, body := range map[string][]byte{
		"not JSON":  []byte(`<html>Sign in</html>`),
		"truncated": []byte(`{"query":`),
		"too large": []byte(`{"query":"` + strings.Repeat("x", 64<<10) + `"}`),
	} {
		req, _ := http.NewRequest("POST", srv.URL+"/api/graphql", bytes.NewReader(body))
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest || strings.TrimSpace(string(raw)) != `{"errors":[{"message":"invalid request body"}]}` {
			t.Errorf("%s: %d %s", name, resp.StatusCode, raw)
		}
	}
}
