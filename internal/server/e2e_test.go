package server_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/wusongbuaa/multica-cnb-adapter/internal/cnb"
	"github.com/wusongbuaa/multica-cnb-adapter/internal/config"
	"github.com/wusongbuaa/multica-cnb-adapter/internal/multica"
	"github.com/wusongbuaa/multica-cnb-adapter/internal/poller"
	"github.com/wusongbuaa/multica-cnb-adapter/internal/server"
)

const fixtureRepo = "example-org/platform/demo-repo"

// TestMulticaReadsChangeCountsWhileHandlingTheHook runs the real poller,
// CNB client, delivery client and server. The fake Multica does what
// Multica's GitLab provider does: on a Merge Request Hook, before answering,
// it asks the instance's /api/graphql for the merge request's
// diffStatsSummary with the connection token.
func TestMulticaReadsChangeCountsWhileHandlingTheHook(t *testing.T) {
	fixture := func(name string) []byte {
		raw, err := os.ReadFile(filepath.Join("..", "testdata", "cnb", name))
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	cnbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		switch {
		case strings.HasSuffix(p, "/-/pulls"):
			_, _ = w.Write(fixture("list-pulls.json"))
		case strings.HasSuffix(p, "/-/pulls/550/files"):
			_, _ = w.Write([]byte(`[{"filename":"a.go","additions":20,"deletions":1,"patch":"@@"},{"filename":"b.go","additions":6,"deletions":1},{"filename":"c.md","additions":0,"deletions":0}]`))
		case strings.HasSuffix(p, "/files"):
			http.Error(w, `{"errmsg":"boom"}`, http.StatusBadGateway)
		case strings.HasSuffix(p, "/-/pulls/550/commit-statuses"):
			_, _ = w.Write(fixture("commit-statuses-550.json"))
		case strings.HasSuffix(p, "/commit-statuses"):
			_, _ = w.Write([]byte(`{"state":"success"}`))
		case strings.HasPrefix(p, "/users/"):
			_, _ = w.Write(fixture("user.json"))
		case strings.HasSuffix(p, "/-/pulls/550"):
			_, _ = w.Write(fixture("get-pull-550.json"))
		default:
			_, _ = w.Write([]byte(`{"body":""}`))
		}
	}))
	defer cnbSrv.Close()

	type summary struct {
		Additions int32 `json:"additions"`
		Deletions int32 `json:"deletions"`
		FileCount int32 `json:"fileCount"`
	}
	var mu sync.Mutex
	var adapterURL string
	got := map[string]*summary{}

	multicaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Gitlab-Event") != "Merge Request Hook" {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		var hook struct {
			Project struct {
				PathWithNamespace string `json:"path_with_namespace"`
			} `json:"project"`
			ObjectAttributes struct {
				IID int64 `json:"iid"`
			} `json:"object_attributes"`
		}
		_ = json.NewDecoder(r.Body).Decode(&hook)

		// gitlabProvider.PullRequestStats, unchanged since Multica v0.14.3.
		payload, _ := json.Marshal(map[string]any{
			"query": `query($path: ID!, $iid: String!) {
  project(fullPath: $path) { mergeRequest(iid: $iid) { diffStatsSummary { additions deletions fileCount } } }
}`,
			"variables": map[string]string{"path": hook.Project.PathWithNamespace, "iid": jsonNumber(hook.ObjectAttributes.IID)},
		})
		ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
		defer cancel()
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, adapterURL+"/api/graphql", bytes.NewReader(payload))
		req.Header.Set("Authorization", "Bearer glpat")
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Errorf("stats lookup: %v", err)
			w.WriteHeader(http.StatusAccepted)
			return
		}
		defer resp.Body.Close()
		var out struct {
			Data struct {
				Project *struct {
					MergeRequest *struct {
						DiffStatsSummary *summary `json:"diffStatsSummary"`
					} `json:"mergeRequest"`
				} `json:"project"`
			} `json:"data"`
			Errors []struct {
				Message string `json:"message"`
			} `json:"errors"`
		}
		if resp.StatusCode != 200 || json.NewDecoder(resp.Body).Decode(&out) != nil || len(out.Errors) > 0 {
			t.Errorf("stats lookup: status %d errors %v", resp.StatusCode, out.Errors)
		}
		var s *summary
		if p := out.Data.Project; p != nil && p.MergeRequest != nil {
			s = p.MergeRequest.DiffStatsSummary
		}
		mu.Lock()
		got[jsonNumber(hook.ObjectAttributes.IID)] = s
		mu.Unlock()
		w.WriteHeader(http.StatusAccepted)
	}))
	defer multicaSrv.Close()

	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	cfg := config.Config{Repos: []string{fixtureRepo}, GitLabToken: "glpat", GitLabUsername: "bot", CNBWebURL: "https://cnb.cool"}
	p := &poller.Poller{
		CNB:       cnb.NewClient(cnbSrv.URL, "cnb-token"),
		Sender:    multica.NewClient(multicaSrv.URL+"/api/webhooks/vcs/x", "secret"),
		Log:       log,
		Repos:     cfg.Repos,
		PageSize:  50,
		StatePath: filepath.Join(t.TempDir(), poller.StateFileName),
	}
	if err := p.Init(); err != nil {
		t.Fatal(err)
	}
	adapter := httptest.NewServer((&server.Server{Config: cfg, Poller: p, Log: log}).Handler())
	defer adapter.Close()
	adapterURL = adapter.URL

	done := make(chan poller.Stats, 1)
	go func() { done <- p.RunOnce(context.Background(), poller.Options{Force: true}) }()
	var st poller.Stats
	select {
	case st = <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("the cycle did not finish: the stats lookup blocks on the poller")
	}
	if st.MREvents == 0 || len(st.Errors) != 0 {
		t.Fatalf("cycle: %+v", st)
	}

	mu.Lock()
	defer mu.Unlock()
	if s := got["550"]; s == nil || *s != (summary{Additions: 26, Deletions: 2, FileCount: 3}) {
		t.Fatalf("PR 550 counts = %+v (all: %v)", s, got)
	}
	if s, asked := got["548"]; !asked || s != nil {
		t.Errorf("PR 548 (failed read) asked=%v counts=%+v", asked, s)
	}
	for iid, s := range got {
		if iid != "550" && s != nil {
			t.Errorf("PR %s: counts from a failed read must not be answered: %+v", iid, s)
		}
	}
}

func jsonNumber(n int64) string {
	raw, _ := json.Marshal(n)
	return string(raw)
}
