// Package swarm runs one honeybee: create a per-branch worktree, open one
// opencode session (AGENTS.md system prompt + first prompt, cwd=worktree),
// deterministically check completion each turn, send "continue" until met or a
// turn/wall-clock cap, then either delete the worktree on terminal or mark the
// task for GC. No controller; the session carries context across turns.
package swarm

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"github.com/spencerharmon/beehive/internal/checkpolicy"
	"github.com/spencerharmon/beehive/internal/checks"
	"github.com/spencerharmon/beehive/internal/claim"
	"github.com/spencerharmon/beehive/internal/git"
	"github.com/spencerharmon/beehive/internal/links"
	"github.com/spencerharmon/beehive/internal/plan"
	"github.com/spencerharmon/beehive/internal/repo"
	selectt "github.com/spencerharmon/beehive/internal/select"
	"github.com/spencerharmon/beehive/internal/version"
)

// Session is one agent-harness conversation; context persists across Prompt
// calls, so a second Prompt on the SAME Session is the "continue" semantics
// every honeybee turn loop, the chat-diff editor, and the resolution/bootstrap
// agents rely on: the harness remembers everything said in prior turns without
// the caller re-sending history. Prompt blocks until the assistant turn
// finishes (or the implementation's own idle/progress watchdog abandons it —
// opencode's concrete Prompt maps that to ErrTurnIdle) and returns its reply
// text. Messages returns the full structured history (user/assistant/
// reasoning/tools) so the recorder can render a live transcript in the
// existing on-repo sessions/ format without re-driving the model. This is
// exactly (and only) the surface Harness/Client callers may depend on — see
// Harness below for the full provider-agnostic contract this and Client
// together define, and internal/swarm/opencode.go for the concrete opencode
// implementation.
type Session interface {
	Prompt(ctx context.Context, text string) (string, error)
	Messages(ctx context.Context) ([]Message, error)
	Close() error
}

// aborter is an OPTIONAL Session capability: tear down the session's in-flight
// turn server-side (opencode POST /session/{id}/abort). The turn loop uses it to
// clear a wedged turn before re-driving the same session on an idle-stall retry.
// A Session that does not implement it (test mocks) is simply not aborted — the
// re-issued Prompt supersedes the dead turn anyway — so this stays additive.
type aborter interface {
	Abort(ctx context.Context) error
}

// Client opens agent-harness sessions. Open creates a session at cwd under the
// given system prompt but sends no message yet, so callers can start recording
// before the (often long) first turn runs. Client (session-opening) plus
// Session (per-turn conversation, above) TOGETHER form the Harness contract:
// every LLM turn in this codebase — honeybee work/review/arbitration, the
// chat-diff editor, and the resolution/bootstrap agents — goes through exactly
// these two interfaces, never a concrete driver type. *Opencode
// (internal/swarm/opencode.go) is the first, and today only, implementation:
// it opens a session over the opencode HTTP session API, drives one turn with
// a PROGRESS idle watchdog (Opencode.IdleTimeout, surfaced as ErrTurnIdle on
// stall), reuses the same session id across Prompt calls so "continue" turns
// share context, honors provider/model/temperature/max-tokens from its fields,
// and its Messages() feed the recorder that writes the sessions/ transcript.
// A future pi harness driver is a second Client+Session implementation of this
// same contract — see harness_test.go's fakeHarness for the shape a new driver
// must satisfy, and Runner.Client / editor's local client field for the two
// call sites that already depend on the interface alone, never *Opencode.
type Client interface {
	Open(ctx context.Context, cwd, system string) (Session, error)
}

// Harness names the FULL provider-agnostic contract (Client to open a session,
// Session to drive its turns) that both the honeybee runner and the web/editor
// chat-diff agent consume, so opencode and a future pi harness are
// interchangeable implementations of one interface. It is spelled out here as
// a documentation anchor; callers embed Client/Session directly (Runner.Client
// is a Client, editor's client field is its own narrower Client+NewSession
// alias over the same Session) rather than this combined type, since none of
// them need both halves through a single value.
type Harness interface {
	Client
}

// modelSelector is an OPTIONAL Client capability: pick the model for the upcoming
// session at dispatch time. The runner uses it to route a pass to a cheap or
// strong model per task kind (Runner.ModelFor). A Client that does not implement
// it (the test fakes) keeps whatever model it was constructed with, so routing is
// purely additive.
type modelSelector interface {
	SetModel(model string)
}

// Runner drives a single honeybee turn loop.
type Runner struct {
	Repo     *repo.Repo
	Git      *git.Repo // beehive worktree (this honeybee's isolated checkout)
	Client   Client
	MaxTurns int
	// MergeRetries bounds publish conflict resolution: on a merge conflict the
	// runner has the agent resolve it, then retries the publish, up to this many
	// attempts before deferring the task to a later honeybee. 0 -> default 8.
	MergeRetries int
	// RejectLimit bounds how many times a Work task's implementer commit can fail
	// to land on the submodule's origin (landSourceBranch/demoteUnpushed) before
	// it is escalated to NEEDS-HUMAN instead of recycled to TODO yet again — the
	// same "rejections before NEEDS-HUMAN" knob Claimer.Reject uses for a review/
	// arbitration livelock. 0 -> default 3.
	RejectLimit int
	TTL         time.Duration
	Now         func() time.Time
	// Concise is the ALWAYS-ON activity sink (os.Stderr on a real pass): a terse
	// per-turn log — pass kind, turn boundaries, and abandon/GC warnings — so every
	// scheduled `honeybee` pass is observable live via `journalctl -t honeybee`
	// even with no --debug flag. Its lines are disjoint from Debug's, so under
	// --debug (both = stderr) the combined stream is a clean superset. Nil in tests
	// that don't assert on it.
	Concise io.Writer
	Debug   io.Writer // --debug only: verbose full-transcript tee (superset of Concise)
	// Session is this honeybee's unique claim token, stamped on the task it works
	// so peers can tell a task is actively held (session + fresh heartbeat) versus
	// free. Must match the token main used for the initial Claim.
	Session string
	// Snapshot accepted before publication; conflict resolution must not silently
	// replace a successful cycle with an older plan and still report completion.
	acceptedCycle *plan.Task
	// Publish, when set, advances main to this honeybee's worktree branch and
	// pushes (conflict-free merge of distinct files). Called after each heartbeat
	// and at session end so peers converge "as we go". Nil in tests = local only.
	Publish func(context.Context) error
	// Remote is the beehive repo's push remote ("" = local only). BaseMain is the
	// main-branch SHA this honeybee branched from at startup. Together they let
	// each turn detect that an operator deleted the plan or removed this task on
	// main after the honeybee started, and exit instead of working a dead task.
	Remote   string
	BaseMain string

	// Session transcripts stream as RAPID commits to an isolated per-session
	// branch (SessionGit is the worktree on SessionBranch); SessionPush, when set,
	// pushes that branch to the remote each commit so a beehived on another host
	// can read it. Nothing touches main mid-session. While running, main holds a
	// STUB at the session path naming the branch (the branch's first commit, so
	// the end merge can't conflict on the file); at session end the branch is
	// squashed and SessionPublish merges the durable final transcript to main
	// once. Distinct file paths (sessions/ vs plan/docs) merge conflict-free.
	// Nil/"" in tests = transcript on disk only, not committed/streamed.
	SessionGit     *git.Repo
	SessionRoot    string
	SessionBranch  string
	SessionPublish func(context.Context) error
	SessionPush    func(context.Context) error

	// RestoreConfig, when set, reverts any change to the beehive repo's git config
	// (remotes) that the agent introduced during a turn. git config is shared
	// across all worktrees, so a `git remote add` an agent runs in its worktree
	// leaks into the live repo and corrupts repo-rooted readers (the editor cuts
	// edit worktrees from origin/main). The runner calls it at the top of every
	// turn so drift never persists past the turn that caused it. Nil in tests.
	RestoreConfig func(context.Context)

	// TurnIdleTimeout is the liveness watchdog window: the ONE timeout that ends a
	// turn. The watchdog runs in the opencode client (Opencode.IdleTimeout, set from
	// the same config key TurnIdleTimeoutMinutes) and resets on ANY agent signal
	// (text, reasoning, a tool call, its input/output/status/title/error). A turn
	// that produces NO new transcript activity for this long is hung, not working:
	// the client returns ErrTurnIdle, the runner aborts that turn server-side and
	// re-drives the SAME session on the next turn (bounded by MaxTurns). A turn that
	// keeps signaling is never killed, however long it runs. 0 = watchdog disabled.
	TurnIdleTimeout time.Duration

	// PredicatePoll sets the mid-turn completion-predicate watchdog cadence: while
	// a turn is in flight (sess.Prompt blocked) the runner polls the SAME
	// deterministic check r.complete uses (a committed status flip to a terminal
	// state, plus the change doc for a Work task) and, the instant it is observed,
	// cancels the turn ctx so no further tool call is solicited from the agent.
	// This closes the gap session-audit-014/015 found twice: opencode settles a
	// turn only when the model goes idle, and a single turn can chain many tool
	// calls, so an agent that delivers the terminal flip and then keeps calling
	// tools ran to completion before the runner's between-turn check ever saw it —
	// corrupting the audit's completion_miss signal on a session that had actually
	// delivered. 0 -> default 500ms. It is fail-open: absent a positive complete()
	// read the watchdog makes no decision and never touches the turn ctx, so a
	// turn that has not yet reached its predicate always runs to its normal
	// settle unchanged.
	PredicatePoll time.Duration

	// LeanInject trims the per-pass injected system prompt to only what this pass's
	// kind acts on (trimProtocol) and defers the Work completion rule from the
	// up-front preamble to an at-decision-point "continue" hint (nextPrompt). Off
	// by default so the injected set is byte-identical to the historical path; the
	// runner flips it on from an env flag (see cmd/honeybee). The protocol is
	// re-sent on every turn, so trimming compounds across a session.
	LeanInject bool

	// LeanContext bounds the per-turn context the runner hands a Work agent to
	// (changed-file diffs + a rolling transcript summary) instead of the bare
	// "continue" that leaves the agent to re-read the same files and re-scan the
	// whole prior transcript every turn (ROI Priority 1 — "feed diffs, not full
	// re-reads"; "rolling summary of prior turns"). Off by default: the per-turn
	// prompt is the byte-identical "continue"/lean hint (nextPrompt) and no extra
	// session poll runs. The runner flips it on from an env flag (see cmd/honeybee).
	// A compression of the working context only — the authoritative transcript still
	// streams verbatim to the session branch.
	LeanContext bool

	// LeanBrief injects a runner-precomputed task brief on a Work dispatch (ROI
	// Priority 1 — "Precompute in the runner: resolve the worktree, branch, and
	// pointers; hand the agent the file excerpts it needs; make the deterministic
	// choices for it"). The brief carries the resolved worktree/branch, the
	// submodule pointer + tracked tip, the task's own PLAN card, the mandated
	// change-doc path and commit stamp, and head excerpts of the task's own files,
	// so the agent does not re-run discovery git plumbing or scan the whole
	// submodule tree to orient. Off by default so the injected preamble stays
	// byte-identical to the historical path; the runner flips it on from an env
	// flag (see cmd/honeybee). Additive — the floor, not a cage.
	LeanBrief bool

	// ModelFor selects the agent model for a pass by its task kind (the layered
	// config's per-kind override, falling through to the single Model). When it is
	// set AND the Client implements modelSelector, the runner routes each dispatch
	// to the returned model — so near-deterministic kinds (reconcile/review/
	// arbitrate) run on a cheap model while code Work runs on the strong one. Nil,
	// or a "" return, is inert: the client's preconfigured model stands, byte-
	// identical to the single-model path.
	ModelFor func(kind string) string

	// Model is the effective fallback agent model for this pass (the layered
	// config's single Model, i.e. the model the Opencode client is built with). It
	// is the value stamped into the session transcript header for per-model stats
	// when ModelFor does not route the pass to a per-kind override. Empty only in
	// tests that construct a Runner without a model; the read side then defaults it.
	Model string

	// BuildEnv is the resolved host build/test environment (e.g. CGO_ENABLED=0 +
	// root-fs GOTMPDIR/TMPDIR/GOCACHE) the runner OWNS so no honeybee re-derives it
	// (audit session-audit-001 F1: ~150-190 turns/window of pure env rediscovery).
	// It is (a) EXPORTED into the honeybee process env at agent spawn so build/test
	// subprocesses the honeybee itself spawns inherit it, and (b) STATED once in the
	// injected preamble as the mandated Go invocation for task-bearing kinds. Both
	// levers read this one map (see buildenv.go) so the export and the stated line
	// never drift. Sourced from config.Config.BuildEnv (see cmd/honeybee). Empty
	// (the default) = inert: no export, byte-identical preamble.
	BuildEnv map[string]string
	// ExportEnv applies BuildEnv to the process environment at agent spawn. The
	// injectable seam: nil runs the real os.Setenv loop; tests set it to capture the
	// exported map without mutating the real process env.
	ExportEnv func(map[string]string)
	// SecretsFor, when non-nil, returns the gpg-decrypted secrets scoped to the
	// pass's submodule (secrets.ScopedEnv: the global doc layered UNDER
	// submodules/<name>'s own doc, most-specific wins) as a flat KEY=VALUE map that
	// the runner MATERIALIZES into the honeybee process env at agent spawn, so the
	// pass's build/test subprocesses and the DoD `Check:` can read them. Wired from
	// secrets.ScopedEnv in cmd/honeybee. The scope is the pass's OWN submodule only —
	// ScopedEnv names exactly that submodule (own+global), never a sibling's — so a
	// pass working submodule "foo" can never materialize submodule "bar"'s secrets.
	// nil (the default) = inert: nothing materialized, byte-identical to before.
	SecretsFor func(ctx context.Context, submodule string) (map[string]string, error)
	// ExportSecretEnv applies the materialized secret map to the process env. The
	// injectable seam mirroring ExportEnv: nil runs the real os.Setenv loop (sorted
	// keys, deterministic); tests set it to capture the map without mutating the real
	// process env.
	ExportSecretEnv func(map[string]string)
	// RunVerify runs the handoff protocol-gate command (`git status --porcelain`) in
	// the code worktree and reports whether it ran-and-failed versus could-not-run
	// (an infra error). The injectable seam: nil uses realRunVerify (real exec);
	// tests set it to force a clean/dirty tree and to assert the invocation. The gate
	// checks protocol adherence (work is committed), never code correctness. See
	// verify.go and docs/runner-protocol-vs-correctness.md.
	RunVerify func(ctx context.Context, dir, name string, args ...string) (verifyOutcome, error)

	// RunGuard runs a diff-scoped mutation guard's command with an EXPLICIT
	// environment (the guard ABI: BEEHIVE_GUARD_* + BEEHIVE_HONEYBEE), distinct from
	// RunVerify because a guard needs its env set (RunVerify inherits the ambient env
	// only). Nil = realRunGuard (real exec, sets cmd.Env); tests inject it to force a
	// guard's allow/refuse outcome. See guard.go.
	RunGuard func(ctx context.Context, cwd string, env []string, name string, args ...string) (verifyOutcome, error)

	// workGuardBase is the immutable reviewed source SHA captured BEFORE Work
	// starts. Never derive guard trust/scope from the reusable bee task ref: it
	// may name a stale remote attempt, or already contain this pass's edits.
	workGuardBase string

	// CheckPolicy is the sandbox/policy for a task's `Check:` DoD command (command
	// denylist + filesystem confinement scoped to the task's submodule and its
	// LINKED submodules). Nil = legacy path: the check runs as a bare `sh -c` in the
	// gate's dir with no validation or confinement (keeps every existing test
	// byte-identical). Production (cmd/honeybee) always sets it from layered config.
	CheckPolicy *checkpolicy.Policy
	// Links is the parsed SUBMODULE-LINKS.yaml, used to DERIVE (never hardcode) the
	// linked-submodule checkouts a `Check:` may read under the sandbox. Nil = only the
	// task's own submodule checkout is reachable.
	Links *links.Links
}

// streamSession commits the current transcript to the isolated session branch
// and, when distributed, pushes that branch to the remote — so a beehived
// (possibly on another host) reading the branch sees the session in near real
// time. No merge to main here; that happens once at session end. Periodic
// recorder calls ignore errors; finalization surfaces them so branch deletion is
// gated on a real transcript copy.
func (r *Runner) streamSession(ctx context.Context, rel string) error {
	if r.SessionGit == nil {
		return nil
	}
	if err := r.SessionGit.CommitPaths(ctx, "session: stream", rel); err != nil {
		if err != git.ErrNothing {
			return err
		}
		// A previous stream commit may have succeeded locally while its push failed.
		// Push even with no new commit so finalization failure never strands the only
		// transcript copy on an unadvertised local branch.
		if r.SessionPush != nil {
			return r.SessionPush(ctx)
		}
		return nil
	}
	if r.SessionPush != nil {
		return r.SessionPush(ctx)
	}
	return nil
}

// startSession plants the stub on main (the session branch's first commit, so
// the end merge can't conflict on the file) and returns the stub commit to
// squash onto. No-op (returns "", nil) when there is no session worktree (tests).
func (r *Runner) startSession(ctx context.Context, file, rel string) (string, error) {
	if r.SessionGit == nil || r.SessionRoot == "" || r.SessionBranch == "" {
		return "", nil
	}
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		return "", fmt.Errorf("create session directory: %w", err)
	}
	if err := os.WriteFile(file, []byte(repo.SessionStub(r.SessionBranch)), 0o644); err != nil {
		return "", fmt.Errorf("write session stub: %w", err)
	}
	if err := r.SessionGit.CommitPaths(ctx, "session: start "+r.SessionBranch, rel); err != nil {
		return "", fmt.Errorf("commit session stub: %w", err)
	}
	stub, err := r.SessionGit.RevParse(ctx, "HEAD")
	if err != nil {
		return "", fmt.Errorf("resolve session stub commit: %w", err)
	}
	if r.SessionPublish != nil {
		if err := r.SessionPublish(ctx); err != nil {
			return "", fmt.Errorf("publish session stub: %w", err)
		}
	}
	if r.SessionPush != nil {
		if err := r.SessionPush(ctx); err != nil {
			return "", fmt.Errorf("push session branch: %w", err)
		}
	}
	return stub, nil
}

// finalizeSession squashes the rapid streaming commits down to a single commit
// on top of the stub (keeping main history clean) and merges the durable final
// transcript to main once. stub is the commit startSession returned; "" (tests /
// no session worktree) makes this a no-op.
func (r *Runner) finalizeSession(ctx context.Context, sid, rel, stub string) error {
	if r.SessionGit == nil || stub == "" {
		return nil
	}
	// Collapse stub..HEAD into a single transcript commit that leaves a CLEAN tree.
	//
	// startSession already published the stub to main, so main may have advanced
	// (peer sessions/work) and the earlier SessionPublish merged that advance back
	// onto this branch — HEAD can be a merge commit whose tree carries main's other
	// files. A `reset --soft stub` rewinds PAST that merge while leaving its content
	// staged; a pathspec commit of only `rel` then strands the rest as uncommitted
	// residue, and the subsequent publish's `merge main` is REFUSED ("local changes
	// would be overwritten") — reported as a bare/none conflict. That is the
	// regression that left 96% of sessions as stubs on main. Rebuild the tree
	// explicitly instead: capture the streamed tip, hard-reset to the stub (a
	// pristine projection of main-at-session-start), then restore ONLY the transcript
	// from the tip. The result is stub-tree + transcript and nothing else, so the
	// publish cleanly re-merges the advanced main with no working-tree clash.
	tip, err := r.SessionGit.RevParse(ctx, "HEAD")
	if err != nil {
		return fmt.Errorf("resolve session branch tip: %w", err)
	}
	if _, err := r.SessionGit.Run(ctx, "reset", "--hard", stub); err != nil {
		return fmt.Errorf("reset session branch to stub: %w", err)
	}
	if _, err := r.SessionGit.Run(ctx, "checkout", tip, "--", rel); err != nil {
		return fmt.Errorf("restore final transcript onto stub: %w", err)
	}
	if err := r.SessionGit.CommitPaths(ctx, "session: "+sid+"\n\nBeehive: session "+sid, rel); err != nil && err != git.ErrNothing {
		return fmt.Errorf("commit final session transcript: %w", err)
	}
	if r.SessionPublish != nil {
		if err := r.SessionPublish(ctx); err != nil {
			return fmt.Errorf("publish final session transcript: %w", err)
		}
	}
	return nil
}

type sessionTranscriptError struct{ err error }

func (e sessionTranscriptError) Error() string { return e.err.Error() }
func (e sessionTranscriptError) Unwrap() error { return e.err }

func isSessionTranscriptError(err error) bool {
	var st sessionTranscriptError
	return errors.As(err, &st)
}

// recordPublishFailureWarning durably records msg — an already-constructed
// GC-for-retry warning — into the session transcript AFTER finish() has
// returned. It exists because finish() flushes+streams the "final" transcript
// (rec.snapshot then r.streamSession) BEFORE attempting r.publishWithResolution
// (line ~941): a failure discovered only there, or in the mainAdvanced
// re-verification after finish() has already succeeded, can never land in the
// file finish already sealed. Without this, such a pass's transcript is
// byte-for-byte indistinguishable from an honest first-try success and
// internal/audit's Aborted/CompletionMiss detection — which keys exclusively
// off a trailing "## ⚠️ warning" block (parse.go:scanBody) — never fires.
//
// Uses the EXACT primitives finish already uses internally, in the same order,
// so the resulting block is identical in shape to any other abort warning:
// rec.appendWarning(msg) (safe to call again here — it is documented as safe
// whenever the recorder goroutine has stopped, which every call site of this
// helper guarantees since finish() already did recStop+<-recDone before
// returning) followed by r.streamSession to push the amended file. Best-effort:
// a failure to durably record the warning is reported to stderr, never
// escalated — a cosmetic transcript-write problem must never turn an
// already-decided GC-for-retry outcome into something worse.
func (r *Runner) recordPublishFailureWarning(ctx context.Context, rec *recorder, sessionRel, msg string) {
	if err := rec.appendWarning(msg); err != nil {
		fmt.Fprintf(os.Stderr, "honeybee: WARNING failed to durably record publish-failure warning to session transcript: %v\n", err)
		return
	}
	if err := r.streamSession(ctx, sessionRel); err != nil {
		fmt.Fprintf(os.Stderr, "honeybee: WARNING failed to stream amended publish-failure transcript: %v\n", err)
	}
}

func (r *Runner) publish(ctx context.Context) error {
	if r.Publish == nil {
		return nil
	}
	return r.Publish(ctx)
}

// publishWithResolution lands the work on main, using the agent to resolve merge
// conflicts git cannot (concurrent honeybee work, or an external/non-honeybee
// commit to the submodule or hive that no lock can prevent). Deterministic first:
// r.publish merges + pushes and auto-resolves non-conflicting races itself. On a
// real conflict it reproduces the merge in the work worktree, hands the conflicted
// paths to the agent, commits the resolution, and retries — bounded by
// MergeRetries (default 8). If new changes keep interfering past the bound it gives
// up CLEANLY: the task is left unfinished (not marked done; the stale claim GCs) so
// a LATER honeybee resumes where this one stopped, e.g. once a human or non-honeybee
// agent has finished editing. Never a wedge, never silent, no tokens spent on an
// unrecoverable state. A nil session (tests/no agent) or a non-conflict failure
// falls through to the deterministic result unchanged.
func (r *Runner) publishWithResolution(ctx context.Context, sess Session) error {
	n := r.MergeRetries
	if n <= 0 {
		n = 8
	}
	for attempt := 0; attempt < n; attempt++ {
		err := r.publish(ctx)
		if err == nil {
			return nil
		}
		if sess == nil || !errors.Is(err, git.ErrConflict) {
			return err // no agent, or a non-conflict failure: defer as before
		}
		if rerr := r.resolveConflict(ctx, sess); rerr != nil {
			// Not resolvable this pass (agent failed, left markers, or a gitlink
			// conflict needing a submodule merge): defer cleanly for a later pass.
			return errors.Join(err, rerr)
		}
		// Resolved and committed on the branch; loop and retry the publish.
	}
	return fmt.Errorf("publish did not converge after %d attempts (concurrent/external changes still interfering); left for a later honeybee to finish: %w", n, git.ErrConflict)
}

