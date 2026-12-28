package poller

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/wusongbuaa/multica-cnb-adapter/internal/cnb"
	"github.com/wusongbuaa/multica-cnb-adapter/internal/gitlab"
	"github.com/wusongbuaa/multica-cnb-adapter/internal/multica"
)

const repo = "example-org/platform/demo-repo"

// ---- fakes -----------------------------------------------------------------

type fakeCNB struct {
	pulls   map[string][]json.RawMessage
	details map[int64]cnb.Pull
	checks  cnb.CommitStatuses
	bodies  map[int64]string
	files   map[int64][]cnb.PullFile
	errs    map[string]error
	calls   []string
}

func newFakeCNB() *fakeCNB {
	return &fakeCNB{
		pulls:   map[string][]json.RawMessage{},
		details: map[int64]cnb.Pull{},
		checks:  cnb.CommitStatuses{State: "success"},
		bodies:  map[int64]string{},
		files:   map[int64][]cnb.PullFile{},
		errs:    map[string]error{},
	}
}

func (f *fakeCNB) setPulls(r string, prs ...cnb.Pull) {
	f.pulls[r] = nil
	for _, p := range prs {
		raw, _ := json.Marshal(rawPull(p))
		f.pulls[r] = append(f.pulls[r], raw)
	}
}

func (f *fakeCNB) called(prefix string) bool {
	for _, c := range f.calls {
		if strings.HasPrefix(c, prefix) {
			return true
		}
	}
	return false
}

func (f *fakeCNB) ListPulls(_ context.Context, r string, _ int) ([]json.RawMessage, error) {
	f.calls = append(f.calls, "list:"+r)
	if err := f.errs["list:"+r]; err != nil {
		return nil, err
	}
	return f.pulls[r], nil
}

func (f *fakeCNB) GetPull(_ context.Context, _ string, n int64) (cnb.Pull, error) {
	key := "get:" + itoa(n)
	f.calls = append(f.calls, key)
	if err := f.errs[key]; err != nil {
		return cnb.Pull{}, err
	}
	if p, ok := f.details[n]; ok {
		return p, nil
	}
	return cnb.Pull{Body: f.bodies[n]}, nil
}

func (f *fakeCNB) CommitStatuses(_ context.Context, _ string, n int64) (cnb.CommitStatuses, error) {
	key := "checks:" + itoa(n)
	f.calls = append(f.calls, key)
	if err := f.errs[key]; err != nil {
		return cnb.CommitStatuses{}, err
	}
	return f.checks, nil
}

func (f *fakeCNB) PullFiles(_ context.Context, _ string, n int64) ([]cnb.PullFile, error) {
	key := "files:" + itoa(n)
	f.calls = append(f.calls, key)
	if err := f.errs[key]; err != nil {
		return nil, err
	}
	return f.files[n], nil
}

func (f *fakeCNB) User(_ context.Context, name string) (cnb.User, error) {
	f.calls = append(f.calls, "user:"+name)
	return cnb.User{Username: name}, nil
}

type sent struct {
	event   string
	payload any
}

type fakeSender struct {
	sent []sent
	err  error
	// fail answers, per event, the error that delivery fails with.
	fail func(event string) error
	// during runs inside Send, as Multica's callbacks do while it handles
	// a delivery.
	during func(event string)
}

func (s *fakeSender) Send(_ context.Context, event string, payload any) error {
	if s.during != nil {
		s.during(event)
	}
	err := s.err
	if s.fail != nil {
		err = s.fail(event)
	}
	if err != nil {
		return err
	}
	s.sent = append(s.sent, sent{event, payload})
	return nil
}

