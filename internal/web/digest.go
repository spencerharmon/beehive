package web

import (
	"context"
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

// The digest page is a briefing, not a log (docs/digest.md): the DIGEST
// honeybee writes the narrative and classifies each item; beehived grounds it,
// resolving every task id and commit against the live hive into status pills,
// plan rows, change docs, NEEDS-HUMAN reasons and resolve actions. The agent
// never writes a URL, and the operator always sees the CURRENT status next to
// what the digest said.

// digestTaskView is one task reference, resolved against its live PLAN.md.
type digestTaskView struct {
	ID            string
	Found         bool
	Status        string
	StatusClass   string
	Desc          string
	PlanHref      string
	DocHref       string
	SessionHref   string
	Running       bool
	HumanReason   template.HTML
	HumanGist     string // first sentence of the reason, for the collapsed ask
	CategoryClass string
	CategoryLabel string
	ResolveHref   string
}

type digestCommitView struct {
	Short, Href, Subject string
}

// digestCardView is one rendered digest item.
type digestCardView struct {
	ID        string
	Kind      string
	KindLabel string
	Sub       string
	SubHref   string
	Title     string
	BodyHTML  template.HTML
	Tasks     []digestTaskView
	Commits   []digestCommitView
	Acked     bool
	AckAgo    string
	// Resolved: every referenced task now sits in a different phase than the
	// item's kind implies (e.g. a needs-you task that is no longer NEEDS-HUMAN),
	// so the card is flagged as possibly stale since the digest was written.
	Resolved bool
}

// HasRefs reports whether any task needs a reference row (NEEDS-HUMAN tasks
// are shown in their ask block instead).
func (c digestCardView) HasRefs() bool {
	for _, t := range c.Tasks {
		if t.ResolveHref == "" {
			return true
		}
	}
	return false
}

// digestLaneView groups the cards of one kind, most urgent lane first.
type digestLaneView struct {
	Kind, Label, Blurb string
	Cards              []digestCardView
}

// digestSubView is one submodule's summary for the sidebar.
type digestSubView struct {
	Name, Href string
	Summary    template.HTML
	Counts     []digestCount
}

type digestCount struct {
	Kind, Label string
	N           int
}

var laneBlurb = map[string]string{
	"needs-you": "Waiting on your input. Nothing downstream moves until these are answered.",
	"blocked":   "Stuck on something other than you: a dependency, a failing check, an outside system.",
	"shipped":   "Landed and verified since the last digest.",
	"review":    "Implemented and waiting for an independent review.",
	"progress":  "Actively being worked.",
	"intent":    "Changes to what the hive is aiming for (ROI edits, new targets).",
	"note":      "Worth knowing; no action implied.",
}

// digestGet renders the briefing.
func (s *Server) digestGet(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	now := time.Now()
	data := map[string]interface{}{"Title": pageTitle("digest"), "Nav": "digest", "Wide": true}
	if due, ok := s.digestDue(now); ok {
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

	plans := map[string]*Plan{}
	planFor := func(sub string) *Plan {
		if p, ok := plans[sub]; ok {
			return p
		}
		var out *Plan
		if sm, err := s.submodule(sub); err == nil {
			if p, err := s.planViewData(ctx, sm); err == nil {
				out = &p
			}
		}
		plans[sub] = out
		return out
	}

	lanes := map[string]*digestLaneView{}
	var seen []digestCardView
	subCounts := map[string]map[string]int{}
	pending := 0
	for _, it := range d.Items {
		c := s.digestCard(ctx, it, planFor, now)
		if c.Acked {
			seen = append(seen, c)
			continue
		}
		pending++
		l := lanes[c.Kind]
		if l == nil {
			l = &digestLaneView{Kind: c.Kind, Label: digest.KindLabel(c.Kind), Blurb: laneBlurb[c.Kind]}
			lanes[c.Kind] = l
		}
		l.Cards = append(l.Cards, c)
		if subCounts[c.Sub] == nil {
			subCounts[c.Sub] = map[string]int{}
		}
		subCounts[c.Sub][c.Kind]++
	}
	var laneList []digestLaneView
	var tiles []digestCount
	for _, k := range digest.Kinds {
		n := 0
		if l := lanes[k]; l != nil {
			laneList = append(laneList, *l)
			n = len(l.Cards)
		}
		tiles = append(tiles, digestCount{Kind: k, Label: digest.KindLabel(k), N: n})
	}

	var subs []digestSubView
	for _, sec := range d.Sections() {
		if sec.Title == "" {
			continue
		}
		v := digestSubView{Name: sec.Title, Summary: renderMarkdown(sec.Body), Href: s.digestSubHref(sec.Title)}
		for _, k := range digest.Kinds {
			if n := subCounts[sec.Title][k]; n > 0 {
				v.Counts = append(v.Counts, digestCount{Kind: k, Label: digest.KindLabel(k), N: n})
			}
		}
		subs = append(subs, v)
	}

	data["Headline"] = renderMarkdown(d.Intro())
	data["Base"] = d.Base
	data["BaseShort"] = shortSHA(d.Base)
	if when, err := s.git.Run(ctx, "show", "-s", "--format=%cI", d.Base); err == nil {
		if t, err := time.Parse(time.RFC3339, strings.TrimSpace(when)); err == nil {
			data["Through"] = t.Local().Format("Mon Jan 2, 15:04")
		}
	}
	if !d.Generated.IsZero() {
		data["Generated"] = d.Generated.Local().Format("Mon Jan 2, 15:04")
		data["GeneratedAgo"] = humanAgo(now.Sub(d.Generated)) + " ago"
	}
	data["Tiles"] = tiles
	data["Lanes"] = laneList
	data["Seen"] = seen
	data["Subs"] = subs
	data["Pending"] = pending
	s.render(w, "digest.html", data)
}

// digestCard resolves one item into a card.
func (s *Server) digestCard(ctx context.Context, it digest.Item, planFor func(string) *Plan, now time.Time) digestCardView {
	c := digestCardView{
		ID: it.ID, Kind: it.Kind, KindLabel: digest.KindLabel(it.Kind), Sub: it.Sub,
		SubHref: s.digestSubHref(it.Sub), Title: it.Title, Acked: it.Acked(),
	}
	if c.Title == "" {
		c.Title = it.Text
	} else {
		c.BodyHTML = renderMarkdown(it.Body)
	}
	if it.Acked() {
		c.AckAgo = humanAgo(now.Sub(it.Ack)) + " ago"
	}
	var p *Plan
	if it.Sub != "" && it.Sub != repo.HiveScope {
		p = planFor(it.Sub)
	}
	moved := 0
	for _, id := range it.Tasks {
		tv := digestTaskView{ID: id}
		if p != nil {
			for _, pi := range p.Items {
				if pi.ID != id {
					continue
				}
				tv.Found = true
				tv.Status = pi.Status
				tv.StatusClass = pi.StatusClass()
				tv.Desc = pi.Desc
				tv.PlanHref = "/submodule/" + it.Sub + "/plan#task-" + id
				tv.DocHref = pi.DocHref
				tv.Running = pi.Running
				tv.SessionHref = pi.SessionHref
				if pi.Status == string(plan.NeedsHuman) {
					tv.HumanReason = pi.HumanReasonHTML()
					tv.HumanGist = humanGist(pi.HumanReason)
					tv.CategoryClass = pi.CategoryClass()
					tv.CategoryLabel = pi.CategoryLabel()
					tv.ResolveHref = "/human/" + it.Sub + "/" + id
				}
				if !kindMatchesStatus(it.Kind, pi.Status) {
					moved++
				}
				break
			}
		}
		c.Tasks = append(c.Tasks, tv)
	}
	c.Resolved = len(it.Tasks) > 0 && moved == len(it.Tasks)
	for _, sha := range it.Commits {
		cv := digestCommitView{Short: shortSHA(sha)}
		if safeSHA(sha) {
			if subj, err := s.git.Run(ctx, "show", "-s", "--format=%s", sha); err == nil {
				cv.Subject = strings.TrimSpace(subj)
				if c.SubHref != "" {
					cv.Href = "/submodule/" + it.Sub + "/commit/" + sha
				}
			}
		}
		c.Commits = append(c.Commits, cv)
	}
	return c
}

// kindMatchesStatus reports whether a task's live status is still what the
// item's kind describes; when no referenced task matches any more, the card is
// flagged as having moved on since the digest was written.
func kindMatchesStatus(kind, status string) bool {
	switch kind {
	case "needs-you":
		return status == string(plan.NeedsHuman)
	case "review":
		return status == string(plan.NeedsReview) || status == string(plan.NeedsArb)
	case "shipped":
		return status == string(plan.Done)
	case "progress", "blocked":
		return status == string(plan.TODO) || status == string(plan.NeedsReview) || status == string(plan.NeedsArb)
	default:
		return true
	}
}

// humanGist reduces a NEEDS-HUMAN reason (often a full runbook) to its first
// sentence so the briefing shows the ask at a glance; the full reason stays one
// click away. Leading "Summary:" labels and markdown emphasis are dropped.
func humanGist(reason string) string {
	t := strings.Join(strings.Fields(reason), " ")
	t = strings.TrimSpace(strings.TrimPrefix(t, "Summary:"))
	t = strings.NewReplacer("**", "", "`", "").Replace(t)
	const max = 240
	for i := 0; i+1 < len(t); i++ {
		if (t[i] == '.' || t[i] == ';') && t[i+1] == ' ' && i >= 20 {
			return t[:i+1]
		}
		if i >= max {
			cut := strings.LastIndex(t[:max], " ")
			if cut < 40 {
				cut = max
			}
			return t[:cut] + "…"
		}
	}
	return t
}

func (s *Server) digestSubHref(sub string) string {
	if sub == "" || sub == repo.HiveScope {
		return ""
	}
	if _, err := s.submodule(sub); err != nil {
		return ""
	}
	return "/submodule/" + sub + "/plan"
}

func shortSHA(sha string) string {
	if len(sha) > 8 {
		return sha[:8]
	}
	return sha
}

// digestDue describes when the HIVE_TASKS.md digest task is next selectable.
func (s *Server) digestDue(now time.Time) (string, bool) {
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
	if t.NotBefore.IsZero() || !t.NotBefore.After(now) {
		return "due now", true
	}
	return "in " + humanAgo(t.NotBefore.Sub(now)) + " (" + t.NotBefore.Local().Format("Mon 15:04") + ")", true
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