// resolveConflict reproduces the publish merge in the work worktree and drives the
// agent to resolve it, committing a clean merge. Returns nil once resolved (or the
// race cleared with no conflict); returns an error when it is not resolvable this
// pass. A submodule-gitlink conflict is a deferred submodule merge (see
// docs/conflict-resolution.md), not a text resolution, so it is not attempted here.
func (r *Runner) resolveConflict(ctx context.Context, sess Session) error {
	ref := "main"
	if r.Remote != "" {
		if err := r.Git.Fetch(ctx, r.Remote, "main"); err != nil {
			return err
		}
		ref = r.Remote + "/main"
	}
	switch err := r.Git.Merge(ctx, ref); {
	case err == nil:
		return nil // race cleared; caller retries the push
	case !errors.Is(err, git.ErrConflict):
		return err
	}
	// A submodule-gitlink conflict (index mode 160000) cannot be resolved by editing
	// text; it needs a merge inside the submodule. Out of scope here — defer.
	if raw, _ := r.Git.Run(ctx, "ls-files", "-u"); strings.Contains(raw, "160000 ") {
		_ = r.Git.AbortMerge(ctx)
		return fmt.Errorf("submodule-gitlink conflict needs a submodule merge (deferred; see docs/conflict-resolution.md)")
	}
	conflicts, err := r.Git.UnmergedPaths(ctx)
	if err != nil {
		_ = r.Git.AbortMerge(ctx)
		return err
	}
	// The client's idle watchdog (Opencode.IdleTimeout) bounds this turn: a hung
	// conflict-resolution turn produces no signal and returns ErrTurnIdle. A working
	// one keeps signaling and runs to completion.
	if _, perr := sess.Prompt(ctx, conflictResolutionPrompt(conflicts)); perr != nil {
		_ = r.Git.AbortMerge(ctx)
		return fmt.Errorf("agent conflict-resolution turn failed: %w", perr)
	}
	// Stage ONLY the conflicted paths (scope the merge commit to the resolution),
	// then refuse to commit if anything is still unmerged or still marker-laden.
	if _, err := r.Git.Run(ctx, append([]string{"add", "--"}, conflicts...)...); err != nil {
		_ = r.Git.AbortMerge(ctx)
		return err
	}
	if rem, _ := r.Git.UnmergedPaths(ctx); len(rem) > 0 {
		_ = r.Git.AbortMerge(ctx)
		return fmt.Errorf("agent left %s unresolved", strings.Join(rem, ","))
	}
	if marked, _ := r.Git.HasConflictMarkers(ctx, conflicts); marked {
		_ = r.Git.AbortMerge(ctx)
		return fmt.Errorf("agent left conflict markers in %s", strings.Join(conflicts, ","))
	}
	if _, err := r.Git.Run(ctx, "commit", "--no-edit"); err != nil {
		_ = r.Git.AbortMerge(ctx)
		return err
	}
	return nil
}

// conflictResolutionPrompt tells the agent to resolve an in-progress merge on its
// branch. The runner — not the agent — commits and publishes, so the agent only
// rewrites the conflicted files to a correct combined merge.
func conflictResolutionPrompt(conflicts []string) string {
	return "STOP the current task. A concurrent change landed on main and conflicts with your branch. " +
		"A merge of main into your working branch is IN PROGRESS with git conflict markers in: " +
		strings.Join(conflicts, ", ") + ". " +
		"Resolve every conflict so each file is the correct combination of BOTH changes — keep the other " +
		"change's work, never delete it just to clear the conflict. Remove all conflict markers " +
		"(<<<<<<<, =======, >>>>>>>). Do NOT commit, push, or run git merge/reset/abort — the runner commits " +
		"and publishes. When every listed file is a clean, correct merge, end your turn."
}

// sweepOrphanWorktreeGitlinks removes any orphan gitlink that a prior pass leaked
// under a per-task code-worktree path (.submodule-worktrees/<sm>/<branch>, or the
// legacy submodules/<sm>/worktrees/<branch>) from this honeybee's beehive index and
// publishes the removal to main, so a committed code-worktree (a gitlink with no
// .gitmodules entry that wedges `git submodule update`) self-heals on the next
// pass instead of festering until an operator runs cleanup. It is a strict
// superset-safe GC: it only ever drops a stray *worktree* gitlink (never a
// declared submodule) and only from the index — the live worktree files on disk
// are untouched, so a peer actively using that worktree is unaffected. A no-op
// (no orphans) costs a single `git ls-files`. Failures are surfaced to the caller,
// which treats them as non-fatal (a transient publish race must not kill a
// healthy honeybee; the next pass re-sweeps).
func (r *Runner) sweepOrphanWorktreeGitlinks(ctx context.Context) error {
	orphans, err := r.Git.OrphanWorktreeGitlinks(ctx)
	if err != nil {
		return err
	}
	if len(orphans) == 0 {
		return nil
	}
	if err := r.Git.RemoveCached(ctx, orphans...); err != nil {
		return err
	}
	msg := "beehive: drop orphan worktree gitlink(s) " + strings.Join(orphans, ", ") +
		"\n\nBeehive: gc orphan-worktree-gitlink"
	if err := r.Git.CommitStaged(ctx, msg); err != nil {
		if errors.Is(err, git.ErrNothing) {
			return nil
		}
		return err
	}
	return r.publish(ctx)
}

func (r *Runner) now() time.Time {
	if r.Now != nil {
		return r.Now().UTC()
	}
	return time.Now().UTC()
}

// logConcise writes one always-on per-turn activity line to the journal (kind,
// turn boundary, abandon/GC reason). No-op when Concise is unset (tests). Debug
// is deliberately NOT teed here: its lines are disjoint, so under --debug the
// recorder's verbose tee plus these concise lines form the superset without any
// line being emitted twice.
func (r *Runner) logConcise(format string, args ...any) {
	if r.Concise != nil {
		fmt.Fprintf(r.Concise, format, args...)
	}
}

// Result reports how a honeybee ended.
type Result struct {
	Completed bool
	Turns     int
	GCMarked  bool
	Lost      bool // lost the claim race; the caller should reselect another task
	Branch    string
	SessionID string
	Warning   string // non-empty when the run aborted (e.g. task removed on main)
	// SessionPublished is true once final session transcript replaced live stub on
	// main. Callers may delete stream branch only when this is true; otherwise that
	// branch is only remaining transcript source.
	SessionPublished bool
}

// branchFor names the worktree branch and doc stem for a task selection.
func branchFor(sel *selectt.Selection) string {
	switch sel.Kind {
	case selectt.Bootstrap:
		return "bee-bootstrap"
	case selectt.Reconcile:
		return "bee-reconcile"
	default:
		return "bee-" + sel.Task.ID
	}
}

