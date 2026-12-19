# Checks and gates between a pull request and `main` — gyrum-labs/devtools

Phase 1 research for EPIC warp#26344 (merge-train pipeline architecture). Read-only research; nothing under `~/work` was modified and no warp or GitHub write was issued. Every GitHub call in this document is a `GET`.

## 0. How to read the citations

Four copies of devtools are involved and they are **not** the same version. Every citation below says which copy it came from.

| Tag | Copy | Commit / date | Used for |
|---|---|---|---|
| *(no prefix)* | canonical checkout `~/work/gyrum-labs/devtools` | `7bf32642`, 2026-10-23 | all `.github/workflows/*.yml` line numbers, `templates/`, `test/`, `docs/` |
| `main:` | GitHub `main`, snapshotted to `/tmp/opencode/phase1/ci.main.yml` | `a550557ca`, 2026-12-19T12:49Z | only where it differs from the canonical checkout (see §3.1) |
| `~/.gyrum/devtools/` | installed devtools | files dated 2026-12-05 to 2026-12-19 | `lib/checks.sh`, `review-pr.sh`, `lib/gates-catalogue.json`, `lib/ci-capacity-shard.sh`, `lib/merge-train-*.sh` |

`lib/shard-planner-policy.sh` is byte-identical in the canonical checkout and the installed copy (checked with `diff`).

The canonical checkout is about eight weeks behind `main`, and `review-pr.sh` and `lib/checks.sh` differ between the canonical checkout and the installed copy. So a `review-pr.sh:N` line number refers to the **installed** copy, and a `ci.yml:N` line number refers to the **canonical checkout** unless tagged `main:`.

Live reads are saved next to this file: `bp-live.raw.json` (branch protection), `pr2321.json` and `pr2321.gql.json` (the integration-pin pull request), `ci.main.yml`, and `gates-catalogue.dump.tsv` (the 60-gate catalogue as a table).

## 1. Every workflow

### 1.1 What "required" means here, and how I know

I read the live branch protection for `main` (GitHub API answered, not rate-limited; 4 753 of 5 000 core requests remaining; saved 2026-12-19T14:24Z in `bp-live.raw.json`):

- **Required status contexts: exactly one — `structural-checks`**, reported by GitHub App `app_id` 15368, with `strict: true` (the branch must be up to date with `main`).
- **Required reviews: 2 approving reviews**, code-owner review required, stale reviews **not** dismissed, last-push approval not required.
- `enforce_admins: true`. `required_merge_queue` is **absent** — GitHub's own merge queue is not enabled, so `ci.yml`'s `merge_group` trigger (`ci.yml:107`) is inert, exactly as its comment says (`ci.yml:104-106`). "Merge train" in this fleet is the shell train in `lib/merge-train-*.sh`, not GitHub's merge queue.

The repo's template agrees (`templates/branch-protection.json:2-11`), a test pins it (`test/ci-required-contexts.test.sh:75-88`), and `apply-protection-on-template-change.yml` re-applies the template to the live rule when the template changes on `main` (`apply-protection-on-template-change.yml:3-12`, `:39-43`).

So in the table, "Required?" has three values: **Yes** (it produces `structural-checks`), **No** (not in the required set), and **n/a** (only runs when called or dispatched).

### 1.2 The workflows that touch a pull request

All paths in this table are under `.github/workflows/`.

| Workflow | Trigger | Jobs | Runner label(s) | What it verifies | Required? | Duration evidence |
|---|---|---|---|---|---|---|
| **`ci.yml`** (name `ci`) | `pull_request` on `main`, **only `ready_for_review`** (`:79-96`); `push` to `main` (`:97-98`); `merge_group` (`:107`, inert); `workflow_dispatch` (`:113`) | `triage`, `build-vet`, `stage-build-vet-cache`, `bash-tests` (calls `shard-gate.yml`), `structural-checks`, `ci-fail-context`, `validate-test-isolation`, `shellcheck (changed shell)`, `node-tests` | `[self-hosted, linux]` for every job; shards add the `slow-capped` lane (`:1351`); shellcheck lane chosen by triage (`:1637`); `fleet-main` lane for main pushes only if a repo variable enables it (`:1367`) | The full matrix. The `structural-checks` alias job fails unless every heavy job succeeded (`:1423`, `:1498-1508`) | **Yes** — the only producer of the required context | Caps: triage none, build-vet 15 min (`:367`), stage 5 (`:1003`), alias 2 (`:1417`), isolation 5 (`:1581`), shellcheck 20 (`:1643`), node-tests 5 (`:1806`), shard job 30 (`shard-gate.yml:321`). Stated in source, not measured by me: "~30min serial to ~9min sharded" (`shard-gate.yml:12-13`), "batch-mode validations (~6 min)" (`ci.yml:1216`), "~90 minutes across 9 jobs" for a full run on a changelog-only branch before the short-circuit existed (`ci.yml:170-171`) |
| **`ci-light.yml`** | `pull_request` on `main`, `opened`, `synchronize`, `reopened` (`:36-44`) | `light / triage`, `light / shellcheck`, `light / smoke`, `light / changed-tests` | `[self-hosted, linux]`; shellcheck lane from triage (`:86`) | Fast author feedback: lint of changed shell files, Go compile feedback, two hermetic smoke units, the pull request's own changed test units | **No** — "must NEVER define or mirror the required `structural-checks` context" (`:16-20`) | Every job capped at 3 min (`:62`, `:87`, `:142`, `:182`); changed-tests budget 120 s (`ci-light-changed-tests.sh:9`) |
| **`ci-lint-gh-timeout.yml`** | `pull_request`, `push`, `workflow_dispatch` (`:17-22`) | `gh-timeout-lint` | `[self-hosted, linux]` | Static scan refusing bare un-timed `gh` calls on CI startup-path libs; deliberately not a `gyrum-review-pr` gate (`:5-9`) | **No** | 5 min cap |
| **`ci-cancel-superseded-heavy.yml`** | `pull_request_target`, `opened`, `synchronize`, `reopened` (`:8-11`) | `cancel` | `[self-hosted, linux]` (`:37`) | Verifies nothing. Cancels obsolete heavy `ci` runs for an older head of the same pull request (`ci-cancel-superseded-heavy.sh:2-4`); checks out the base SHA only and treats the event as a notification, not cancellation authority (`ci-cancel-superseded-heavy.sh:18-20`, `:40-51`) | **No** | 3 min cap (`:38`) |
| **`ci-rerun-infra.yml`** | `workflow_run` on `ci`, `completed` | `rerun-on-infra` | `[self-hosted, linux]` | Verifies nothing. Re-runs a red `ci` run only when the exit-75 infra sentinel is present; never re-runs a real test failure (header, `:1-13`); at most 2 auto-retries | **No** | 45 min cap |
| **`persona-go-sandbox-ci.yml`** | `workflow_call`; `pull_request` on `main` (`:2-10`) | `control`, `suite` | `ubuntu-latest`; `[self-hosted, linux, persona-go-offline-v1]` | Offline Go sandbox qualification | **No**; opt-in — both jobs are gated on `vars.PERSONA_GO_SANDBOX == 'enabled'` and were `SKIPPED` on pull request #2321 | 25 / 20 min caps |
| **`automation-attendance.yml`** | `pull_request` and `push` to `main`, path-filtered to playbooks, cron jobs, timers (`:3`) | `validate` | `[self-hosted, linux]` | Schedule coverage for automation declarations (`gyrum-devtools.sh automation-attendance check`) | **No** | not read |
| **`merge-triggered-warp-complete-self.yml`** | `pull_request`, `closed`, only when `merged == true` (`:18-27`) | `complete-ticket` | via the reusable workflow | Runs **after** the merge: closes the linked warp ticket | **No** (post-merge) | 5 min cap in the reusable workflow (`merge-triggered-warp-complete.yml:96`) |
| **`interim-ruling-approve.yml`** | `issue_comment`, `created` | `approve` | `ubuntu-latest` | Affects the **review** requirement, not checks: turns a valid operator ruling into one `github-actions[bot]` approving review (`:2-6`) | **No** (not a status context) | 5 min cap |

