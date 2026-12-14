# Hive digest

A daily, human-facing summary of what changed across the hive, readable at a glance in
beehived's `/digest` page, with per-item acknowledgement. Intent: the beehive `ROI.md`
"Hive digest" section.

## Pieces

| Piece | Where | Owner |
|-------|-------|-------|
| `HIVE_TASKS.md` | hive root | seeded by `beehive init` / `beehive instruction update`; stamps owned by the runner |
| `DIGEST.md` | hive root | prose by the DIGEST honeybee; `ack=` stamps by beehived |
| `digest` pass kind | `internal/swarm/digest.go`, `prompts/digest.md` | runner |
| `/digest`, `POST /digest/ack` | `internal/web/digest.go` | beehived |
| `beehive digest verify` | `cmd/beehive/cmd_digest.go` | the digest task's `Check:` |
| format + ack logic | `internal/digest` | deterministic, no LLM |

## Scheduling: `HIVE_TASKS.md`

A hive-root, plan-like file: same task-line format and parser as a submodule `PLAN.md`
(`internal/plan`), holding hive-level tasks. The seeded default:

```
## digest [TODO] <!-- attempts=0 recurrence=24h -->
Context: daily hive digest ...
Check: beehive digest verify
```

- **Same recurrence mechanism** as a recurring PLAN task: selection holds a TODO until its
  `not_before` (`Plan.Candidates`), and the runner re-arms it with `plan.CompleteCycle`
  (`cycles`, `last_cycle`, `cycle_session`, `not_before = last + 24h`).
- **Seed once.** `beehive init` seeds it due 24 h later (a new hive has nothing to summarize);
  `beehive instruction update` recreates it only when missing (due immediately) and never
  compares or overwrites it, since its stamps are live state. It is not in the managed drift set.
- No ROI above it and no reconcile of it. Edit the interval or remove the task by hand if needed
  (only `24h` recurrence is supported, as for PLAN tasks).
- **Claim + heartbeat.** The pass claims the task like any PLAN task (`claim.Claimer` with the hive
  scope, committing only `HIVE_TASKS.md`), so at most one digest pass runs per hive. A dead pass's
  claim goes stale after the TTL and is reclaimed.
- Selection: `select.collectHive` offers the `digest` task as kind `digest` in the priority tier
  (with bootstrap/reconcile), so a due digest is taken promptly. Other hive task ids are ignored.

## The DIGEST pass

- **Model:** `models.digest` if set, else the first entry of `model_ranking` (strongest first, a
  layered config list replaced whole by a more specific layer), else `model`.
- **Write set:** `DIGEST.md` and `HIVE_TASKS.md` only. The runner checks the net diff from the
  merge base with published main; any other path blocks completion with a "revert it" item.
- **Completion** (`digestChecklist`): a valid `DIGEST.md` is committed, its stamp base is a commit
  in history and differs from the previous digest's base, the write set holds, and the runner has
  re-armed the task. The agent never touches the stamps; the runner does the re-arm
  (`rearmDigest`) as soon as the first two hold, then publishes both through the normal path.
- **Transcript:** `sessions/<sid>.md` at the hive root.
- No secrets are materialized for a digest pass.

## `DIGEST.md` format

```
<!-- Beehive-Digest: base=<sha> generated=<RFC3339> -->
# Hive digest

<headline: 2-4 sentences, the "so what">

## <submodule, or hive>
<1-3 sentence summary>

- **<Title>** — <explanation> <!-- digest-item id=<sub>:<slug> kind=<kind> sub=<sub> tasks=<ids> commits=<shas> -->
```

- `base` is the hive commit the digest summarizes up to; the next pass reads only history after
  it. This bounds every pass's reading (the ratchet).
- `kind` is one of `needs-you`, `blocked`, `shipped`, `review`, `progress`, `intent`, `note`
  (briefing order, most urgent first).
- The agent writes narrative and citations only, never URLs. beehived grounds every citation.

**Quality floor** (`digest.Lint` + `digest.Ground`, run by `beehive digest verify` and by the
runner's completion check, so a thin or invented digest cannot complete):
- a headline of at least 80 characters and a `generated=` stamp;
- every item: `kind`, `sub`, a `**bold title**` of at most 90 characters, and at least 60
  characters of explanation; no carried-over `ack=`;
- `tasks=` required for needs-you, blocked, review and progress; shipped needs tasks or commits;
- every cited submodule exists, every task id is in that submodule's PLAN.md, and every commit is
  a hive commit.

Older items without `kind`/`sub` still parse (as `note`, attributed to their section), so an
existing digest keeps rendering until the next pass rewrites it.

## The `/digest` page

A briefing, read top to bottom in about two minutes:

1. **Headline**: the agent's 2-4 sentence summary.
2. **Count tiles** per kind, linking to their lane.
3. **Lanes in urgency order**: Needs you, Blocked, Shipped, In review, In progress, Intent changes,
   Notes. Each card shows the submodule, kind, title and explanation, then its grounded references:
   - each task's **current** status pill, a link to its plan row, its change doc, and a live
     session link if a honeybee is working on it now;
   - for a NEEDS-HUMAN task, the recorded reason, its escalation category and a **Resolve** button
     (`/human/<sm>/<id>`);
   - commit subjects linked to the commit view;
   - a "moved on since" flag when every cited task has left the state the item describes, so a
     stale claim is visible rather than silently wrong.
4. **By submodule** sidebar: each section's summary with per-kind counts, linked to its plan.
5. **Seen**: acknowledged items, collapsed.
6. A sticky **Acknowledge** bar with a live selection count and a per-lane "Select all".

## Acknowledgement

- `/digest` shows each section with a checkbox per unacknowledged item; **Acknowledge selected**
  posts the ids.
- beehived, under its git lock: sync main from the remote, parse, stamp `ack=<now>` on each listed
  item (already-acked items untouched), write, then `CommitAndPublishPrimary` of `DIGEST.md` only.
  An id not in the current file (the digest was rewritten after the page loaded) rejects the whole
  request with 409 and changes nothing. Re-acking is a no-op (no commit).
- An ack means "I know this happened". It resolves nothing and implies no action.
- The next DIGEST pass drops each acked item, or rewrites it without `ack=` when the picture changed
  (new commits, a referenced NEEDS-HUMAN resolved, follow-on work landed). Acks never carry
  forward, so they cannot accumulate. Git history is the archive.
