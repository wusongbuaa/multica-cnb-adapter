package poller

import (
	"strings"
	"sync"

	"github.com/wusongbuaa/multica-cnb-adapter/internal/cnb"
)

// DiffStats is a pull request's change summary.
//
// GitLab's Merge Request Hook carries no line counts, so Multica asks for them
// through GitLab's GraphQL API while it handles the hook. The poller reads them
// from CNB just before delivering the hook and keeps them here for that call.
type DiffStats struct {
	Additions int64
	Deletions int64
	Files     int64
}

// diffStore is guarded by its own lock, not the poller's: Multica's lookup
// arrives while a cycle is delivering the hook and holds the poller lock.
type diffStore struct {
	mu sync.Mutex
	m  map[string]DiffStats
}

// diffKey is case-insensitive: Multica asks with the path from the hook
// (CNB's casing), the poller records under the configured repository path.
func diffKey(repo string, number int64) string { return strings.ToLower(prKey(repo, number)) }

func (d *diffStore) set(repo string, number int64, s DiffStats) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.m == nil {
		d.m = map[string]DiffStats{}
	}
	d.m[diffKey(repo, number)] = s
}

func (d *diffStore) forget(repo string, number int64) {
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.m, diffKey(repo, number))
}

func (d *diffStore) get(repo string, number int64) (DiffStats, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	s, ok := d.m[diffKey(repo, number)]
	return s, ok
}

// DiffStats returns the change summary read for the PR's most recent Merge
// Request Hook. It is not persisted: Multica only asks while a hook is being
// delivered, and every delivery reads the counts first.
func (p *Poller) DiffStats(repo string, number int64) (DiffStats, bool) {
	return p.diff.get(repo, number)
}

func sumFiles(files []cnb.PullFile) DiffStats {
	s := DiffStats{Files: int64(len(files))}
	for _, f := range files {
		s.Additions += f.Additions.Or(0)
		s.Deletions += f.Deletions.Or(0)
	}
	return s
}