### 1.3 Reusable workflows (never run on their own)

| Workflow | Trigger | Jobs | Runner label(s) | What it verifies | Required? | Duration evidence |
|---|---|---|---|---|---|---|
| **`shard-gate.yml`** | `workflow_call` only (`:129-130`) | `shard`, `shard-matrix` (plan), `aggregate` | from inputs: `runner-labels`, `plan-runner-labels`, `aggregate-runner-labels`, plus `admission-lane-label` (`:317`) | Splits a command-per-unit suite across the pool and sums the per-shard results into one verdict | **n/a** — its verdict reaches protection only through `ci.yml`'s alias job | Plan 3 min (`:1543`), shard 30 (`:321`), aggregate 5 (`:1840`) |
| **`pr-gate.yml`** (name `Gate`) | `workflow_call` only (`:32-33`) | `gate` | `[self-hosted, linux]` | Install, type-check, lint, test, build, docs freshness for a **stack input** | **n/a** — built for other repositories; it "does not run on PRs to devtools" (`ci.yml:6-8`) | 20 min cap |

### 1.4 Scheduled, dispatched and post-merge workflows (not checks on a pull request)

| Workflow | Trigger | Jobs | Runner label(s) | What it does | Required? |
|---|---|---|---|---|---|
| `integration-pin-bump.yml` | `schedule` every 30 min; `workflow_dispatch` (`:38-41`) | `bump` | `ubuntu-latest` (deliberately not the pool it protects, `:24-27`) | Probes the integration build and advances the pin manifest (§4) | **No** |
| `apply-protection-on-template-change.yml` | `push` to `main`, paths `templates/branch-protection.json`, `templates/CODEOWNERS`, …; `workflow_dispatch` (`:38-46`) | `apply` | `ubuntu-latest` | Re-applies branch protection from the template | **No** — it *defines* what is required |
| `drain-automerge.yml` | `push` to `main`; hourly `schedule`; `workflow_dispatch` | `drain`, `reap-idle-ondemand-runners` | `[self-hosted, linux]`, `ubuntu-latest` | GitHub auto-merge draining (`:1`) | **No** |
| `merge-triggered-warp-complete.yml` | `workflow_call` (`:70-71`) | `complete` | `[self-hosted, linux]` | Completes a warp ticket after a merge | **n/a** |
| `factory-cron.yml` | `schedule`; `workflow_dispatch` (`:13-16`) | `dispatch` | `[self-hosted, linux]` | Runs migrated cron jobs | **No** |
| `automation-attendance-publish.yml` | `push` to `main`; `workflow_dispatch` (`:20-28`) | `publish` | `[self-hosted, linux]` | Publishes attendance declarations | **No** |
| `kernel-batch-rehearsal.yml` | `workflow_dispatch` (`:79-80`) | `build-vet`, `stage-build-vet-cache`, `rehearsal` | `[self-hosted, linux]` | Practice run for the batch runner | **n/a** |
| `shellcheck-dataflow-corpus-compare.yml` | `workflow_dispatch` (`:18`) | `compare` | `[self-hosted, linux, mem-14gb]` | One-off proof instrument | **n/a** |
| `provision-runner-smoke.yml`, `scale-runner-smoke.yml` | `workflow_dispatch` (`:22` each) | `smoke` | label chosen by the dispatch input | Runner smoke tests | **n/a** |
| `advisory-flip-sweep.yml` (`:24`), `dequarantine-sweep-cron.yml` (`:36`), `friction-aggregate-cron.yml` (`:44`), `incident-swarm-sweep-cron.yml` (`:32`), `rule-candidates-cron.yml` (`:36`) | `workflow_dispatch` only (schedules migrated to `factory-cron`) | one job each | `ubuntu-latest` | Sweeps and aggregators that file or cancel tickets | **No** |
| `automation-liveness-canary.yml` (`:72`), `fleet-pulse-cron.yml` (`:154`), `never-green-cron-meta-alarm.yml` (`:36`), `runner-divergence-cron.yml` (`:47`), `runner-integrity-cron.yml` (`:52`), `runner-lifecycle-drift-cron.yml` (`:19`), `skip-review-cron.yml` (`:35`), `stale-approved-pr-observer-cron.yml` (`:42`), `suite-order-audit-cron.yml` (`:25`) | `schedule` (and `workflow_dispatch`) | one job each | `ubuntu-latest`, except `suite-order-audit-cron.yml` on `[self-hosted, linux]` | Observers and alarms | **No** |
| `stale-pr-reaper-cron.yml` | `schedule` daily; `workflow_dispatch` (`:47`) | `reap` | `ubuntu-latest` | Can **close** idle or superseded pull requests (dry-run by default) | **No** |

I read the trigger block and header comment of every workflow in §1.4 but not their job bodies; "what it does" there is taken from the header comment only.

### 1.5 What `ci.yml` runs, job by job

Every heavy job is skipped when triage proves the diff is changelog-only, or when a reuse claim is set (`ci.yml:1221`, same `if:` on `build-vet`, `stage-build-vet-cache`, `validate-test-isolation`, `shellcheck`, `node-tests`).

| Job | What it runs | Line |
|---|---|---|
| `triage` | Disk-floor preflight, runner-toolchain preflight, diff classification via `shellcheck-regression-triage.sh`, and two "reuse" decisions (main-push reuse, train speculative reuse) | `ci.yml:229-311` |
| `build-vet` | Checks out `ai-research` **at the pinned ref** and its siblings at go.mod-pinned refs, then `go test`/`go vet` for the merge-train policy kernel, signed policy core, review-go gates, managed work lifecycle, Go runner kernel; builds `gyrum-retro-evidence`, `gyrum-test`, `playbook-vet` for amd64 and arm64 | `ci.yml:449-971` |
| `stage-build-vet-cache` | Republishes the built binaries from cache | `ci.yml:998-1171` |
| `bash-tests` | Calls `shard-gate.yml` with `test-list-command: bash scripts/ci-list-units.sh`, `test-run-command: bash scripts/ci-run-unit.sh`, `batch-run-command: env GYRUM_TEST_WORKERS=2 bash scripts/ci-run-shard-batch.sh` | `ci.yml:1236-1397` |
| `validate-test-isolation` | `bash validate-test-isolation.sh --changed-only <range>` | `ci.yml:1597` |
| `shellcheck (changed shell)` | Development-migration freeze (`:1694`), then `review-go gate 'shellcheck (changed)'` (`:1764-1765`), plus the ShellCheck regression test when triage says it is required (`:1779-1781`) | `ci.yml:1599-1784` |
| `node-tests` | `node --test lib/*.test.mjs` on Node 20 | `ci.yml:1786-1827` |
| `structural-checks` | Mirrors the results. Green only if `bash-tests`, `shellcheck`, `build-vet`, `node-tests` and `validate-test-isolation` all report `success` | `ci.yml:1399-1527` |

