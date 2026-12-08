package multica

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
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
