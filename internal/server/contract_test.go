package server_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/wusongbuaa/multica-cnb-adapter/internal/cnb"
	"github.com/wusongbuaa/multica-cnb-adapter/internal/gitlab"
	"github.com/wusongbuaa/multica-cnb-adapter/internal/multica"
	"github.com/wusongbuaa/multica-cnb-adapter/internal/poller"
)

const (
	// mergedHead and stamp are the head and the updated_at of the sanitized
	// CNB fixture, PR 550.
	mergedHead = "d8a23a1ba3070f84da403cfe970bf54fde9e2be9"
	stamp      = "2026-10-17T16:46:33Z"
	later      = "2026-10-17T17:46:33Z"
	earlier    = "2026-10-17T15:46:33Z"
)

var bothRules = []mergeRule{mergeRuleTo0170, mergeRuleFrom0171}

// ---- the double against Multica's own provider ------------------------------

// TestTheDoubleParsesLikeMultica0180 holds the transcribed provider to
// Multica's own: normalized.json is what the GitLab provider of Multica
// v0.18.0 made of every golden payload (see
// testdata/multica-v0.18.0/README.md).
func TestTheDoubleParsesLikeMultica0180(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "testdata", "multica-v0.18.0", "normalized.json"))
	if err != nil {
		t.Fatal(err)
	}
	var want normalized
	if err := json.Unmarshal(raw, &want); err != nil {
		t.Fatal(err)
	}

	entries, err := os.ReadDir(filepath.Join("..", "testdata", "golden"))
	if err != nil {
		t.Fatal(err)
	}
	got := normalized{EventKind: map[string]string{}, PullRequests: map[string]pullRequest{}, CIStatus: map[string]ciStatus{}}
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasSuffix(name, ".json") {
			continue
		}
		body, err := os.ReadFile(filepath.Join("..", "testdata", "golden", name))
		if err != nil {
			t.Fatal(err)
		}
		event := "Pipeline Hook"
		if strings.HasPrefix(name, "mr-") {
			event = "Merge Request Hook"
		}
		switch kind := eventKind(event, body); kind {
		case "pull_request":
			ev, err := parsePullRequest(body)
			if err != nil {
				t.Errorf("%s: %v", name, err)
				continue
			}
			got.EventKind[event], got.PullRequests[name] = kind, ev
		case "ci_status":
			ev, err := parseCIStatus(body)
			if err != nil {
				t.Errorf("%s: %v", name, err)
				continue
			}
			got.EventKind[event], got.CIStatus[name] = kind, ev
		default:
			t.Errorf("%s: Multica would ignore a %s", name, event)
		}
	}
	got.EventKind["System Hook"] = eventKind("System Hook", []byte(checkEvent))
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("the double and Multica v0.18.0 disagree:\n got %s\nwant %s", marshal(t, got), marshal(t, want))
	}
}

func marshal(t *testing.T, v any) string {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// ---- the adapter against the double ------------------------------------------

// cnbStub is enough of the CNB OpenAPI for a poll cycle of one repository:
// the list page with PR 550, that PR's body, its change files and its checks.
// Tests change the PR between cycles with edit.
type cnbStub struct {
	mu     sync.Mutex
	pull   map[string]any // in CNB's wire shape, from the sanitized fixture
	body   string
	checks string
}

func newCNBStub(t *testing.T) *cnbStub {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "testdata", "cnb", "pull-550-from-list.json"))
	if err != nil {
		t.Fatal(err)
	}
	var pull map[string]any
	if err := json.Unmarshal(raw, &pull); err != nil {
		t.Fatal(err)
	}
	return &cnbStub{pull: pull, checks: "success"}
}

// edit changes the PR: a top-level field, or "head.sha".
func (s *cnbStub) edit(fields map[string]any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for k, v := range fields {
		if k == "head.sha" {
			s.pull["head"].(map[string]any)["sha"] = v
			continue
		}
		s.pull[k] = v
	}
}

func (s *cnbStub) setBody(body string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.body = body
}

func (s *cnbStub) setChecks(state string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.checks = state
}

