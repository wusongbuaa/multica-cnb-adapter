// Package cnb is a minimal, read-only client for the CNB OpenAPI.
package cnb

import (
	"bytes"
	"encoding/json"
	"strconv"
	"strings"
)

// Int is a CNB identifier that may arrive as a JSON number or a string
// ("550", "2085539620582727680"). Anything else decodes as not Valid rather
// than failing the whole object.
type Int struct {
	Value int64
	Valid bool
}

// UnmarshalJSON implements json.Unmarshaler.
func (i *Int) UnmarshalJSON(b []byte) error {
	*i = Int{}
	s := strings.Trim(string(bytes.TrimSpace(b)), `"`)
	if n, err := strconv.ParseInt(s, 10, 64); err == nil {
		*i = Int{Value: n, Valid: true}
	}
	return nil
}

// Or returns the value, or fallback when it was missing or malformed.
func (i Int) Or(fallback int64) int64 {
	if i.Valid {
		return i.Value
	}
	return fallback
}

// Repo is the repository block of a pull request.
type Repo struct {
	ID     Int    `json:"id"`
	Name   string `json:"name"`
	Path   string `json:"path"`
	WebURL string `json:"web_url"`
}

func (r *Repo) empty() bool {
	return r == nil || (!r.ID.Valid && r.Name == "" && r.Path == "" && r.WebURL == "")
}

// Ref is a pull request's head or base.
type Ref struct {
	Ref  string `json:"ref"`
	SHA  string `json:"sha"`
	Repo *Repo  `json:"repo"`
}

// UnmarshalJSON tolerates a non-object value (decoded as an empty Ref), so one
// malformed field cannot fail a whole pull request.
func (r *Ref) UnmarshalJSON(b []byte) error {
	*r = Ref{}
	if len(bytes.TrimSpace(b)) == 0 || bytes.TrimSpace(b)[0] != '{' {
		return nil
	}
	type plain Ref
	var p plain
	if err := json.Unmarshal(b, &p); err != nil {
		return nil //nolint:nilerr // tolerate, see above
	}
	*r = Ref(p)
	return nil
}

// User is a CNB user as embedded in a pull request, or as returned by
// GET /users/{username}.
type User struct {
	ID       Int    `json:"id"`
	Username string `json:"username"`
	Nickname string `json:"nickname"`
	Email    string `json:"email"`
	Avatar   string `json:"avatar"`
}

// Pull is a CNB pull request.
//
// list-pulls and get-pull return complementary shapes: the list carries the
// top-level repo but an empty body, get-pull carries the body but no
// top-level repo. RepoBlock falls back across both.
type Pull struct {
	Number         Int    `json:"number"`
	State          string `json:"state"`
	MergeableState string `json:"mergeable_state"`
	Title          string `json:"title"`
	Body           string `json:"body"`
	Author         *User  `json:"author"`
	Head           Ref    `json:"head"`
	Base           Ref    `json:"base"`
	Repo           *Repo  `json:"repo"`
	CreatedAt      string `json:"created_at"`
	UpdatedAt      string `json:"updated_at"`
	ClosedAt       string `json:"closed_at"` // set for merged PRs too
	LastActedAt    string `json:"last_acted_at"`
	IsWIP          bool   `json:"is_wip"`
	IsMerged       bool   `json:"is_merged"`
}

// RepoBlock is the PR's repository, whichever endpoint produced the PR.
func (p Pull) RepoBlock() Repo {
	for _, r := range []*Repo{p.Repo, p.Head.Repo, p.Base.Repo} {
		if !r.empty() {
			return *r
		}
	}
	return Repo{}
}

// Status is one check in a commit-statuses response.
type Status struct {
	Context     string `json:"context"`
	State       string `json:"state"`
	Description string `json:"description"`
	TargetURL   string `json:"target_url"`
}

// CommitStatuses is CNB's check summary for a pull request. SHA is the merge
// result commit, not the PR head.
type CommitStatuses struct {
	SHA      string   `json:"sha"`
	State    string   `json:"state"`
	Statuses []Status `json:"statuses"`
}

// PullFile is one changed file of a pull request. Only the line counts are
// read; the patch is ignored.
type PullFile struct {
	Filename  string `json:"filename"`
	Additions Int    `json:"additions"`
	Deletions Int    `json:"deletions"`
}
