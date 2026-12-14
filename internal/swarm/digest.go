package swarm

import (
	"context"
	"fmt"
	"os"
	"sort"
	"strings"

	"github.com/spencerharmon/beehive/internal/digest"
	"github.com/spencerharmon/beehive/internal/plan"
	"github.com/spencerharmon/beehive/internal/repo"
	selectt "github.com/spencerharmon/beehive/internal/select"
)

// digestWriteSet is everything a DIGEST pass may change. The runner enforces it
// (digestChecklist); the prompt only states it.
var digestWriteSet = map[string]bool{repo.DigestFile: true, repo.HiveTasksFile: true}

// digestPreamble is the Context block for a DIGEST pass: where it works, what it
// may write, and the commit range it must summarize. base is the hive main the
// pass branched from (Runner.BaseMain); the agent reads the previous digest's
// stamp itself (the file may not exist yet on a first run).
func digestPreamble(session, base string) string {
	if base == "" {
		base = "HEAD"
	}
	return fmt.Sprintf(
		"# Context\nYou are working from the beehive repo root (cwd) on a DIGEST pass (session %[1]s).\n"+
			"You may write ONLY %[2]s (and, if you must, %[3]s); the runner rejects any other change and re-arms "+
			"the %[3]s digest task itself — never edit its stamps. Summarize hive history in the range "+
			"<previous %[2]s stamp base>..%[4]s (the whole history only when there is no previous digest). "+
			"Stamp the new digest's base as %[4]s.\n"+
			"Act autonomously: do not ask for confirmation; write and commit %[2]s.\n\n",
		session, repo.DigestFile, repo.HiveTasksFile, base)
}

// mainRef is the freshest known published main for this pass's comparisons.
func (r *Runner) mainRef() string {
	if r.Remote != "" {
		return r.Remote + "/main"
	}
	return "main"
}

// digestNetChanges lists the hive-root-relative paths this pass's branch changes
// relative to published main: the diff from their merge base to HEAD, so main's
// own history merged in by claim/heartbeat syncs is excluded and a change the
// agent made and then reverted nets to nothing.
func (r *Runner) digestNetChanges(ctx context.Context) ([]string, error) {
	mb, err := r.Git.Run(ctx, "merge-base", r.mainRef(), "HEAD")
	if err != nil {
		return nil, fmt.Errorf("merge-base %s HEAD: %w", r.mainRef(), err)
	}
	out, err := r.Git.Run(ctx, "diff", "--name-only", strings.TrimSpace(mb), "HEAD")
	if err != nil {
		return nil, err
	}
	var paths []string
	for _, ln := range strings.Split(strings.TrimSpace(out), "\n") {
		if ln = strings.TrimSpace(ln); ln != "" {
			paths = append(paths, ln)
		}
	}
	return paths, nil
}

// digestCommitted reports whether HEAD carries a valid, freshly rewritten
// DIGEST.md: it parses, its working-tree copy is committed, and its stamp base
// is a commit in HEAD's history that differs from the base of the digest the
// pass started from (the ratchet advanced). The returned string explains an
// unmet result.
func (r *Runner) digestCommitted(ctx context.Context) (bool, string) {
	body, err := r.Git.Show(ctx, "HEAD", repo.DigestFile)
	if err != nil {
		return false, "DIGEST.md is not committed on this branch yet"
	}
	d, err := digest.Parse(body)
	if err != nil {
		return false, err.Error()
	}
	if st, _ := r.Git.Run(ctx, "status", "--porcelain", "--", repo.DigestFile); strings.TrimSpace(st) != "" {
		return false, "DIGEST.md has uncommitted changes; commit them"
	}
	if _, err := r.Git.Run(ctx, "merge-base", "--is-ancestor", d.Base, "HEAD"); err != nil {
		return false, fmt.Sprintf("stamp base %s is not a commit in this branch's history", d.Base)
	}
	hasCommit := func(sha string) bool {
		_, err := r.Git.Run(ctx, "cat-file", "-e", sha+"^{commit}")
		return err == nil
	}
	if errs := digest.Check(d, digest.HiveResolver(r.Repo.Root, hasCommit)); len(errs) > 0 {
		msgs := make([]string, 0, len(errs))
		for _, e := range errs {
			msgs = append(msgs, e.Error())
		}
		return false, "run `beehive digest verify` and fix: " + strings.Join(msgs, "; ")
	}
	if r.BaseMain != "" {
		if prev, err := r.Git.Show(ctx, r.BaseMain, repo.DigestFile); err == nil {
			if pd, perr := digest.Parse(prev); perr == nil && pd.Base == d.Base {
				return false, fmt.Sprintf("stamp base %s was not advanced from the previous digest", d.Base)
			}
		}
	}
	return true, ""
}