// Run executes the loop for one selection. It claims work tasks, creates a
// worktree (Work only), runs turns until completion or caps, and tidies up.
func (r *Runner) Run(ctx context.Context, sel *selectt.Selection, system, first string) (Result, error) {
	r.workGuardBase = ""
	res := Result{Branch: branchFor(sel)}
	absRoot, err := filepath.Abs(r.Repo.Root)
	if err != nil {
		return res, err
	}
	// workingStatus is THIS pass's non-terminal status as selected — TODO (Work),
	// NEEDS-REVIEW (Review), or NEEDS-ARBITRATION (Arbitrate) — captured ONCE here,
	// at pass start, before anything can mutate it. It is the revert-over-pin
	// target: when the handoff gate rejects a premature terminal flip, the on-disk
	// status is reverted to EXACTLY this captured value (never re-read from the
	// now-errant plan, which could itself already be corrupted/mid-flip) so the
	// heartbeat/publish path always carries a legitimate, non-terminal status.
	workingStatus := sel.Task.Status

	// Self-heal before doing anything else: drop any orphan code-worktree gitlink a
	// prior pass leaked into the beehive index (a committed code-worktree gitlink
	// with no .gitmodules entry wedges `git submodule
	// update`). This runs before this pass creates its OWN code worktree, so the
	// index is a clean projection of main and the removal commit records nothing
	// but the orphan drop. Non-fatal: a transient failure must not kill a healthy
	// honeybee — the next pass re-sweeps — so it is logged, not returned.
	if err := r.sweepOrphanWorktreeGitlinks(ctx); err != nil && r.Debug != nil {
		fmt.Fprintf(r.Debug, "[honeybee] orphan-worktree-gitlink sweep: %v\n", err)
	}

	// Reconcile dedup guard (defense-in-depth for the selection->dispatch window):
	// select.reconcileRange already pulls+prefix-checks before PICKING a reconcile,
	// but a concurrent pass can fold+stamp+push the same ROI delta between our
	// selection and now. Re-pull main so we judge against the freshest published
	// stamp, then short-circuit via the SAME prefix compare (Runner.reconciled): if
	// PLAN.md's Beehive-ROI stamp already prefixes the current ROI head, the delta is
	// already applied — report complete WITHOUT opening a session (zero agent turns,
	// zero tokens), instead of spawning one of the zero-progress reconcile passes the
	// session audit flagged. Genuine ROI drift (stamp does NOT prefix head) falls
	// through and runs the reconcile normally.
	if sel.Kind == selectt.Reconcile {
		if err := r.refreshMain(ctx); err != nil && r.Debug != nil {
			fmt.Fprintf(r.Debug, "[honeybee] reconcile pre-check pull failed; checking local PLAN stamp: %v\n", err)
		}
		done, err := r.reconciled(sel)
		if err != nil {
			return res, err
		}
		if done {
			res.Completed = true
			if r.Debug != nil {
				fmt.Fprintf(r.Debug, "[honeybee] reconcile already applied for %s (PLAN stamp prefixes ROI head); skipping session\n", sel.Submodule.Name)
			}
			return res, nil
		}
	}

	// Lost-work auto-recovery guard (needs-review-auto-recover-lost-work): the
	// EARLIEST-stage review/arbitration dispatch check — runs before the
	// already-merged / reachability split below is even reached, because those
	// guards assume there is SOMETHING reachable to judge (an ancestor-of-main
	// commit, or a commit present somewhere). A work pass can flip a task
	// NEEDS-REVIEW/NEEDS-ARBITRATION after authoring in its worktree but before
	// the runner publishes; if that publish never lands (crash, killed at cap,
	// failed push), bee-<taskid> ends up on no local ref, no submodule remote
	// ref, the gitlink never advanced onto it, and no change doc exists —
	// nothing for a review/arbitration pass to find, so today it idle-times-out
	// or strands until an operator hand-resets it. Only when ALL of those are
	// confirmed absent does this reset the task to TODO (claim cleared, attempts
	// incremented) so the work is simply reimplemented from intent. Conservative:
	// a merely-slow fetch, an unpushed-but-local branch, or any single positive
	// signal (doc present, gitlink already advanced, branch present anywhere)
	// leaves the task alone. Fails OPEN on any uncertainty, exactly like the
	// guards below.
	if sel.Kind == selectt.Review || sel.Kind == selectt.Arbitrate {
		// Durable-record already-merged guard (lost-work-durable-fix): runs BEFORE
		// recoverIfLost so an interrupted review whose merge landed on tracked main
		// but whose bee-<taskid> branch was since reclaimed/reused is finalized to
		// DONE from the task's OWN recorded reviewed commit — instead of recoverIfLost
		// misreading the vanished branch as lost work and looping the task. Fails
		// OPEN (falls through) on any uncertainty. See finalizeIfMergedByRecord.
		finalized, ferr := r.finalizeIfMergedByRecord(ctx, sel, absRoot)
		if ferr != nil && r.Debug != nil {
			fmt.Fprintf(r.Debug, "[honeybee] durable-record already-merged pre-check for %s failed; continuing: %v\n", sel.Task.ID, ferr)
		}
		if finalized {
			res.Completed = true
			if r.Debug != nil {
				fmt.Fprintf(r.Debug, "[honeybee] %s recorded reviewed commit already merged into tracked main; runner-finalized DONE (branch gone/reused) without spawning a %s pass\n", sel.Task.ID, sel.Kind)
			}
			return res, nil
		}
		recovered, rerr := r.recoverIfLost(ctx, sel, res.Branch, absRoot)
		if rerr != nil && r.Debug != nil {
			fmt.Fprintf(r.Debug, "[honeybee] lost-work recovery pre-check for %s failed; dispatching normally: %v\n", sel.Task.ID, rerr)
		}
		if recovered {
			res.Completed = true
			if r.Debug != nil {
				fmt.Fprintf(r.Debug, "[honeybee] %s implementer commit unrecoverable (no branch, no remote, no doc); reset to TODO instead of dispatching a doomed %s pass\n", sel.Task.ID, sel.Kind)
			}
			return res, nil
		}
	}

	// Review-dispatch-side already-merged guard (session-audit-005 F-1; the
	// symmetric counterpart to the reachability guard below): before ever
	// opening a session for a NEEDS-REVIEW task, check whether bee-<taskid>'s
	// OWN tip is ALREADY an ancestor of the submodule's tracked main (NEVER
	// the ambient beehive-layer gitlink pointer, which names whichever task's
	// Work pass most recently bumped the single shared gitlink path and can
	// trivially already be an ancestor for reasons unrelated to THIS branch —
	// review-finalize-branch-ancestor-gap, ui-audit-008). That shape can only
	// follow a PRIOR review that merged bee-<taskid> into tracked main and
	// pushed (durable) but was interrupted before it could commit the
	// hive-layer half (gitlink bump + PLAN.md DONE) — spawning a whole second
	// review would only re-discover the already-landed merge. Finalize
	// deterministically instead, with zero agent turns spent. Fails OPEN
	// (falls through to dispatch normally) on any uncertainty, exactly like
	// bounceIfUnreachable. Gated (session-audit-007 Finding #1) on
	// bee-<taskid> actually existing somewhere first: a ZERO-code-diff work
	// pass (every session-audit-NNN task) never creates or pushes that branch
	// at all, yet leaves the recorded pointer trivially an ancestor of tracked
	// main since it was never moved — see finalizeIfAlreadyMerged/
	// sourceBranchExists.
	if sel.Kind == selectt.Review {
		finalized, ferr := r.finalizeIfAlreadyMerged(ctx, sel, res.Branch, absRoot)
		if ferr != nil && r.Debug != nil {
			fmt.Fprintf(r.Debug, "[honeybee] already-merged pre-check for %s failed; dispatching review normally: %v\n", sel.Task.ID, ferr)
		}
		if finalized {
			res.Completed = true
			if r.Debug != nil {
				fmt.Fprintf(r.Debug, "[honeybee] %s implementer commit already merged into tracked main; runner-finalized DONE without spawning a review\n", sel.Task.ID)
			}
			return res, nil
		}
	}

	// Review-dispatch-side reachability guard (session-audit-003 F-LIVE): before
	// ever opening a session for a NEEDS-REVIEW task, verify its implementer
	// branch/commit is reachable somewhere this host can see. A task set
	// NEEDS-REVIEW whose commit is reachable nowhere can only spawn a review pass
	// that spelunks git internals and idle-times-out — forever, since the runner
	// just re-dispatches it next cycle. Bounce it straight to NEEDS-ARBITRATION
	// with a concrete reason instead, deterministically, with zero agent turns
	// spent. Fails OPEN (dispatches the review normally) on any uncertainty — a
	// submodule this host cannot check out, or a remote fetch error — so a
	// transient fault or a host that simply cannot verify never wrongly bounces a
	// good task; only a POSITIVE, git-confirmed absence bounces.
	if sel.Kind == selectt.Review {
		bounced, berr := r.bounceIfUnreachable(ctx, sel, res.Branch, absRoot)
		if berr != nil && r.Debug != nil {
			fmt.Fprintf(r.Debug, "[honeybee] reachability pre-check for %s failed; dispatching review normally: %v\n", sel.Task.ID, berr)
		}
		if bounced {
			res.Completed = true
			if r.Debug != nil {
				fmt.Fprintf(r.Debug, "[honeybee] %s implementer commit unreachable; bounced to NEEDS-ARBITRATION without spawning a review\n", sel.Task.ID)
			}
			return res, nil
		}
	}

	// Only a main Work task edits the submodule repo and needs a worktree.
	// Bootstrap/reconcile only touch beehive-layer files (PLAN.md, docs).
	var wg *git.Repo
	var wtAbs string
	if sel.Kind == selectt.Work {
		// Absolute paths rooted at THIS honeybee's worktree (absRoot). A fresh
		// `git worktree add` of the beehive repo does NOT populate submodules, so
		// submodules/<sm>/repo is an empty gitlink. If we ran `git worktree add`
		// against it directly, git would ascend to the superproject and silently
		// create a bogus SUPERPROJECT worktree at the source path (the exact
		// confusion that wastes an agent's whole run). Initialize the submodule
		// checkout first, then branch the source worktree off it.
		repoDir := sel.Submodule.RepoDir()
		wtAbs = filepath.Join(sel.Submodule.WorktreesDir(), res.Branch)
		if !isSourceCheckout(ctx, repoDir) {
			rel, relErr := filepath.Rel(absRoot, repoDir)
			if relErr != nil {
				return res, fmt.Errorf("resolve submodule path: %w", relErr)
			}
			if _, err := r.Git.Run(ctx, "submodule", "update", "--init", "--", rel); err != nil {
				return res, fmt.Errorf("init submodule %s checkout: %w", sel.Submodule.Name, err)
			}
		}
		if !isSourceCheckout(ctx, repoDir) {
			return res, fmt.Errorf("submodule %s not checked out at %s; refusing to create a worktree that would corrupt the superproject",
				sel.Submodule.Name, repoDir)
		}
		wg = git.New(repoDir)
		// Sync the submodule checkout to the tracked-branch tip BEFORE branching, so
		// the worktree starts from the live code rather than the (possibly stale)
		// recorded pointer. Advancing the beehive pointer to the synced tip is
		// automatic (no review). A no-remote install (and most tests) keeps the
		// recorded pointer and branches off HEAD as before.
		if err := r.syncWorktreeBase(ctx, wg, sel.Submodule, absRoot); err != nil {
			return res, err
		}
		base, err := wg.RevParse(ctx, "HEAD")
		if err != nil || base == "" {
			return res, fmt.Errorf("capture Work mutation-guard baseline: sha=%q err=%v", base, err)
		}
		r.workGuardBase = base
		if err := wg.WorktreeAdd(ctx, wtAbs, res.Branch, base); err != nil {
			return res, fmt.Errorf("worktree add: %w", err)
		}
		// Populate the sibling submodule checkouts this task's cross-deps name, so the
		// honeybee can READ its dependency's real code (not an empty gitlink). Best-
		// effort: never aborts the pass. See initLinkedSubmoduleCheckouts.
		r.initLinkedSubmoduleCheckouts(ctx, sel, absRoot)
	} else if sel.Kind == selectt.Review || sel.Kind == selectt.Arbitrate {
		// Review/Arbitrate get an INSPECTION/MERGE worktree at the tracked tip, on a
		// distinct bee-rev-<id> branch (never the worker's ref), with the implementer
		// branch fetched — so the agent can diff/test AND merge it in, and the runner
		// validates/pushes that merge on DONE (finalizeReviewMerge). BEST-EFFORT: a
		// degenerate submodule (empty/unreachable gitlink, or a minimal test fixture
		// with no checkout) never aborts a review — the completion guards
		// (bounceIfUnreachable / finalizeReviewMerge's no-branch skip) handle it. On
		// failure wtAbs is left "" (no worktree) and finalizeReviewMerge no-ops.
		if w, handle, ok := r.setupReviewWorktree(ctx, sel, res.Branch, absRoot); ok {
			wtAbs, wg = w, handle
			r.initLinkedSubmoduleCheckouts(ctx, sel, absRoot)
		} else {
			r.logConcise("[honeybee] review worktree for %s unavailable; proceeding without one\n", sel.Task.ID)
		}
	}

	// Context preamble: shipped in the binary (NOT the on-disk AGENTS.md, which is
	// frozen at `beehive init` time), so it stays accurate as the tool evolves. It
	// is kind-specific: a Work agent gets the code-worktree handoff; a Review or
	// Arbitrate agent is told to JUDGE existing work (and is given the implementer
	// branch + docs) so it never re-implements a NEEDS-REVIEW task.
	smName := sel.Submodule.Name
	var preamble string
	switch sel.Kind {
	case selectt.Review:
		preamble = fmt.Sprintf(
			"# Context (REVIEW — judge existing work, do NOT reimplement)\n"+
				"cwd is the beehive repo root. Submodule: %[1]s. Task under review: %[2]s.\n"+
				"Beehive layer: write submodules/%[1]s/PLAN.md (status only) and submodules/%[1]s/docs/. Your task card "+
				"(with its `Review:` note) is provided below — do NOT open PLAN.md or ROI.md to read it.\n"+
				"The implementer's work is on branch bee-%[2]s. Your INSPECTION/MERGE worktree is $SUBMODULE_WORKTREE "+
				"(checked out at the tracked-branch tip, with origin/bee-%[2]s fetched) — reach it ONLY via `beehive "+
				"submodule git`, never a bare git or cd. Inspect: `beehive submodule git diff HEAD..origin/bee-%[2]s`, "+
				"`beehive submodule git log origin/bee-%[2]s`. Change doc: submodules/%[1]s/docs/bee-%[2]s-%[2]s.md.\n"+
				"To validate correctness, RUN the target's tests: `beehive submodule git merge origin/bee-%[2]s` in your "+
				"worktree (resolve any conflicts with `beehive submodule git add`+`commit`), run the task's `Check:`, and "+
				"record its live result in the doc as `<!-- Beehive-Check: pass — <evidence> -->`. LEAVE that merge "+
				"committed in your worktree — the runner then validates it directly (no extra turn).\n"+
				"APPROVE -> `beehive task status %[1]s %[2]s DONE` (NO --commits: the runner validates your merge — or "+
				"performs it if you did not — runs the `Check:` on the merged tree, pushes it to the tracked branch, and "+
				"stamps the real merge sha into the commits= tag + doc header). If you flip DONE without merging and the "+
				"runner's merge CONFLICTS, the runner reverts your flip and hands you the conflicted files in this same "+
				"worktree to resolve, same session. Do NOT push the tracked branch or touch the gitlink — the runner owns "+
				"both (see docs/submodule-pointer-invariant.md).\n"+
				"REJECT -> `beehive task status %[1]s %[2]s NEEDS-ARBITRATION --commits-none` + rejection doc "+
				"submodules/%[1]s/docs/%[2]s-review-reject.md.\n"+
				"HANDOFF GATE: before your flip is accepted the runner requires a CLEAN worktree, your PLAN.md flip "+
				"COMMITTED, and the change doc COMMITTED (for an APPROVE carrying a `Check:`, with your `Beehive-Check:` "+
				"result recorded). Commit the PLAN flip and the doc together, THIS session.\n"+
				"The run completes when the task leaves NEEDS-REVIEW. Act autonomously.\n\n",
			smName, sel.Task.ID)
	case selectt.Arbitrate:
		preamble = fmt.Sprintf(
			"# Context (ARBITRATION — settle the dispute, do NOT reimplement)\n"+
				"cwd is the beehive repo root. Submodule: %[1]s. Task in arbitration: %[2]s.\n"+
				"Beehive layer: write submodules/%[1]s/PLAN.md (status only) and submodules/%[1]s/docs/. Your task card is "+
				"provided below — do NOT open PLAN.md or ROI.md to read it.\n"+
				"Implementer branch bee-%[2]s (fetched to origin/bee-%[2]s); your INSPECTION/MERGE worktree is "+
				"$SUBMODULE_WORKTREE at the tracked-branch tip — reach it ONLY via `beehive submodule git`. Change doc "+
				"submodules/%[1]s/docs/bee-%[2]s-%[2]s.md; reviewer rejection doc "+
				"submodules/%[1]s/docs/%[2]s-review-reject.md.\n"+
				"SIDE WITH IMPLEMENTER -> optionally `beehive submodule git merge origin/bee-%[2]s` (resolve conflicts, run "+
				"the `Check:`, record `<!-- Beehive-Check: -->`), leave it committed, then `beehive task status %[1]s %[2]s "+
				"DONE` (NO --commits: the runner validates/performs the merge, runs the check, pushes to the tracked branch, "+
				"and stamps the merge sha). On a runner merge CONFLICT your flip is reverted and the conflict handed back to "+
				"you here to resolve, same session. Do NOT push the tracked branch or touch the gitlink — the runner owns "+
				"both (see docs/submodule-pointer-invariant.md).\n"+
				"SIDE WITH REVIEWER -> `beehive task status %[1]s %[2]s TODO --commits-none` with the binding rationale; if a "+
				"concrete operator blocker is exposed, run beehive task human %[1]s %[2]s --reason \"<specific blocker>\".\n"+
				"HANDOFF GATE: before your flip is accepted the runner requires a CLEAN worktree, your PLAN.md flip "+
				"COMMITTED, and the change doc COMMITTED. Commit the PLAN flip and the doc together, THIS session.\n"+
				"The run completes when the task leaves NEEDS-ARBITRATION. Act autonomously.\n\n",
			smName, sel.Task.ID)
	case selectt.Work:
		// The completion rule (flip to NEEDS-REVIEW, commit+push with the Beehive
		// stamp) is a static "what to do at the end" dump. The agent NEVER writes the
		// submodule pointer (gitlink) — the runner owns it and pins it to the tracked-
		// branch tip (pinPointerToTrackedTip); see docs/submodule-pointer-invariant.md.
		// In lean
		// mode it is dropped from the up-front preamble and fired instead as an
		// at-decision-point hint on the "continue" turn where the change doc is still
		// missing (nextPrompt); its authoritative copy still lives in the retained
		// Work task section. Default (off): the full sentence stays in place, keeping
		// the injected brief byte-identical to the historical path.
		onComplete := ""
		if !r.LeanInject {
			onComplete = fmt.Sprintf(
				"On completion of a Work task: commit the code on branch %[1]s with a `Beehive: %[2]s <doc-path>` stamp "+
					"and push that commit to the submodule's origin FIRST; then run `beehive task status %[3]s %[2]s "+
					"NEEDS-REVIEW --commits <sha>[,<sha>]` (or `--commits-none` if this task changed no submodule code). "+
					"That ONE command flips PLAN.md, writes the `commits=` tag AND the change doc's first-line "+
					"`<!-- Beehive-Commits: <sha>,<sha> -->` header from the same set, and commits the PLAN flip + doc "+
					"together on your hive branch (write the doc's prose first). The runner's handoff gate refuses the "+
					"flip unless your code worktree is clean, the flip and doc are COMMITTED, and every commit named in "+
					"the tag actually exists — so do the submodule commit+push BEFORE `beehive task status`. Never "+
					"hand-edit the PLAN.md status. "+
					"Do NOT bump or otherwise write the submodule pointer (gitlink) — the runner owns it and pins it to the "+
					"tracked-branch tip; a bee-branch tip must NEVER be recorded (see docs/submodule-pointer-invariant.md).\n",
				res.Branch, taskID(sel), smName)
		}
		preamble = fmt.Sprintf(
			"# Context\nYou are working from the beehive repo root (cwd). Submodule: %[1]s.\n"+
				"Beehive layer: write submodules/%[1]s/PLAN.md ONLY to flip this task's status, and "+
				"submodules/%[1]s/docs/ for the change doc. Your task is provided below — do NOT open PLAN.md or "+
				"ROI.md for task context.\n"+
				"Code worktree (already created and checked out for you): .submodule-worktrees/%[1]s/%[2]s/ "+
				"on branch %[2]s (absolute path in the Worktrees block below). Edit the submodule's CODE there "+
				"via `beehive submodule git`; never write submodules/%[1]s/repo (the shared checkout).\n"+
				"%[4]s"+
				"REQUIRED change doc path: submodules/%[1]s/docs/%[2]s-%[3]s.md (the beehive layer — NOT inside the code "+
				"worktree). The runner's completion check looks for it exactly there; a doc elsewhere reads as 'not done'.\n"+
				"Act autonomously: do not ask for confirmation; make the edits and commits the protocol requires.\n\n",
			smName, res.Branch, taskID(sel), onComplete)
	case selectt.Digest:
		preamble = digestPreamble(r.Session, r.BaseMain)
	default: // Bootstrap, Reconcile: beehive-layer only, no code worktree.
		preamble = fmt.Sprintf(
			"# Context\nYou are working from the beehive repo root (cwd). Submodule: %[1]s.\n"+
				"Beehive layer: submodules/%[1]s/ROI.md (read-only), submodules/%[1]s/PLAN.md, submodules/%[1]s/docs/.\n"+
				"Act autonomously: do not ask for confirmation; make the edits and commits the protocol requires.\n\n",
			smName)
	}
	// Task description handoff (Work/Review/Arbitrate): the runner ALWAYS hands a
	// task-bearing pass its full task card, so the agent never opens PLAN.md or ROI.md
	// to discover or understand its task. It still WRITES PLAN.md, but only to record
	// the status transition and unlock dependents. Bootstrap/Reconcile carry no task
	// and author the plan from ROI themselves, so they get no card.
	if hasTask(sel) {
		preamble += fmt.Sprintf(
			"## Your task (provided by the runner — your COMPLETE task description; do NOT open PLAN.md or ROI.md "+
				"to find or understand it)\n%[1]sThe card above is your task. Read it, not the plan. Write "+
				"submodules/%[2]s/PLAN.md ONLY to record this task's status transition (and to unlock dependents on "+
				"DONE); never read PLAN.md or ROI.md for task context.\n\n",
			sel.Task.Card(), smName)
	}
	// Post-select ground truth: run this task's definition-of-done check now, before
	// the agent starts, and inject the result so it begins from reality (the effect
	// already holds / is still broken) rather than re-deriving state. Same command and
	// execution surface as the DONE gate; inert ("") for a task with no check.
	if hasTask(sel) {
		preamble += r.checkGroundTruth(ctx, sel, absRoot)
	}
	if hasTask(sel) {
		preamble += fmt.Sprintf(
			"Claim: the runner stamped this task session=%[1]s and re-stamps it each turn. Before doing work "+
				"each turn, confirm submodules/%[2]s/PLAN.md still shows session=%[1]s on task %[3]s with a fresh "+
				"heartbeat. If a DIFFERENT session holds it, STOP immediately — you lost the race and the runner "+
				"will reselect. Do not edit the session/heartbeat yourself. If you hit a concrete blocker requiring "+
				"operator input, run: beehive task human %[2]s %[3]s --reason \"<specific blocker and exact input needed>\". "+
				"Use exact status NEEDS-HUMAN; never write HUMAN-NEEDED.\n\n",
			r.Session, smName, sel.Task.ID)
	}
	// Told-once build/test environment: task-bearing kinds (Work/Review/Arbitrate)
	// all build/test the submodule's code, so state the host-mandated Go invocation
	// the runner owns (config BuildEnv) once, up front, instead of paying ~150-190
	// turns/window for every honeybee to re-derive it (audit F1). Bootstrap/Reconcile
	// touch only PLAN.md and never carry it. Inert (empty BuildEnv ⇒ "") so the
	// injected preamble is byte-identical to the historical path when unconfigured.
	if hasTask(sel) {
		preamble += buildEnvPreamble(r.BuildEnv)
	}
	// Worktree context: name the TWO worktrees this pass juggles by absolute path —
	// the HIVE/superrepo worktree (the beehive layer: PLAN.md, docs/) and, for a
	// task-bearing kind, the SUBMODULE code checkout — and tell the agent to reach
	// each through `beehive git` / `beehive submodule git` instead of a bare git or a
	// `cd`. submoduleWt is the per-pass submodule worktree: the code worktree for
	// Work, the inspection/merge worktree for Review/Arbitrate; empty for
	// Bootstrap/Reconcile (they touch only the beehive layer).
	submoduleWt := ""
	switch sel.Kind {
	case selectt.Work, selectt.Review, selectt.Arbitrate:
		submoduleWt = wtAbs
	}
	preamble += worktreeContextPreamble(absRoot, submoduleWt)
	// Precomputed task brief (Work only): hand the agent the worktree/branch/pointer
	// the setup already resolved, the deterministic doc-path/commit-stamp, and head
	// excerpts of its own files — so it skips discovery plumbing and a whole-tree scan.
	// The task card itself is handed unconditionally above (task-description handoff);
	// this brief is the Work-only precompute layer, inert by default (LeanBrief off).
	if r.LeanBrief && sel.Kind == selectt.Work {
		preamble += r.buildTaskBrief(ctx, sel, wg, wtAbs, absRoot, res.Branch).render()
	}
	first = preamble + first

	// Pass kind + submodule: always-on concise activity so the journal names what
	// this scheduled pass is, even without --debug. One line (not teed to Debug) so
	// --debug never doubles it.
	r.logConcise("[honeybee] dir=%s submodule=%s kind=%s opening session...\n", absRoot, sel.Submodule.Name, sel.Kind)
	// Lean mode: trim the injected protocol to only what this pass's kind acts on
	// before opening the session. The system prompt is re-sent on EVERY turn, so
	// trimming it once here compounds across the whole session. Off by default =
	// the injected system is byte-identical to the historical full protocol.
	if r.LeanInject {
		system = trimProtocol(system, sel.Kind)
	}
	// Per-kind model routing (opt-in). When the operator configured a model for
	// this pass's kind (layered config -> ModelFor) and the Client can select one,
	// route the dispatch to it before the session opens: a near-deterministic kind
	// (reconcile/review/arbitrate) can run on a cheap model while real code Work
	// runs on the strong one. Inert when ModelFor is nil or returns "" (no routing
	// configured): the client keeps its preconfigured model, byte-identical to the
	// single-model path.
	//
	// passModel is the model this pass actually runs on — the routed override when
	// one applies, else the client's preconfigured fallback (r.Model). It is stamped
	// into the transcript header below so the stats page can derive per-model
	// performance from git without any stored state.
	passModel := r.Model
	if r.ModelFor != nil {
		if ms, ok := r.Client.(modelSelector); ok {
			if m := r.ModelFor(string(sel.Kind)); m != "" {
				ms.SetModel(m)
				passModel = m
			}
		}
	}
	// Export the host build/test env into this honeybee's process at agent spawn,
	// so any build/test subprocess the honeybee itself spawns inherits it (the
	// stated preamble line, above, is the lever for opencode's sibling bash tool —
	// see buildenv.go). No-op when BuildEnv is empty.
	r.exportBuildEnv()
	// Materialize this pass's submodule-SCOPED secrets (own + global, most-specific
	// wins) into the honeybee process env, so the pass's build/test subprocesses and
	// the DoD Check can read them. Scoped to smName — the pass's OWN submodule only,
	// never a sibling's. Inert when SecretsFor is unset (nil) or the scope is empty.
	if sel.Kind != selectt.Digest {
		r.materializeSecrets(ctx, smName)
	}
	// Thread the pass's worktree paths to the agent's `beehive git` /
	// `beehive submodule git` invocations: export them into this process env AND
	// write the per-pass repo.WorktreeEnvFile at the hive root (the reliable channel,
	// since opencode's sibling shell does not inherit this env). Best-effort — a
	// write failure must not kill a healthy pass; the commands still fall back to
	// findRoot()/sole-worktree derivation.
	r.exportWorktreeEnv(absRoot, submoduleWt)
	if err := writeWorktreeEnvFile(absRoot, submoduleWt); err != nil && r.Debug != nil {
		fmt.Fprintf(r.Debug, "[honeybee] write worktree env file: %v\n", err)
	}
	sess, err := r.Client.Open(ctx, absRoot, system)
	if err != nil {
		return res, fmt.Errorf("open session: %w", err)
	}
	defer sess.Close()

	// Always-on recorder: one poller streams the session transcript to the repo
	// (submodules/<sm>/sessions/<branch>.md) and, when Debug is set, tees live
	// activity (reasoning, tool commands + output) to stderr. beehived reads the
	// repo file, so opencode is polled exactly once regardless of UI viewers.
	sid := SessionID(res.Branch, r.now())
	res.SessionID = sid
	// The transcript streams as rapid commits to the isolated session branch (via
	// the session worktree), pushed to the remote when distributed; beehived reads
	// the branch. Fall back to the submodule's sessions dir on disk when there is
	// no session worktree (tests).
	sessionRel := filepath.Join(sel.Submodule.SessionsRel(), sid+".md")
	sessionFile := filepath.Join(sel.Submodule.SessionsDir(), sid+".md")
	if r.SessionRoot != "" {
		sessionFile = filepath.Join(r.SessionRoot, sessionRel)
	}
	// Transcript header doubles as the per-session metadata block the stats page
	// reads back: the `model:` field is the sole source of truth for git-derived
	// per-model performance. Always emit it when known (the host always resolves a
	// model); omit only in tests that leave Runner.Model empty, where the read side
	// defaults it.
	modelTag := ""
	if passModel != "" {
		modelTag = " · model: " + passModel
	}
	// Stamp the runner binary's build SHA (internal/version) into the header so a
	// future audit pass can determine which commit produced a session from the
	// repo alone — no out-of-repo host read. Fall back to "dev" for an unstamped
	// build exactly like version.String()'s rule; never fabricate a SHA.
	runnerTag := " · runner: dev"
	if sha, ok := version.Build(); ok {
		runnerTag = " · runner: " + sha
	}
	rec := &recorder{
		sess:    sess,
		path:    sessionFile,
		header:  fmt.Sprintf("# session %s\n\nsubmodule: %s · kind: %s · branch: %s%s%s\n", sid, sel.Submodule.Name, sel.Kind, res.Branch, modelTag, runnerTag),
		concise: r.Concise,
		debug:   r.Debug,
		toolSt:  map[string]string{},
		partLen: map[string]int{},
		started: map[string]bool{},
	}
	if r.SessionGit != nil {
		rec.commit = func(c context.Context) { _ = r.streamSession(c, sessionRel) }
		rec.commitIvl = time.Second
	}
	// Plant the stub on main and capture the squash base BEFORE the recorder starts
	// overwriting the file with the transcript.
	stubCommit, err := r.startSession(ctx, sessionFile, sessionRel)
	if err != nil {
		return res, err
	}
	// Cancellable context for the recorder goroutine, created only AFTER the
	// fallible startSession above so an early return there cannot leak it. finish()
	// calls recStop then waits on recDone.
	recCtx, recStop := context.WithCancel(ctx)
	recDone := make(chan struct{})
	go func() { rec.loop(recCtx); close(recDone) }()

	cl := &claim.Claimer{
		Repo: r.Repo, Sub: sel.Submodule, Git: r.Git, TTL: r.TTL, Now: r.Now,
		Session: r.Session, Publish: r.Publish, Remote: r.Remote,
	}
	prompt := first
	// gateHint carries a handoff verify-gate failure from the turn that detected it
	// to the NEXT prompt: when the gate reds a would-be NEEDS-REVIEW handoff we keep
	// the claim and feed the agent the failure to fix forward (set in the gate block
	// below, consumed in the prompt selection at the loop's end).
	var gateHint string
	// LeanContext bounds each post-first turn's prompt to (changed-file diffs +
	// rolling summary) via tc; nil (the default, and every non-Work kind) leaves
	// the loop on the byte-identical bare "continue"/lean-hint path.
	var tc *turnCompactor
	if r.LeanContext && sel.Kind == selectt.Work {
		tc = newTurnCompactor()
	}
	// finishTranscript stops the recorder, optionally records an abort warning to
	// the transcript (so it shows in the UI), and commits the final transcript to
	// the session branch. Split out of finish so the claim-ttl-wallcap race guard
	// (abandonForRace, below) can durably record its warning WITHOUT the
	// publish-the-branch step finish() always does next — see abandonForRace's own
	// doc comment for why that step must never run there.
	finishTranscript := func(warning string) error {
		recStop()
		<-recDone
		if err := rec.snapshot(ctx); err != nil { // final flush after the last turn settles
			return sessionTranscriptError{err: fmt.Errorf("write final session transcript: %w", err)}
		}
		if warning != "" {
			if err := rec.appendWarning(warning); err != nil {
				return sessionTranscriptError{err: fmt.Errorf("append session warning: %w", err)}
			}
			// The abandon/GC reason is concise activity: always-on to the journal so a
			// killed pass explains itself live, not only in the --debug tee.
			r.logConcise("\n⚠️  %s\n", warning)
		}
		if err := r.streamSession(ctx, sessionRel); err != nil { // durable final transcript on the session branch (beehived's live source)
			return sessionTranscriptError{err: fmt.Errorf("stream final session transcript: %w", err)}
		}
		return nil
	}
	// finish stops the recorder, optionally records an abort warning to the
	// transcript (so it shows in the UI), commits the final transcript to the
	// session branch, then squashes+merges the durable final to main once and
	// publishes the agent's branch.
	finish := func(warning string) error {
		if err := finishTranscript(warning); err != nil {
			return err
		}
		// Enforce the submodule-pointer invariant before publishing: the runner
		// re-derives the gitlink from origin/<tracked-branch> tip so the PUBLISHED
		// superproject records the tracked tip and nothing else (never a bee-<taskid>
		// tip). This is a no-op when already pinned or on a no-remote install, and
		// corrects any stray pointer an agent staged. Best-effort: a failure here must
		// not block a publish the work already earned — the next pass's pin re-tries,
		// and a genuinely unreachable tracked tip surfaces via preflight. See
		// docs/submodule-pointer-invariant.md.
		if hasTask(sel) {
			if perr := r.pinPointerToTrackedTip(ctx, sel.Submodule, absRoot); perr != nil {
				fmt.Fprintf(os.Stderr, "honeybee: WARNING could not pin %s submodule pointer to its tracked-branch tip (invariant): %v\n", sel.Submodule.Name, perr)
			}
		}
		// Publish the WORK first and let its result gate completion. The work is what
		// the task exists to produce; a convenience artifact must never block it.
		ferr := r.publishWithResolution(ctx, sess)
		if ferr != nil && r.Debug != nil {
			fmt.Fprintf(r.Debug, "\n⚠️  publish to main failed: %v\n", ferr)
		}
		// Promote the transcript to main best-effort. It already lives on the session
		// branch (beehived reads that for the live view), so failing to reach main is a
		// WARNING, never a task failure — decoupling it is what stops a cosmetic
		// transcript merge-conflict from blocking real work. Leave SessionPublished
		// false on failure so the stream branch is kept as the transcript source. The
		// warning goes to stderr (not r.Debug) so it reaches the journal even with
		// --debug off, carrying the conflicted paths for the log-review audit.
		if terr := r.finalizeSession(ctx, sid, sessionRel, stubCommit); terr != nil {
			fmt.Fprintf(os.Stderr, "honeybee: WARNING session transcript publish to main failed (non-fatal; transcript kept on branch %s): %v\n", r.SessionBranch, terr)
		} else {
			res.SessionPublished = true
		}
		return ferr
	}
	// abandonForRace durably records the claim-ttl-wallcap race-guard warning
	// (racePeerOwnsTask, below) to the session transcript exactly like finish()
	// does, but DELIBERATELY skips finish()'s publishWithResolution step: at this
	// call site the agent already committed this pass's own status-flip edit to
	// the SAME PLAN.md task line a peer's now-published, active claim also owns,
	// so publishing here could only ever (a) spuriously conflict — burning
	// MergeRetries agent turns on a resolution for a task we no longer own and
	// must not complete — or (b) land a redundant/confusing no-op alongside the
	// peer's real claim. A peer already legitimately holds this task, so nothing
	// on this pass's worktree branch is worth landing; only the (separate-path,
	// conflict-free) session transcript remains worth publishing for
	// observability. The whole worktree/branch is discarded by the caller
	// regardless once Run returns (cmd/honeybee's own worktree teardown), so
	// leaving the branch unpublished here loses nothing.
	abandonForRace := func(warning string) error {
		if err := finishTranscript(warning); err != nil {
			return err
		}
		if terr := r.finalizeSession(ctx, sid, sessionRel, stubCommit); terr != nil {
			fmt.Fprintf(os.Stderr, "honeybee: WARNING session transcript publish to main failed (non-fatal; transcript kept on branch %s): %v\n", r.SessionBranch, terr)
		} else {
			res.SessionPublished = true
		}
		return nil
	}
	cleanup := func() {
		if wg != nil {
			_ = wg.WorktreeRemove(ctx, wtAbs)
		}
	}
	// reclaimBranch deletes this task's merged source branch from the submodule
	// origin and drops its local ref. Call it AFTER cleanup() removes the worktree
	// (a checked-out branch cannot be deleted locally). The hard merged-guard inside
	// means an unmerged/in-flight branch is left intact, so it is safe on DONE and
	// cap alike. A reclaim warning is recorded only when no warning is already set.
	reclaimBranch := func() {
		if sel.Submodule.IsHive() {
			return
		}
		if w := r.reclaimSourceBranch(ctx, sel.Submodule, res.Branch, absRoot); w != "" && res.Warning == "" {
			res.Warning = w
		}
	}
	for res.Turns = 1; res.Turns <= r.MaxTurns; res.Turns++ {
		// Always-on turn boundary: a live "still working, on turn N" heartbeat in the
		// journal so a stalled pass is visibly stalled rather than silent.
		r.logConcise("[honeybee] ── turn %d/%d ──\n", res.Turns, r.MaxTurns)
		// Revert any change the agent made to the repo's git config (remotes) during
		// the previous turn before doing more work. Honeybees publish via worktree
		// merges to main but must never touch the shared repo config; this keeps that
		// invariant turn-by-turn so a stray remote never outlives the turn.
		if r.RestoreConfig != nil {
			r.RestoreConfig(ctx)
		}
		// Guard: an operator may have deleted the plan or removed this task on main
		// after we started. Detect it and exit rather than work a task nobody wants.
		removed, warning, terr := r.taskRemoved(ctx, sel)
		if terr != nil {
			// A fetch/pull failure means we can no longer trust that main hasn't
			// moved out from under us. Per the remote-sharing contract, work done
			// blind (unable to catch up) is invalid, so end the run rather than
			// keep spending tokens on a task whose status we cannot verify. (In
			// local-sharing/no-remote mode taskRemoved does no fetch and cannot
			// return this error, so healthy single-host runs are unaffected.)
			if ferr := finish(""); ferr != nil {
				cleanup()
				return res, errors.Join(fmt.Errorf("turn %d: cannot reach main to verify task status: %w", res.Turns, terr), ferr)
			}
			cleanup()
			return res, fmt.Errorf("turn %d: cannot reach main to verify task status: %w", res.Turns, terr)
		}
		if removed {
			res.Warning = warning
			if ferr := finish(warning); ferr != nil {
				cleanup()
				return res, ferr
			}
			cleanup()
			return res, nil
		}
		// Unified per-turn heartbeat for every claimed kind (Work/Review/Arbitrate and
		// the hive digest). It re-stamps our session, after first pulling main so we
		// observe a competitor or a resolution. Three outcomes beyond "ok":
		if claimed(sel) {
			err := cl.Heartbeat(ctx, sel.Task.ID, sel.Task.Status, r.now())
			switch {
			case err == nil:
				// Ownership re-confirmed; the heartbeat already published to peers.
			case errors.Is(err, claim.ErrResolved):
				// The task left its working status during the previous turn (the agent
				// drove it terminal, or someone else resolved it). Re-check completion
				// and exit cleanly — never a fatal error.
				done, derr := r.complete(sel, res.Branch)
				if derr != nil {
					if ferr := finish(""); ferr != nil {
						return res, errors.Join(derr, ferr)
					}
					return res, derr
				}
				if done {
					// Uniform handoff gate also guards THIS completion path (a flip
					// detected at top-of-turn heartbeat rather than post-turn): if the
					// committed artifacts are incomplete, feed the agent the one failing
					// requirement and keep working (commit forward) instead of finalizing.
					if berr := r.autoBookkeep(ctx, sel, wtAbs, absRoot, res.Branch); berr != nil {
						if ferr := finish(""); ferr != nil {
							return res, errors.Join(berr, ferr)
						}
						return res, berr
					}
					// Beehive-layer PROTOCOL gate FIRST — must pass before the runner-owned
					// merge pushes anything (a gate-rejected handoff must not land code on the
					// tracked origin).
					if hint, gerr := r.verifyGate(ctx, sel, wtAbs, absRoot, res.Branch); gerr != nil {
						var perr handoffPrepError
						if errors.As(gerr, &perr) {
							var durable bool
							gerr, durable = r.failClosedReviewMerge(ctx, sel, absRoot, workingStatus, gerr)
							if !durable {
								if ferr := finishTranscript(""); ferr != nil {
									return res, errors.Join(gerr, ferr)
								}
								return res, gerr
							}
						}
						if ferr := finish(""); ferr != nil {
							return res, errors.Join(gerr, ferr)
						}
						return res, gerr
					} else if hint != "" {
						// REVERT-OVER-PIN: the on-disk terminal flip was rejected — revert it
						// to the pass's captured working status (never pin sel.Task.Status to
						// the rejected terminal value) so the heartbeat/publish path carries
						// only the legitimate non-terminal status. Tell the agent both facts.
						if rerr := r.revertGatedFlip(ctx, sel, absRoot, workingStatus); rerr != nil {
							if ferr := finish(""); ferr != nil {
								return res, errors.Join(rerr, ferr)
							}
							return res, rerr
						}
						sel.Task.Status = workingStatus
						prompt = revertedFlipPrompt(hint, workingStatus)
						continue
					}
					// Runner-owned submodule merge for a Review/Arbitrate APPROVE (on-disk
					// DONE), AFTER the gate passed: merge implementer branch into tracked in
					// the agent's inspection worktree, run Check on the merged tree, push ONLY
					// on pass, stamp the sha. A conflict/check failure reverts the flip to
					// NEEDS-REVIEW/TODO and re-prompts; infra error is fail-closed. No-op for
					// other kinds/flips.
					if mh, revertTo, merr := r.finalizeReviewMerge(ctx, sel, wtAbs, absRoot); merr != nil {
						merr, durable := r.failClosedReviewMerge(ctx, sel, absRoot, workingStatus, merr)
						if !durable {
							// The DONE may still be committed: never publish it.
							if ferr := finishTranscript(""); ferr != nil {
								return res, errors.Join(merr, ferr)
							}
							return res, merr
						}
						if ferr := finish(""); ferr != nil {
							return res, errors.Join(merr, ferr)
						}
						return res, merr
					} else if mh != "" {
						if rerr := r.revertGatedFlip(ctx, sel, absRoot, revertTo); rerr != nil {
							if ferr := finish(""); ferr != nil {
								return res, errors.Join(rerr, ferr)
							}
							return res, rerr
						}
						sel.Task.Status = revertTo
						prompt = revertedFlipPrompt(mh, revertTo)
						continue
					}
					// Publish first; only release + report complete if main advanced.
					if ferr := finish(""); ferr != nil {
						cleanup()
						if isSessionTranscriptError(ferr) {
							return res, ferr
						}
						res.GCMarked = true
						res.Warning = fmt.Sprintf(
							"task %s reached completion locally but publishing to main failed: %v; left unreleased for retry",
							sel.Task.ID, ferr)
						r.recordPublishFailureWarning(ctx, rec, sessionRel, res.Warning)
						return res, nil
					}
					res.Completed = true
					w, demoted, lerr := r.landSourceBranch(ctx, sel, wg, res.Branch)
					if lerr != nil {
						cleanup()
						return res, lerr
					}
					if w != "" {
						res.Warning = w
					}
					if demoted {
						res.Completed = false
						cleanup()
						return res, nil
					}
					if w := r.recordReviewedCommit(ctx, sel, res.Branch, absRoot, cl); w != "" && res.Warning == "" {
						res.Warning = w
					}
					// Delete a rejected attempt's orphan bee branch (see the mirror
					// block in the done path): an arbitration -> TODO rework must clear
					// the superseded remote branch so the next attempt's push is not
					// walled non-fast-forward.
					if sel.Kind == selectt.Arbitrate {
						if st, serr := r.taskStatus(sel); serr == nil && st == plan.StatusTODO {
							if w := r.deleteSourceBranch(ctx, sel.Submodule, res.Branch); w != "" && res.Warning == "" {
								res.Warning = w
							}
						}
					}
					_ = cl.Release(ctx, sel.Task.ID)
					cleanup()
					reclaimBranch()
					return res, nil
				}
				res.Warning = fmt.Sprintf(
					"task %s left %s but the completion check failed — left for review",
					sel.Task.ID, sel.Task.Status)
				if ferr := finish(res.Warning); ferr != nil {
					cleanup()
					return res, ferr
				}
				cleanup()
				return res, nil
			case errors.Is(err, claim.ErrLost):
				// Another session won the task. Stop now so the honeybee process
				// reselects the next most useful task instead of wasting turns on a
				// redundant pass. (Double-guarded: the agent is also instructed to stop
				// when it sees a foreign session, ending the turn early on its own.)
				res.Lost = true
				res.Warning = fmt.Sprintf("lost the claim race for %s to another session; reselecting", sel.Task.ID)
				if ferr := finish(res.Warning); ferr != nil {
					cleanup()
					return res, ferr
				}
				cleanup()
				return res, nil
			default:
				if ferr := finish(""); ferr != nil {
					return res, errors.Join(fmt.Errorf("turn %d heartbeat: %w", res.Turns, err), ferr)
				}
				return res, fmt.Errorf("turn %d heartbeat: %w", res.Turns, err)
			}
		}
		// Drive the turn. Turn 1 sends the seeded `first` prompt; the recorder is
		// already polling, so even the long bootstrap turn streams to the UI/debug.
		// The turn ctx is a plain cancellable child of ctx: there is NO per-turn time
		// ceiling. A turn runs as long as it keeps producing agent signals; the only
		// thing that ends it early is the client-side idle watchdog (no signal for
		// TurnIdleTimeout -> ErrTurnIdle) or the mid-turn completion-predicate hard
		// stop below.
		turnCtx, cancelTurn := context.WithCancel(ctx)
		// Mid-turn completion-predicate hard stop (see Runner.PredicatePoll /
		// predicateWatch): while this turn streams, poll for the agent having
		// already driven the task to its terminal predicate and, the instant it is
		// observed, cancel turnCtx so opencode solicits no further tool call. Scoped
		// to task-bearing kinds (Work/Review/Arbitrate) via hasTask — Bootstrap/
		// Reconcile have no per-task terminal flip for this to race past.
		var predHit *atomic.Bool
		if hasTask(sel) {
			predHit = r.predicateWatch(turnCtx, cancelTurn, sel, res.Branch)
		}
		// Mid-turn heartbeat keepalive (duplicate-dispatch-selection-guard,
		// session-audit-015): the top-of-turn heartbeat refreshes the claim ONCE per
		// turn, so a turn that legitimately runs long crosses the TTL staleness line
		// mid-turn and a peer's Candidates reads this claim as dead. Re-stamp it on a
		// background ticker for the duration of just this turn so it never lapses;
		// stopKeepalive blocks until the goroutine has fully exited before we touch
		// PLAN.md/the claim again below.
		stopKeepalive := r.heartbeatKeepalive(turnCtx, cl, sel)
		_, perr := sess.Prompt(turnCtx, prompt)
		idleStalled := errors.Is(perr, ErrTurnIdle)
		// Cancel turnCtx BEFORE waiting on stopKeepalive: the keepalive goroutine
		// only exits on turnCtx.Done() (or its own tick), so canceling first is
		// what lets stopKeepalive's wait return promptly instead of blocking
		// until the next ~TTL/3 tick (or deadlocking outright on a turn that
		// finished well before any tick was ever due).
		cancelTurn()
		stopKeepalive()
		// The watchdog's cancel surfaces here as a plain ctx-cancellation error, not
		// ErrTurnIdle/DeadlineExceeded, so it falls through neither existing branch
		// above. Recognize it explicitly and treat it as an ordinary, successful
		// turn settle — never as the fatal/timeout/idle paths below — since the
		// predicate it fired on is the SAME deterministic check the normal
		// post-turn r.complete call just below re-confirms.
		hardStopped := predHit != nil && predHit.Load() && errors.Is(perr, context.Canceled)
		if hardStopped {
			perr = nil
			idleStalled = false
			r.logConcise("[honeybee] turn %d: completion predicate observed mid-turn; hard-stopping the turn\n", res.Turns)
		}
		// A hung turn (github-copilot holding the stream open with zero output, no
		// error, no read-timeout) surfaces as ErrTurnIdle. Abort it server-side
		// (best-effort) and re-drive the SAME session on the next turn — its
		// investigation is preserved and the whole pass is not thrown away for a
		// transient upstream hang. This consumes a turn slot, so a permanently wedged
		// agent is bounded by MaxTurns (its exhaustion GC-marks the pass); a working
		// turn never reaches here because it keeps signaling.
		if idleStalled {
			if ab, ok := sess.(aborter); ok {
				abCtx, abCancel := context.WithTimeout(ctx, 15*time.Second)
				_ = ab.Abort(abCtx)
				abCancel()
			}
			fmt.Fprintf(os.Stderr, "honeybee: turn %d idle-stalled after %s (no agent signal); aborted the wedged turn, re-driving next turn\n",
				res.Turns, r.TurnIdleTimeout)
			if tc != nil {
				prompt = r.leanContextPrompt(ctx, sess, tc, sel, res.Branch)
			} else {
				prompt = r.nextPrompt(sel, res.Branch)
			}
			continue
		}
		if perr != nil {
			if ferr := finish(""); ferr != nil {
				return res, errors.Join(fmt.Errorf("turn %d prompt: %w", res.Turns, perr), ferr)
			}
			return res, fmt.Errorf("turn %d prompt: %w", res.Turns, perr)
		}
		// Digest: once the agent's DIGEST.md rewrite is committed and within its
		// write set, the runner (never the agent) re-arms the HIVE_TASKS.md digest
		// task for the next cycle, so the completion check below sees it.
		if sel.Kind == selectt.Digest {
			if rerr := r.rearmDigest(ctx, sel); rerr != nil {
				r.logConcise("[honeybee] digest re-arm: %v\n", rerr)
			}
		}
		done, err := r.complete(sel, res.Branch)
		if err != nil {
			if ferr := finish(""); ferr != nil {
				return res, errors.Join(err, ferr)
			}
			return res, err
		}
		// Runner-owned handoff PROTOCOL gate: before ACCEPTING a Work task's flip to
		// NEEDS-REVIEW as complete, the code worktree must have NO uncommitted work, so
		// the change the agent made is actually committed for finish() to merge (an
		// uncommitted edit would be silently dropped and the task would land with none
		// of its code). This verifies adherence to the protocol, NOT code correctness —
		// correctness is the honeybees' job (work/review/arbitration agents, via the
		// target's own tests/pipelines); the runner never runs gofmt/vet/test or any
		// toolchain check and assumes no submodule language. See
		// docs/runner-protocol-vs-correctness.md. Red => do NOT complete: keep the
		// claim and hand the agent the failure as the next prompt (commit forward, same
		// session). Pin sel.Task.Status to the flipped status so the NEXT turn's
		// heartbeat re-stamps (ownership — and the claim that keeps peers off a not-
		// yet-ready NEEDS-REVIEW — stays fresh) instead of tripping ErrResolved on a
		// terminal status we deliberately left in place. A non-Work kind, a non-
		// NEEDS-REVIEW flip, and a clean tree all return "" and leave completion
		// unchanged; an infra failure to run the check is fail-closed (blocks it).
		if done {
			if berr := r.autoBookkeep(ctx, sel, wtAbs, absRoot, res.Branch); berr != nil {
				if ferr := finish(""); ferr != nil {
					return res, errors.Join(berr, ferr)
				}
				return res, berr
			}
			// Beehive-layer PROTOCOL gate FIRST (clean worktree, flip + doc COMMITTED,
			// commits tag, reviewer-recorded check). It must pass BEFORE the runner-owned
			// submodule merge pushes anything: otherwise a handoff the gate rejects could
			// still land the implementer's code on the tracked origin.
			hint, gerr := r.verifyGate(ctx, sel, wtAbs, absRoot, res.Branch)
			if gerr != nil {
				var perr handoffPrepError
				if errors.As(gerr, &perr) {
					var durable bool
					gerr, durable = r.failClosedReviewMerge(ctx, sel, absRoot, workingStatus, gerr)
					if !durable {
						// The terminal flip may still be committed: never publish it.
						if ferr := finishTranscript(""); ferr != nil {
							return res, errors.Join(gerr, ferr)
						}
						return res, gerr
					}
				}
				if ferr := finish(""); ferr != nil {
					return res, errors.Join(gerr, ferr)
				}
				return res, gerr
			}
			if hint != "" {
				done = false
				// REVERT-OVER-PIN: revert the on-disk status to the pass's captured
				// working status (never pin sel.Task.Status to the rejected terminal
				// value) so the heartbeat/publish path never carries an un-gated
				// terminal status. gateHint tells the agent BOTH the gate result and
				// that its premature flip was reverted, so it re-requests once the
				// substance exists instead of thrashing.
				if rerr := r.revertGatedFlip(ctx, sel, absRoot, workingStatus); rerr != nil {
					if ferr := finish(""); ferr != nil {
						return res, errors.Join(rerr, ferr)
					}
					return res, rerr
				}
				sel.Task.Status = workingStatus
				gateHint = revertedFlipPrompt(hint, workingStatus)
			}
			if done {
				// Runner-owned submodule merge for a Review/Arbitrate APPROVE (on-disk
				// DONE), AFTER the beehive-layer gate passed: merge the implementer branch
				// into the tracked branch in the agent's inspection worktree, run the
				// task's Check on the merged tree, push ONLY on pass, and stamp the merge
				// sha. A conflict or check failure returns a fix-forward hint + the status
				// to revert to (NEEDS-REVIEW / TODO) and pushes nothing; an infra error is
				// fail-closed. No-op for Work, Bootstrap/Reconcile, and non-approve flips.
				if mh, revertTo, merr := r.finalizeReviewMerge(ctx, sel, wtAbs, absRoot); merr != nil {
					merr, durable := r.failClosedReviewMerge(ctx, sel, absRoot, workingStatus, merr)
					if !durable {
						// The DONE may still be committed: never publish it.
						if ferr := finishTranscript(""); ferr != nil {
							return res, errors.Join(merr, ferr)
						}
						return res, merr
					}
					if ferr := finish(""); ferr != nil {
						return res, errors.Join(merr, ferr)
					}
					return res, merr
				} else if mh != "" {
					done = false
					if rerr := r.revertGatedFlip(ctx, sel, absRoot, revertTo); rerr != nil {
						if ferr := finish(""); ferr != nil {
							return res, errors.Join(rerr, ferr)
						}
						return res, rerr
					}
					sel.Task.Status = revertTo
					gateHint = revertedFlipPrompt(mh, revertTo)
				}
			}
		}
		// Claim-ttl-wallcap race guard (session-audit-013 F1): the heartbeat above
		// only refreshed at the TOP of THIS turn, before sess.Prompt ran — so a turn
		// (or, below, finish()'s own conflict-retry sub-turns) that runs long enough
		// since that stamp can reach this point with a stale claim a peer has
		// already, correctly, taken over. Re-verify ownership against PUBLISHED main
		// (never merged into our own branch) before trusting this local "done" and
		// publishing over — or getting silently superseded by — a live peer. Scoped
		// to task-bearing kinds; Bootstrap/Reconcile hold no per-task claim and are
		// already covered by mainAdvanced below.
		if done && claimed(sel) && r.racePeerOwnsTask(ctx, sel) {
			res.Lost = true
			res.Warning = fmt.Sprintf(
				"task %s reached completion locally but another session already claimed it first (claim-ttl-wallcap race); reselecting",
				taskID(sel))
			if ferr := abandonForRace(res.Warning); ferr != nil {
				cleanup()
				return res, ferr
			}
			cleanup()
			return res, nil
		}
		if done {
			// Completion is only real once the work lands on main. Publish first; if it
			// fails, do NOT release the claim or report Completed — leave the task
			// claimed (stale -> GC -> retry) so the work is re-driven, never silently
			// dropped as a phantom DONE.
			//
			// First, if this completion put a Verify-After-Merge task into DONE, spawn its
			// merge-gated successor CHECK task and commit it to the working-tree HEAD so
			// finish()'s publish carries it to main together with the DONE flip. A failure
			// here BLOCKS completion (leave the claim for retry) rather than silently
			// losing the live-effect definition of done — the successor must never be
			// forgotten (docs/dod-verification-spec.md).
			if serr := r.spawnMergeVerifySuccessor(ctx, sel, absRoot); serr != nil {
				cleanup()
				res.GCMarked = true
				res.Warning = fmt.Sprintf(
					"task %s reached completion locally but spawning its merge-verify successor failed: %v; left unreleased for retry",
					taskID(sel), serr)
				r.recordPublishFailureWarning(ctx, rec, sessionRel, res.Warning)
				return res, nil
			}
			if ferr := finish(res.Warning); ferr != nil {
				cleanup()
				if isSessionTranscriptError(ferr) {
					return res, ferr
				}
				res.GCMarked = true
				res.Warning = fmt.Sprintf(
					"task %s reached completion locally but publishing to main failed: %v; left unreleased for retry",
					sel.Task.ID, ferr)
				r.recordPublishFailureWarning(ctx, rec, sessionRel, res.Warning)
				return res, nil
			}
			// Second publish-tree guard (bootstrap/reconcile): finish() published,
			// but a publish can succeed as a NO-OP — classically the agent left the
			// new PLAN.md uncommitted in the worktree, so the branch merge to main
			// carried nothing — meaning the green LOCAL complete() above does NOT
			// prove the plan/stamp reached main. Re-verify the completion predicate
			// against the PUBLISHED main; if main did not actually advance, treat it
			// exactly like a failed publish: mark for GC and do NOT report Completed,
			// so the work is re-driven rather than recorded as a phantom DONE. A
			// verification error is fail-closed (also blocks completion). For all
			// other kinds and in no-publish local mode mainAdvanced returns true, so
			// this is a no-op there.
			if adv, aerr := r.mainAdvanced(ctx, sel); aerr != nil || !adv {
				cleanup()
				res.GCMarked = true
				if aerr != nil {
					res.Warning = fmt.Sprintf(
						"task %s reached completion locally but verifying main advanced failed: %v; left for retry",
						taskID(sel), aerr)
				} else {
					res.Warning = fmt.Sprintf(
						"task %s reached completion locally but main did not advance after publish (no-op publish); left for retry",
						taskID(sel))
				}
				r.recordPublishFailureWarning(ctx, rec, sessionRel, res.Warning)
				return res, nil
			}
			res.Completed = true
			w, demoted, lerr := r.landSourceBranch(ctx, sel, wg, res.Branch)
			if lerr != nil {
				cleanup()
				return res, lerr
			}
			if w != "" {
				res.Warning = w
			}
			if demoted {
				res.Completed = false
				cleanup()
				return res, nil
			}
			if w := r.recordReviewedCommit(ctx, sel, res.Branch, absRoot, cl); w != "" && res.Warning == "" {
				res.Warning = w
			}
			// Arbitration that sided with the reviewer sends the task back to TODO for
			// rework. The rejected attempt's pushed bee-<taskid> branch is now a
			// superseded orphan that reclaim never touches (unmerged + divergent) and
			// that, because the name is reused, would block the next attempt's push
			// non-fast-forward. Delete it here as a first-class step so the rework
			// starts from a clean remote. Best-effort: a delete warning is recorded
			// only when no warning is already set.
			if sel.Kind == selectt.Arbitrate {
				if st, serr := r.taskStatus(sel); serr == nil && st == plan.StatusTODO {
					if w := r.deleteSourceBranch(ctx, sel.Submodule, res.Branch); w != "" && res.Warning == "" {
						res.Warning = w
					}
				}
			}
			if hasTask(sel) {
				_ = cl.Release(ctx, sel.Task.ID)
			}
			cleanup()
			reclaimBranch()
			return res, nil
		}
		if gateHint != "" {
			// The gate red'd this turn's would-be handoff: the NEXT turn's prompt IS the
			// failure so the agent fixes forward. One-shot — clear it so a later clean
			// turn falls back to the normal lean/continue prompt.
			prompt = gateHint
			gateHint = ""
		} else if tc != nil {
			prompt = r.leanContextPrompt(ctx, sess, tc, sel, res.Branch)
		} else {
			prompt = r.nextPrompt(sel, res.Branch)
		}
	}
	// MaxTurns reached: the agent never reached completion. Mirror the DONE path
	// and reclaim the orphaned code worktree (cleanup -> wg.WorktreeRemove) so
	// stale trees don't accumulate and a future `git worktree add` for this
	// branch/dir doesn't collide. DELIBERATELY leave the task's status and its
	// (now going-stale) session+heartbeat claim untouched: there is no IN-PROGRESS
	// status under the unified claim model, so that lingering claim is exactly the
	// signal stale-claim GC uses to reclaim/re-TODO the task. We must NOT Release
	// here (that clears the claim and would hide the abandonment) and must NOT flip
	// status. cleanup() only removes the worktree dir; it never writes PLAN.md.
	res.GCMarked = true
	if res.Warning == "" {
		res.Warning = fmt.Sprintf("reached the MaxTurns=%d budget without completing the task; abandoning for GC", r.MaxTurns)
	}
	if ferr := finish(res.Warning); ferr != nil {
		cleanup()
		return res, ferr
	}
	cleanup()
	reclaimBranch()
	return res, nil
}

