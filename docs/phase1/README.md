# Phase 1 — current-state map

Three source-cited maps of how work moves from a ticket to main today. Every claim cites a file and line; every cited path is checked by `coverage-test.py`. Nothing here is inferred from memory.

| Document | What it maps |
|---|---|
| `stage-map.md` | The 15 stages from ticket claim to deploy, who owns each, what fails where, and where the campaign's time actually went |
| `checks-and-shards.md` | Every workflow and review-time gate, which check is actually required, how shards are planned, and the integration-pin loop |
| `stuck-states-and-watchers.md` | The stuck states and their triage paths, the watchers that raise tickets, and why an auto-raised ticket has no owner |

## Headline findings

1. **Only one status check is required on `main`: `structural-checks`.** A freshly pushed head has zero required checks until the train marks it ready; a green roll-up is not mergeable.
2. **The gates before the persona panel dominate the clock** — median 337 s from review start to personas (n = 365). The smoke step closed within a second in 416 of 500 runs.
3. **Every merge-train watcher raises tickets no agent may claim** — they file minimal bodies with no `## Why` / `## Scope` / `## Acceptance`, so Warp marks them `not_agent_eligible`. 843 of 863 ready merge-train tickets are watcher-raised; none is actionable.
4. **Duplicates come almost entirely from one filer** — the refused-repair escalation posts straight to the API with no dedupe search: 442 ready tickets citing 96 pull requests.
5. **The repair lane and the ticket lane are disconnected.** `train-repair-poll` reads pull-request labels, never Warp tickets, and covers only `gyrum-labs/devtools`; other repositories have no automatic repair.
6. **The integration-pin loop is green but stuck.** Pins have not moved since 2026-08-18; the bump pull request has been open four months while every scheduled tick reports success — the advance step swallows both failure paths.

## Not verified

Each document carries its own `## Not verified` section. Read it before relying on any adjacent claim.

Run `python3 docs/phase1/coverage-test.py` from the repository root.
