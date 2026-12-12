// Package poller turns CNB's pull-request state into Multica events.
//
// CNB has no webhook the adapter can consume, so state is pulled. Each cycle
// lists every watched repository's most recently updated PRs, compares each
// with the remembered state, and delivers an event only when something
// Multica cares about moved. Properties the design relies on:
//
//   - Cold start is silent. With no remembered state the first cycle records
//     what it sees and delivers nothing; otherwise every historical PR would
//     reach Multica at once and merged ones would move their issues. A
//     backfill is an explicit, forced cycle.
//   - A rejected delivery is retried. State advances only when Multica
//     answered 2xx. Multica's updated_at gate makes a repeated event harmless.
//   - Unfinished checks are followed. A PR merged while CI runs, or pushed off
//     the list page, keeps having its checks read until they finish or the
//     watch timeout runs out.
//   - CNB rate limiting stops the cycle. After an HTTP 429 the rest of the
//     cycle's CNB requests are skipped and retried next cycle.
package poller

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/wusongbuaa/multica-cnb-adapter/internal/cnb"
	"github.com/wusongbuaa/multica-cnb-adapter/internal/gitlab"
	"github.com/wusongbuaa/multica-cnb-adapter/internal/multica"
)

// Stats summarises one cycle.
type Stats struct {
	StartedAt       time.Time `json:"started_at"`
	DurationMS      int64     `json:"duration_ms"`
	Cold            bool      `json:"cold"`
	DryRun          bool      `json:"dry_run,omitempty"`
	Repos           int       `json:"repos"`
	PRs             int       `json:"prs"`
	Watched         int       `json:"watched"`
	MREvents        int       `json:"mr_events"`
	PipelineEvents  int       `json:"pipeline_events"`
	WouldMREvents   int       `json:"would_mr_events,omitempty"`
	WouldPipeEvents int       `json:"would_pipeline_events,omitempty"`
	RateLimited     bool      `json:"rate_limited,omitempty"`
	Errors          []string  `json:"errors"`
}

// Options controls a manual cycle.
type Options struct {
	// Force treats an empty state as warm, which is how history is backfilled.
	Force bool
	// DryRun counts what would be delivered without delivering or saving.
	DryRun bool
}

// Poller owns the state file and runs cycles one at a time.
type Poller struct {
	CNB         cnb.API
	Sender      multica.Sender
	Log         *slog.Logger
	Repos       []string
	PageSize    int
	ChecksWatch time.Duration
	StatePath   string
	Now         func() time.Time

	mu    sync.Mutex
	state State

	lastMu sync.Mutex
	last   *Stats

	diff diffStore
}

// Init loads the state file. An unreadable or foreign state file is an
// error: silently starting cold would hide it.
func (p *Poller) Init() error {
	s, err := LoadState(p.StatePath)
	if err != nil {
		return err
	}
	p.state = s
	if p.Now == nil {
		p.Now = time.Now
	}
	return nil
}

// Last returns the most recent cycle's stats, or nil.
func (p *Poller) Last() *Stats {
	p.lastMu.Lock()
	defer p.lastMu.Unlock()
	return p.last
}

// Run polls every interval until ctx is done.
func (p *Poller) Run(ctx context.Context, interval time.Duration) {
	for {
		p.RunOnce(ctx, Options{})
		select {
		case <-ctx.Done():
			return
		case <-time.After(interval):
		}
	}
}

// RunOnce runs one cycle and saves the state unless it is a dry run.
func (p *Poller) RunOnce(ctx context.Context, opts Options) Stats {
	p.mu.Lock()
	defer p.mu.Unlock()

	state := p.state
	if opts.DryRun {
		state = p.state.clone()
	}
	c := &cycle{
		p:       p,
		ctx:     ctx,
		state:   state,
		now:     p.Now(),
		cold:    len(p.state.PRs) == 0 && !opts.Force,
		dryRun:  opts.DryRun,
		avatars: map[string]string{},
		stats:   Stats{StartedAt: p.Now(), DryRun: opts.DryRun, Errors: []string{}},
	}
	c.stats.Cold = c.cold
	c.run()

	if !opts.DryRun {
		p.state = c.state
		if err := SaveState(p.StatePath, p.state); err != nil {
			c.stats.Errors = append(c.stats.Errors, "save state: "+err.Error())
		}
	}
	c.stats.DurationMS = p.Now().Sub(c.stats.StartedAt).Milliseconds()

	attrs := []any{
		"cold", c.stats.Cold, "repos", c.stats.Repos, "prs", c.stats.PRs, "watched", c.stats.Watched,
		"mr_events", c.stats.MREvents, "pipeline_events", c.stats.PipelineEvents,
		"errors", len(c.stats.Errors), "duration_ms", c.stats.DurationMS,
	}
	if opts.DryRun {
		attrs = append(attrs, "dry_run", true, "would_mr_events", c.stats.WouldMREvents, "would_pipeline_events", c.stats.WouldPipeEvents)
	}
	if len(c.stats.Errors) > 0 {
		p.Log.Warn("poll cycle finished with errors", append(attrs, "first_error", c.stats.Errors[0])...)
	} else {
		p.Log.Info("poll cycle", attrs...)
	}

	stats := c.stats
	if !opts.DryRun {
		p.lastMu.Lock()
		p.last = &stats
		p.lastMu.Unlock()
	}
	return stats
}

