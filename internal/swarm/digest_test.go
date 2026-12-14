package swarm

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/spencerharmon/beehive/internal/git"
	"github.com/spencerharmon/beehive/internal/plan"
	"github.com/spencerharmon/beehive/internal/repo"
	selectt "github.com/spencerharmon/beehive/internal/select"
)

// digestFixture: a hive whose main carries a HIVE_TASKS.md digest task claimed by
// session "bee-digest-1", with a pass branch checked out off it.
func digestFixture(t *testing.T) (*Runner, *selectt.Selection, string, context.Context) {
	t.Helper()
	root := t.TempDir()
	ctx := context.Background()
	g := git.New(root)
	for _, a := range [][]string{{"init", "-q", "-b", "main"}, {"config", "user.email", "t@t"}, {"config", "user.name", "t"}} {
		if _, err := g.Run(ctx, a...); err != nil {
			t.Fatal(err)
		}
	}
	if err := repo.Init(root); err != nil {
		t.Fatal(err)
	}
	hb := time.Now().UTC().Format(time.RFC3339)
	writeFile(t, root, repo.HiveTasksFile, "# Hive tasks\n\n## digest [TODO] <!-- attempts=0 session=bee-digest-1 heartbeat="+hb+" recurrence=24h -->\nContext: d\nCheck: beehive digest verify\n")
	if err := g.Commit(ctx, "seed"); err != nil {
		t.Fatal(err)
	}
	base, _ := g.Head(ctx)
	if _, err := g.Run(ctx, "checkout", "-q", "-b", "bee-digest-1"); err != nil {
		t.Fatal(err)
	}
	rp, _ := repo.Open(root)
	r := &Runner{Repo: rp, Git: g, Session: "bee-digest-1", BaseMain: base}
	t1, _ := readPlanTask(t, root)
	return r, &selectt.Selection{Kind: selectt.Digest, Submodule: rp.Hive(), Task: *t1}, base, ctx
}

