// Command honeybee runs one autonomous agent on one task: deterministic
// selection, commit-race claim, then an opencode session turn loop with
// per-turn completion checks, heartbeats, and turn/wall-clock caps.
package main

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/spencerharmon/beehive/internal/checkpolicy"
	"github.com/spencerharmon/beehive/internal/claim"
	"github.com/spencerharmon/beehive/internal/config"
	"github.com/spencerharmon/beehive/internal/git"
	"github.com/spencerharmon/beehive/internal/instruct"
	"github.com/spencerharmon/beehive/internal/links"
	"github.com/spencerharmon/beehive/internal/repo"
	"github.com/spencerharmon/beehive/internal/secrets"
	selectt "github.com/spencerharmon/beehive/internal/select"
	"github.com/spencerharmon/beehive/internal/swarm"
	"github.com/spencerharmon/beehive/internal/version"
	"github.com/spencerharmon/beehive/prompts"
)

// preClaimJitter bounds the randomized pre-claim sleep (duplicate-dispatch-
// selection-guard item 3): small enough to be inert against a bee's overall
// budget, large enough to meaningfully de-sync concurrent selectors dispatched
// on the same schedule (e.g. a scheduler firing several honeybees at once).
const preClaimJitter = 3 * time.Second

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "honeybee:", err)
		os.Exit(1)
	}
}