func (s *fakeSender) events() []string {
	out := []string{}
	for _, e := range s.sent {
		out = append(out, e.event)
	}
	return out
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

func jsonInt(n int64) string { return strconv.FormatInt(n, 10) }

// rawPull renders a cnb.Pull back into CNB's wire shape.
func rawPull(p cnb.Pull) map[string]any {
	repoBlock := func(r *cnb.Repo) any {
		if r == nil {
			return nil
		}
		return map[string]any{"id": jsonInt(r.ID.Value), "name": r.Name, "path": r.Path, "web_url": r.WebURL}
	}
	ref := func(r cnb.Ref) map[string]any {
		return map[string]any{"ref": r.Ref, "sha": r.SHA, "repo": repoBlock(r.Repo)}
	}
	m := map[string]any{
		"number": jsonInt(p.Number.Value), "state": p.State, "mergeable_state": p.MergeableState,
		"title": p.Title, "body": p.Body, "head": ref(p.Head), "base": ref(p.Base), "repo": repoBlock(p.Repo),
		"created_at": p.CreatedAt, "updated_at": p.UpdatedAt, "closed_at": p.ClosedAt, "is_wip": p.IsWIP, "is_merged": p.IsMerged,
	}
	if p.Author != nil {
		m["author"] = map[string]any{"username": p.Author.Username, "nickname": p.Author.Nickname}
	}
	return m
}

// ---- fixtures --------------------------------------------------------------

func mergedPull(t *testing.T) cnb.Pull {
	t.Helper()
	raw, err := os.ReadFile("../testdata/cnb/pull-550-from-list.json")
	if err != nil {
		t.Fatal(err)
	}
	var p cnb.Pull
	if err := json.Unmarshal(raw, &p); err != nil {
		t.Fatal(err)
	}
	return p
}

func openPull(t *testing.T) cnb.Pull {
	p := mergedPull(t)
	p.State, p.IsMerged, p.MergeableState = "open", false, "mergeable"
	return p
}

const hour = time.Hour

type harness struct {
	t      *testing.T
	cnb    *fakeCNB
	sender *fakeSender
	p      *Poller
	now    time.Time
}

func newHarness(t *testing.T, watch time.Duration) *harness {
	h := &harness{t: t, cnb: newFakeCNB(), sender: &fakeSender{}, now: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	h.p = &Poller{
		CNB: h.cnb, Sender: h.sender, Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Repos: []string{repo}, PageSize: 50, ChecksWatch: watch,
		StatePath: filepath.Join(t.TempDir(), StateFileName),
		Now:       func() time.Time { return h.now },
	}
	if err := h.p.Init(); err != nil {
		t.Fatal(err)
	}
	return h
}

func (h *harness) cycle(opts ...Options) Stats {
	h.cnb.calls = nil
	h.sender.sent = nil
	var o Options
	if len(opts) > 0 {
		o = opts[0]
	}
	return h.p.RunOnce(context.Background(), o)
}

func (h *harness) entry() Entry { return h.p.state.PRs[repo+"#550"] }

// ---- tests -----------------------------------------------------------------

func TestTheFirstPollDeliversOpenPRsAndOnlyRecordsFinishedOnes(t *testing.T) {
	h := newHarness(t, 0)
	h.now = time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	open := openPull(t)
	open.Number.Value = 551
	h.cnb.setPulls(repo, open, mergedPull(t))
	st := h.cycle()
	if st.PRs != 2 || st.MREvents != 1 || st.PipelineEvents != 1 {
		t.Fatalf("stats: %+v", st)
	}
	if mr := h.sender.sent[0].payload.(gitlab.MergeRequestEvent); mr.ObjectAttributes.IID != 551 {
		t.Fatalf("delivered %d", mr.ObjectAttributes.IID)
	}
	if h.entry().Sig == nil || h.cnb.called("checks:550") {
		t.Fatalf("the merged PR should only be recorded: %+v %v", h.entry(), h.cnb.calls)
	}
	if _, err := os.Stat(h.p.StatePath); err != nil {
		t.Fatalf("state not saved: %v", err)
	}
	if h.cycle(); len(h.sender.sent) != 0 {
		t.Fatalf("an unchanged cycle must send nothing: %v", h.sender.events())
	}
}

func TestAnUnseenPRIsHistoryOnlyIfItClosedBeforeItsRepoWasWatched(t *testing.T) {
	h := newHarness(t, 0)
	h.cnb.setPulls(repo)
	h.cycle()
	// Comments move updated_at long after the merge and bring old PRs back
	// onto the list page.
	old, fresh := mergedPull(t), mergedPull(t)
	old.ClosedAt, old.UpdatedAt = "2025-12-31T23:59:59Z", "2026-01-02T00:00:00Z"
	fresh.Number.Value = 551
	fresh.ClosedAt, fresh.UpdatedAt = "2026-01-01T00:00:01Z", "2026-01-02T00:00:00Z"
	h.cnb.setPulls(repo, old, fresh)
	if st := h.cycle(); st.MREvents != 1 {
		t.Fatalf("stats: %+v", st)
	}
	if mr := h.sender.sent[0].payload.(gitlab.MergeRequestEvent); mr.ObjectAttributes.IID != 551 {
		t.Fatalf("delivered %d", mr.ObjectAttributes.IID)
	}
}

func TestAStateFileWithoutReposMissesNothingAcrossTheUpgrade(t *testing.T) {
	path := filepath.Join(t.TempDir(), StateFileName)
	old := `{"version":1,"prs":{"` + repo + `#1":{"sig":{"updated_at":"2026-01-01T00:00:00Z","state":"open","is_merged":false,"is_wip":false,"title":"t","head_sha":"s"}}}}`
	if err := os.WriteFile(path, []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	h := newHarness(t, 0)
	h.p.StatePath = path
	if err := h.p.Init(); err != nil {
		t.Fatal(err)
	}
	h.now = time.Date(2026, 1, 1, 1, 0, 0, 0, time.UTC)
	// Opened and merged while the adapter was down for the upgrade.
	pr := mergedPull(t)
	pr.ClosedAt, pr.UpdatedAt = "2026-01-01T00:30:00Z", "2026-01-01T00:30:00Z"
	h.cnb.setPulls(repo, pr)
	if st := h.cycle(); st.MREvents != 1 {
		t.Fatalf("stats: %+v", st)
	}
}

func TestTheRepositoryListIsFollowed(t *testing.T) {
	h := newHarness(t, 0)
	list, listErr := []string{repo}, error(nil)
	h.p.Repos = nil
	h.p.ListRepos = func(context.Context) ([]string, error) { return list, listErr }
	h.cnb.setPulls(repo, openPull(t))
	if st := h.cycle(); st.Repos != 1 || st.MREvents != 1 {
		t.Fatalf("stats: %+v", st)
	}

	// A repository added in Multica is picked up by the next cycle, and is
	// already watched while its PRs are delivered: Multica asks back then.
	other := openPull(t)
	other.Number.Value = 7
	h.cnb.setPulls("org/new", other)
	list = []string{repo, "org/new"}
	var during []string
	h.sender.during = func(string) { during = h.p.Watched() }
	if st := h.cycle(); st.Repos != 2 || st.MREvents != 1 || !slices.Equal(during, list) {
		t.Fatalf("stats: %+v, watched during delivery: %v", st, during)
	}

	// Multica down: the cycle goes on with the list it had, also after a
	// restart.
	listErr = errors.New("HTTP 502")
	if st := h.cycle(); st.Repos != 2 || len(st.Errors) != 1 {
		t.Fatalf("stats: %+v", st)
	}
	if err := h.p.Init(); err != nil {
		t.Fatal(err)
	}
	if st := h.cycle(); st.Repos != 2 || st.MREvents != 0 {
		t.Fatalf("after a restart: %+v", st)
	}

	// A removed one is left alone and starts over when it comes back.
	list, listErr = []string{repo}, nil
	if h.cycle(); h.cnb.called("list:org/new") {
		t.Fatal("a removed repository is still polled")
	}
	if _, ok := h.p.state.Repos["org/new"]; ok {
		t.Fatal("a removed repository keeps its start time")
	}
}

func TestAChangeDeliversTheMergeRequestWithItsBodyThenThePipeline(t *testing.T) {
	h := newHarness(t, 0)
	pr := openPull(t)
	h.cnb.setPulls(repo, pr)
	h.cycle()

	pr.Title = "DEMO-1: renamed"
	pr.UpdatedAt = "2026-12-01T00:00:00Z"
	h.cnb.setPulls(repo, pr)
	h.cnb.bodies[550] = "Closes DEMO-2"
	st := h.cycle()

	if got := strings.Join(h.sender.events(), ","); got != "Merge Request Hook" || st.MREvents != 1 {
		t.Fatalf("events = %s", got)
	}
	mr := h.sender.sent[0].payload.(gitlab.MergeRequestEvent)
	if mr.ObjectAttributes.Description != "Closes DEMO-2" || mr.ObjectAttributes.Title != "DEMO-1: renamed" {
		t.Fatalf("payload: %+v", mr.ObjectAttributes)
	}
	if st := h.cycle(); st.MREvents != 0 || len(h.sender.sent) != 0 {
		t.Fatal("repeating the same PR must not deliver again")
	}
}

func TestEachSignatureFieldTriggersAnEvent(t *testing.T) {
	mutations := map[string]func(*cnb.Pull){
		"updated_at": func(p *cnb.Pull) { p.UpdatedAt = "2030-01-01T00:00:00Z" },
		"state":      func(p *cnb.Pull) { p.State = "closed" },
		"is_merged":  func(p *cnb.Pull) { p.IsMerged = true },
		"is_wip":     func(p *cnb.Pull) { p.IsWIP = true },
		"title":      func(p *cnb.Pull) { p.Title = "x" },
		"head.sha":   func(p *cnb.Pull) { p.Head.SHA = strings.Repeat("f", 40) },
	}
	for name, mutate := range mutations {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, 0)
			pr := openPull(t)
			h.cnb.setPulls(repo, pr)
			h.cycle()
			mutate(&pr)
			h.cnb.setPulls(repo, pr)
			if st := h.cycle(); st.MREvents != 1 {
				t.Fatalf("mr_events = %d", st.MREvents)
			}
		})
	}
}

