package digest

import (
	"os"
	"path/filepath"

	"github.com/spencerharmon/beehive/internal/plan"
)

// HiveResolver grounds references against a hive checkout at root: a submodule
// is a submodules/<sm> directory, a task is a task in its PLAN.md (parsed once
// per submodule), and hasCommit answers commit existence (git cat-file).
func HiveResolver(root string, hasCommit func(sha string) bool) Resolver {
	plans := map[string]*plan.Plan{}
	load := func(sub string) *plan.Plan {
		if p, ok := plans[sub]; ok {
			return p
		}
		var p *plan.Plan
		if b, err := os.ReadFile(filepath.Join(root, "submodules", sub, "PLAN.md")); err == nil {
			p, _ = plan.Parse(string(b))
		}
		plans[sub] = p
		return p
	}
	return Resolver{
		HasSub: func(sub string) bool {
			if filepath.Base(sub) != sub || sub == "." || sub == ".." {
				return false
			}
			st, err := os.Stat(filepath.Join(root, "submodules", sub))
			return err == nil && st.IsDir()
		},
		HasTask: func(sub, id string) bool {
			p := load(sub)
			return p != nil && p.Find(id) != nil
		},
		HasCommit: hasCommit,
	}
}

// Check is the full acceptance rule for a freshly written digest: Lint (quality
// floor) plus Ground (every reference exists).
func Check(d *Digest, r Resolver) []error {
	return append(Lint(d), Ground(d, r)...)
}
