package multica

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/wusongbuaa/multica-cnb-adapter/internal/cnb"
	"github.com/wusongbuaa/multica-cnb-adapter/internal/gitlab"
)

func TestSendSetsTheHeadersMulticaAuthenticatesAndRoutesOn(t *testing.T) {
	var got http.Header
	var body string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Clone()
		b, _ := io.ReadAll(r.Body)
		body = string(b)
		w.WriteHeader(http.StatusAccepted)
	}))
	defer srv.Close()

	if err := NewClient(srv.URL, "s3cret").Send(context.Background(), "Pipeline Hook", map[string]string{"object_kind": "pipeline"}); err != nil {
		t.Fatal(err)
	}
	if got.Get("X-Gitlab-Event") != "Pipeline Hook" || got.Get("X-Gitlab-Token") != "s3cret" || got.Get("Content-Type") != "application/json" {
		t.Fatalf("headers: %v", got)
	}
	if body != `{"object_kind":"pipeline"}` {
		t.Fatalf("body: %s", body)
	}
}

func TestANon2xxAnswerIsARejection(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "invalid signature", http.StatusUnauthorized)
	}))
	defer srv.Close()

	err := NewClient(srv.URL, "wrong").Send(context.Background(), "Merge Request Hook", struct{}{})
	var rejected *RejectedError
	if !errors.As(err, &rejected) || rejected.Status != http.StatusUnauthorized {
		t.Fatalf("got %v", err)
	}
}

// The Merge Request Hook goes out under the headers Multica authenticates and
// routes on too, and names the adapter.
func TestAMergeRequestHookCarriesTheSameHeadersAndNamesTheAdapter(t *testing.T) {
	var got http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Clone()
		w.WriteHeader(http.StatusAccepted)
	}))
	defer srv.Close()

	payload := gitlab.MergeRequest(cnb.Pull{Number: cnb.Int{Value: 550, Valid: true}}, "")
	if err := NewClient(srv.URL, "right").Send(context.Background(), gitlab.MergeRequestHook, payload); err != nil {
		t.Fatal(err)
	}
	if got.Get("X-Gitlab-Event") != gitlab.MergeRequestHook || got.Get("X-Gitlab-Token") != "right" || got.Get("Content-Type") != "application/json" {
		t.Fatalf("headers: %v", got)
	}
	if ua := got.Get("User-Agent"); !strings.HasPrefix(ua, "multica-cnb-adapter/") {
		t.Fatalf("User-Agent: %q", ua)
	}
}

// Multica answers a hook it drops with 202 all the same; anything else, from
// Multica or from whatever sits before it, is a rejection the poller retries.
func TestAnythingButA2xxAnswerIsARejection(t *testing.T) {
	status := http.StatusAccepted
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
	}))
	defer srv.Close()
	client := NewClient(srv.URL, "s")

	for _, code := range []int{http.StatusOK, http.StatusAccepted} {
		status = code
		if err := client.Send(context.Background(), gitlab.MergeRequestHook, gitlab.MergeRequestEvent{}); err != nil {
			t.Fatalf("%d: %v", code, err)
		}
	}
	for _, code := range []int{http.StatusMovedPermanently, http.StatusBadRequest, http.StatusNotFound, 500, 502, 503} {
		status = code
		err := client.Send(context.Background(), gitlab.MergeRequestHook, gitlab.MergeRequestEvent{})
		var rejected *RejectedError
		if !errors.As(err, &rejected) || rejected.Status != code {
			t.Errorf("%d: got %v", code, err)
		}
	}
}

// A webhook that cannot be reached is an error, not a delivery and not an
// answer from Multica.
func TestAnUnreachableWebhookIsAnError(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	url := srv.URL
	srv.Close()

	err := NewClient(url, "s").Send(context.Background(), gitlab.MergeRequestHook, gitlab.MergeRequestEvent{})
	var rejected *RejectedError
	if err == nil || errors.As(err, &rejected) {
		t.Fatalf("got %v", err)
	}
}