func run() error {
	root := "."
	debug := false
	for _, a := range os.Args[1:] {
		if a == "--version" || a == "-version" {
			fmt.Println(version.String())
			os.Exit(0)
		}
		if a == "--debug" {
			debug = true
			continue
		}
		root = a
	}
	c, err := config.Load()
	if err != nil {
		return err
	}
	ctx := context.Background()
	// ttl is the shared, swarm-wide claim-staleness/GC threshold: EVERY honeybee's
	// selector and claimer must agree on the identical value (it is what lets a
	// peer decide whether another session's claim is still live), so it stays a
	// single flat, host-level knob — never resolved per-submodule. A pass keeps its
	// own claim fresh via swarm.Runner's mid-turn heartbeat keepalive (~ttl/3), so a
	// claim with no heartbeat for a full ttl is genuinely dead; racePeerOwnsTask is
	// the authoritative backstop that detects a race that slips past it.
	ttl := time.Duration(c.TTLMinutes) * time.Minute

	// Each honeybee works in its own worktree of the beehive repo on a private
	// branch, then merges to main and pushes — no shared index, no write lock,
	// conflict-free convergence. Create it off the freshest main first.
	primaryRoot, err := filepath.Abs(root)
	if err != nil {
		return err
	}
	primary := git.New(primaryRoot)
	// Repo-local outcome evidence for the swarm-health alerts (beehived reads it;
	// recording is local-file-only and can never change this pass's behavior).
	// Pre-session outcomes are attributed to this process id.
	health := newHealth(ctx, primaryRoot)
	preSession := fmt.Sprintf("honeybee-pid-%d", os.Getpid())
	remote, err := primary.Remote(ctx)
	if err != nil {
		return err
	}
	// Snapshot the repo's remote config up front, and revert any drift on exit.
	// git config is shared across all worktrees, so a `git remote add` the agent
	// runs in its worktree leaks into the live beehive repo and breaks repo-rooted
	// readers (the editor cuts edit worktrees from origin/main). Honeybees publish
	// via worktree merges to main; they must never mutate the shared repo config.
	remoteSnap, err := primary.RemoteConfig(ctx)
	if err != nil {
		return err
	}
	restoreRemotes := func(c context.Context) { _ = primary.RestoreRemotes(c, remoteSnap) }
	defer restoreRemotes(context.Background())

	// Preflight guard: never start the (token-costly) agent on a checkout that
	// cannot reach a clean, publishable state. Two sharing modes, detected from the
	// repo alone with NO configuration:
	//   - LOCAL sharing  (no remote configured): components may share this same
	//     filesystem/checkout; convergence relies on main staying a clean
	//     projection of committed history.
	//   - REMOTE sharing (a remote configured): a private checkout that converges by
	//     pull/push. A hybrid swarm mixes both; each component decides per-repo.
	// A dirty checkout is reset to HEAD (always safe) but that is WARNED, because it
	// is never normal: it signals a bug in the honeybee protocol/process, in
	// beehived, or a rogue model writing outside its worktree. If it cannot be made
	// clean, abort here — before any LLM tokens are spent — rather than do work that
	// can only fail to publish (exactly the wedge that spun the swarm for two days).
	mode := "local-sharing"
	if remote != "" {
		mode = "remote-sharing"
	}
	if healed, herr := primary.EnsureCleanCheckout(ctx); herr != nil {
		herr = fmt.Errorf("dirty-tree heal: %w", herr)
		health.preflight(preSession, herr)
		return fmt.Errorf("preflight: %s checkout at %s is dirty and cannot be reset to a clean projection of HEAD (%w); aborting before starting the agent — investigate the honeybee/beehived process or protocol", mode, primaryRoot, herr)
	} else if healed {
		fmt.Fprintf(os.Stderr, "honeybee: WARNING preflight reset a dirty %s checkout at %s to HEAD before starting; a dirty live checkout is not normal and signals a honeybee/beehived protocol or process bug (or a rogue model writing outside its worktree)\n", mode, primaryRoot)
	}

	// Deterministic git maintenance, before any tokens are spent. Stock git auto-gc is
	// disabled on the hive + every declared submodule, and a single interval-gated,
	// lock-serialized `git gc` is run by the runner itself — the durable fix for the
	// 2026-07-08 storm where concurrent unsupervised auto-repacks across passes +
	// beehived corrupted the shared object store. Coordination is uncommitted local
	// git config (beehive.gc.*), so concurrent honeybees converge on one gc with no
	// committed lock and no external timer/process. Best-effort: never blocks a pass.
	maintID := fmt.Sprintf("honeybee-pid-%d", os.Getpid())
	if merr := primary.MaintainRepos(ctx, maintID, git.GCConfig{}); merr != nil {
		fmt.Fprintf(os.Stderr, "honeybee: WARNING deterministic git maintenance hit a non-fatal error: %v\n", merr)
	}

	base := "main"
	if remote != "" {
		if err := primary.Fetch(ctx, remote, "main"); err != nil {
			if c.AbortsOnRemoteFailure() {
				// Remote-sharing pull failure: work done without being able to catch up is
				// invalid, so this is fatal at startup (no LLM is started).
				health.preflight(preSession, fmt.Errorf("pull %s main: %w", remote, err))
				return fmt.Errorf("preflight: %s cannot pull %s main (%w); aborting before starting the agent", mode, remote, err)
			}
			// abort_on_remote_failure=false: the operator's escape hatch for a remote
			// OUTAGE. Instead of aborting the whole swarm, DEGRADE this pass to local-
			// only convergence by dropping the remote for the pass's entire lifetime.
			// Setting remote="" (and leaving base="main") makes every downstream site
			// — publish, session publish/push, the Runner's per-turn taskRemoved pull
			// and confirmPublished — take the local path automatically, so the honeybee
			// keeps working and publishes to the local checked-out main. WARN loudly:
			// this is not normal operation, only a deliberate outage mode.
			fmt.Fprintf(os.Stderr, "honeybee: WARNING preflight %s cannot reach %s main (%v); abort_on_remote_failure=false — DEGRADING this pass to local-only convergence (publishing to local main; %s's replica re-syncs via the backup push / next healthy pass). Flip abort_on_remote_failure back to true once %s is healthy.\n", mode, remote, err, remote, remote)
			remote = ""
			mode = "local-sharing (degraded: " + mode + " remote unreachable)"
		} else {
			base = remote + "/main"
		}
	}
	baseMain, err := primary.RevParse(ctx, base)
	if err != nil {
		err = fmt.Errorf("resolve %s: %w", base, err)
		health.preflight(preSession, err)
		return err
	}
	health.preflight(preSession, nil)

	// Select once on the primary checkout to learn which submodule we'll work, so
	// the worktrees can be named <submodule>-<epoch> and are easy for an operator
	// to find. The real selection/claim happens below in the isolated worktree:
	// this seeds attempt 0; a lost-claim reselect picks a fresh task there.
	rnd := rand.New(rand.NewSource(time.Now().UnixNano()))
	rp0, err := repo.Open(primaryRoot)
	if err != nil {
		return err
	}

	// Prompt-embed drift guard (observability only): the prompts (HONEYBEE.md et
	// al.) and all code are compiled into these binaries, so a change merged to
	// main only reaches a live pass after an operator redeploys (LOCALS.md:
	// beehive-rebuild) — there is no auto-trigger. If this binary's build SHA is a
	// commit the beehive submodule's tracked-main tip no longer contains, the
	// deployed binaries predate merged changes and their embedded prompts/code may
	// be stale; warn in the same style as the dirty-checkout warning above. This is
	// deliberately non-fatal and never touches selection/claim/publish: a "dev"
	// build (no stamped SHA) or any unresolved git state simply stays silent.
	if subs0, serr := rp0.Submodules(); serr == nil {
		if w := promptEmbedDriftWarning(ctx, primary, baseMain, version.SHA, subs0); w != "" {
			fmt.Fprintf(os.Stderr, "honeybee: %s\n", w)
		}
	}

	// Instruction-drift preflight, Axis B (observability only): Axis A above asks
	// whether THIS BINARY is stale relative to the tracked submodule tip. Axis B
	// asks a different question — whether the ON-DISK instruction files at the hive
	// root (HONEYBEE.md, AGENTS.md, BOOTSTRAP.md, skills/*), which honeybeeProtocol
	// and friends read straight off disk every pass, still match what THIS SAME
	// binary would install fresh. Refreshing them is the separate, still-manual
	// `beehive instruction update` — nothing auto-triggers it, so a freshly
	// rebuilt (Axis-A-clean) binary can keep injecting a stale on-disk HONEYBEE.md
	// (Axis-B-dirty) indefinitely. Runs alongside, not instead of, Axis A above.
	if w := instructionDriftWarning(primaryRoot); w != "" {
		fmt.Fprintf(os.Stderr, "honeybee: %s\n", w)
	}

	// HONEYBEE_ONLY_KIND restricts this pass to one selection kind (operator
	// override; e.g. =digest runs the hive digest by hand).
	onlyKind := selectt.Kind(strings.TrimSpace(os.Getenv("HONEYBEE_ONLY_KIND")))
	sel0er := &selectt.Selector{Repo: rp0, Git: primary, Rand: rnd, TTL: ttl, OnlyKind: onlyKind}
	if debug {
		sel0er.Debug = os.Stderr
	}
	sel0, err := sel0er.Select(ctx)
	if err != nil {
		return err
	}
	if sel0 == nil {
		fmt.Println("honeybee: no workable task")
		return nil
	}
	// Resolve the effective, layered config for the submodule we'll work
	// (Defaults -> host -> in-repo global -> per-submodule override). The agent
	// model knobs (URL, model, temperature, max tokens) and turn cap below come
	// from this per-submodule view, not the flat host-only Load() used for the
	// pre-selection coordination TTL.
	scope := sel0.Submodule.Name
	if sel0.Submodule.IsHive() {
		scope = "" // hive-level pass: global layers only, no per-submodule config
	}
	eff, err := config.Resolve(primaryRoot, scope)
	if err != nil {
		return err
	}
	wtBranch := swarm.SessionID(sel0.Submodule.Name, time.Now())
	wtPath := filepath.Join(primaryRoot, ".worktrees", wtBranch)
	if err := primary.WorktreeAdd(ctx, wtPath, wtBranch, base); err != nil {
		return fmt.Errorf("create beehive worktree: %w", err)
	}
	// A SECOND beehive worktree, on its own branch, dedicated to the session
	// transcript. Keeping session commits off the agent's branch means the agent's
	// PLAN.md/docs commits and the recorder's session commits never share an index
	// (which would clobber each other); both publish to main on distinct paths.
	sessBranch := wtBranch + "-session"
	sessPath := filepath.Join(primaryRoot, ".worktrees", sessBranch)
	if err := primary.WorktreeAdd(ctx, sessPath, sessBranch, base); err != nil {
		return fmt.Errorf("create session worktree: %w", err)
	}
	sessionBranchDisposable := false
	defer func() {
		_ = primary.WorktreeRemove(context.Background(), wtPath)
		_, _ = primary.Run(context.Background(), "branch", "-D", wtBranch)
		// Drop the session branch only after Runner confirms the final transcript
		// replaced the live stub on main. On any publish/finalize failure, keep local
		// and remote stream branches so beehived can still show the transcript instead
		// of an orphaned-stub ended message.
		if sessionBranchDisposable && remote != "" {
			_, _ = primary.Run(context.Background(), "push", remote, "--delete", sessBranch)
		}
		_ = primary.WorktreeRemove(context.Background(), sessPath)
		if sessionBranchDisposable {
			_, _ = primary.Run(context.Background(), "branch", "-D", sessBranch)
		}
	}()

	// Re-root every read and write at the isolated worktree.
	rp, err := repo.Open(wtPath)
	if err != nil {
		return err
	}
	gitRepo := git.New(wtPath)
	publish := health.wrapPublish(wtBranch, func(ctx context.Context) error {
		if err := gitRepo.PublishToMain(ctx, remote); err != nil {
			return err
		}
		if remote != "" {
			// Advance local main so it never lags the remote it just published to —
			// the seam a stale-base primary-checkout commit could fork on (see
			// docs/main-convergence-protocol.md). Soft: a dirty primary tree must not
			// fail a publish the remote already accepted; pullMain re-syncs it.
			if uerr := gitRepo.UpdateLocalMain(ctx); uerr != nil {
				fmt.Fprintf(os.Stderr, "honeybee: WARNING published to remote main; local main not advanced (%v)\n", uerr)
			}
		}
		return nil
	})
	sessGit := git.New(sessPath)
	sessPublish := func(ctx context.Context) error { return sessGit.PublishToMain(ctx, remote) }
	// When the hive has a remote, push the isolated session branch to it on every
	// stream commit so a beehived on another host can read the live transcript.
	// Local-only hives (no remote) leave this nil: beehived reads the local branch.
	var sessPush func(context.Context) error
	if remote != "" {
		sessPush = func(ctx context.Context) error { return sessGit.Push(ctx, remote, sessBranch) }
	}

	selector := &selectt.Selector{Repo: rp, Git: gitRepo, Rand: rnd, TTL: ttl, OnlyKind: onlyKind}
	if debug {
		selector.Debug = os.Stderr
	}
	// Rebind the primary selection onto the worktree repo so attempt 0 works the
	// exact submodule the worktrees are named after.
	seed, err := rebindSelection(rp, sel0)
	if err != nil {
		return err
	}
	// This process's unique claim token: the worktree branch is already unique per
	// honeybee. Stamped on whatever task we work so peers see it as actively held.
	session := wtBranch

	// Check-command policy (DoD `Check:` sandbox): command denylist + filesystem
	// confinement scoped to the task's submodule and its LINKED submodules. Assembled
	// from the layered config over the default denylist; the linked-submodule set is
	// DERIVED at runtime from SUBMODULE-LINKS.yaml (never hardcoded).
	checkPol := checkpolicy.Default()
	if len(eff.CheckDeniedCommands) > 0 {
		checkPol.Denied = eff.CheckDeniedCommands
	}
	if eff.CheckSandbox != "" {
		checkPol.Sandbox = eff.CheckSandbox
	}
	if eff.CheckRequireSandbox != nil {
		checkPol.RequireSandbox = *eff.CheckRequireSandbox
	}
	checkPol.ReadPaths = eff.CheckReadPaths
	hiveLinks, lerr := links.Load(filepath.Join(primaryRoot, repo.LinksFile))
	if lerr != nil {
		fmt.Fprintf(os.Stderr, "honeybee: WARNING could not load %s (%v); check sandbox will confine to the task's own submodule only\n", repo.LinksFile, lerr)
	}

	runner := &swarm.Runner{
		Repo: rp, Git: gitRepo, MaxTurns: eff.MaxTurns, MergeRetries: eff.MergeRetries, TTL: ttl, Publish: publish,
		// RejectLimit bounds how many times a Work task's implementer commit can
		// fail to land on the submodule's origin (landSourceBranch/demoteUnpushed)
		// before it escalates to NEEDS-HUMAN instead of recycling to TODO yet
		// again — the same layered-config knob Claimer.Reject uses for a review/
		// arbitration livelock.
		RejectLimit: eff.RejectLimit,
		Remote:      remote, BaseMain: baseMain, Session: session,
		SessionGit: sessGit, SessionRoot: sessPath, SessionBranch: sessBranch,
		SessionPublish: sessPublish, SessionPush: sessPush,
		RestoreConfig:   restoreRemotes,
		TurnIdleTimeout: time.Duration(eff.TurnIdleTimeoutMinutes) * time.Minute,
		// Per-kind model routing from the layered config (honeybee-model-routing):
		// a near-deterministic kind can run on a cheap model while code Work runs on
		// the strong one. eff.ModelFor falls through to the single Model when a kind
		// has no override, and returns "" when nothing is configured, so a single-
		// model host routes to the same model it already used (inert). oc.Model below
		// stays the fallback the client is built with.
		ModelFor: eff.ModelFor,
		// Effective fallback model (the single layered-config Model the Opencode
		// client is built with, below). Stamped into each session transcript header
		// so the stats page derives per-model performance from git; when ModelFor
		// routes a kind to an override, the runner stamps that instead.
		Model: eff.Model,
		// Per-pass injection trim (analysis A). Trims the injected system prompt to
		// only the sections this pass's kind acts on. Default ON via the layered
		// config; BEEHIVE_LEAN_INJECT=0 forces it off, =1 on.
		LeanInject: eff.LeanInjectEnabled(),
		// Per-turn context bounding (analysis C): changed-file diffs + a distilled
		// decision log instead of re-injecting everything each turn. Default ON;
		// BEEHIVE_LEAN_CONTEXT overrides either way.
		LeanContext: eff.LeanContextEnabled(),
		// Precomputed task brief on a Work dispatch (analysis B): resolved worktree/
		// branch/pointer + deterministic doc-path/commit-stamp + a doc skeleton + head
		// excerpts of the task's own files + the package neighborhood. Default ON;
		// BEEHIVE_LEAN_BRIEF overrides either way.
		LeanBrief: eff.LeanBriefEnabled(),
		// Host build/test environment (CGO_ENABLED=0 + root-fs GOTMPDIR/GOCACHE, …)
		// resolved from the layered config. The runner exports it into the honeybee
		// process at agent spawn AND states the mandated invocation once in the
		// injected preamble (both sourced from this one map so they never drift), so
		// no honeybee re-derives the build env (audit session-audit-001 F1). Inert
		// (nil) on a normal host — LOCALS.md is the human record of what to set.
		BuildEnv: eff.BuildEnv,
		// Per-submodule secret materialization (secret-per-submodule-cli): decrypt the
		// pass submodule's SCOPED secrets (global layered under submodules/<name>'s
		// own doc, most-specific wins) with this repo's OWN keyring (eff.GPGHome) and
		// hand them to the runner as a flat env map. The runner materializes exactly
		// that submodule's scope (own+global) into the pass — never a sibling's, since
		// ScopedEnv names one submodule. Inert when no secrets file exists (empty map).
		SecretsFor: func(ctx context.Context, submodule string) (map[string]string, error) {
			return secrets.ScopedEnv(ctx, primaryRoot, submodule, eff.GPGHome)
		},
		// DoD `Check:` sandbox/policy (command denylist + filesystem confinement) and
		// the parsed links used to DERIVE the linked-submodule read paths.
		CheckPolicy: &checkPol,
		Links:       hiveLinks,
	}
	// Harness selection (harness-config-selector): eff.Harness picks the agent
	// driver swarm.BuildClient instantiates — "" / "opencode" (the default,
	// byte-identical to the historical hardcoded *Opencode below) or "pi". Only
	// the opencode harness supports the ephemeral-server spawn and Debug-writer
	// wiring below (a *swarm.Pi type-asserts false and is configured directly by
	// BuildClient instead), so this is additive: an install that never sets
	// `harness:` sees no behavior change at all.
	client := swarm.BuildClient(eff, time.Duration(eff.TurnIdleTimeoutMinutes)*time.Minute)
	if oc, ok := client.(*swarm.Opencode); ok {
		// Ephemeral agent (agent_ephemeral=true): spawn a dedicated opencode server for
		// THIS pass and point the client at it, tearing it down on exit. This bounds the
		// agent's memory to a single pass's lifetime — the shared long-lived server never
		// releases per-session state and grew to a host-killing ~40 GB over days (the
		// 2026-07-10 OOM). Spawned AFTER selection/worktree setup so a pass that finds no
		// work never pays the startup cost. On spawn failure, fail the pass rather than
		// silently falling back to a shared server the operator disabled on purpose.
		if eff.AgentIsEphemeral() {
			ea, err := swarm.SpawnEphemeralAgent(ctx, eff.AgentCmd, os.Stderr)
			if err != nil {
				return fmt.Errorf("spawn ephemeral opencode agent: %w", err)
			}
			defer ea.Close()
			oc.Base = ea.Base
			fmt.Fprintf(os.Stderr, "honeybee: ephemeral opencode agent at %s (torn down at pass end)\n", ea.Base)
		}
		if debug {
			oc.Debug = os.Stderr
		}
	} else if pi, ok := client.(*swarm.Pi); ok && debug {
		pi.Debug = os.Stderr
	}
	// Always-on concise activity to stderr so every scheduled `systemd-run … honeybee`
	// pass is observable live via `journalctl --user -t honeybee` (pass kind, per-turn
	// boundaries, tool-call names, abandon/GC reasons) — not just the runner's warnings.
	runner.Concise = os.Stderr
	// --debug additionally tees the verbose full transcript (model reasoning,
	// assistant text, tool OUTPUT bodies): a superset of the concise stream.
	if debug {
		runner.Debug = os.Stderr
	}
	runner.Client = client

	// Select -> claim -> run, reselecting on a lost claim race so a conflict costs
	// at most a wasted selection, never a wasted session. `tried` stops us from
	// spinning on a task selection keeps handing back.
	const maxReselect = 8
	tried := map[string]bool{}
	for attempt := 0; attempt < maxReselect; attempt++ {
		sel := seed
		if attempt > 0 {
			s, err := selector.Select(ctx)
			if err != nil {
				return err
			}
			sel = s
		}
		if sel == nil {
			fmt.Println("honeybee: no workable task")
			return nil
		}
		// Reconcile/bootstrap carry no task, so scope their reselect key by submodule
		// (not bare kind) — otherwise a single lost reconcile-lock race would mark
		// "reconcile" tried and abort the pass before it could reselect a DIFFERENT
		// submodule's reconcile or any work.
		key := sel.Submodule.Name + ":" + string(sel.Kind)
		if claimable(sel.Kind) {
			key = sel.Submodule.Name + ":" + sel.Task.ID
		}
		if tried[key] {
			fmt.Println("honeybee: no fresh workable task")
			return nil
		}

		if claimable(sel.Kind) {
			cl := &claim.Claimer{
				Repo: rp, Sub: sel.Submodule, Git: gitRepo, TTL: ttl,
				Session: session, Publish: publish, Remote: remote,
				// De-sync concurrent selectors' initial claims (duplicate-dispatch-
				// selection-guard item 3); see Claimer.Claim's doc.
				PreClaimJitter: preClaimJitter,
			}
			if err := cl.Claim(ctx, sel.Task.ID, time.Now().UTC()); err != nil {
				if errors.Is(err, claim.ErrLost) {
					tried[key] = true
					fmt.Fprintf(os.Stderr, "honeybee: lost claim for %s, reselecting\n", sel.Task.ID)
					continue
				}
				return err
			}
		} else {
			// Bootstrap/Reconcile carry no task to claim and would otherwise be run in
			// parallel by every pass that sees the same ROI drift. A singleton lock
			// (same commit-race, on a dedicated lock file) makes exactly one pass do it;
			// the losers reselect a real task instead of duplicating the reconcile.
			cl := &claim.Claimer{
				Repo: rp, Sub: sel.Submodule, Git: gitRepo, TTL: ttl,
				Session: session, Publish: publish, Remote: remote,
			}
			if err := cl.ClaimLock(ctx, string(sel.Kind)); err != nil {
				if errors.Is(err, claim.ErrLost) {
					tried[key] = true
					fmt.Fprintf(os.Stderr, "honeybee: %s already held by another pass, reselecting\n", sel.Kind)
					continue
				}
				return err
			}
			defer cl.ReleaseLock(context.Background(), string(sel.Kind))
		}

		if debug {
			fmt.Fprintf(os.Stderr, "[honeybee] agent_url=%s model=%q kind=%s worktree=%s remote=%q\n",
				eff.AgentURL, eff.Model, sel.Kind, wtPath, remote)
		}
		res, err := runner.Run(ctx, sel, honeybeeProtocol(primaryRoot), firstPrompt(sel))
		health.pass(sel.Submodule.Name, session, res, err)
		if err != nil {
			return err
		}
		// SessionPublished => a real transcript merged to main; the stream branch is
		// safe to drop. A reconcile the dedup guard found already-applied returns
		// Completed with no SessionID: its stream branch is a bare stub (no transcript
		// ever recorded or pushed), so dispose it too rather than leaking a local ref.
		sessionBranchDisposable = res.SessionPublished || (res.Completed && res.SessionID == "")
		if res.Lost {
			tried[key] = true
			if res.Warning != "" {
				fmt.Fprintf(os.Stderr, "honeybee: %s\n", res.Warning)
			}
			continue
		}
		if res.Warning != "" {
			fmt.Fprintf(os.Stderr, "honeybee: WARNING %s\n", res.Warning)
		}
		fmt.Printf("honeybee: kind=%s branch=%s session=%s turns=%d done=%v gc=%v\n",
			sel.Kind, res.Branch, res.SessionID, res.Turns, res.Completed, res.GCMarked)
		return nil
	}
	fmt.Println("honeybee: reselect cap reached, exiting")
	return nil
}

