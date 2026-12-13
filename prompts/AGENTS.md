# AGENTS.md — operating a beehive repo

Generic guide for any agent (human-driven or autonomous) that operates a beehive
repository. It is NOT the honeybee runtime protocol (that is `HONEYBEE.md`, which the
runner injects into every pass) and it holds no site-specific facts (those are in
`LOCALS.md`). It describes what a beehive repo is, the files that carry context, the
standard procedures ("skills"), how to change files without racing the swarm, and —
so you never redo work the runner already does — what the deterministic process owns.

This file is a beehive-managed default: the binary ships it and
`beehive instruction update` refreshes it (with backup) when it advances. Edit it
freely for your install; an update will offer to merge or back up your version.

## What a beehive repo is

A beehive repo is the coordination layer for an autonomous self-improvement swarm.
Independent agents ("honeybees") each work ONE task in isolation and converge by
committing/merging to `main` — there is no central controller and no shared write
lock. The repo's job is to hold, per target, the *intent* (`ROI.md`), the derived
*plan* (`PLAN.md`), the *change record* (`docs/`, `sessions/`), and the target's
*source* (a git submodule under `repo/`).

The repo root is a beehive repo; each tracked target lives at `submodules/<name>/`.

**Repo-only state, one outbound-only exception.** All swarm state lives in git.
The single exception is OPTIONAL Alertmanager notification: when `config.yaml`
sets `alertmanager_url`, `beehived` POSTs v2 alerts (e.g. `BeehiveNeedsHuman`)
derived from COMMITTED repo state to `<base>/api/v2/alerts`. It is outbound-only:
never read back, never a data source, never on a pass path (a slow/down receiver
is retried in the background and cannot block or fail a pass). Unset = disabled.

## Editing files — NEVER edit the live checkout

> This is the step agents miss most. Read `skills/shared-checkout-edits.md` BEFORE
> you change any tracked file in a beehive repo whose passes/`beehived` are running.

The working tree on `main` and every `submodules/<name>/repo/` checkout are **derived
state, not editing surfaces**. Honeybees and `beehived` share this filesystem: on the
next publish they reset the working tree to committed history (the dirty-tree heal)
and `beehive submodule sync` clobbers `repo/` to the tracked tip verbatim. So an
in-place edit is **silently discarded** — and a wedged dirty tree can block every
component's publish. Every component instead works a private worktree off the
freshest `main`/tip, commits there, and converges by merging/pushing back to `main`;
your manual edit is just one more participant in that protocol. Three cases:

- **Submodule CODE** — `submodules/<sm>/repo/` contents, including the self-hosting
  `beehive` submodule itself:
  `beehive submodule worktree add <sm> <branch>`; edit + commit inside
  `.submodule-worktrees/<sm>/<branch>/` (the path the command prints; never
  `submodules/<sm>/repo/`); land it on
  the tracked branch (`git push origin HEAD:main`); then
  `beehive submodule sync <sm>` and `beehive submodule worktree rm <sm> <branch>`.
- **Beehive-layer / superproject files** — `INFRASTRUCTURE.md`, `SUBMODULE-LINKS.yaml`,
  `LOCALS.md`, and a submodule's `INFRASTRUCTURE.md` / `ARTIFACTS.md` / `docs/`:
  `beehive worktree add <branch>`; edit under `.worktrees/<branch>/`; publish with
  `git -C .worktrees/<branch> push . HEAD:main` (local-only hive with
  `updateInstead`; push to `origin/main` if the hive has a remote); then
  `beehive worktree rm <branch>`. The root instruction files (`AGENTS.md` incl. this
  one, `HONEYBEE.md`, `BOOTSTRAP.md`, `skills/*.md`) look like they belong in this
  case too but don't — they're GENERATED; see the note right after this list.
- **`ROI.md`** — human-owned: prefer the `beehived` editor UI. Agents are hook-
  blocked from committing it under the honeybee identity; operator-directed edits go
  through the editor or the worktree process. See `skills/modify-roi.md`.