// nextPrompt is the "keep going" prompt sent on every turn after the first.
// Instead of the historical bare "continue", it sends continuationReport: a
// runner-computed, deterministic status report that enumerates every completion
// requirement for this pass's KIND and marks each met/unmet, so the agent sees
// exactly what is left instead of re-deriving the finish conditions each turn
// (which burned tokens on git archaeology and "am I done?" churn). The report is
// computed from completionChecklist — the SAME source complete() reduces over —
// so it can never disagree with what actually ends the pass.
func (r *Runner) nextPrompt(sel *selectt.Selection, branch string) string {
	return r.continuationReport(sel, branch)
}

// continuationReport renders the per-kind completion checklist as the between-turn
// prompt: a leading "continue." (so the instruction to keep working is explicit),
// then one "[x]"/"[ ]" line per predicate from completionChecklist. It is
// runner-authored, deterministic, and reads only the beehive layer. A checklist
// read error never fails the turn — it degrades to the bare "continue" so the loop
// proceeds exactly as the historical default path.
func (r *Runner) continuationReport(sel *selectt.Selection, branch string) string {
	items, err := r.completionChecklist(sel, branch)
	if err != nil || len(items) == 0 {
		return "continue"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "continue. Completion status for this %s pass (runner-computed, authoritative — "+
		"do not re-derive or git-archaeology it). Finish the UNMET items, then STOP:\n", sel.Kind)
	for _, it := range items {
		mark := " "
		if it.met {
			mark = "x"
		}
		fmt.Fprintf(&b, "  [%s] %s\n", mark, it.label)
	}
	b.WriteString("When every item above is [x] the pass completes automatically — no extra checks or confirmation.")
	return b.String()
}

// leanContextPrompt is the LeanContext next-turn prompt for a Work task: it wraps
// the same continue/completion instruction nextPrompt would send with a bounded
// re-orientation brief — the diffs of files that changed since last turn plus a
// rolling summary of prior turns (turnCompactor.assemble) — so the agent continues
// without re-reading unchanged files or re-scanning the whole transcript. It polls
// the live session to build that brief; if the poll fails it degrades to the plain
// nextPrompt instruction (byte-identical to the default path) rather than failing
// the turn — a digest is an optimization, never a correctness dependency. The
// authoritative transcript still streams verbatim to the session branch; this only
// bounds what the runner asks the agent to re-process each turn.
func (r *Runner) leanContextPrompt(ctx context.Context, sess Session, tc *turnCompactor, sel *selectt.Selection, branch string) string {
	instruction := r.nextPrompt(sel, branch)
	msgs, err := sess.Messages(ctx)
	if err != nil {
		// Can't read history this turn — advance no pins and send the plain
		// instruction so the turn still proceeds exactly as the default loop would.
		if r.Debug != nil {
			fmt.Fprintf(r.Debug, "\n  \u00b7 lean-context: session poll failed, sending plain continue: %v\n", err)
		}
		return instruction
	}
	return tc.assemble(instruction, transcriptText(msgs), latestFileContents(msgs))
}

