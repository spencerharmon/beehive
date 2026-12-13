package web

import (
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spencerharmon/beehive/internal/digest"
	"github.com/spencerharmon/beehive/internal/repo"
)

func gitIn(t *testing.T, root string, args ...string) string {
	t.Helper()
	c := exec.Command("git", args...)
	c.Dir = root
	out, err := c.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// digestSetup commits the setup hive plus a DIGEST.md with two pending items and
// one acked item.
func digestSetup(t *testing.T) (*Server, string) {
	t.Helper()
	s, root := setup(t)
	gitIn(t, root, "add", "-A")
	gitIn(t, root, "commit", "-qm", "seed")
	base := gitIn(t, root, "rev-parse", "HEAD")
	body := "<!-- Beehive-Digest: base=" + base + " generated=2026-12-12T06:00:00Z -->\n# Hive digest\n\nOverall **quiet**.\n\n" +
		"## alpha\nAlpha moved.\n\n" +
		"- shipped t3 <!-- digest-item id=alpha:t3 refs=t3 -->\n" +
		"- t2 needs a human <!-- digest-item id=alpha:t2 refs=t2 -->\n" +
		"- old news <!-- digest-item id=alpha:old ack=2026-12-11T00:00:00Z -->\n"
	if err := os.WriteFile(filepath.Join(root, repo.DigestFile), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	gitIn(t, root, "add", repo.DigestFile)
	gitIn(t, root, "commit", "-qm", "digest")
	return s, root
}

func TestDigestPageEmpty(t *testing.T) {
	s, _ := setup(t)
	w := get(t, s, "/digest")
	if w.Code != 200 || !strings.Contains(w.Body.String(), "No digest yet") {
		t.Fatalf("code %d body %s", w.Code, w.Body.String())
	}
	// init seeded the digest task due a day out, so the page names the next pass.
	if !strings.Contains(w.Body.String(), "Next digest pass:") {
		t.Fatal("next digest time missing")
	}
	if !strings.Contains(w.Body.String(), `href="/digest" aria-current="page"`) {
		t.Fatal("nav link not marked current")
	}
}

func TestDigestPageRenders(t *testing.T) {
	s, _ := digestSetup(t)
	body := get(t, s, "/digest").Body.String()
	for _, want := range []string{
		"<strong>quiet</strong>", "<h2>alpha</h2>", "Alpha moved.",
		`name="id" value="alpha:t3"`, `name="id" value="alpha:t2"`,
		"acknowledged 2026-12-11T00:00:00Z", "2 unacknowledged", "Acknowledge selected",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("missing %q", want)
		}
	}
	if strings.Contains(body, `value="alpha:old"`) || strings.Contains(body, "<!-- digest-item") {
		t.Errorf("acked item offered again, or raw metadata leaked:\n%s", body)
	}
}

func TestDigestAck(t *testing.T) {
	s, root := digestSetup(t)
	before := gitIn(t, root, "rev-list", "--count", "HEAD")
	w := postForm(t, s, "/digest/ack", url.Values{"id": {"alpha:t3", "alpha:old"}})
	if w.Code != 303 || w.Header().Get("Location") != "/digest" {
		t.Fatalf("code %d %s", w.Code, w.Body.String())
	}
	b, _ := os.ReadFile(filepath.Join(root, repo.DigestFile))
	d, err := digest.Parse(string(b))
	if err != nil {
		t.Fatal(err)
	}
	acked := map[string]bool{}
	for _, it := range d.Items {
		acked[it.ID] = it.Acked()
	}
	if !acked["alpha:t3"] || acked["alpha:t2"] || !acked["alpha:old"] {
		t.Fatalf("acks: %v", acked)
	}
	if !strings.Contains(string(b), "id=alpha:old ack=2026-12-11T00:00:00Z -->") {
		t.Fatal("existing ack rewritten")
	}
	// Exactly one deterministic commit touching only DIGEST.md.
	if after := gitIn(t, root, "rev-list", "--count", "HEAD"); after == before {
		t.Fatal("no commit")
	}
	if files := gitIn(t, root, "show", "--name-only", "--format=", "HEAD"); files != repo.DigestFile {
		t.Fatalf("ack commit touched %q", files)
	}
	if msg := gitIn(t, root, "log", "-1", "--format=%s"); msg != "digest: acknowledge 1 item(s)" {
		t.Fatalf("message %q", msg)
	}
	if st := gitIn(t, root, "status", "--porcelain", "--", repo.DigestFile); st != "" {
		t.Fatalf("dirty after ack: %s", st)
	}
	// Re-acking is a no-op: no new commit.
	head := gitIn(t, root, "rev-parse", "HEAD")
	if w := postForm(t, s, "/digest/ack", url.Values{"id": {"alpha:t3"}}); w.Code != 303 {
		t.Fatalf("re-ack code %d", w.Code)
	}
	if gitIn(t, root, "rev-parse", "HEAD") != head {
		t.Fatal("re-ack committed")
	}
}

func TestDigestAckRejects(t *testing.T) {
	s, root := digestSetup(t)
	head := gitIn(t, root, "rev-parse", "HEAD")
	if w := postForm(t, s, "/digest/ack", url.Values{}); w.Code != 400 {
		t.Fatalf("empty ack code %d", w.Code)
	}
	w := postForm(t, s, "/digest/ack", url.Values{"id": {"alpha:t3", "gone"}})
	if w.Code != 409 || !strings.Contains(w.Body.String(), "gone") {
		t.Fatalf("unknown id: code %d %s", w.Code, w.Body.String())
	}
	b, _ := os.ReadFile(filepath.Join(root, repo.DigestFile))
	if strings.Contains(string(b), "id=alpha:t3 refs=t3 ack=") || gitIn(t, root, "rev-parse", "HEAD") != head {
		t.Fatal("partial ack applied on a rejected request")
	}
}
