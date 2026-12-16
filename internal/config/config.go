// Package config loads and validates the adapter configuration.
//
// Every setting is an environment variable with the ADAPTER_ prefix. An env
// file (KEY=VALUE lines) can supply them too: the one given with --env-file,
// or else the env file in the adapter's home directory if there is one. A
// variable already set in the process environment wins over the file, so
// `docker run -e` and systemd overrides behave as expected.
package config

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Defaults for optional settings.
const (
	DefaultListenAddr     = ":8080"
	DefaultCNBAPIURL      = "https://api.cnb.cool"
	DefaultCNBWebURL      = "https://cnb.cool"
	DefaultGitLabUsername = "multica-cnb-adapter"
	DefaultPollInterval   = 3 * time.Minute
	DefaultPageSize       = 50
	DefaultChecksWatch    = 6 * time.Hour

	MinPollInterval = 10 * time.Second
	MaxPageSize     = 100
)

// Config is a validated configuration.
type Config struct {
	// Home is the directory holding the env file and state.json.
	Home string
	// EnvFile is the env file that was loaded, or "" if none was.
	EnvFile string

	ListenAddr string

	MulticaWebhookURL    string
	MulticaWebhookSecret string
	// MulticaAPIURL, MulticaToken and MulticaWorkspaceID read the workspace's
	// repository list, which decides what is watched when Repos is empty.
	MulticaAPIURL      string
	MulticaToken       string
	MulticaWorkspaceID string

	CNBToken  string
	CNBAPIURL string
	CNBWebURL string
	// Repos, when set, is the fixed list of repositories to watch.
	Repos []string

	PollInterval time.Duration
	PageSize     int
	ChecksWatch  time.Duration

	// GitLabUsername is what GET /api/v4/user answers; Multica stores it as
	// the connection's account login.
	GitLabUsername string
	// GitLabToken, when set, must match the PRIVATE-TOKEN Multica sends to the
	// GitLab API endpoints (the access token entered when connecting).
	GitLabToken string
	// AdminToken enables POST /admin/poll for callers presenting it as a
	// bearer token. Empty disables the admin endpoint.
	AdminToken string

	LogLevel  slog.Level
	LogFormat string
}

// Env is a lookup over environment variables.
type Env func(key string) (string, bool)

// Load builds a Config from the process environment, with an env file
// underneath it: envFile if given (it must exist), otherwise the env file in
// the home directory if it exists.
func Load(envFile string) (Config, error) {
	home, err := Home()
	if err != nil {
		return Config{}, err
	}
	explicit := envFile != ""
	if !explicit {
		envFile = filepath.Join(home, EnvFileName)
	}
	values, err := readEnvFile(envFile)
	switch {
	case err == nil:
	case !explicit && isNotExist(err):
		envFile, values = "", nil
	default:
		return Config{}, fmt.Errorf("env file: %w", err)
	}
	if _, ok := values[HomeEnv]; ok {
		return Config{}, fmt.Errorf("%s: %s cannot be set in an env file because it decides where the env file is; set it in the process environment", envFile, HomeEnv)
	}
	cfg, err := FromEnv(func(key string) (string, bool) {
		if v, ok := os.LookupEnv(key); ok {
			return v, true
		}
		v, ok := values[key]
		return v, ok
	})
	cfg.Home, cfg.EnvFile = home, envFile
	return cfg, err
}

// ParseEnvFile reads KEY=VALUE lines. Blank lines and # comments are skipped,
// an optional leading "export " is accepted, and one pair of matching quotes
// around the value is removed.
func ParseEnvFile(r io.Reader) (map[string]string, error) {
	out := map[string]string{}
	scanner := bufio.NewScanner(r)
	line := 0
	for scanner.Scan() {
		line++
		text := strings.TrimSpace(scanner.Text())
		if text == "" || strings.HasPrefix(text, "#") {
			continue
		}
		text = strings.TrimPrefix(text, "export ")
		key, value, ok := strings.Cut(text, "=")
		key = strings.TrimSpace(key)
		if !ok || key == "" {
			return nil, fmt.Errorf("line %d: expected KEY=VALUE", line)
		}
		value = strings.TrimSpace(value)
		if len(value) >= 2 && (value[0] == '"' || value[0] == '\'') && value[len(value)-1] == value[0] {
			value = value[1 : len(value)-1]
		}
		out[key] = value
	}
	return out, scanner.Err()
}

