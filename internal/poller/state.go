package poller

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/wusongbuaa/multica-cnb-adapter/internal/cnb"
)

const stateVersion = 1

// StateFileName is the file under the state directory.
const StateFileName = "state.json"

// Signature is what decides whether a PR is worth a Merge Request Hook.
// Counters such as comment_count change constantly and are deliberately not
// part of it.
type Signature struct {
	UpdatedAt string `json:"updated_at"`
	State     string `json:"state"`
	IsMerged  bool   `json:"is_merged"`
	IsWIP     bool   `json:"is_wip"`
	Title     string `json:"title"`
	HeadSHA   string `json:"head_sha"`
}

func signatureOf(p cnb.Pull) Signature {
	return Signature{
		UpdatedAt: p.UpdatedAt,
		State:     p.State,
		IsMerged:  p.IsMerged,
		IsWIP:     p.IsWIP,
		Title:     p.Title,
		HeadSHA:   p.Head.SHA,
	}
}

// Entry is what the adapter remembers about one PR. Entries are values and
// are replaced, never mutated in place, so a dry run can work on a shallow
// copy of the map.
type Entry struct {
	// Sig is the signature of the last Merge Request Hook Multica took in
	// (answered 2xx), or of the observation of one closed before its
	// repository was watched. Whether Multica then stored it is its own
	// decision, which it does not report: a hook older than the PR row it
	// has is dropped with the same 202.
	Sig *Signature `json:"sig,omitempty"`
	// Checks and ChecksSHA are the last overall check state delivered, and
	// the head it was delivered for. Multica keeps one status per commit, so
	// a new head with the same state is still news.
	Checks    string `json:"checks,omitempty"`
	ChecksSHA string `json:"checks_sha,omitempty"`
	// ChecksSince is when an unfinished state was first seen for ChecksSHA;
	// the checks watch is measured from it.
	ChecksSince *time.Time `json:"checks_since,omitempty"`
}

func (e Entry) empty() bool { return e == Entry{} }

// State is the persisted poller state.
type State struct {
	Version int              `json:"version"`
	PRs     map[string]Entry `json:"prs"`
	// Repos is when each watched repository was first polled. A pull request
	// closed before that is history: see cycle.history. The keys are also the
	// list to fall back on when Multica cannot be asked after a restart.
	Repos map[string]time.Time `json:"repos,omitempty"`
}

func newState() State {
	return State{Version: stateVersion, PRs: map[string]Entry{}, Repos: map[string]time.Time{}}
}

func (s State) clone() State {
	c := newState()
	for k, v := range s.PRs {
		c.PRs[k] = v
	}
	for k, v := range s.Repos {
		c.Repos[k] = v
	}
	return c
}

// LoadState reads the state file. A missing file is an empty state. A file
// that cannot be parsed is reported, and the caller decides what to do.
func LoadState(path string) (State, error) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return newState(), nil
	}
	if err != nil {
		return newState(), err
	}
	s := newState()
	if err := json.Unmarshal(raw, &s); err != nil {
		return newState(), fmt.Errorf("parse %s: %w", path, err)
	}
	if s.Version != stateVersion {
		return newState(), fmt.Errorf("%s has state version %d, expected %d", path, s.Version, stateVersion)
	}
	if s.PRs == nil {
		s.PRs = map[string]Entry{}
	}
	if s.Repos == nil {
		s.Repos = map[string]time.Time{}
	}
	return s, nil
}

// SaveState writes the state atomically: temp file, fsync, rename. Without
// the fsync a power loss can leave an empty file.
func SaveState(path string, s State) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(s, "", " ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(raw); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