func TestARejectedDeliveryIsRetriedNextCycle(t *testing.T) {
	h := newHarness(t, 0)
	pr := openPull(t)
	h.cnb.setPulls(repo, pr)
	h.cycle()
	pr.UpdatedAt = "2030-01-01T00:00:00Z"
	h.cnb.setPulls(repo, pr)

	h.sender.err = &multica.RejectedError{Status: 401}
	if st := h.cycle(); st.MREvents != 0 || len(st.Errors) == 0 || !strings.Contains(st.Errors[0], "HTTP 401") {
		t.Fatalf("stats: %+v", st)
	}
	h.sender.err = nil
	if st := h.cycle(); st.MREvents != 1 {
		t.Fatalf("not retried: %+v", st)
	}
}

// A merge on CNB does not always move updated_at. The adapter delivers the
// new state all the same, with CNB's own timestamp, and then falls silent.
func TestAStateChangeIsDeliveredThoughUpdatedAtStandsStill(t *testing.T) {
	merged, closed, open := mergedPull(t), mergedPull(t), openPull(t)
	closed.State, closed.IsMerged, closed.MergeableState = "closed", false, "mergeable"
	for _, tc := range []struct {
		name, state, action string
		from, to            cnb.Pull
	}{
		{"open to merged", "merged", "merge", open, merged},
		{"open to closed", "closed", "close", open, closed},
		// The adapter reports what CNB reports. Whether Multica keeps a
		// merged PR merged is Multica's decision (internal/server).
		{"merged to closed", "closed", "close", merged, closed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, 0)
			h.cnb.setPulls(repo, tc.from)
			h.cycle()
			if tc.to.UpdatedAt != tc.from.UpdatedAt {
				t.Fatal("the fixture should keep updated_at still")
			}
			h.cnb.setPulls(repo, tc.to)
			st := h.cycle()
			if got := strings.Join(h.sender.events(), ","); got != gitlab.MergeRequestHook || st.MREvents != 1 || len(st.Errors) != 0 {
				t.Fatalf("events = %s, stats %+v", got, st)
			}
			a := h.sender.sent[0].payload.(gitlab.MergeRequestEvent).ObjectAttributes
			if a.State != tc.state || a.Action != tc.action || a.UpdatedAt != tc.to.UpdatedAt || a.LastCommit.ID != tc.to.Head.SHA {
				t.Fatalf("delivered %+v", a)
			}
			for _, restart := range []bool{false, true} {
				if restart {
					if err := h.p.Init(); err != nil {
						t.Fatal(err)
					}
				}
				if h.cycle(); len(h.sender.sent) != 0 {
					t.Fatalf("a repeated poll delivered: %v", h.sender.events())
				}
			}
		})
	}
}

