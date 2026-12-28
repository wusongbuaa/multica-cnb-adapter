package gitlab

import (
	"encoding/json"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/wusongbuaa/multica-cnb-adapter/internal/cnb"
)

func load[T any](t *testing.T, name string) T {
	t.Helper()
	raw, err := os.ReadFile("../testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	var v T
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatal(err)
	}
	return v
}

// sameJSON compares two values by their JSON meaning, numbers included.
func sameJSON(t *testing.T, got any, goldenName string) {
	t.Helper()
	raw, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.UseNumber()
	var gotAny any
	if err := dec.Decode(&gotAny); err != nil {
		t.Fatal(err)
	}
	goldenRaw, err := os.ReadFile("../testdata/golden/" + goldenName)
	if err != nil {
		t.Fatal(err)
	}
	dec = json.NewDecoder(strings.NewReader(string(goldenRaw)))
	dec.UseNumber()
	var want any
	if err := dec.Decode(&want); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(gotAny, want) {
		pretty, _ := json.MarshalIndent(gotAny, "", "  ")
		t.Fatalf("%s mismatch, got:\n%s", goldenName, pretty)
	}
}

func fixtures(t *testing.T) (pull550, pull548, getPull550 cnb.Pull, statuses cnb.CommitStatuses) {
	page := load[[]cnb.Pull](t, "cnb/list-pulls.json")
	return load[cnb.Pull](t, "cnb/pull-550-from-list.json"), page[1],
		load[cnb.Pull](t, "cnb/get-pull-550.json"), load[cnb.CommitStatuses](t, "cnb/commit-statuses-550.json")
}

// The golden files were produced by the reference implementation from the
// same fixtures; matching them is wire-format parity.
func TestPayloadsMatchTheGoldenFiles(t *testing.T) {
	pull550, pull548, getPull550, statuses := fixtures(t)
	cases := map[string]any{
		"mr-550.json":              MergeRequest(pull550, ""),
		"mr-550-forced-close.json": MergeRequest(pull550, "close"),
		"mr-548.json":              MergeRequest(pull548, ""),
		"mr-get-pull-550.json":     MergeRequest(getPull550, ""),
		"mr-empty.json":            MergeRequest(cnb.Pull{}, ""),
		"pipeline-550.json":        Pipeline(pull550, statuses),
		"pipeline-548.json":        Pipeline(pull548, statuses),
		"pipeline-empty.json":      Pipeline(cnb.Pull{}, cnb.CommitStatuses{}),
	}
	for name, payload := range cases {
		t.Run(name, func(t *testing.T) { sameJSON(t, payload, name) })
	}
}

// Rule 1: Multica orders merge request events by updated_at, so they get
// CNB's timestamp, never a generated one.
func TestUpdatedAtIsCNBsTimestamp(t *testing.T) {
	p := cnb.Pull{UpdatedAt: "2026-01-02T03:04:05Z"}
	if got := MergeRequest(p, "").ObjectAttributes.UpdatedAt; got != p.UpdatedAt {
		t.Fatalf("updated_at = %q", got)
	}
	p = cnb.Pull{LastActedAt: "2026-01-02T00:00:00Z"}
	if got := MergeRequest(p, "").ObjectAttributes.UpdatedAt; got != p.LastActedAt {
		t.Fatalf("falls back to last_acted_at, got %q", got)
	}
	if got := MergeRequest(cnb.Pull{}, "").ObjectAttributes.UpdatedAt; got != "" {
		t.Fatalf("no timestamp must stay empty, got %q", got)
	}
}

// Rule 1, for the pipeline: finished_at follows the pull request the same
// way. Multica's guard on commit statuses compares it, so a generated one
// could let a late hook overwrite a newer result.
func TestPipelineIsStampedLikeThePullRequest(t *testing.T) {
	p := cnb.Pull{UpdatedAt: "2026-01-02T03:04:05Z"}
	if got := Pipeline(p, cnb.CommitStatuses{State: "success"}).ObjectAttributes.FinishedAt; got != p.UpdatedAt {
		t.Fatalf("finished_at = %q", got)
	}
	p = cnb.Pull{LastActedAt: "2026-01-02T00:00:00Z"}
	if got := Pipeline(p, cnb.CommitStatuses{State: "success"}).ObjectAttributes.FinishedAt; got != p.LastActedAt {
		t.Fatalf("falls back to last_acted_at, got %q", got)
	}
	if ev := Pipeline(cnb.Pull{}, cnb.CommitStatuses{State: "success"}).ObjectAttributes; ev.FinishedAt != "" || ev.CreatedAt != "" {
		t.Fatalf("no timestamp must stay empty, got %q / %q", ev.CreatedAt, ev.FinishedAt)
	}
}

