# Stage map — ticket + pull request, creation to deploy

EPIC warp#26344 Phase 1 research. Documented from source on 2026-12-19. Read-only research; nothing was committed and no warp or GitHub mutation was made.

**Path legend (all paths are absolute; the same files are listed in `stage-map.cited-paths.txt`):**

- `D/` = `/home/jon/.gyrum/devtools/` (installed, canonical devtools)
- `W/` = `/home/jon/work/gyrum-labs/warp/` (warp checkout, HEAD `d25f13a34`)
- `C/` = `/home/jon/work/gyrum-labs/devtools/` (devtools sibling checkout used ONLY for the CI workflow files, HEAD `7bf32642f`)

**The single most important structural fact:** there are **two merge paths**, and which one a pull request takes is decided by one predicate, `train_admission_train_owns_ready <repo>` (`D/lib/train-admission.sh:23-32`). Today that predicate is true only for `gyrum-labs/devtools` unless `MERGE_TRAIN_FINAL_VALIDATION_REPOS` overrides it (`D/lib/train-admission.sh:22-31`). Every other repository uses GitHub auto-merge; devtools uses the self-hosted merge train. The campaign logs in `/tmp/opencode/review-*.log` are devtools runs, so they follow the train path.

A second fact that shapes everything below: **a pull request is not created when work starts.** `gyrum-start-work` does not push or open a draft pull request by default; the branch publishes at the first commit and the pull request is created by the first `gyrum-review-pr` or `gyrum-complete-pr` (`D/start-work.sh:1578`, `D/start-work.sh:4562`).

---

## 1. Stage table