// taskRemoved checks whether the operator deleted the plan or removed this
// honeybee's task on the beehive's main branch after the honeybee started. It
// pulls the remote (if any), and only if main advanced and PLAN.md actually
// changed does it re-read the plan: a missing PLAN.md or a missing task means
// this honeybee should stop. Transient git/network errors are non-fatal (the
// run continues) so a blip never kills a healthy honeybee. Work tasks only.
func (r *Runner) taskRemoved(ctx context.Context, sel *selectt.Selection) (bool, string, error) {
	if sel.Kind != selectt.Work || r.BaseMain == "" {
		return false, "", nil
	}
	ref := "main"
	if r.Remote != "" {
		if err := r.Git.Fetch(ctx, r.Remote, "main"); err != nil {
			return false, "", err
		}
		ref = r.Remote + "/main"
	}
	cur, err := r.Git.RevParse(ctx, ref)
	if err != nil {
		return false, "", err
	}
	if cur == r.BaseMain {
		return false, "", nil // nothing changed since we started
	}
	planRel := "submodules/" + sel.Submodule.Name + "/" + repo.PlanFile
	changed, err := r.Git.DiffPaths(ctx, r.BaseMain, cur, planRel)
	if err != nil {
		return false, "", err
	}
	if !changed {
		return false, "", nil
	}
	content, err := r.Git.Show(ctx, ref, planRel)
	if err != nil {
		return true, fmt.Sprintf(
			"PLAN.md for %s was deleted on %s after this honeybee started; task %s no longer exists. Exiting.",
			sel.Submodule.Name, ref, sel.Task.ID), nil
	}
	p, err := plan.Parse(content)
	if err != nil {
		return false, "", err
	}
	if p.Find(sel.Task.ID) == nil {
		return true, fmt.Sprintf(
			"task %s was removed from %s PLAN.md on %s after this honeybee started. Exiting.",
			sel.Task.ID, sel.Submodule.Name, ref), nil
	}
	return false, "", nil
}

// predicateWatch starts the mid-turn completion-predicate hard-stop watchdog
// (see Runner.PredicatePoll) and returns a flag the caller reads AFTER the turn
// returns to tell "we hard-stopped it here" apart from a normal settle, a
// or an idle-stall. It polls the EXACT SAME check r.complete uses
// at the top of the next turn — so the predicate observed here is never looser
// than the one that already gates completion — on turnCtx (never the caller's
// unbounded ctx), so it exits the instant the turn ends for any reason and never
// outlives it. On a positive read it cancels turnCtx (aborting the in-flight
// opencode POST, which unblocks sess.Prompt promptly the same way the idle
// watchdog already does) and stops; it deliberately never re-checks after that, since one
// positive, deterministic read is a complete signal, not a fingerprint to
// debounce. Fails OPEN: a complete() error or a not-yet-met predicate is treated
// identically to "keep waiting" — the watchdog never cancels on uncertainty, so
// a turn that never reaches its predicate runs to its normal settle exactly as
// before this existed.
func (r *Runner) predicateWatch(turnCtx context.Context, cancel context.CancelFunc, sel *selectt.Selection, branch string) *atomic.Bool {
	interval := r.PredicatePoll
	if interval <= 0 {
		interval = 500 * time.Millisecond
	}
	hit := &atomic.Bool{}
	go func() {
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			select {
			case <-turnCtx.Done():
				return
			case <-t.C:
			}
			done, err := r.complete(sel, branch)
			if err != nil || !done {
				continue // fail open: not yet met (or transiently unreadable) -> keep watching
			}
			hit.Store(true)
			cancel()
			return
		}
	}()
	return hit
}

// heartbeatKeepalive re-stamps the active claim on a background ticker
// (~TTL/3) for the duration of exactly one turn, closing the mid-turn
// liveness gap the per-turn heartbeat leaves open (duplicate-dispatch-
// selection-guard, session-audit-015): the loop's own heartbeat only refreshes
// ONCE, at the top of a turn, before sess.Prompt runs — so a turn that
// legitimately runs long crosses
// the TTL staleness line mid-turn, is read as dead by a peer's Candidates, and
// gets duplicate-dispatched despite being fully alive. Reuses the exact same
// claim.Heartbeat path a normal turn boundary uses, so a keepalive tick is
// indistinguishable on main from an ordinary heartbeat commit.
//
// Scoped to task-bearing kinds (hasTask) and disabled when TTL<=0 (a
// degenerate/test config with nothing to keep alive). Guarded entirely by
// turnCtx: the ticker goroutine exits the instant the turn ends — completion,
// cancellation, or timeout alike — never outliving the turn it was started
// for. A tick failure (a lock conflict with the agent's OWN concurrent tool
// calls committing PLAN.md/docs in this exact worktree, an ErrResolved because
// the agent already flipped the status this same turn, a transient publish
// hiccup) is swallowed and simply retried next tick — never fatal, never
// surfaced as a run error, since a missed tick just leaves the NEXT tick (or
// the following turn's own heartbeat) to refresh it.
//
// Returns a stop func the caller MUST invoke once the turn ends, before
// touching PLAN.md/the claim again: it blocks until the background goroutine
// has fully exited, so no keepalive tick can still be in flight racing the
// caller's own next read/write of the same files.
func (r *Runner) heartbeatKeepalive(turnCtx context.Context, cl *claim.Claimer, sel *selectt.Selection) func() {
	if !claimed(sel) || r.TTL <= 0 {
		return func() {}
	}
	interval := r.TTL / 3
	if interval <= 0 {
		return func() {}
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			select {
			case <-turnCtx.Done():
				return
			case <-t.C:
			}
			if err := cl.Heartbeat(turnCtx, sel.Task.ID, sel.Task.Status, r.now()); err != nil {
				r.logConcise("[honeybee] keepalive heartbeat tick failed (non-fatal, retrying): %v\n", err)
			}
		}
	}()
	return func() { <-done }
}

// complete is the deterministic per-turn completion check.
// complete reports whether the pass's per-kind completion predicate is met. It
// is defined as "every item in completionChecklist is met", so the deterministic
// completion check and the between-turn status report (continuationReport) are
// computed from a SINGLE source and can never disagree: a met-all report always
// coincides with the pass actually completing.
func (r *Runner) complete(sel *selectt.Selection, branch string) (bool, error) {
	items, err := r.completionChecklist(sel, branch)
	if err != nil {
		return false, err
	}
	for _, it := range items {
		if !it.met {
			return false, nil
		}
	}
	return true, nil
}

// completionItem is one enumerated completion predicate for a pass and whether it
// is currently met. The ordered slice a pass's kind yields is the authoritative
// decomposition of its completion check (see complete) AND the checklist the
// runner renders between turns (see continuationReport).
type completionItem struct {
	label string
	met   bool
}

// completionChecklist enumerates the exact completion predicates the runner checks
// for sel's kind, each marked met/unmet, reusing the SAME helpers complete() is
// built on (docPresent, statusLeft, reconciled, the PLAN.md status read) so the
// list can never fork from what actually ends the pass. Deterministic and
// beehive-layer only: it reads PLAN.md / the change-doc dir / the ROI stamp, never
// anything out of the repo. A read/parse error propagates (fail-closed) exactly as
// the old per-kind checks did, except bootstrap's os.Stat, which — matching the
// prior behavior — treats any stat error as "PLAN.md absent" rather than failing.
func (r *Runner) completionChecklist(sel *selectt.Selection, branch string) ([]completionItem, error) {
	switch sel.Kind {
	case selectt.Bootstrap:
		_, err := os.Stat(sel.Submodule.PlanPath())
		return []completionItem{{"PLAN.md exists", err == nil}, r.checksApprovedItem(sel)}, nil
	case selectt.Reconcile:
		ok, err := r.reconciled(sel)
		if err != nil {
			return nil, err
		}
		return []completionItem{{"PLAN.md ROI stamp matches ROI HEAD", ok}, r.checksApprovedItem(sel)}, nil
	case selectt.Review:
		// Done once the reviewer moved the task out of NEEDS-REVIEW (-> DONE on
		// approve, -> NEEDS-ARBITRATION on reject).
		ok, err := r.statusLeft(sel, plan.NeedsReview)
		if err != nil {
			return nil, err
		}
		return []completionItem{{"task moved out of NEEDS-REVIEW (-> DONE | NEEDS-ARBITRATION)", ok}}, nil
	case selectt.Digest:
		return r.digestChecklist(context.Background(), sel)
	case selectt.Arbitrate:
		// Done once the arbiter moved the task out of NEEDS-ARBITRATION (-> DONE,
		// -> TODO, or -> NEEDS-HUMAN).
		ok, err := r.statusLeft(sel, plan.NeedsArb)
		if err != nil {
			return nil, err
		}
		return []completionItem{{"task moved out of NEEDS-ARBITRATION (-> DONE | TODO)", ok}}, nil
	default:
		return r.workChecklist(sel, branch)
	}
}

// checksApprovedItem is the completion predicate a bootstrap/reconcile pass must
// meet before its PLAN.md write is accepted: EVERY open (non-DONE) task's declared
// check (Check:/Verify-After-Merge:) matches an approved framework stub in the
// submodule's CHECKS.md — the same whitelist `beehive plan lint` and the handoff
// gate enforce, applied here so a plan-authoring pass cannot merge a task carrying
// a bare source-grep DoD (or a check with no registry at all). The label carries
// the offending task ids when unmet so the continuation report tells the agent
// exactly what to fix. Read errors degrade to met=true (a transient read never
// wedges the pass; PLAN.md-exists / stamp items drive it instead). Reads only the
// beehive layer.
func (r *Runner) checksApprovedItem(sel *selectt.Selection) completionItem {
	const base = "every open task's check is an approved framework in CHECKS.md"
	b, err := os.ReadFile(sel.Submodule.PlanPath())
	if err != nil {
		return completionItem{base, true}
	}
	p, err := plan.Parse(string(b))
	if err != nil {
		return completionItem{base, true}
	}
	var openChecks []struct{ id, cmd string }
	for _, t := range p.Tasks {
		if t.Status == plan.Done {
			continue
		}
		if c := t.Check(); c != "" {
			openChecks = append(openChecks, struct{ id, cmd string }{t.ID, c})
		}
		if v := t.VerifyAfterMerge(); v != "" {
			openChecks = append(openChecks, struct{ id, cmd string }{t.ID, v})
		}
	}
	if len(openChecks) == 0 {
		return completionItem{base, true}
	}
	chk, cerr := checks.Load(sel.Submodule.ChecksPath())
	if errors.Is(cerr, checks.ErrNoChecksFile) {
		return completionItem{base + fmt.Sprintf(" — UNMET: submodules/%s/CHECKS.md missing; create the approved-framework registry (docs/checks-framework-registry.md)", sel.Submodule.Name), false}
	}
	if cerr != nil {
		return completionItem{base + fmt.Sprintf(" — UNMET: CHECKS.md does not parse: %v", cerr), false}
	}
	var bad []string
	for _, oc := range openChecks {
		if chk.Unapproved(oc.cmd) != "" {
			bad = append(bad, oc.id)
		}
	}
	if len(bad) > 0 {
		return completionItem{base + " — UNMET for: " + strings.Join(bad, ", ") + " (rewrite the check to an approved framework, or add a stub to CHECKS.md)", false}
	}
	return completionItem{base, true}
}

// statusLeft reports whether the selected task has moved out of `from`. A task
// removed from the plan counts as not-our-completion (the removed-guard handles
// deletions). Used by review/arbitration, whose resolution is purely a PLAN.md
// state transition rather than a new change doc.
func (r *Runner) statusLeft(sel *selectt.Selection, from plan.Status) (bool, error) {
	b, err := os.ReadFile(sel.Submodule.PlanPath())
	if err != nil {
		return false, err
	}
	p, err := plan.Parse(string(b))
	if err != nil {
		return false, err
	}
	t := p.Find(sel.Task.ID)
	if t == nil {
		return false, nil
	}
	if t.Status == plan.NeedsHuman && !t.EscalationReady() {
		return false, nil
	}
	return t.Status != from, nil
}

// refreshMain fast-forwards this honeybee's beehive worktree to origin/main via
// the git-remote-ops Pull (--ff-only) so a pre-dispatch check reads the freshest
// published PLAN.md/ROI.md. No remote (single-host install, tests) is a no-op; a
// divergent branch errors and the caller falls back to the local tree — the pull
// only ever makes the check FRESHER, never blocks it.
func (r *Runner) refreshMain(ctx context.Context) error {
	if r.Remote == "" {
		return nil
	}
	return r.Git.Pull(ctx, r.Remote, "main")
}

func (r *Runner) reconciled(sel *selectt.Selection) (bool, error) {
	roiPath := "submodules/" + sel.Submodule.Name + "/" + repo.ROIFile
	head, err := r.Git.LastCommit(context.Background(), roiPath)
	if err != nil {
		return false, err
	}
	stamp, err := sel.Submodule.ROIStamp()
	if err != nil {
		return false, err
	}
	// The PLAN.md ROI stamp is often abbreviated while head is the full %H sha,
	// so an exact compare ~never matches and reconcile reports "never done".
	// Match by prefix (mirrors select.reconcileRange's check) so a short stamp
	// that prefixes the full head clears the reconcile, firing exactly once.
	return stamp != "" && strings.HasPrefix(head, stamp), nil
}

// mainAdvanced is the second publish-tree guard: it verifies that a bootstrap/
// reconcile task's output actually reached the PUBLISHED main, not merely this
// honeybee's working tree. complete() fires on the LOCAL artifact (an on-disk
// PLAN.md or its working-tree ROI stamp) and finish() then publishes, but a
// publish can succeed as a NO-OP — most commonly when the agent wrote the file
// to the worktree but never committed it, so the branch merge carries nothing —
// leaving the local check "done" while origin main never gained the stamp. This
// re-checks the completion predicate against the published ref (origin/main when
// distributed, else local main), so a local-only or unpushed change fails the
// check instead of reporting done. It runs AFTER finish() (the only place these
// kinds publish), which is why it is a distinct post-publish gate rather than a
// change to reconciled() — that stays the local per-turn trigger, pinned to the
// working-tree read by TestReconciledPrefixMatch and the reconcile-prefix-match
// overlap.
//
// Scope: bootstrap/reconcile only — the beehive-layer kinds whose entire output
// is a stamp/plan on main. Work/Review/Arbitrate reach completion via the
// task-bearing done path instead, gated by their OWN two dedicated checks: a
// rejected publish returns an error from finish and blocks completion, and
// racePeerOwnsTask (below) re-verifies this pass still owns the claim on
// published main before finish() ever runs — the claim-ttl-wallcap-race-guard
// fix for the gap a plain publish-conflict check cannot catch (a peer's claim
// that does not textually conflict with this pass's own edit). So Work/Review/
// Arbitrate return true here unconditionally; this function owns only the
// bootstrap/reconcile stamp-on-main shape. The no-publish local mode
// (Publish == nil; tests / single-host with no convergence) has no separate
// "main" to advance beyond the local commit, so it also returns true. Every git
// failure is surfaced (fail-closed: the caller treats an error
// as "not advanced" and re-drives), never swallowed into a false "done".
func (r *Runner) mainAdvanced(ctx context.Context, sel *selectt.Selection) (bool, error) {
	if r.Publish == nil {
		return true, nil
	}
	switch sel.Kind {
	case selectt.Bootstrap, selectt.Reconcile:
	case selectt.Work:
		expected := r.acceptedCycle
		b, err := os.ReadFile(sel.Submodule.PlanPath())
		if err != nil {
			return false, err
		}
		p, err := plan.Parse(string(b))
		if err != nil {
			return false, err
		}
		t := p.Find(sel.Task.ID)
		if expected != nil {
			t = expected
		}
		if t == nil || t.Cycles == sel.Task.Cycles {
			return true, nil
		}
		ref := "main"
		if r.Remote != "" {
			if err := r.Git.Fetch(ctx, r.Remote, "main"); err != nil {
				return false, err
			}
			ref = r.Remote + "/main"
		}
		return r.cycleRecordedAt(sel, t, ref)
	default:
		return true, nil
	}
	// Resolve the published ref exactly as taskRemoved does: origin/main when a
	// remote is configured (fetch it first so the tracking ref is current), else
	// the local main branch that a no-remote publish updates in place.
	ref := "main"
	if r.Remote != "" {
		if err := r.Git.Fetch(ctx, r.Remote, "main"); err != nil {
			return false, err
		}
		ref = r.Remote + "/main"
	}
	planRel := "submodules/" + sel.Submodule.Name + "/" + repo.PlanFile
	if sel.Kind == selectt.Bootstrap {
		// Bootstrap's local check is "PLAN.md exists on disk"; its published form
		// is "PLAN.md exists on main".
		return r.Git.Exists(ctx, ref, planRel), nil
	}
	// Reconcile: apply the exact reconciled() predicate — the PLAN.md ROI stamp
	// prefixes main's ROI head — but read the stamp from the PUBLISHED PLAN.md
	// rather than the working tree. ROI.md is not touched by a reconcile, so its
	// head is identical on the branch and on main; only the stamp must have
	// landed.
	roiPath := "submodules/" + sel.Submodule.Name + "/" + repo.ROIFile
	head, err := r.Git.LastCommit(ctx, roiPath)
	if err != nil {
		return false, err
	}
	body, err := r.Git.Show(ctx, ref, planRel)
	if err != nil {
		return false, nil // no PLAN.md published to main -> not advanced
	}
	p, err := plan.Parse(body)
	if err != nil {
		return false, err
	}
	stamp := p.ROIStamp()
	return stamp != "" && strings.HasPrefix(head, stamp), nil
}

// racePeerOwnsTask is the claim-ttl-wallcap race guard: it reports whether a
// DIFFERENT, currently-ACTIVE session has claimed sel's task on the PUBLISHED
// main, read directly off that ref via `git show` — never merged into this
// honeybee's own worktree branch, so the check can never be confused with (or
// conflict against) this pass's own not-yet-published status-flip commit sitting
// uncommitted-to-main in the same worktree.
//
// The race (session-audit-013 F1, confirmed three times in one window: 243
// wasted turns, the largest single-pass total that series has measured): the
// unified claim protocol's heartbeat only refreshes at the TOP of a turn loop
// iteration, immediately before that turn's sess.Prompt call (see Run). Once a
// turn's local worktree shows the task done, the runner previously trusted that
// local read unconditionally and went straight to finish()'s publish — with NO
// re-check that this pass still owns the claim. So a pass whose tail — the
// CURRENT turn's own duration (turn timeouts default to 3x the default claim
// TTL: 180 vs 60 minutes, so a single slow turn can alone outlive the claim),
// or finish()'s own publishWithResolution conflict-retry sub-turns, which run
// with NO heartbeat refresh of their own — happens to run long enough since
// that last stamp can complete every one of its own steps (commit, push,
// status flip, zero warnings) while a peer's Claim()/Heartbeat() has ALREADY,
// and CORRECTLY per the exact same TTL, taken over the identical task and
// started (or finished) its own independent implementation. Neither side ever
// saw an error — exactly the "clean self-reported delivery, then a fresh
// redispatch of the identical task" shape the audit traced through
// PushBranchReconciled silently absorbing a live peer's branch under its
// documented-but-now-violated "only one live session at a time" assumption.
//
// Calling this immediately before trusting a local "done" as real, durable
// completion turns that silent race into a DETECTED, durably-warned Lost pass
// (the caller folds a positive result into the exact res.Lost handling the
// per-turn heartbeat's own ErrLost case already uses) instead of two sessions
// both silently believing they finished the same task. This is deliberately a
// separate, narrowly-scoped read rather than a reuse of Claimer.Heartbeat:
// Heartbeat's syncMain merges main INTO this worktree's branch and compares
// status against an expected `from`, which — called this late, AFTER our own
// turn already rewrote the local status — would either false-positive
// claim.ErrResolved on our OWN not-yet-published edit or spuriously conflict
// merging a peer's line change into our branch before we've even decided
// whether to keep going; a pure read of published main sidesteps both.
//
// Fails OPEN (false) on any uncertainty — no Publish wired (unit tests with no
// concept of a shared main), an unreadable ref, a task absent from the
// published plan (taskRemoved already owns genuine removal) — so a transient
// git hiccup can never falsely abort a good completion; only a POSITIVE,
// git-confirmed foreign active claim reports lost, mirroring
// bounceIfUnreachable's own fail-open contract.
func (r *Runner) racePeerOwnsTask(ctx context.Context, sel *selectt.Selection) bool {
	if r.Publish == nil {
		return false // no shared main to race against (unit tests / no-publish mode)
	}
	ref := "main"
	if r.Remote != "" {
		if err := r.Git.Fetch(ctx, r.Remote, "main"); err != nil {
			return false
		}
		ref = r.Remote + "/main"
	}
	body, err := r.Git.Show(ctx, ref, sel.Submodule.PlanRel())
	if err != nil {
		return false // no published PLAN.md to compare against: nothing to detect
	}
	p, err := plan.Parse(body)
	if err != nil {
		return false
	}
	t := p.Find(taskID(sel))
	if t == nil {
		return false // removed on main; taskRemoved's own guard owns this shape
	}
	return t.Session != "" && t.Session != r.Session && t.Active(r.now(), r.TTL)
}

// workChecklist enumerates a Work task's completion predicates each marked
// met/unmet: the PLAN.md status transitioned to a terminal/handoff state and the
// branch+task change doc exists under submodule docs/. The runner's own session/
// heartbeat stamp is NOT a completion signal (it is released separately), so it is
// not checked here. Its AND is exactly the old workDone predicate, so complete()
// (which ANDs the items) is byte-for-byte the same completion check it always was:
//   - task removed from PLAN.md         -> the terminal-status item is unmet;
//   - status NEEDS-HUMAN                 -> the single item is "escalation ready"
//     (a ready NEEDS-HUMAN completes without a doc, matching the prior early
//     return), so the doc line is intentionally omitted in that case;
//   - any other terminal status          -> terminal-status AND doc-present.
func (r *Runner) workChecklist(sel *selectt.Selection, branch string) ([]completionItem, error) {
	b, err := os.ReadFile(sel.Submodule.PlanPath())
	if err != nil {
		return nil, err
	}
	p, err := plan.Parse(string(b))
	if err != nil {
		return nil, err
	}
	doc, err := r.docPresent(sel, branch)
	if err != nil {
		return nil, err
	}
	docItem := completionItem{
		fmt.Sprintf("change doc present at submodules/%s/docs/%s-%s.md",
			sel.Submodule.Name, branch, sel.Task.ID),
		doc,
	}
	t := p.Find(sel.Task.ID)
	if t == nil {
		return []completionItem{
			{"task present in PLAN.md with a terminal status", false},
			docItem,
		}, nil
	}
	// Deliberate-yield completion (cross-dep-autonomy / convergence self-defer): a
	// work pass that DISCOVERS a missing prerequisite files it as a real task (in
	// this or a linked submodule) and links its own task to it via `beehive task
	// block`, which leaves this task TODO but now BLOCKED by that fresh dependency;
	// or a pass whose effect has not yet converged self-defers (TODO + a future
	// not_before). The selector only ever dispatches a work task whose deps are all
	// satisfied and whose not_before has elapsed, so a work pass observing its OWN
	// task as TODO-and-not-ready can only mean it just created that gate this session
	// — a legitimate, complete yield (the runner releases the claim; the selector
	// holds the task until the dep is DONE / the not_before elapses). Without this
	// the pass would spin to the idle-timeout, misflagged as a no-progress abort.
	//
	// A yield MUST ship a short change doc explaining WHY it yielded (which dep it
	// filed / why it deferred) — the same doc bar as any other completion, just
	// terse. And any blocking dependency MUST exist: taskYieldedBlocked returns an
	// error (fail-loud, never a silent complete) on a phantom dep, so a work pass can
	// never wedge its task behind a dependency that will never appear.
	if t.Status == plan.StatusTODO {
		if t.Cycles != sel.Task.Cycles {
			recorded, err := r.cycleRecorded(sel, t)
			return []completionItem{{"successful recurring cycle and next run committed with current-session evidence", recorded}}, err
		}
		yielded, err := r.taskYieldedBlocked(sel, p, t)
		if err != nil {
			return nil, err
		}
		if yielded {
			return []completionItem{
				{"work pass yielded: task left TODO, held by a real dependency or a future not_before", true},
				docItem,
			}, nil
		}
	}
	if t.Status == plan.NeedsHuman {
		return []completionItem{
			{"NEEDS-HUMAN escalation ready (--category + --reason set)", t.EscalationReady()},
		}, nil
	}
	// A work pass may NEVER set DONE: a task reaches DONE only via review approve
	// (NEEDS-REVIEW -> DONE) or arbitration. Accepting a work-set DONE is the door
	// the jellyfin runner-finalize walked through, closing a task while its
	// definition of done was unmet (docs/dod-verification-spec.md). Refuse it and
	// tell the agent to hand off for review instead.
	if t.Status == plan.Done {
		return []completionItem{
			{"work pass set DONE, which is FORBIDDEN — a work task reaches DONE only through review; set the status to NEEDS-REVIEW instead", false},
			docItem,
		}, nil
	}
	terminal := t.Status == plan.NeedsReview || t.Status == plan.NeedsArb
	return []completionItem{
		{"terminal STATUS set (NEEDS-REVIEW | NEEDS-ARBITRATION)", terminal},
		docItem,
	}, nil
}