type cycle struct {
	p       *Poller
	ctx     context.Context
	state   State
	now     time.Time
	cold    bool
	dryRun  bool
	avatars map[string]string
	stats   Stats
}

func (c *cycle) fail(format string, args ...any) {
	c.stats.Errors = append(c.stats.Errors, fmt.Sprintf(format, args...))
}

// cnbErr records a CNB failure and stops further CNB calls on HTTP 429.
func (c *cycle) cnbErr(what string, err error) {
	if cnb.IsRateLimited(err) {
		if !c.stats.RateLimited {
			c.fail("CNB rate limit reached at %s; the rest of this cycle is retried next cycle", what)
		}
		c.stats.RateLimited = true
		return
	}
	c.fail("%s: %v", what, err)
}

func (c *cycle) run() {
	for _, repo := range c.p.Repos {
		if c.stats.RateLimited || c.ctx.Err() != nil {
			return
		}
		items, err := c.p.CNB.ListPulls(c.ctx, repo, c.p.PageSize)
		if err != nil {
			c.cnbErr(repo, err)
			continue
		}
		c.stats.Repos++
		listed := map[string]bool{}
		for _, raw := range items {
			if c.stats.RateLimited {
				break
			}
			var pr cnb.Pull
			if err := json.Unmarshal(raw, &pr); err != nil {
				c.fail("%s: undecodable pull request: %v", repo, err)
				continue
			}
			key := prKey(repo, pr.Number.Or(0))
			listed[key] = true
			c.pollPR(repo, key, pr)
		}
		if !c.cold && !c.stats.RateLimited {
			c.pollWatched(repo, listed)
		}
	}
}

func prKey(repo string, number int64) string { return fmt.Sprintf("%s#%d", repo, number) }

func (c *cycle) watching(e Entry) bool {
	if c.p.ChecksWatch <= 0 || !gitlab.ChecksUnfinished(e.Checks) {
		return false
	}
	return e.ChecksSince == nil || c.now.Sub(*e.ChecksSince) < c.p.ChecksWatch
}

func (c *cycle) pollPR(repo, key string, pr cnb.Pull) {
	entry := c.state.PRs[key]
	sig := signatureOf(pr)
	changed := entry.Sig == nil || *entry.Sig != sig
	c.stats.PRs++

	recorded := true
	if changed && !c.cold {
		recorded = c.deliverMR(repo, key, pr)
	}
	if recorded {
		entry.Sig = &sig
	}

	// Checks are read every cycle for an open PR (they move without the PR
	// changing), once more for a PR that just changed, and while a closed or
	// merged PR's checks are unfinished and under watch.
	if pr.State == "open" || (changed && !c.cold) || (!c.cold && c.watching(entry)) {
		entry = c.pollChecks(repo, key, pr, entry)
	}
	if !entry.empty() {
		c.state.PRs[key] = entry
	}
}