// The two hooks of one change are delivered one after the other and retried
// each on its own: a Merge Request Hook Multica took in is not sent again
// because the Pipeline Hook after it failed.
func TestAFailedPipelineDeliveryIsRetriedOnItsOwn(t *testing.T) {
	h := newHarness(t, 0)
	pr := openPull(t)
	h.cnb.setPulls(repo, pr)
	h.cycle()

	// CI is re-run and fails; the PR is renamed in the same cycle.
	pr.Title = "DEMO-532: renamed"
	h.cnb.setPulls(repo, pr)
	h.cnb.checks = cnb.CommitStatuses{State: "failed"}
	h.sender.fail = func(event string) error {
		if event == gitlab.PipelineHook {
			return &multica.RejectedError{Status: 502}
		}
		return nil
	}
	st := h.cycle()
	if got := strings.Join(h.sender.events(), ","); got != gitlab.MergeRequestHook || st.MREvents != 1 || st.PipelineEvents != 0 ||
		len(st.Errors) != 1 || !strings.Contains(st.Errors[0], "HTTP 502") {
		t.Fatalf("events = %s, stats %+v", got, st)
	}
	if e := h.entry(); e.Sig.Title != "DEMO-532: renamed" || e.Checks != "success" {
		t.Fatalf("the merge request hook was taken in, the pipeline hook was not: %+v", e)
	}

	h.sender.fail = func(event string) error { return errors.New("connection reset") }
	st = h.cycle()
	if got := strings.Join(h.sender.events(), ","); got != "" || st.PipelineEvents != 0 || len(st.Errors) != 1 {
		t.Fatalf("a failed line must fail the pipeline hook again: %s %+v", got, st)
	}

	h.sender.fail = nil
	st = h.cycle()
	if got := strings.Join(h.sender.events(), ","); got != gitlab.PipelineHook || st.PipelineEvents != 1 || len(st.Errors) != 0 {
		t.Fatalf("events = %s, stats %+v", got, st)
	}
	if e := h.entry(); e.Checks != "failed" {
		t.Fatalf("entry: %+v", e)
	}
	if h.cycle(); len(h.sender.sent) != 0 {
		t.Fatalf("delivered more than once: %v", h.sender.events())
	}
}