// taskYieldedBlocked reports whether a work task, left TODO by its pass, is now
// held out of selection by an unmet dependency — the signal of a deliberate
// cross-dep yield (see workChecklist). It combines the two readiness layers the
// selector itself uses: the LOCAL half (p.Blocked — a same-plan dep absent or not
// DONE) and the CROSS-submodule half (the combined links+status graph — a
// qualified dep whose link is unauthorized or whose target task is not DONE). A
// graph read/parse error propagates (fail-closed): the pass then does NOT falsely
// complete on an unverifiable yield.
func (r *Runner) taskYieldedBlocked(sel *selectt.Selection, p *plan.Plan, t *plan.Task) (bool, error) {
	// A phantom dependency (names no real task) is never a legitimate yield: it can
	// never become DONE, so it would wedge this task forever while masquerading as a
	// clean dep-yield — the exact defect that stranded
	// flux:phantom-library-bluegreen-repin-gitea-images on the nonexistent
	// jellyfin:jellyfin-image-build. Fail LOUD (return an error so the pass does not
	// falsely complete) rather than accept it. Local (unqualified) deps resolve
	// against this plan; cross deps against the link graph.
	var g *selectt.Graph
	loadGraph := func() (*selectt.Graph, error) {
		if g == nil {
			gg, err := selectt.LoadEdges(r.Repo)
			if err != nil {
				return nil, err
			}
			g = gg
		}
		return g, nil
	}
	yielded := false
	for _, d := range t.Deps {
		if strings.Contains(d, ":") {
			gg, err := loadGraph()
			if err != nil {
				return false, err
			}
			st, exists := gg.TaskStatus(d)
			if !exists {
				return false, fmt.Errorf("work pass left task %s TODO blocked on cross-dependency %q, which names no existing task — file the real prerequisite (`beehive task add`) and link it (`beehive task block`); a dangling dependency would wedge this task forever", t.ID, d)
			}
			if !gg.CrossDepSatisfied(sel.Submodule.Name, d) {
				yielded = true // real, existing cross-dep not yet DONE (or link pending)
			}
			_ = st
			continue
		}
		dep := p.Task(d)
		if dep == nil {
			return false, fmt.Errorf("work pass left task %s TODO blocked on local dependency %q, which names no task in this plan — file the real prerequisite (`beehive task add`) and link it (`beehive task block`); a dangling dependency would wedge this task forever", t.ID, d)
		}
		if dep.Status != plan.StatusDone {
			yielded = true // real, existing local dep not yet DONE
		}
	}
	if yielded {
		return true, nil
	}
	// No unmet dependency held it. A future not_before is the other legitimate
	// self-defer gate (convergence wait): the selector holds a TODO task until its
	// not_before elapses, exactly like an unmet dep — but the wait is BOUNDED. Past
	// MaxDefers the effect is treated as non-converging and the pass must fail loud
	// so the next pass escalates to NEEDS-HUMAN instead of deferring forever.
	if !t.NotBefore.IsZero() && t.NotBefore.After(r.now()) {
		if t.Recurrence != 0 && (t.Defers != sel.Task.Defers+1 || !t.NotBefore.After(sel.Task.NotBefore)) {
			return false, fmt.Errorf("standing task %s must record a successful cycle or a new bounded defer, not merely move not_before", t.ID)
		}
		if t.Defers > plan.MaxDefers {
			return false, fmt.Errorf("work pass self-deferred task %s past the defer cap (deferred %d times, max %d): its effect has not converged — escalate to NEEDS-HUMAN (`beehive task human`) with the concrete blocker instead of deferring again", t.ID, t.Defers, plan.MaxDefers)
		}
		return true, nil
	}
	return false, nil
}

func (r *Runner) docPresent(sel *selectt.Selection, branch string) (bool, error) {
	dir := filepath.Join(sel.Submodule.Path, "docs")
	stem := branch + "-" + sel.Task.ID
	ents, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	for _, e := range ents {
		if !e.IsDir() && pathHasPrefix(e.Name(), stem) {
			return true, nil
		}
	}
	return false, nil
}

func pathHasPrefix(name, stem string) bool {
	return len(name) >= len(stem) && name[:len(stem)] == stem
}

// taskID is the stable id used in the change-doc stem and Context preamble.
func taskID(sel *selectt.Selection) string {
	switch sel.Kind {
	case selectt.Bootstrap, selectt.Reconcile:
		return string(sel.Kind)
	default:
		return sel.Task.ID
	}
}

// hasTask reports whether the selection carries a concrete PLAN task that must be
// claimed and heartbeated (Work/Review/Arbitrate). Bootstrap/Reconcile operate on
// PLAN.md itself and hold no task claim.
func hasTask(sel *selectt.Selection) bool {
	switch sel.Kind {
	case selectt.Work, selectt.Review, selectt.Arbitrate:
		return true
	default:
		return false
	}
}

// claimed reports whether the selection holds a claim the runner must heartbeat
// and release: every task-bearing kind plus the hive digest, whose HIVE_TASKS.md
// task is claimed like any PLAN task (one digest pass per hive at a time) but
// carries none of the submodule-task machinery hasTask gates (task card, DoD
// check, pointer pin, build env).
func claimed(sel *selectt.Selection) bool {
	return hasTask(sel) || sel.Kind == selectt.Digest
}

// syncWorktreeBase brings the submodule checkout to the tracked-branch tip
// before the code worktree branches off it, so a honeybee always starts from the
// live code instead of the (possibly stale) recorded pointer. It fetches the
// tracked branch (from .gitmodules submodule.<path>.branch, default "main") and
// hard-resets the checkout to origin/<branch>, then advances the beehive pointer
// to the synced tip by committing the bumped gitlink in the honeybee's beehive
// worktree (r.Git). That pointer move is reviewless: the tip already lives on the
// submodule's origin, so the bumped pointer never dangles. A no-remote checkout
// (single-host install, most tests) is a no-op: the recorded pointer stands and
// the worktree branches off HEAD as before.
// initLinkedSubmoduleCheckouts populates the sibling submodule checkouts named in a
// work task's cross-submodule dependencies (deps=<sm>:<id>) so the honeybee can READ
// its dependency's real code. A fresh `git worktree add` of the beehive repo leaves
// every sibling submodules/<sm>/repo an EMPTY gitlink — only the pass's OWN submodule
// is initialized at worktree-creation time. A dependent that then inspects an empty
// dependency tree draws false conclusions (the exact failure that turned a legitimate
// "wait for the dependency's effect to converge" into a bogus contradiction escalation:
// the honeybee could not see its cross-dep's committed code and fell back on stale
// narrative). Each named dependency submodule is checked out at its RECORDED gitlink —
// i.e. the commit the beehive pointer tracks on main, which is the dependency's landed
// (DONE) state — never re-synced to origin, so the honeybee reads exactly what its
// dependency committed.
//
// Best-effort per submodule: a sibling that cannot be checked out (offline, missing
// gitlink) logs a warning but NEVER aborts the pass — the honeybee can still verify a
// running effect against the live system. Only cross-submodule deps are handled; a bare
// local dep has no ":" and is skipped, as is the pass's own submodule (already set up).
func (r *Runner) initLinkedSubmoduleCheckouts(ctx context.Context, sel *selectt.Selection, absRoot string) {
	if len(sel.Task.Deps) == 0 {
		return
	}
	subs, err := r.Repo.Submodules()
	if err != nil {
		r.logConcise("[honeybee] warn: list submodules for cross-dep checkout: %v\n", err)
		return
	}
	byName := make(map[string]repo.Submodule, len(subs))
	for _, s := range subs {
		byName[s.Name] = s
	}
	seen := make(map[string]bool)
	for _, d := range sel.Task.Deps {
		tsm, _, ok := strings.Cut(strings.TrimSpace(d), ":")
		if !ok || tsm == "" || tsm == sel.Submodule.Name || seen[tsm] {
			continue
		}
		seen[tsm] = true
		sub, known := byName[tsm]
		if !known {
			r.logConcise("[honeybee] warn: cross-dep names unknown submodule %s; skipping checkout\n", tsm)
			continue
		}
		repoDir := sub.RepoDir()
		if isSourceCheckout(ctx, repoDir) {
			continue // already populated (shared object DB / prior init)
		}
		rel, relErr := filepath.Rel(absRoot, repoDir)
		if relErr != nil {
			r.logConcise("[honeybee] warn: resolve cross-dep submodule %s path: %v\n", tsm, relErr)
			continue
		}
		if _, uerr := r.Git.Run(ctx, "submodule", "update", "--init", "--", rel); uerr != nil {
			r.logConcise("[honeybee] warn: init cross-dep submodule %s checkout (dependency code unreadable this pass): %v\n", tsm, uerr)
			continue
		}
		r.logConcise("[honeybee] cross-dep submodule %s checked out at tracked gitlink for reading\n", tsm)
	}
}

func (r *Runner) syncWorktreeBase(ctx context.Context, wg *git.Repo, sub repo.Submodule, absRoot string) error {
	return r.pinPointerToTrackedTip(ctx, sub, absRoot)
}

// pinPointerToTrackedTip ENFORCES the submodule-pointer invariant: the
// superproject gitlink for sub MUST ALWAYS equal the tip of sub's configured
// tracked branch (.gitmodules submodule.<path>.branch, default "main") as it
// exists on the submodule's origin — NEVER a bee-<taskid> tip, never an
// intermediate merge parent, never any other commit. See
// docs/submodule-pointer-invariant.md.
//
// It is the ONLY writer of the gitlink for a submodule under the swarm: the
// runner calls it at work-pass start (so the code worktree branches off the live
// tracked tip) AND at every task-bearing completion just before publishing (so
// whatever the agent did in its checkout, the PUBLISHED pointer is re-derived
// from origin/<branch> — correcting any stray bee-tip an agent might have staged).
// A pointer that only ever names the tracked-branch tip can never dangle: the
// tracked tip is, by definition, present on origin, so `git submodule update`
// always resolves it and the primary tree stays healable.
//
// Self-contained: it (re)initializes the shared submodule checkout if a fresh
// hive worktree left it an empty gitlink, fetches origin/<branch>, hard-resets
// the checkout to that tip, and commits the gitlink (r.Git — the honeybee's
// beehive worktree). Idempotent: ErrNothing when the recorded pointer already
// equals the tip. A no-remote checkout (single-host install, most tests) has no
// origin to pin against, so it keeps the recorded pointer (local-sharing: every
// honeybee shares one object database, so "present locally" IS "shared").
func (r *Runner) pinPointerToTrackedTip(ctx context.Context, sub repo.Submodule, absRoot string) error {
	repoDir := sub.RepoDir()
	rel, err := filepath.Rel(absRoot, repoDir)
	if err != nil {
		return fmt.Errorf("resolve submodule %s path: %w", sub.Name, err)
	}
	// A fresh `git worktree add` of the beehive repo does NOT populate submodules,
	// so the checkout may be an empty gitlink; materialize it before reading its
	// remote/branch. (No-op when already checked out.)
	if !isSourceCheckout(ctx, repoDir) {
		if _, err := r.Git.Run(ctx, "submodule", "update", "--init", "--", rel); err != nil {
			return fmt.Errorf("init submodule %s checkout: %w", sub.Name, err)
		}
	}
	if !isSourceCheckout(ctx, repoDir) {
		return fmt.Errorf("submodule %s not checked out at %s", sub.Name, repoDir)
	}
	wg := git.New(repoDir)
	rem, err := wg.Remote(ctx)
	if err != nil {
		return fmt.Errorf("submodule %s remote: %w", sub.Name, err)
	}
	if rem == "" {
		return nil // no remote: nothing to pin against, keep the recorded pointer
	}
	branch := r.trackedBranch(ctx, rel)
	if err := wg.Fetch(ctx, rem, branch); err != nil {
		return fmt.Errorf("fetch submodule %s %s/%s: %w", sub.Name, rem, branch, err)
	}
	if err := wg.HardReset(ctx, rem+"/"+branch); err != nil {
		return fmt.Errorf("sync submodule %s to %s/%s: %w", sub.Name, rem, branch, err)
	}
	// Pin the beehive pointer to the tracked tip. Commit only the gitlink path so
	// unrelated working-tree state is untouched; ErrNothing means the recorded
	// pointer already matched the tip (nothing to move).
	tip, err := wg.RevParse(ctx, "HEAD")
	if err != nil {
		return fmt.Errorf("resolve %s tracked tip: %w", sub.Name, err)
	}
	msg := fmt.Sprintf("beehive: pin %s pointer to tracked tip %s (invariant: gitlink == origin/%s)", sub.Name, tip, branch)
	if err := r.Git.CommitPaths(ctx, msg, rel); err != nil && !errors.Is(err, git.ErrNothing) {
		return fmt.Errorf("commit pinned %s pointer: %w", sub.Name, err)
	}
	return nil
}

// trackedBranch returns the submodule's tracked branch from .gitmodules
// (submodule.<path>.branch), defaulting to "main" when the key is unset or
// .gitmodules is absent (e.g. a test's bare nested checkout).
func (r *Runner) trackedBranch(ctx context.Context, rel string) string {
	out, err := r.Git.Run(ctx, "config", "-f", ".gitmodules", "--get", "submodule."+rel+".branch")
	if err == nil {
		if b := strings.TrimSpace(out); b != "" {
			return b
		}
	}
	return "main"
}

// isSourceCheckout reports whether dir is the root of its OWN git work tree (a
// populated submodule checkout) rather than an empty gitlink. For an empty
// gitlink, `git rev-parse --show-toplevel` ascends to the parent superproject,
// so comparing the resolved top-level to dir correctly rejects it — preventing a
// `git worktree add` from corrupting the superproject.
func isSourceCheckout(ctx context.Context, dir string) bool {
	top, err := git.New(dir).Run(ctx, "rev-parse", "--show-toplevel")
	if err != nil || top == "" {
		return false
	}
	a, err1 := filepath.EvalSymlinks(top)
	b, err2 := filepath.EvalSymlinks(dir)
	if err1 != nil || err2 != nil {
		return top == dir
	}
	return a == b
}

// pushSourceBranch publishes the agent's source-branch commit to the submodule's
// origin so the bumped submodule pointer resolves for every other host/bee — a
// pointer naming a commit that lives only in this honeybee's local clone is
// worthless to peers. Best-effort: a missing remote is a no-op (local install),
// and a push failure is returned as a warning, never a hard run failure.
//
// Reconciliation for a stale-remote collision (session-audit-003 F-LIVE):
// bee-<taskid> is a disposable per-attempt ref reused verbatim across attempts,
// so a prior attempt that pushed the branch but never landed on main (a
// capped/abandoned pass, or one whose rejection cleanup did not run) leaves the
// name occupied by a DEAD ORPHAN commit. The new attempt's plain push is then
// rejected non-fast-forward. Never force-push and never delete the orphan
// (HONEYBEE.md's no-force-push invariant, AND doing so would make the orphan's
// commit unreachable for anyone who already recorded it): PushBranchReconciled
// fetches the orphan and folds it in with an ours-merge (keeps our tree, keeps
// the orphan reachable as an ancestor) so the retried push is a genuine
// fast-forward. The caller (landSourceBranch) is responsible for demoting the
// task when even reconciliation cannot land the commit — this function only
// reports the warning.
func (r *Runner) pushSourceBranch(ctx context.Context, wg *git.Repo, branch string) string {
	if wg == nil {
		return ""
	}
	rem, err := wg.Remote(ctx)
	if err != nil || rem == "" {
		return ""
	}
	if err := wg.PushBranchReconciled(ctx, rem, branch); err != nil {
		return fmt.Sprintf("source branch %s could not be pushed to %s, even after reconciling a divergent dead orphan (%v); the submodule pointer will dangle until pushed", branch, rem, err)
	}
	return ""
}

// landSourceBranch pushes (reconciling any dead orphan; see pushSourceBranch)
// the Work task's implementer commit to the submodule's origin. On success it
// returns ("", false, nil): the caller proceeds to report the task complete
// exactly as before. On a push that still cannot be made to land, it demotes
// the task from NEEDS-REVIEW back to a workable status (TODO, or NEEDS-HUMAN
// past the reject limit) and publishes that correction itself via
// demoteUnpushed, returning (warning, true, nil) so the caller reports the pass
// as NOT completed instead of a phantom done — the runner must never leave a
// task NEEDS-REVIEW pointing at a commit no reviewer can reach (session-
// audit-003 F-LIVE). Non-Work passes and a nil wg return ("", false, nil).
// A push failure on a task that is NOT (or no longer) NEEDS-REVIEW — outside
// this guard's owned shape, e.g. an agent set a terminal status other than
// NEEDS-REVIEW, or a peer already resolved it — returns (warning, false, nil):
// the caller still SEES the warning but is never falsely told a demotion
// happened when demoteUnpushed correctly no-op'd. Only a failure to even
// DEMOTE a genuinely-NEEDS-REVIEW stranded task (expected to be exceedingly
// rare — e.g. a filesystem or git-repository fault) is a hard error: falling
// through to report the pass complete in that case would be the exact
// phantom-done this guard exists to prevent.
func (r *Runner) landSourceBranch(ctx context.Context, sel *selectt.Selection, wg *git.Repo, branch string) (warning string, demoted bool, err error) {
	if sel.Kind != selectt.Work {
		return "", false, nil
	}
	w := r.pushSourceBranch(ctx, wg, branch)
	if w == "" {
		return "", false, nil
	}
	reason := fmt.Sprintf("task %s's implementer commit could not be landed on the submodule origin: %s", taskID(sel), w)
	ok, derr := r.demoteUnpushed(ctx, sel, reason)
	if derr != nil {
		return "", false, fmt.Errorf("%s; demoting the stranded task ALSO failed (task left NEEDS-REVIEW at an unreachable commit): %w", reason, derr)
	}
	if !ok {
		return reason, false, nil
	}
	return reason + "; demoted back to a workable status instead of leaving it NEEDS-REVIEW at an unreachable commit", true, nil
}

// demoteUnpushed corrects a Work task this run just drove to NEEDS-REVIEW
// (already published to main by finish()) back to a workable status when its
// implementer commit could not be durably landed on the submodule's origin. It
// commits AND publishes the correction itself via Claimer.Strand — finish()
// already ran, so there is no LATER publish in this turn to piggyback on — so
// main never keeps showing NEEDS-REVIEW at an unreachable commit past this one
// correction. Returns demoted=false (no-op, no publish, nil error) when the
// task is not (or no longer) NEEDS-REVIEW: the shape this guard owns; anything
// else (e.g. a peer already resolved it) is left alone rather than fought —
// the caller (landSourceBranch) uses this bool to tell a real demotion from a
// no-op, never conflating the two.
func (r *Runner) demoteUnpushed(ctx context.Context, sel *selectt.Selection, reason string) (demoted bool, err error) {
	if st, err := r.taskStatus(sel); err != nil || st != plan.StatusReview {
		return false, nil
	}
	cl := &claim.Claimer{
		Repo: r.Repo, Sub: sel.Submodule, Git: r.Git, TTL: r.TTL, Now: r.Now,
		Session: r.Session, Publish: r.Publish, Remote: r.Remote,
	}
	limit := r.RejectLimit
	if limit <= 0 {
		limit = 3
	}
	if _, err := cl.Strand(ctx, sel.Task.ID, reason, limit); err != nil {
		return false, err
	}
	if err := r.publish(ctx); err != nil {
		return false, err
	}
	return true, nil
}

// finalizeIfAlreadyMerged is the Review-dispatch-side SYMMETRIC counterpart to
// bounceIfUnreachable (session-audit-005 F-1): a review's two effects are not
// atomic — it (1) merges bee-<taskid> into the submodule's tracked main and
// pushes (durable, irreversible), then (2) commits the hive-layer bookkeeping
// (gitlink bump + PLAN.md NEEDS-REVIEW -> DONE) for the runner to land.
// Interrupted between them, the code is merged-and-DONE at origin while the
// hive PLAN still reads NEEDS-REVIEW at the PRE-merge pointer, so the runner
// re-selects the task and spawns a WHOLE second review just to re-discover the
// merge (observed live: delivery-traceability's review re-fetched/re-tested/
// re-diffed an already-merged task to byte-identity across 58 turns, only to
// flip DONE). bounceIfUnreachable handles the OPPOSITE shape (recorded pointer
// reachable NOWHERE); here the pointer IS an ancestor of tracked main, so that
// guard correctly does not fire and a redundant review would be dispatched
// instead — this guard closes that gap.
//
// Resolves the task's recorded submodule pointer identically to
// bounceIfUnreachable (`git rev-parse HEAD:submodules/<sm>/repo` on this
// honeybee's own freshly branched worktree — the exact commit a Work pass
// bumped the gitlink to) purely as a sanity precondition (this submodule does
// have a tracked pointer at all); that ambient value is NEVER what ancestry is
// tested against (review-finalize-branch-ancestor-gap, ui-audit-008) — see
// below. Before trusting ancestry at all, confirms branch (bee-<taskid>) is a
// REAL, resolvable ref AND captures its OWN tip: reclaimSourceBranch's own
// sg.LsRemoteBranch (a live ls-remote query, no fetch) in remote mode, or a
// direct local-ref lookup (sg.RevParse("refs/heads/"+branch), the same idiom
// sweep.go's resolveRef uses) in local-sharing mode. This gate matters because
// a ZERO-code-diff work pass (every session-audit-NNN task, by design — a
// diagnose-only pass never bumps the gitlink) never creates or pushes
// bee-<taskid> at all, yet leaves the recorded pointer identical to (hence
// trivially an ancestor of) tracked main — sg.CommitReachable
// (bounceIfUnreachable's check) cannot rule this out either, since an unmoved
// pointer is trivially "reachable" too: the exact triviality that also defeats
// IsAncestor. Only once branch resolves somewhere does this check
// git.Repo.IsAncestor of branch's OWN resolved tip (never the ambient
// beehive-layer gitlink pointer above) against the submodule's tracked
// branch: origin/<branch> in remote mode (fetched fresh, alongside an
// explicit fetch of bee-<taskid> itself — reclaimSourceBranch's identical
// two-fetch idiom — since sourceBranchExists's ls-remote is a live query only
// and never transfers objects, so the tip it reports is not yet resolvable in
// this checkout without it), or the local <branch> ref directly in
// local-sharing mode (a shared checkout with no remote — no mode flag, derived
// from remotes exactly like bounceIfUnreachable/CommitReachable, and already
// locally resolvable with no fetch needed). Testing branch's own tip (not the
// ambient pointer) matters because the single shared gitlink path only ever
// records whichever task's Work pass most recently bumped IT — once ANY other
// task on this submodule lands after this one, the ambient pointer no longer
// names this task's commit at all, so testing it is testing an unrelated
// value that can easily already be an ancestor of tracked main for reasons
// having nothing to do with THIS task ever being merged (confirmed live:
// commit-sha-deep-links, session-transcript-rendered-toc, and
// breadcrumb-nav-trail all had a real, resolvable bee-<taskid> whose own tip
// was NOT an ancestor of tracked main, yet the ambient-pointer check had
// wrongly passed). Submodule main only ever advances via an APPROVED review
// merge, so ancestry-of-main (once bee-<taskid> is confirmed real AND it is
// specifically ITS tip being tested) can only follow a prior approval:
// auto-finalizing is safe — it completes interrupted bookkeeping, it never
// approves anything itself, and it never fires on genuinely pending work (not
// yet an ancestor) NOR on a task whose implementer branch never existed. On a
// positive match it syncs THIS pass's own private submodule checkout to the
// tracked branch's current tip (git.Repo.HardReset, mirroring
// syncWorktreeBase) and transitions the task straight to DONE with a terse
// note via Claimer.FinalizeAlreadyMerged, whose CommitPaths bumps the
// beehive-layer gitlink by reading that now-synced checkout HEAD (a gitlink
// staged any other way, e.g. `update-index --cacheinfo` without moving the
// checkout, is silently overwritten the moment anything re-`git add`s the
// path) and commits AND publishes immediately, mirroring BounceUnreachable —
// this runs before any session/turn loop exists.
//
// Returns finalized=true only once that correction has actually landed. Any
// uncertainty (no recorded gitlink to check, the submodule checkout cannot be
// initialized here, a configured remote errors reaching it, bee-<taskid>
// resolves nowhere, or the ancestry check itself errors — e.g. the recorded
// sha does not even exist locally, bounceIfUnreachable's shape, not this
// guard's) returns (false, err) or, for a plain absent branch, (false, nil):
// the caller falls through to the reachability guard / normal dispatch rather
// than risk a false finalize of a genuinely pending — or never attempted —
// review.
// recordReviewedCommit durably stamps the submodule commit a just-completed
// Work pass handed to review onto the task, so a later pass can recognize the
// work as already-merged-into-tracked-main even after the disposable
// bee-<taskid> branch is reclaimed or reused (finalizeIfMergedByRecord). It
// runs only for a Work pass whose published status is NEEDS-REVIEW; every other
// kind/state is a no-op. Best-effort: it returns a warning string, never a hard
// error, so a failed record never blocks completion — finalize still has its
// branch-based check (finalizeIfAlreadyMerged) as a fallback.
//
// It records the task's OWN bee-<taskid> branch tip (resolved via the SAME
// sourceBranchExists idiom finalizeIfAlreadyMerged uses), NOT the ambient
// beehive-layer gitlink `HEAD:submodules/<sm>/repo`. This distinction is the
// whole point of the record and was the subject of a silent-corruption bug
// (record-review-commit-ambient-pointer): the single shared gitlink path only
// ever names whichever task's Work pass most recently bumped IT, so on a busy
// submodule (many concurrent passes racing one gitlink) `HEAD:rel` frequently
// resolves to a SIBLING task's already-merged commit — an ancestor of tracked
// main for reasons having nothing to do with THIS task ever being merged.
// finalizeIfMergedByRecord then trivially "proves" that sibling sha merged and
// flips the task DONE while its real work (the bee-<taskid> tip) is never
// merged. Recording the branch's own tip keeps ReviewCommit genuinely
// task-specific, exactly the invariant finalizeIfMergedByRecord's safety
// argument depends on. This runs only after landSourceBranch has pushed the
// branch (a demoted/unpushed pass returns before reaching here), so the branch
// resolves: origin/bee-<taskid> via ls-remote in remote mode, or the local
// refs/heads/bee-<taskid> (a worktree branch, visible in the shared ref store)
// in local-sharing mode. If it does NOT resolve, fail open — record nothing and
// let the branch-based finalizeIfAlreadyMerged / normal review dispatch handle
// it, never a wrong sha.
func (r *Runner) recordReviewedCommit(ctx context.Context, sel *selectt.Selection, branch, absRoot string, cl *claim.Claimer) string {
	if sel.Kind != selectt.Work || !hasTask(sel) {
		return ""
	}
	st, err := r.taskStatus(sel)
	if err != nil || st != plan.StatusReview {
		return ""
	}
	repoDir := sel.Submodule.RepoDir()
	if !isSourceCheckout(ctx, repoDir) {
		return fmt.Sprintf("could not record reviewed commit for %s: submodule %s not checked out at %s", sel.Task.ID, sel.Submodule.Name, repoDir)
	}
	sg := git.New(repoDir)
	rem, err := sg.Remote(ctx)
	if err != nil {
		return fmt.Sprintf("could not record reviewed commit for %s: %v", sel.Task.ID, err)
	}
	// The task's OWN bee-<taskid> tip — never the ambient shared gitlink pointer.
	sha, exists, err := r.sourceBranchExists(ctx, sg, rem, branch)
	if err != nil {
		return fmt.Sprintf("could not record reviewed commit for %s: resolving %s: %v", sel.Task.ID, branch, err)
	}
	if !exists || sha == "" {
		// Fail open: no branch to name means no task-specific sha to record.
		// finalizeIfAlreadyMerged (branch-based) / normal review dispatch cover it.
		return fmt.Sprintf("could not record reviewed commit for %s: source branch %s did not resolve", sel.Task.ID, branch)
	}
	if err := cl.RecordReviewCommit(ctx, sel.Task.ID, sha); err != nil {
		return fmt.Sprintf("could not record reviewed commit for %s: %v", sel.Task.ID, err)
	}
	return ""
}

