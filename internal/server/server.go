// Package server is the adapter's inbound HTTP surface.
//
// Multica treats the adapter as a self-hosted GitLab instance and calls:
//
//   - GET /api/v4/user when the connection is created; the username becomes
//     the connection's account login.
//   - GET /api/v4/projects/{owner%2Fname} to check that the connection can
//     read a repository named in a System Hook. The adapter sends no System
//     Hooks, but answers truthfully: 200 only for watched repositories.
//
// Besides those, GET /healthz reports liveness and the last poll cycle, and
// POST /admin/poll runs a cycle on demand (requires ADAPTER_ADMIN_TOKEN).
package server

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/wusongbuaa/multica-cnb-adapter/internal/config"
	"github.com/wusongbuaa/multica-cnb-adapter/internal/poller"
	"github.com/wusongbuaa/multica-cnb-adapter/internal/version"
)

// Poller is what the server needs from the poller.
type Poller interface {
	RunOnce(ctx context.Context, opts poller.Options) poller.Stats
	Last() *poller.Stats
	Watched() []string
	DiffStats(repo string, number int64) (poller.DiffStats, bool)
}

// Server holds the handler's dependencies.
type Server struct {
	Config config.Config
	Poller Poller
	Log    *slog.Logger
}

// Handler returns the routed HTTP handler.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", s.health)
	mux.HandleFunc("POST /admin/poll", s.adminPoll)
	mux.Handle("GET /api/v4/user", s.gitlabAuth(http.HandlerFunc(s.user)))
	mux.Handle("GET /api/v4/version", s.gitlabAuth(http.HandlerFunc(s.version)))
	mux.Handle("GET /api/v4/projects/{project...}", s.gitlabAuth(http.HandlerFunc(s.project)))
	mux.Handle("POST /api/graphql", s.gitlabAuth(http.HandlerFunc(s.graphql)))
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusNotFound, map[string]string{"message": "404 Not Found"})
	})
	return s.logRequests(mux)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func tokenEqual(got, want string) bool {
	return want != "" && subtle.ConstantTimeCompare([]byte(got), []byte(want)) == 1
}

func bearer(r *http.Request) string {
	if v, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer "); ok {
		return strings.TrimSpace(v)
	}
	return ""
}

// gitlabAuth checks the token Multica sends (PRIVATE-TOKEN, as GitLab
// clients do) when ADAPTER_GITLAB_TOKEN is set.
func (s *Server) gitlabAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		want := s.Config.GitLabToken
		if want != "" {
			got := r.Header.Get("PRIVATE-TOKEN")
			if got == "" {
				got = bearer(r)
			}
			if !tokenEqual(got, want) {
				writeJSON(w, http.StatusUnauthorized, map[string]string{"message": "401 Unauthorized"})
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) user(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"id":         1,
		"username":   s.Config.GitLabUsername,
		"name":       s.Config.GitLabUsername,
		"state":      "active",
		"locked":     false,
		"avatar_url": nil,
		"web_url":    s.Config.CNBWebURL,
		"is_admin":   false,
	})
}

func (s *Server) version(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"version":    "16.11.0",
		"revision":   "multica-cnb-adapter " + version.Version,
		"enterprise": false,
	})
}

// project answers Multica's repository access probe. The match is exact and
// case-sensitive: Multica compares path_with_namespace byte for byte with the
// owner/name from an event this adapter sent, which carries CNB's casing.
func (s *Server) project(w http.ResponseWriter, r *http.Request) {
	path := strings.Trim(r.PathValue("project"), "/")
	if !slices.Contains(s.Poller.Watched(), path) {
		writeJSON(w, http.StatusNotFound, map[string]string{"message": "404 Project Not Found"})
		return
	}
	name := path[strings.LastIndex(path, "/")+1:]
	writeJSON(w, http.StatusOK, map[string]any{
		"name":                name,
		"path_with_namespace": path,
		"web_url":             s.Config.CNBWebURL + "/" + path,
	})
}