// The other way round: a Merge Request Hook that fails does not hold back the
// Pipeline Hook of the same change. Multica then has the new head's CI result
// before it has the new head, and catches up when the merge request hook is
// retried next cycle.
func TestAFailedMergeRequestHookDoesNotHoldBackThePipeline(t *testing.T) {
	h := newHarness(t, 0)
	pr := openPull(t)
	h.cnb.setPulls(repo, pr)
	h.cycle()

	pr.Head.SHA = strings.Repeat("a", 40)
	pr.UpdatedAt = "2030-01-01T00:00:00Z"
	h.cnb.setPulls(repo, pr)
	h.sender.fail = func(event string) error {
		if event == gitlab.MergeRequestHook {
			return &multica.RejectedError{Status: 502}
		}
		return nil
	}
	st := h.cycle()
	if got := strings.Join(h.sender.events(), ","); got != gitlab.PipelineHook || st.PipelineEvents != 1 || len(st.Errors) != 1 {
		t.Fatalf("events = %s, stats %+v", got, st)
	}
	if ev := h.sender.sent[0].payload.(gitlab.PipelineEvent); ev.ObjectAttributes.SHA != pr.Head.SHA {
		t.Fatalf("pipeline filed under %s", ev.ObjectAttributes.SHA)
	}
	if e := h.entry(); e.Sig.HeadSHA == pr.Head.SHA || e.ChecksSHA != pr.Head.SHA {
		t.Fatalf("the merge request hook was not taken in, the pipeline hook was: %+v", e)
	}

	h.sender.fail = nil
	st = h.cycle()
	if got := strings.Join(h.sender.events(), ","); got != gitlab.MergeRequestHook || st.MREvents != 1 || st.PipelineEvents != 0 || len(st.Errors) != 0 {
		t.Fatalf("events = %s, stats %+v", got, st)
	}
}

// A state the adapter could not deliver never arrives late. State advances
// only on a 2xx, so the next cycle reads CNB again and sends what is true
// then: never an older snapshot after a newer one.
func TestAStateThatCouldNotBeDeliveredIsNeverDeliveredLate(t *testing.T) {
	h := newHarness(t, 0)
	h.cnb.setPulls(repo, openPull(t))
	h.cycle()

	merged := mergedPull(t) // updated_at 16:46
	h.cnb.setPulls(repo, merged)
	h.sender.err = &multica.RejectedError{Status: 502}
	if st := h.cycle(); st.MREvents != 0 || len(h.sender.sent) != 0 || len(st.Errors) != 1 {
		t.Fatalf("stats: %+v", st)
	}

	// A comment lands before the retry: still merged, now at 17:00.
	commented := merged
	commented.UpdatedAt = "2026-10-17T17:00:00Z"
	h.cnb.setPulls(repo, commented)
	h.sender.err = nil
	st := h.cycle()
	if got := strings.Join(h.sender.events(), ","); got != gitlab.MergeRequestHook || st.MREvents != 1 {
		t.Fatalf("events = %s, stats %+v", got, st)
	}
	a := h.sender.sent[0].payload.(gitlab.MergeRequestEvent).ObjectAttributes
	if a.State != "merged" || a.UpdatedAt != commented.UpdatedAt {
		t.Fatalf("the retry must carry what CNB says now, delivered %+v", a)
	}
	if h.cycle(); len(h.sender.sent) != 0 {
		t.Fatalf("the 16:46 snapshot was delivered after the 17:00 one: %v", h.sender.events())
	}
}