// digestOutsideWriteSet returns the changed paths a DIGEST pass may not touch.
func (r *Runner) digestOutsideWriteSet(ctx context.Context) ([]string, error) {
	paths, err := r.digestNetChanges(ctx)
	if err != nil {
		return nil, err
	}
	var bad []string
	for _, p := range paths {
		if !digestWriteSet[p] {
			bad = append(bad, p)
		}
	}
	sort.Strings(bad)
	return bad, nil
}

// digestRearmed reports whether the committed HIVE_TASKS.md digest task records
// a cycle completed by this session.
func (r *Runner) digestRearmed(ctx context.Context) (bool, error) {
	body, err := r.Git.Show(ctx, "HEAD", repo.HiveTasksFile)
	if err != nil {
		return false, nil
	}
	p, err := plan.Parse(body)
	if err != nil {
		return false, err
	}
	t := p.Find(selectt.DigestTaskID)
	return t != nil && t.CycleSession == r.Session && r.Session != "", nil
}

// digestChecklist is the DIGEST pass completion predicate: a valid DIGEST.md
// rewrite is committed, nothing outside the write set changed, and the runner
// re-armed the digest task for its next cycle.
func (r *Runner) digestChecklist(ctx context.Context, sel *selectt.Selection) ([]completionItem, error) {
	ok, why := r.digestCommitted(ctx)
	label := "DIGEST.md rewritten, valid, committed, stamp base advanced"
	if !ok {
		label += " — UNMET: " + why
	}
	bad, err := r.digestOutsideWriteSet(ctx)
	if err != nil {
		return nil, err
	}
	wlabel := "only DIGEST.md / HIVE_TASKS.md changed"
	if len(bad) > 0 {
		wlabel += " — UNMET: revert your changes to " + strings.Join(bad, ", ") +
			" (restore them from main and commit); a digest pass writes nothing else"
	}
	rearmed, err := r.digestRearmed(ctx)
	if err != nil {
		return nil, err
	}
	return []completionItem{
		{label, ok},
		{wlabel, len(bad) == 0},
		{"digest task re-armed for its next cycle (runner-owned)", rearmed},
	}, nil
}

// rearmDigest completes the digest task's cycle in HIVE_TASKS.md once the
// agent's work is acceptable (valid DIGEST.md committed, write set respected):
// the same plan.CompleteCycle a recurring PLAN task uses, so not_before moves to
// last cycle + recurrence. Idempotent: a no-op once this session re-armed it or
// while the work is not yet acceptable. The commit is local; finish() publishes
// it with the digest.
func (r *Runner) rearmDigest(ctx context.Context, sel *selectt.Selection) error {
	if done, err := r.digestRearmed(ctx); err != nil || done {
		return err
	}
	if ok, _ := r.digestCommitted(ctx); !ok {
		return nil
	}
	if bad, err := r.digestOutsideWriteSet(ctx); err != nil || len(bad) > 0 {
		return err
	}
	unlock, err := r.Git.LockWorktree(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	path := sel.Submodule.PlanPath()
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	p, err := plan.Parse(string(b))
	if err != nil {
		return err
	}
	t := p.Find(selectt.DigestTaskID)
	if t == nil {
		return fmt.Errorf("%s has no %s task", repo.HiveTasksFile, selectt.DigestTaskID)
	}
	if err := t.CompleteCycle(r.Session, r.now()); err != nil {
		return err
	}
	if err := plan.WriteFile(path, p); err != nil {
		return err
	}
	return r.Git.CommitPaths(ctx,
		fmt.Sprintf("plan: digest cycle %d\n\nBeehive: %s plan", t.Cycles, selectt.DigestTaskID),
		repo.HiveTasksFile)
}