| # | Stage | Owner (tool / file) | Trigger | Inputs | Outputs | What can fail here | Where the failure is recorded | Timing evidence |
|---|---|---|---|---|---|---|---|---|
| 1 | **Ticket exists in `ready`** | warp | a ticket is filed (not researched here — see Not verified) | — | row with `status='ready'` | — | — | — |
| 2 | **Claim** (before any clone) | `gyrum-start-work` → `claim_warp_ticket` (`D/start-work.sh:2274`), called at `D/start-work.sh:4022` | `gyrum-start-work <name> --ticket warp#N` | ticket number, `WARP_LABEL` | `status='in_progress'`, `claimed_by`, `lease_expires_at = now + 15 min` (`W/warp/api/internal/items/claim.go:181`, `:402-417`); `CLAIMED_TICKET_NUMBER` (`D/start-work.sh:2539`) | ticket held by another live holder (`D/start-work.sh:2378-2380` → warp returns 409 `state_conflict` with `expires_at`, `W/warp/api/internal/httpapi/claim.go:212-229`); unsatisfied `depends_on` → 412 (`W/warp/api/internal/httpapi/claim.go:233-238`); terminal ticket → 409 (`W/warp/api/internal/items/claim.go:396-399`); rubric gate 409 (`D/start-work.sh:2512`) | warp audit row (`W/warp/api/internal/httpapi/claim.go:63`); stderr of start-work; claim released on bail via the EXIT trap (`D/start-work.sh:4053` → `start_work_release_claim_on_bail` `:1919-1937`, routed through `warp-release.sh`) | none (no marker) |
| 3 | **Workspace + branch + metadata** | `gyrum-start-work` | claim succeeded | local canonical clone or GitHub | sibling clone at `~/work/gyrum-labs/<repo>-<slug>/` (`D/start-work.sh:4097` local clone `--depth=10`, `:4104` GitHub fallback); branch `feat/<slug>` + empty commit (`:1404-1405`); `.gyrum/session-id` (`:4311`); `.gyrum/branch-meta.json` (`:4323`); worktree-registry row (`:4348`); hooks activated (`:4232`); heartbeat daemon (`:4420`); WIP-checkpoint loop (`:4438`) | stale local main (`D/start-work.sh:1383-1392`); HEAD did not advance to the feature branch (`:1416`); workspace path already active (`:3969-3976`); clone failure (`:4104-4107`) | `~/.gyrum/start-work-recovery.log` for auto-cleans (`D/start-work.sh:3917-3932`); stderr; claim rolled back by the EXIT trap | none |
| 4 | **Commit** | `commit-msg` hook (`D/.githooks/commit-msg:11` → `D/commit-msg.sh`) | `git commit` | message file | commit, or refusal | hard-wrapped paragraph → "Commit blocked" (`D/commit-msg.sh:361`); over-stuffed paragraph (`D/commit-msg.sh:672-675`) | stderr only | none |
| 5 | **Push** | `pre-push` hook (`D/.githooks/pre-push:10` → `D/pre-push.sh`) | `git push` | branch name, pushed refs | remote branch; CLAUDE.md stamp refresh commit if drifted (`D/pre-push.sh:302-327`) | no branch-meta on a `feat/*` branch (`D/pre-push.sh:168-179`); branch-meta not written by start-work (provenance, `:196-217`); push from the canonical clone (`:108-134`); tracked `.gyrum/pr-body*` (`:182-192`); light build/test/lint gates (`:2-4`, `:467-473` infra-only skip, `:385` docs-only fast path) | `~/.gyrum/admin-overrides.log` for audited skips; stderr | none |
| 6 | **Review pre-flight** | `gyrum-review-pr` | operator or agent runs `gyrum-review-pr` (optionally `--ship`) | branch, branch-meta | ledger bound to the ticket (`D/review-pr.sh:5100`); lease keepalive (`D/review-pr.sh:5147`); local HEAD == origin (`D/review-pr.sh:5172`); changelog fragment (`D/review-pr.sh:5254`) | warp ownership check (`D/review-pr.sh:5113-5125`); head not pushed (`D/review-pr.sh:5172-5179`); missing changelog fragment → `FRAGMENT-SEEDED`, re-run (`D/review-pr.sh:5264`) | `findings_write` (`gyrum-review-findings.json`), read by `gyrum-recover`; step ledger `review-pr.*` | `pre-flight` marker seen in only 2 of 541 logs |
| 7 | **Structural gates** (build → test → lint → gates → smoke → gates) | `gyrum-review-pr` + `D/lib/checks.sh`, `D/lib/review-checks.sh` | pre-flight passed | diff vs base | pass/fail count `FAIL`, per-gate timing ledger (`D/lib/checks.sh:122`), receipts summary (`D/review-pr.sh:11145-11146`) | any gate: `record_fail` (`D/lib/checks.sh:35`); `FAIL>0` → `REVIEW-FAILED` (`D/review-pr.sh:11148`) | `gyrum-review-findings.json`; `~/.gyrum/admin-overrides.log` for `--skip-*` | gates#1 p50 96 s; post-smoke gates p50 146 s (section 3) |
| 8 | **Persona panel** | `gyrum-review-pr` (`D/review-pr.sh:11828` header, `:13186` begin, `:13624` end) + `D/lib/persona-recusal.sh`, `D/lib/persona-ruling-quorum.sh` | structural gates passed | pinned diff + manifest | formal approvals / rejections; Dana advisory (informational only, `D/review-pr.sh:13628-13632`); curator pass/block | recusal (`D/lib/persona-recusal.sh:1-14`, `D/review-pr.sh:12707-12720`); quorum `APPROVED >= NEED_APPROVALS AND REJECTED == 0 AND CURATOR_PASS == 1` (`D/review-pr.sh:13637`) else `REVIEW-FAILED` (`D/review-pr.sh:13851-13869`) | PR comment from each persona; `record_fail "persona-review …"` (`D/review-pr.sh:13867`); findings file | personas START reached at p50 337 s after process boot (n=365) |
| 9 | **Approval side effects** | `gyrum-review-pr` success branch (`D/review-pr.sh:13737-13833`) | quorum met | pull request number | body commit-log splice + `Closes warp#N` (`D/review-pr.sh:13671-13696`); deploy-readiness comment (informational, `D/review-pr.sh:13742-13775`); `train_admission_mark_ready` (`D/review-pr.sh:13795`); auto-merge enrol or train hand-off (`D/review-pr.sh:13790-13792`); structural-checks status published (`D/review-pr.sh:13826`); final line `READY-TO-MERGE` (`D/review-pr.sh:13833`) | enrol failure → `review_failed_finish 1` (`D/review-pr.sh:13790-13792`); train hand-off never fails review, labels `train:stalled` after 3 retries (`D/lib/review-train-handoff.sh:8-24`) | PR thread; `train:stalled` label; handoff journal | — |
| 9b | *(train repo only)* **Hand-off to the train** | `review_train_handoff` (`D/lib/review-train-handoff.sh:1-70`), called from `review_auto_merge_after_approval` (`D/lib/auto-merge-enrol.sh:145-151`) | review reached quorum in a train repo | reviewed worktree | `MERGE_TRAIN_CONFIRM_LIVE=1 gyrum-complete-pr --train` | GitHub-read blip (transient, 3 retries 30 s apart) vs real refusal (`D/lib/review-train-handoff.sh:8-24`) | `train:stalled` label + PR comment + journal line | — |
| 10 | **CI required checks** | GitHub Actions: `ci-light` on `opened, synchronize, reopened` (`C/.github/workflows/ci-light.yml:32-44`); heavy `ci` on `pull_request: types: [ready_for_review]` and `push: main` (`C/.github/workflows/ci.yml:73-98`) | push / ready transition | commit | required check conclusions | red or pending checks; in a train repo the heavy lane only starts when the train marks the pull request ready (`D/lib/train-admission.sh:3-7`) | GitHub check runs; `train:stalled reason=checks-failed` (stage 12) | not measured (see Not verified) |
| 11 | **`gyrum-complete-pr` gates → route** | `gyrum-complete-pr` | operator/agent runs it (or `--ship` execs it, `D/review-pr.sh:5216-5246`) | branch | route decision: train / auto-merge / direct | merge-gate sweep ends (`D/complete-pr.sh:3295`); adaptive policy from warp `GET /api/v1/flow-time?window=14d` (`D/complete-pr.sh:3176-3194`); pilot routing needs a live worker (`:3212-3228`); `--train` enqueue + optional kick (`:3263-3283`); pre-enrol refusals DIRTY / BEHIND / BLOCKED (`:4837`, `:4853`, `:5059`); quorum gate (`:6098`, `:6110`); main-health breaker (`:4238`) | any of the above → exit non-zero with a named token; train enqueue refusal exit 4 (`D/gyrum-merge-train.sh:122-126`) | stderr tokens (`MERGE_BLOCKED_*`, `ENROLLED-NOT-YET-MERGED — …`); `~/.gyrum/merge-train.jsonl` | `complete-pr.gates` marker appears in 24 logs (always at `+0s`, its own process) |
| 11b | *(non-train)* **Enrol + poll** | `_perform_merge_with_auto` (`D/complete-pr.sh:4485`) | route = auto-merge | branch | `gh pr merge --auto --merge` (`D/complete-pr.sh:5215`); watcher daemon (`:5268`); poll (`:5357`) | DIRTY / BEHIND / BLOCKED before enrol; red required check (`:5705`); timeout → `AUTO-MERGE-PENDING` (`:5721-5726`) | final stdout line: `AGENT-TERMINAL — merged` (`:8049`) vs `ENROLLED-NOT-YET-MERGED — BLOCKED/TIMEOUT/POLL_DISABLED` (`:5804-5814`); truth gate reads `mergedAt` (`:5766`) | not measured |
| 12 | **Merge-train service** *(train repo)* | `gyrum-merge-train run` worker: `cmd_run` (`D/gyrum-merge-train.sh:1535`), `train_pass` (`D/lib/merge-train-pass.sh:197`), `train_service_pr` (`D/gyrum-merge-train.sh:1153`) | a worker holds the per-repo token (the claim heartbeat is the lease, `:1566-1597`) | queue = pull requests labelled `train:queued` (`D/lib/merge-train.sh:158`), ordered by first "train: enqueued" comment | revalidated, current pull request merged with `gh pr merge --merge --delete-branch --match-head-commit` (`D/gyrum-merge-train.sh:1367-1368`); post-merge tail (`:1381`) | CONFLICTING → `train:conflict` + dequeue + finding, rc 10 (`:1177-1184`); checks red → `train:stalled reason=checks-failed` (`:1265-1269`); budget exceeded → `train:stalled` (`:1309-1314`); merge rejected by policy → `train:stalled reason=merge-policy-blocked` (`:1473-1479`); transient stalls requeue in place (`:1300`); base moved → base-guard refresh (`:1438-1443`) | `~/.gyrum/merge-train.jsonl` (`_log` events: `conflict`, `stalled`, `stall-requeue`, `merged`, `tallied`); PR labels + comments; exit codes 0/1/3/4 (`D/gyrum-merge-train.sh:112-126`) | enqueue positions seen in campaign: pos 2–96 (section 3) |
| 13 | **Service order, repair, escalation** | `merge_train_order_queue` (`D/lib/merge-train.sh:34-46`); breaker (`D/lib/merge-train-breaker.sh:1-30`); ticket reclaim (`D/lib/merge-train-ticket-reclaim.sh:1-40`); PM wake (`D/lib/merge-train-pm-wake.sh:1-40`); on-fire lane (`D/lib/merge-train-on-fire.sh:1-40`) | every stall / every pass | queue records, JSONL | order = on-fire lane (one candidate) → `train:priority` → FIFO (`D/lib/merge-train.sh:34-46`, `D/lib/merge-train-on-fire.sh:15-18`); ≥3 same-reason terminal stalls in a pass → one incident ticket (`D/lib/merge-train-breaker.sh:7-13`, called at `D/lib/merge-train-pass.sh:453`, `:467`); terminal stall → deposit notice on the owning ticket + a claimable "merge-train deposit" repair ticket (`D/lib/merge-train-ticket-reclaim.sh:17-32`, called at `D/lib/merge-train-pass.sh:472`); checks-failed stall wakes the epic PM with outcome "blocked" (`D/lib/merge-train-pm-wake.sh:34`) | repair finding never filed (best-effort, "always returns 0", `D/lib/merge-train-ticket-reclaim.sh:42-45`); recover capped at 3 attempts per pull request per day (`D/lib/merge-train-management.sh:37-60`) | warp ticket comments; `~/.gyrum/merge-train-recoveries` ledger | — |
| 14 | **Warp tally / close** | non-train: `gyrum-complete-pr` auto-tally (`D/complete-pr.sh:7211-7235`); train: `train_tail` (`D/lib/merge-train-tail.sh:33-45`) | merge confirmed | close-verb tickets parsed from the pull request body (`D/lib/merge-train.sh:76-82`) | `POST /api/v1/items/auto-tally` → `status='done'`, `pr_url` (`W/warp/api/internal/items/auto_tally.go:1-19`, `:89`), verified at `D/complete-pr.sh:7332`; train path calls `gyrum-warp complete` per ticket (`D/lib/merge-train-tail.sh:38`) | blocked tickets are skipped, never auto-closed (`W/warp/api/internal/items/auto_tally.go:13-15`); forward-reference sections suppress the close (`D/complete-pr.sh:7191`); `Part-of` is not tallied (`D/lib/merge-train-tail.sh:32`) | audit rows with actor `pr_auto_tally` (`W/warp/api/internal/httpapi/items_auto_tally.go:46`); `::gyrum-complete-pr-summary::` line (`D/complete-pr.sh:8019-8028`); JSONL `tallied` / `tally-skipped` | — |
| 15 | **Tag / deploy hand-off** | `ensure_version_tag` (`D/complete-pr.sh:6511`, scheme in `D/lib/version-tag.sh:1-17`); `drain-automerge` workflow on `push: main` + hourly cron (`C/.github/workflows/drain-automerge.yml:88-102`) | merge landed | merge SHA | VERSION-anchored tag pushed (`complete-pr.tag` span, `D/complete-pr.sh:6508-6527`); deploy-readiness verdict already posted at stage 9 | tag push failure → `TAG_PUBLICATION_FAILED`, "merge is landed but the release tag did NOT push" (`D/complete-pr.sh:6515-6520`) | stderr; step ledger | — |