func (s *cnbStub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p := r.URL.Path
	switch {
	case strings.HasSuffix(p, "/-/pulls"):
		_ = json.NewEncoder(w).Encode([]any{s.pull})
	case strings.HasSuffix(p, "/-/pulls/550/commit-statuses"):
		// CNB names the merge-result commit here, never the PR head.
		fmt.Fprintf(w, `{"sha":"733d1974aa85edb0d71a00396c5aff33cca4eb9c","state":%q,"statuses":[]}`, s.checks)
	case strings.HasSuffix(p, "/-/pulls/550/files"):
		_, _ = w.Write([]byte(`[{"filename":"a.go","additions":20,"deletions":1}]`))
	case strings.HasSuffix(p, "/-/pulls/550"):
		_ = json.NewEncoder(w).Encode(map[string]any{"body": s.body})
	case strings.HasPrefix(p, "/users/"):
		_, _ = w.Write([]byte(`{"username":"alice","avatar":"https://cnb.cool/avatars/alice.png"}`))
	default:
		http.NotFound(w, r)
	}
}

// adapter is the real poller with both real clients, wired to the CNB stub
// and to the Multica double, for one repository.
type adapter struct {
	cnb     *cnbStub
	multica *multicaFake
	poller  *poller.Poller
}

func newAdapter(t *testing.T, rule mergeRule) *adapter {
	t.Helper()
	stub := newCNBStub(t)
	cnbSrv := httptest.NewServer(stub)
	t.Cleanup(cnbSrv.Close)
	m := newMulticaFake(rule, "WS-9", "WS-10", "WS-11")
	multicaSrv := httptest.NewServer(m)
	t.Cleanup(multicaSrv.Close)

	p := &poller.Poller{
		CNB:       cnb.NewClient(cnbSrv.URL, "cnb-token"),
		Sender:    multica.NewClient(multicaSrv.URL+"/api/webhooks/vcs/x", m.secret),
		Log:       slog.New(slog.NewTextHandler(io.Discard, nil)),
		Repos:     []string{fixtureRepo},
		PageSize:  50,
		StatePath: filepath.Join(t.TempDir(), poller.StateFileName),
	}
	if err := p.Init(); err != nil {
		t.Fatal(err)
	}
	return &adapter{cnb: stub, multica: m, poller: p}
}

func (a *adapter) cycle(opts ...poller.Options) poller.Stats {
	var o poller.Options
	if len(opts) > 0 {
		o = opts[0]
	}
	return a.poller.RunOnce(context.Background(), o)
}

// opened leaves PR 550 open with its checks in the given state, delivered,
// and returns the wakeup rules registered on WS-9 at that point. The PR
// claims WS-9 by its title and WS-10 by its body; WS-11 is only mentioned.
func (a *adapter) opened(t *testing.T, checks string) (merged, finished, conflicts *wakeupRule) {
	t.Helper()
	a.cnb.edit(map[string]any{"state": "open", "is_merged": false, "mergeable_state": "mergeable", "title": "WS-9: add host-managed saving"})
	a.cnb.setBody("Keeps one draft guard.\n\nCloses WS-10. See also WS-11.")
	a.cnb.setChecks(checks)
	if st := a.cycle(); st.MREvents != 1 || st.PipelineEvents != 1 || len(st.Errors) != 0 {
		t.Fatalf("first cycle: %+v", st)
	}
	return a.multica.register("WS-9", "merged"), a.multica.register("WS-9", "checks_finished"), a.multica.register("WS-9", "conflicts")
}

