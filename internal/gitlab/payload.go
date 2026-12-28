// Package gitlab translates CNB pull requests and checks into the GitLab
// webhook payloads Multica's self-hosted GitLab integration consumes.
//
// Everything here is pure: no I/O, no clock. The rules below were established
// by observing what Multica stores for real events; each has a test.
//
//  1. object_attributes.updated_at is how Multica orders a hook against the
//     PR row it stores. A newer one replaces it, whatever it says. Since
//     v0.17.1 one with the same timestamp replaces it too, unless it would
//     take a merge back; an older one is dropped, still with a 202. It is
//     always CNB's own timestamp, never generated here, so the hooks of one
//     PR keep CNB's order.
//  2. A Merge Request Hook overwrites the whole PR row, and the issue links
//     are recomputed from title, branch and description. Every field is sent
//     on every event; a missing description would drop the links it carries.
//  3. Of a Pipeline Hook Multica reads only object_attributes: its sha,
//     status, url and times. It keeps one status per commit, so only CNB's
//     overall check state travels. finished_at orders the hook against the
//     status stored for that commit the way updated_at does for a PR; a hook
//     without one is filed under the time it arrived.
//  4. Multica routes on the X-Gitlab-Event header (see package multica);
//     object_kind is still always set.
//  5. Multica's GitLab parser ignores merged_at, closed_at and line counts.
//     merged_at is sent anyway, as GitLab would.
//  6. CNB's commit-statuses sha is the merge-result commit; Multica files a
//     status under the PR head sha, so the pipeline carries the head sha.
package gitlab

import (
	"strconv"
	"strings"

	"github.com/wusongbuaa/multica-cnb-adapter/internal/cnb"
)

// Event header values Multica dispatches on.
const (
	MergeRequestHook = "Merge Request Hook"
	PipelineHook     = "Pipeline Hook"
)

// pipelineStatus maps CNB's overall check state to a GitLab pipeline status.
var pipelineStatus = map[string]string{
	"success":   "success",
	"failed":    "failed",
	"error":     "failed",
	"failure":   "failed",
	"pending":   "running",
	"running":   "running",
	"created":   "running",
	"cancel":    "canceled",
	"canceled":  "canceled",
	"cancelled": "canceled",
	"skipped":   "skipped",
}

// unknownPipelineStatus is used for states not in the map: a red checks bar
// gets looked at, one stuck on pending does not.
const unknownPipelineStatus = "failed"

// ChecksUnfinished reports whether a CNB check state means "still running".
func ChecksUnfinished(state string) bool {
	return pipelineStatus[state] == "running"
}

// User is the GitLab user block.
type User struct {
	ID        int64   `json:"id"`
	Name      string  `json:"name"`
	Username  string  `json:"username"`
	AvatarURL *string `json:"avatar_url"`
}

// MRProject is the project block of a Merge Request Hook.
type MRProject struct {
	ID                int64  `json:"id"`
	Name              string `json:"name"`
	PathWithNamespace string `json:"path_with_namespace"`
	WebURL            string `json:"web_url"`
	DefaultBranch     string `json:"default_branch"`
}

// LastCommit is object_attributes.last_commit; its id is the PR head.
type LastCommit struct {
	ID        string `json:"id"`
	Message   string `json:"message"`
	Timestamp string `json:"timestamp"`
}

// MRAttributes is object_attributes of a Merge Request Hook.
type MRAttributes struct {
	ID                  int64      `json:"id"`
	IID                 int64      `json:"iid"`
	Title               string     `json:"title"`
	Description         string     `json:"description"`
	State               string     `json:"state"`
	Action              string     `json:"action"`
	Draft               bool       `json:"draft"`
	SourceBranch        string     `json:"source_branch"`
	TargetBranch        string     `json:"target_branch"`
	SourceProjectID     int64      `json:"source_project_id"`
	TargetProjectID     int64      `json:"target_project_id"`
	URL                 string     `json:"url"`
	CreatedAt           string     `json:"created_at"`
	UpdatedAt           string     `json:"updated_at"`
	LastCommit          LastCommit `json:"last_commit"`
	MergeCommitSHA      *string    `json:"merge_commit_sha"`
	MergedAt            *string    `json:"merged_at"`
	AuthorID            int64      `json:"author_id"`
	MergeStatus         string     `json:"merge_status"`
	DetailedMergeStatus string     `json:"detailed_merge_status"`
	Labels              []any      `json:"labels"`
}