// rebindSelection re-roots a selection made on one repo onto another (the
// isolated worktree), matching the submodule by name so all paths resolve under
// the worktree.
func rebindSelection(rp *repo.Repo, sel *selectt.Selection) (*selectt.Selection, error) {
	if sel.Submodule.IsHive() {
		s := *sel
		s.Submodule = rp.Hive()
		return &s, nil
	}
	subs, err := rp.Submodules()
	if err != nil {
		return nil, err
	}
	for _, sm := range subs {
		if sm.Name == sel.Submodule.Name {
			s := *sel
			s.Submodule = sm
			return &s, nil
		}
	}
	return nil, fmt.Errorf("submodule %s vanished from worktree", sel.Submodule.Name)
}

// claimable reports whether a selection carries a concrete task to claim
// (Work/Review/Arbitrate, and the hive digest task in HIVE_TASKS.md);
// Bootstrap/Reconcile operate on PLAN.md itself.
func claimable(k selectt.Kind) bool {
	switch k {
	case selectt.Work, selectt.Review, selectt.Arbitrate, selectt.Digest:
		return true
	default:
		return false
	}
}

// promptEmbedDriftWarning reports whether THIS binary is stale relative to the
// beehive submodule's tracked-main tip and, if so, returns a one-line warning (in
// the dirty-checkout warning's style) to print to stderr; it returns "" when the
// binary is up to date, when there is nothing to compare, or when any git state
// is unresolved. It is OBSERVABILITY ONLY: it never errors out and never affects
// selection/claim/publish, so an unstamped build or a transient git hiccup is
// silent rather than noisy or fatal.
//
// The "self" submodule (the one whose source produced these binaries) is the one
// whose repo object DB contains buildSHA — buildSHA is a commit of the beehive
// product repo, so only that target's checkout holds the object; unrelated
// targets (flux, helm-charts, …) never will. "Stale" means the tracked-main tip
// is NOT contained in the build (the build predates/behind the tip): the binary
// was compiled before commits the hive now pins were merged, so its embedded
// prompts/code lag. Silence when the build already contains the tip (fresh build,
// or a dev build ahead of the tracked pointer) — that is not drift.
func promptEmbedDriftWarning(ctx context.Context, hive *git.Repo, baseRef, buildSHA string, subs []repo.Submodule) string {
	if strings.TrimSpace(buildSHA) == "" {
		return "" // honest dev build: no stamped SHA, nothing to compare
	}
	for _, sm := range subs {
		smRepo := git.New(sm.RepoDir())
		if !smRepo.CommitExists(ctx, buildSHA) {
			continue // build SHA is not a commit of this target: not our source repo
		}
		// Self submodule found — its history holds our build commit.
		treePath := "submodules/" + sm.Name + "/repo"
		tip, err := hive.GitlinkAt(ctx, baseRef, treePath)
		if err != nil || tip == "" {
			return "" // no resolvable tracked pointer: cannot compare, stay silent
		}
		contains, err := smRepo.IsAncestor(ctx, tip, buildSHA)
		if err != nil {
			return "" // ancestry undeterminable (e.g. tip not fetched): stay silent
		}
		if contains {
			return "" // build already contains the tracked tip: up to date (or ahead)
		}
		return fmt.Sprintf("WARNING preflight: this honeybee binary was built from %s but %s's tracked-main tip is %s, which the binary does not contain — the deployed beehive binaries predate merged changes, so their embedded prompts (HONEYBEE.md et al.) and code may be stale; redeploy the binaries (LOCALS.md: beehive-rebuild)", shortSHA(buildSHA), treePath, shortSHA(tip))
	}
	return "" // no target's history holds our build SHA: cannot identify self, stay silent
}

