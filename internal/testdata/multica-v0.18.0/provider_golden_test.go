// This file is data for multica-cnb-adapter and is never compiled by it: the
// go tool skips directories named testdata. It is a test for Multica itself.
//
// It runs Multica's own GitLab provider over the adapter's golden payloads and
// checks the result against normalized.json next to this file. The adapter's
// contract double (internal/server/multica_v0180_test.go) is held to the same
// file, so the two agree exactly as far as both are run. See README.md here
// for how to run it, and at which Multica version.
package vcs_test

import (
	"bytes"
	"encoding/json"
	"flag"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/multica-ai/multica/server/internal/integrations/vcs"
)

var (
	adapterDir = flag.String("adapter", os.Getenv("CNB_ADAPTER_DIR"), "checkout of multica-cnb-adapter")
	update     = flag.Bool("update", false, "rewrite normalized.json instead of comparing")
)

// pullRequest is vcs.PullRequestEvent limited to what the GitLab provider
// fills. The JSON names are this file's and the contract double's.
type pullRequest struct {
	Action          string `json:"action"`
	RepoOwner       string `json:"repo_owner"`
	RepoName        string `json:"repo_name"`
	Number          int32  `json:"number"`
	Title           string `json:"title"`
	Body            string `json:"body"`
	State           string `json:"state"`
	HTMLURL         string `json:"html_url"`
	Branch          string `json:"branch"`
	HeadSHA         string `json:"head_sha"`
	AuthorLogin     string `json:"author_login"`
	AuthorAvatarURL string `json:"author_avatar_url"`
	CreatedAt       string `json:"created_at"`
	UpdatedAt       string `json:"updated_at"`
}

// ciStatus is vcs.CIStatusEvent, likewise.
type ciStatus struct {
	SHA       string `json:"sha"`
	Context   string `json:"context"`
	State     string `json:"state"`
	TargetURL string `json:"target_url"`
	UpdatedAt string `json:"updated_at"`
}

// normalized is the whole of normalized.json.
type normalized struct {
	// EventKind is what Multica takes a hook for, by its X-Gitlab-Event
	// header: pull_request and ci_status are mirrored, other is acknowledged
	// and ignored.
	EventKind    map[string]string      `json:"event_kind"`
	PullRequests map[string]pullRequest `json:"pull_request"`
	CIStatus     map[string]ciStatus    `json:"ci_status"`
}

var kindNames = map[vcs.EventKind]string{vcs.EventPullRequest: "pull_request", vcs.EventCIStatus: "ci_status", vcs.EventOther: "other"}

// checkEvent is what `multica-cnb-adapter check` posts to prove the webhook
// URL and secret, picked so that Multica authenticates it and then ignores it.
const checkEvent = `{"object_kind":"multica_cnb_adapter_check"}`

func TestCNBAdapterGoldens(t *testing.T) {
	if *adapterDir == "" {
		t.Skip("point CNB_ADAPTER_DIR (or -adapter) at a checkout of multica-cnb-adapter")
	}
	provider, ok := vcs.For("gitlab")
	if !ok {
		t.Fatal("no GitLab provider in this Multica")
	}
	goldens, err := filepath.Glob(filepath.Join(*adapterDir, "internal", "testdata", "golden", "*.json"))
	if err != nil || len(goldens) == 0 {
		t.Fatalf("golden payloads: %v (%d)", err, len(goldens))
	}

	got := normalized{EventKind: map[string]string{}, PullRequests: map[string]pullRequest{}, CIStatus: map[string]ciStatus{}}
	for _, path := range goldens {
		name := filepath.Base(path)
		event := ""
		switch {
		case strings.HasPrefix(name, "mr-"):
			event = "Merge Request Hook"
		case strings.HasPrefix(name, "pipeline-"):
			event = "Pipeline Hook"
		default:
			t.Fatalf("%s: not a Merge Request or Pipeline Hook golden", name)
		}
		body, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		h := http.Header{}
		h.Set("X-Gitlab-Event", event)
		switch provider.EventKind(h, body) {
		case vcs.EventPullRequest:
			ev, err := provider.ParsePullRequest(body)
			if err != nil {
				t.Errorf("%s: Multica cannot parse it: %v", name, err)
				continue
			}
			got.EventKind[event] = kindNames[vcs.EventPullRequest]
			got.PullRequests[name] = pullRequest{
				Action: ev.Action, RepoOwner: ev.RepoOwner, RepoName: ev.RepoName, Number: ev.Number,
				Title: ev.Title, Body: ev.Body, State: ev.State, HTMLURL: ev.HTMLURL,
				Branch: ev.Branch, HeadSHA: ev.HeadSHA, AuthorLogin: ev.AuthorLogin, AuthorAvatarURL: ev.AuthorAvatarURL,
				CreatedAt: ev.CreatedAt, UpdatedAt: ev.UpdatedAt,
			}
		case vcs.EventCIStatus:
			ev, err := provider.ParseCIStatus(body)
			if err != nil {
				t.Errorf("%s: Multica cannot parse it: %v", name, err)
				continue
			}
			got.EventKind[event] = kindNames[vcs.EventCIStatus]
			got.CIStatus[name] = ciStatus{SHA: ev.SHA, Context: ev.Context, State: ev.State, TargetURL: ev.TargetURL, UpdatedAt: ev.UpdatedAt}
		default:
			t.Errorf("%s: Multica ignores a %s", name, event)
		}
	}
	system := http.Header{}
	system.Set("X-Gitlab-Event", "System Hook")
	got.EventKind["System Hook"] = kindNames[provider.EventKind(system, []byte(checkEvent))]
	if got.EventKind["System Hook"] != "other" {
		t.Errorf("Multica would act on the check event: %s", got.EventKind["System Hook"])
	}

	// Multica authenticates by the X-Gitlab-Token header alone, and never
	// against an empty secret.
	secret := http.Header{}
	secret.Set("X-Gitlab-Token", "hook-secret")
	for _, stored := range []string{"hook-secret", "another", ""} {
		if provider.VerifySignature(stored, secret, []byte(checkEvent)) != (stored == "hook-secret") {
			t.Errorf("VerifySignature(stored %q) with the right header", stored)
		}
	}

	raw, err := json.MarshalIndent(got, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	raw = append(raw, '\n')
	path := filepath.Join(*adapterDir, "internal", "testdata", "multica-v0.18.0", "normalized.json")
	if *update {
		if err := os.WriteFile(path, raw, 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(raw, want) {
		t.Fatalf("normalized.json does not match this Multica. Diff it against the version recorded in README.md, then rerun with -update:\n%s", raw)
	}
}