func TestABodyLookupFailureHoldsTheEvent(t *testing.T) {
	h := newHarness(t, 0)
	pr := openPull(t)
	h.cnb.setPulls(repo, pr)
	h.cycle()
	pr.UpdatedAt = "2030-01-01T00:00:00Z"
	h.cnb.setPulls(repo, pr)

	h.cnb.errs["get:550"] = errors.New("HTTP 502")
	if st := h.cycle(); st.MREvents != 0 || len(h.sender.sent) != 0 && h.sender.sent[0].event == gitlab.MergeRequestHook {
		t.Fatalf("an event without its body must not be sent: %v", h.sender.events())
	}
	delete(h.cnb.errs, "get:550")
	if st := h.cycle(); st.MREvents != 1 {
		t.Fatal("held event not retried")
	}
}

func TestANewHeadWithTheSameCheckStateStillGetsAPipeline(t *testing.T) {
	h := newHarness(t, 0)
	pr := openPull(t)
	h.cnb.setPulls(repo, pr)
	h.cycle()

	pr.Head.SHA = strings.Repeat("a", 40)
	pr.UpdatedAt = "2030-01-01T00:00:00Z"
	h.cnb.setPulls(repo, pr)
	st := h.cycle()
	if st.PipelineEvents != 1 {
		t.Fatalf("pipeline_events = %d", st.PipelineEvents)
	}
	if h.entry().ChecksSHA != pr.Head.SHA {
		t.Fatalf("checks_sha = %s", h.entry().ChecksSHA)
	}
}

// Open with checks pending at t=0, merged while still pending at t=1h.
func mergedMidBuild(t *testing.T, watch time.Duration) *harness {
	h := newHarness(t, watch)
	h.cnb.checks = cnb.CommitStatuses{State: "pending"}
	h.cnb.setPulls(repo, openPull(t))
	h.cycle()
	h.now = h.now.Add(hour)
	h.cnb.setPulls(repo, mergedPull(t))
	h.cycle()
	return h
}

func TestChecksOfAPRMergedMidBuildAreFollowedToTheEnd(t *testing.T) {
	h := mergedMidBuild(t, 6*hour)
	h.now = h.now.Add(hour)
	h.cnb.checks = cnb.CommitStatuses{State: "success"}
	st := h.cycle()
	if st.PipelineEvents != 1 {
		t.Fatalf("pipeline_events = %d", st.PipelineEvents)
	}
	if e := h.entry(); e.Checks != "success" || e.ChecksSince != nil {
		t.Fatalf("entry: %+v", e)
	}
	h.cycle()
	if h.cnb.called("checks:") {
		t.Fatal("finished checks of a merged PR must not be read again")
	}
}

func TestAZeroWatchStopsAtTheMerge(t *testing.T) {
	h := mergedMidBuild(t, 0)
	h.cnb.checks = cnb.CommitStatuses{State: "success"}
	h.cycle()
	if h.cnb.called("checks:") || len(h.sender.sent) != 0 {
		t.Fatal("watch disabled: no further reads")
	}
}

func TestTheWatchEndsWhenItsTimeoutRunsOut(t *testing.T) {
	h := mergedMidBuild(t, 2*hour) // clock started at t=0
	h.now = time.Date(2026, 1, 1, 2, 0, 0, 0, time.UTC).Add(-time.Second)
	h.cycle()
	if !h.cnb.called("checks:") {
		t.Fatal("still within the watch: checks should be read")
	}
	h.now = time.Date(2026, 1, 1, 2, 0, 0, 0, time.UTC)
	h.cnb.checks = cnb.CommitStatuses{State: "success"}
	h.cycle()
	if h.cnb.called("checks:") || len(h.sender.sent) != 0 {
		t.Fatal("watch expired: no further reads")
	}
}

