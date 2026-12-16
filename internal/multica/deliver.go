// Package multica delivers GitLab-shaped webhook events to Multica and reads
// the workspace's repository list from it.
//
// The adapter never touches Multica's database. Multica authenticates the
// event by comparing X-Gitlab-Token with the connection's webhook secret and
// routes it by X-Gitlab-Event ("Merge Request Hook", "Pipeline Hook"); any
// other header value is acknowledged with 202 and dropped, so the header is
// fixed by the caller's event type, never taken from user input.
package multica

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/wusongbuaa/multica-cnb-adapter/internal/version"
)

// Sender is what the poller needs to deliver an event.
type Sender interface {
	Send(ctx context.Context, event string, payload any) error
}

// RejectedError is a delivery Multica answered with a non-2xx status: 401 is
// a wrong secret, 404 an unknown connection.
type RejectedError struct {
	Status int
	Body   string
}

func (e *RejectedError) Error() string {
	if e.Body == "" {
		return fmt.Sprintf("HTTP %d", e.Status)
	}
	return fmt.Sprintf("HTTP %d: %s", e.Status, e.Body)
}

// Client posts events to one Multica webhook URL.
type Client struct {
	URL    string
	Secret string
	HTTP   *http.Client
}

// NewClient returns a client with a 30s timeout.
func NewClient(url, secret string) *Client {
	return &Client{URL: url, Secret: secret, HTTP: &http.Client{Timeout: 30 * time.Second}}
}

// Send posts one event. Only a 2xx answer counts as delivered.
func (c *Client) Send(ctx context.Context, event string, payload any) error {
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.URL, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Gitlab-Event", event)
	req.Header.Set("X-Gitlab-Token", c.Secret)
	req.Header.Set("User-Agent", version.UserAgent())
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	text, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return &RejectedError{Status: resp.StatusCode, Body: strings.TrimSpace(string(text))}
	}
	return nil
}
