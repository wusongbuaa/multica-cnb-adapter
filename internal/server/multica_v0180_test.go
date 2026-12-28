package server_test

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/wusongbuaa/multica-cnb-adapter/internal/multica"
)

// multicaFake stands in for the Multica the adapter delivers to. It is what
// Multica v0.18.0 does with a GitLab hook, transcribed to be small enough to
// read next to this comment:
//
//   - the GitLab provider, server/internal/integrations/vcs/gitlab.go:
//     EventKind, VerifySignature, ParsePullRequest, ParseCIStatus;
//   - the webhook handler, server/internal/handler/vcs_webhook.go:
//     mirrorVCSPullRequest, mirrorVCSCIStatus and the link pass of
//     reconcileAutoLinks (handler/github.go);
//   - the upserts, server/pkg/db/queries/vcs.sql: UpsertVCSPullRequest in
//     both of its shapes, and UpsertVCSCommitStatus;
//   - the pull-request wakeup condition for self-hosted repositories,
//     server/internal/service/issue_wakeup_condition.go.
//
// The provider half is held to Multica's own code: the file next to this one
// runs both over the same payloads, and normalized.json must come out the
// same. The rest was transcribed by reading. It stands for Multica as read
// at v0.18.0, not for a Multica that ran.
//
// Not modelled: diff counts and the GraphQL lookup behind them (see
// TestMulticaReadsChangeCountsWhileHandlingTheHook), GitHub pull requests,
// member-made links, what a merge finally does to an issue's status, and the
// database.

// ---- the GitLab provider ----------------------------------------------------

// pullRequest and ciStatus are vcs.PullRequestEvent and vcs.CIStatusEvent as
// the GitLab provider fills them, under the JSON names of
// testdata/multica-v0.18.0/normalized.json.
type pullRequest struct {
	Action          string `json:"action"`
	RepoOwner       string `json:"repo_owner"`
	RepoName        string `json:"repo_name"`
	Number          int32  `json:"number"`
	Title           string `json:"title"`
	Body            string `json:"body"`
	State           string `json:"state"` // open | closed | merged | draft
	HTMLURL         string `json:"html_url"`
	Branch          string `json:"branch"`
	HeadSHA         string `json:"head_sha"`
	AuthorLogin     string `json:"author_login"`
	AuthorAvatarURL string `json:"author_avatar_url"`
	CreatedAt       string `json:"created_at"`
	UpdatedAt       string `json:"updated_at"`
}

type ciStatus struct {
	SHA       string `json:"sha"`
	Context   string `json:"context"`
	State     string `json:"state"` // passed | failed | pending
	TargetURL string `json:"target_url"`
	UpdatedAt string `json:"updated_at"`
}

// normalized is the whole of testdata/multica-v0.18.0/normalized.json.
type normalized struct {
	// EventKind is what Multica takes a hook for, by its X-Gitlab-Event
	// header: pull_request and ci_status are mirrored, other is acknowledged
	// and ignored.
	EventKind    map[string]string      `json:"event_kind"`
	PullRequests map[string]pullRequest `json:"pull_request"`
	CIStatus     map[string]ciStatus    `json:"ci_status"`
}

// checkEvent is what `multica-cnb-adapter check` posts to prove the webhook
// URL and secret: a System Hook whose object_kind makes Multica ignore it.
const checkEvent = `{"object_kind":"multica_cnb_adapter_check"}`

// eventKind is gitlabProvider.EventKind.
func eventKind(event string, body []byte) string {
	switch event {
	case "Merge Request Hook":
		return "pull_request"
	case "Pipeline Hook":
		return "ci_status"
	case "System Hook":
		var e struct {
			ObjectKind string `json:"object_kind"`
		}
		if json.Unmarshal(body, &e) == nil && e.ObjectKind == "merge_request" {
			return "pull_request"
		}
	}
	return "other"
}