Two design facts worth carrying into the architecture work:

- **A fresh head gets no required check at all.** Because `ci.yml` fires only on `ready_for_review`, a newly pushed head has only the non-required contexts until the train admits it. Verified live on pull request #2321, head `343897ffa`: the roll-up is `SUCCESS` across 8 contexts (`cancel`, `gh-timeout-lint`, `light / triage`, `light / shellcheck`, `light / smoke`, `light / changed-tests`, two skipped `persona-go-sandbox*`) and `structural-checks` is **absent** (`pr2321.gql.json`).
- **One repo-wide first-in-first-out lane.** Every heavy run shares the concurrency group `ci-devtools` with `queue: max` and `cancel-in-progress: false`; only throwaway `train/spec-*` refs get their own group (`ci.yml:149-163`). The comment records a census of four concurrent runs holding the 7-runner pool for 94 of 95 queued minutes (`ci.yml:130-134`).

### 1.6 What the merge train requires before the heavy run starts

The train is the admission authority for heavy validation; it is not a status check. The brief pointed at `lib/merge-train-management.sh`, but that file contains no reference to required contexts or `ready_for_review`. The logic is in the three files below, read from the installed copy.

- **It does not hard-code the required context.** It reads `repos/<repo>/branches/main/protection/required_status_checks` live (`~/.gyrum/devtools/lib/merge-train-cli-guards.sh:83-94`), or the repository's default branch for the enqueue gate (`~/.gyrum/devtools/lib/merge-train-preflight.sh:328-358`), so the train and GitHub's merge rule cannot disagree about which contexts gate the merge.
- **Each required context is judged** `passing`, `failing`, `pending`, `missing` or `ambiguous` (`merge-train-preflight.sh:482-499`). Anything not `passing` blocks the enqueue evidence, and an unreadable roll-up is an error, not a pass (`:555-560`). At merge time the state is `present`, `missing` or `unknown` (`merge-train-cli-guards.sh:174-184`).
- **Non-required reds do not block.** The train logs and comments "non-required check(s) red … — not blocking, merging on required checks." (`merge-train-cli-guards.sh:218-228`). A red `light / *` context never stops a merge.
- **The train emits the `ready_for_review` event** that starts the heavy `ci` run, "when no eligible exact-head run exists", because a `workflow_dispatch` check is not eligible as a required pull request check (`~/.gyrum/devtools/lib/merge-train-final-validation.sh:15-20`).
- **Queue admission bounds are advisory by default.** A refusal is recorded as `would_refuse` and the call proceeds unless `GYRUM_TRAIN_ADMISSION_MODE=enforced` (`~/.gyrum/devtools/lib/merge-train-admission.sh:11`, `:34-48`).

## 2. Review-time structural gates (`gyrum-review-pr`), in order

`gyrum-review-pr` is a 68-line wrapper that hands off to `review-pr.sh` (13 870 lines in the installed copy). Gates print one row each; a failure calls `record_fail`, which increments `FAIL` (`~/.gyrum/devtools/lib/checks.sh:35-46`), and `FAIL > 0` stops the review before `READY-TO-MERGE` (`~/.gyrum/devtools/review-pr.sh:11148`).

### 2.1 The build / test / lint / size gates

Order is file order at the top level of `review-pr.sh`, and it matches the row order in the campaign log `/tmp/opencode/review-22970-ship.log`.

| # | Gate row | One-line rule | Blocks? | Skip flag |
|---|---|---|---|---|
| 1 | `pr-shape gate` (`review-pr.sh:5533`) | A ticketed pull request carries `gyrum-start-work` branch-meta with a valid ticket | yes, via `record_fail` | `--skip-pr-shape` (20-char reason) |
| 2 | `diff size` (`review-pr.sh:5736`) | Signals at 800 changed lines unless the body justifies it; hard-blocks at 3 000 | yes | `--skip-structural-size` (30) |
| 3 | `no conflict markers/ws` (`review-pr.sh:5755`) | No conflict markers or whitespace errors in the diff | yes | `--skip-structural-no-conflicts` (30) |
| 4 | `go build` (`review-pr.sh:5770`) | `go build ./...` exits 0 (Go repositories only) | yes | `--skip-structural-go-build` (30) |
| 5 | `go vet` (`review-pr.sh:5771`) | `go vet` reports nothing | catalogue marks it non-blocking | `--skip-structural-go-vet` (30) |
| 6 | `go test` (`review-pr.sh:5777-5778`) | `go test -short ./...`; red tests are named | **advisory** — "does NOT block (no record_fail)" (`~/.gyrum/devtools/lib/checks.sh:387-396`) | `--skip-structural-go-test` (30) |
| 7 | `npm run build`, `npm test` (`review-pr.sh:5916-5918`) | Node build and tests pass | yes (Node repositories) | none in the catalogue |
| 8 | `shellcheck (changed)` (`review-pr.sh:7945`) | Every changed `.sh` file passes ShellCheck | yes | `--skip-structural-shellcheck` (30) |
| 9 | `shellcheck budget` (`review-pr.sh:8148-8161`) | ShellCheck warnings stay under the repo's budget | yes | none in the catalogue |
| 10 | `diff-coverage ≥80%` (`review-pr.sh:8309-8328`) | Changed lines are covered at or above `MIN_DIFF_COVERAGE` | yes | `--skip-structural-test-coverage` (30) |
| 11 | `new file ≤900 lines` (`review-pr.sh:8348-8367`) | No file newly crosses `MAX_FILE_LINES` | yes | `--skip-structural-file-length` (30) |
| 12 | `cyclomatic ≤15 (new funcs)` (`review-pr.sh:8573-8597`) | New functions stay under `MAX_CYCLOMATIC` | yes | `--skip-structural-complexity` (30) |
| 13 | `func length (new funcs)` (`review-pr.sh:8605-8652`) | New functions stay under `MAX_FUNC_LINES` | yes | none in the catalogue |
| 14 | `staticcheck (changed)` (`review-pr.sh:8656-8659`) | Advanced Go lint on the changed scope — the comment calls it a "blocker" | yes | none found |
| 15 | `gosec (warn)` (`review-pr.sh:8708-8719`) | HIGH/CRITICAL findings are printed | **warn-only** — "never blocks" | not needed |
| 16 | `govulncheck`, `unparam`, `misspell`, `gofumpt` (`review-pr.sh:8676-8703`) | Printed, not enforced | **warn-only** | not needed |
| 17 | `first-use smoke` (`review-pr.sh:8850`) | A user-facing change ships a Playwright journey | yes | `--skip-smoke` (audited; `review-pr.sh:657`) |
| 18 | `console-clean-static` (`review-pr.sh:8994`) | Shipped HTML loads no external CDN and throws no console error | yes | `--skip-console-clean-static` (20) |