func TestAMergeThatLeavesUpdatedAtAloneIsDeliveredAndApplied(t *testing.T) {
	for _, rule := range bothRules {
		t.Run(rule.String(), func(t *testing.T) {
			a := newAdapter(t, rule)
			merged, finished, conflicts := a.opened(t, "pending")

			if fire, e := conflicts.poll(a.multica); fire || e.Error != errConflictsUnsupported {
				t.Fatalf("--until-pr conflicts on a self-hosted PR: fired=%v %+v", fire, e)
			}
			if fire, _ := merged.poll(a.multica); fire {
				t.Fatal("--until-pr merged fired before the merge")
			}
			if fire, e := finished.poll(a.multica); fire || e.Met {
				t.Fatalf("--until-pr checks fired while CI runs: %+v", e)
			}
			if e := a.multica.wakeup("WS-11", "merged"); e.Error != errNotLinked {
				t.Fatalf("a mention in the body links nothing: %+v", e)
			}

			// CNB merges the PR and CI finishes. updated_at stays what it was.
			a.cnb.edit(map[string]any{"state": "closed", "is_merged": true, "mergeable_state": "merged"})
			a.cnb.setChecks("success")
			if st := a.cycle(); st.MREvents != 1 || st.PipelineEvents != 1 || len(st.Errors) != 0 {
				t.Fatalf("merge cycle: %+v", st)
			}

			pr := a.multica.pr(550)
			if pr == nil || pr.State != "merged" || pr.UpdatedAt != stamp || pr.HeadSHA != mergedHead {
				t.Fatalf("Multica's row: %+v", pr)
			}
			if !pr.links["WS-9"] || !pr.links["WS-10"] || pr.links["WS-11"] {
				t.Fatalf("links: %v", pr.links)
			}
			if a.multica.check(mergedHead) != "passed" {
				t.Fatalf("checks of the head: %q, want passed", a.multica.check(mergedHead))
			}
			if got := a.multica.snapshot(); got.mergeTransitions != 1 || got.turnedAway != 0 {
				t.Fatalf("the merge must be news exactly once: %+v", got)
			}
			if fire, _ := merged.poll(a.multica); !fire {
				t.Fatal("--until-pr merged did not fire")
			}
			if fire, _ := finished.poll(a.multica); !fire {
				t.Fatal("--until-pr checks did not fire")
			}

			// A repeated poll, also after a restart, delivers nothing.
			for _, restart := range []bool{false, true} {
				if restart {
					if err := a.poller.Init(); err != nil {
						t.Fatal(err)
					}
				}
				if st := a.cycle(); st.MREvents != 0 || st.PipelineEvents != 0 {
					t.Fatalf("a repeated poll delivered: %+v", st)
				}
			}

			// A forced cycle delivers the same two hooks again. Multica
			// applies them and completes nothing a second time.
			before := a.multica.snapshot()
			if st := a.cycle(poller.Options{Force: true}); st.MREvents != 1 || st.PipelineEvents != 1 {
				t.Fatalf("forced cycle: %+v", st)
			}
			after := a.multica.snapshot()
			if after.hooks-before.hooks != 2 || after != (snapshot{before.hooks + 2, before.turnedAway, before.mergeTransitions}) {
				t.Fatalf("a redelivery changed Multica: %+v -> %+v", before, after)
			}
			for name, w := range map[string]*wakeupRule{"merged": merged, "checks": finished} {
				if fire, _ := w.poll(a.multica); fire {
					t.Fatalf("--until-pr %s fired again on a redelivery", name)
				}
			}
		})
	}
}

// TestWhatMulticaDoesWithAMergeRequestHookThatIsNotNewer draws the line
// between the adapter and Multica. The adapter delivers whatever CNB reports,
// stamped with CNB's own updated_at; whether the event is stored is
// Multica's decision, and one it does not report: every answer is a 202.
func TestWhatMulticaDoesWithAMergeRequestHookThatIsNotNewer(t *testing.T) {
	for _, rule := range bothRules {
		t.Run(rule.String(), func(t *testing.T) {
			m := newMulticaFake(rule, "WS-9")
			deliver := func(state, updated string) int {
				return m.deliver(t, "Merge Request Hook", gitlab.MergeRequest(cnbPull(state, updated), ""))
			}
			if status := deliver("merged", stamp); status != http.StatusAccepted {
				t.Fatalf("status %d", status)
			}

			type incoming struct {
				name, state, updated string
				// to0170 and from0171 are the row's state afterwards; ""
				// means the stored row did not change, and under the newer
				// rule that the hook was turned away.
				to0170, from0171 string
			}
			// The stored row takes the timestamp of each event that applies,
			// so the third case arrives at the timestamp the second left.
			for _, tc := range []incoming{
				{"the same merge, delivered again", "merged", stamp, "merged", "merged"},
				{"edited an hour after the merge", "merged", later, "merged", "merged"},
				{"unmerged at the same timestamp", "open", later, "open", ""},
				{"merged, with a timestamp an hour older", "merged", stamp, "", ""},
			} {
				before, stored := m.snapshot(), m.pr(550).State
				unchanged := tc.to0170
				if rule == mergeRuleFrom0171 {
					unchanged = tc.from0171
				}
				want, turnedAway := unchanged, 0
				if unchanged == "" {
					want, turnedAway = stored, 1
				}

				if status := deliver(tc.state, tc.updated); status != http.StatusAccepted {
					t.Fatalf("%s: Multica answers %d, not a 202", tc.name, status)
				}
				after := m.snapshot()
				if pr := m.pr(550); pr.State != want {
					t.Errorf("%s: state = %s, want %s", tc.name, pr.State, want)
				}
				if after.turnedAway != before.turnedAway+turnedAway {
					t.Errorf("%s: turned away %d -> %d", tc.name, before.turnedAway, after.turnedAway)
				}
			}

			// Merged again at the same timestamp: news to a Multica that
			// had let the PR be unmerged, nothing new to one that had not.
			want := 1
			if rule == mergeRuleTo0170 {
				want = 2
			}
			deliver("merged", later)
			if got := m.snapshot().mergeTransitions; got != want {
				t.Fatalf("merges that were news: %d, want %d", got, want)
			}
		})
	}
}