**Managed root files are generated — a durable fix edits the submodule source, not
the root copy.** `AGENTS.md` (this file), `HONEYBEE.md`, `BOOTSTRAP.md`, and every
`skills/*.md` are rendered from the `beehive` submodule's `prompts/<name>.md` (the
binary's `//go:embed` default): `beehive instruction update` overwrites the root
copy from that default, and `beehive init` seeds a brand-new install straight from
the binary — neither ever reads a root edit. So editing the root file via the
beehive-layer case above is cosmetic: the next `instruction update` reverts it, and
no other install ever sees it. The durable edit is a **Submodule CODE** change (the
first case above) to the source template: `beehive submodule worktree add beehive
<branch>`, edit `prompts/<name>.md`, commit + push, bump the gitlink. Source
mapping — `AGENTS.md` ← `prompts/AGENTS.md`; `HONEYBEE.md` ← `prompts/HONEYBEE.md`;
`BOOTSTRAP.md` ← `prompts/bootstrap_guide.md` (**not** `prompts/bootstrap.md`, the
unrelated per-pass bootstrap-task runtime prompt); `skills/<n>.md` ←
`prompts/skills/<n>.md`. After the pointer bump lands, confirm with `beehive
instruction list` (reports `clean`/`modified`/`missing` per managed file).
`LOCALS.md` is the one exception: it is **not** generated (no `prompts/` source
exists for it), so it genuinely is edited in place via the beehive-layer case above.

Never `git reset`/`checkout`/`stash` the live primary tree to "make room" — you race
in-flight publishes. Always remove your worktree + branch when done.
`skills/shared-checkout-edits.md` carries the full procedure and failure modes.

**Running a worktree-scoped command — use the `exec` verbs, never `cd`.** Just as
`beehive git` / `beehive submodule git` are the ONLY sanctioned way to run *git*
against a worktree without `cd`-ing into it, `beehive worktree exec <branch> --
<cmd>...` (CWD = the hive worktree `.worktrees/<branch>/`) and `beehive submodule
worktree exec <submodule> <branch> -- <cmd>...` (CWD =
`.submodule-worktrees/<submodule>/<branch>/`) are the sanctioned way to run any
NON-git worktree-scoped command — a branch's build, test, or script. Each resolves
the worktree by ABSOLUTE path (independent of your cwd), streams stdout/stderr,
propagates the child's exit code, preserves `--` (every flag after it belongs to the
child), and refuses a nonexistent worktree with an error naming the exact `beehive
[submodule] worktree add` to create it. **Whenever you run — or instruct an operator
to run — a script/test/build that lives on a branch, emit the exact `beehive
[submodule] worktree exec …` invocation (naming the submodule and branch), never a
`cd <path> && <cmd>` or a bare relative path.** This is especially required in a
NEEDS-HUMAN escalation's Steps that name a script/test path: give the literal
`beehive submodule worktree exec <sm> <branch> -- <cmd> <args>` the operator pastes.

## The deterministic runtime (don't redo what the runner does)

A honeybee pass is a thin LLM turn-loop wrapped by a deterministic runner. The runner
— not the agent — owns everything in this list; a honeybee (and an operator-directed
agent) must NOT re-implement, second-guess, or manually reproduce any of it.
`HONEYBEE.md` is the per-kind role contract the agent DOES own; this section is its
exact complement. Each pass, the runner automatically:

- **Selects one task per submodule and fixes its KIND** deterministically — priority:
  bootstrap (no `PLAN.md`) → ROI reconcile (`PLAN.md`'s `Beehive-ROI` stamp is behind
  `ROI.md`) → a weighted-random pick among ready tasks. The picked task's status sets
  the kind: `TODO`→work, `NEEDS-REVIEW`→review, `NEEDS-ARBITRATION`→arbitrate. The
  agent never chooses the task or the kind and never re-runs selection.
- **Hands the agent its task description** — a work/review/arbitration pass gets the
  full task card injected in its Context, so the agent never opens `PLAN.md` or
  `ROI.md` to find or understand its task (it still writes `PLAN.md` for the status
  transition and dependent unlocks).
- **Owns the claim** — stamps `session=<id>` + a `heartbeat` on the task and
  re-stamps every turn; releases it on completion; on failure/timeout/cap leaves the
  stale claim as the GC signal. The agent never writes session/heartbeat and changes
  only the task STATUS.