// deliverMR sends a Merge Request Hook and reports whether the PR's
// signature may be recorded.
func (c *cycle) deliverMR(repo, key string, pr cnb.Pull) bool {
	if c.dryRun {
		c.stats.WouldMREvents++
		return false
	}
	if c.stats.RateLimited {
		return false
	}
	number := pr.Number.Or(0)

	// list-pulls leaves body empty, and the hook overwrites the whole PR
	// row: sending it without the body would drop every issue link the
	// description's closing keywords carry. No body, no event.
	detail, err := c.p.CNB.GetPull(c.ctx, repo, number)
	if err != nil {
		c.cnbErr(key+" body", err)
		return false
	}
	pr.Body = detail.Body
	c.readDiffStats(repo, key, number)

	// The avatar is cosmetic: a failed lookup sends the event without it.
	if pr.Author != nil && pr.Author.Username != "" {
		name := pr.Author.Username
		avatar, seen := c.avatars[name]
		if !seen {
			if u, err := c.p.CNB.User(c.ctx, name); err == nil {
				avatar = u.Avatar
			} else {
				c.p.Log.Debug("avatar lookup failed", "user", name, "err", err)
			}
			c.avatars[name] = avatar
		}
		if avatar != "" {
			author := *pr.Author
			author.Avatar = avatar
			pr.Author = &author
		}
	}

	if err := c.p.Sender.Send(c.ctx, gitlab.MergeRequestHook, gitlab.MergeRequest(pr, "")); err != nil {
		c.fail("deliver %s merge request: %v", key, err)
		return false
	}
	c.stats.MREvents++
	c.p.Log.Info("delivered merge request", "pr", key, "state", pr.State, "merged", pr.IsMerged)
	return true
}

// readDiffStats reads the PR's change counts for Multica's lookup, which
// arrives while the hook is being delivered. The counts are cosmetic: a failed
// read sends the hook anyway, and the lookup then answers "not available", so
// Multica keeps the counts it stored for the same head.
func (c *cycle) readDiffStats(repo, key string, number int64) {
	files, err := c.p.CNB.PullFiles(c.ctx, repo, number)
	if err != nil {
		c.p.diff.forget(repo, number)
		if cnb.IsRateLimited(err) {
			c.cnbErr(key+" files", err)
		} else {
			c.p.Log.Warn("change counts lookup failed; the hook is sent without them", "pr", key, "err", err)
		}
		return
	}
	c.p.diff.set(repo, number, sumFiles(files))
}

// pollChecks reads the PR's checks and delivers a Pipeline Hook when the
// state or the head it belongs to moved. It returns the updated entry.
func (c *cycle) pollChecks(repo, key string, pr cnb.Pull, entry Entry) Entry {
	if gitlab.ChecksUnfinished(entry.Checks) && entry.ChecksSince == nil {
		// Recorded without a watch clock: it starts at this read.
		now := c.now
		entry.ChecksSince = &now
	}
	if c.stats.RateLimited {
		return entry
	}
	checks, err := c.p.CNB.CommitStatuses(c.ctx, repo, pr.Number.Or(0))
	if err != nil {
		c.cnbErr(key+" checks", err)
		return entry
	}
	head := pr.Head.SHA
	if checks.State == "" || (checks.State == entry.Checks && head == entry.ChecksSHA) {
		return entry
	}
	if !c.cold {
		if c.dryRun {
			c.stats.WouldPipeEvents++
			return entry
		}
		if err := c.p.Sender.Send(c.ctx, gitlab.PipelineHook, gitlab.Pipeline(pr, checks)); err != nil {
			c.fail("deliver %s pipeline: %v", key, err)
			return entry
		}
		c.stats.PipelineEvents++
		c.p.Log.Info("delivered pipeline", "pr", key, "checks", checks.State, "sha", short(head))
	}
	if gitlab.ChecksUnfinished(checks.State) {
		// The watch clock runs from the first unfinished state seen for this
		// head; pending → running on the same head keeps it.
		if head != entry.ChecksSHA || !gitlab.ChecksUnfinished(entry.Checks) {
			now := c.now
			entry.ChecksSince = &now
		}
	} else {
		entry.ChecksSince = nil
	}
	entry.Checks, entry.ChecksSHA = checks.State, head
	return entry
}

// pollWatched follows unfinished checks of this repo's PRs that list-pulls
// did not return (pushed off the page by newer activity).
func (c *cycle) pollWatched(repo string, listed map[string]bool) {
	prefix := repo + "#"
	keys := make([]string, 0)
	for key, entry := range c.state.PRs {
		if strings.HasPrefix(key, prefix) && !listed[key] && c.watching(entry) {
			keys = append(keys, key)
		}
	}
	sort.Strings(keys)
	for _, key := range keys {
		if c.stats.RateLimited {
			return
		}
		var number int64
		if _, err := fmt.Sscanf(strings.TrimPrefix(key, prefix), "%d", &number); err != nil {
			continue
		}
		c.stats.Watched++
		pr, err := c.p.CNB.GetPull(c.ctx, repo, number)
		if err != nil {
			c.cnbErr(key, err)
			continue
		}
		c.state.PRs[key] = c.pollChecks(repo, key, pr, c.state.PRs[key])
	}
}

func short(sha string) string {
	if len(sha) > 8 {
		return sha[:8]
	}
	return sha
}