// TestATakenBackMergeNeedsANewerTimestamp is the merge rule on three hooks in
// a row: merged(T), open(T), open(T+1h). Multica 0.17.1 and later keeps the
// PR merged at the equal timestamp and takes the merge back at the newer
// one; 0.17.0 and earlier takes it back at both. Every hook is answered 202.
//
// This is Multica's storage rule (UpsertVCSPullRequest, vcs.sql), exercised
// on the double with hooks from the adapter's own builder. It does not say
// that CNB produces such a sequence: whether it does was not checked against
// CNB. The adapter's part is to deliver what CNB reports, with CNB's
// updated_at.
func TestATakenBackMergeNeedsANewerTimestamp(t *testing.T) {
	for _, rule := range bothRules {
		t.Run(rule.String(), func(t *testing.T) {
			m := newMulticaFake(rule, "WS-9")
			steps := []struct {
				hook, state, updated string
				// stored is the PR's state in Multica afterwards.
				stored     string
				turnedAway int
			}{
				{"merged(T)", "merged", stamp, "merged", 0},
				{"open(T)", "open", stamp, "open", 0},
				{"open(T+1h)", "open", later, "open", 0},
			}
			if rule == mergeRuleFrom0171 {
				// The rule protects a merge at an equal timestamp only.
				steps[1].stored, steps[1].turnedAway = "merged", 1
			}
			for _, step := range steps {
				before := m.snapshot()
				if status := m.deliver(t, "Merge Request Hook", gitlab.MergeRequest(cnbPull(step.state, step.updated), "")); status != http.StatusAccepted {
					t.Fatalf("%s: Multica answers %d, not a 202", step.hook, status)
				}
				after := m.snapshot()
				if pr := m.pr(550); pr.State != step.stored {
					t.Errorf("%s: Multica stores %q, want %q", step.hook, pr.State, step.stored)
				}
				if got := after.turnedAway - before.turnedAway; got != step.turnedAway {
					t.Errorf("%s: turned away %d hooks, want %d", step.hook, got, step.turnedAway)
				}
			}
			// The merge was news once, when it happened.
			if got := m.snapshot().mergeTransitions; got != 1 {
				t.Fatalf("merges that were news: %d, want 1", got)
			}
		})
	}
}

// TestWhatMulticaDoesWithPipelineHooksOutOfOrder: a newer state at the same
// timestamp replaces the stored one, an older hook changes nothing.
func TestWhatMulticaDoesWithPipelineHooksOutOfOrder(t *testing.T) {
	m := newMulticaFake(mergeRuleFrom0171)
	pull := cnbPull("open", stamp)
	for _, tc := range []struct {
		name, cnbState, updated, want string
	}{
		{"CI is running", "pending", stamp, "pending"},
		{"CI passes at the same timestamp", "success", stamp, "passed"},
		{"an older hook, delivered late", "failed", earlier, "passed"},
		{"re-run, and it fails", "failure", stamp, "failed"},
	} {
		pull.UpdatedAt = tc.updated
		m.deliver(t, "Pipeline Hook", gitlab.Pipeline(pull, cnb.CommitStatuses{State: tc.cnbState}))
		if got := m.check(mergedHead); got != tc.want {
			t.Errorf("%s: checks of the head = %q, want %q", tc.name, got, tc.want)
		}
	}
}