// MergeRequestEvent is a GitLab Merge Request Hook body.
type MergeRequestEvent struct {
	ObjectKind       string         `json:"object_kind"`
	EventType        string         `json:"event_type"`
	User             User           `json:"user"`
	Project          MRProject      `json:"project"`
	ObjectAttributes MRAttributes   `json:"object_attributes"`
	Labels           []any          `json:"labels"`
	Changes          map[string]any `json:"changes"`
	Reviewers        []any          `json:"reviewers"`
	Assignees        []any          `json:"assignees"`
}

// PipelineAttributes is object_attributes of a Pipeline Hook.
type PipelineAttributes struct {
	ID             int64  `json:"id"`
	IID            int64  `json:"iid"`
	Ref            string `json:"ref"`
	SHA            string `json:"sha"`
	Status         string `json:"status"`
	Source         string `json:"source"`
	DetailedStatus string `json:"detailed_status"`
	Stages         []any  `json:"stages"`
	CreatedAt      string `json:"created_at"`
	FinishedAt     string `json:"finished_at"`
	Duration       int    `json:"duration"`
	URL            string `json:"url"`
	Variables      []any  `json:"variables"`
}

// PipelineMR is the merge_request block of a Pipeline Hook.
type PipelineMR struct {
	IID          int64  `json:"iid"`
	ID           int64  `json:"id"`
	Title        string `json:"title"`
	SourceBranch string `json:"source_branch"`
	TargetBranch string `json:"target_branch"`
	State        string `json:"state"`
	URL          string `json:"url"`
}

// PipelineProject is the project block of a Pipeline Hook.
type PipelineProject struct {
	ID                int64  `json:"id"`
	Name              string `json:"name"`
	PathWithNamespace string `json:"path_with_namespace"`
	WebURL            string `json:"web_url"`
}

// CommitAuthor is commit.author of a Pipeline Hook.
type CommitAuthor struct {
	Name  string `json:"name"`
	Email string `json:"email"`
}

// Commit is the commit block of a Pipeline Hook.
type Commit struct {
	ID        string       `json:"id"`
	Message   string       `json:"message"`
	Title     string       `json:"title"`
	Timestamp string       `json:"timestamp"`
	URL       string       `json:"url"`
	Author    CommitAuthor `json:"author"`
}

// PipelineEvent is a GitLab Pipeline Hook body.
type PipelineEvent struct {
	ObjectKind       string             `json:"object_kind"`
	ObjectAttributes PipelineAttributes `json:"object_attributes"`
	MergeRequest     PipelineMR         `json:"merge_request"`
	User             User               `json:"user"`
	Project          PipelineProject    `json:"project"`
	Commit           Commit             `json:"commit"`
	Builds           []any              `json:"builds"`
}

// StripRef turns refs/heads/x (or refs/tags/x) into x.
func StripRef(ref string) string {
	for _, prefix := range []string{"refs/heads/", "refs/tags/"} {
		if strings.HasPrefix(ref, prefix) {
			return ref[len(prefix):]
		}
	}
	return ref
}

// mergeRequestState is (state, action) in GitLab's vocabulary.
func mergeRequestState(p cnb.Pull) (string, string) {
	switch {
	case p.IsMerged || p.MergeableState == "merged":
		return "merged", "merge"
	case p.State == "closed":
		return "closed", "close"
	default:
		return "opened", "open"
	}
}

// timestamp is CNB's own update time (rule 1).
func timestamp(p cnb.Pull) string {
	if p.UpdatedAt != "" {
		return p.UpdatedAt
	}
	return p.LastActedAt
}

func webURL(r cnb.Repo) string { return strings.TrimRight(r.WebURL, "/") }

func pullURL(r cnb.Repo, number int64) string {
	return webURL(r) + "/-/pulls/" + strconv.FormatInt(number, 10)
}

