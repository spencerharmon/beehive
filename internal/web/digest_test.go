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

// digestSetup commits the setup hive (alpha: t1 TODO, t2 NEEDS-HUMAN, t3 DONE)
// plus a DIGEST.md with three pending items and one acked item.
func digestSetup(t *testing.T) (*Server, string) {
	t.Helper()
	s, root := setup(t)
	gitIn(t, root, "add", "-A")
	gitIn(t, root, "commit", "-qm", "seed")
	base := gitIn(t, root, "rev-parse", "HEAD")
	body := "<!-- Beehive-Digest: base=" + base + " generated=2026-12-12T06:00:00Z -->\n# Hive digest\n\nOverall **quiet**: alpha shipped one task and one needs a decision from you.\n\n" +
		"## alpha\nAlpha moved.\n\n" +
		"- **Thing shipped** — t3 landed and was verified, so the feature is live for users. <!-- digest-item id=alpha:t3 kind=shipped sub=alpha tasks=t3 commits=" + base[:10] + " -->\n" +
		"- **t2 needs you** — The swarm cannot continue t2 without operator input; see the ask below. <!-- digest-item id=alpha:t2 kind=needs-you sub=alpha tasks=t2 -->\n" +
		"- **t3 stuck in review** — Written when t3 was in review; it has since been approved. <!-- digest-item id=alpha:moved kind=review sub=alpha tasks=t3 -->\n" +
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
	body := w.Body.String()
	if w.Code != 200 || !strings.Contains(body, "No digest yet") {
		t.Fatalf("code %d body %s", w.Code, body)
	}
	// init seeded the digest task due a day out, so the page names the next pass.
	if !strings.Contains(body, "Next digest in ") {
		t.Fatal("next digest time missing")
	}
	if !strings.Contains(body, `href="/digest" aria-current="page"`) {
		t.Fatal("nav link not marked current")
	}
}

func TestDigestPageRenders(t *testing.T) {
	s, _ := digestSetup(t)
	body := get(t, s, "/digest").Body.String()
	for _, want := range []string{
		"<strong>quiet</strong>",                      // headline markdown
		`href="#lane-needs-you"`, `id="lane-shipped"`, // tiles + lanes
		`<h3 class="dg-card-title">Thing shipped</h3>`,
		"t3 landed and was verified",
		`class="status status-done"`, `href="/submodule/alpha/plan#task-t3"`, // live status + plan link
		`href="/human/alpha/t2"`, `class="dg-ask-btn"`, `<a href="/submodule/alpha/plan#task-t2"`, // the ask
		`href="/submodule/alpha/commit/`,                            // commit link
		"moved on since",                                            // review item whose task is now DONE
		`<a href="/submodule/alpha/plan">alpha</a>`, "Alpha moved.", // sidebar
		"Seen (1)", `name="id" value="alpha:t3"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("missing %q", want)
		}
	}
	if strings.Contains(body, `value="alpha:old"`) || strings.Contains(body, "<!-- digest-item") {
		t.Error("acked item offered again, or raw metadata leaked")
	}
	// Urgency order: needs-you lane precedes shipped.
	if strings.Index(body, `id="lane-needs-you"`) > strings.Index(body, `id="lane-shipped"`) {
		t.Error("needs-you lane must come first")
	}
	// The intact (non-moved) cards are not flagged.
	shipped := body[strings.Index(body, `id="item-alpha:t3"`):]
	shipped = shipped[:strings.Index(shipped, "</article>")]
	if strings.Contains(shipped, "moved on since") {
		t.Error("shipped card wrongly flagged as moved")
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

func TestHumanGist(t *testing.T) {
	for in, want := range map[string]string{
		"Summary: Ceph alert mail needs the SMTP password. Steps: 1. run agenix": "Ceph alert mail needs the SMTP password.",
		"short":                      "short",
		"rejected 4 times; exceeded": "rejected 4 times; exceeded",
	} {
		if got := humanGist(in); got != want {
			t.Errorf("humanGist(%q) = %q, want %q", in, got, want)
		}
	}
	long := strings.Repeat("word ", 80)
	if got := humanGist(long); len(got) > 245 || !strings.HasSuffix(got, "…") {
		t.Errorf("long gist not truncated: %q", got)
	}
}
