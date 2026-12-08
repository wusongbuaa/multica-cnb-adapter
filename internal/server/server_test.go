package server

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/wusongbuaa/multica-cnb-adapter/internal/config"
	"github.com/wusongbuaa/multica-cnb-adapter/internal/poller"
)

type fakePoller struct{ opts []poller.Options }

func (f *fakePoller) RunOnce(_ context.Context, o poller.Options) poller.Stats {
	f.opts = append(f.opts, o)
	return poller.Stats{MREvents: 3, Errors: []string{}}
}

func (f *fakePoller) Last() *poller.Stats { return nil }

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
