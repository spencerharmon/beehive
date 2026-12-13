package instruct

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/spencerharmon/beehive/internal/plan"
)

func gitInit(t *testing.T, dir string) {
	t.Helper()
	for _, a := range [][]string{{"init", "-q", "-b", "main"}, {"config", "user.email", "t@t"}, {"config", "user.name", "t"}} {
		c := exec.Command("git", a...)
		c.Dir = dir
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", a, err, out)
		}
	}
}

func commitAll(t *testing.T, dir, msg string) {
	t.Helper()
	for _, a := range [][]string{{"add", "-A"}, {"commit", "-q", "-m", msg}} {
		c := exec.Command("git", a...)
		c.Dir = dir
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", a, err, out)
		}
	}
}

// TestInstallThenUpdate covers the lifecycle: Install lays down missing files;
// Update is a no-op when clean; a modified file is left alone without clobber and
// backed-up+replaced with clobber, committing both.
func TestInstallThenUpdate(t *testing.T) {
	root := t.TempDir()
	gitInit(t, root)
	ctx := context.Background()

	created, err := Install(root)
	if err != nil {
		t.Fatal(err)
	}
	if want := len(Files()) + len(Seeds(time.Time{})); len(created) != want {
		t.Fatalf("Install created %v, want all %d managed + seed files", created, want)
	}
	for _, f := range Files() {
		if _, err := os.Stat(filepath.Join(root, f.Name)); err != nil {
			t.Fatalf("%s not installed: %v", f.Name, err)
		}
	}
	// The managed set must include the skills/ directory files, not just the three
	// root docs, and they must land under skills/.
	var skillCount int
	for _, f := range Files() {
		if strings.HasPrefix(f.Name, "skills/") {
			skillCount++
			if _, err := os.Stat(filepath.Join(root, filepath.FromSlash(f.Name))); err != nil {
				t.Fatalf("skill %s not installed under skills/: %v", f.Name, err)
			}
		}
	}
	if skillCount == 0 {
		t.Fatal("managed set has no skills/ files; skills must be individually tracked")
	}
	// Install does not commit (the init caller owns that); track them so a later
	// clobber commit can leave a clean tree.
	commitAll(t, root, "init instructions")

	// Clean tree: Update reports everything up-to-date and writes nothing new.
	res, err := Update(ctx, root, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range res {
		if r.Action != "up-to-date" {
			t.Fatalf("clean file %s: got %q want up-to-date", r.Name, r.Action)
		}
	}

	// Operator customizes HONEYBEE.md.
	hb := filepath.Join(root, "HONEYBEE.md")
	if err := os.WriteFile(hb, []byte("# my custom protocol\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Without clobber and a nil confirm, the modified file is skipped (untouched).
	res, _ = Update(ctx, root, false, nil)
	if a := actionFor(res, "HONEYBEE.md"); a != "skipped" {
		t.Fatalf("modified file without clobber: got %q want skipped", a)
	}
	if b, _ := os.ReadFile(hb); string(b) != "# my custom protocol\n" {
		t.Fatalf("skipped file must be left untouched, got %q", b)
	}

	// With clobber: backup written, file restored to default, both committed.
	res, err = Update(ctx, root, true, nil)
	if err != nil {
		t.Fatal(err)
	}
	r := resultFor(res, "HONEYBEE.md")
	if r.Action != "backed-up" || r.Backup == "" {
		t.Fatalf("clobber: got %+v want backed-up with a backup path", r)
	}
	bak, err := os.ReadFile(filepath.Join(root, r.Backup))
	if err != nil || string(bak) != "# my custom protocol\n" {
		t.Fatalf("backup must preserve the custom content: %v %q", err, bak)
	}
	if b, _ := os.ReadFile(hb); string(b) != prompts_Honeybee() {
		t.Fatalf("file not restored to the default after clobber")
	}
	// The update commit landed and the tree is clean (backup + file committed).
	out, _ := exec.Command("git", "-C", root, "status", "--porcelain").CombinedOutput()
	if strings.TrimSpace(string(out)) != "" {
		t.Fatalf("instruction update left the tree dirty:\n%s", out)
	}
}

func actionFor(res []Result, name string) string { return resultFor(res, name).Action }
func resultFor(res []Result, name string) Result {
	for _, r := range res {
		if r.Name == name {
			return r
		}
	}
	return Result{}
}

// TestStatusOfReportsPerFileDrift locks the per-file drift helper the frontend
// keys off (instruction-update-drift): a byte-identical managed file is Clean, a
// modified one is Modified, an absent one is Missing, and a name that is NOT in the
// managed set (e.g. the site-authored LOCALS.md) returns ok=false so the caller
// shows no drift and never conflates it with a managed file.
func TestStatusOfReportsPerFileDrift(t *testing.T) {
	root := t.TempDir()
	if _, err := Install(root); err != nil {
		t.Fatal(err)
	}

	// Freshly installed => byte-identical to the embedded default => Clean.
	st, ok, err := StatusOf(root, "AGENTS.md")
	if err != nil || !ok || st != Clean {
		t.Fatalf("clean managed file: st=%v ok=%v err=%v, want Clean,true,nil", st, ok, err)
	}

	// Operator edit => Modified (the drift the badge surfaces).
	if err := os.WriteFile(filepath.Join(root, "HONEYBEE.md"), []byte("# custom\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if st, ok, err := StatusOf(root, "HONEYBEE.md"); err != nil || !ok || st != Modified {
		t.Fatalf("modified managed file: st=%v ok=%v err=%v, want Modified,true,nil", st, ok, err)
	}

	// Absent managed file => Missing (still ok=true: it IS a managed file).
	if err := os.Remove(filepath.Join(root, "BOOTSTRAP.md")); err != nil {
		t.Fatal(err)
	}
	if st, ok, err := StatusOf(root, "BOOTSTRAP.md"); err != nil || !ok || st != Missing {
		t.Fatalf("absent managed file: st=%v ok=%v err=%v, want Missing,true,nil", st, ok, err)
	}

	// Not a managed file (site-authored LOCALS.md, never in the set) => ok=false,
	// so the caller (frontend) shows no drift and never checks it.
	if st, ok, err := StatusOf(root, "LOCALS.md"); err != nil || ok {
		t.Fatalf("unmanaged file: st=%v ok=%v err=%v, want _,false,nil", st, ok, err)
	}
}

// prompts_Honeybee returns the default HONEYBEE.md body via the managed set, so
// the test does not import the prompts package directly.
func prompts_Honeybee() string {
	for _, f := range Files() {
		if f.Name == "HONEYBEE.md" {
			return f.Default
		}
	}
	return ""
}

// TestSeedsAreSeedOnce: init seeds HIVE_TASKS.md with a parseable digest task due a
// day later; update recreates it only when missing (due immediately), never
// overwrites a live copy, and it stays out of the managed drift Scan.
func TestSeedsAreSeedOnce(t *testing.T) {
	root := t.TempDir()
	gitInit(t, root)
	ctx := context.Background()
	if _, err := Install(root); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "HIVE_TASKS.md")
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	p, err := plan.Parse(string(b))
	if err != nil {
		t.Fatalf("seed does not parse: %v\n%s", err, b)
	}
	d := p.Find("digest")
	if d == nil || d.Recurrence != 24*time.Hour || d.Check() != "beehive digest verify" ||
		!d.NotBefore.After(time.Now().Add(23*time.Hour)) {
		t.Fatalf("seeded digest task: %+v", d)
	}
	scan, err := Scan(root)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := scan["HIVE_TASKS.md"]; ok {
		t.Fatal("seed must not be in the managed drift scan")
	}
	// A live (runner-rewritten) copy survives update, even with clobber.
	live := strings.Replace(string(b), "attempts=0", "attempts=0 cycles=0", 1) + "\n"
	if err := os.WriteFile(path, []byte(live), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Update(ctx, root, true, nil); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(path); string(got) != live {
		t.Fatal("update overwrote live HIVE_TASKS.md")
	}
	// Missing: update re-seeds it due immediately and commits it.
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	res, err := Update(ctx, root, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	seeded := false
	for _, r := range res {
		seeded = seeded || (r.Name == "HIVE_TASKS.md" && r.Action == "seeded")
	}
	b, _ = os.ReadFile(path)
	p, err = plan.Parse(string(b))
	if !seeded || err != nil || !p.Find("digest").NotBefore.IsZero() {
		t.Fatalf("re-seed: seeded=%v err=%v\n%s", seeded, err, b)
	}
}