func writeFile(t *testing.T, root, rel, body string) {
	t.Helper()
	p := filepath.Join(root, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func readPlanTask(t *testing.T, root string) (*plan.Task, *plan.Plan) {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(root, repo.HiveTasksFile))
	if err != nil {
		t.Fatal(err)
	}
	p, err := plan.Parse(string(b))
	if err != nil {
		t.Fatal(err)
	}
	return p.Find("digest"), p
}

func met(t *testing.T, r *Runner, sel *selectt.Selection) []bool {
	t.Helper()
	items, err := r.digestChecklist(context.Background(), sel)
	if err != nil {
		t.Fatal(err)
	}
	out := make([]bool, len(items))
	for i, it := range items {
		out[i] = it.met
	}
	return out
}

func digestBody(base string) string {
	return "<!-- Beehive-Digest: base=" + base + " generated=2026-12-12T06:00:00Z -->\n# Hive digest\n\n" +
		"A quiet day: the hive seeded its task list and nothing else changed, so there is nothing that needs the operator.\n\n" +
		"## hive\n" + digestItem("hive:seed")
}

func digestItem(id string) string {
	return "- **Hive task list seeded** — HIVE_TASKS.md now schedules the daily digest, so this summary will refresh every 24 hours without anyone starting it. <!-- digest-item id=" + id + " kind=note sub=hive -->\n"
}

func TestDigestChecklistAndRearm(t *testing.T) {
	r, sel, base, ctx := digestFixture(t)
	root := r.Repo.Root
	if got := met(t, r, sel); got[0] || !got[1] || got[2] {
		t.Fatalf("fresh pass: %v, want [false true false]", got)
	}
	// Nothing to re-arm before a valid digest is committed.
	if err := r.rearmDigest(ctx, sel); err != nil {
		t.Fatal(err)
	}
	if tk, _ := readPlanTask(t, root); tk.Cycles != 0 {
		t.Fatal("re-armed without a digest")
	}
	writeFile(t, root, repo.DigestFile, digestBody(base))
	if got := met(t, r, sel); got[0] {
		t.Fatal("uncommitted digest counted as committed")
	}
	if err := r.Git.CommitPaths(ctx, "digest", repo.DigestFile); err != nil {
		t.Fatal(err)
	}
	if got := met(t, r, sel); !got[0] || !got[1] || got[2] {
		t.Fatalf("after digest commit: %v, want [true true false]", got)
	}
	before := time.Now().UTC()
	if err := r.rearmDigest(ctx, sel); err != nil {
		t.Fatal(err)
	}
	tk, _ := readPlanTask(t, root)
	if tk.Cycles != 1 || tk.CycleSession != "bee-digest-1" || tk.Session != "" ||
		tk.NotBefore.Before(before.Add(23*time.Hour)) {
		t.Fatalf("re-armed task: %+v", tk)
	}
	if got := met(t, r, sel); !got[0] || !got[1] || !got[2] {
		t.Fatalf("after re-arm: %v, want all met", got)
	}
	ok, err := r.complete(sel, "bee-digest-1")
	if err != nil || !ok {
		t.Fatalf("complete = %v %v", ok, err)
	}
	// Idempotent.
	head, _ := r.Git.Head(ctx)
	if err := r.rearmDigest(ctx, sel); err != nil {
		t.Fatal(err)
	}
	if h2, _ := r.Git.Head(ctx); h2 != head {
		t.Fatal("second re-arm committed again")
	}
}

// Any change outside DIGEST.md/HIVE_TASKS.md blocks completion and the re-arm;
// reverting it (net diff) clears the block.
func TestDigestWriteSetEnforced(t *testing.T) {
	r, sel, base, ctx := digestFixture(t)
	root := r.Repo.Root
	orig, _ := os.ReadFile(filepath.Join(root, repo.AgentsFile))
	writeFile(t, root, repo.DigestFile, digestBody(base))
	writeFile(t, root, repo.AgentsFile, "tampered\n")
	if err := r.Git.CommitPaths(ctx, "digest + stray", repo.DigestFile, repo.AgentsFile); err != nil {
		t.Fatal(err)
	}
	items, err := r.digestChecklist(ctx, sel)
	if err != nil {
		t.Fatal(err)
	}
	if items[1].met || !strings.Contains(items[1].label, repo.AgentsFile) {
		t.Fatalf("write-set item: %+v", items[1])
	}
	if err := r.rearmDigest(ctx, sel); err != nil {
		t.Fatal(err)
	}
	if tk, _ := readPlanTask(t, root); tk.Cycles != 0 {
		t.Fatal("re-armed despite a write-set violation")
	}
	writeFile(t, root, repo.AgentsFile, string(orig))
	if err := r.Git.CommitPaths(ctx, "revert stray", repo.AgentsFile); err != nil {
		t.Fatal(err)
	}
	if got := met(t, r, sel); !got[1] {
		t.Fatal("reverted change still blocks")
	}
}

// The stamp base must ratchet: a digest that keeps the previous base, or names a
// commit outside history, is not accepted.
func TestDigestBaseMustAdvance(t *testing.T) {
	r, sel, base, ctx := digestFixture(t)
	root := r.Repo.Root
	writeFile(t, root, repo.DigestFile, digestBody("0123456789abcdef0123456789abcdef01234567"))
	if err := r.Git.CommitPaths(ctx, "bogus base", repo.DigestFile); err != nil {
		t.Fatal(err)
	}
	if got := met(t, r, sel); got[0] {
		t.Fatal("base outside history accepted")
	}
	// Publish a digest at base to main, then start a new pass from there that
	// rewrites it without advancing the base.
	writeFile(t, root, repo.DigestFile, digestBody(base))
	if err := r.Git.CommitPaths(ctx, "digest at base", repo.DigestFile); err != nil {
		t.Fatal(err)
	}
	head, _ := r.Git.Head(ctx)
	r.BaseMain = head
	writeFile(t, root, repo.DigestFile, digestBody(base)+digestItem("hive:more"))
	if err := r.Git.CommitPaths(ctx, "same base", repo.DigestFile); err != nil {
		t.Fatal(err)
	}
	items, _ := r.digestChecklist(ctx, sel)
	if items[0].met || !strings.Contains(items[0].label, "not advanced") {
		t.Fatalf("stale base accepted: %+v", items[0])
	}
}