// finalizeIfMergedByRecord is the durable-record counterpart to
// finalizeIfAlreadyMerged (lost-work-durable-fix). finalizeIfAlreadyMerged can
// only recognize an interrupted-review merge WHILE the bee-<taskid> branch still
// resolves somewhere — but the same successful merge that lands the commit on
// tracked main also reclaims that branch, and a later reworked attempt reuses the
// name at a different tip. Once the branch is gone/moved, finalizeIfAlreadyMerged
// falls through and recoverIfLost (which also only checks the branch) misreads the
// vanished branch as lost work, looping the task forever — escalating to
// NEEDS-HUMAN once attempts pass the limit (observed live: phantom-library
// m14-per-user-rig). This guard closes that gap using the task's OWN durably
// recorded reviewed commit (plan.Task.ReviewCommit, stamped by recordReviewedCommit
// the moment the Work pass landed NEEDS-REVIEW) INSTEAD of the branch: if that
// recorded sha is an ancestor of the submodule's tracked main, the work WAS merged
// — complete the interrupted bookkeeping to DONE, no branch and no re-review
// required.
//
// Safe for the same reason finalizeIfAlreadyMerged is: submodule main advances
// ONLY via an approved review merge, so ancestry-of-main of THIS task's own
// recorded commit can only follow a prior approval. The recorded sha is
// task-specific (never the ambient shared gitlink pointer, whose triviality
// finalizeIfAlreadyMerged's sourceBranchExists gate exists to dodge), so it cannot
// be trivially-an-ancestor for reasons unrelated to this task. Fails OPEN on any
// uncertainty — no record, submodule not checked out here, a remote error, or the
// recorded sha not even resolvable (so a merge cannot be proven) — returning
// (false, err)/(false, nil) so the caller falls through to the branch-based guards
// and normal dispatch; a genuinely pending or truly lost task is never wrongly
// finalized. Handles a NEEDS-REVIEW or NEEDS-ARBITRATION task.
func (r *Runner) finalizeIfMergedByRecord(ctx context.Context, sel *selectt.Selection, absRoot string) (bool, error) {
	sha := sel.Task.ReviewCommit
	if sha == "" {
		return false, nil
	}
	repoDir := sel.Submodule.RepoDir()
	rel, err := filepath.Rel(absRoot, repoDir)
	if err != nil {
		return false, err
	}
	if _, err := r.Git.RevParse(ctx, "HEAD:"+rel); err != nil {
		return false, fmt.Errorf("resolve submodule %s pointer: %w", sel.Submodule.Name, err)
	}
	if !isSourceCheckout(ctx, repoDir) {
		if _, err := r.Git.Run(ctx, "submodule", "update", "--init", "--", rel); err != nil {
			return false, err
		}
	}
	if !isSourceCheckout(ctx, repoDir) {
		return false, fmt.Errorf("submodule %s not checked out at %s", sel.Submodule.Name, repoDir)
	}
	sg := git.New(repoDir)
	rem, err := sg.Remote(ctx)
	if err != nil {
		return false, err
	}
	tracked := r.trackedBranch(ctx, rel)
	trackedRef := tracked
	if rem != "" {
		// Fetch tracked main so the ancestry check sees the latest tip AND so the
		// recorded commit's object is present locally when it lives only on main.
		if err := sg.Fetch(ctx, rem, tracked); err != nil {
			return false, err
		}
		trackedRef = rem + "/" + tracked
	}
	merged, err := sg.IsAncestor(ctx, sha, trackedRef)
	if err != nil || !merged {
		// err: the recorded sha is not even resolvable here (a merge cannot be
		// proven) — fail open. !merged: genuinely not on tracked main yet — fall
		// through to the branch-based guards / normal dispatch.
		return false, err
	}
	// review-revert-content-finalize-fix: ancestry alone is NOT proof the delivered
	// work still exists — a revert-after-merge keeps the reviewed commit reachable
	// while deleting/overwriting every file it delivered. Verify the reviewed TREE
	// actually survives on trackedRef before ever finalizing DONE from this shortcut;
	// see contentReverted's doc comment for the exact check.
	reverted, changed, cerr := r.contentReverted(ctx, sg, sha, trackedRef)
	if cerr != nil {
		return false, cerr
	}
	if reverted {
		reason := fmt.Sprintf(
			"recorded reviewed commit %s is an ancestor of tracked %s, but its delivered content no longer "+
				"matches there (reverted/overwritten paths: %s) — reopening for rework instead of finalizing "+
				"DONE on bare ancestry",
			sha, tracked, strings.Join(changed, ", "))
		return r.reopenReverted(ctx, sel, reason)
	}
	// Merged: sync THIS pass's private submodule checkout to the tracked tip so the
	// gitlink bump (FinalizeAlreadyMerged -> CommitPaths) records the real HEAD,
	// exactly as finalizeIfAlreadyMerged does.
	if err := sg.HardReset(ctx, trackedRef); err != nil {
		return false, fmt.Errorf("sync submodule %s to %s: %w", sel.Submodule.Name, trackedRef, err)
	}
	tip, err := sg.RevParse(ctx, "HEAD")
	if err != nil {
		return false, err
	}
	// review-revert-content-finalize-fix: the content survives — now run the task's
	// OWN definition-of-done `Check:` on the tracked tree, exactly as a normal review
	// approve does before ever stamping DONE. A `check=none` task is exempt.
	if check := sel.Task.Check(); check != "" && !sel.Task.CheckNone {
		o, cerr := r.runCheckIn(ctx, sel, check, repoDir)
		if cerr != nil {
			var pv policyViolationError
			if errors.As(cerr, &pv) {
				return false, cerr
			}
			return false, fmt.Errorf("finalize-if-merged-by-record: running DoD check for %s: %w", sel.Task.ID, cerr)
		}
		if o.exitErr {
			reason := fmt.Sprintf(
				"recorded reviewed commit %s is merged into tracked %s (%s) but the task's Check: %q failed on "+
					"the tracked tree: %s — reopening for rework instead of finalizing DONE without running it",
				sha, tracked, tip, check, o.out)
			return r.reopenReverted(ctx, sel, reason)
		}
	}
	note := fmt.Sprintf(
		"recorded reviewed commit %s already merged into tracked %s (%s) by a prior interrupted review; runner-finalized DONE (no re-review, branch not required)",
		sha, tracked, tip)
	cl := &claim.Claimer{
		Repo: r.Repo, Sub: sel.Submodule, Git: r.Git, TTL: r.TTL, Now: r.Now,
		Session: r.Session, Publish: r.Publish, Remote: r.Remote,
	}
	commits, docAbs, docRel := r.finalizeCommitRecord(sel, absRoot, sha)
	if err := cl.FinalizeAlreadyMerged(ctx, sel.Task.ID, rel, note, commits, docAbs, docRel); err != nil {
		return false, err
	}
	return true, nil
}

// contentReverted implements the review-revert-content-finalize-fix contract's
// content-survives test: ancestry (git merge-base --is-ancestor) proves the
// reviewed commit tip stays reachable in trackedRef's history, but says NOTHING
// about whether the files it delivered still exist there — a
// `Revert "Merge branch bee-<taskid>"` (the live flux:omada-ingress-tls shape)
// deletes every delivered file while leaving the original merge commit an
// ancestor of main, so ancestry alone reads green with the effect gone. This
// resolves the files tip's OWN commit(s) changed (tip vs its first parent — the
// delivered diff) and reports whether ANY of those exact paths differ between tip
// and trackedRef (deleted, restored, or otherwise overwritten since). An empty
// delivered-file set (e.g. a doc-only/no-op commit) is vacuously not reverted.
// Fails CLOSED on a git error (never silently treats an unreadable tree as safe).
func (r *Runner) contentReverted(ctx context.Context, sg *git.Repo, tip, trackedRef string) (reverted bool, changed []string, err error) {
	out, err := sg.Run(ctx, "diff", "--name-only", tip+"^", tip)
	if err != nil {
		// tip has no resolvable parent (a root commit) or some other git failure —
		// fall back to treating the WHOLE tree at tip as delivered.
		out, err = sg.Run(ctx, "ls-tree", "-r", "--name-only", tip)
		if err != nil {
			return false, nil, fmt.Errorf("content-reverted: listing files delivered by %s: %w", tip, err)
		}
	}
	var files []string
	for _, line := range strings.Split(out, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			files = append(files, line)
		}
	}
	if len(files) == 0 {
		return false, nil, nil
	}
	args := append([]string{"diff", "--name-only", tip, trackedRef, "--"}, files...)
	diffOut, err := sg.Run(ctx, args...)
	if err != nil {
		return false, nil, fmt.Errorf("content-reverted: diffing delivered paths %s..%s: %w", tip, trackedRef, err)
	}
	var changedPaths []string
	for _, line := range strings.Split(diffOut, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			changedPaths = append(changedPaths, line)
		}
	}
	return len(changedPaths) > 0, changedPaths, nil
}

// reopenReverted re-opens a NEEDS-REVIEW/NEEDS-ARBITRATION task whose merge
// survives ancestry but whose delivered content was reverted/overwritten (or
// whose Check: fails on the tracked tree) — the review-revert-content-finalize-fix
// contract's `ReopenReverted`: never finalize DONE on bare ancestry, but also
// never silently drop the task. Reuses claim.Claimer.RecoverLostWork's exact
// attempts/limit escalation (reset to TODO under the limit, NEEDS-HUMAN past it) —
// the same bounded-reopen mechanism already governs an unrecoverable lost-work
// shape, and a reverted-content shape is symmetric: real prior work exists but is
// no longer usable as-is, so the task goes back for rework rather than looping
// this shortcut forever. Always returns true (the task WAS handled — recovered or
// escalated) unless the recovery write itself errors.
func (r *Runner) reopenReverted(ctx context.Context, sel *selectt.Selection, reason string) (bool, error) {
	cl := &claim.Claimer{
		Repo: r.Repo, Sub: sel.Submodule, Git: r.Git, TTL: r.TTL, Now: r.Now,
		Session: r.Session, Publish: r.Publish, Remote: r.Remote,
	}
	limit := r.RejectLimit
	if limit <= 0 {
		limit = 3
	}
	if err := cl.RecoverLostWork(ctx, sel.Task.ID, reason, limit); err != nil {
		return false, err
	}
	return true, nil
}

// finalizeCommitRecord resolves the commit set + change-doc paths a
// runner-finalized already-merged review should stamp. It PREFERS the doc's
// existing Beehive-Commits header (the Work pass's authoritative record of the
// real session commits) so a multi-commit task keeps its full set; it falls back
// to the single proven-merged sha when the doc has no usable header. Without this
// the finalize path left commits=none on a task that genuinely shipped code.
func (r *Runner) finalizeCommitRecord(sel *selectt.Selection, absRoot, mergedSha string) (commits []string, docAbs, docRel string) {
	commits = []string{mergedSha}
	fsPath, rel, ok := changeDocPath(sel, absRoot)
	if !ok {
		return commits, "", ""
	}
	if b, err := os.ReadFile(fsPath); err == nil {
		if shas, has := plan.ParseDocCommits(string(b)); has && len(shas) > 0 {
			commits = shas
		}
	}
	return commits, fsPath, rel
}

func (r *Runner) finalizeIfAlreadyMerged(ctx context.Context, sel *selectt.Selection, branch, absRoot string) (bool, error) {
	repoDir := sel.Submodule.RepoDir()
	rel, err := filepath.Rel(absRoot, repoDir)
	if err != nil {
		return false, err
	}
	if _, err := r.Git.RevParse(ctx, "HEAD:"+rel); err != nil {
		return false, fmt.Errorf("resolve submodule %s pointer: %w", sel.Submodule.Name, err)
	}
	if !isSourceCheckout(ctx, repoDir) {
		if _, err := r.Git.Run(ctx, "submodule", "update", "--init", "--", rel); err != nil {
			return false, err
		}
	}
	if !isSourceCheckout(ctx, repoDir) {
		return false, fmt.Errorf("submodule %s not checked out at %s", sel.Submodule.Name, repoDir)
	}
	sg := git.New(repoDir)
	rem, err := sg.Remote(ctx)
	if err != nil {
		return false, err
	}
	branchTip, exists, err := r.sourceBranchExists(ctx, sg, rem, branch)
	if err != nil || !exists {
		return false, err
	}
	tracked := r.trackedBranch(ctx, rel)
	trackedRef := tracked
	if rem != "" {
		// Fetch the tracked main (so the ancestry check sees the latest, incl. a
		// just-merged approval) and the source branch itself (so branchTip — so
		// far only a live ls-remote-advertised sha, never transferred by
		// sourceBranchExists's existence check — actually resolves locally).
		// Mirrors reclaimSourceBranch's identical two-fetch idiom.
		if err := sg.Fetch(ctx, rem, tracked); err != nil {
			return false, err
		}
		if err := sg.Fetch(ctx, rem, branch); err != nil {
			return false, err
		}
		trackedRef = rem + "/" + tracked
	}
	merged, err := sg.IsAncestor(ctx, branchTip, trackedRef)
	if err != nil || !merged {
		return false, err
	}
	// review-revert-content-finalize-fix: ancestry alone does not prove the
	// delivered work still exists — a revert-after-merge keeps branchTip reachable
	// while deleting/overwriting every file it delivered. Verify the reviewed TREE
	// actually survives on trackedRef before ever finalizing DONE from this
	// shortcut; see contentReverted's doc comment for the exact check.
	reverted, changed, cerr := r.contentReverted(ctx, sg, branchTip, trackedRef)
	if cerr != nil {
		return false, cerr
	}
	if reverted {
		reason := fmt.Sprintf(
			"bee-%s (%s) is an ancestor of tracked %s, but its delivered content no longer matches there "+
				"(reverted/overwritten paths: %s) — reopening for rework instead of finalizing DONE on bare "+
				"ancestry",
			sel.Task.ID, branchTip, tracked, strings.Join(changed, ", "))
		return r.reopenReverted(ctx, sel, reason)
	}
	// The recorded pointer is already folded into tracked main: sync THIS pass's
	// own (private, per-pass) submodule checkout to that tip — exactly
	// syncWorktreeBase's pattern — so the beehive-layer gitlink bump below
	// (Claimer.FinalizeAlreadyMerged -> CommitPaths) reads the checkout's real,
	// now-matching HEAD. Staging a gitlink any other way (e.g. directly via
	// `update-index --cacheinfo` without moving the checkout) is silently
	// overwritten the moment anything re-`git add`s the path, because git always
	// re-reads a live nested checkout's OWN HEAD when staging its gitlink —
	// there is no such thing as a gitlink stage that survives independent of the
	// checkout's actual state.
	if err := sg.HardReset(ctx, trackedRef); err != nil {
		return false, fmt.Errorf("sync submodule %s to %s: %w", sel.Submodule.Name, trackedRef, err)
	}
	tip, err := sg.RevParse(ctx, "HEAD")
	if err != nil {
		return false, err
	}
	// review-revert-content-finalize-fix: the content survives — now run the task's
	// OWN definition-of-done `Check:` on the tracked tree, exactly as a normal
	// review approve does before ever stamping DONE. A `check=none` task is exempt.
	if check := sel.Task.Check(); check != "" && !sel.Task.CheckNone {
		o, cerr := r.runCheckIn(ctx, sel, check, repoDir)
		if cerr != nil {
			var pv policyViolationError
			if errors.As(cerr, &pv) {
				return false, cerr
			}
			return false, fmt.Errorf("finalize-if-already-merged: running DoD check for %s: %w", sel.Task.ID, cerr)
		}
		if o.exitErr {
			reason := fmt.Sprintf(
				"bee-%s is merged into tracked %s (%s) but the task's Check: %q failed on the tracked tree: %s "+
					"— reopening for rework instead of finalizing DONE without running it",
				sel.Task.ID, tracked, tip, check, o.out)
			return r.reopenReverted(ctx, sel, reason)
		}
	}
	note := fmt.Sprintf(
		"already merged into tracked %s (%s) by a prior interrupted review; runner-finalized DONE (no re-review)",
		tracked, tip)
	cl := &claim.Claimer{
		Repo: r.Repo, Sub: sel.Submodule, Git: r.Git, TTL: r.TTL, Now: r.Now,
		Session: r.Session, Publish: r.Publish, Remote: r.Remote,
	}
	commits, docAbs, docRel := r.finalizeCommitRecord(sel, absRoot, branchTip)
	if err := cl.FinalizeAlreadyMerged(ctx, sel.Task.ID, rel, note, commits, docAbs, docRel); err != nil {
		return false, err
	}
	return true, nil
}

// sourceBranchExists reports whether branch (bee-<taskid>) is a REAL,
// resolvable ref for this task's OWN attempt — the gate finalizeIfAlreadyMerged
// applies before ever trusting IsAncestor — and, when it is, ALSO returns
// branch's own resolved tip sha so the caller can test ancestry against THAT
// (review-finalize-branch-ancestor-gap): the caller's ambient beehive-layer
// gitlink pointer is a SEPARATE value (whichever task's Work pass most
// recently bumped the single shared gitlink path for this submodule) that can
// easily already be an ancestor of tracked main for reasons having nothing to
// do with THIS branch ever being merged, so discarding this resolution (as a
// bare bool) and re-testing the ambient pointer instead reopens exactly the
// triviality this gate exists to close. A genuine (if interrupted) review
// merge always has a real bee-<taskid> ref behind it (a Work pass's worktree
// branch, pushed to origin in remote mode); a ZERO-code-diff work pass (every
// session-audit-NNN task, by design) never creates or pushes one at all, yet
// leaves the recorded gitlink identical to — hence trivially an ancestor of —
// tracked main. Mirrors reclaimSourceBranch's mode split: remote mode reuses
// its exact sg.LsRemoteBranch plumbing (a live ls-remote query, no fetch —
// the returned tip is not yet resolvable in this checkout's own object
// database until the caller separately fetches branch, exactly like
// reclaimSourceBranch does); local-sharing mode (rem == "", every honeybee on
// the host sharing one checkout) looks the ref up directly via
// sg.RevParse("refs/heads/"+branch) — the same idiom sweep.go's resolveRef
// closure uses — since a real source branch there is always a plain local
// ref, already resolvable with no fetch, never something a fetch could
// produce. Returns ("", false, nil) — never an error — for a branch that
// simply does not exist either way, so the caller treats "never existed"
// exactly like "not yet merged": fall through to normal dispatch.
func (r *Runner) sourceBranchExists(ctx context.Context, sg *git.Repo, rem, branch string) (string, bool, error) {
	if rem == "" {
		tip, err := sg.RevParse(ctx, "refs/heads/"+branch)
		if err != nil {
			return "", false, nil
		}
		return tip, true, nil
	}
	tip, err := sg.LsRemoteBranch(ctx, rem, branch)
	if err != nil {
		return "", false, err
	}
	return tip, tip != "", nil
}

