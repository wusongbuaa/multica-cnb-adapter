package multica

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
)

func TestRepoURLsReadsTheWorkspaceAndRenewsTheTokenOnceADay(t *testing.T) {
	var calls []string
	renewStatus := http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls = append(calls, r.Method+" "+r.URL.Path)
		if r.Header.Get("Authorization") != "Bearer mul_right" {
			http.Error(w, `{"error":"invalid token"}`, http.StatusUnauthorized)
			return
		}
		if r.Method == http.MethodPost {
			w.WriteHeader(renewStatus)
			return
		}
		_, _ = w.Write([]byte(`{"id":"ws","repos":[{"url":"https://cnb.cool/org/a"},{"url":"https://github.com/org/b.git","description":"x"}]}`))
	}))
	defer srv.Close()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))

	// A renewal Multica refuses does not keep the list from being read.
	renewStatus = http.StatusForbidden
	ws := NewWorkspace(srv.URL, "ws", "mul_right", log)
	for range 2 {
		urls, err := ws.RepoURLs(context.Background())
		if err != nil || !slices.Equal(urls, []string{"https://cnb.cool/org/a", "https://github.com/org/b.git"}) {
			t.Fatalf("%v %v", urls, err)
		}
	}
	want := []string{"POST /api/tokens/current/renew", "GET /api/workspaces/ws", "GET /api/workspaces/ws"}
	if !slices.Equal(calls, want) {
		t.Fatalf("calls = %v", calls)
	}

	if _, err := NewWorkspace(srv.URL, "ws", "mul_wrong", log).RepoURLs(context.Background()); err == nil {
		t.Fatal("a rejected token must be an error")
	}
}