// gitlabTime is normalizeGitLabTime: the formats GitLab is known to send,
// answered in RFC3339Nano, or "" for anything else.
func gitlabTime(s string) string {
	if s == "" {
		return ""
	}
	for _, layout := range []string{
		time.RFC3339,
		time.RFC3339Nano,
		"2006-01-02 15:04:05 MST",
		"2006-01-02 15:04:05 -0700",
		"2006-01-02 15:04:05.999999 MST",
	} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC().Format(time.RFC3339Nano)
		}
	}
	return ""
}

// parsePullRequest is gitlabProvider.ParsePullRequest.
func parsePullRequest(body []byte) (pullRequest, error) {
	var d struct {
		User struct {
			Username  string `json:"username"`
			AvatarURL string `json:"avatar_url"`
		} `json:"user"`
		Project struct {
			PathWithNamespace string `json:"path_with_namespace"`
		} `json:"project"`
		ObjectAttributes struct {
			IID            int32  `json:"iid"`
			Title          string `json:"title"`
			Description    string `json:"description"`
			State          string `json:"state"`
			Action         string `json:"action"`
			SourceBranch   string `json:"source_branch"`
			URL            string `json:"url"`
			Draft          bool   `json:"draft"`
			WorkInProgress bool   `json:"work_in_progress"`
			CreatedAt      string `json:"created_at"`
			UpdatedAt      string `json:"updated_at"`
			LastCommit     struct {
				ID string `json:"id"`
			} `json:"last_commit"`
		} `json:"object_attributes"`
	}
	if err := json.Unmarshal(body, &d); err != nil {
		return pullRequest{}, err
	}
	a := d.ObjectAttributes
	owner, name := splitNamespace(d.Project.PathWithNamespace)
	draft := a.Draft || a.WorkInProgress || strings.HasPrefix(strings.ToLower(a.Title), "draft:")
	state := "open" // opened and locked, which is an open sub-state
	switch a.State {
	case "merged":
		state = "merged"
	case "closed":
		state = "closed"
	default:
		if draft {
			state = "draft"
		}
	}
	return pullRequest{
		Action: a.Action, RepoOwner: owner, RepoName: name, Number: a.IID,
		Title: a.Title, Body: a.Description, State: state,
		HTMLURL: a.URL, Branch: a.SourceBranch, HeadSHA: a.LastCommit.ID,
		AuthorLogin: d.User.Username, AuthorAvatarURL: d.User.AvatarURL,
		CreatedAt: gitlabTime(a.CreatedAt), UpdatedAt: gitlabTime(a.UpdatedAt),
	}, nil
}

func splitNamespace(path string) (owner, name string) {
	path = strings.Trim(path, "/")
	if i := strings.LastIndex(path, "/"); i >= 0 {
		return path[:i], path[i+1:]
	}
	return "", path
}

// parseCIStatus is gitlabProvider.ParseCIStatus: one status per commit under
// a fixed context, stamped with finished_at, or created_at when it is empty.
func parseCIStatus(body []byte) (ciStatus, error) {
	var d struct {
		ObjectAttributes struct {
			SHA        string `json:"sha"`
			Status     string `json:"status"`
			URL        string `json:"url"`
			CreatedAt  string `json:"created_at"`
			FinishedAt string `json:"finished_at"`
		} `json:"object_attributes"`
	}
	if err := json.Unmarshal(body, &d); err != nil {
		return ciStatus{}, err
	}
	a := d.ObjectAttributes
	at := a.FinishedAt
	if at == "" {
		at = a.CreatedAt
	}
	state := "pending" // everything still running, manual included
	switch a.Status {
	case "success", "skipped":
		state = "passed"
	case "failed", "canceled":
		state = "failed"
	}
	return ciStatus{SHA: a.SHA, Context: "gitlab/pipeline", State: state, TargetURL: a.URL, UpdatedAt: gitlabTime(at)}, nil
}

// ---- the handler, the upserts and the link pass -----------------------------

// eventTime is parseGHTimeRequired: the provider's own time, or the moment
// the hook arrived when it carried none that could be read. The arrival is
// read off the fake's clock, which a test may fix.
func (m *multicaFake) eventTime(s string) time.Time {
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t
	}
	if m.now != nil {
		return m.now().UTC()
	}
	return time.Now().UTC()
}

