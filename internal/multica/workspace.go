package multica

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/wusongbuaa/multica-cnb-adapter/internal/version"
)

// renewInterval is how often the token's renewal is offered. Multica extends a
// token only in its last 7 days, so once a day leaves several attempts.
const renewInterval = 24 * time.Hour

// Workspace reads one workspace through Multica's REST API with a personal
// access token.
type Workspace struct {
	BaseURL string
	ID      string
	Token   string
	HTTP    *http.Client
	Log     *slog.Logger

	renewed time.Time
}

// NewWorkspace returns a reader with a 30s timeout.
func NewWorkspace(baseURL, id, token string, log *slog.Logger) *Workspace {
	return &Workspace{BaseURL: baseURL, ID: id, Token: token, HTTP: &http.Client{Timeout: 30 * time.Second}, Log: log}
}

// RepoURLs returns the workspace's repository list. Once a day it also renews
// the token, as Multica's own daemon does: a token that expires would
// otherwise stop the list from following Multica after 90 days. Not safe for
// concurrent use.
func (w *Workspace) RepoURLs(ctx context.Context) ([]string, error) {
	if time.Since(w.renewed) >= renewInterval {
		w.renewed = time.Now()
		if err := w.call(ctx, http.MethodPost, "/api/tokens/current/renew", nil); err != nil {
			w.Log.Warn("Multica token renewal failed; it is tried again tomorrow", "err", err)
		}
	}
	var ws struct {
		Repos []struct {
			URL string `json:"url"`
		} `json:"repos"`
	}
	if err := w.call(ctx, http.MethodGet, "/api/workspaces/"+url.PathEscape(w.ID), &ws); err != nil {
		return nil, err
	}
	urls := make([]string, 0, len(ws.Repos))
	for _, r := range ws.Repos {
		urls = append(urls, r.URL)
	}
	return urls, nil
}

func (w *Workspace) call(ctx context.Context, method, path string, out any) error {
	req, err := http.NewRequestWithContext(ctx, method, w.BaseURL+path, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+w.Token)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", version.UserAgent())
	resp, err := w.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		text, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return &RejectedError{Status: resp.StatusCode, Body: strings.TrimSpace(string(text))}
	}
	if out == nil {
		return nil
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(out); err != nil {
		return fmt.Errorf("%s: unexpected response: %w", path, err)
	}
	return nil
}
