// Command multica-cnb-adapter makes CNB repositories show up in Multica as
// if they were hosted on a self-managed GitLab: pull request cards, issue
// links, checks and merge-driven issue status.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"syscall"
	"time"

	"github.com/wusongbuaa/multica-cnb-adapter/internal/cnb"
	"github.com/wusongbuaa/multica-cnb-adapter/internal/config"
	"github.com/wusongbuaa/multica-cnb-adapter/internal/multica"
	"github.com/wusongbuaa/multica-cnb-adapter/internal/poller"
	"github.com/wusongbuaa/multica-cnb-adapter/internal/server"
	"github.com/wusongbuaa/multica-cnb-adapter/internal/version"
)

const usage = `multica-cnb-adapter connects CNB repositories to Multica as a self-hosted GitLab.

Usage:
  multica-cnb-adapter init [--print]            create the env file to fill in (--print: write it to stdout)
  multica-cnb-adapter check [--env-file FILE]   validate configuration, CNB access and the Multica webhook
  multica-cnb-adapter serve [--env-file FILE]   run the adapter
  multica-cnb-adapter healthcheck               exit 0 if the local adapter answers /healthz
  multica-cnb-adapter version                   print the version

Everything lives in the home directory, ~/.multica-cnb-adapter (set ADAPTER_HOME
to move it): the env file "env" and the state file "state.json". Settings are
ADAPTER_* environment variables; the env file, or the one given with
--env-file, supplies those not set in the environment.
See https://github.com/wusongbuaa/multica-cnb-adapter
`

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, usage)
		return 2
	}
	cmd, rest := args[0], args[1:]
	switch cmd {
	case "init":
		return initHome(rest, stdout, stderr)
	case "serve":
		return serve(rest, stderr)
	case "check":
		return check(rest, stdout, stderr)
	case "healthcheck":
		return healthcheck(stderr)
	case "version", "--version", "-v":
		fmt.Fprintln(stdout, version.Version)
		return 0
	case "help", "--help", "-h":
		fmt.Fprint(stdout, usage)
		return 0
	default:
		fmt.Fprintf(stderr, "unknown command %q\n\n%s", cmd, usage)
		return 2
	}
}

func loadConfig(name string, args []string, stderr io.Writer) (config.Config, bool) {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(stderr)
	envFile := fs.String("env-file", "", "load ADAPTER_* variables from this KEY=VALUE file")
	if err := fs.Parse(args); err != nil {
		return config.Config{}, false
	}
	cfg, err := config.Load(*envFile)
	if err != nil {
		fmt.Fprintf(stderr, "configuration error:\n%v\n", err)
		return cfg, false
	}
	return cfg, true
}

func newLogger(cfg config.Config, w io.Writer) *slog.Logger {
	opts := &slog.HandlerOptions{Level: cfg.LogLevel}
	if cfg.LogFormat == "json" {
		return slog.New(slog.NewJSONHandler(w, opts))
	}
	return slog.New(slog.NewTextHandler(w, opts))
}

// repoLister returns the CNB repositories in Multica's repository list, or nil
// when the configuration names them itself.
func repoLister(cfg config.Config, log *slog.Logger) func(context.Context) ([]string, error) {
	if len(cfg.Repos) > 0 {
		return nil
	}
	ws := multica.NewWorkspace(cfg.MulticaAPIURL, cfg.MulticaWorkspaceID, cfg.MulticaToken, log)
	return func(ctx context.Context) ([]string, error) {
		urls, err := ws.RepoURLs(ctx)
		if err != nil {
			return nil, err
		}
		var repos []string
		for _, u := range urls {
			if repo, ok := cnb.RepoPath(cfg.CNBWebURL, u); ok && !slices.Contains(repos, repo) {
				repos = append(repos, repo)
			}
		}
		if len(repos) == 0 {
			// Also what a guest's token sees, so it is not taken as "watch nothing".
			return nil, fmt.Errorf("the Multica workspace lists no repository on %s", cfg.CNBWebURL)
		}
		slices.Sort(repos)
		return repos, nil
	}
}

