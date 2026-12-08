package main

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestVersionAndUsage(t *testing.T) {
	var out, errOut bytes.Buffer
	if code := run([]string{"version"}, &out, &errOut); code != 0 || strings.TrimSpace(out.String()) != "dev" {
		t.Fatalf("version: %d %q", code, out.String())
	}
	if code := run(nil, &out, &errOut); code != 2 || !strings.Contains(errOut.String(), "Usage:") {
		t.Fatalf("no args: %d", code)
	}
	if code := run([]string{"bogus"}, &out, &errOut); code != 2 {
		t.Fatalf("unknown command: %d", code)
	}
}

func TestServeRefusesAnIncompleteConfiguration(t *testing.T) {
	t.Setenv("ADAPTER_CNB_TOKEN", "")
	var out, errOut bytes.Buffer
	if code := run([]string{"serve", "--env-file", "/nonexistent/env"}, &out, &errOut); code != 2 {
		t.Fatalf("code %d: %s", code, errOut.String())
	}
}

func TestCheckReportsBothSides(t *testing.T) {
	cnbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/denied/") {
			http.Error(w, `{"errmsg":"forbidden"}`, http.StatusForbidden)
			return
		}
		_, _ = w.Write([]byte(`[{"number":"1"}]`))
	}))
	defer cnbSrv.Close()
	var gotEvent, gotToken string
	multicaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotEvent, gotToken = r.Header.Get("X-Gitlab-Event"), r.Header.Get("X-Gitlab-Token")
		if gotToken != "right" {
			http.Error(w, "invalid signature", http.StatusUnauthorized)
			return
		}
		w.WriteHeader(http.StatusAccepted)
	}))
	defer multicaSrv.Close()

	t.Setenv("ADAPTER_MULTICA_WEBHOOK_URL", multicaSrv.URL+"/api/webhooks/vcs/x")
	t.Setenv("ADAPTER_MULTICA_WEBHOOK_SECRET", "right")
	t.Setenv("ADAPTER_CNB_TOKEN", "tok")
	t.Setenv("ADAPTER_CNB_API_URL", cnbSrv.URL)
	t.Setenv("ADAPTER_CNB_REPOS", "org/ok")

	var out, errOut bytes.Buffer
	if code := run([]string{"check"}, &out, &errOut); code != 0 {
		t.Fatalf("code %d:\n%s%s", code, out.String(), errOut.String())
	}
	if gotEvent != "System Hook" {
		t.Fatalf("check must use an event Multica ignores, sent %q", gotEvent)
	}

	t.Setenv("ADAPTER_MULTICA_WEBHOOK_SECRET", "wrong")
	t.Setenv("ADAPTER_CNB_REPOS", "org/ok,denied/repo")
	out.Reset()
	if code := run([]string{"check"}, &out, &errOut); code != 1 {
		t.Fatalf("expected failure, got %d", code)
	}
	for _, want := range []string{"✓ CNB org/ok", "✗ CNB denied/repo", "secret rejected"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, out.String())
		}
	}
}