// shortSHA abbreviates a full commit SHA to 12 hex chars for log lines, leaving a
// shorter or non-hex value untouched.
func shortSHA(s string) string {
	if len(s) > 12 {
		return s[:12]
	}
	return s
}

// instructionDriftWarning reports whether ANY beehive-managed instruction file at
// the hive root (HONEYBEE.md, AGENTS.md, BOOTSTRAP.md, skills/*) has drifted from,
// or is missing versus, THIS binary's own embedded default and, if so, returns a
// one-line warning (in promptEmbedDriftWarning's style, above) to print to stderr.
// It returns "" when every managed file is Clean, or when the scan itself errors
// (e.g. an unreadable root) — this is OBSERVABILITY ONLY and must never block a
// pass, mirroring promptEmbedDriftWarning's own never-fatal contract.
//
// This is Axis B of instruction drift, orthogonal to promptEmbedDriftWarning's
// Axis A: Axis A asks whether this BINARY predates the tracked submodule tip.
// Axis B asks whether the ON-DISK file this pass actually reads (honeybeeProtocol
// reads HONEYBEE.md straight off disk, falling back to the embedded default only
// when absent) matches what this SAME binary would install fresh — refreshing it
// is the separate, still-manual `beehive instruction update`, which nothing here
// triggers. A host can be Axis-A-clean (freshly rebuilt binary) yet Axis-B-dirty
// (nobody ran `instruction update` since), which is exactly the gap that left a
// freshly rebuilt binary still injecting a pre-fix HONEYBEE.md into every pass.
// Reuses instruct.Scan for the comparison (no new drift logic); run alongside,
// never instead of, Axis A.
func instructionDriftWarning(root string) string {
	st, err := instruct.Scan(root)
	if err != nil {
		return "" // best-effort: a scan error must never warn or block a pass
	}
	var drifted []string
	for name, s := range st {
		if s != instruct.Clean {
			drifted = append(drifted, fmt.Sprintf("%s(%s)", name, s))
		}
	}
	if len(drifted) == 0 {
		return ""
	}
	sort.Strings(drifted) // deterministic order: st iterates a map
	return fmt.Sprintf("WARNING preflight: %d beehive-managed instruction file(s) at the hive root have drifted from this binary's embedded default and were not refreshed by `beehive instruction update` (%s) — this pass may be running stale guidance even though the binary itself is up to date; run `beehive instruction update`", len(drifted), strings.Join(drifted, ", "))
}

