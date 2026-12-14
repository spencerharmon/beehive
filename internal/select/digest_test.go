package selectt

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/spencerharmon/beehive/internal/repo"
)

func writeHiveTasks(t *testing.T, root, header string) {
	t.Helper()
	body := "# Hive tasks\n\n## digest [TODO] <!-- " + header + " -->\nContext: daily digest\nCheck: beehive digest verify\n"
	if err := os.WriteFile(filepath.Join(root, repo.HiveTasksFile), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// A due digest outranks ordinary work (priority tier) and is scoped to the hive.
func TestSelectDigestDue(t *testing.T) {
	_, g, root := hive(t)
	stampedPlan(t, root, g, "a", "## T1 [TODO] <!-- attempts=0 deps= -->\ngo\n")
	writeHiveTasks(t, root, "attempts=0 recurrence=24h")
	for i := 0; i < 5; i++ {
		s, err := sel(root, g).Select(context.Background())
		if err != nil || s == nil {
			t.Fatalf("sel %v %v", s, err)
		}
		if s.Kind != Digest || s.Task.ID != DigestTaskID || !s.Submodule.IsHive() || s.Submodule.PlanRel() != repo.HiveTasksFile {
			t.Fatalf("want hive digest, got %+v", s)
		}
	}
}

// The digest's not_before (its re-arm) holds it out exactly like a recurring PLAN
// task; work is selected meanwhile.
func TestSelectDigestNotDue(t *testing.T) {
	_, g, root := hive(t)
	stampedPlan(t, root, g, "a", "## T1 [TODO] <!-- attempts=0 deps= -->\ngo\n")
	nb := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	writeHiveTasks(t, root, "attempts=0 not_before="+nb+" recurrence=24h")
	s, err := sel(root, g).Select(context.Background())
	if err != nil || s == nil || s.Kind != Work || s.Task.ID != "T1" {
		t.Fatalf("want Work/T1 while digest not due, got %+v %v", s, err)
	}
}

// A live claim by another pass excludes the digest (one digest pass per hive).
func TestSelectDigestClaimExclusive(t *testing.T) {
	_, g, root := hive(t)
	stampedPlan(t, root, g, "a", "## T1 [TODO] <!-- attempts=0 deps= -->\ngo\n")
	now := time.Now().UTC().Format(time.RFC3339)
	writeHiveTasks(t, root, "attempts=0 session=bee-other heartbeat="+now+" recurrence=24h")
	s, err := sel(root, g).Select(context.Background())
	if err != nil || s == nil || s.Kind != Work {
		t.Fatalf("claimed digest must not be selected, got %+v %v", s, err)
	}
	// A stale claim (dead pass) is reclaimable.
	writeHiveTasks(t, root, "attempts=0 session=bee-dead heartbeat=2000-01-01T00:00:00Z recurrence=24h")
	s, err = sel(root, g).Select(context.Background())
	if err != nil || s == nil || s.Kind != Digest {
		t.Fatalf("stale digest claim must be reclaimable, got %+v %v", s, err)
	}
}

// Unknown hive tasks are ignored rather than routed to a submodule pass, and a
// corrupt HIVE_TASKS.md fails selection loudly.
func TestSelectHiveTasksUnknownAndCorrupt(t *testing.T) {
	_, g, root := hive(t)
	stampedPlan(t, root, g, "a", "## T1 [TODO] <!-- attempts=0 deps= -->\ngo\n")
	os.WriteFile(filepath.Join(root, repo.HiveTasksFile), []byte("## other [TODO] <!-- attempts=0 -->\nx\n"), 0o644)
	s, err := sel(root, g).Select(context.Background())
	if err != nil || s == nil || s.Kind != Work {
		t.Fatalf("unknown hive task must be ignored, got %+v %v", s, err)
	}
	os.WriteFile(filepath.Join(root, repo.HiveTasksFile), []byte("## digest [TODO] <!-- recurrence=24h -->\nno check\n"), 0o644)
	if _, err := sel(root, g).Select(context.Background()); err == nil {
		t.Fatal("corrupt HIVE_TASKS.md must fail selection")
	}
}

// OnlyKind restricts selection: the digest is picked even while reconciles pend,
// and an unavailable kind yields nothing.
func TestSelectOnlyKind(t *testing.T) {
	_, g, root := hive(t)
	sub(root, "a", map[string]string{"ROI.md": "x", "PLAN.md": "## T1 [TODO] <!-- attempts=0 deps= -->\ngo\n"})
	g.Commit(context.Background(), "seed")
	writeHiveTasks(t, root, "attempts=0 recurrence=24h")
	s := sel(root, g)
	s.OnlyKind = Digest
	for i := 0; i < 5; i++ {
		got, err := s.Select(context.Background())
		if err != nil || got == nil || got.Kind != Digest {
			t.Fatalf("want digest despite pending reconcile, got %+v %v", got, err)
		}
	}
	s.OnlyKind = Review
	if got, err := s.Select(context.Background()); err != nil || got != nil {
		t.Fatalf("no review candidate: got %+v %v", got, err)
	}
}
