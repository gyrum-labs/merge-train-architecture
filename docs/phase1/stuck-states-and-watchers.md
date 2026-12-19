# Stuck states and watchers — merge-train pipeline (EPIC warp#26344, Phase 1 research)

Researched 2026-12-19 (14:00–14:35 UTC). Read-only: no git writes, no Warp or GitHub mutations.
Live Warp reads were `GET` only. Line numbers were taken from the checkouts named below.

## How to read the citations

- **devtools paths are relative to the installed checkout `~/.gyrum/devtools/`** (for example `gyrum-merge-train.sh:441`).
- **warp paths are relative to `~/work/gyrum-labs/warp/`, at `origin/main` (`fdf15c3ff`).** The working tree of that checkout is on branch `feat/bounded-runner-reads` and is 3907 commits behind `origin/main`, so I read warp files from `origin/main` with `git show`. Byte-identical copies of the ten cited warp files are saved under `/tmp/opencode/phase1/warp-origin-main/` at the same relative paths, and the line numbers refer to those copies.
- **Host-local scripts** are under `~/.local/bin/` and are not in a repo that I could identify.
- Campaign evidence is under `/tmp/opencode/`. The short names used in the tables refer to these files in full: `/tmp/opencode/decision-list.md`, `/tmp/opencode/decision-additions.tsv`, `/tmp/opencode/results-77.tsv`, `/tmp/opencode/results-A.tsv`, `/tmp/opencode/results-B.tsv`, `/tmp/opencode/results-C.tsv`, `/tmp/opencode/results-C2.tsv`, `/tmp/opencode/results-D.tsv`, `/tmp/opencode/results-E.tsv`, `/tmp/opencode/results-F.tsv`, `/tmp/opencode/results-K.tsv`, `/tmp/opencode/results-L.tsv`, `/tmp/opencode/results-P.tsv`, `/tmp/opencode/results-R.tsv`, `/tmp/opencode/results-S1.tsv`.

## Three facts that frame everything below