// The watch timeout is for PRs that need following once they stop being open
// (the test above) or leave the list page (the test after this). An open PR
// that stays on the page has its checks read every cycle, however long CI
// takes.
func TestAnOpenPROnTheListPageIsCheckedHoweverLongCITakes(t *testing.T) {
	h := newHarness(t, hour)
	h.cnb.checks = cnb.CommitStatuses{State: "pending"}
	h.cnb.setPulls(repo, openPull(t))
	if st := h.cycle(); st.PipelineEvents != 1 {
		t.Fatalf("pending must be delivered, which starts the watch clock: %+v", st)
	}
	start := h.now

	// A second before the timeout, and long after it.
	for _, at := range []time.Duration{hour - time.Second, 3 * hour} {
		h.now = start.Add(at)
		if st := h.cycle(); !h.cnb.called("checks:") || st.PipelineEvents != 0 {
			t.Fatalf("%v in: calls %v, stats %+v", at, h.cnb.calls, st)
		}
	}
	h.cnb.checks = cnb.CommitStatuses{State: "success"}
	if st := h.cycle(); st.PipelineEvents != 1 {
		t.Fatalf("three hours in, the result is still delivered: %+v", st)
	}
}

// Off the list page, an open PR is followed only for the watch: read through
// get-pull until the timeout, not after it.
func TestAWatchedOpenPROffTheListPageStopsAtTheTimeout(t *testing.T) {
	h := newHarness(t, 2*hour) // the watch clock starts at t=0
	h.cnb.checks = cnb.CommitStatuses{State: "pending"}
	h.cnb.setPulls(repo, openPull(t))
	h.cycle()
	h.cnb.setPulls(repo) // pushed off the page
	h.cnb.details[550] = openPull(t)
	start := h.now

	h.now = start.Add(2*hour - time.Second)
	if st := h.cycle(); !h.cnb.called("checks:") || st.Watched != 1 {
		t.Fatalf("still within the watch: calls %v, stats %+v", h.cnb.calls, st)
	}
	h.now = start.Add(2 * hour)
	h.cnb.checks = cnb.CommitStatuses{State: "success"}
	if st := h.cycle(); h.cnb.called("checks:") || st.PipelineEvents != 0 {
		t.Fatalf("watch expired: calls %v, stats %+v", h.cnb.calls, st)
	}
}

func TestAWatchedPROffTheListPageIsReadThroughGetPull(t *testing.T) {
	h := mergedMidBuild(t, 6*hour)
	h.cnb.setPulls(repo) // pushed off the page
	h.cnb.details[550] = mergedPull(t)
	h.cnb.checks = cnb.CommitStatuses{State: "failure"}
	st := h.cycle()
	if st.Watched != 1 || st.PipelineEvents != 1 {
		t.Fatalf("stats: %+v", st)
	}
	ev := h.sender.sent[0].payload.(gitlab.PipelineEvent)
	if ev.ObjectAttributes.Status != "failed" || ev.Project.PathWithNamespace != repo {
		t.Fatalf("payload: %+v", ev.ObjectAttributes)
	}
}

func TestRateLimitingStopsTheCycleAndKeepsStateForTheRetry(t *testing.T) {
	h := newHarness(t, 0)
	h.p.Repos = []string{repo, "other/repo"}
	pr := openPull(t)
	h.cnb.setPulls(repo, pr)
	h.cnb.setPulls("other/repo")
	h.cycle()

	pr.UpdatedAt = "2030-01-01T00:00:00Z"
	h.cnb.setPulls(repo, pr)
	h.cnb.errs["get:550"] = &cnb.StatusError{Code: 429, Path: "/x"}
	st := h.cycle()
	if !st.RateLimited || h.cnb.called("list:other/repo") || h.cnb.called("checks:") {
		t.Fatalf("cycle should stop at the 429: %+v calls=%v", st, h.cnb.calls)
	}
	delete(h.cnb.errs, "get:550")
	if st := h.cycle(); st.MREvents != 1 || st.RateLimited {
		t.Fatalf("retry: %+v", st)
	}
}

func TestADryRunCountsWithoutSendingOrSaving(t *testing.T) {
	h := newHarness(t, 0)
	h.cnb.setPulls(repo, openPull(t))
	st := h.cycle(Options{Force: true, DryRun: true})
	if st.WouldMREvents != 1 || st.WouldPipeEvents != 1 || len(h.sender.sent) != 0 {
		t.Fatalf("stats: %+v", st)
	}
	if len(h.p.state.PRs) != 0 {
		t.Fatal("dry run changed the state")
	}
	if _, err := os.Stat(h.p.StatePath); !os.IsNotExist(err) {
		t.Fatal("dry run saved the state")
	}
}