// Rule 6: Multica files the CI status under object_attributes.sha and reads
// the PR's head from last_commit.id; its checks bar and --until-pr checks
// join the two, so both hooks must name the same commit.
func TestBothHooksNameThePullRequestHead(t *testing.T) {
	_, _, _, statuses := fixtures(t)
	page := load[[]cnb.Pull](t, "cnb/list-pulls.json")
	for i, p := range append(page, load[cnb.Pull](t, "cnb/get-pull-550.json"), cnb.Pull{}) {
		mr, pipeline := MergeRequest(p, ""), Pipeline(p, statuses)
		if mr.ObjectAttributes.LastCommit.ID != p.Head.SHA || pipeline.ObjectAttributes.SHA != p.Head.SHA || pipeline.Commit.ID != p.Head.SHA {
			t.Errorf("pull %d: last_commit.id, sha, commit.id = %q %q %q, head %q",
				i, mr.ObjectAttributes.LastCommit.ID, pipeline.ObjectAttributes.SHA, pipeline.Commit.ID, p.Head.SHA)
		}
	}
}

// Rule 2: a whole-row overwrite, so description and every other key is
// present even when empty.
func TestEveryMergeRequestFieldIsAlwaysSent(t *testing.T) {
	raw, _ := json.Marshal(MergeRequest(cnb.Pull{}, ""))
	var m map[string]map[string]any
	_ = json.Unmarshal(raw, &m)
	for _, key := range []string{"title", "description", "source_branch", "updated_at", "last_commit", "merged_at", "draft"} {
		if _, ok := m["object_attributes"][key]; !ok {
			t.Errorf("object_attributes.%s missing", key)
		}
	}
}

// Rule 3 and the fallback for unknown states.
func TestOnlyTheOverallStateTravelsAndUnknownIsFailed(t *testing.T) {
	_, _, _, statuses := fixtures(t)
	ev := Pipeline(cnb.Pull{}, statuses)
	if len(ev.Builds) != 0 || ev.ObjectAttributes.Status != "success" {
		t.Fatalf("builds=%d status=%s", len(ev.Builds), ev.ObjectAttributes.Status)
	}
	for state, want := range map[string]string{"pending": "running", "failure": "failed", "cancelled": "canceled", "weird": "failed"} {
		if got := Pipeline(cnb.Pull{}, cnb.CommitStatuses{State: state}).ObjectAttributes.Status; got != want {
			t.Errorf("%s -> %s, want %s", state, got, want)
		}
	}
}

// Rule 6: the head sha, not the merge-result sha CNB reports.
func TestPipelineIsFiledUnderTheHeadSHA(t *testing.T) {
	pull550, _, _, statuses := fixtures(t)
	if statuses.SHA == pull550.Head.SHA {
		t.Fatal("fixture should have differing shas")
	}
	ev := Pipeline(pull550, statuses)
	if ev.ObjectAttributes.SHA != pull550.Head.SHA || ev.Commit.ID != pull550.Head.SHA {
		t.Fatalf("sha = %s", ev.ObjectAttributes.SHA)
	}
}

func TestDraftAndAvatar(t *testing.T) {
	p := cnb.Pull{IsWIP: true, Author: &cnb.User{Username: "u", Avatar: "https://x/a.png"}}
	ev := MergeRequest(p, "")
	if !ev.ObjectAttributes.Draft || ev.User.AvatarURL == nil || *ev.User.AvatarURL != "https://x/a.png" {
		t.Fatalf("got %+v", ev)
	}
}

func TestChecksUnfinished(t *testing.T) {
	for state, want := range map[string]bool{"pending": true, "running": true, "created": true, "success": false, "failure": false, "": false} {
		if ChecksUnfinished(state) != want {
			t.Errorf("%q", state)
		}
	}
}