### Lease and status facts that the table leans on

- Warp item statuses are exactly five: `ready`, `in_progress`, `blocked`, `done`, `cancelled` (`W/warp/api/internal/items/item.go:17-21`). There is no `awaiting_merge` status in the warp Go source (see Not verified).
- Claim is a single guarded `UPDATE`: only `status='ready'`, `reserved_for` null-or-equal, and every `blocked_by` row `done` (`W/warp/api/internal/items/claim.go:402-417`).
- Lease is 15 minutes (`W/warp/api/internal/items/claim.go:181`); an expired lease is swept back to `ready` with `FOR UPDATE SKIP LOCKED` (`W/warp/api/internal/items/claim.go:755-773`). The devtools side keeps a background heartbeat for the whole review so the lease does not lapse mid-review (`D/review-pr.sh:5126-5140`).
- `Complete` requires `status='in_progress' AND claimed_by=$actor` (`W/warp/api/internal/items/claim.go:586-595`); auto-tally exists precisely because it does not need a claimer (`W/warp/api/internal/items/auto_tally.go:8-11`).
- `Block` releases the claim; `Unblock` returns to `ready` (`W/warp/api/internal/items/claim.go:601-631`).

---

## 2. Lifecycle diagram

```mermaid
stateDiagram-v2
    direction TB
    [*] --> TicketReady : ticket filed (warp)
    TicketReady --> TicketInProgress : gyrum-start-work POST /claim (15-min lease)
    TicketReady --> TicketReady : lease expires, sweeper returns to ready
    TicketInProgress --> TicketReady : start-work bails (EXIT trap releases claim)
    TicketInProgress --> TicketReady : gyrum-warp release / block

    state "pull request lifecycle" as PR {
        [*] --> LocalBranch : gyrum-start-work (branch + branch-meta, NO push)
        LocalBranch --> Committed : git commit (commit-msg hook)
        Committed --> Pushed : git push (pre-push hook)
        Pushed --> Pushed : pre-push refused, fix and push again
        Pushed --> OpenDraft : first gyrum-review-pr / gyrum-complete-pr creates it
        OpenDraft --> Reviewing : gyrum-review-pr
        Reviewing --> Reviewing : structural gate fails (REVIEW-FAILED, findings file)
        Reviewing --> Reviewing : persona quorum not met (REVIEW-FAILED)
        Reviewing --> Approved : quorum met (READY-TO-MERGE)

        state "merge route A: every non-train repo" as A {
            Approved --> AutoMergeEnrolled : gyrum-review-pr enrols GitHub auto-merge
            AutoMergeEnrolled --> AutoMergeEnrolled : BEHIND, auto-merge-watcher updates branch
            AutoMergeEnrolled --> Merged : GitHub lands it when checks pass
            AutoMergeEnrolled --> OpenDraft : red check / DIRTY (ENROLLED-NOT-YET-MERGED)
        }
        state "merge route B: gyrum-labs/devtools" as B {
            Approved --> TrainQueued : review_train_handoff → gyrum-complete-pr --train (gyrum-merge-train enqueue)
            TrainQueued --> TrainStalled : checks red / budget / policy (train:stalled, dequeued)
            TrainStalled --> TrainQueued : repair ticket re-enqueues (--priority)
            TrainQueued --> TrainConflict : CONFLICTING (train:conflict, dequeued)
            TrainConflict --> TrainQueued : rebase, re-enqueue
            TrainQueued --> TrainInProgress : train marks ready (starts heavy ci), head green
            TrainInProgress --> Merged : gh pr merge --merge --match-head-commit
        }
        Merged --> Tagged : ensure_version_tag (complete-pr tail or train tail)
    }

    TicketInProgress --> TicketInProgress : heartbeat every ≤5 min
    Merged --> TicketDone : auto-tally POST /items/auto-tally (Closes/Fixes/Resolves)
    TicketDone --> [*]
    Tagged --> [*] : operator-fired deploy (deploy-readiness verdict is informational)
```