// Multica's patterns (handler/github.go): the title and the branch name link
// an issue, and so does a closing keyword in the title or the body. A bare
// mention in the body links nothing.
var (
	identifierRe        = regexp.MustCompile(`(?i)\b([a-z][a-z0-9]{0,9})-(\d+)\b`)
	closingIdentifierRe = regexp.MustCompile(`(?i)\b(?:close[sd]?|fix(?:e[sd])?|resolve[sd]?)[:\s]+([a-z][a-z0-9]{0,9})-(\d+)\b`)
)

// claimedIdentifiers is prClaimedIdentifiers.
func claimedIdentifiers(title, body, branch string) []string {
	var out []string
	add := func(re *regexp.Regexp, parts ...string) {
		for _, src := range parts {
			for _, m := range re.FindAllStringSubmatch(src, -1) {
				if id := strings.ToUpper(m[1]) + "-" + m[2]; !slices.Contains(out, id) {
					out = append(out, id)
				}
			}
		}
	}
	add(identifierRe, title, branch)
	add(closingIdentifierRe, title, body)
	return out
}

// mergeRule is which UpsertVCSPullRequest the Multica runs.
type mergeRule int

const (
	// mergeRuleTo0170 is v0.17.0 and earlier. Every column is overwritten
	// when the event is at least as new as the stored row, so an event with
	// an equal timestamp applies, and may even un-merge. An older event
	// changes nothing.
	mergeRuleTo0170 mergeRule = iota
	// mergeRuleFrom0171 is v0.17.1 to v0.18.0. A newer event is applied,
	// and so is one with an equal timestamp unless it would replace a merged
	// PR by an unmerged one. An older one returns no row, and the handler
	// stops there, without linking or publishing.
	mergeRuleFrom0171
)

func (r mergeRule) String() string {
	if r == mergeRuleTo0170 {
		return "Multica <= 0.17.0"
	}
	return "Multica >= 0.17.1"
}

// admits reports whether an incoming event updates the stored row. Under the
// newer rule it is the WHERE clause of UpsertVCSPullRequest (vcs.sql, v0.18.0
// lines 121-123): a newer event always, and an event with an equal timestamp
// unless the stored PR is merged and the new one is not. Taking a merge back
// therefore needs a newer timestamp, under that rule.
func (r mergeRule) admits(stored, incoming *mirroredPR) bool {
	switch r {
	case mergeRuleTo0170:
		return !incoming.updated.Before(stored.updated)
	default:
		return incoming.updated.After(stored.updated) ||
			incoming.updated.Equal(stored.updated) && (stored.State != "merged" || incoming.State == "merged")
	}
}

// mirroredPR is one row of vcs_pull_request, with its automatic issue links.
type mirroredPR struct {
	pullRequest
	updated time.Time // pr_updated_at
	links   map[string]bool
}

type mirroredCheck struct {
	state   string
	updated time.Time
}

type multicaFake struct {
	secret string // the connection's webhook secret
	rule   mergeRule
	// issues are the identifiers of the issues that exist.
	issues map[string]bool
	// now is the clock an event without a readable time is stamped with.
	// Nil means the real one.
	now func() time.Time

	mu               sync.Mutex
	hooks            int
	prs              map[string]*mirroredPR   // by owner/name#number
	checks           map[string]mirroredCheck // by head sha
	turnedAway       int                      // merge request hooks the upsert did not admit
	mergeTransitions int                      // a PR that was not merged before and is merged now
}

func newMulticaFake(rule mergeRule, issues ...string) *multicaFake {
	m := &multicaFake{
		secret: "hook-secret", rule: rule, issues: map[string]bool{},
		prs: map[string]*mirroredPR{}, checks: map[string]mirroredCheck{},
	}
	for _, id := range issues {
		m.issues[id] = true
	}
	return m
}

