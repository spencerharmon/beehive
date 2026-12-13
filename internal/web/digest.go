package web

import (
	"errors"
	"fmt"
	"html/template"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/spencerharmon/beehive/internal/digest"
	"github.com/spencerharmon/beehive/internal/fsatomic"
	"github.com/spencerharmon/beehive/internal/git"
	"github.com/spencerharmon/beehive/internal/plan"
	"github.com/spencerharmon/beehive/internal/repo"
)

// digestItemView is one rendered DIGEST.md item.
type digestItemView struct {
	ID       string
	TextHTML template.HTML
	Refs     string
	Acked    bool
	Ack      string
}

// digestSectionView is one rendered DIGEST.md heading.
type digestSectionView struct {
	Title    string
	BodyHTML template.HTML
	Items    []digestItemView
}

// digestGet renders the hive-root DIGEST.md (docs/digest.md): per-section
// summaries plus one checkbox per unacknowledged item for bulk acknowledgement.
func (s *Server) digestGet(w http.ResponseWriter, r *http.Request) {
	data := map[string]interface{}{"Title": pageTitle("digest"), "Nav": "digest"}
	if due, ok := s.digestDue(); ok {
		data["Due"] = due
	}
	b, err := os.ReadFile(filepath.Join(s.repo.Root, repo.DigestFile))
	switch {
	case os.IsNotExist(err):
		s.render(w, "digest.html", data)
		return
	case err != nil:
		http.Error(w, err.Error(), 500)
		return
	}
	data["Exists"] = true
	d, perr := digest.Parse(string(b))
	if perr != nil {
		data["ParseError"] = perr.Error()
		data["Raw"] = renderMarkdown(string(b))
		s.render(w, "digest.html", data)
		return
	}
	var secs []digestSectionView
	for _, sec := range d.Sections() {
		v := digestSectionView{Title: sec.Title, BodyHTML: renderMarkdown(sec.Body)}
		for _, it := range sec.Items {
			iv := digestItemView{ID: it.ID, TextHTML: renderMarkdown(it.Text), Refs: strings.Join(it.Refs, ", "), Acked: it.Acked()}
			if it.Acked() {
				iv.Ack = it.Ack.UTC().Format(time.RFC3339)
			}
			v.Items = append(v.Items, iv)
		}
		secs = append(secs, v)
	}
	data["Base"] = d.Base
	if !d.Generated.IsZero() {
		data["Generated"] = d.Generated.UTC().Format(time.RFC3339)
	}
	data["Sections"] = secs
	data["Pending"] = len(d.Pending())
	s.render(w, "digest.html", data)
}

// digestDue reports when the HIVE_TASKS.md digest task is next selectable.
func (s *Server) digestDue() (string, bool) {
	b, err := os.ReadFile(filepath.Join(s.repo.Root, repo.HiveTasksFile))
	if err != nil {
		return "", false
	}
	p, err := plan.Parse(string(b))
	if err != nil {
		return "", false
	}
	t := p.Find("digest")
	if t == nil {
		return "", false
	}
	if t.NotBefore.IsZero() || !t.NotBefore.After(time.Now()) {
		return "now", true
	}
	return t.NotBefore.UTC().Format(time.RFC3339), true
}

// digestAck deterministically records the operator's acknowledgement of the
// checked items: under gitMu it syncs main, stamps ack=<now> on each listed item
// in DIGEST.md (already-acked items untouched), and commits+publishes exactly that
// file through the crash-safe primary path. No agent is involved; the next DIGEST
// pass acts on the acks. An id absent from the current digest (a stale page after
// a digest rewrite) rejects the whole request with 409 and changes nothing.
func (s *Server) digestAck(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, err.Error(), 400)
		return
	}
	ids := r.Form["id"]
	if len(ids) == 0 {
		http.Error(w, "select at least one item to acknowledge", 400)
		return
	}
	ctx := r.Context()
	s.gitMu.Lock()
	defer s.gitMu.Unlock()
	remote, err := s.git.Remote(ctx)
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	if err := s.git.SyncMainFromRemote(ctx, remote); err != nil {
		http.Error(w, "sync main: "+err.Error(), 500)
		return
	}
	path := filepath.Join(s.repo.Root, repo.DigestFile)
	b, err := os.ReadFile(path)
	if err != nil {
		http.Error(w, err.Error(), 404)
		return
	}
	d, err := digest.Parse(string(b))
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	n, err := d.Ack(ids, time.Now())
	var unknown *digest.UnknownIDError
	if errors.As(err, &unknown) {
		http.Error(w, err.Error()+" (the digest changed since this page loaded; reload it)", 409)
		return
	}
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	if n > 0 {
		if err := fsatomic.WriteFile(path, []byte(d.String()), 0o644); err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		sorted := append([]string(nil), ids...)
		sort.Strings(sorted)
		msg := fmt.Sprintf("digest: acknowledge %d item(s)\n\n%s", n, strings.Join(sorted, "\n"))
		if err := s.git.CommitAndPublishPrimary(ctx, remote, msg, repo.DigestFile); err != nil && !errors.Is(err, git.ErrNothing) {
			http.Error(w, "publish: "+err.Error(), 500)
			return
		}
	}
	http.Redirect(w, r, "/digest", http.StatusSeeOther)
}