// A pipeline hook built from get-pull, which is how the adapter follows a PR
// pushed off the list page, carries no timestamp: that answer has none. Multica
// files it under the time the hook arrived. A later hook for the same head
// that carries the PR's own updated_at, as the list page does, is turned away
// when that lies before the arrival, with a 202 all the same, and the result
// it brought is lost. One clock is enough for that: a PR's updated_at is
// usually in the past by the time a hook about it arrives.
//
// Scope: the rule of UpsertVCSCommitStatus on hooks the adapter's builder
// makes from the two sanitized CNB answers for PR 550. Whether CNB returns a
// PR to the list page, where hooks carry timestamps, without moving its
// updated_at past such an arrival was not checked against CNB.
func TestAPipelineHookWithoutATimestampTakesTheArrivalTime(t *testing.T) {
	getPull := fixturePull(t, "get-pull-550.json")
	listPull := fixturePull(t, "pull-550-from-list.json")
	if getPull.UpdatedAt != "" || getPull.LastActedAt != "" || getPull.CreatedAt != "" || listPull.UpdatedAt != stamp || getPull.Head.SHA != listPull.Head.SHA {
		t.Fatalf("the answers should describe one head, the get-pull one without a time: %q %q", getPull.UpdatedAt, listPull.UpdatedAt)
	}
	m := newMulticaFake(mergeRuleFrom0171)
	// One clock for both: the hook without a timestamp arrives a minute
	// after the PR was last updated.
	arrival, err := time.Parse(time.RFC3339, stamp)
	if err != nil {
		t.Fatal(err)
	}
	arrival = arrival.Add(time.Minute)
	m.now = func() time.Time { return arrival }

	if status := m.deliver(t, "Pipeline Hook", gitlab.Pipeline(getPull, cnb.CommitStatuses{State: "pending"})); status != http.StatusAccepted {
		t.Fatalf("the hook without a timestamp: %d, not a 202", status)
	}
	if got := m.check(mergedHead); got != "pending" || !m.checkTime(mergedHead).Equal(arrival) {
		t.Fatalf("stored %q at %v, want pending at the arrival %v", got, m.checkTime(mergedHead), arrival)
	}

	// The same head as the list page shows it, CI passed. Its updated_at is
	// the minute before the arrival.
	if status := m.deliver(t, "Pipeline Hook", gitlab.Pipeline(listPull, cnb.CommitStatuses{State: "success"})); status != http.StatusAccepted {
		t.Fatalf("the hook with the PR's own time: %d, not a 202", status)
	}
	if got := m.check(mergedHead); got != "pending" || !m.checkTime(mergedHead).Equal(arrival) {
		t.Fatalf("the passed result replaced the pending one: %q at %v", got, m.checkTime(mergedHead))
	}

	// A time at or after the arrival is applied.
	listPull.UpdatedAt = arrival.Format(time.RFC3339)
	m.deliver(t, "Pipeline Hook", gitlab.Pipeline(listPull, cnb.CommitStatuses{State: "success"}))
	if got := m.check(mergedHead); got != "passed" {
		t.Fatalf("stored %q, want passed", got)
	}
}

func TestTheChecksWakeupFollowsThePipelinesTheAdapterFiles(t *testing.T) {
	m := newMulticaFake(mergeRuleFrom0171, "WS-9")
	pull := cnbPull("open", stamp)
	m.deliver(t, "Merge Request Hook", gitlab.MergeRequest(pull, ""))
	pipeline := func(cnbState string) {
		m.deliver(t, "Pipeline Hook", gitlab.Pipeline(pull, cnb.CommitStatuses{State: cnbState}))
	}
	pipeline("pending")

	w := m.register("WS-9", "checks_finished")
	for _, tc := range []struct {
		name, cnbState, want string
	}{
		{"CI passes", "success", "vcs:org/repo#550@" + mergedHead + ":SUCCESS:1"},
		{"re-run, and it fails", "failure", "vcs:org/repo#550@" + mergedHead + ":FAILURE"},
	} {
		pipeline(tc.cnbState)
		if fire, e := w.poll(m); !fire || e.Fingerprint != "pr:"+tc.want {
			t.Errorf("%s: fired=%v %+v", tc.name, fire, e)
		}
		if fire, _ := w.poll(m); fire {
			t.Errorf("%s: fired again although nothing changed", tc.name)
		}
	}

	// A new head starts over: the old head's result says nothing about it.
	pull.Head.SHA, pull.UpdatedAt = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", later
	m.deliver(t, "Merge Request Hook", gitlab.MergeRequest(pull, ""))
	pipeline("pending")
	if fire, e := w.poll(m); fire || e.Met {
		t.Fatalf("new head, CI running: fired=%v %+v", fire, e)
	}
	pipeline("success")
	if fire, e := w.poll(m); !fire || e.Fingerprint != "pr:vcs:org/repo#550@"+pull.Head.SHA+":SUCCESS:1" {
		t.Fatalf("new head, CI passed: fired=%v %+v", fire, e)
	}

	// A rule registered while CI has already finished waits for a newer
	// result, which is what --until-pr checks means on Multica.
	late := m.register("WS-9", "checks_finished")
	if fire, e := late.poll(m); fire || !e.Met {
		t.Fatalf("a finished result that was there at registration fired: fired=%v %+v", fire, e)
	}
}