The three doc gates named in the brief: `doc-pair` (`review-pr.sh:9642`, `--skip-doc-pair`, 10 chars), `doc-sections` (`review-pr.sh:7393`, advisory in the observed log), `docs-guide` (`review-pr.sh:10142`).

### 2.2 Three caveats about "blocking"

1. **The catalogue's `blocks_correctness` field does not mean "blocks the merge".** `lib/gates-catalogue.json` gives 28 of 60 gates `blocks_correctness: true` and 32 `false`, but that field classifies the defect, not the outcome. Two counter-examples: `structural-no-conflicts` is `true` yet its `execution.blocking` is `false`; `structural-test-coverage` is `false` yet the code calls `record_fail` (`review-pr.sh:8328`). No shell, Python or Go consumer outside `test/` reads the field (grep over the canonical checkout). Only four gates carry an `execution` block with a real `blocking` value at all. For the rest, "blocks?" in §2.1 came from reading the code.
2. **Skip flags are capped at three per pull request**, each needing a minimum-length reason (`max_concurrent_skips: 3` in `lib/gates-catalogue.json`; `~/.gyrum/devtools/lib/gates-catalogue.sh:66-70`).
3. **This local gate stack is not a status check.** Nothing in §2 writes a context that branch protection requires. It gates the train's *enqueue*, not the merge rule.

### 2.3 The long tail, in observed order

The campaign log `/tmp/opencode/review-22970-ship.log` shows the full row order for a devtools change. Between the gates in §2.1 it ran, in order (log line numbers): playbook checks, pipeline-step, runbook-reqvars, open retro issues, canon adoption, canon-tier, gyrum-validate-route, gyrum-validate-changelog-shape, canon-component, canon-token-fork, manifest-flip, compose-tag-float, paid-runner-nudge, canon-pin-parity, runner-baseline, canon-page-shape, canon-tier-import, canon-flat-value (`:21-46`); gate-manifest, doc-sections (`:53-54`); mutation-score, canary-assertion, actionlint, validate-journeys, hard-wrap lint, render-mirror lint, playbook inputs-modifier (`:64-79`); debug stmts, skipped tests, any/interface{} delta, suppression delta (`:82-85`); verification-coverage, consumer-coverage, tdd-order, dead-branch, contract-suite, spec-vs-component-drift, regression-fixture, trust-boundary, no-direct-infra, no-direct-github, infra-request-conformance (`:103-114`); design-system, a11y-check, stories-coverage, doc-pair, cli-naming, deploy-readiness, repo-compliance, obs-metrics, obs-tracing, obs-logs, must-pass-once, sdr-existence (`:116-129`); oasdiff-breaking, go-apidiff, seam-enforcement, deprecation-removal, playbook-format-parity, docs-guide, gate-spec, sibling-merge, obs-cover, supervisor-host-allowlist, master-template-note, ci-clone-policy, ci-diff-scope, ci-workflow-cli-dependency, cross-repo-checkout, gate-registry (`:443-460`); shell size, deploy-key-sync, fleet-host-audit-readonly, spare-supervisor-slot, recursive-blockade meta, verification gate, guideline-doc shape, citation-resolves, title-format gate (`:468-481`); doc-debt, regression-marker green-subset, playbook-validate (`:491-531`).

That is 86 gate rows for one devtools change, of which three were warnings and none a failure in that run (`review-22970-ship.log:54`, `:468`, `:475`). The complete rule and skip flag for each catalogue gate is in the appended table (§2.5) and in `gates-catalogue.dump.tsv`.

### 2.4 After the structural gates: the persona review

Local review then runs the three-persona review (Priya, Marcus, Lin; Dana advisory) and prints `READY-TO-MERGE` only when the gates pass and no required persona requested changes. A requested change is a hard veto (`/tmp/opencode/review-2321-c.log:513`, `/tmp/opencode/review-2321-b.log:504`).

### 2.5 The 60 catalogue gates

Read from `~/.gyrum/devtools/lib/gates-catalogue.json` (version 2) in file order. The rule column is the start of each gate's `requirement_spec.requires`; the full text is in `gates-catalogue.dump.tsv`. Remember §2.2: `blocks_correctness` classifies the defect, it does not say whether a failure stops the merge.