Driver per transition, in order of the diagram: warp sweeper (`W/warp/api/internal/items/claim.go:755-773`); `gyrum-start-work` (`D/start-work.sh:4022`, `:4053`); git hooks (`D/.githooks/pre-push:10`, `D/.githooks/commit-msg:11`); `gyrum-review-pr` (`D/review-pr.sh:11148`, `:13637`, `:13790-13833`); route A enrol `D/lib/auto-merge-enrol.sh:179-209` + `D/complete-pr.sh:5215`; route B `D/lib/review-train-handoff.sh:1-70` + `D/complete-pr.sh:3263`; train worker `D/gyrum-merge-train.sh:1153-1481`; tally `D/complete-pr.sh:7211`, `D/lib/merge-train-tail.sh:33-45`; tag `D/complete-pr.sh:6511`.

---

## 3. Where the time goes (campaign logs)

**What the markers mean.** `[+Ns] <step>…` is printed by `step_begin` as **elapsed seconds since the process started** (`D/lib/step-span.sh:336-339`: `OPEN_START − BOOT`). It is a START offset, not a duration. Durations below are therefore the gaps between consecutive markers in the same log. Phase names are opened by `review_phase` (`D/lib/review-step-phases.sh:242-262`); the smoke gate re-opens `gates` after it (`D/review-pr.sh:8861`, `:8973`).

