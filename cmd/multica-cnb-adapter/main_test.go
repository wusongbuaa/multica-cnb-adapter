package main

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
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
	t.Setenv("ADAPTER_HOME", t.TempDir())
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
	var gotEvent, gotToken, gotBody string
	multicaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotEvent, gotToken = r.Header.Get("X-Gitlab-Event"), r.Header.Get("X-Gitlab-Token")
		raw, _ := io.ReadAll(r.Body)
		gotBody = string(raw)
		if gotToken != "right" {
			http.Error(w, "invalid signature", http.StatusUnauthorized)
			return
		}
		w.WriteHeader(http.StatusAccepted)
	}))
	defer multicaSrv.Close()

	t.Setenv("ADAPTER_HOME", t.TempDir())
	t.Setenv("ADAPTER_MULTICA_WEBHOOK_URL", multicaSrv.URL+"/api/webhooks/vcs/x")
	t.Setenv("ADAPTER_MULTICA_WEBHOOK_SECRET", "right")
	t.Setenv("ADAPTER_CNB_TOKEN", "tok")
	t.Setenv("ADAPTER_CNB_API_URL", cnbSrv.URL)
	t.Setenv("ADAPTER_CNB_REPOS", "org/ok")

	var out, errOut bytes.Buffer
	if code := run([]string{"check"}, &out, &errOut); code != 0 {
		t.Fatalf("code %d:\n%s%s", code, out.String(), errOut.String())
	}
	// Multica mirrors a System Hook only when its object_kind is
	// merge_request; the probe names itself instead, so it is authenticated,
	// acknowledged and dropped.
	if gotEvent != "System Hook" || gotBody != `{"object_kind":"multica_cnb_adapter_check"}` {
		t.Fatalf("check must use an event Multica ignores, sent %q %s", gotEvent, gotBody)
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

func TestCheckReadsTheRepositoryListFromMultica(t *testing.T) {
	cnbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`[]`)) }))
	defer cnbSrv.Close()
	// A repository listed twice, once with a .git suffix, is polled once.
	repos := `[{"url":"https://cnb.cool/org/b"},{"url":"https://github.com/org/x"},{"url":"https://cnb.cool/org/a.git"},{"url":"https://cnb.cool/org/b.git"}]`
	multicaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/workspaces/ws" {
			_, _ = w.Write([]byte(`{"repos":` + repos + `}`))
		}
	}))
	defer multicaSrv.Close()
	t.Setenv("ADAPTER_HOME", t.TempDir())
	t.Setenv("ADAPTER_MULTICA_WEBHOOK_URL", multicaSrv.URL+"/api/webhooks/vcs/x")
	t.Setenv("ADAPTER_MULTICA_WEBHOOK_SECRET", "s")
	t.Setenv("ADAPTER_MULTICA_TOKEN", "mul_x")
	t.Setenv("ADAPTER_MULTICA_WORKSPACE_ID", "ws")
	t.Setenv("ADAPTER_CNB_TOKEN", "tok")
	t.Setenv("ADAPTER_CNB_API_URL", cnbSrv.URL)

	var out, errOut bytes.Buffer
	if code := run([]string{"check"}, &out, &errOut); code != 0 {
		t.Fatalf("code %d:\n%s%s", code, out.String(), errOut.String())
	}
	for _, want := range []string{"2 CNB repositories", "✓ CNB org/a:", "✓ CNB org/b:"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, out.String())
		}
	}
	if got := strings.Count(out.String(), "✓ CNB org/b:"); got != 1 {
		t.Errorf("org/b was reported %d times:\n%s", got, out.String())
	}
	if strings.Index(out.String(), "org/a") > strings.Index(out.String(), "org/b") {
		t.Errorf("repositories are not reported in order:\n%s", out.String())
	}

	repos = `[]` // what a guest's token sees
	out.Reset()
	if code := run([]string{"check"}, &out, &errOut); code != 1 || !strings.Contains(out.String(), "✗ Multica repository list") {
		t.Fatalf("code %d:\n%s", code, out.String())
	}
}

func TestInitCreatesAPrivateEnvFileAndNeverOverwritesIt(t *testing.T) {
	home := filepath.Join(t.TempDir(), "adapter-home")
	t.Setenv("ADAPTER_HOME", home)
	var out, errOut bytes.Buffer
	if code := run([]string{"init"}, &out, &errOut); code != 0 {
		t.Fatalf("init: %d %s", code, errOut.String())
	}
	path := filepath.Join(home, "env")
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("env file mode %v", info.Mode().Perm())
	}
	if dir, _ := os.Stat(home); dir.Mode().Perm() != 0o700 {
		t.Fatalf("home mode %v", dir.Mode().Perm())
	}
	if err := os.WriteFile(path, []byte("ADAPTER_CNB_TOKEN=mine\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if code := run([]string{"init"}, &out, &errOut); code != 1 {
		t.Fatalf("second init: %d", code)
	}
	if got, _ := os.ReadFile(path); string(got) != "ADAPTER_CNB_TOKEN=mine\n" {
		t.Fatalf("init overwrote the env file: %q", got)
	}
}

func TestInitPrintWritesTheTemplateOnly(t *testing.T) {
	home := filepath.Join(t.TempDir(), "adapter-home")
	t.Setenv("ADAPTER_HOME", home)
	var out, errOut bytes.Buffer
	if code := run([]string{"init", "--print"}, &out, &errOut); code != 0 || !strings.Contains(out.String(), "ADAPTER_CNB_TOKEN=") {
		t.Fatalf("init --print: %d %q", code, out.String())
	}
	if _, err := os.Stat(home); !os.IsNotExist(err) {
		t.Fatalf("init --print created %s", home)
	}
}

func TestCheckReadsTheEnvFileInTheHomeDirectory(t *testing.T) {
	home := t.TempDir()
	t.Setenv("ADAPTER_HOME", home)
	// An unreachable but complete configuration: check must get past config
	// loading (exit 1 for the failed probes, not 2 for a config error).
	content := "ADAPTER_MULTICA_WEBHOOK_URL=http://127.0.0.1:1/h\nADAPTER_MULTICA_WEBHOOK_SECRET=s\nADAPTER_CNB_TOKEN=t\nADAPTER_CNB_API_URL=http://127.0.0.1:1\nADAPTER_CNB_REPOS=org/a\n"
	if err := os.WriteFile(filepath.Join(home, "env"), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	var out, errOut bytes.Buffer
	if code := run([]string{"check"}, &out, &errOut); code != 1 {
		t.Fatalf("check: %d\n%s%s", code, out.String(), errOut.String())
	}
}