// ServeHTTP is HandleVCSWebhook: the token is the whole authentication, a
// payload Multica cannot decode is logged and skipped, and whatever happened
// the hook is acknowledged, so the sender learns only that it arrived.
func (m *multicaFake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if m.secret == "" || subtle.ConstantTimeCompare([]byte(r.Header.Get("X-Gitlab-Token")), []byte(m.secret)) != 1 {
		http.Error(w, `{"error":"invalid signature"}`, http.StatusUnauthorized)
		return
	}
	body, _ := io.ReadAll(io.LimitReader(r.Body, 10<<20))
	m.mu.Lock()
	defer m.mu.Unlock()
	m.hooks++
	switch eventKind(r.Header.Get("X-Gitlab-Event"), body) {
	case "pull_request":
		if ev, err := parsePullRequest(body); err == nil {
			m.mirrorPullRequest(ev)
		}
	case "ci_status":
		if ev, err := parseCIStatus(body); err == nil {
			m.mirrorCIStatus(ev)
		}
	}
	w.WriteHeader(http.StatusAccepted)
}

// mirrorPullRequest is mirrorVCSPullRequest, the upsert included.
func (m *multicaFake) mirrorPullRequest(ev pullRequest) {
	if ev.RepoOwner == "" || ev.RepoName == "" || ev.Number == 0 {
		return
	}
	key := fmt.Sprintf("%s/%s#%d", ev.RepoOwner, ev.RepoName, ev.Number)
	prev, stored := m.prs[key]
	row := &mirroredPR{pullRequest: ev, updated: m.eventTime(ev.UpdatedAt)}
	if stored && !m.rule.admits(prev, row) {
		m.turnedAway++
		return
	}
	wasMerged := stored && prev.State == "merged"

	// The link pass runs on an applied event only. A merged or closed PR
	// keeps the links it had; an open one keeps exactly those its title,
	// branch and body claim now.
	links := map[string]bool{}
	if prev != nil && (ev.State == "merged" || ev.State == "closed") {
		maps.Copy(links, prev.links)
	}
	for _, id := range claimedIdentifiers(ev.Title, ev.Body, ev.Branch) {
		if m.issues[id] {
			links[id] = true
		}
	}
	row.links = links
	m.prs[key] = row

	// A merge makes Multica re-evaluate the linked issues for
	// auto-completion once, when it happens, and not again later.
	if ev.State == "merged" && !wasMerged {
		m.mergeTransitions++
	}
}

// mirrorCIStatus is mirrorVCSCIStatus and UpsertVCSCommitStatus: one row per
// commit and context, overwritten when the event's time is not older than
// the stored one. An event with no readable time is stamped with its
// arrival, and one that is older than the stored row changes nothing. Both
// are answered like any other hook.
func (m *multicaFake) mirrorCIStatus(ev ciStatus) {
	if ev.SHA == "" || ev.State == "" {
		return
	}
	in := mirroredCheck{state: ev.State, updated: m.eventTime(ev.UpdatedAt)}
	if old, ok := m.checks[ev.SHA]; ok && in.updated.Before(old.updated) {
		return
	}
	m.checks[ev.SHA] = in
}

// pr returns the mirrored row of a PR, or nil.
func (m *multicaFake) pr(number int32) *mirroredPR {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, row := range m.prs {
		if row.Number == number {
			return row
		}
	}
	return nil
}

// check returns the state Multica stores for a head, or "".
func (m *multicaFake) check(sha string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.checks[sha].state
}

// checkTime is when Multica filed the status of a head.
func (m *multicaFake) checkTime(sha string) time.Time {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.checks[sha].updated
}

// snapshot is what Multica would report about the hooks it had so far.
type snapshot struct {
	hooks            int
	turnedAway       int
	mergeTransitions int
}

func (m *multicaFake) snapshot() snapshot {
	m.mu.Lock()
	defer m.mu.Unlock()
	return snapshot{m.hooks, m.turnedAway, m.mergeTransitions}
}

