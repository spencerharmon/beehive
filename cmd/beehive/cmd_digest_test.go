package main

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spencerharmon/beehive/internal/repo"
)

// `beehive digest verify` (the digest task's Check) passes a well-formed digest
// whose base is a real commit, and fails a missing file, a malformed item, or a
// base that is not a commit.
func TestDigestVerify(t *testing.T) {
	root := t.TempDir()
	for _, a := range [][]string{{"init", "-q", "-b", "main"}, {"config", "user.email", "t@t"}, {"config", "user.name", "t"}} {
		c := exec.Command("git", a...)
		c.Dir = root
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
	}
	if err := repo.Init(root); err != nil {
		t.Fatal(err)
	}
	c := exec.Command("git", "commit", "-qm", "seed", "--allow-empty")
	c.Dir = root
	if out, err := c.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	c = exec.Command("git", "rev-parse", "HEAD")
	c.Dir = root
	head, _ := c.Output()
	wd, _ := os.Getwd()
	if err := os.Chdir(root); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(wd) })
	verify := func() (string, error) {
		cmd := digestCmd()
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		cmd.SetArgs([]string{"verify"})
		err := cmd.ExecuteContext(context.Background())
		return out.String(), err
	}
	write := func(body string) {
		if err := os.WriteFile(filepath.Join(root, repo.DigestFile), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := verify(); err == nil {
		t.Fatal("missing DIGEST.md passed")
	}
	stamp := "<!-- Beehive-Digest: base=" + strings.TrimSpace(string(head)) + " generated=2026-12-12T00:00:00Z -->\n# Hive digest\n\n" +
		"Nothing landed today; the hive only seeded its task list, so there is nothing for the operator to act on.\n\n## hive\n"
	good := "- **Digest scheduled** — HIVE_TASKS.md now runs this digest every day, so the summary refreshes without anyone starting it. <!-- digest-item id=hive:a kind=note sub=hive commits=" + strings.TrimSpace(string(head))[:12] + " -->\n"
	write(stamp + good)
	out, err := verify()
	if err != nil || !strings.Contains(out, "items=1 pending=1") {
		t.Fatalf("valid digest: %q %v", out, err)
	}
	// Quality floor: a thin, unclassified item fails verify.
	write(stamp + "- b <!-- digest-item id=x:b -->\n")
	if out, err := verify(); err == nil || !strings.Contains(out, "kind= is required") || !strings.Contains(out, "bold title") {
		t.Fatalf("thin item: %v\n%s", err, out)
	}
	// Grounding: a task that is not in any PLAN.md fails.
	write(stamp + strings.Replace(good, "sub=hive commits=", "sub=hive tasks=nope commits=", 1) + strings.Replace(strings.Replace(good, "id=hive:a", "id=x:c", 1), "sub=hive", "sub=missing", 1))
	if out, err := verify(); err == nil || !strings.Contains(out, "sub=missing is not a submodule") {
		t.Fatalf("unknown submodule: %v\n%s", err, out)
	}
	write(stamp + "- a <!-- digest-item -->\n")
	if _, err := verify(); err == nil {
		t.Fatal("malformed item passed")
	}
	write("<!-- Beehive-Digest: base=0123456789abcdef0123456789abcdef01234567 -->\n")
	if _, err := verify(); err == nil || !strings.Contains(err.Error(), "not a commit") {
		t.Fatalf("unknown base: %v", err)
	}
}