// FromEnv builds a Config from a lookup function, collecting every problem
// instead of stopping at the first.
func FromEnv(env Env) (Config, error) {
	var errs []error
	get := func(key, def string) string {
		if v, ok := env(key); ok && strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
		return def
	}
	required := func(key, why string) string {
		v := get(key, "")
		if v == "" {
			errs = append(errs, fmt.Errorf("%s is required: %s", key, why))
		}
		return v
	}

	cfg := Config{
		ListenAddr:           get("ADAPTER_LISTEN_ADDR", DefaultListenAddr),
		MulticaWebhookURL:    required("ADAPTER_MULTICA_WEBHOOK_URL", "the webhook URL shown when connecting a self-hosted GitLab in Multica"),
		MulticaWebhookSecret: required("ADAPTER_MULTICA_WEBHOOK_SECRET", "the webhook secret shown next to that URL"),
		MulticaAPIURL:        strings.TrimRight(get("ADAPTER_MULTICA_API_URL", ""), "/"),
		MulticaToken:         get("ADAPTER_MULTICA_TOKEN", ""),
		MulticaWorkspaceID:   get("ADAPTER_MULTICA_WORKSPACE_ID", ""),
		CNBToken:             required("ADAPTER_CNB_TOKEN", "a CNB access token with repo-pr:r on every watched repository"),
		CNBAPIURL:            strings.TrimRight(get("ADAPTER_CNB_API_URL", DefaultCNBAPIURL), "/"),
		CNBWebURL:            strings.TrimRight(get("ADAPTER_CNB_WEB_URL", DefaultCNBWebURL), "/"),
		GitLabUsername:       get("ADAPTER_GITLAB_USERNAME", DefaultGitLabUsername),
		GitLabToken:          get("ADAPTER_GITLAB_TOKEN", ""),
		AdminToken:           get("ADAPTER_ADMIN_TOKEN", ""),
		LogFormat:            strings.ToLower(get("ADAPTER_LOG_FORMAT", "text")),
	}

	if get("ADAPTER_STATE_DIR", "") != "" {
		errs = append(errs, fmt.Errorf("ADAPTER_STATE_DIR is no longer supported: state.json lives in the home directory (%s, default ~/%s)", HomeEnv, DirName))
	}
	for _, repo := range strings.Split(get("ADAPTER_CNB_REPOS", ""), ",") {
		if repo = strings.Trim(strings.TrimSpace(repo), "/"); repo != "" {
			cfg.Repos = append(cfg.Repos, repo)
		}
	}
	if len(cfg.Repos) == 0 && (cfg.MulticaToken == "" || cfg.MulticaWorkspaceID == "") {
		errs = append(errs, errors.New("no repositories to watch: set ADAPTER_MULTICA_TOKEN and ADAPTER_MULTICA_WORKSPACE_ID to follow the workspace's repository list, or ADAPTER_CNB_REPOS for a fixed list, e.g. my-org/my-repo"))
	}
	if cfg.MulticaAPIURL == "" {
		// The webhook URL is <API>/api/webhooks/vcs/<connection id>.
		cfg.MulticaAPIURL, _, _ = strings.Cut(cfg.MulticaWebhookURL, "/api/webhooks/")
	}

	for key, raw := range map[string]string{
		"ADAPTER_MULTICA_WEBHOOK_URL": cfg.MulticaWebhookURL,
		"ADAPTER_MULTICA_API_URL":     cfg.MulticaAPIURL,
		"ADAPTER_CNB_API_URL":         cfg.CNBAPIURL,
		"ADAPTER_CNB_WEB_URL":         cfg.CNBWebURL,
	} {
		if raw == "" {
			continue
		}
		if u, err := url.Parse(raw); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			errs = append(errs, fmt.Errorf("%s=%q must be an http:// or https:// URL", key, raw))
		}
	}

	var err error
	if cfg.PollInterval, err = duration(get("ADAPTER_POLL_INTERVAL", ""), DefaultPollInterval); err != nil {
		errs = append(errs, fmt.Errorf("ADAPTER_POLL_INTERVAL: %w", err))
	} else if cfg.PollInterval < MinPollInterval {
		errs = append(errs, fmt.Errorf("ADAPTER_POLL_INTERVAL=%s is below the minimum of %s", cfg.PollInterval, MinPollInterval))
	}
	if cfg.ChecksWatch, err = duration(get("ADAPTER_CHECKS_WATCH_TIMEOUT", ""), DefaultChecksWatch); err != nil {
		errs = append(errs, fmt.Errorf("ADAPTER_CHECKS_WATCH_TIMEOUT: %w", err))
	} else if cfg.ChecksWatch < 0 {
		errs = append(errs, errors.New("ADAPTER_CHECKS_WATCH_TIMEOUT must not be negative"))
	}

	cfg.PageSize = DefaultPageSize
	if raw := get("ADAPTER_POLL_PAGE_SIZE", ""); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > MaxPageSize {
			errs = append(errs, fmt.Errorf("ADAPTER_POLL_PAGE_SIZE=%q must be an integer from 1 to %d", raw, MaxPageSize))
		} else {
			cfg.PageSize = n
		}
	}

	if err := cfg.LogLevel.UnmarshalText([]byte(get("ADAPTER_LOG_LEVEL", "info"))); err != nil {
		errs = append(errs, fmt.Errorf("ADAPTER_LOG_LEVEL: %w", err))
	}
	if cfg.LogFormat != "text" && cfg.LogFormat != "json" {
		errs = append(errs, fmt.Errorf("ADAPTER_LOG_FORMAT=%q must be text or json", cfg.LogFormat))
	}

	return cfg, errors.Join(errs...)
}

// duration accepts a Go duration ("3m", "6h") or a bare number of seconds.
func duration(raw string, def time.Duration) (time.Duration, error) {
	if raw == "" {
		return def, nil
	}
	if n, err := strconv.Atoi(raw); err == nil {
		return time.Duration(n) * time.Second, nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil {
		return 0, fmt.Errorf("%q is not a duration (use 180, 3m or 6h)", raw)
	}
	return d, nil
}