// TestWhatARerunOnTheSameHeadDoesToTheChecksWakeup: CI is run again on a head
// that already passed, and passes again. Whether --until-pr checks fires a
// second time is settled between the adapter and Multica's evaluation
// (pollCondition, v0.18.0 lines 631-645):
//
//   - The adapter delivers a change of (head, result). A re-run that starts
//     and ends between two cycles is never delivered, so nothing changes in
//     Multica, and a result that is already there is not news.
//   - A re-run the adapter sees is delivered as pending and then as passed.
//     If Multica evaluated the condition while the head was pending, that
//     left no state behind, so the pass is news again. If Multica looked only
//     once the head had passed, it holds the same keys as before and the rule
//     stays quiet.
//
// The poller and both clients are the adapter's; the storage and the
// evaluation are the double's.
func TestWhatARerunOnTheSameHeadDoesToTheChecksWakeup(t *testing.T) {
	for _, tc := range []struct {
		name string
		// seen: the adapter polls while CI runs again, and delivers it.
		// looked: Multica evaluates the condition in the meantime.
		seen, looked, fire bool
	}{
		{"the re-run starts and ends between two cycles", false, false, false},
		{"the adapter never sees the re-run, Multica looks in the meantime", false, true, false},
		{"the adapter delivers the re-run and Multica sees the head pending", true, true, true},
		{"the adapter delivers the re-run but Multica looks only once it passed", true, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newAdapter(t, mergeRuleFrom0171)
			_, finished, _ := a.opened(t, "success")

			a.cnb.setChecks("pending")
			if tc.seen {
				if st := a.cycle(); st.PipelineEvents != 1 || a.multica.check(mergedHead) != "pending" {
					t.Fatalf("the re-run must be delivered, and stored as pending: %+v, stored %q", st, a.multica.check(mergedHead))
				}
			}
			if tc.looked {
				if fire, e := finished.poll(a.multica); fire {
					t.Fatalf("fired although nothing new holds: %+v", e)
				}
			}
			a.cnb.setChecks("success")
			st := a.cycle()
			want := 0
			if tc.seen {
				want = 1
			}
			if st.PipelineEvents != want || len(st.Errors) != 0 || a.multica.check(mergedHead) != "passed" {
				t.Fatalf("CI passed again: %+v, stored %q", st, a.multica.check(mergedHead))
			}

			fire, e := finished.poll(a.multica)
			if fire != tc.fire || !e.Met {
				t.Fatalf("fired=%v, want %v: %+v", fire, tc.fire, e)
			}
			if fire, _ := finished.poll(a.multica); fire {
				t.Fatal("fired again although nothing changed")
			}
		})
	}
}

// fixturePull reads a sanitized CNB answer as the adapter's client does.
func fixturePull(t *testing.T, name string) cnb.Pull {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "testdata", "cnb", name))
	if err != nil {
		t.Fatal(err)
	}
	var p cnb.Pull
	if err := json.Unmarshal(raw, &p); err != nil {
		t.Fatal(err)
	}
	return p
}

// cnbPull is a CNB pull request as Multica needs it to mirror a row: PR 550
// of org/repo, claiming WS-9 by its title. state is Multica's.
func cnbPull(state, updatedAt string) cnb.Pull {
	p := cnb.Pull{
		Number: cnb.Int{Value: 550, Valid: true}, State: "open", MergeableState: "mergeable",
		Title:     "WS-9: add host-managed saving",
		Repo:      &cnb.Repo{Name: "repo", Path: "org/repo", WebURL: "https://cnb.cool/org/repo"},
		Head:      cnb.Ref{Ref: "refs/heads/task/ws-9", SHA: mergedHead},
		Base:      cnb.Ref{Ref: "refs/heads/main"},
		CreatedAt: "2026-10-17T16:00:53Z", UpdatedAt: updatedAt,
	}
	switch state {
	case "merged":
		p.State, p.IsMerged, p.MergeableState = "closed", true, "merged"
	case "closed":
		p.State = "closed"
	}
	return p
}