func TestForceDeliversHistoryWhateverTheStateSays(t *testing.T) {
	h := newHarness(t, 0)
	h.now = time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	h.cnb.setPulls(repo, mergedPull(t))
	h.cycle()
	for range 2 {
		if st := h.cycle(Options{Force: true}); st.MREvents != 1 || st.PipelineEvents != 1 {
			t.Fatalf("stats: %+v", st)
		}
	}
}

func TestAnUndecodablePRDoesNotStopTheCycle(t *testing.T) {
	h := newHarness(t, 0)
	h.cnb.setPulls(repo, openPull(t))
	h.cnb.pulls[repo] = append([]json.RawMessage{json.RawMessage(`"not an object"`)}, h.cnb.pulls[repo]...)
	st := h.cycle()
	if st.PRs != 1 || len(st.Errors) != 1 {
		t.Fatalf("stats: %+v", st)
	}
}

func TestAnUnreadableStateFileIsAnError(t *testing.T) {
	path := filepath.Join(t.TempDir(), StateFileName)
	if err := os.WriteFile(path, []byte("{broken"), 0o644); err != nil {
		t.Fatal(err)
	}
	p := &Poller{StatePath: path}
	if err := p.Init(); err == nil {
		t.Fatal("expected an error")
	}
}

// ---- change counts ---------------------------------------------------------

func file(name string, add, del int64) cnb.PullFile {
	return cnb.PullFile{Filename: name, Additions: cnb.Int{Value: add, Valid: true}, Deletions: cnb.Int{Value: del, Valid: true}}
}

// warmChanged leaves the harness one cycle away from delivering a Merge
// Request Hook for PR 550.
func warmChanged(t *testing.T, h *harness) {
	t.Helper()
	pr := openPull(t)
	h.cnb.setPulls(repo, pr)
	h.cycle()
	pr.UpdatedAt = "2030-01-01T00:00:00Z"
	h.cnb.setPulls(repo, pr)
}

func TestChangeCountsAreReadyWhileTheHookIsDelivered(t *testing.T) {
	h := newHarness(t, 0)
	warmChanged(t, h)
	h.cnb.files[550] = []cnb.PullFile{file("a.go", 20, 1), file("b.go", 6, 1), file("c.md", 0, 0)}

	var during DiffStats
	var found bool
	h.sender.during = func(event string) {
		if event == gitlab.MergeRequestHook {
			// Multica asks with CNB's casing while the cycle holds the
			// poller lock; this must neither block nor miss.
			during, found = h.p.DiffStats(strings.ToUpper(repo), 550)
		}
	}
	if st := h.cycle(); st.MREvents != 1 || len(st.Errors) != 0 {
		t.Fatalf("stats: %+v", st)
	}
	if want := (DiffStats{Additions: 26, Deletions: 2, Files: 3}); !found || during != want {
		t.Fatalf("during delivery: found=%v %+v, want %+v", found, during, want)
	}
}

func TestAFailedChangeCountsReadStillDeliversAndForgetsOldCounts(t *testing.T) {
	h := newHarness(t, 0)
	warmChanged(t, h)
	h.cnb.files[550] = []cnb.PullFile{file("a.go", 1, 1)}
	h.cycle()
	if _, ok := h.p.DiffStats(repo, 550); !ok {
		t.Fatal("counts not recorded")
	}

	pr := openPull(t)
	pr.UpdatedAt = "2031-01-01T00:00:00Z"
	h.cnb.setPulls(repo, pr)
	h.cnb.errs["files:550"] = errors.New("HTTP 502")
	st := h.cycle()
	if st.MREvents != 1 || len(st.Errors) != 0 {
		t.Fatalf("the counts are cosmetic and must not hold the event: %+v", st)
	}
	if _, ok := h.p.DiffStats(repo, 550); ok {
		t.Fatal("counts from an older head must not answer for the new one")
	}
}

func TestARateLimitedChangeCountsReadStillDeliversTheHook(t *testing.T) {
	h := newHarness(t, 0)
	warmChanged(t, h)
	h.cnb.errs["files:550"] = &cnb.StatusError{Code: 429, Path: "/x"}
	st := h.cycle()
	if st.MREvents != 1 || !st.RateLimited {
		t.Fatalf("stats: %+v", st)
	}
}

func TestADryRunReadsNoChangeCounts(t *testing.T) {
	h := newHarness(t, 0)
	h.cnb.setPulls(repo, openPull(t))
	h.cycle(Options{DryRun: true})
	if h.cnb.called("files:") {
		t.Fatal("dry run read change counts")
	}
}