// deliver posts one hook the way the adapter does and returns Multica's status.
func (m *multicaFake) deliver(t *testing.T, event string, payload any) int {
	t.Helper()
	srv := httptest.NewServer(m)
	t.Cleanup(srv.Close)
	err := multica.NewClient(srv.URL, m.secret).Send(context.Background(), event, payload)
	var rejected *multica.RejectedError
	if errors.As(err, &rejected) {
		return rejected.Status
	}
	if err != nil {
		t.Fatal(err)
	}
	return http.StatusAccepted
}

// ---- the wakeup condition ---------------------------------------------------

// Multica's wording when a pull-request condition cannot be met yet. It shows
// as the rule's last_error, behind "Condition pending: ".
const (
	errNotLinked            = "No pull request is linked to this issue"
	errConflictsUnsupported = "Merge conflicts can only be detected on GitHub pull requests"
)

// evaluation is one look at a pull_request condition, for one issue.
type evaluation struct {
	Met         bool
	Fingerprint string // "pr:" and the keys of the PRs that satisfy it
	Error       string
}

// wakeup is the self-hosted half of evaluateCondition's "pull_request" case:
// the condition is met by any linked PR.
func (m *multicaFake) wakeup(issue, event string) evaluation {
	m.mu.Lock()
	defer m.mu.Unlock()

	var keys []string
	linked := 0
	for key, pr := range m.prs {
		if !pr.links[issue] {
			continue
		}
		linked++
		switch event {
		case "merged":
			if pr.State == "merged" {
				keys = append(keys, "vcs:"+key)
			}
		case "checks_finished":
			// The statuses of the PR's current head, rolled up: any
			// failed one is FAILURE, all passed is SUCCESS, a pending
			// or missing one is not finished.
			if c, ok := m.checks[pr.HeadSHA]; ok && pr.HeadSHA != "" {
				switch c.state {
				case "failed":
					keys = append(keys, "vcs:"+key+"@"+pr.HeadSHA+":FAILURE")
				case "passed":
					keys = append(keys, "vcs:"+key+"@"+pr.HeadSHA+":SUCCESS:1")
				}
			}
		}
	}
	slices.Sort(keys)
	if len(keys) > 0 {
		return evaluation{Met: true, Fingerprint: "pr:" + strings.Join(keys, ",")}
	}
	switch {
	case linked == 0:
		return evaluation{Fingerprint: "pr:", Error: errNotLinked}
	case event == "conflicts":
		return evaluation{Fingerprint: "pr:", Error: errConflictsUnsupported}
	}
	return evaluation{Fingerprint: "pr:"}
}

// wakeupRule is one pull_request condition rule, followed poll by poll.
type wakeupRule struct {
	issue, event string
	// state is condition_state: the last fingerprint that held.
	state string
}

// register is creating the rule. Only checks_finished ignores what already
// holds: finished checks usually belong to a head that was just replaced, so
// it waits for a newer result. "merged" fires as soon as it holds.
func (m *multicaFake) register(issue, event string) *wakeupRule {
	w := &wakeupRule{issue: issue, event: event}
	if e := m.wakeup(issue, event); event == "checks_finished" && e.Met {
		w.state = e.Fingerprint
	}
	return w
}

// poll is one evaluation, pollCondition (v0.18.0 lines 616-646), which
// Multica runs every 30 seconds and sooner when a related event arrives. The
// rule fires when the condition holds and is news: a key it did not hold
// before. A condition that does not hold leaves no state behind, so keys
// that held before it are news again once they hold once more.
func (w *wakeupRule) poll(m *multicaFake) (bool, evaluation) {
	e := m.wakeup(w.issue, w.event)
	news := e.Met
	if e.Met {
		news = false
		before := keyCounts(w.state)
		for key, n := range keyCounts(e.Fingerprint) {
			if n > before[key] {
				news = true
			}
		}
	}
	w.state = ""
	if e.Met {
		w.state = e.Fingerprint
	}
	return news, e
}

// keyCounts is prConditionKeys.
func keyCounts(fingerprint string) map[string]int {
	counts := map[string]int{}
	if rest, ok := strings.CutPrefix(fingerprint, "pr:"); ok && rest != "" {
		for _, key := range strings.Split(rest, ",") {
			counts[key]++
		}
	}
	return counts
}
