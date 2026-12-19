# Talk track — Merge-Train Pipeline Architecture

Each bullet below is speaker support; the deck reveals one step per click.

## 1 — Research plan · EPIC warp#26344

Welcome. This is the research plan for the merge-train pipeline architecture, EPIC 26344. It rests on the two-day campaign that triaged all 758 merge-train tickets and measured the real pipeline end to end. The plan is phase-gated: you see and approve each phase before the next begins.

## 2 — 01 · Evidence

Why this research exists, counted from the logs. 758 merge-train tickets were found; 672 mapped to a cited pull request. They cited 322 distinct pull requests; 350 of the 672 stuck tickets, about half, repeated a pull request already cited. 40 stale tickets were cancelled with an audit trail. 10 pull requests went back through the re-sign pipeline and 4 of those 10 merged to main. Timing: the median review pass took 9 minutes across 29 passes, ranging from 4 to 31; each verdict call took 12 to 90 seconds across 18 receipts, and the smoke stage 112 to 393 seconds per pass. The four merged pull requests reached main 1.2 to 6.6 hours after enqueue; six of the ten were still open 35 hours later.

## 3 — 02 · Current state

The pipeline as it actually runs. Six stages on one line: queue and claim, branch preparation, structural gates, the smoke suite, the persona panel, and the merge train. Two test layers run in different places: the review-time smoke inside each review pass, and the CI-required checks, with the shell tests in 3 to 12 parallel shards, on our own build machines. Six stuck states are named, and none of them is documented end to end today.

## 4 — 03 · The plan

Three phases, each gated by a presentation to you. Phase one: the current-state map — every stage, check, shard, gate and stuck state documented from source, with diagrams, and the integration-pin check mapped from its workflow definition. Phase two: experiments — duplication census, queue-time measurement, repo-size analysis. Phase three: two designs with four mechanisms: the core loop, queue-native workers, stacked epic branches, and shadow testing with the transition plan.

## 5 — 04 · Design — the core loop

The core loop, in four steps. One: register a reference — mt submit with a Warp ticket or a pull request. The reference is the only handoff. Two: resolve the reference to a repository, a pull request and a head SHA through adapters; Warp knows the ticket, GitHub knows the pull request facts, and a verdict is bound to that SHA. Three: record the status either way — the Warp record first, the GitHub check-run as a retryable projection; a failure feeds the triage worker. Four: a pass makes the reference train-ready and enqueues into the merge train; it re-resolves first, so a moved head voids the verdict. Merge, tag and deploy stay with the train. The quorum and veto rules stay authoritative.

## 6 — 05 · Design — queue-native workers

Replacing GitHub Actions registration. Today the workflows sit behind Actions, which registers the checks and books the runners. After, a queue-native worker reads the Warp queue, registers the checks and runs the stages on the runner fleet we already own — the machines are reused, the dispatcher is designed in Phase 3. Scope recorded with the owner: document first, decide later — the replacement design lands in Phase 3, after the current-state map is approved. The owner's words on Actions: quick to put together, a real pain to sort.

## 7 — 06 · Design — stacked epic branches

Your idea, drawn as a branch graph. The epic branch leaves main. Each ticket branch forks from the epic branch, completes, and merges back into it, closing its ticket immediately — your chosen close-out. The main-merge run happens once per epic and merges to main once, closing the epic; ticket review still runs per ticket, plus an integration check after each landing. A ticket records landed — an early signal, distinct from shipped. Phase three researches the close-out contract, ordering, conflicts and the revert story.

## 8 — 07 · Design — shadow testing

Shadow testing proves the new system at the externals. Both systems read the same reference. The current verdict and the new verdict meet at the comparator — the shadow records verdicts only, and authority means the right to post the official result. Parity across a cohort means four things: the same check-run outcomes, the same pass and fail semantics, the same pull-request state effects and the same exit statuses. Underneath, the layers: offline replay of recorded logs, live fixtures, shadow runs on live pull requests, canary, then cutover.

## 9 — 08 · Transition and parity

How the new system takes over. Parity at the externals is the proof bar. One core owns fixed ports — queue, source, test runner, notify — and the old system and the new worker are two adapters behind a per-stage execution port. Replace one stage at a time, each step reversible; the old adapter stays reachable until its stage is cut over. Three rollbacks are named: adapter flip, bounded stage re-queue, phase return. Tests stay the same unless the current one is proven broken. And the staff will confirm the design — Marcus, Priya, Lin and Dana review it before any cutover.

## 10 — 09 · The case

What the change buys, and which problems it addresses. Intended gains, unmeasured until Phase 2: one tested epic-merge, queue-native workers on machines you own, an early progress signal, the system documented. Problems addressed: duplicate tickets from the watchers, the smoke-stage wall time, stuck pull requests with no triage path, and auto-raised tickets with no defined owner. The last three are named and measured by this research; only the first has its fix built.

## 11 — 10 · Timeline

The timeline is phase gates, not dates: you approve each before the next begins — costs and schedules are yours. If a gate fails, the work returns to the previous phase. Document first, decide later was the recorded call. The campaign finishes its batch and parks, so research never contends with it for review capacity.

## 12 — 11 · The ask

The decision requested: approve Phase 1, the gated plan, the EPIC rubric and its activation. This does not approve either design; both return at gate 3. On approval, the repository lands, Phase 1 agents dispatch with source-verified briefs, and the findings return for gate 1. If you defer, nothing starts and the campaign still finishes its batch. Two honest notes: the repository creation waits on the hourly GitHub rate limit, and the talk track is written but the voice is not yet produced — it needs an ElevenLabs key.