- **Creates the per-pass submodule worktree** at `.submodule-worktrees/<sm>/<branch>/`
  (a top-level hive dir) before turn 1, exporting its absolute path as
  `SUBMODULE_WORKTREE` (the hive worktree is `BEEHIVE_WORKTREE`). For a Work pass it is
  the code worktree on `bee-<taskid>` off the submodule tip; for a Review/Arbitrate pass
  it is an inspection/merge worktree at the tracked tip with the implementer branch
  fetched. The agent reaches it with `beehive submodule git` and never runs
  worktree/submodule plumbing or writes `submodules/<sm>/repo`.
- **Owns the review/arbitrate submodule merge** — on a Review/Arbitrate APPROVE (the
  agent flips DONE, no `--commits`), the runner merges the implementer branch into the
  tracked branch in that worktree, runs the task's `Check:` on the merged tree BEFORE
  pushing, pushes on pass, and stamps the real merge sha into the PLAN `commits=` tag +
  doc header. A merge CONFLICT or a check FAILURE reverts the flip (NEEDS-REVIEW /
  TODO), discards the un-pushed merge, and re-prompts the agent (a conflict is left in
  the worktree to resolve in-session). The agent authors no submodule code for a review
  — it may optionally pre-merge in its worktree, which the runner then validates.
- **Checks out the cross-dep sibling submodules** a work task names in `deps=<sm>:<id>`
  into the pass worktree at their tracked gitlink, so the agent can READ its
  dependency's real committed code (`submodules/<dep-sm>/repo`) instead of an empty
  gitlink. Best-effort (an unreachable sibling never aborts the pass); the agent never
  runs the submodule plumbing itself.
- **Reverts git-config / remote drift** every turn, so a stray remote never outlives
  a turn.
- **Guards task removal** — pulls `main`; if the plan or the task vanished under it,
  the pass ends rather than working something nobody wants.
- **Checks completion deterministically** each turn, per kind, then runs the UNIFORM
  HANDOFF GATE before accepting any terminal flip — Work→{NEEDS-REVIEW,NEEDS-ARBITRATION,
  DONE}, Review→{DONE,NEEDS-ARBITRATION}, Arbitrate→{DONE,TODO}; a `NEEDS-HUMAN`
  escalation is never gated. The gate verifies four committed-artifact PROTOCOL
  invariants: (1) a clean submodule checkout (`git status --porcelain`); (2) the status
  flip COMMITTED in the hive HEAD (the agent commits the flip — the runner merges it, it
  does NOT commit the flip for the agent, so an on-disk-only flip is lost on a
  wall-clock/GC exit); (3) the change doc at `submodules/<sm>/docs/bee-<taskid>-<taskid>.md`
  COMMITTED in HEAD (`git ls-tree`/`git show`); (4) a `commits=<sha>,…`/`commits=none` tag
  on the committed PLAN task, a matching `<!-- Beehive-Commits: … -->` doc header, and
  every referenced sha actually present in the submodule (`git cat-file -e`) — so a flip
  can never reference a phantom/bad-object commit. Any failing invariant hands the agent
  the ONE fix-forward requirement, same session. Base per-kind completion predicate:
  work — terminal status AND the change doc present; review — task left `NEEDS-REVIEW`;
  arbitrate — task left `NEEDS-ARBITRATION`; reconcile — `PLAN.md`'s ROI stamp matches
  `ROI.md` HEAD; bootstrap — `PLAN.md` exists. These are all PROTOCOL
  checks — mechanical, language-agnostic facts. The runner NEVER runs your tests, builds
  your code, or judges correctness; correctness is owned by the work/review/arbitration
  honeybees using the target's own tests/pipelines (see
  `docs/runner-protocol-vs-correctness.md` in the beehive submodule). The agent need not
  self-declare done — meeting the predicate ends the pass.
