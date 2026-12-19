# Merge-Train Pipeline Architecture — Research Plan

EPIC warp#26344 · built on the warp#26100 campaign's measured evidence · 2026-12-19
Companion to the presentation deck (`merge-train-architecture-plan.pptx`).

## Why this research exists

The 2026-12-17/18 campaign triaged all 758 merge-train tickets to exhaustion and measured the real pipeline end to end while re-signing stalled PRs through it. What that produced — and what no existing document provides — is empirical knowledge of a pipeline that has never been mapped: two test layers running in different places (review-time smoke locally, 98–190s per pass; CI-required checks as shard sets — bash-tests at 24 shards — on the self-hosted runners), a persona verdict layer that takes ~3 seconds per call, stuck states with no written triage paths, and a watcher re-filing failure that manufactured up to 8 new refused-class tickets per hour (fix built: warp#26128).

The operator's own testimony on GitHub Actions: *"the GitHub Actions version was very quick to put together but it's a real pain to sort"* — recorded as primary evidence for the replacement study.

## Phases (each gated by a presentation to the operator)

### Phase 1 — Current-state map

Exhaustive documentation, from source: every pipeline stage (queue take → claim → branch prep → structural gates → shard fan-out → review smoke → persona panel → train enqueue → positions → merge → tally → deploy), every check's definition and placement (including the integration-pin case, mapped from the workflow definitions), every stuck state and its triage path (DIRTY, BEHIND, BLOCKED, evidence-unverified, rubric-gated, leaseless claims), and the auto-raised ticket flow (issue → watcher → queue → staff-executor handling). Diagrams as mermaid in-repo. Gate: `bash test/pipeline-doc-coverage.test.sh` — every documented artifact resolves to a source artifact that exists.

### Phase 2 — Experiments

1. **Duplication census** — which checks re-run the same work across stages (review-time smoke vs CI suites vs shard re-entry), quantified in re-executed work.
2. **PR queue-time measurement** — stage-by-stage wall clock across a real PR cohort (the campaign's re-signed cohort is the seed cohort).
3. **Repo-size vs pipeline-time analysis** — does repo scale drive the smoke/shard cost.
Gate: `bash test/pipeline-experiments.test.sh` — data files with method headers and reproducible commands.

### Phase 3 — Designs

1. **GHA replacement** — queue-native workers reading the merge-train, registering and running tests on the **existing self-hosted runner fleet**; scope: document-first, decision after the current-state map (operator's recorded call).
2. **Stacked-epic branches** — the operator's design: epic = integration branch, tickets = branches of the epic branch, merging down as they complete; **tickets close on epic-branch merge**; the epic branch runs the test+review gauntlet once and merges to main once, closing the epic. Research covers the tally contract, queue ordering, conflict dynamics, and the revert story.
Gate: design docs + final presentation; the operator decides on implementation.

### Architecture position (recorded 2026-12-19, operator design session)

**Hexagonal; warp is the spine; no new database.** Stage logic never touches a DB or gh directly — ports and adapters only:

- **Ports:** QueuePort (warp API), SourcePort (gh), TestRunnerPort (runner fleet), NotifyPort (warp lifecycle events).
- **Adapters:** warp adapter, gh adapter, runner adapter — each the only code touching its backend.
- **Notification:** the queue *is* the callback. Stage completion = a warp state transition (lifecycle events already exist). Workers lease the next unit of work; **the failure-triage agent is just a worker whose filter is failure states** — no new mechanism (YAGNI on webhooks).
- **gh callback surface:** submit creates a check-run whose `details_url` points at the warp item; stage checks append as check-run updates through the gh adapter.
- **CLI:** `mt submit / status / results` — thin client over the warp API; submit registers check-runs ("append for checks").
- **On pass:** enqueue into the merge train — the deploy decision stays with the existing train contract (YAGNI; no new deploy machinery).
- **Caching:** gh caches stay in gh via the adapter; warp holds orchestration state, never build artifacts.
- **Schemas to draft:** submit payload, stage-transition event, verdict record, check-run registration — derived from existing warp/audit shapes so integration docs describe real structures.

### Shadow testing & the core loop (operator design session, 2026-12-19)

**New project, shadow-tested against the current system.** The new system ships as a separate project (`src/` code, `docs/` architecture + schemas + integration guide, `research/` phase findings, `tests/` integration). It runs BESIDE the current GH-Actions system on the same references, computes its own verdicts in shadow (no authority writes), and we diff outcomes — parity rate, stage timings, flakiness. Authority transfers only after parity is proven on a real cohort.

**The atomic loop — the biggest part of the system:**

1. **Register a reference** — `mt submit <warp#N | owner/repo#PR>`. The reference is the ONLY handoff; everything else is derived.
2. **Resolve details** — from warp (ticket → repo/branch/PR, claim state, lifecycle) and gh (PR head SHA, files, mergeability, CI outcomes) via the adapters. Source-of-truth rules pinned: gh owns PR facts; warp owns lifecycle/tally; the system owns only its own stage state + verdicts.
3. **Status change either way** — every transition writes a warp lifecycle record (the audit/dashboard view) AND a gh check-run (the PR view, `details_url` → warp). Pass and fail are both first-class: a fail lands in the triage worker's filter (a worker leasing failed items).
4. **Pass → deploy** — a pass produces the deploy-ready verdict and enqueues into the merge train; merge → tag → deploy stays with the existing train contract. Fail-closed: ambiguous evidence is never a pass; the signed-quorum/veto rules (warp#14846) stay authoritative; no new deploy gate is invented.

**Testing layers (integration-first):**

- Offline replay: recorded campaign logs (review logs, PR states, shard results) replayed through the pure state machine → transitions must match history.
- Live fixtures: real warp API + test org/repo pair.
- Shadow runs on live PRs (dual-run beside GH Actions, verdict diff).
- Canary ticket through the new system for real; then cutover.

**Deploy boundary (thought through):** the system owns UP TO the merge decision; the train owns merge→tag→deploy. Shadow mode never enqueues (records only). The deploy handoff is a named contract: verdict record + train enqueue payload.

### Transition strategy & parity rules (operator design session, 2026-12-19)

- **External-contract parity is the proof bar.** Shadow testing proves the new system matches the current at the EXTERNALS — same check-run outcomes, same pass/fail semantics, same PR-state effects, same exit statuses. Internal parity is implementation detail; contract parity is the gate.
- **Strangler + hexagonal are the same coin.** Hexagonal ports define the external contract; the current GH-Actions system is one adapter behind it, the new worker is another. Each stage (shard fan-out, check registration, review) is wrapped behind the port, shadowed, then strangled — piece by piece, each swap individually reversible; the old adapter stays reachable until its stage is fully cut over.
- **Rollback at every point.** The state machine carries explicit rollback transitions: any issue at any stage sends the pipeline back to the previous stage (re-queue). At project level, any parity mismatch sends the effort back to the previous phase — a named transition, not a re-plan.
- **Test semantics parity.** The new system runs the SAME test definitions and expectations as the current system. Permitted divergence only when a current test is demonstrably broken — documented and separately reviewed, never bundled into cutover.
- **Staff agreement required.** Marcus (architecture), priya (security/YAGNI), lin (TDD/idioms), dana (docs) confirm the design docs via the review process; their sign-offs are the record cited in the phase-gate presentations.

## Advantages

- One tested epic-merge instead of N independent main-merges — pipeline cost paid once per epic.
- Queue-native workers on owned machines — no Actions restrictions, no forced registration paths.
- Early progress signal — tickets close as they land on the epic branch.
- The system documented for the first time — every stage, shard, gate and stuck state on one map.

## Issues this resolves

- Watcher re-filing flooding the queue (warp#26128 fix lands via this epic's review).
- Smoke-stage wall time dominating reviews (112–393 s vs 3s verdicts — Phase 2 quantifies the dedup opportunity).
- Stuck PRs with no triage path — Phase 1 names every one.
- Auto-raised tickets with no defined owner — the staff-executor contract gets written down.

## Constraints recorded

- Every claim sourced from code or measured logs — no memory-quoted facts.
- Diagrams as mermaid in-repo.
- The campaign finishes its batch then parks; research never contends with it for review capacity.
- Costs and schedules are operator-owned — this plan carries no commitments beyond the phase gates.

## Open items

- New repo `gyrum-labs/merge-train-architecture`: creation deferred on GitHub API rate limit (campaign's gh call volume); retries next window.
- The persona review lane is funded (deepseek) — research docs land via PRs so the personas review and confirm each phase's findings (the operator's requirement that team members confirm the details).

## Work checklist (kept current — lands in `docs/checklist.md`)

### Research epic — warp#26344

**Presentation requirements (see docs/presentation-requirements.md)**
- [x] HTML/CSS deck (12 slides) with SVG diagrams — diagrams are first-class alongside text (UX/UI standard)
- [x] Motion graphics (staggered entrances, animated dashed flows, pulsing nodes, reduced-motion respected)
- [x] Talk track per slide in-deck (Talk-track panel / N key) + TALK-TRACK.md
- [x] Playwright visual validation: 12/12 slides screenshotted at 1600×900, unique renders, zero console errors, visual inspection + fixes (hash-nav bug, clipped labels, label overlap)
- [x] Requirements documented (REQUIREMENTS.md → docs/presentation-requirements.md)
- [ ] ElevenLabs voice synthesis (script ready; deck wired for narr/<n>.mp3) — key not found in this machine's env/process-env/config; needs the key location

**Plan & setup**
- [x] Research EPIC filed (warp#26344, phase-gated, linked to campaign warp#26100) — 2026-12-19
- [x] Plan document + HTML/CSS presentation (12 slides, graphics + motion + talk track) — 2026-12-19
- [x] Design decisions recorded from operator sessions: document-first · epic-branch tally · existing runner fleet · sequential phase gates · shadow testing · core loop · strangler+hex transition · rollback transitions · test parity · staff sign-off
- [ ] Repo `gyrum-labs/merge-train-architecture` created (BLOCKED: GitHub API rate limit from campaign calls — retries hourly)
- [ ] Plan doc + presentation landed in repo via PR (docs/ + presentation asset)

**Phase 1 — current-state map**
- [ ] Stage map: queue take → claim → branch prep → structural gates → shard fan-out → review smoke → personas → train enqueue → merge → tally → deploy
- [ ] Every check definition + placement (structural-checks, bash-tests shards, integration-pin, doc-truth, …) from source
- [ ] Stuck-state taxonomy + triage paths (DIRTY, BEHIND, BLOCKED, evidence-unverified, rubric-gated, leaseless claims)
- [ ] Auto-raised ticket flow (issue → watcher → queue) + staff-executor contract
- [ ] Diagrams (mermaid) in docs/
- [ ] Gate: `test/pipeline-doc-coverage.test.sh`
- [ ] Phase-gate presentation #1 → operator approval

**Phase 2 — experiments**
- [ ] Duplication census (which checks re-run the same work)
- [ ] PR queue-time measurement (real cohort, stage-by-stage; campaign logs as seed)
- [ ] Repo-size vs pipeline-time analysis
- [ ] Gate: `test/pipeline-experiments.test.sh`
- [ ] Phase-gate presentation #2 → operator approval

**Phase 3 — designs**
- [ ] GHA-replacement design (queue-native workers, existing runner fleet)
- [ ] Stacked-epic-branch design (tally contract, ordering, conflicts, revert)
- [ ] Shadow-testing plan (offline replay → live fixtures → shadow runs → canary → cutover)
- [ ] Core loop design + schemas (submit payload, stage-transition event, verdict record, check-run registration)
- [ ] Transition design: strangler + hexagonal ports; rollback transitions; test parity rules
- [ ] Integration documentation (how to integrate with the system)
- [ ] Staff sign-off via review (Marcus · priya · lin · dana)
- [ ] Phase-gate presentation #3 → operator decision

### Campaign warp#26100 (finish batch, then park — operator call)
- [x] Triage of all 758 merge-train tickets → 322 distinct PRs; 297-entry decision list
- [x] 40 stale tickets cancelled (audited)
- [x] 10 PRs re-enqueued (4 merged: #3427 #3493 #3939 #4005; 2 in train #4009 #4047; 4 more queued)
- [x] Structural tickets filed: warp#26128 (dedup fix — implemented, IN REVIEW PR #4419, 3rd pass), warp#26298 (branch-meta), warp#26299 (changelog-recorder), warp#26346 (shellcheck -x hang)
- [x] Playbook PR gyrum-playbooks#178 (draft, complete) — review pending
- [ ] Dedup review verdict + merge (in flight)
- [ ] Waves Q/R completion + ticket lifecycle
- [ ] Playbook PR #178 review → merge
- [ ] EPIC reconciliation report
