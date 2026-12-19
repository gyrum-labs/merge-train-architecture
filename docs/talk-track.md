# Talk track — Merge-Train Pipeline Architecture

Each bullet below is speaker support; the deck reveals one step per click.

## 1 — Research plan · EPIC warp#26344

Welcome. This is the research plan for the merge-train pipeline architecture, EPIC 26344. It rests on the two-day campaign that triaged all 758 merge-train tickets and measured the real pipeline end to end. The plan is phase-gated: you see and approve each phase before the next begins.

## 2 — 01 · Evidence

Why this research exists, counted from the logs. 758 tickets were triaged to exhaustion. They cited 322 distinct pull requests; 676 of the filings, nearly nine in ten, were duplicates of those. 41 stale tickets were cancelled with an audit trail. 10 pull requests went back through the re-sign pipeline and 4 of those 10 merged to main. Timing: 10 to 11 minutes wall clock per re-sign, while each persona verdict call takes about 3 seconds and the smoke stage 98 to 190 seconds per pass.

## 3 — 02 · Current state

The pipeline as it actually runs. Six stations on one line: queue and claim, branch preparation, structural gates, the smoke suite, the persona panel, and the merge train. Two test layers run in different places: the review-time smoke inside each review pass, and the CI-required checks, with bash-tests as 24 shards, on the self-hosted runners. Six stuck states are named, and none of them is documented end to end today.

## 4 — 03 · The plan

Three phases, each gated by a presentation to you. Phase one: the current-state map — every stage, check, shard, gate and stuck state documented from source, with diagrams, and the integration-pin check mapped from its workflow definition. Phase two: experiments — duplication census, queue-time measurement, repo-size analysis. Phase three: two designs with four mechanisms: the core loop, queue-native workers, stacked epic branches, and shadow testing with the transition plan.

## 5 — 04 · Design — the core loop

The core loop, in four steps. One: register a reference — mt submit with a Warp ticket or a pull request. The reference is the only handoff. Two: resolve the details through adapters; Warp knows the ticket, GitHub knows the pull request facts. Three: record the status either way — a Warp lifecycle record and a GitHub check-run; a failure feeds the triage worker. Four: a pass produces a deploy-ready verdict and enqueues into the merge train. Merge, tag and deploy stay with the existing train contract.

## 6 — 05 · Design — queue-native workers

Replacing GitHub Actions registration. Today the workflows sit behind Actions, which registers the checks and books the runners. After, a queue-native worker reads the merge-train, registers and runs the stages on the runner fleet we already own. Scope recorded with the owner: document first, decide later — the replacement design lands in Phase 3, after the current-state map is approved. The owner's words on Actions: quick to put together, a real pain to sort.

## 7 — 06 · Design — stacked epic branches

Your idea, drawn as a branch graph. The epic branch leaves main. Each ticket branch forks from the epic branch, completes, and merges back into it, closing its ticket immediately — your chosen close-out. When the tickets are done, the epic branch runs tests and review once and merges to main once, closing the epic. Phase three researches the close-out contract, ordering, conflicts and the revert story.

## 8 — 07 · Design — shadow testing

Shadow testing proves the new system at the externals. Both systems read the same reference. The current verdict and the new verdict meet at the comparator, and parity means four things: the same check-run outcomes, the same pass and fail semantics, the same pull-request state effects and the same exit statuses. Underneath, the layers: offline replay of recorded logs, live fixtures, shadow runs on live pull requests, canary, then cutover.

## 9 — 08 · Transition and parity

How the new system takes over. Parity at the externals is the proof bar. Strangler and hexagonal are the same coin: the port defines the contract, the old system is one adapter behind it, the new worker another, each stage swapped and strangled piece by piece. Rollback at every point: any issue sends the pipeline back to the previous stage. Tests stay the same unless the current one is proven broken. And the staff will confirm the design — Marcus, Priya, Lin and Dana review it before any cutover.

## 10 — 09 · The case

What the change buys, and which problems it addresses. Buys: one tested epic-merge, queue-native workers on machines you own, an early progress signal, the system documented. Addresses: the watcher re-filing flood, the smoke-stage wall time, stuck pull requests with no triage path, and auto-raised tickets with no defined owner. The last three are named and measured by this research; only the first has its fix built.

## 11 — 10 · Timeline

The timeline is phase gates, not dates: you approve each before the next begins — costs and schedules are yours. If a gate fails, the work returns to the previous phase. Document first, decide later was the recorded call. The campaign finishes its batch and parks, so research never contends with it for review capacity.

## 12 — 11 · The ask

The decision requested: approve Phase 1 and the gated plan. On approval, the repository lands, Phase 1 agents dispatch with source-verified briefs, and the findings return for gate 1. If you defer, nothing starts and the campaign still finishes its batch. Two honest notes: the repository creation waits on the hourly GitHub rate limit, and the talk track is written but the voice is not yet produced — it needs an ElevenLabs key.