**Files used:** `/tmp/opencode/review-*.log` + `/tmp/opencode/rp-*.log` = 834 files; 541 carry at least one marker. Outcomes counted over `/tmp/opencode/results-*.tsv` + the same logs.

| Measure | n | p50 | p90 | max | min |
|---|---|---|---|---|---|
| Process start → `review-pr.gates` starts | 509 | 17 s | 233 s | 3025 s | 5 s |
| `review-pr.gates` #1 start → `review-pr.smoke` start (build/test/lint + first gate sweep) | 500 | 96 s | 294 s | 3787 s | 9 s |
| `review-pr.smoke` start → `review-pr.gates` reopens, when smoke actually ran | 84 | 1 s | 1 s | 7 s | 1 s |
| Smoke was a no-op (reopen in the same second as the start) | 416 of 500 | — | — | — | — |
| `review-pr.gates` #2 start → `review-pr.personas` start (post-smoke sweep + persona pre-flight) | 338 | 146 s | 305 s | 953 s | 37 s |
| Process start → `review-pr.personas` starts | 365 | 337 s | 771 s | 3345 s | 55 s |
| `pre-flight` start → first gates start | 22 | 36 s | 239 s | 335 s | 7 s |

Reading:

1. **The structural sweep, not the smoke test, is the measured cost before the personas start: ~96 s + ~146 s at the median.** In 416 of 500 runs the smoke phase opened and closed within the same second, so in this campaign (devtools, a shell-only repository) the "top-2 wall-clock gate" comment at `D/review-pr.sh:8856-8860` does not match what happened.
2. **Personas start ~5.6 minutes after the process starts (p50 337 s).** The persona phase's own duration cannot be derived from these markers because nothing in the log marks its end (Not verified).
3. **The tail is heavy.** p90 to reach personas is 771 s and the max is 3345 s, i.e. a handful of runs spent most of an hour before a single reviewer was called.
4. **Most campaign reviews did not pass on the recorded run.** Of the 541 marker-bearing logs, 426 contain `REVIEW-FAILED`, 106 contain `READY-TO-MERGE`, 8 contain `FRAGMENT-SEEDED`. In the results files the outcome column is dominated by `SKIP` (36), `TIMEOUT` (24), `PROVIDER-DEAD-CONFIRMED` (20), `FAILED` (18), `FAILED-REVIEW` (16), `PROVIDER-DEAD` (13).
5. **Enqueue is fast but the queue is deep.** `TRAIN-ENQUEUED` / `ENROLLED-NOT-YET-MERGED — TRAIN` appear in 30–32 files; the recorded `queued pos=` values range from 2 to 96 (mode 66, seen 3 times; 90, 71, 65 twice each). The enqueue itself returns in seconds (`D/complete-pr.sh:3229-3247`); the wait is the queue.
6. `complete-pr.gates` appears in 24 logs always at `+0s`. That is a separate process (`--ship` execs `gyrum-complete-pr`, `D/review-pr.sh:5216-5246`) with its own boot time, so it must not be subtracted from review markers.