- **Publishes and cleans up** — merges the commits the agent made in its worktree (the
  `bee-<taskid>` code branch, `PLAN.md`/`docs/`) to `main`,
  drives conflict resolution (handing the agent only the conflicted files to rewrite),
  reclaims the merged source branch, streams the session transcript to `sessions/`, and
  removes the worktree. The agent authors and commits the change — including pushing its
  `bee-<taskid>` branch to the submodule origin, per its role
  step; the runner merges that to `main`, it does not write it for the agent.
- **Owns the submodule pointer** — the runner (never the agent) pins each submodule's
  gitlink to the tip of its configured tracked branch (`.gitmodules`
  `submodule.<path>.branch`), at work-pass start and at every task-bearing completion.
  **INVARIANT: a gitlink MUST ALWAYS equal the tracked-branch tip — never a `bee-<taskid>`
  tip, never any other commit.** A pointer that names anything else eventually fails
  `git submodule update`, dirties the primary tree unhealably, and aborts every preflight —
  halting the swarm. Agents must NEVER write the gitlink or `submodules/<sm>/repo`. See
  `docs/submodule-pointer-invariant.md`.
- **Dedups reconcile** (skips one already applied by a peer) and **bounds the pass**:
  a turn is ended only when it goes idle (no agent signal for the idle-timeout — a
  hung turn, not a working one; it is then aborted and re-driven), and the whole
  pass is bounded by MaxTurns. It sends "continue" until the completion check passes
  or MaxTurns is hit.

So: do your kind's role step (`HONEYBEE.md`), edit only your worktree + the beehive
layer, flip STATUS, write the doc — and let the runner do the rest.

## Context files and ownership

Repo root (beehive-managed defaults unless noted):

- `AGENTS.md` — this file. Generic operating guide + the `skills/` index. Managed.
- `HONEYBEE.md` — the honeybee runtime protocol the runner injects each pass. Managed.
- `BOOTSTRAP.md` — step-by-step guide to stand up a new install (locals, infra,
  submodules, scheduler). Managed.
- `LOCALS.md` — **site-specific** operational facts: machine paths, build/deploy
  commands, scheduler units, hostnames/ports, and local safety rules. **Authored
  per install, NOT managed** — `beehive instruction update` never touches it.
  `BOOTSTRAP.md` walks you through creating it.
- `INFRASTRUCTURE.md` — repo-wide infrastructure notes. Per-repo content.
- `HIVE_TASKS.md` — hive-level recurring tasks (today: the daily `digest`), PLAN.md
  format. Seeded once by init/instruction update; the runner owns its stamps.
- `DIGEST.md` — the daily hive digest written by the DIGEST honeybee; the operator
  acknowledges items in beehived's `/digest`. Read-only for every other pass. See
  `docs/digest.md` in the beehive submodule.
- `.gitmodules`, `SUBMODULE-LINKS.yaml` — submodule registry and cross-links.
- `.submodule-worktrees/` — hive-root dir holding every submodule's per-task CODE worktrees
  (`.submodule-worktrees/<sm>/<branch>/`), kept out of `submodules/<sm>/` so a code worktree is never
  confused with the beehive layer. Gitignored, disposable; reached via `beehive submodule git`.

Per submodule (`submodules/<name>/`):

- `ROI.md` — the human-owned record of intent for this target. **Never edited by a
  honeybee** — a pre-commit hook blocks commits touching it under the honeybee
  identity (`BEEHIVE_HONEYBEE=1`), and a server pre-receive mirrors that for pushes.
  Operator-*directed* edits ARE allowed and expected: an agent acting on the hive
  repo when an operator tells it to, or the beehived ROI/generic editor. Drives
  bootstrap/reconcile.
- `PLAN.md` — the honeybee-owned task list derived from `ROI.md`, carrying an ROI
  stamp `<!-- Beehive-ROI: <sha> -->`. Written by bootstrap/reconcile passes; do
  not hand-edit (it races the reconcile pass).
- `CHECKS.md` — the honeybee-owned registry of APPROVED definition-of-done check
  frameworks for this target (a real test runner / compile / rollout status /
  integration probe). Every open task's `Check:` must match a stub here; a bare
  source-grep matches none and is refused by the linter, the runner handoff gate,
  and the reconcile/bootstrap completion gate. Owned by honeybees/agents who add
  stubs as frameworks evolve. See `docs/checks-framework-registry.md`.
