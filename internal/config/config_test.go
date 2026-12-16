package config

import (
	"log/slog"
	"strings"
	"testing"
	"time"
)

func envOf(m map[string]string) Env {
	return func(key string) (string, bool) {
		v, ok := m[key]
		return v, ok
	}
}

func minimal() map[string]string {
	return map[string]string{
		"ADAPTER_MULTICA_WEBHOOK_URL":    "https://multica.example.com/api/webhooks/vcs/abc",
		"ADAPTER_MULTICA_WEBHOOK_SECRET": "secret",
		"ADAPTER_CNB_TOKEN":              "token",
		"ADAPTER_CNB_REPOS":              "org/a, org/sub/b ,,",
	}
}

func TestDefaults(t *testing.T) {
	cfg, err := FromEnv(envOf(minimal()))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ListenAddr != ":8080" || cfg.PollInterval != 3*time.Minute ||
		cfg.ChecksWatch != 6*time.Hour || cfg.PageSize != 50 || cfg.CNBAPIURL != "https://api.cnb.cool" ||
		cfg.GitLabUsername != "multica-cnb-adapter" || cfg.LogLevel != slog.LevelInfo {
		t.Fatalf("unexpected defaults: %+v", cfg)
	}
	if got := strings.Join(cfg.Repos, "|"); got != "org/a|org/sub/b" {
		t.Fatalf("repos = %q", got)
	}
}

func TestEveryMissingRequiredVariableIsReportedAtOnce(t *testing.T) {
	_, err := FromEnv(envOf(map[string]string{}))
	if err == nil {
		t.Fatal("expected an error")
	}
	for _, key := range []string{"ADAPTER_MULTICA_WEBHOOK_URL", "ADAPTER_MULTICA_WEBHOOK_SECRET", "ADAPTER_CNB_TOKEN", "ADAPTER_CNB_REPOS", "ADAPTER_MULTICA_TOKEN"} {
		if !strings.Contains(err.Error(), key) {
			t.Errorf("error does not name %s: %v", key, err)
		}
	}
}

func TestTheRepositoryListCanComeFromMultica(t *testing.T) {
	env := minimal()
	delete(env, "ADAPTER_CNB_REPOS")
	env["ADAPTER_MULTICA_TOKEN"] = "mul_x"
	if _, err := FromEnv(envOf(env)); err == nil || !strings.Contains(err.Error(), "ADAPTER_MULTICA_WORKSPACE_ID") {
		t.Fatalf("a token without a workspace: %v", err)
	}
	env["ADAPTER_MULTICA_WORKSPACE_ID"] = "ws"
	cfg, err := FromEnv(envOf(env))
	if err != nil || len(cfg.Repos) != 0 || cfg.MulticaAPIURL != "https://multica.example.com" {
		t.Fatalf("%v %+v", err, cfg)
	}
	env["ADAPTER_MULTICA_API_URL"] = "http://backend:8080/"
	if cfg, _ = FromEnv(envOf(env)); cfg.MulticaAPIURL != "http://backend:8080" {
		t.Fatalf("api url = %q", cfg.MulticaAPIURL)
	}
}

func TestDurationsAcceptSecondsOrGoSyntax(t *testing.T) {
	env := minimal()
	env["ADAPTER_POLL_INTERVAL"] = "90"
	env["ADAPTER_CHECKS_WATCH_TIMEOUT"] = "24h"
	cfg, err := FromEnv(envOf(env))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.PollInterval != 90*time.Second || cfg.ChecksWatch != 24*time.Hour {
		t.Fatalf("got %s / %s", cfg.PollInterval, cfg.ChecksWatch)
	}

	env["ADAPTER_CHECKS_WATCH_TIMEOUT"] = "0"
	if cfg, err = FromEnv(envOf(env)); err != nil || cfg.ChecksWatch != 0 {
		t.Fatalf("0 should disable the watch: %v %s", err, cfg.ChecksWatch)
	}
}

func TestInvalidValuesAreRejected(t *testing.T) {
	cases := map[string]string{
		"ADAPTER_POLL_INTERVAL":        "5s",
		"ADAPTER_CHECKS_WATCH_TIMEOUT": "-1h",
		"ADAPTER_POLL_PAGE_SIZE":       "101",
		"ADAPTER_MULTICA_WEBHOOK_URL":  "multica.example.com/hook",
		"ADAPTER_LOG_FORMAT":           "xml",
		"ADAPTER_LOG_LEVEL":            "loud",
		"ADAPTER_STATE_DIR":            "/data",
	}
	for key, value := range cases {
		env := minimal()
		env[key] = value
		if _, err := FromEnv(envOf(env)); err == nil || !strings.Contains(err.Error(), key) {
			t.Errorf("%s=%s: expected an error naming it, got %v", key, value, err)
		}
	}
}

func TestParseEnvFile(t *testing.T) {
	got, err := ParseEnvFile(strings.NewReader(`
# comment
ADAPTER_CNB_TOKEN=abc
export ADAPTER_CNB_REPOS="org/a,org/b"
ADAPTER_GITLAB_USERNAME='bot'
EMPTY=
`))
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"ADAPTER_CNB_TOKEN": "abc", "ADAPTER_CNB_REPOS": "org/a,org/b", "ADAPTER_GITLAB_USERNAME": "bot", "EMPTY": ""}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %q, want %q", k, got[k], v)
		}
	}
	if _, err := ParseEnvFile(strings.NewReader("not a pair")); err == nil {
		t.Error("expected an error for a line without =")
	}
}

func TestProcessEnvironmentWinsOverTheEnvFile(t *testing.T) {
	t.Setenv(HomeEnv, t.TempDir())
	t.Setenv("ADAPTER_CNB_TOKEN", "from-process")
	dir := t.TempDir()
	path := dir + "/env"
	content := "ADAPTER_MULTICA_WEBHOOK_URL=https://m.example.com/h\nADAPTER_MULTICA_WEBHOOK_SECRET=s\nADAPTER_CNB_TOKEN=from-file\nADAPTER_CNB_REPOS=org/a\n"
	if err := writeFile(path, content); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.CNBToken != "from-process" {
		t.Fatalf("CNBToken = %q", cfg.CNBToken)
	}
}