func serve(args []string, stderr io.Writer) int {
	cfg, ok := loadConfig("serve", args, stderr)
	if !ok {
		return 2
	}
	log := newLogger(cfg, stderr)
	if err := os.MkdirAll(cfg.Home, 0o700); err != nil {
		log.Error("cannot create the home directory", "home", cfg.Home, "err", err)
		return 1
	}
	if cfg.EnvFile != "" {
		if info, err := os.Stat(cfg.EnvFile); err == nil && info.Mode().Perm()&0o077 != 0 {
			log.Warn("the env file holds secrets but is readable by other users; chmod 600 it", "env_file", cfg.EnvFile, "mode", info.Mode().Perm().String())
		}
	}

	p := &poller.Poller{
		CNB:         cnb.NewClient(cfg.CNBAPIURL, cfg.CNBToken),
		Sender:      multica.NewClient(cfg.MulticaWebhookURL, cfg.MulticaWebhookSecret),
		Log:         log,
		Repos:       cfg.Repos,
		ListRepos:   repoLister(cfg, log),
		PageSize:    cfg.PageSize,
		ChecksWatch: cfg.ChecksWatch,
		StatePath:   filepath.Join(cfg.Home, poller.StateFileName),
	}
	if err := p.Init(); err != nil {
		log.Error("cannot load state; move the file aside to start fresh", "err", err)
		return 1
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	srv := &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           (&server.Server{Config: cfg, Poller: p, Log: log}).Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	ln, err := net.Listen("tcp", cfg.ListenAddr)
	if err != nil {
		log.Error("cannot listen", "addr", cfg.ListenAddr, "err", err)
		return 1
	}
	log.Info("multica-cnb-adapter started", "version", version.Version, "listen", ln.Addr().String(),
		"repos", p.Watched(), "poll_interval", cfg.PollInterval.String(), "checks_watch", cfg.ChecksWatch.String(),
		"env_file", cfg.EnvFile, "state", p.StatePath)

	go p.Run(ctx, cfg.PollInterval)
	errc := make(chan error, 1)
	go func() { errc <- srv.Serve(ln) }()

	select {
	case <-ctx.Done():
	case err := <-errc:
		if !errors.Is(err, http.ErrServerClosed) {
			log.Error("http server stopped", "err", err)
			return 1
		}
	}
	log.Info("shutting down")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = srv.Shutdown(shutdownCtx)
	return 0
}

// check validates configuration and the outbound credentials without
// delivering anything: it reads the repository list, lists one page of PRs per
// repository and sends Multica an event type it acknowledges and ignores.
func check(args []string, stdout, stderr io.Writer) int {
	cfg, ok := loadConfig("check", args, stderr)
	if !ok {
		return 2
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	failed := false

	repos := cfg.Repos
	if list := repoLister(cfg, newLogger(cfg, stderr)); list != nil {
		var err error
		if repos, err = list(ctx); err != nil {
			failed = true
			fmt.Fprintf(stdout, "✗ Multica repository list: %v\n", err)
		} else {
			fmt.Fprintf(stdout, "✓ Multica repository list: %d CNB repositories\n", len(repos))
		}
	}

	client := cnb.NewClient(cfg.CNBAPIURL, cfg.CNBToken)
	for _, repo := range repos {
		items, err := client.ListPulls(ctx, repo, 1)
		if err != nil {
			failed = true
			fmt.Fprintf(stdout, "✗ CNB %s: %v\n", repo, err)
			continue
		}
		fmt.Fprintf(stdout, "✓ CNB %s: readable (%d PR on the first page)\n", repo, len(items))
	}

	err := multica.NewClient(cfg.MulticaWebhookURL, cfg.MulticaWebhookSecret).
		Send(ctx, "System Hook", map[string]string{"object_kind": "multica_cnb_adapter_check"})
	var rejected *multica.RejectedError
	switch {
	case err == nil:
		fmt.Fprintln(stdout, "✓ Multica webhook: URL and secret accepted")
	case errors.As(err, &rejected) && rejected.Status == http.StatusUnauthorized:
		failed = true
		fmt.Fprintln(stdout, "✗ Multica webhook: secret rejected (HTTP 401); copy ADAPTER_MULTICA_WEBHOOK_SECRET again")
	case errors.As(err, &rejected) && rejected.Status == http.StatusNotFound:
		failed = true
		fmt.Fprintln(stdout, "✗ Multica webhook: unknown connection (HTTP 404); check the URL and that the VCS integration is enabled")
	default:
		failed = true
		fmt.Fprintf(stdout, "✗ Multica webhook: %v\n", err)
	}

	if failed {
		return 1
	}
	return 0
}

// initHome creates the home directory and an env file to fill in. It never
// overwrites an existing env file.
func initHome(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("init", flag.ContinueOnError)
	fs.SetOutput(stderr)
	printOnly := fs.Bool("print", false, "write the env file template to stdout instead of creating the file")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *printOnly {
		fmt.Fprint(stdout, config.EnvTemplate)
		return 0
	}
	path, err := config.DefaultEnvFile()
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if errors.Is(err, os.ErrExist) {
		fmt.Fprintf(stderr, "%s already exists; edit it, or move it away to start over\n", path)
		return 1
	}
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	if _, err := io.WriteString(f, config.EnvTemplate); err != nil {
		f.Close()
		fmt.Fprintln(stderr, err)
		return 1
	}
	if err := f.Close(); err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	fmt.Fprintf(stdout, "Created %s\n\nFill in the required values, then run:\n  multica-cnb-adapter check\n  multica-cnb-adapter serve\n", path)
	return 0
}

// healthcheck probes the local /healthz, for container health checks. It only
// resolves ADAPTER_LISTEN_ADDR so it works without the full configuration.
func healthcheck(stderr io.Writer) int {
	addr := config.ListenAddr()
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	client := &http.Client{Timeout: 3 * time.Second}
	resp, err := client.Get("http://" + net.JoinHostPort(host, port) + "/healthz")
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		fmt.Fprintln(stderr, "healthz:", resp.Status)
		return 1
	}
	return 0
}