// honeybeeProtocol returns the honeybee runtime protocol (the system prompt). It
// reads HONEYBEE.md from the beehive repo root — the on-disk, operator-editable
// copy is authoritative — and falls back to the binary's embedded default only
// when that file is absent (e.g. a repo not yet migrated by `beehive instruction
// update`).
func honeybeeProtocol(root string) string {
	b, err := os.ReadFile(filepath.Join(root, "HONEYBEE.md"))
	if err == nil && len(b) > 0 {
		return string(b)
	}
	if err != nil && !os.IsNotExist(err) {
		fmt.Fprintf(os.Stderr, "honeybee: reading HONEYBEE.md: %v; using built-in default\n", err)
	} else {
		fmt.Fprintln(os.Stderr, "honeybee: HONEYBEE.md absent; using built-in default (run `beehive instruction update`)")
	}
	return prompts.Honeybee
}

func firstPrompt(sel *selectt.Selection) string {
	switch sel.Kind {
	case selectt.Bootstrap:
		return prompts.Bootstrap
	case selectt.Reconcile:
		return prompts.Reconcile + "\n\n# diff range: " + sel.DiffRange
	case selectt.Review:
		return prompts.Review
	case selectt.Arbitrate:
		return prompts.Arbitrate
	case selectt.Digest:
		return prompts.Digest
	default:
		return prompts.Select
	}
}