| Gate | Rule (start of text) | `blocks_correctness` | Risk | Skip flag | Reason ≥ N chars |
|---|---|---|---|---|---|
| `console-clean-static` | a PR on a repo that touches **/*.html OR is deployed behind the fleet CSP (a catalog deploy manifest with exposure:pub… | true | high | `--skip-console-clean-static` | 20 |
| `structural-size` | the PR diff stays under the size cap: SIGNAL at 800 changed lines (warning + a splitting-justification phrase), hard B… | false | low | `--skip-structural-size` | 30 |
| `structural-shell-size` | no non-test shell file over 1200 lines grows or newly crosses 1200 lines; shell files over 800 lines warn.… | false | low | `--skip-structural-shell-size` | 30 |
| `structural-file-length` | no file in the diff crosses MAX_FILE_LINES (default 900) — a file that was already over the cap and is not made worse … | false | low | `--skip-structural-file-length` | 30 |
| `structural-complexity` | every NEW function in the diff has cyclomatic complexity ≤ MAX_CYCLOMATIC (default 15).… | false | low | `--skip-structural-complexity` | 30 |
| `structural-shellcheck` | every changed .sh file passes shellcheck with no findings (default severity).… | false | medium | `--skip-structural-shellcheck` | 30 |
| `structural-test-coverage` | the changed lines in the diff are covered at ≥ MIN_DIFF_COVERAGE (default 80%) by the test suite.… | false | medium | `--skip-structural-test-coverage` | 30 |
| `orientation-drift` | an onboarded repo (one carrying a root repo-meta.yaml) has a committed ORIENTATION.md that is in sync with repo-meta.y… | false | low | `--skip-orientation-drift` | 20 |
| `file-hotspot-detector` | a changed source file (.go/.ts/.tsx/.js/.jsx/.svelte/.py/.rs) that THIS PR grows into the danger zone — at or above HO… | false | low | `--skip-file-hotspot-detector` | 20 |
| `multi-tenant-boundary` | a PR that touches backend handler/route Go code in a repo that enforces owner-isolation (contains an Owns<Entity>( own… | false | medium | `--skip-multi-tenant-boundary` | 30 |
| `no-direct-infra` | no changed (non-allowlisted) playbook/pipeline YAML adds a `type: shell` step invoking an infra-MUTATING CLI directly.… | true | high | `--skip-no-direct-infra` | 20 |
| `no-direct-github` | no changed (non-allowlisted) source file (.sh/.go/.ts/.js/.py/.rb/.ya?ml) adds a line performing DIRECT GitHub API egr… | false | med | `--skip-no-direct-github` | 20 |
| `infra-request-conformance` | on a PR touching the infra_request producer (lib/warp-infra-request.sh) or executor consumer (infra-executor.sh), the … | true | high | `--skip-infra-request-conformance` | 30 |
| `spec-clause-index` | every spec.json in the repo that carries a clauses[] index has a valid shape: each clause is {test (a test path, optio… | false | low | `--skip-spec-clause-index` | 20 |
| `sitemap-drift` | every SvelteKit repo (a tree containing src/routes) commits a sitemap.json that MATCHES a fresh walk of src/routes by … | false | low | `--skip-sitemap` | 10 |
| `clause-coverage` | when the repo has adopted a spec.json clauses[] index, any newly-introduced deliverable test must be referenced by a c… | false | low | `--skip-clause-coverage` | 20 |
| `structural-openapi` | every HTTP handler route in the diff has a matching path+method in api/openapi.yaml, and the request/response shapes d… | true | high | `--skip-structural-openapi` | 50 |
| `structural-snake-case` | every JSON property name on the wire is snake_case — Go struct fields serialised to JSON carry explicit `json:"snake_c… | true | high | `--skip-structural-snake-case` | 50 |
| `structural-contract-suite` | the contract-test docker stack builds and its backend↔client contract tests pass — the running backend honours the pub… | true | high | `--skip-structural-contract-suite` | 50 |
| `gate-manifest` | if a PR touches a repo's ROOT repo-type.yaml and that file declares a gates: block, the block is well-formed: profile … | false | low | `--skip-gate-manifest` | 20 |
| `doc-sections` | every doc the repo declares in its root repo-type.yaml gates.journeys[].docs provenance that ACTUALLY EXISTS keeps the… | false | low | `--skip-doc-sections` | 20 |
| `claude-stub-integrity` | every CLAUDE.md gyrum-*-vN:START marker that declares detail=<path>@vN has that <path> present and carrying a matching… | true | high | `--skip-claude-stub-integrity` | 20 |
| `design-system` | in a repo whose repo-type.yaml declares design_system.source=local, every file matching design_system.scopes keeps its… | false | medium | `--skip-design-system` | 20 |
| `stories-coverage` | in a repo whose repo-type.yaml declares a design_system block, every canon-manifest.yaml owns[] entry of tier atom/mol… | false | medium | `--skip-stories-coverage` | 20 |
| `repo-compliance` | a compliance-managed repo (root repo-type.yaml present) carries the FULL required-artifact set at HEAD. When the creat… | true | high | `--skip-repo-compliance` | 10 |
| `deploy-readiness` | `.gyrum/deployment-contract.json` is the repository-owned authority: deployable:false takes the merge-only path; deplo… | true | high | `--skip-deploy-readiness` | 10 |
| `obs-metrics` | a repo whose gyrum-catalog manifests/<repo>.deploy.yaml declares a role:web or role:internal service is metrics-comple… | false | low | `--skip-obs-metrics` | 20 |
| `obs-tracing` | a repo whose gyrum-catalog manifests/<repo>.deploy.yaml declares a role:web or role:internal service is tracing-comple… | false | low | `--skip-obs-tracing` | 20 |
| `obs-logs` | a repo whose gyrum-catalog manifests/<repo>.deploy.yaml declares a role:web or role:internal service is logs-complete … | false | low | `--skip-obs-logs` | 20 |
| `sdr-existence` | every obligated subject (a row in dark-factory docs/sdr/registry.yaml's subjects: list, each carrying subject + repo-r… | false | low | `--skip-sdr-existence` | 20 |
| `seam-subset` | every consumer_reads response field or consumer_writes request/event payload field in the repo's seams.yaml resolves c… | true | high | `--skip-seam-subset` | 30 |
| `seam-enforcement` | for each seam whose provider.spec_path the PR diff touches, oasdiff reports no ERROR-class response or requestBody bre… | true | high | `--skip-seam-enforcement` | 30 |
| `development-migration` | a change to a legacy path registered in lib/development-migrations.yaml is owned by an explicit migration work item, o… | true | high | `--skip-development-migration` | 100 |
| `oasdiff-breaking` | for every provider OpenAPI registered as a provider.spec_path in the repo's seams.yaml that the PR diff touches, `oasd… | true | high | `--skip-oasdiff-breaking` | 30 |
| `go-apidiff` | for every Go package declared in the repo's ROOT repo-type.yaml `go_api_packages:` list that the PR diff touches (a `*… | false | med | `--skip-go-apidiff` | 20 |
| `deprecation-removal` | for every provider OpenAPI registered as a provider.spec_path in the repo's seams.yaml that the PR diff touches, any r… | true | high | `--skip-deprecation-removal` | 30 |
| `adapter-source-link` | every devtools lib/*.sh that defines an adapter-forwarder default `: "${<NAME>_CMD:=<adapter>}"` carries an `# adapter… | true | med | `--skip-adapter-source-link` | 10 |
| `service-surface` | a service repo (one that publishes an api/openapi.{yaml,yml,json} contract) surfaces the five contract-first standard … | true | medium | `--skip-service-surface` | 30 |
| `conformance` | for every migrated area (a directory carrying a committed OpenAPI spec) that the diff TOUCHES, the area's Go conforman… | true | high | `--skip-conformance` | 30 |
| `served-openapi` | a repo whose effective type OWES served-openapi (the `service` row of lib/type-gates-map.yaml — declared via repo-type… | true | medium | `--skip-served-openapi` | 30 |
| `cli-doc-pair` | a repo whose declared type OWES cli-doc-pair (the `cli` row of lib/type-gates-map.yaml — declared via repo-type.yaml `… | true | medium | `--skip-cli-doc-pair` | 30 |
| `neutral-surface` | Operator-facing surfaces stay product-neutral. The factory dashboard must not link the operator to a product's SaaS su… | true | medium | `--skip-neutral-surface` | 30 |
| `structural-go-build` | the Go module compiles: `go build ./...` exits 0.… | true | medium | `--skip-structural-go-build` | 30 |
| `structural-go-vet` | `go vet ./...` reports no findings. ADVISORY: reported but non-blocking, matching review-pr.sh.… | false | low | `--skip-structural-go-vet` | 30 |
| `structural-go-test` | `go test ./...` passes. ADVISORY in v1: red tests are surfaced but do not block (review-pr.sh warp#8033 v1).… | false | medium | `--skip-structural-go-test` | 30 |
| `structural-no-conflicts` | `git diff --check BASE...HEAD` exits 0 — no unresolved conflict markers or whitespace errors in the diff.… | true | low | `--skip-structural-no-conflicts` | 30 |
| `structural-no-secrets` | no high-confidence secret pattern (GitHub/OpenAI/AWS/Slack token, PEM private key, JWT) on an ADDED diff line outside … | true | high | `--skip-structural-no-secrets` | 30 |
| `structural-pr-shape` | a ticketed PR (branch matches feat/\|fix/\|chore/\|docs/\|refactor/ OR the body has a Closes/Fixes/Resolves warp#NNN c… | false | medium | `--skip-pr-shape` | 20 |
| `structural-lockfile` | if a changed package.json alters dependency fields (dependencies / devDependencies / peerDependencies / optionalDepend… | true | low | `--skip-structural-lockfile` | 30 |
| `structural-go-mod-tidy` | `go mod tidy` leaves go.mod and go.sum unchanged — the committed module graph is already tidy. A tidy that ERRORS (e.g… | false | low | `--skip-structural-go-mod-tidy` | 30 |
| `structural-verification` | inside the existing PR `## Verification`, production UI screen/rendering changes require a renderable visual record; b… | false | medium | `--skip-verification` | 50 |
| `ci-diff-scope` | a PR that adds/modifies a .github/workflows/*.yml\|yaml must NOT leave an expensive job unscoped in a push- or pull_re… | false | medium | `--skip-ci-diff-scope` | 20 |
| `ci-workflow-cli-dependency` | a PR that adds/modifies a .github/workflows/*.yml\|yaml whose `run:` shell steps invoke a fleet CLI (any command whose… | false | medium | `--skip-ci-workflow-cli-dependency` | 20 |
| `regression-fixture` | bug-type PRs must include a regression test fixture that fails before the fix and passes after… | true | medium | `--skip-regression-fixture` | 20 |
| `buildinfo` | in a repo with a repo-root VERSION anchor, every build stamp (web-app footer, portal, binary --version, image label) d… | true | medium | `--skip-buildinfo` | 10 |
| `cross-repo-checkout` | a PR that adds/modifies a .github/workflows/*.yml must NOT contain an actions/checkout step whose repository: names a … | true | high | `--skip-cross-repo-checkout` | 50 |
| `a11y-check` | in a repo whose repo-type.yaml declares a design_system block, the Storybook build completes and every story passes th… | false | medium | `--skip-a11y-check` | 20 |
| `design-doc-completeness` | a repo whose repo-type.yaml declares a design_system block carries all four fleet standard §1 files: src/lib/styles/to… | false | medium | `--skip-design-doc-completeness` | 10 |
| `doc-pair` | a PR that adds scripts/<name>.sh, an ansible/roles/<name>/ directory, or a ticket-filing workflow also lands its match… | false | medium | `--skip-doc-pair` | 10 |
| `structural-token-duplication` | when a repo styles itself from @gyrum-labs/tokens, any local CSS custom-property declaration whose name matches the ca… | true | medium | `--skip-structural-token-duplication` | 10 |

## 3. Shard mechanics

### 3.1 What is configured, and where the copies disagree

| Input to `shard-gate.yml` | Canonical checkout (`ci.yml`) | GitHub `main` (`main:ci.yml`) | Effect |
|---|---|---|---|
| `shard-count` | 16 (`:1246`) | 16 (`main:ci.yml:1288`) | the *desired* width and the fallback |
| `estimated-suite-seconds` | 6 000 (`:1391`) | **12 000** (`main:ci.yml:1429`) | budget-fit floor = ceil(est / 1 800) = **4** vs **7** |
| `min-units` | 1 000 (`:1284`) | 1 000 (`main:ci.yml:1329`) | fail closed if fewer units are listed |
| `max-parallel` | dispatch input, else `vars.SHARD_MAX_PARALLEL`, else **3** (`:1262`) | same (`main:ci.yml:1304`) | matrix concurrency cap |
| `per-unit-timeout-seconds` | 180 (`:1377`) | 180 (`main:ci.yml:1425`) | outer backstop; the exact budget is inside `ci-run-unit.sh` |
| `admission-lane-label` / `batch-parallelism` | `slow-capped` / 2 (`:1351-1352`) | same (`main:ci.yml:1396-1397`) | shards can only land on runners priced for a 2-worker batch |
| `pull_request` types | `ready_for_review` only (`:96`) | same (`main:ci.yml:102`) | a fresh head gets no heavy run until the train admits it |

The canonical checkout's comment still derives a floor of 4 from 6 000 s (`ci.yml:1389-1390`). On `main` the floor is 7.

### 3.2 How width is chosen

Width is decided once, in the `shard-matrix` job (`shard-gate.yml:1507-1821`), by piping `lib/ci-capacity-shard.sh` at the exact workflow SHA (`shard-gate.yml:1738-1741`). In order:

1. **Safe fallbacks first.** No usable runner labels, no warp URL or token, or an unreachable registry each return the desired count (`~/.gyrum/devtools/lib/ci-capacity-shard.sh:636-662`).
2. **Live headroom.** The width is the minimum of desired and *free compatible runners*, read from warp's runner registry (`GET /api/v1/runners/pool`), never from a fresh GitHub poll (`shard-gate.yml:1514-1525`). Compatible means the runner carries the whole shard `runs-on` set including the admission lane (`shard-gate.yml:1660-1685`).
3. **Degraded read.** If the registry's own health metadata says the free count is untrustworthy, the width is restored to a floor instead of clamped (`ci-capacity-shard.sh:293-324`).
4. **Budget-fit floor.** The planner never collapses below ceil(estimated suite / 1 800 s) shards (`shard-gate.yml:195-207`).
5. **Main floor.** A push to `main` (or a merge-group entry) is lifted to `MERGE_TRAIN_MAIN_SHARD_FLOOR` when that repo variable is a positive integer; unset means off. Pull-request runs get no floor (`ci-capacity-shard.sh:567-615`).

The small policy library `lib/shard-planner-policy.sh` states the same rule as one function: `shard_policy_width` = min(units, idle, cap), floored for main only, with defaults **floor 6, cap 12** (`lib/shard-planner-policy.sh:34-58`). It also defines the serving order of queued runs — main first, then bug fixes, then everything else, oldest first (`:60-72`).

One thing I noticed and confirmed by grep: the inline main-floor block in `shard-gate.yml` reads an environment variable named `GYRUM_SHARD_MAIN_FLOOR` (`shard-gate.yml:1775`), but the step only defines `MERGE_TRAIN_MAIN_SHARD_FLOOR` (`:1714`). So that inline block always uses its literal default of 6. It is not a broken floor, because the helper applies the real variable first; it only means the inline block cannot be tuned by the variable. The same mismatch is in the installed copy (`~/.gyrum/devtools/.github/workflows/shard-gate.yml:1724`, `:1792`).

### 3.3 Naming

- Shard job: `${check-name} (shard N of M)` (`shard-gate.yml:298`), where M is the planned count. GitHub prefixes a reusable workflow's job with the caller job name, so devtools reports `bash-tests / structural-checks (shard N of M)` (`ci.yml:44-48`, `ci.yml:1199-1201`). The prefix cannot be suppressed.
- Planner job: `structural-checks (plan)` (`shard-gate.yml:1538`). Aggregate job inside the gate: `bash-tests / structural-checks`.
- The bare `structural-checks` context that protection requires is **not** produced by the gate. It is produced by the thin alias job in `ci.yml` (`ci.yml:1399-1409`).

### 3.4 How the aggregate verdict is produced

- **Partition.** Units are sorted stably and dealt by index modulo the shard count (`awk 'NR % total == (shard-1)'`, `shard-gate.yml:77-84`), so the split is deterministic and balanced to within one unit.
- **Per shard.** Each shard writes a `shard-stats-N` artifact with its PASS/FAIL/SKIP counts and exits non-zero only if it recorded a failure (`shard-gate.yml:7-11`).
- **Aggregate** (`shard-gate.yml:1823-2374`): **exit 1** if any shard reported FAIL > 0 (a real regression, never auto-re-run); **exit 75** if a shard's stats artifact is missing (infra-incomplete, re-run eligible; the `INFRA-INCOMPLETE-RERUN-ELIGIBLE` warning is emitted at `:2350` and the exit at `:2371`); **exit 0** only when every artifact is present and every FAIL is 0 (`shard-gate.yml:86-91`). A missing artifact is never counted as zero passes.
- **Re-runs.** On a re-run attempt, green shards from the earlier attempt are carried over (`shard-gate.yml:1998-2039`).
- **Alias.** `ci.yml`'s `structural-checks` job runs `if: ${{ !cancelled() }}` after all heavy jobs and fails unless each one is `success` (`ci.yml:1423-1527`).

### 3.5 What the campaign actually observed

I searched all 22 `results-*.tsv` files and 825 `review-*.log` files under `/tmp/opencode/`.

| Sighting | Where | Width |
|---|---|---|
| `shape-pins / structural-checks (shard 3 of 3)` | `/tmp/opencode/review-18618-pass3.log:19`, `review-C6.log:285`, `review-C8.log:278`, `review-D3.log:273` | 3 |
| `shape-pins / structural-checks (shard 6 of 6)` | `/tmp/opencode/review-18618-pass4.log:19`, `review-A.log:291` | 6 |
| `shape-pins / structural-checks (shard 2 of 3)` | `/tmp/opencode/review-20146-run3.log:19` | 3 |
| `structural-checks FAILURE, shard 3 of 5` | `/tmp/opencode/results-B.tsv:10` | 5 |

Three corrections to the brief's framing:

- **There is no "shard 2/24" sighting.** The only strings containing "of 24" are a diff-size row, `105 total / 24 reviewable` (`/tmp/opencode/review-21643-2.log:13`, `review-21643-3.log`). That is reviewable line count, not a shard width.
- **The observed widths are 3, 5 and 6 — never 16.** The desired width on `main` is 16, so every sighting is a clamped plan or belongs to a different caller.
- **Those shard labels are probably not devtools.** The caller job is named `shape-pins`, and devtools' caller job is `bash-tests` (`ci.yml:1173`). I did not identify which repository `shape-pins` lives in.

`light / changed-tests` was observed completed-failed on a stale branch (`/tmp/opencode/results-F.tsv`) and on a blocked head (`/tmp/opencode/results-K.tsv`), and one pull request sat "BLOCKED/APPROVED 10+min with 8 checks 6-SUCCESS/2-SKIPPED, required heavy checks never re-registered" (`/tmp/opencode/results-E.tsv`) — the same shape as the live #2321 roll-up in §1.5.

## 4. The integration-pin check

There is no status context called "integration-pin". It is a **mechanism with four parts**, and one of them is stuck.

### 4.1 What it pins

`.github/integration-pins.json` is the "green manifest": one 40-hex commit per cross-repo input that `build-vet` compiles.

```json
{ "gyrum-labs/ai-research": "5085c484…", "gyrum-labs/factory-cli": "5e567c82…" }
```

(`.github/integration-pins.json:2-3`; identical on `main` today.)

It is not a gate *on* pull requests. It is what the `build-vet` job uses to decide **which bytes of other repositories** to compile (`ci.yml:480-497`): `ai-research` at the pinned commit, never at tip, and each sibling at the ref recorded in `ai-research`'s own `go.mod` (`ci.yml:516-534`). A sibling that records a null pseudo-version resolves from the manifest instead of floating at `HEAD` (`test/ci-required-contexts.test.sh:129-161`).

### 4.2 Why it exists

Before the pin, `build-vet` compiled siblings at their moving `main`. A bad merge in a sibling repository turned the required `structural-checks` red on **every** devtools pull request, including shell-only and markdown-only ones — about 40 minutes of fleet-wide red on 2026-07-18 (`integration-pin-bump.yml:4-9`, `ci.yml:516-529`). The pin separates "is the integration healthy" from "is this pull request mergeable".

### 4.3 The four parts

| Part | Where | Rule |
|---|---|---|
| **Consumer** | `ci.yml:480-497`, `:534-653` | `build-vet` checks out the pinned refs. A null-pseudo-version sibling with no manifest entry fails closed with a named error (`docs/runbooks/integration-pin-bump.md:53-55`). |
| **Producer** | `integration-pin-bump.yml:55-338` | Every 30 minutes on `ubuntu-latest`: clone `ai-research` at tip plus its go.mod-pinned siblings, `go build ./cmd/playbook-vet` (`:159-160`). On green, write the new tips on branch `chore/integration-pins`, force-push with lease, ensure the pull request, arm auto-merge (`:163-268`). On red, hold the pin and file one de-duplicated urgent warp ticket (`:285-338`). |
| **Shape tests** | `test/integration-pins-shape.test.sh:45-130`, `test/ci-required-contexts.test.sh:75-161`, `test/integration-pin-bump-shape.test.sh` | Ordinary bash test units that run *inside* the shards: the manifest exists and holds 40-hex shas (`:45-73`), `ci.yml` reads it (`:75-107`), and the bumper carries the probe, the advance and file-on-red (`:109-130`). They can redden `structural-checks` like any other unit. |
| **Self-approval** | `lib/pins-pr-autoapprove.sh` | The bump pull request cannot satisfy protection on its own (zero reviews, and its runs sit `action_required` because it is pushed with the ephemeral token). Two dedicated validator identities approve the runs and the review, only if the diff is exactly a pin rewrite (`lib/pins-pr-autoapprove.sh:7-18`, `:41-60`). |

### 4.4 The failure mode, observed live

The loop reports success every 30 minutes and the pin has not moved in four months.

- The workflow is `active` and the last 12 scheduled ticks all ended `conclusion=success` (read 2026-12-19T14:25Z).
- The last commit to the pins file on `main` is 2026-08-18 (`fdee9dc22`, pull request #1968).
- The current bump pull request **#2321 has been open since 2026-08-18**: `APPROVED`, `mergeable_state: behind`, auto-merge **not armed**, labelled `train:stalled` and `train:operator-action` (`pr2321.json`).
- The train has commented repeatedly that it updated the branch but "could not prove the PR's own changes are unchanged since the review", and asked for a fresh review (five such comments between 2026-11-05 and 2026-11-09).
- The campaign's local reviews of #2321 failed on `friction-section` (`/tmp/opencode/review-2321.log:481-487`), a persona hard veto (`review-2321-b.log:504`, `review-2321-c.log:500-515`) and diff size (`review-2321-final.log:11`), and the last pass reached `READY-TO-MERGE` (`review-2321-final6.log:550`) — yet the pull request is still open today.

**Why a green tick does not mean the pin advanced.** The advance step swallows both outcomes that matter: `gh pr merge … --auto --squash || echo "auto-merge not armed (may need operator merge) — the PR is up"` (`integration-pin-bump.yml:268`) and `pins_pr_autoapprove "$pr_num" || true` (`:282`). So the step exits 0 whether or not auto-merge was armed or the validators approved, and the job goes green.

**Who it affects.** Every devtools pull request compiles `ai-research` at a commit from before 2026-08-18. That is safe for mergeability — the design goal — but it means the integration signal is stale by four months, which is the exact "something must advance the pin or the integration signal goes stale" risk the workflow's own header names (`integration-pin-bump.yml:8-9`). The pull request is flagged for operator action.

### 4.5 A fix is in flight but not on the canonical checkout

The installed copy contains three files that do not exist in the canonical checkout: `~/.gyrum/devtools/scripts/ci/publish-pins.sh` ("Publish a new probe once. Never repair another tick's work", warp#26181), `~/.gyrum/devtools/test/integration-pin-publication.test.sh` and `~/.gyrum/devtools/test/integration-pin-fragment-guard.test.sh` (warp#26179). `publish-pins.sh` requires `FLEET_PROTECTION_PAT` (`publish-pins.sh:16`). I did not check whether that change is on `main` or whether it changes the deadlock.

## 5. Flowchart — from push to mergeable

```mermaid
flowchart TD
    PUSH["Author pushes a new head"] --> EV["pull_request events: opened, synchronize, reopened"]

    EV --> LIGHT["ci-light: triage, shellcheck, smoke, changed-tests<br/>self-hosted, 3 min cap each<br/>NOT required"]
    EV --> GHTEL["ci-lint-gh-timeout: gh-timeout-lint<br/>NOT required"]
    EV --> CANCEL["ci-cancel-superseded-heavy: cancel<br/>pull_request_target, checks out base SHA only<br/>NOT required"]
    EV --> PERSONA["persona-go-sandbox-ci<br/>opt-in by repo variable, otherwise SKIPPED"]

    LIGHT -. "author feedback only" .-> LOCAL
    PUSH --> LOCAL["gyrum-review-pr, run locally by the author<br/>86 gate rows in the observed run, then 3-persona review"]
    LOCAL -->|"FAIL greater than 0 or persona veto"| FIX["REVIEW-FAILED: fix and re-run"]
    FIX --> PUSH
    LOCAL -->|"READY-TO-MERGE"| TRAIN["merge train enqueue<br/>reads required contexts from branch protection<br/>judges each: passing, failing, pending, missing"]

    TRAIN -->|"sole current candidate marked ready_for_review"| READY
    READY["ci, heavy lane<br/>one repo-wide FIFO group ci-devtools, queue max"]
    READY --> TRIAGE["triage: changelog-only and reuse decisions"]
    TRIAGE -->|"code changed"| BUILDVET["build-vet<br/>ai-research at the integration pin, 15 min cap"]
    TRIAGE -->|"code changed"| PLAN
    TRIAGE -->|"code changed"| SCLINT["shellcheck on changed shell, 20 min cap"]
    TRIAGE -->|"code changed"| ISOL["validate-test-isolation, 5 min cap"]
    TRIAGE -->|"code changed"| NODE["node-tests, 5 min cap"]

    subgraph SHARDS["bash-tests via shard-gate.yml"]
        PLAN["shard-matrix plan<br/>min of desired 16 and free compatible runners<br/>floors: budget-fit 7 on main, main floor if set"] --> SHARD["shard 1..M<br/>slow-capped lane, 2 workers, 30 min cap each"]
        SHARD --> AGG["aggregate inside the gate<br/>exit 1 real failure, exit 75 infra-incomplete, exit 0 green"]
    end

    READY -->|"infra-incomplete exit 75"| RERUN["ci-rerun-infra<br/>re-runs only on the sentinel, at most 2 retries"]
    RERUN --> READY

    BUILDVET --> ALIAS
    AGG --> ALIAS
    SCLINT --> ALIAS
    ISOL --> ALIAS
    NODE --> ALIAS["structural-checks alias job<br/>THE ONLY REQUIRED CONTEXT<br/>green only if every heavy job succeeded"]

    ALIAS --> PROT{"branch protection on main"}
    REV["2 approving code-owner reviews"] --> PROT
    UPTODATE["strict: branch up to date with main"] --> PROT
    PROT -->|"all satisfied"| MERGE["Mergeable"]
    PROT -->|"not satisfied"| WAIT["Blocked: BEHIND, REVIEW_REQUIRED or check missing"]
    WAIT -.-> TRAIN
```

## 6. Not verified

**Not verified — code and configuration**

- **Why observed widths are 3, 5 and 6.** I did not read a planner job log. Scarcity clamping and the default `max-parallel` of 3 are the candidate explanations from source; neither is confirmed against a run.
- **Which repository owns the `shape-pins` caller.** Its widths may be that repository's configuration, not devtools'.
- **The remaining formula of `gyrum_capacity_shard_count`** past the lines I read (`ci-capacity-shard.sh:345` onward), including the healthy, M-set path's budget-fit step.
- **Whether `MERGE_TRAIN_MAIN_SHARD_FLOOR`, `SHARD_MAX_PARALLEL`, `SHARD_FAIR_SHARE_PCT` and `SHARD_DEGRADED_MIN` are set on the repository.** I read only public metadata and the protection rule; I did not read repository variables.
- **Whether the `publish-pins.sh` change (warp#26181 / warp#26179) is on `main`.** It exists only in the installed copy among the copies I compared.
- **Every §1.4 job body.** Only triggers, runners, timeouts and header comments were read.
- **Whether each `review-pr.sh` block between lines 6459 and 11112 is top-level code rather than a function body.** The observed log order matches file order for the rows devtools triggers, which is consistent, but I did not trace each block.
- **Blocking status of the ~75 gates outside §2.1.** For those, the only signal is the catalogue's `blocks_correctness` field, which §2.2 shows is not a blocking flag.

**Not verified — runtime**

- **The flowchart in §5 was not rendered.** No mermaid renderer is installed here. I checked it mechanically only: every node referenced on an edge is defined, and quotes and brackets balance on every line.
- **No durations were measured.** Every duration in §1 is a `timeout-minutes` cap or a figure stated in a source comment.
- **Whether the heavy lane actually reports `bash-tests / structural-checks (shard N of M)`** on a devtools pull request today. The naming is from the workflow definitions and the `ci.yml` comments; the campaign logs show it only under the `shape-pins` caller.
- **The live warp item and runner registry** (`GET /api/v1/runners/pool`) were not queried.
- **Why the train labelled #2321 `train:operator-action`.** I read the label and the train's comments, not the train's decision record.

**Things a reader should not conclude from this document**

- That a `SUCCESS` roll-up means mergeable. It does not: the roll-up includes non-required contexts and says nothing about a missing required one (§1.5, #2321).
- That a green `integration-pin-bump` tick means the pin advanced (§4.4).

## 7. Files

- `checks-and-shards.cited-paths.txt` — one cited path per line.
- `gates-catalogue.dump.tsv` — the 60 catalogue gates: name, `blocks_correctness`, risk, skip flag, minimum reason length, deprecated, rule.
- `bp-live.raw.json`, `bp-live.meta` — live branch protection.
- `pr2321.json`, `pr2321.gql.json` — the integration-pin pull request.
- `ci.main.yml` — `ci.yml` as it is on `main`.

Other files in this directory — `stage-map.md`, `stage-map.cited-paths.txt`, `stuck-states-and-watchers.md`, `stuck-states-and-watchers.cited-paths.txt` — were written by sibling agents during this run and are not mine. `coverage-test.py` is mine: it re-checks that every path in the cited-paths list exists and is mentioned, and that every cited line is within its file.