---

## 4. Not verified

Marked explicitly. None of the following was confirmed from source in this pass; do not treat any of them as fact.

1. **Persona phase duration.** No end marker exists in the campaign logs; `review_personas_end` writes to the step ledger spool (`D/lib/review-step-phases.sh:307`), not to stdout. The per-persona ledger (warp#7676) was not read from a spool file.
2. **Ticket creation (stage 1).** How tickets are filed and validated (`gyrum-warp add`, cluster/substrate gates) was not researched.
3. **`awaiting_merge`.** `D/lib/merge-train-ticket-reclaim.sh:12-15` says awaiting-merge rows refuse claim with 409. No such status exists in `W/warp/api/internal/items/item.go:17-21` and `grep -i awaiting` over the warp Go source returns nothing outside tests. Either it lives in a different warp component, a newer warp commit than `d25f13a34`, or it is a tag; unresolved.
4. **Heavy CI duration (stage 10).** Not measured; the logs carry no check-run timestamps. The train's own budgets are 1800 s per poll, 1800 s pending extension, 10800 s hard cap (`D/gyrum-merge-train.sh:138-146`), but actual run times were not measured.
5. **Merge-train wait time per position** (how long a pull request at pos N waits). `~/.gyrum/merge-train.jsonl` exists as a source but was not read; only the `queued pos=` printout was used.
6. **Deploy.** No workflow in `C/.github/workflows/` was found that deploys devtools on a tag; `review-pr`'s deploy-readiness verdict is explicitly informational (`D/review-pr.sh:13736-13738`). Whether any automated deploy consumes the tag from stage 15 was not confirmed.
7. **`D/lib/merge-train-lease.sh`, `D/lib/merge-train-preflight.sh`, `D/lib/merge-train-management.sh` bodies** beyond their headers, and `D/lib/persona-review-evidence.sh` / `D/lib/persona-verdict.sh` entirely. The brief listed them; only headers and call sites were read.
8. **Which exact gates run inside `gates` #1 vs #2.** The split at the smoke boundary is known (`D/review-pr.sh:8861`, `:8973`); the per-gate ledger (`gate_timings_report`, `D/review-pr.sh:11147`) was not parsed from the logs.
9. **Why 293 of 834 logs have no marker at all** (step-span disabled, no ticket uuid, or a different entry point) was not investigated.
10. **`D/complete-pr.sh` direct-merge arm** (`gh pr merge --admin`, `:6061`) — when it is reached (auto-merge not enabled on the repo, `:5858-5860`) was read only as comments, not traced through branch-protection settings.
11. **The warp heartbeat interval.** CLAUDE.md says every ≤5 min; the warp-side handler exists (`W/warp/api/internal/httpapi/claim.go:372`) but the client cadence in `D/lib/heartbeat.sh` was not read.