func author(p cnb.Pull) cnb.User {
	if p.Author == nil {
		return cnb.User{}
	}
	return *p.Author
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

// MergeRequest builds a Merge Request Hook for a CNB pull request. A non-empty
// forceAction overrides the action derived from the PR state.
func MergeRequest(p cnb.Pull, forceAction string) MergeRequestEvent {
	repo := p.RepoBlock()
	repoID := repo.ID.Or(0)
	number := p.Number.Or(0)
	state, action := mergeRequestState(p)
	if forceAction != "" {
		action = forceAction
	}
	a := author(p)
	updatedAt := timestamp(p)

	changes := map[string]any{}
	if action == "merge" || action == "close" {
		current := 3
		if action == "close" {
			current = 2
		}
		changes["state_id"] = map[string]int{"previous": 1, "current": current}
	}

	var avatar, mergeSHA, mergedAt *string
	if a.Avatar != "" {
		avatar = &a.Avatar
	}
	if state == "merged" {
		sha, at := p.Head.SHA, updatedAt
		mergeSHA, mergedAt = &sha, &at
	}

	return MergeRequestEvent{
		ObjectKind: "merge_request",
		EventType:  "merge_request",
		User: User{
			ID:        a.ID.Or(1),
			Name:      firstNonEmpty(a.Nickname, a.Username),
			Username:  a.Username,
			AvatarURL: avatar,
		},
		Project: MRProject{
			ID:                repoID,
			Name:              repo.Name,
			PathWithNamespace: repo.Path,
			WebURL:            webURL(repo),
			DefaultBranch:     StripRef(p.Base.Ref),
		},
		ObjectAttributes: MRAttributes{
			ID:                  number,
			IID:                 number,
			Title:               p.Title,
			Description:         p.Body,
			State:               state,
			Action:              action,
			Draft:               p.IsWIP,
			SourceBranch:        StripRef(p.Head.Ref),
			TargetBranch:        StripRef(p.Base.Ref),
			SourceProjectID:     repoID,
			TargetProjectID:     repoID,
			URL:                 pullURL(repo, number),
			CreatedAt:           p.CreatedAt,
			UpdatedAt:           updatedAt,
			LastCommit:          LastCommit{ID: p.Head.SHA, Timestamp: updatedAt},
			MergeCommitSHA:      mergeSHA,
			MergedAt:            mergedAt,
			AuthorID:            a.ID.Or(1),
			MergeStatus:         "can_be_merged",
			DetailedMergeStatus: "mergeable",
			Labels:              []any{},
		},
		Labels:    []any{},
		Changes:   changes,
		Reviewers: []any{},
		Assignees: []any{},
	}
}

// Pipeline builds a Pipeline Hook carrying the PR's overall check state,
// filed under the PR head sha (rule 6).
func Pipeline(p cnb.Pull, checks cnb.CommitStatuses) PipelineEvent {
	repo := p.RepoBlock()
	number := p.Number.Or(0)
	status, ok := pipelineStatus[checks.State]
	if !ok {
		status = unknownPipelineStatus
	}
	a := author(p)
	updatedAt := timestamp(p)

	// Only is_merged decides "merged" here (not mergeable_state); the two
	// disagree only for a self-contradictory PR.
	state := "opened"
	if p.IsMerged {
		state = "merged"
	} else if p.State == "closed" {
		state = "closed"
	}

	return PipelineEvent{
		ObjectKind: "pipeline",
		ObjectAttributes: PipelineAttributes{
			ID:             number,
			IID:            number,
			Ref:            StripRef(p.Head.Ref),
			SHA:            p.Head.SHA,
			Status:         status,
			Source:         "merge_request_event",
			DetailedStatus: checks.State,
			Stages:         []any{},
			CreatedAt:      p.CreatedAt,
			FinishedAt:     updatedAt,
			URL:            pullURL(repo, number),
			Variables:      []any{},
		},
		MergeRequest: PipelineMR{
			IID:          number,
			ID:           number,
			Title:        p.Title,
			SourceBranch: StripRef(p.Head.Ref),
			TargetBranch: StripRef(p.Base.Ref),
			State:        state,
			URL:          pullURL(repo, number),
		},
		User: User{ID: a.ID.Or(1), Name: a.Nickname, Username: a.Username},
		Project: PipelineProject{
			ID:                repo.ID.Or(0),
			Name:              repo.Name,
			PathWithNamespace: repo.Path,
			WebURL:            webURL(repo),
		},
		Commit: Commit{
			ID:        p.Head.SHA,
			Timestamp: updatedAt,
			URL:       webURL(repo) + "/-/commit/" + p.Head.SHA,
			Author:    CommitAuthor{Name: a.Nickname, Email: a.Email},
		},
		Builds: []any{},
	}
}
