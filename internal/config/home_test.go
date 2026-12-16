package config

import (
	"path/filepath"
	"strings"
	"testing"
)

const completeEnvFile = "ADAPTER_MULTICA_WEBHOOK_URL=https://m.example.com/h\nADAPTER_MULTICA_WEBHOOK_SECRET=s\nADAPTER_CNB_TOKEN=t\nADAPTER_CNB_REPOS=org/a\n"

func TestHomeDefaultsToADirectoryInTheUserHome(t *testing.T) {
	user := t.TempDir()
	t.Setenv("HOME", user)
	t.Setenv(HomeEnv, "")
	home, err := Home()
	if err != nil || home != filepath.Join(user, ".multica-cnb-adapter") {
		t.Fatalf("Home() = %q, %v", home, err)
	}
	t.Setenv(HomeEnv, "relative/dir")
	if home, _ := Home(); !filepath.IsAbs(home) {
		t.Fatalf("ADAPTER_HOME should be made absolute, got %q", home)
	}
}

func TestLoadReadsTheEnvFileInTheHomeDirectory(t *testing.T) {
	home := t.TempDir()
	t.Setenv(HomeEnv, home)
	if err := writeFile(filepath.Join(home, "env"), completeEnvFile); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Home != home || cfg.EnvFile != filepath.Join(home, "env") || cfg.CNBToken != "t" {
		t.Fatalf("got home=%q env=%q token=%q", cfg.Home, cfg.EnvFile, cfg.CNBToken)
	}
}

func TestLoadWorksFromTheEnvironmentAloneWhenThereIsNoEnvFile(t *testing.T) {
	t.Setenv(HomeEnv, t.TempDir())
	for _, line := range strings.Split(strings.TrimSpace(completeEnvFile), "\n") {
		k, v, _ := strings.Cut(line, "=")
		t.Setenv(k, v)
	}
	cfg, err := Load("")
	if err != nil || cfg.EnvFile != "" {
		t.Fatalf("Load() = %q, %v", cfg.EnvFile, err)
	}
}

func TestAnExplicitEnvFileMustExist(t *testing.T) {
	t.Setenv(HomeEnv, t.TempDir())
	if _, err := Load(filepath.Join(t.TempDir(), "missing")); err == nil {
		t.Fatal("expected an error for a missing --env-file")
	}
}

func TestADAPTER_HOMECannotComeFromTheEnvFile(t *testing.T) {
	home := t.TempDir()
	t.Setenv(HomeEnv, home)
	if err := writeFile(filepath.Join(home, "env"), completeEnvFile+"ADAPTER_HOME=/elsewhere\n"); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(""); err == nil || !strings.Contains(err.Error(), HomeEnv) {
		t.Fatalf("expected an error naming %s, got %v", HomeEnv, err)
	}
}

func TestListenAddrComesFromTheEnvironmentThenTheHomeEnvFile(t *testing.T) {
	home := t.TempDir()
	t.Setenv(HomeEnv, home)
	t.Setenv("ADAPTER_LISTEN_ADDR", "")
	if got := ListenAddr(); got != DefaultListenAddr {
		t.Fatalf("no file: %q", got)
	}
	if err := writeFile(filepath.Join(home, "env"), "ADAPTER_LISTEN_ADDR=127.0.0.1:9000\n"); err != nil {
		t.Fatal(err)
	}
	if got := ListenAddr(); got != "127.0.0.1:9000" {
		t.Fatalf("from file: %q", got)
	}
	t.Setenv("ADAPTER_LISTEN_ADDR", ":7000")
	if got := ListenAddr(); got != ":7000" {
		t.Fatalf("from environment: %q", got)
	}
}

func TestTheTemplateNamesEveryRequiredVariable(t *testing.T) {
	for _, key := range []string{"ADAPTER_MULTICA_WEBHOOK_URL=", "ADAPTER_MULTICA_WEBHOOK_SECRET=", "ADAPTER_CNB_TOKEN=", "ADAPTER_MULTICA_WORKSPACE_ID=", "ADAPTER_MULTICA_TOKEN="} {
		if !strings.Contains(EnvTemplate, "\n"+key) {
			t.Errorf("template lacks %s", key)
		}
	}
	values, err := ParseEnvFile(strings.NewReader(EnvTemplate))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := FromEnv(envOf(values)); err == nil {
		t.Fatal("an unfilled template should not be a valid configuration")
	}
}
