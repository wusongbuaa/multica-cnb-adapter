package multica

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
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

// Multica renews a token only in its last seven days, and only a personal
// access token; it answers 400 for anything else. None of that may keep the
// repository list from being read in the same call.
func TestARenewalMulticaDoesNotGrantStillReadsTheList(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
	}{
		{"renewed", http.StatusOK, `{"expires_at":"2027-03-29T00:00:00Z","renewed":true}`},
		{"not due yet", http.StatusOK, `{"expires_at":"2027-01-05T00:00:00Z","renewed":false}`},
		{"not a personal access token", http.StatusBadRequest, `{"error":"only personal access tokens can be renewed"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls []string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls = append(calls, r.Method+" "+r.URL.Path)
				if r.Header.Get("Authorization") != "Bearer mul_x" {
					http.Error(w, `{"error":"invalid token"}`, http.StatusUnauthorized)
					return
				}
				if r.Method == http.MethodPost {
					w.WriteHeader(tc.status)
					_, _ = w.Write([]byte(tc.body))
					return
				}
				_, _ = w.Write([]byte(`{"repos":[{"url":"https://cnb.cool/org/a"}]}`))
			}))
			defer srv.Close()
			log := slog.New(slog.NewTextHandler(io.Discard, nil))

			ws := NewWorkspace(srv.URL, "ws", "mul_x", log)
			urls, err := ws.RepoURLs(context.Background())
			if err != nil || !slices.Equal(urls, []string{"https://cnb.cool/org/a"}) {
				t.Fatalf("%v %v", urls, err)
			}
			want := []string{"POST /api/tokens/current/renew", "GET /api/workspaces/ws"}
			if !slices.Equal(calls, want) {
				t.Fatalf("calls = %v", calls)
			}
		})
	}
}

// A renewal that never gets an answer is logged and left until tomorrow; the
// list is still read.
func TestARenewalThatFailsToConnectStillReadsTheList(t *testing.T) {
	var mu sync.Mutex
	var calls []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		calls = append(calls, r.Method)
		mu.Unlock()
		if r.Method == http.MethodPost {
			<-r.Context().Done() // the client gives up first
			return
		}
		_, _ = w.Write([]byte(`{"repos":[{"url":"https://cnb.cool/org/a"}]}`))
	}))
	defer srv.Close()
	var logs bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logs, nil))

	ws := NewWorkspace(srv.URL, "ws", "mul_x", log)
	ws.HTTP = &http.Client{Timeout: 200 * time.Millisecond}
	urls, err := ws.RepoURLs(context.Background())
	if err != nil || !slices.Equal(urls, []string{"https://cnb.cool/org/a"}) {
		t.Fatalf("%v %v", urls, err)
	}
	if !strings.Contains(logs.String(), "Multica token renewal failed") {
		t.Fatalf("nothing logged:\n%s", logs.String())
	}
	mu.Lock()
	defer mu.Unlock()
	if !slices.Equal(calls, []string{"POST", "GET"}) {
		t.Fatalf("calls = %v", calls)
	}
}

// A list the adapter cannot make sense of is an error, never an empty list:
// empty would read as "watch nothing".
func TestAWorkspaceAnswerTheAdapterCannotReadIsAnError(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
	}{
		{"not JSON", http.StatusOK, `<html>Sign in</html>`},
		{"truncated", http.StatusOK, `{"repos":[{"url":"https://cnb.cool/org/a"}]`},
		{"empty", http.StatusOK, ``},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()
			log := slog.New(slog.NewTextHandler(io.Discard, nil))

			_, err := NewWorkspace(srv.URL, "ws", "mul_x", log).RepoURLs(context.Background())
			if err == nil || !strings.Contains(err.Error(), "/api/workspaces/ws: unexpected response") {
				t.Fatalf("got %v", err)
			}
		})
	}
}

// A guest's token is in order and lists nothing. RepoURLs reports that as the
// empty list it is; the command line turns it into an error (see
// TestCheckReadsTheRepositoryListFromMultica).
func TestAGuestsTokenListsNoRepository(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"id":"ws","repos":[]}`))
	}))
	defer srv.Close()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))

	urls, err := NewWorkspace(srv.URL, "ws", "mul_x", log).RepoURLs(context.Background())
	if err != nil || len(urls) != 0 {
		t.Fatalf("%v %v", urls, err)
	}
}
