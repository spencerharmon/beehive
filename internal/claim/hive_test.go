package claim

import (
	"os"
	"strings"
	"testing"
	"time"

	"github.com/spencerharmon/beehive/internal/plan"
	"github.com/spencerharmon/beehive/internal/repo"
)

// The hive scope claims, heartbeats and releases the digest task in HIVE_TASKS.md,
// committing exactly that file (never a submodule PLAN.md).
func TestHiveScopeClaimsHiveTasks(t *testing.T) {
	c, ctx := setup(t)
	c.Sub = c.Repo.Hive()
	if err := os.WriteFile(c.Sub.PlanPath(), []byte("## digest [TODO] <!-- attempts=0 recurrence=24h -->\nContext: d\nCheck: beehive digest verify\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := c.Git.Commit(ctx, "seed hive tasks"); err != nil {
		t.Fatal(err)
	}
	ts := time.Now().UTC()
	if err := c.Claim(ctx, "digest", ts); err != nil {
		t.Fatalf("claim: %v", err)
	}
	files, err := c.Git.Run(ctx, "show", "--name-only", "--format=", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(files) != repo.HiveTasksFile {
		t.Fatalf("claim commit touched %q, want only %s", files, repo.HiveTasksFile)
	}
	p, _ := c.load()
	if tk := p.Find("digest"); tk.Session != "bee-A" || tk.Status != plan.TODO {
		t.Fatalf("hive claim: %+v", tk)
	}
	if err := c.Heartbeat(ctx, "digest", plan.TODO, ts.Add(time.Minute)); err != nil {
		t.Fatalf("heartbeat: %v", err)
	}
	// A second session loses while the claim is live.
	other := *c
	other.Session = "bee-B"
	if err := other.Claim(ctx, "digest", ts.Add(2*time.Minute)); err == nil {
		t.Fatal("second claim on a live hive task must lose")
	}
	if err := c.Release(ctx, "digest"); err != nil {
		t.Fatal(err)
	}
	p, _ = c.load()
	if tk := p.Find("digest"); tk.Session != "" {
		t.Fatalf("release left %+v", tk)
	}
}