// graphql answers the one GitLab GraphQL query Multica sends:
//
//	project(fullPath: $path) { mergeRequest(iid: $iid) { diffStatsSummary { additions deletions fileCount } } }
//
// An unwatched repository reads as a missing project and a PR without
// recorded counts as a missing summary, which is what GitLab answers for
// things the token cannot see; Multica then keeps the counts it has. Any
// other query is a GraphQL error.
func (s *Server) graphql(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Query     string         `json:"query"`
		Variables map[string]any `json:"variables"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"errors": []map[string]string{{"message": "invalid request body"}}})
		return
	}
	if !strings.Contains(req.Query, "diffStatsSummary") {
		writeJSON(w, http.StatusOK, map[string]any{"errors": []map[string]string{{"message": "only mergeRequest.diffStatsSummary is supported"}}})
		return
	}
	path, _ := req.Variables["path"].(string)
	iid, ok := graphqlInt(req.Variables["iid"])
	if path == "" || !ok {
		writeJSON(w, http.StatusOK, map[string]any{"errors": []map[string]string{{"message": "variables path and iid are required"}}})
		return
	}
	data := func(project any) {
		writeJSON(w, http.StatusOK, map[string]any{"data": map[string]any{"project": project}})
	}
	if !slices.ContainsFunc(s.Poller.Watched(), func(repo string) bool { return strings.EqualFold(repo, path) }) {
		data(nil)
		return
	}
	var summary any
	if st, ok := s.Poller.DiffStats(path, iid); ok {
		summary = map[string]int64{"additions": st.Additions, "deletions": st.Deletions, "fileCount": st.Files}
	}
	data(map[string]any{"mergeRequest": map[string]any{"diffStatsSummary": summary}})
}

// graphqlInt reads a GraphQL String or Int variable as a positive integer.
func graphqlInt(v any) (int64, bool) {
	var n int64
	switch t := v.(type) {
	case string:
		parsed, err := strconv.ParseInt(t, 10, 64)
		if err != nil {
			return 0, false
		}
		n = parsed
	case float64:
		n = int64(t)
		if float64(n) != t {
			return 0, false
		}
	default:
		return 0, false
	}
	return n, n > 0
}

func (s *Server) health(w http.ResponseWriter, _ *http.Request) {
	source := "multica"
	if len(s.Config.Repos) > 0 {
		source = "ADAPTER_CNB_REPOS"
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":            true,
		"version":       version.Version,
		"repos":         len(s.Poller.Watched()),
		"repo_source":   source,
		"poll_interval": s.Config.PollInterval.String(),
		"last_poll":     s.Poller.Last(),
	})
}

func (s *Server) adminPoll(w http.ResponseWriter, r *http.Request) {
	if s.Config.AdminToken == "" {
		writeJSON(w, http.StatusNotFound, map[string]string{"message": "admin endpoint disabled: set ADAPTER_ADMIN_TOKEN"})
		return
	}
	if !tokenEqual(bearer(r), s.Config.AdminToken) {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"message": "401 Unauthorized"})
		return
	}
	q := r.URL.Query()
	truthy := func(k string) bool { v := strings.ToLower(q.Get(k)); return v == "1" || v == "true" || v == "yes" }
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Minute)
	defer cancel()
	writeJSON(w, http.StatusOK, s.Poller.RunOnce(ctx, poller.Options{Force: truthy("force"), DryRun: truthy("dry_run")}))
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) WriteHeader(code int) {
	r.status = code
	r.ResponseWriter.WriteHeader(code)
}

// logRequests logs Multica's GitLab API calls and admin calls at info (they
// are rare and worth seeing) and everything else at debug.
func (s *Server) logRequests(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(rec, r)
		level := slog.LevelDebug
		if strings.HasPrefix(r.URL.Path, "/api/") || strings.HasPrefix(r.URL.Path, "/admin/") {
			level = slog.LevelInfo
		}
		s.Log.Log(r.Context(), level, "http request", "method", r.Method, "path", r.URL.Path, "status", rec.status, "remote", r.RemoteAddr)
	})
}