// bounceIfUnreachable is the Review-dispatch-side half of the F-LIVE fix: it
// verifies the task's REVIEWABLE COMMIT — the specific sha the submodule
// pointer (gitlink) is recorded at, which a Work pass bumps as part of
// completing to NEEDS-REVIEW — is reachable somewhere this host can see
// (git.Repo.CommitReachable: already in the submodule's own object database,
// or the bee-<taskid> branch fetched from a configured remote; never a doomed
// `fetch origin` against a shared checkout with no remote). Checking the
// SPECIFIC sha (not just whether bee-<taskid> resolves to SOMETHING) matters:
// the F-LIVE failure mode leaves that branch name resolving to the WRONG
// commit — a dead orphan from a prior attempt — while the actually-recorded
// implementer commit is what is missing; a plain branch-existence check would
// miss it. If unreachable, bounces the task straight to NEEDS-ARBITRATION with
// a concrete reason via Claimer.BounceUnreachable (commits AND publishes
// immediately — this runs before any session/turn loop exists). Returns
// bounced=true only once that correction has actually landed. Any uncertainty
// (no recorded gitlink to check, the submodule checkout cannot be initialized
// here, or a configured remote errors reaching it) returns (false, err): the
// caller falls back to dispatching the review normally rather than risk a
// false bounce of a good task.
func (r *Runner) bounceIfUnreachable(ctx context.Context, sel *selectt.Selection, branch, absRoot string) (bool, error) {
	repoDir := sel.Submodule.RepoDir()
	rel, err := filepath.Rel(absRoot, repoDir)
	if err != nil {
		return false, err
	}
	// The submodule pointer recorded on THIS honeybee's beehive worktree HEAD
	// (freshly branched off the just-published main before any turn has run) is
	// the reviewable commit: a Work pass bumps this gitlink, alongside the
	// PLAN.md flip to NEEDS-REVIEW, as part of the SAME merge to main.
	sha, err := r.Git.RevParse(ctx, "HEAD:"+rel)
	if err != nil {
		return false, fmt.Errorf("resolve submodule %s pointer: %w", sel.Submodule.Name, err)
	}
	if !isSourceCheckout(ctx, repoDir) {
		if _, err := r.Git.Run(ctx, "submodule", "update", "--init", "--", rel); err != nil {
			return false, err
		}
	}
	if !isSourceCheckout(ctx, repoDir) {
		return false, fmt.Errorf("submodule %s not checked out at %s", sel.Submodule.Name, repoDir)
	}
	sg := git.New(repoDir)
	rem, err := sg.Remote(ctx)
	if err != nil {
		return false, err
	}
	reachable, err := sg.CommitReachable(ctx, rem, branch, sha)
	if err != nil {
		return false, err
	}
	if reachable {
		return false, nil
	}
	where := "not present in the object database"
	if rem != "" {
		where = fmt.Sprintf("not present in the object database, and fetching %s/%s did not produce it either", rem, branch)
	}
	reason := fmt.Sprintf(
		"reviewable commit unreachable: the submodule pointer %s (recorded for this task) is %s",
		sha, where)
	cl := &claim.Claimer{
		Repo: r.Repo, Sub: sel.Submodule, Git: r.Git, TTL: r.TTL, Now: r.Now,
		Session: r.Session, Publish: r.Publish, Remote: r.Remote,
	}
	if err := cl.BounceUnreachable(ctx, sel.Task.ID, reason); err != nil {
		return false, err
	}
	return true, nil
}

// recoverIfLost is the earliest-stage review/arbitration dispatch guard
// (needs-review-auto-recover-lost-work): before the already-merged /
// reachability split even runs (both of which assume there is SOMETHING
// reachable — an ancestor of tracked main, or a commit present somewhere),
// this checks whether there is anything reachable AT ALL. A work pass can
// flip a task NEEDS-REVIEW/NEEDS-ARBITRATION after authoring in its worktree
// but before the runner publishes (finish()'s worktree-branch merge + gitlink
// bump + PLAN.md flip to main); if that publish never lands (crash, killed at
// a turn/wall-clock cap, a push that never succeeded), bee-<taskid> ends up
// unreachable in every sense: no local ref, no ref on the submodule's remote,
// the beehive-layer gitlink was never advanced onto it, and no change doc was
// ever written to submodules/<sm>/docs/bee-<taskid>-<taskid>.md. That shape is
// permanently unrecoverable by a review or arbitration pass — there is
// nothing for either to find — so today the task idle-times-out over and over
// until an operator hand-resets it (observed live: phantom-library
// m14-per-user-rig escalated NEEDS-HUMAN purely for this).
//
// Checks, ALL of which must confirm absence before recovering:
//  1. branch (bee-<taskid>) has no local ref in this submodule checkout.
//  2. branch has no ref on the submodule's configured remote either, after an
//     explicit prune-fetch (git.Repo.Fetch already passes --prune) — not a
//     cached/stale view.
//  3. the beehive-layer gitlink recorded on THIS honeybee's freshly branched
//     worktree HEAD (submodules/<sm>/repo) is not already this task's commit
//     — checked implicitly: once checks 1 and 2 confirm bee-<taskid> resolves
//     NOWHERE, there is no tip left for the gitlink to be pointing at, so it
//     trivially cannot "already carry this task's work forward" (the shape
//     finalizeIfAlreadyMerged, which runs for Review right after this guard,
//     exists to catch: a gitlink that DOES already reflect a completed merge).
//  4. no change doc exists at submodules/<sm>/docs/bee-<taskid>-<taskid>.md.
//
// This is deliberately conservative per its own accept criteria: a merely
// slow fetch, an unpushed-but-local branch, or a present change doc/gitlink
// must NOT be reset (no false-positive data loss) — a single positive signal
// on any of the four checks aborts the recovery and falls through to normal
// dispatch. Fails OPEN (returns false, err) on any uncertainty (submodule
// checkout cannot be initialized, remote errors reaching it) exactly like
// bounceIfUnreachable/finalizeIfAlreadyMerged, so a transient fault never
// wrongly resets a good task. Recovery is logged by the caller, not silent.
func (r *Runner) recoverIfLost(ctx context.Context, sel *selectt.Selection, branch, absRoot string) (bool, error) {
	repoDir := sel.Submodule.RepoDir()
	rel, err := filepath.Rel(absRoot, repoDir)
	if err != nil {
		return false, err
	}
	// The submodule pointer recorded on THIS honeybee's beehive worktree HEAD —
	// the same value bounceIfUnreachable/finalizeIfAlreadyMerged resolve — is
	// only checked as a sanity precondition below (this submodule does have a
	// tracked pointer at all, mirroring finalizeIfAlreadyMerged); it is never
	// itself part of the recoverability test (see check 3's doc comment).
	if _, err := r.Git.RevParse(ctx, "HEAD:"+rel); err != nil {
		return false, fmt.Errorf("resolve submodule %s pointer: %w", sel.Submodule.Name, err)
	}
	if !isSourceCheckout(ctx, repoDir) {
		if _, err := r.Git.Run(ctx, "submodule", "update", "--init", "--", rel); err != nil {
			return false, err
		}
	}
	if !isSourceCheckout(ctx, repoDir) {
		return false, fmt.Errorf("submodule %s not checked out at %s", sel.Submodule.Name, repoDir)
	}
	sg := git.New(repoDir)
	rem, err := sg.Remote(ctx)
	if err != nil {
		return false, err
	}
	// Check 0 (lost-work-durable-fix): never reset a task whose durably-recorded
	// reviewed commit is already an ancestor of tracked main. That is completed work
	// an interrupted review left mid-bookkeeping (finalizeIfMergedByRecord finalizes
	// it to DONE), NOT lost work — and its bee-<taskid> branch is legitimately gone,
	// which the branch checks below would otherwise misread as a loss. Backstops
	// finalizeIfMergedByRecord in case that guard failed open on a transient error.
	// Only a positive, git-confirmed merge aborts the reset; any error is ignored
	// here so the conservative branch checks below stay authoritative.
	if sha := sel.Task.ReviewCommit; sha != "" {
		tracked := r.trackedBranch(ctx, rel)
		trackedRef := tracked
		if rem != "" {
			_ = sg.Fetch(ctx, rem, tracked)
			trackedRef = rem + "/" + tracked
		}
		if merged, aerr := sg.IsAncestor(ctx, sha, trackedRef); aerr == nil && merged {
			return false, nil // recorded reviewed commit is on tracked main: not lost.
		}
	}
	// Check 1: local ref.
	if _, err := sg.RevParse(ctx, "refs/heads/"+branch); err == nil {
		return false, nil // present locally: recoverable, do not reset.
	}
	// Check 2: remote ref, after an explicit prune-fetch.
	if rem != "" {
		if ferr := sg.Fetch(ctx, rem, branch); ferr != nil && !isRemoteRefMissingFetch(ferr) {
			return false, ferr // uncertain (network/auth): fail open.
		}
		tip, lerr := sg.LsRemoteBranch(ctx, rem, branch)
		if lerr != nil {
			return false, lerr
		}
		if tip != "" {
			return false, nil // present on the remote: recoverable, do not reset.
		}
	}
	// Check 3 (see doc comment above): implied by 1+2 both confirming absence.
	// Check 4: no change doc on disk.
	docPath := filepath.Join(sel.Submodule.Path, "docs", fmt.Sprintf("bee-%s-%s.md", sel.Task.ID, sel.Task.ID))
	if _, err := os.Stat(docPath); err == nil {
		return false, nil // doc exists: recoverable, do not reset.
	} else if !os.IsNotExist(err) {
		return false, err
	}
	reason := fmt.Sprintf(
		"implementer commit for bee-%s unrecoverable: no local branch, no branch on the submodule remote%s, and no change doc at docs/bee-%s-%s.md",
		sel.Task.ID, remoteNoteFor(rem), sel.Task.ID, sel.Task.ID)
	cl := &claim.Claimer{
		Repo: r.Repo, Sub: sel.Submodule, Git: r.Git, TTL: r.TTL, Now: r.Now,
		Session: r.Session, Publish: r.Publish, Remote: r.Remote,
	}
	limit := r.RejectLimit
	if limit <= 0 {
		limit = 3
	}
	if err := cl.RecoverLostWork(ctx, sel.Task.ID, reason, limit); err != nil {
		return false, err
	}
	return true, nil
}

// remoteNoteFor renders a clause naming the remote checked, for
// recoverIfLost's reason string; empty when there is no remote (local sharing).
func remoteNoteFor(rem string) string {
	if rem == "" {
		return ""
	}
	return fmt.Sprintf(" (%s, after a prune-fetch)", rem)
}

// isRemoteRefMissingFetch reports whether a fetch of a specific branch failed
// only because the remote simply has no such ref — a definitive, confirmed
// absence distinct from a network/auth failure talking to the remote at all.
// Mirrors git.isCouldNotFindRemoteRef/isRemoteRefMissing (unexported in
// package git), re-implemented here against the same git message shapes since
// CommitReachable's identical fetch-then-check idiom lives in that package,
// not this one.
func isRemoteRefMissingFetch(err error) bool {
	msg := err.Error()
	return strings.Contains(msg, "couldn't find remote ref") || strings.Contains(msg, "not found in upstream")
}

// deleteSourceBranch unconditionally removes a task's bee-<taskid> branch from the
// submodule origin (and drops any local ref). Unlike reclaimSourceBranch it does
// NOT gate on the branch being merged — it exists to throw away a SUPERSEDED
// attempt on purpose. An arbitration that sides with the reviewer sends the task
// back to TODO for rework, orphaning the rejected attempt's pushed branch; because
// the branch name is reused per attempt and reclaim only deletes MERGED branches,
// leaving it would block the next attempt's push non-fast-forward (the exact wedge
// this repairs). A bee branch is a disposable per-attempt ref, so deleting its
// unmerged commit here is correct, not lossy. Best-effort: returns a warning
// string, never a hard error; a host without the submodule checked out (so its
// origin is unreachable — Review/Arbitrate hosts may lack it), a missing remote,
// or an already-gone branch is a silent no-op (the push failsafe is the backstop).
func (r *Runner) deleteSourceBranch(ctx context.Context, sub repo.Submodule, branch string) string {
	repoDir := sub.RepoDir()
	if !isSourceCheckout(ctx, repoDir) {
		return "" // no checkout here to reach the submodule origin; next work attempt's push failsafe clears it
	}
	sg := git.New(repoDir)
	rem, err := sg.Remote(ctx)
	if err != nil || rem == "" {
		return "" // no remote: nothing was ever pushed
	}
	if err := sg.DeleteRemoteBranch(ctx, rem, branch); err != nil {
		return fmt.Sprintf("superseded source branch %s was NOT deleted on %s (%v); it will block the next attempt's push until reclaimed", branch, rem, err)
	}
	// The remote branch is gone; drop any lingering local ref so it does not accrue.
	_ = sg.DeleteBranch(ctx, branch)
	return ""
}

// failClosedReviewMerge durably reverts an approval whose runner-owned merge
// could not even be attempted (infrastructure failure: e.g. an unavailable
// nested gitlink) to the pass's working review/arbitration status BEFORE
// finish publishes the hive branch, so a DONE never lands without its check
// and merge. It is not a source rejection: attempts are untouched. durable is
// false when the reversion could not be written AND committed; the caller must
// then suppress task-branch publication entirely (the committed HEAD may still
// carry the unverified DONE) and finalize only the transcript.
func (r *Runner) failClosedReviewMerge(ctx context.Context, sel *selectt.Selection, absRoot string, working plan.Status, merr error) (err error, durable bool) {
	if rerr := r.revertGatedFlip(ctx, sel, absRoot, working); rerr != nil {
		return errors.Join(merr, fmt.Errorf("task branch publication suppressed: %w", rerr)), false
	}
	sel.Task.Status = working
	return merr, true
}

// writePlanFile is plan.WriteFile; a seam so tests can inject a reversion
// write failure.
var writePlanFile = plan.WriteFile

// revertGatedFlip implements REVERT-OVER-PIN: when the handoff gate rejects a
// premature terminal flip (NEEDS-REVIEW/NEEDS-ARBITRATION/DONE/TODO the agent
// wrote on disk without earning it), the on-disk PLAN.md status is reverted to
// `working` — the pass's non-terminal status CAPTURED AT PASS START, never
// re-read from the now-errant plan — and that reversion is committed so the next
// heartbeat publishes the legitimate working status instead of re-publishing the
// rejected terminal one. This replaces the historical pin-to-terminal approach
// (setting sel.Task.Status to the terminal value so Heartbeat's `from` matched
// and kept republishing it un-gated): a REQUEST the gate rejects must never reach
// `main` as if it were a fact. Idempotent (a no-op commit if the disk already
// reads `working`, e.g. a peer/prior turn already reverted it); a read/parse
// failure or a task that vanished under us is reported so the caller fails
// closed rather than silently leaving a terminal status in place.
func (r *Runner) revertGatedFlip(ctx context.Context, sel *selectt.Selection, absRoot string, working plan.Status) error {
	planPath := sel.Submodule.PlanPath()
	b, err := os.ReadFile(planPath)
	if err != nil {
		return fmt.Errorf("revert gated flip: reading %s: %w", planPath, err)
	}
	p, err := plan.Parse(string(b))
	if err != nil {
		return fmt.Errorf("revert gated flip: parsing %s: %w", planPath, err)
	}
	t := p.Find(sel.Task.ID)
	if t == nil {
		return fmt.Errorf("revert gated flip: task %q absent from %s", sel.Task.ID, planPath)
	}
	cycle := sel.Kind == selectt.Work && t.Status == plan.TODO && t.Cycles != sel.Task.Cycles
	if t.Status == working && !cycle {
		return nil // already reverted (idempotent)
	}
	rejected := t.Status
	if cycle {
		r.acceptedCycle = nil
		// Roll back an UNACCEPTED measurement, not historical successful cycles.
		t.Cycles, t.LastCycle, t.CycleSession = sel.Task.Cycles, sel.Task.LastCycle, sel.Task.CycleSession
		t.NotBefore = sel.Task.NotBefore
		t.Claim(r.Session, r.now())
	}
	t.Status = working
	if err := writePlanFile(planPath, p); err != nil {
		return fmt.Errorf("revert gated flip: writing %s: %w", planPath, err)
	}
	rel, err := filepath.Rel(absRoot, planPath)
	if err != nil {
		return fmt.Errorf("revert gated flip: resolving relative path: %w", err)
	}
	msg := fmt.Sprintf(
		"plan: revert %s %s -> %s (handoff gate rejected)\n\nBeehive: %s plan",
		sel.Task.ID, rejected, working, sel.Task.ID)
	if err := r.Git.CommitPaths(ctx, msg, rel); err != nil && !errors.Is(err, git.ErrNothing) {
		return fmt.Errorf("revert gated flip: committing %s: %w", rel, err)
	}
	return nil
}

// taskStatus reads the selected task's current status from the (published)
// PLAN.md. Used by the arbitration-reject cleanup to distinguish a rework
// (-> TODO, orphan branch must be deleted) from an approval (-> DONE, whose merge
// makes reclaimSourceBranch delete the branch instead). A task removed from the
// plan returns "" (no cleanup; the removed-guard owns deletions).
func (r *Runner) taskStatus(sel *selectt.Selection) (plan.Status, error) {
	b, err := os.ReadFile(sel.Submodule.PlanPath())
	if err != nil {
		return "", err
	}
	p, err := plan.Parse(string(b))
	if err != nil {
		return "", err
	}
	t := p.Find(sel.Task.ID)
	if t == nil {
		return "", nil
	}
	return t.Status, nil
}

// taskStatusByID reads a task's current status from sub's (published) PLAN.md by
// id, for callers that hold a submodule + branch but no Selection (e.g.
// reclaimSourceBranch's DONE-gate). A missing/unparseable plan or an absent task
// returns "" (no status), which callers read as "no constraint".
func (r *Runner) taskStatusByID(sub repo.Submodule, id string) (plan.Status, error) {
	b, err := os.ReadFile(sub.PlanPath())
	if err != nil {
		return "", err
	}
	p, err := plan.Parse(string(b))
	if err != nil {
		return "", err
	}
	t := p.Find(id)
	if t == nil {
		return "", nil
	}
	return t.Status, nil
}

// reclaimSourceBranch deletes a finished task's pushed bee-<taskid> source branch
// from the submodule origin and drops its local ref — but ONLY once that branch's
// tip is already contained in the submodule's tracked main. That guard is
// load-bearing: an in-flight branch (e.g. just handed to NEEDS-REVIEW, or a
// capped/abandoned attempt) is never deleted, so a delete can never lose a commit
// nor dangle the bumped pointer for peers — once the commit lives on main it stays
// resolvable there after the branch is gone. It rides the GC/DONE path and is
// best-effort: it returns a warning string, never a hard error. A Review/Arbitrate
// pass or single-host install without the submodule checked out, a missing remote,
// or an already-deleted branch is a silent no-op; only a failed delete or a check
// that could not run is surfaced as a warning, leaving the branch intact.
func (r *Runner) reclaimSourceBranch(ctx context.Context, sub repo.Submodule, branch, absRoot string) string {
	repoDir := sub.RepoDir()
	// Without a real submodule checkout (Review/Arbitrate, or a host that never
	// initialized it) we cannot talk to its origin; leave reclamation to a host
	// that has the checkout.
	if !isSourceCheckout(ctx, repoDir) {
		return ""
	}
	sg := git.New(repoDir)
	rem, err := sg.Remote(ctx)
	if err != nil || rem == "" {
		return "" // no remote: nothing was ever pushed, nothing to reclaim
	}
	tip, err := sg.LsRemoteBranch(ctx, rem, branch)
	if err != nil {
		return fmt.Sprintf("could not query source branch %s on %s (%v); left intact", branch, rem, err)
	}
	if tip == "" {
		// The remote branch is already gone (a peer reclaimed it, or it was never
		// pushed). Drop any lingering local ref so it does not accumulate; no-op.
		_ = sg.DeleteBranch(ctx, branch)
		return ""
	}
	rel, err := filepath.Rel(absRoot, repoDir)
	if err != nil {
		return fmt.Sprintf("could not resolve %s submodule path (%v); source branch %s left intact", sub.Name, err, branch)
	}
	tracked := r.trackedBranch(ctx, rel)
	// Fetch the tracked main (so the ancestry check sees the latest, incl. a just-
	// merged approval) and the source branch (so its tip object is present locally).
	if err := sg.Fetch(ctx, rem, tracked); err != nil {
		return fmt.Sprintf("could not fetch %s/%s to verify source branch %s is merged (%v); left intact", rem, tracked, branch, err)
	}
	if err := sg.Fetch(ctx, rem, branch); err != nil {
		return fmt.Sprintf("could not fetch source branch %s from %s (%v); left intact", branch, rem, err)
	}
	merged, err := sg.IsAncestor(ctx, tip, rem+"/"+tracked)
	if err != nil {
		return fmt.Sprintf("could not determine whether source branch %s is merged into %s/%s (%v); left intact", branch, rem, tracked, err)
	}
	if !merged {
		// In-flight: deleting it would lose the commit and dangle the pointer. Keep.
		return ""
	}
	// Merged into tracked main, but ALSO require the hive task to have reached DONE
	// before deleting (lost-work-durable-fix). A branch can be merged into submodule
	// main while its hive PLAN task is still NEEDS-REVIEW — an approved review whose
	// merge landed (durable) but whose DONE bookkeeping was interrupted. In that
	// window the branch is the evidence finalizeIfAlreadyMerged needs to complete
	// the bookkeeping; deleting it here would strand the task (recoverIfLost misreads
	// the vanished branch as lost work and loops). Keep it until DONE lands; a task
	// absent from the plan (removed) is fine to reclaim (the removed-guard owns it).
	if id := strings.TrimPrefix(branch, "bee-"); id != branch {
		if st, serr := r.taskStatusByID(sub, id); serr == nil && st != "" && st != plan.StatusDone {
			return fmt.Sprintf("source branch %s is merged into %s/%s but task %s is %s (not DONE); kept as already-merged finalize evidence until DONE lands", branch, rem, tracked, id, st)
		}
	}
	if err := sg.DeleteRemoteBranch(ctx, rem, branch); err != nil {
		return fmt.Sprintf("merged source branch %s was NOT deleted on %s (%v); it will accumulate until reclaimed", branch, rem, err)
	}
	// The remote branch is gone and the commit survives on main; drop the local ref.
	_ = sg.DeleteBranch(ctx, branch)
	return ""
}

// mergeVerifySuccessorID is the deterministic id of the successor check task the
// runner spawns for a task that carried a `Verify-After-Merge:` command.
func mergeVerifySuccessorID(origID string) string { return origID + "-verify-after-merge" }

// spawnMergeVerifySuccessor auto-creates the successor CHECK task for a task that
// just reached DONE carrying a `Verify-After-Merge:` command — the merge-gated
// definition of done that could not be verified in-session (the merge did not
// exist yet at NEEDS-REVIEW). The successor is a normal TODO task whose `Check:`
// IS that command (and which carries NO Verify-After-Merge, so it never recurses),
// depending on the now-DONE original. It is committed to the submodule's PLAN.md
// on the working-tree HEAD the completing pass already advanced, so finish()'s
// publish carries it to main atomically with the DONE flip; if that publish then
// conflicts, publishWithResolution routes the merge back to the agent exactly like
// any other change. Deterministic and idempotent (a no-op once the successor
// exists, or when the task is not DONE / has no Verify-After-Merge), so the
// live-effect DoD can never be silently forgotten. See docs/dod-verification-spec.md.
func (r *Runner) spawnMergeVerifySuccessor(ctx context.Context, sel *selectt.Selection, absRoot string) error {
	if !hasTask(sel) {
		return nil
	}
	planPath := sel.Submodule.PlanPath()
	b, err := os.ReadFile(planPath)
	if err != nil {
		return err
	}
	p, err := plan.Parse(string(b))
	if err != nil {
		return err
	}
	t := p.Find(sel.Task.ID)
	if t == nil || t.Status != plan.Done {
		return nil // only a task that actually reached DONE spawns its successor
	}
	vam := t.VerifyAfterMerge()
	if vam == "" {
		return nil
	}
	succID := mergeVerifySuccessorID(t.ID)
	if p.Find(succID) != nil {
		return nil // already spawned (idempotent)
	}
	body := []string{
		fmt.Sprintf("Merge-gated definition-of-done check for %s, spawned by the runner when %s reached DONE.", t.ID, t.ID),
		fmt.Sprintf("%s carried a Verify-After-Merge command whose live effect only exists after its change merged, so it", t.ID),
		"could not be verified in the work session. Run the check below: if it PASSES the effect converged and this",
		"task is done. If it FAILS because the merge has not yet converged, self-defer (`beehive task defer`) and",
		"re-check; if it FAILS because the change is wrong, that is a real regression to fix or escalate.",
	}
	succ, err := plan.NewTask(succID, []string{t.ID}, t.Weight, body)
	if err != nil {
		return err
	}
	if err := succ.SetCheck(vam); err != nil {
		return err
	}
	if err := p.AddTask(succ); err != nil {
		return err
	}
	if err := plan.WriteFile(planPath, p); err != nil {
		return err
	}
	rel, err := filepath.Rel(absRoot, planPath)
	if err != nil {
		return err
	}
	msg := fmt.Sprintf("plan: spawn merge-verify successor %s for %s\n\nBeehive: %s plan", succID, t.ID, succID)
	if err := r.Git.CommitPaths(ctx, msg, rel); err != nil && !errors.Is(err, git.ErrNothing) {
		return err
	}
	r.logConcise("[honeybee] spawned merge-verify successor %s for %s (%s)\n", succID, t.ID, sel.Submodule.Name)
	return nil
}