- `docs/` — one terse, LLM-targeted change doc per task (`<branch>-<taskid>.md`).
- `sessions/` — recorded honeybee transcripts (one `.md` per session branch).
- `repo/` — the target's actual source, tracked as a git submodule (gitlink).
- Optional: `INFRASTRUCTURE.md`, `ARTIFACTS.md`, `RULES.md`, `AGENTS.md` (a
  submodule-local rules overlay). Render whether or not present; absent ones are
  created on first edit.

## Skills (the `skills/` directory)

Standard procedures are NOT inlined here. Each lives as its own file under the
repo-root **`skills/`** directory, is individually tracked and maintained, and is
refreshed by `beehive instruction update` (the skill files are part of the managed
set). **Read a skill file into context only when your task matches it** — lazily,
never all up front. Resolve a skill's path against `skills/` at the repo root.

Two audiences use these. An **operator-directed hive agent** (you, acting on an
operator's instruction at the hive root) runs the management skills below. An
**autonomous honeybee** works under `HONEYBEE.md` with a pre-made worktree and
normally needs NO skill — its only reach for one is `shared-checkout-edits`, and only
if a task forces it to touch a file outside its handed worktree. The "Audience"
column below marks who each is for.

| Skill | Read it when | Audience | File |
|-------|--------------|----------|------|
| Edit on a shared checkout | before changing ANY submodule/layer file while passes or `beehived` share the filesystem — **mandatory, read first** | either | `skills/shared-checkout-edits.md` |
| Modify an ROI | a target's intent must change | operator | `skills/modify-roi.md` |
| Add a submodule | bringing a new target under the swarm | operator | `skills/add-submodule.md` |
| Remove a submodule | retiring a target | operator | `skills/remove-submodule.md` |
| Bootstrap | standing up a new target or whole install | operator | `skills/bootstrap.md` |
| Rebootstrap | rebuilding a target's plan from scratch | operator | `skills/rebootstrap.md` |
| Cleanup | clearing stale worktrees/branches/claims/drift | operator | `skills/cleanup.md` |
| Repair a corrupt PLAN.md | a plan fails to parse (e.g. `bad heartbeat ""`) after a pass was killed mid-write | operator | `skills/repair-plan.md` |
| Reset a lost-work / looping task | a task is stuck in a `recover-lost-work` loop or was escalated to `NEEDS-HUMAN` by it, and must be reimplemented cleanly (reset `attempts`, clear the stale claim, strip lost-work notes) | operator | `skills/reset-lost-work-task.md` |
| Definition-of-done check | authoring a task's `Check:` (bootstrap/reconcile) or judging one (review) — how to write/verify a check that catches integration failures a narrow-but-real unit check misses, plus the acceptance-task + `Invariant:` pattern for cross-cutting intent | either | `skills/definition-of-done.md` |
| Deferred verification | a work task's effect only shows after an external system converges (GitOps reconcile, CI run, cache/TTL) | honeybee | `skills/deferred-verification.md` |
| Self-resolve before escalating | before ANY `beehive task human` — rule out the common false blockers (tool-not-“installed”, lost work, stale/deprecated dep, in-cluster verify) that the swarm must resolve itself | honeybee | `skills/self-resolve-before-escalating.md` |
| Needs-human escalation artifact | filing a `beehive task human` whose Steps are a command sequence (migration, cutover, host-root) — author a single reviewable script, not prose | honeybee | `skills/needs-human-escalation.md` |
| Blue/green topology obfuscation | designing a blue/green (or any multi-instance rollout / cutover) deployment — keep the workload's Helm chart generic and push colors/roles/cutover up into the controller (Flux/Argo) + beehive layers | operator | `skills/bluegreen-topology-obfuscation.md` |
| Update instructions | refreshing managed files to new binary defaults | operator | `skills/update-instructions.md` |

The binary ships a default for every skill above; a site may add its own skill files
to `skills/` (an update never deletes them) or customize a shipped one (an update
backs the customized copy up before replacing it). Keep this index in sync when you
add a local skill so agents can discover it.

## Absolute rules (apply to every agent)

- NEVER author in the live checkout — not the `main` working tree, not
  `submodules/<name>/repo/`. Any tracked-file change goes through the worktree
  process in "Editing files" (see `skills/shared-checkout-edits.md`); in-place edits
  are silently reset by running passes.
- Do NOT re-run, reproduce, or second-guess what the deterministic runner owns (task
  selection, claim/heartbeat, worktree creation, completion checks, the merge/publish
  to `main`, transcript, cleanup) — see "The deterministic runtime".
- NEVER edit any `ROI.md` **as a honeybee** (an autonomous pass) — it is the human
  record of intent, hook-protected against the honeybee identity. Operator-directed
  edits are allowed: a hive agent acting on an operator's instruction, or the
  beehived ROI/generic editor.
- NEVER hand-edit a `PLAN.md` — reconcile/bootstrap own it.
- Do not stop, kill, or restart running passes/processes without explicit operator
  approval; see `LOCALS.md` for the local safety rule and how work is scheduled.
- NEVER push a commit to a hive's `remote/main` and let the local primary `main`
  lag it. Local `main` only ever fast-forwards; a commit that lives only on the
  remote while local `main` advances independently **forks** history, and
  beehived's ff-only `pullMain` silently drops one line (permanent, no error).
  Publish through a beehive path that advances local `main` after the remote push
  (worktree + `PublishToMain` then `UpdateLocalMain`, or the editor / `POST
  /roi/{name}`); for a commit authored directly on the primary `main`, call
  `SyncMainFromRemote` before authoring and `PublishPrimaryMain` after. Never
  split authorship across the two anchors (e.g. an external `git push` interleaved
  with `beehive submodule sync`). Full protocol: `docs/main-convergence-protocol.md`
  in the beehive submodule.
- No shortcuts: compute real values; no placeholders, swallowed errors, or fake
  "done".
- **A `NEEDS-HUMAN` whose real blocker is a buildable dependency is a misclassification, not a
  standing human gate.** When resolving (or reviewing) a task escalated `NEEDS-HUMAN`, first ask
  whether the swarm can itself build or provision the missing prerequisite (a Gitea Actions build
  workflow, a provisioning task, an upstream-image switch, a script, a config) rather than it being
  genuine human-only input (a secret only the operator holds, an out-of-cluster/host-root action, an
  intent contradiction, or a hard-to-reverse architecture call — the four `--category` cases
  `HONEYBEE.md` defines). If it is buildable, file that prerequisite as a real task (in this or the
  owning linked submodule) and return the escalated task to `TODO` with a dependency edge on it
  (`deps=…,<new-task>`) — never leave it `NEEDS-HUMAN` and never jump it straight to `DONE`. Example:
  `jellyfin:pgsql-plugin-bundle` was escalated `NEEDS-HUMAN` "install a host .NET SDK"; the real fix
  was a containerized Gitea Actions build, so it correctly became `TODO deps=…,gitea-actions-image-
  workflow` instead of staying a standing human gate. This mirrors the honeybee's own "Discovered a
  missing prerequisite" rule (`HONEYBEE.md`) applied to an already-escalated task; it does not weaken
  the four legitimate `--category` cases — a genuinely un-automatable blocker stays `NEEDS-HUMAN`.
- NEVER embed deployment-specific **infrastructure identifiers** — real hostnames,
  domain names, public IPs / CIDRs, cluster or node names, credentials, or any other
  site-specific fact — in a target's **source code** (the public or shared repo a
  submodule tracks). Keep a strict dividing line: such values live ONLY on the
  infrastructure side (the deployment / GitOps repo, the CI / actions config, and the
  private config repos hosted in the operator's own forge) and are supplied to the code
  at runtime from configuration or secrets. Engine and library code stays
  infrastructure-agnostic; its docs, examples, and tests use neutral placeholders
  (RFC2606 `example.com` / `example.net`, RFC5737 `192.0.2.0/24`). A real infra
  identifier committed into tracked code is a bug. The concrete identifiers this rule
  protects for THIS install are named in `LOCALS.md`.