1. **The watchers raise tickets that no agent may claim.** A ticket is claimable by the fleet only if it carries the exact tag `agent-eligible` (`api/internal/items/actionability.go:168`). Warp adds that tag at creation only when the ticket passes structural validation (`api/internal/httpapi/structural.go:154-170`), which requires a title of at most 120 characters and `## Why`, `## Scope` and `## Acceptance` sections (`api/internal/items/kindschema.go:111-113`, `:142`, `:232-233`). Every merge-train watcher files with `--minimal` bodies that have none of those sections (`gyrum-merge-train.sh:469`, `lib/merge-train-ticket-reclaim.sh:130`, `lib/merge-train-park-followup.sh:340`), and the refused-repair title is over 120 characters (the live tickets carry `meta:incomplete-structure:title`). `--minimal` only bypasses the client-side detail gate (`warp-add.sh:3055-3060`); it does not add sections. So the server tags each one `meta:incomplete-structure` and withholds `agent-eligible` (`api/internal/httpapi/structural.go:197-201`).
2. **Live confirmation (read-only probe, 14:29 UTC).** Of 863 `ready` tickets tagged `merge-train`, 843 are watcher-raised and **none is actionable and none carries `agent-eligible`**. Every one sampled reports `actionability.reasons = ["not_agent_eligible"]` with tags `meta:incomplete-structure`, `meta:plain-summary-missing`, `meta:lint-flagged`, and `claimed_by = null`.
3. **Duplicates are concentrated in one class.** 442 of those `ready` tickets are the refused-repair escalation, citing 96 distinct pull requests; 52 pull requests have more than one (dark-factory#2800 has 46, dark-factory#2791 has 39, devtools#3409 has 21, warp#2079 has 20). That filer has no dedupe search at all (`lib/merge-train-review-actions.sh:166-177`).

---

## 1. Taxonomy of stuck states

"Evidence" column: **list** = `/tmp/opencode/decision-list.md` (297 entries, 632 tickets; a ticket can carry several class labels); **waves** = the 22 `/tmp/opencode/results-*.tsv` files (191 rows, 93 distinct pull requests, classified by me with regex over the outcome text, so approximate); **live** = the 14:29 UTC read-only Warp probe.

| Stuck state | How it gets there | How it is detected | Current triage path | What is missing today | How often the campaign hit it |
|---|---|---|---|---|---|
| **DIRTY** (merge conflict with main) | Branch conflicts at its turn (`gyrum-merge-train.sh:50`) or at merge time (`:1340-1347`). | `mergeable = CONFLICTING`; enqueue preflight exits 4 `TRAIN-NEEDS-REBASE` (`:65-67`, `:122`). | Train labels `train:conflict`, dequeues, files "merge-train conflict: <url>" (`gyrum-merge-train.sh:441-474`). Park-followup comments on the owning ticket once per 24 h and closes the finding when the pull request merges, closes or re-queues (`lib/merge-train-park-followup.sh:447-484`, `:534-536`). | A person must rebase; nothing assigns one. The conflict ticket is not agent-eligible (fact 1). | list: 97 tickets APPROVED+DIRTY, 34 CHANGES_REQUESTED+DIRTY, 10 REVIEW_REQUIRED+DIRTY, plus 8 "rebase needed". Waves: 10 rows skipped as DIRTY (results-A.tsv:4, :7-9, results-B.tsv:2, results-P.tsv:2, results-R.tsv:2-5), plus 6 in decision-additions.tsv:1, :10, :12-14, :76. Live: 98 `ready` conflict tickets. |
| **BEHIND** (branch behind main, no conflict) | Main moves while the pull request waits (`gyrum-merge-train.sh:36-40`). | `mergeStateStatus = BEHIND`; "CLEAN gate fails" in the waves. | Train runs update-branch once per service (`gyrum-merge-train.sh:51`); a behind-only policy refusal stays transient and re-queues in place, bounded by `MERGE_TRAIN_STALL_REQUEUE_LIMIT` default 2 (`:54-57`, `:1456-1472`). The auto-merge watcher daemon calls update-branch every 60 s, 30 attempts, max 3 update-branch calls (`lib/auto-merge-watcher.sh:15`, `:39`, `:49-50`). | No owner after the caps: the watcher exits and leaves a handoff row for a late-merge sweep (`lib/auto-merge-watcher.sh:361-370`). The lost-surface pass files a ticket for open pull requests on no train surface (`lib/merge-train-lost-surface.sh:71-128`). | list: 285 tickets APPROVED+BEHIND, 83 CHANGES_REQUESTED+BEHIND, 22 REVIEW_REQUIRED+BEHIND (the single largest reason). Waves: most of the 23 unclassified "SKIP" rows are BEHIND (results-A.tsv:2, results-B.tsv:3-4). |
| **BLOCKED** (GitHub merge state, approvals present, no failing checks) | Required checks never re-register after an update, or a stale approval signature (results-E.tsv:2, :12-14); devtools#2321 stayed BLOCKED with zero checks in the rollup (results-D.tsv:12). | `mergeStateStatus = BLOCKED` with an empty or all-skipped rollup. | None found. The waves recorded it and moved on. | **No watcher recognises this state and no ticket class exists for it.** The cause is unexplained in the evidence (results-D.tsv:23). | list: 19 tickets APPROVED+BLOCKED, 4 CHANGES_REQUESTED+BLOCKED. Waves: results-E.tsv:1, :11-13; results-D.tsv:16; results-R.tsv:2-5 (all "BLOCKED+APPROVED"). Live: 48 `merge-train` tickets sit in `awaiting_merge`. |
| **Evidence-unverified (exact-head policy)** | An old-branch-era pull request has approvals that predate signed evidence, or update-branch moves the head so the signatures no longer match (results-D.tsv:8). | `gyrum-complete-pr --train` refuses with `REFUSE/evidence_unverified`, "signed exact-head review policy not authoritative (warp#15918)", "no-quorum-at-any-candidate" (results-C2.tsv:2-6). | Re-run `gyrum-review-pr` at the new head, which is a full content re-review, then enqueue (results-F.tsv:3-4). | The refusal names no repair route and files no ticket. Only a human or the wave loop re-reviews. 7 of the 9 wave rows that hit it then failed the re-review. | Waves: 9 rows observed it (results-C2.tsv:1-5, results-D.tsv:8, results-E.tsv:8-10); 7 more were predicted to hit it and never reached complete-pr (results-D.tsv:9-15). |
| **Rubric-gated** | A child ticket's parent EPIC carries `rubric-review:pending` or `rejected`. | Claim returns 409 `rubric_review_required` (`api/internal/httpapi/claimsrv/claimsrv.go:4112-4113`); actionability reason `rubric_review_required` (`api/internal/items/actionability.go:165`). | Operator-only `gyrum-warp approve-rubric <epic>` (agent tokens get 403, per the project rules). | Nothing files a ticket when a merge is gated this way. | Not isolated in the wave results. Live: EPIC warp#26344 (this research epic) is itself `rubric-review:pending`, so any child would be gated. |
| **Leaseless / lost claim** | Worker's lease on the token or ticket expires; 15-minute lease (`api/internal/items/claim.go:364-365`), reclaimed every 60 s (`api/cmd/server/cron.go:52-56`). | Train `train_worker_lease_guard` fails and logs `maintenance-deferred reason=lease-lost` (`lib/merge-train-park-followup.sh:869-873`); stale-lease takeover on claim (`api/internal/items/claim.go:1336-1339`). | Lost-surface pass files "merge-train lost surface: <url>" and stamps the owner `train-stalled:not-queued-not-dropped` (`lib/merge-train-park-followup.sh:543-545`). | Tickets in `awaiting_merge` that keep a claimer stay refused on claim (`api/internal/items/open_pr_park.go:20-21`). 3 list entries are "lost-lease self-ticket, cites no PR" (decision-list.md:44, :1482, :1551). | list: 57 tickets class `lost`; 3 with no pull request. Live: 58 `ready` lost-surface tickets. |
| **Reviewer unavailable (persona providers dead)** | Every persona review route is out of balance or unmapped (results-S1.tsv:1, results-77.tsv:2). | `gyrum-review-pr` exits 75 `reviewer-unavailable retryable=true`; structural gates green. | "Fund account or set approved `GYRUM_PERSONA_MODEL`" — operator-only (results-K.tsv:4; reroute is operator-only per warp#14506, results-L.tsv:2). | No ticket, no alert. The lane silently dispatches nothing. | Waves: **44 rows, the largest wave outcome** (results-77, -J, -K, -L, -M, -P1, -S1). |
| **Review findings (real veto)** | Re-review at the fresh head produces `CHANGES_REQUESTED`; one rejection blocks regardless of approvals (warp#14846, results-F.tsv:5-9). | Persona tally 0/2 or 1 approve + 1 reject. | Author repairs content; out of scope for the waves. | Nothing routes the finding back to an author who will act. | Waves: 43 rows (findings, veto, ladder-exhausted). |
| **Duplicate ticket** | Watchers file on every observation instead of updating. | `train_park_followup_finding_reason` recognises only three title families, so deposit and refused findings never close (`lib/merge-train-park-followup.sh:407-413`). | None; the campaign's decision list asks the operator to repair, close or park (decision-list.md:5). | Observe-before-file and transition-on-resolve. Fix in review, section 4. | Live: 442 refused tickets for 96 pull requests. List: up to 45 tickets on one pull request (decision-list.md:38). |
| **Auto-raised ticket with no owner** | Every watcher filing (fact 1). | `actionability.actionable = false`, `reasons = ["not_agent_eligible"]`. | Nobody. `train-repair-poll` reads pull-request labels, not tickets (`~/.local/bin/train-repair-poll:113-117`), and is hard-coded to `gyrum-labs/devtools` (`:19`). | An owner, an eligible ticket shape, or a routed notification. | Live: 843 `ready` watcher tickets, zero actionable. |

Two smaller wave states, for completeness: the pre-push hook refusing hand-written branch-meta (results-D.tsv:22-25), and "no ticket identity" — unticketed or ambiguous close-verb (results-C.tsv:2, results-D.tsv:8, results-F.tsv:7).

---

## 2. The watchers

| Filer | What it observes | Ticket it files | Cadence | Expected to pick it up |
|---|---|---|---|---|
| `train_file_conflict_finding` (`gyrum-merge-train.sh:441-474`) | A pull request is `CONFLICTING` at its turn or at merge time. | `merge-train conflict: <url>`, priority med, tags `[merge-train, train-conflict]`, `--minimal`. Dedupe: title search for the pull-request URL (`:444-451`). | Per worker pass. | A person; routed by a comment to the owning ticket (`lib/merge-train-park-followup.sh:534-536`). |
| `train_ticket_reclaim_notify` (`lib/merge-train-ticket-reclaim.sh:48-140`) | A terminal stall, return code 11: checks-failed, budget-exceeded, merge-policy-blocked, review-status-unproducible, reviewed-head-behind, release-provenance (`:7-9`). | Comment on the owner plus `merge-train deposit: <url>`, med, `[merge-train, train-deposit]`. Dedupe: title search (`:99-106`). | Per worker pass (`lib/merge-train-pass.sh:470-472`). | Nobody defined. The body says "the repair must be driven from THIS ticket" (`:118-121`) but the ticket is not claimable by agents. |
| `train_lost_surface_file_finding` (`lib/merge-train-park-followup.sh:371-395`) | An open pull request carries neither `train:queued`, `train:stalled` nor `stale-pr` (`lib/merge-train-lost-surface.sh:121-126`). | `merge-train lost surface: <url>`, med, `[merge-train, train-lost]`. Dedupe owned by the caller's finding census (`:365-370`). | Per worker pass, 10 items per pass (`lib/merge-train-lost-surface.sh:20-23`). | A person; owner ticket gets a tag and a comment. |
| `train_park_followup_file_projection_finding` (`lib/merge-train-park-followup.sh:313-345`) | A pull request parked for `pr-projection-stale` for 30 minutes or more (`:299`). | `merge-train stale projection: <url>`, med, `[merge-train, train-stalled]`. | Per pass. | A person. |
| `train_author_refusal_escalate` (`lib/merge-train-review-actions.sh:85-189`) | The repair dispatch was refused 3 times in a row (`:86`, `:102-103`). | `merge-train: PR #N cannot be repaired after N refused repair dispatches — operator action needed (repo)`, priority high, `[merge-train, author-action, repair-refused, operator-action]`, posted straight to `/api/v1/items` with **no dedupe search** (`:166-177`). | Per pass, each time the counter reaches the threshold; the counter is then cleared (`:188`). | "Operator action needed" says the title; no route exists to an operator beyond the board. |
| `train_incident_observe` (`lib/merge-train-cli-guards.sh:283-306`) | A streak of same-reason unclassifiable stalls (`lib/merge-train-pass.sh:452-467`). | `merge-train incident: <repo> / <reason>`, high, `[merge-train, merge-train-incident]`, deduped by exact title while open (`lib/merge-train-maintenance-alert.sh:15-22`). | Per pass. | Not defined. |
| Maintenance alert (`lib/merge-train-maintenance-alert.sh:54-75`) | A phase backlog of 100 or more candidates, or oldest age 3600 s or more (`:57-63`). | `merge-train maintenance behind: <repo> / <phase>`, high. | Per lease pass. | Not defined. |
| Release-provenance obligation (`gyrum-merge-train.sh:479-558`) | A merge refused for missing release identity (`:1332-1336`). | `merge-train release provenance: <url>`, urgent, `[agent-eligible, merge-train, release-provenance, owned:merge-train]`; **updates the existing item instead of re-filing** (`:532-555`). | On refusal. | `agent-eligible`, and the only filer that uses the compliant body renderer (`lib/machine-ticket-body.sh:1-30`). |
| auto-merge-watcher give-up (`auto-merge-watcher.sh:411-440`) | A DIRTY pull request after 3 auto-rebase attempts, or the update-branch cap (`lib/auto-merge-watcher.sh:41-56`). | `auto-merge-watcher: PR #N DIRTY — real merge conflict, rebase required (repo)`, high, `[auto-merge-watcher, merge-pipeline, investigate, dirty-conflict]`. Dedupe: a local queue row (`auto-merge-watcher.sh:420-425`). | Per daemon tick, 60 s. | A person; the body has full sections, so this one may be `agent-eligible` (not probed). |
| ci-red-watcher (`lib/ci-red-watcher.sh:24-29`) | A failed check on the pull request's current head. | **No ticket by default** — it returns the failure to the authoring lane's pane. A ticket only on escalation pins: infra-shaped, stuck rounds, lane unreachable, unattributable. | Every 10 minutes (`~/.config/systemd/user/gyrum-ci-red-watcher.timer`). | The authoring lane. |
| stale-pr-sweep (`stale-pr-sweep.sh:15-17`, `:49-54`) | Approved open pull requests idle past a threshold. | No ticket in the default mode: a `stale-pr` label and a ping comment. Never merges or closes. | Daily at 08:00 (`~/.config/systemd/user/gyrum-stale-pr-sweep.timer`). | The author. |

### How a ticket becomes "not agent eligible", and what that means

An item is actionable only when **all** of these hold (`api/internal/items/actionability.go:158-182`): status `ready`; a non-empty repo; the exact tag `agent-eligible`; not quarantined; every `blocked_by` item `done`; every `depends_on` satisfied; not past a claim-refusal cooldown (1 h, 4 h, 24 h); not tagged `manual-only`, `needs-senior-agent`, `tier:critical` or `control-plane`; not an epic or initiative; not under an unapproved epic WIP cap; not `review_pending`; `action_after` reached; parent epic rubric approved; source prerequisites satisfied.

"Not agent eligible" therefore means the fleet's claim-next picker and the claimable listing never show the ticket, and `gyrum-devtools staff run` refuses it before any claim (`README-staff-run.md:24`, `:142`). The ticket sits `ready` and unclaimed until a person acts. EPIC warp#26100 is itself `manual-only` and `needs-senior-agent`, so the backlog-clearing work is operator-only by construction.

---

## 3. The auto-raised ticket path, end to end

```
event on a pull request
  → train worker pass (gyrum-merge-train.sh:1535 cmd_run → lib/merge-train-pass.sh:343)
  → filer (section 2)  → POST /api/v1/items
  → Warp tags it meta:incomplete-structure, withholds agent-eligible   ← path ends here for agents
  → status ready, claimed_by null, actionability.actionable false
```

- **Claim eligibility.** Refused for agents (fact 1). Even an eligible ticket parked in `awaiting_merge` is hidden from automatic pickup; only an explicit claim-by-ID on an unheld parked row resumes it (`api/internal/items/open_pr_park.go:15-25`).
- **Who may change the ticket.** An agent-scope token may cancel only items it created, or items tagged `kind:stub`, `kind:test`, `kind:incident-followup`, `meta:auto-cancellable:true`, or a blocked item with a `superseded:*` tag (`api/internal/httpapi/cancelperm.go:10-18`, `:80-95`). It may patch only its own items and only cosmetic fields (`api/internal/httpapi/updateperm.go:11-18`). This is why the train worker can close its own conflict findings (`lib/merge-train-park-followup.sh:478`) but a different host's worker cannot, and why filings carry two different creators (`jon-ThinkPad-P1-Gen-4i-20260929` 317, `jon-warp-ui-laptop-34` 125 among the refused tickets).
- **The staff executor role.** `gyrum-devtools staff run --ticket warp#N` (`README-staff-run.md:1-11`, `lib/staff-run.sh`). It checks eligibility, builds the brief, claims into a sandboxed worktree, runs the coding model, and stops at "branch pushed" (`lib/staff-run.sh:7-8`). **What it does with a failure:** the endpoint is `pushed`, `blocked` or `failed` (`lib/staff-run.sh:296-301`); it posts one receipt comment on the ticket (`:367-373`) and, only for `failed` or `blocked`, one `pm-result/v1` to the Epic's live PM with the note "The operator reads the staff run receipt on the ticket and decides" (`:375-390`). The worker's own rule is "Stop rather than work around … say why" and "Finish with a report" (`templates/staff-run-rules.md:11-12`). Every run is attended: the overseer starts it and the operator approves it (`README-staff-run.md:5`). `staff-context.sh` is the read-only facade that tells a staff worker its ticket, claim and workspace (`staff-context.sh:9-11`, `:25-35`).
- **Outcome.** Only three exits exist today: a person acts; the train tail's tally closes the *owning* ticket when the pull request merges (`lib/merge-train-tail.sh:31-44`, `api/internal/httpapi/items_auto_tally.go:1-5`); or the ticket stays `ready` forever.

**The repair dispatch, for completeness.** When a candidate returns 11 with a signed-review reason, the pass calls `train_review_actions_dispatch` (`lib/merge-train-pass.sh:345-346`), which hands a packet to `scripts/pr-repair-loop.py --author-action dispatch` (`lib/merge-train-review-actions.sh:191-208`). That controller re-reads the pull request and the ticket, and returns `blocked` unless the ticket is unowned, in a `claimful` or `awaiting_merge` role, with no active source or verification job and capacity free (`scripts/pr-repair-loop.py:343-358`). An `awaiting_merge` row with no workspace also needs the fresh-adoption provider, and that refusal is what the train logs as `fresh-adoption-provider-unavailable` (`lib/merge-train-review-actions.sh:597-605`). If admitted, it starts a transient user unit capped at 2700 s that runs one model session to repair the pull request (`scripts/pr-repair-loop.py:454-458`). A refused dispatch is what the counter in the refused-repair row above counts. Capacity is one repair worker at a time, shared with the review lane (`scripts/pr-repair-loop.py:389-396`, `:447-449`).

**Where the path has no defined owner, stated plainly:**

1. Every watcher ticket except release-provenance is unclaimable by any agent, and no tool routes it to a person. The routing comment goes to the *owning* ticket (`lib/merge-train-park-followup.sh:534-536`), which is itself unclaimable or unowned.
2. Deposit findings never auto-close: the follow-up that would fold them into park-followup, warp#20956, is still `ready` and `agent-eligible-stale` (live read).
3. Refused-repair escalation says "operator action needed" but nothing clears it except a person removing the `train:operator-action` label (`lib/merge-train-review-actions.sh:122-126`).
4. `train-repair-poll` (5-minute timer, `~/.config/systemd/user/gyrum-train-repair-poll.timer`) is the only automatic repair lane. It selects **pull requests** labelled both `train:queued` and `train:stalled` (`~/.local/bin/train-repair-poll:113-118`), only in `gyrum-labs/devtools` (`:19`), one agent per 15 minutes, at most 3 live (`:81-92`), and it never reads Warp tickets. dark-factory, warp and ai-research pull requests have no automatic repair lane.
5. The GitHub `BLOCKED` state and the dead-provider state have no filer at all.

---

## 4. Duplicate-ticket design — warp#26128, pull request gyrum-labs/devtools#4419

**Status: IN REVIEW, NOT MERGED.** Read 14:15 UTC: `OPEN`, draft, `mergeStateStatus BLOCKED`, `reviewDecision CHANGES_REQUESTED` (gyrum-priya and gyrum-lin both currently request changes; earlier reviews dismissed), 11 commits, 16 files, head `afcfe110`. Read from the worktree `/tmp/gyrum-work/devtools-dedup-warp-26128` (branch `feat/dedup-warp-26128`).

Problem it closes: "672 ready filings citing 322 distinct pull requests measured 2026-12-17, one pull request carrying 45 live tickets" (`lib/warp-dedup-key.sh:7-10`).

**The dedup key** is `(repository, cited pull request number, event class)` (`lib/warp-dedup-key.sh:14`). The class is the title family, never collapsed across watchers (`:40-48`). Five families are recognised (`:87-115`): `deposit`, `conflict`, `lost-surface`, `refused-repair`, `dirty-conflict`.

**Rules as designed** (`lib/warp-dedup-key.sh:12-38`):

- **R1/R2 observe before file.** Look for an OPEN ticket with the same key; if found, record the new observation on it — one comment plus a same-value priority PATCH to bump `updated_at` — and never re-file (`:261-282`). Exactly one ticket is updated even when several match: the newest (`:271-273`).
- **R3** the key above. **R4** only an OPEN ticket blocks; `done` and `cancelled` do not (`:75`).
- **R5** the lookup follows `next_cursor` pagination, because a `page` parameter is ignored by the API (`:16-19`, `:127-168`).
- **R6 transition on resolution.** When a cited pull request reaches merged or closed, every OPEN filing **this watcher created** for it, any family, gets a best-effort audit comment and is cancelled (`:284-337`). "Own" needs both a recognised title family and `created_by` = this watcher's label (`:24-31`). A refused comment still lets the cancel proceed; an unknown own label cancels nothing and returns 3 (`:307-311`).
- **R7 fail closed.** If the lookup cannot be completed, nothing is filed and the caller sees return code 2 (`:32-38`, `:265-267`).

**Wiring** (`lib/merge-train-dedup-hooks.sh`): `train_dedup_conflict_observe` gates the conflict filer (`:34-62`) and logs `conflict-finding-updated` or `conflict-finding-suppressed`; `train_dedup_transition_filings` runs R6 from the train's terminal reconciliation and logs `watcher-filings-transitioned` or `-incomplete` (`:69-89`). The module changes `gyrum-merge-train.sh`, `auto-merge-watcher.sh`, `lib/merge-train-tail.sh`, `lib/merge-train-ticket-reclaim.sh`, `lib/merge-train-review-actions.sh` and `lib/merge-train-modules.sh`.

**Coverage gap the design states itself:** observe-before-file is wired at four sites (deposit, conflict, refused-repair, dirty-conflict). The lost-surface filing is not wired, because park-followup is pinned from growing until warp#20956 lands (`lib/warp-dedup-key.sh:49-56`).

**Design observations for the next phases (my reading, not review findings):**

- The design fixes *how many* tickets exist, not *who owns them*. Nothing in it adds `agent-eligible`, body sections, or a route to a person.
- R6's authorship pin is `created_by = own label`. The live refused tickets have two creators on different hosts, so a worker on one host will leave the other host's filings open (fail-safe by design, `:289-292`). Transition depends on the same host re-observing.
- The freshness PATCH is creator-only on the server (`:58-66`), so an observation recorded on another host's ticket is comment-only.

---

## 5. State diagram

```mermaid
stateDiagram-v2
    [*] --> Queued: enqueue
    Queued --> Serving: worker pass picks head
    Serving --> Merged: all green + signed review + merge
    Merged --> [*]: tally closes owning ticket

    Serving --> Conflict: CONFLICTING
    Conflict --> TicketConflict: file "merge-train conflict"
    Conflict --> Queued: human rebases + re-enqueues
    TicketConflict --> [*]: closed when PR merges/closes/re-queues

    Serving --> Behind: main moved
    Behind --> Serving: update-branch (once per service)
    Behind --> Serving: behind-only refusal, requeue in place (max 2)
    Behind --> TicketLost: caps spent, PR on no train surface
    TicketLost --> TicketStranded: not agent eligible, no owner

    Serving --> TerminalStall: rc=11 checks-failed / budget / policy / review-unprovable / reviewed-head-behind
    TerminalStall --> TicketDeposit: comment on owner + file "merge-train deposit"
    TicketDeposit --> TicketStranded: never auto-closes (warp#20956 open)
    TerminalStall --> RepairDispatch: rc=11, signed-review reason
    RepairDispatch --> Queued: dispatch accepted, author pushes fix
    RepairDispatch --> RefusalCount: dispatch refused
    RefusalCount --> RepairDispatch: next pass (count 1, 2)
    RefusalCount --> Escalated: 3rd consecutive refusal
    Escalated --> TicketRefused: dequeue, operator-action label, file (no dedupe)
    TicketRefused --> TicketStranded: unclaimable, duplicates on every re-serve
    Escalated --> Queued: human removes operator-action label

    Serving --> EvidenceUnverified: complete-pr refuses REFUSE/evidence_unverified
    EvidenceUnverified --> ReviewFindings: re-review at fresh head
    EvidenceUnverified --> Serving: re-review passes, enqueue

    ReviewFindings --> Queued: author repairs, re-sign
    ReviewFindings --> TicketStranded: nobody assigned

    Serving --> ReviewerUnavailable: all persona routes dead (exit 75)
    ReviewerUnavailable --> Serving: operator funds or reroutes
    ReviewerUnavailable --> TicketStranded: no filer exists

    Serving --> Blocked: BLOCKED + APPROVED, checks never re-register
    Blocked --> TicketStranded: no watcher, no filer

    Serving --> LeaseLost: token lease expires
    LeaseLost --> Queued: worker reclaims
    LeaseLost --> TicketLost

    [*] --> OwningTicketBlocked: child of rubric-pending epic, or blocked_by open
    OwningTicketBlocked --> TicketStranded: claim 409, operator-only unblock

    TicketStranded --> [*]: human acts (repair / close / park)
```

---

## 6. Not verified

- **Deployed Warp behaviour versus `origin/main`.** The live API reports `policy_version "v2"` (`v1` in the stale working tree), so the deployed server is newer than the checkout but I did not confirm it equals `fdf15c3ff`.
- **Whether an unheld `awaiting_merge` ticket is claimable today.** The warp SQL admits it (`api/internal/items/open_pr_park.go:25`, `:15-24`), but the devtools comment says such rows refuse claim with 409, "probed live 2026-10-12" (`lib/merge-train-ticket-reclaim.sh:12-17`). A claim is a mutation, so I did not test it. The two sources disagree and the design should not assume either.
- **Why refused-repair tickets duplicate.** The filer has no dedupe search, but the code also says the operator-action marker stops re-serving (`lib/merge-train-review-actions.sh:122-126`). I did not trace how 46 escalations happened for one pull request.
- **Root cause of the conflict and deposit duplicates.** Those filers dedupe through `gyrum-warp search --json "$url"`; I did not read the search implementation, so I cannot say whether a result cap causes the miss.
- **Why the auto-raised tickets also carry `meta:plain-summary-missing` and `meta:lint-flagged`.** Observed on every sampled item; origin not traced.
- **The decision list's class labels.** It labels dark-factory#2800's 45 tickets "deposit/refused" (decision-list.md:38), but all 46 live titles for that pull request are the refused family. The labels come from the list's generator, which I did not find. The class counts in section 1 are the list's own and may not match titles.
- **Cadence of the train worker itself.** I found `~/.config/systemd/user/gyrum-merge-train-ensure.timer` (5 min) and `~/.config/systemd/user/gyrum-train-feeder.timer` (10 min) on this host but did not read the feeder's full command.
- **Whether the auto-merge-watcher DIRTY ticket is `agent-eligible`.** Its body has full sections; no such ticket was in the live sample.
- **The list endpoint without a `status` filter is not a census.** Two identical unfiltered calls minutes apart returned 211 items and then 1. The numbers in this document come from status-filtered, cursor-followed reads. Anyone writing a watcher must use that shape.
- **Wave counts** are my regex classification of outcome text, not a field in the files. Many pull requests appear in several waves.
- **Line numbers in the `~/work/gyrum-labs/warp` working tree do not match this document.** That working tree is 3907 commits behind; `api/internal/items/open_pr_park.go` does not exist there at all. Use the copies under `/tmp/opencode/phase1/warp-origin-main/` or `git show origin/main:<path>`.
