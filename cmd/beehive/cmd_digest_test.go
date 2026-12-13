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
	stamp := "<!-- Beehive-Digest: base=" + strings.TrimSpace(string(head)) + " -->\n# Hive digest\n"
	write(stamp + "- a <!-- digest-item id=x:a -->\n- b <!-- digest-item id=x:b ack=2026-12-12T00:00:00Z -->\n")
	out, err := verify()
	if err != nil || !strings.Contains(out, "items=2 pending=1") {
		t.Fatalf("valid digest: %q %v", out, err)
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
