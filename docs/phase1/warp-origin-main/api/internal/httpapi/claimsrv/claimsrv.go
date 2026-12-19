// claim.go — HTTP handlers for the item claim lifecycle.
//
// Each handler delegates to items.Store for the atomic SQL, translates
// ErrConflict → 409 and ErrNotFound → 404, then writes one audit row.
// Audit failures are logged but don't fail the request — the mutation
// already succeeded and callers shouldn't have to retry.

package claimsrv

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"gyrum.ai/warp/internal/agents"
	"gyrum.ai/warp/internal/audit"
	"gyrum.ai/warp/internal/auth"
	"gyrum.ai/warp/internal/autotally"
	"gyrum.ai/warp/internal/claimverify"
	"gyrum.ai/warp/internal/comments"
	"gyrum.ai/warp/internal/deliveryreceipt"
	"gyrum.ai/warp/internal/httpapi/contracts"
	"gyrum.ai/warp/internal/httpapi/httpshared"
	"gyrum.ai/warp/internal/httpapi/loansrv"
	"gyrum.ai/warp/internal/items"
	"gyrum.ai/warp/internal/ticketevents"
)

// contracts.ClaimStore has moved to api/internal/httpapi/contracts/ (warp#9812).
// The type alias in type_aliases.go keeps every call site unchanged.

// AgentsReader is aliased to the agents-package type (same as httpapi's
// type alias). Kept here so the Handlers struct field compiles.
type AgentsReader = agents.Reader

// BootstrapOrphanGitHub is the warp#4205 tier-4 branch-state probe +
// deletion contract. Copied from bootstrap_orphan.go (warp#9880).
type BootstrapOrphanGitHub interface {
	BranchState(ctx context.Context, repo, branch string) (items.BootstrapBranchState, error)
	DeleteBranch(ctx context.Context, repo, branch string) error
}

// AutoHealCloser is the warp#9650 zombie-heal contract. Copied from
// claim_autoheal.go and exported (was unexported AutoHealCloser).
type AutoHealCloser = autotally.Closer

// Mount wires the six claim-lifecycle endpoints onto v1.
func Mount(v1 chi.Router, lookup auth.Lookuper, st contracts.ClaimStore, aw audit.Writer) {
	MountWithEvents(v1, lookup, st, aw, nil)
}

// MountWithEvents is the warp#1368 / EPIC warp#1316
// extension that wires the per-verb auto-emit hooks. A nil events
// writer keeps every emit call as a no-op (back-compat for unit-test
// fixtures that don't exercise the events surface).
func MountWithEvents(v1 chi.Router, lookup auth.Lookuper, st contracts.ClaimStore, aw audit.Writer, ev ticketevents.Writer) {
	MountWithVerifier(v1, lookup, st, aw, ev, nil, nil, nil, nil)
}

// MountWithVerifier is the warp#2421 / EPIC warp#2388 L5
// extension wiring the claim-time verifier. Two nils degrade to the
// pre-warp#2421 behaviour: handler.Verifier nil means no pre-claim
// checks; ClaimOverride nil means the override writer defaults to
// $HOME/.gyrum/claim-overrides.log on first use. bootstrapOrphan
// (warp#4205) nil means the tier-4 takeover degrades — the 409 path
// emits no bootstrap_orphan_candidate hint, and the takeover verb
// returns 503 rather than silently 200-with-no-branch-deletion.
func MountWithVerifier(
	v1 chi.Router,
	lookup auth.Lookuper,
	st contracts.ClaimStore,
	aw audit.Writer,
	ev ticketevents.Writer,
	verifier *claimverify.Verifier,
	override *audit.ClaimOverrideWriter,
	agentsReader AgentsReader,
	bootstrapOrphan BootstrapOrphanGitHub,
) {
	MountWithPausedProbe(v1, lookup, st, aw, ev, verifier, override, agentsReader, nil, bootstrapOrphan)
}

// MountWithPausedProbe is the warp#3976 paused-but-resumable
// extension wiring an optional PausedActivityEvidenceProbe. A nil probe
// degrades to the warp#3938 binary classification (every stale-
// heartbeat lease is treated as orphan), preserving back-compat for
// every existing handler-test fixture that doesn't exercise the third
// tier and for deploys that haven't enabled the
// WARP_FORCE_TAKEOVER_PAUSED_ENABLED rollout flag.
//
// bootstrapOrphan (warp#4205) carries the optional tier-4 gh-API
// adapter. Nil keeps the four-tier ladder degraded to the three-tier
// ladder — same back-compat shape as pausedProbe.
func MountWithPausedProbe(
	v1 chi.Router,
	lookup auth.Lookuper,
	st contracts.ClaimStore,
	aw audit.Writer,
	ev ticketevents.Writer,
	verifier *claimverify.Verifier,
	override *audit.ClaimOverrideWriter,
	agentsReader AgentsReader,
	pausedProbe items.PausedActivityEvidenceProbe,
	bootstrapOrphan BootstrapOrphanGitHub,
) {
	MountWithDeliveryReceipts(v1, lookup, st, aw, ev, verifier, override,
		agentsReader, pausedProbe, bootstrapOrphan, nil, nil)
}

// MountWithDeliveryReceipts extends the lifecycle routes with authoritative
// deployment-receipt verification while preserving the existing narrow mount
// helpers used by tests and non-production routers.
func MountWithDeliveryReceipts(
	v1 chi.Router,
	lookup auth.Lookuper,
	st contracts.ClaimStore,
	aw audit.Writer,
	ev ticketevents.Writer,
	verifier *claimverify.Verifier,
	override *audit.ClaimOverrideWriter,
	agentsReader AgentsReader,
	pausedProbe items.PausedActivityEvidenceProbe,
	bootstrapOrphan BootstrapOrphanGitHub,
	receipts deliveryreceipt.Authorizer,
	cancelComments comments.Writer,
) {
	if receipts == nil {
		receipts = deliveryreceipt.Disabled()
	}
	h := &Handlers{
		Store: st, Audit: aw, Events: ev, Verifier: verifier,
		ClaimOverride: override, Agents: agentsReader,
		PausedProbe:      pausedProbe,
		BootstrapOrphan:  bootstrapOrphan,
		DeliveryReceipts: receipts,
		CancelComments:   cancelComments,
	}
	// warp#11012 — reuse the claim verifier's GitHub fetcher (same PAT
	// ladder) as the complete-time PR-state probe when one is wired; a
	// verifier without a MergeState fetcher leaves the probe nil (the
	// pre-11012 accept-any-URL behaviour) exactly like a nil verifier.
	if verifier != nil {
		if probe, ok := verifier.MergeState.(CompletePRStateProbe); ok {
			h.CompletePRProbe = probe
		}
	}
	if store, ok := st.(autotally.Store); ok {
		if txAudit, ok := aw.(autotally.AuditWriter); ok {
			if service, err := autotally.New(store, txAudit, receipts, deliveryreceipt.ProductionEnvironment); err != nil {
				log.Printf("claim lifecycle terminal service unavailable: %v", err)
			} else {
				h.AutoHealCloser = service
				h.AncestorCloser = service
			}
		} else {
			log.Printf("claim lifecycle terminal service unavailable: audit writer lacks transaction support")
		}
	}
	if summaryStore, ok := st.(PlainSummaryCompletionStore); ok {
		h.PlainSummaryCompletion = summaryStore
	}
	// warp#12457 — same optional-capability shape as AutoHealCloser: the
	// production *items.Store satisfies UsageRecorder via RecordUsage;
	// fakes that don't implement it leave the recorder nil and heartbeats
	// carrying a `usage` object simply go unmeasured (still never
	// rejected — fail-open holds regardless of wiring).
	if rec, ok := st.(UsageRecorder); ok {
		h.UsageRecorder = rec
	}
	// warp#12459 — the liveness-evidence halves of the same optional-
	// capability pattern: *items.Store satisfies both via RecordLiveness
	// / RecentLiveness; fakes that don't leave heartbeats unrecorded and
	// claim 409s without the holder_liveness augment (fail-open both
	// ways).
	if rec, ok := st.(LivenessRecorder); ok {
		h.LivenessRecorder = rec
	}
	if rec, ok := st.(DevtoolsRevRecorder); ok {
		h.DevtoolsRevRecorder = rec
	}
	if rd, ok := st.(LivenessReader); ok {
		h.LivenessReader = rd
	}
	if artifactWait, ok := st.(ArtifactWaitStore); ok {
		h.ArtifactWait = artifactWait
	}
	if catalogWait, ok := st.(CatalogWaitStore); ok {
		h.CatalogWait = catalogWait
	}

	// Any actor scope can claim / heartbeat / complete / block / release.
	actor := auth.Middleware(lookup, auth.ScopeAdmin, auth.ScopeUser, auth.ScopeAgent)
	reader := auth.Middleware(lookup, auth.ScopeAdmin, auth.ScopeUser, auth.ScopeAgent, auth.ScopeReadonly)
	v1.With(actor).Post("/items/{id}/claim", h.claim)
	v1.With(actor).Post("/items/{id}/heartbeat", h.heartbeat)
	v1.With(actor).Post("/items/{id}/heartbeat/owned", h.heartbeatOwned)
	v1.With(actor).Post("/items/{id}/complete", h.complete)
	v1.With(actor).Post("/items/{id}/block", h.block)
	v1.With(actor).Post("/items/{id}/unblock", h.unblock)
	v1.With(actor).Post("/items/{id}/unblock-if-current", h.unblockIfCurrent)
	v1.With(actor).Post("/items/{id}/release", h.release)
	v1.With(actor).Post("/items/{id}/await-artifact", h.awaitArtifact)
	v1.With(actor).Post("/items/{id}/artifact-probe", h.artifactProbe)
	v1.With(reader).Get("/items/{id}/artifact-wait", h.artifactWait)
	v1.With(actor).Post("/items/{id}/await-catalog", h.awaitCatalog)
	v1.With(actor).Post("/items/{id}/catalog-probe", h.catalogProbe)
	v1.With(reader).Get("/items/{id}/catalog-wait", h.catalogWait)

	// reconcile-epic (warp#4556): close an epic whose children are ALL
	// already done but which never received warp#4303's triggering
	// child→done transition. Admits the SAME write trio as the verbs
	// above and applies NO senior_only / force_requires_admin gate —
	// the authorization is the invariant, enforced inside
	// Store.ReconcileEpic: the close fires ONLY when EpicProgress is
	// Complete() (every child done). An agent-scope caller therefore
	// cannot use it to close unfinished work. See reconcile_epic.go for
	// the full safety-by-construction argument.
	v1.With(actor).Post("/items/{id}/reconcile-epic", h.reconcileEpic)

	// GET /ownership — read-only ownership probe (warp#1094). Cheap one-
	// trip lookup of {claimed_by, claimed_at, lease_expires_at,
	// cancel_requested} that gyrum-* scripts call at every entry point
	// (gyrum-start-work, gyrum-review-pr, gyrum-complete-pr, pre-push)
	// to fail fast when a parallel session has taken over a ticket
	// between actions. Any actor scope can read; no lease side-effect.
	v1.With(actor).Get("/items/{id}/ownership", h.ownership)

	// Cancel admits every write scope at the route level; the
	// per-item permission matrix in canCancel narrows agent-scope
	// to own-items + housekeeping tags + supersession records.
	// See cancelperm.go for the full rule set.
	v1.With(auth.Middleware(lookup, auth.ScopeAdmin, auth.ScopeUser, auth.ScopeAgent)).
		Post("/items/{id}/cancel", h.cancel)

	// Reopen (warp#4149) admits every write scope at the route level;
	// the per-item canReopen matrix narrows agent-scope to own-items
	// only (creator/senior shape — tighter than cancel: no housekeeping-
	// tag escape hatch). An ordinary agent reopening someone else's
	// terminal ticket is refused 403.
	v1.With(auth.Middleware(lookup, auth.ScopeAdmin, auth.ScopeUser, auth.ScopeAgent)).
		Post("/items/{id}/reopen", h.reopen)

	// Health (epic #273 / migration 012) — out-of-band probes POST
	// pass/fail against a kind=pipeline row. Agent-scope admitted so
	// existing watcher tokens can report; admin retained as the
	// operator-side override surface.
	healthScopes := auth.Middleware(lookup, auth.ScopeAdmin, auth.ScopeAgent)
	v1.With(healthScopes).Post("/items/{id}/health", h.health)
}

// Handlers bundles the per-verb handlers.
type Handlers struct {
	Store            contracts.ClaimStore
	ArtifactWait     ArtifactWaitStore
	CatalogWait      CatalogWaitStore
	DeliveryReceipts deliveryreceipt.Authorizer
	Audit            audit.Writer
	// Agents, when non-nil, lets claim/ownership reconcile a row's
	// claimed_by label against the live warp_agents registry. The
	// dependency is read-only and optional so older fixtures and
	// dashboard-only deploys preserve the pre-registry behaviour.
	Agents AgentsReader
	// PausedProbe (warp#3976), when non-nil, classifies a stale-
	// heartbeat conflict as paused-but-resumable vs orphan. Nil keeps
	// the warp#3938 binary classification (every stale heartbeat is
	// treated as orphan) — back-compat for handler-test fixtures that
	// don't exercise the third tier AND for deploys that haven't yet
	// enabled the WARP_FORCE_TAKEOVER_PAUSED_ENABLED rollout flag.
	PausedProbe items.PausedActivityEvidenceProbe
	// Events, when non-nil, receives an auto-emitted ticket event
	// after every successful state-change verb (warp#1368 / EPIC
	// warp#1316). The emit happens AFTER the state-change commit so a
	// failed event-write never rolls back the parent verb. Nil
	// keeps every emit call as a no-op (back-compat).
	Events ticketevents.Writer
	// CancelComments, when non-nil, mirrors a caller-supplied cancel
	// reason into the item's comment thread on the terminal-cancel path
	// (warp#16359). The reason already lands in the audit row and the
	// cancel_requested ticket event, but neither is reliably readable
	// by agents (verified: auto-cancelled #15969's timeline carries
	// only `created`), so healed auto-filed tickets left no visible
	// evidence. Fail-soft: a nil writer or a failed write never fails
	// the cancel itself.
	CancelComments comments.Writer
	// Verifier, when non-nil, runs the L5 last-line defense (warp#2421):
	// inline already_closed_by_pr / sibling_done / in_flight_collision
	// checks BEFORE the row-lock SQL. Refusals translate to 409 unless
	// the operator bypasses with `force:true + reason:<≥20 chars>`. Nil
	// keeps the legacy "no pre-claim verification" behaviour so unit-
	// test fixtures that don't exercise the verifier still pass.
	Verifier *claimverify.Verifier
	// CompletePRProbe (warp#11012), when non-nil, verifies a cited PR's
	// merge state server-side before a STANDARD /complete is accepted:
	// OPEN or unmerged-CLOSED proofs refuse (412), a fetch failure fails
	// closed (503, retryable; the audited force path remains the bypass).
	// Nil keeps the pre-11012 accept-any-URL behaviour (back-compat for
	// handler-test fixtures that don't exercise the probe).
	CompletePRProbe CompletePRStateProbe
	// ClaimOverride writes the audit row when an operator force-claims
	// past a verifier refusal. Nil falls back to a real
	// ClaimOverrideWriter writing $HOME/.gyrum/claim-overrides.log.
	ClaimOverride *audit.ClaimOverrideWriter
	// BootstrapOrphan (warp#4205) backs the tier-4 branch-state probe
	// + branch-deletion verb. Nil keeps the 409 hint absent and the
	// takeover verb returning 503 — the legacy three-tier ladder still
	// runs unchanged.
	BootstrapOrphan BootstrapOrphanGitHub
	// AutoHealCloser (warp#9650), when non-nil, lets a confirmed
	// already_closed_by_pr claim refusal flip the linked-but-ready
	// zombie ticket to done via the shared AutoTallyClose transition.
	// Nil skips the heal (bare-refusal behaviour) so fakes that don't
	// implement AutoTallyClose stay valid. See claim_autoheal.go.
	AutoHealCloser AutoHealCloser
	// AncestorCloser owns the explicit verified hierarchy-rollup policy.
	AncestorCloser autotally.AncestorCloser
	// PlainSummaryCompletion heals a valid authored summary before the item
	// enters done history and reconciles the missing marker from stored truth.
	PlainSummaryCompletion PlainSummaryCompletionStore
	// UsageRecorder (warp#12457), when non-nil, persists the optional
	// `usage` telemetry object a heartbeat carries — AFTER the lease
	// extension commits, best-effort, so a telemetry failure never
	// rolls back the heartbeat. Nil leaves heartbeats unmeasured
	// (fail-open) for fixtures that don't implement RecordUsage.
	UsageRecorder UsageRecorder
	// LivenessRecorder (warp#12459), when non-nil, persists the
	// optional `liveness` evidence {pid, token} a heartbeat carries —
	// AFTER the lease extension commits, best-effort, same fail-open
	// shape as UsageRecorder. Nil leaves heartbeats without persisted
	// evidence (unknown liveness) for fixtures that don't implement
	// RecordLiveness.
	LivenessRecorder LivenessRecorder
	// DevtoolsRevRecorder persists the optional runtime revision a
	// worker reports on claim/heartbeat (warp#17595). nil = inert.
	DevtoolsRevRecorder DevtoolsRevRecorder
	// LivenessReader (warp#12459), when non-nil, lets the plain-claim
	// 409 augment evaluate the holder's recent evidence stream and
	// flag a wedged-but-heartbeating claim (the warp#12378 shape) on
	// the conflict details. Nil omits the holder_liveness key —
	// the pre-warp#12459 wire shape — for fixtures that don't
	// implement RecentLiveness.
	LivenessReader LivenessReader
}

// claim — POST /api/v1/items/{id}/claim.
//
// {id} accepts either UUID or human-friendly sequential number
// (warp#247 — migration 008). Mirror items (source != "warp") are
// non-claimable — the warp claim protocol (heartbeat/complete/PR-URL)
// doesn't fit a GitHub issue, which the operator works through
// GitHub's comment thread. Surfacing 409 with the upstream URL points
// the caller at the right surface.
//
// The depends_on / pipeline-health gate (epic #273 / migration 012)
// runs as a pre-flight inside Store.Claim and surfaces here as 412
// Precondition Failed with a structured body naming the blocking
// item + reason. Operators can read which dep is broken without a
// second API round-trip.
//
// Same-actor re-claims are idempotent (warp #405): when the caller's
// session already holds the live claim, the lease extends and 200
// returns. 409s land only when a *different* session holds the live
// claim or the row is terminal (done / cancelled). The 409 body
// carries `details.reason` plus, on wrong_holder, `currently_held_by`
// + `expires_at` — same shape as the heartbeat path's structured
// body (warp #388) so clients have one switch arm for both endpoints.
func (h *Handlers) claim(w http.ResponseWriter, r *http.Request) {
	id, resolved, ok := resolveItemID(w, r, h.Store)
	if !ok {
		return
	}
	actor := callerLabel(r)
	current := resolved
	current, ok = h.loadClaimItem(w, r, id, current)
	if !ok {
		return
	}
	if h.gateMirror(w, r, id, current) {
		return
	}
	if current.Kind == items.KindInitiative {
		writeInitiativeExecutionRefusal(w)
		return
	}
	body := readClaimBody(r)
	if h.prepareClaimedPaths(w, current, &body) {
		return
	}
	mismatch, hasMismatch := h.claimAgentStateMismatch(r.Context(), current)
	// warp#3236: server-side senior-only block on direct /claim. Items
	// carrying any of {manual-only, needs-senior-agent, tier:critical}
	// or kind=epic refuse agent-scope claims with 403. Operator + user
	// scopes (admin tokens, gyrum-fleet operator flows) bypass — this
	// is a fleet-supervisor gate, not a hard lock. Sister of the SQL
	// exclusion in ClaimNext that catches the indirect-pick path.
	if h.gateSeniorOnlyClaim(w, r, current, body, hasMismatch) {
		return
	}
	// warp#2931 — adversarial rubric-review gate. When the row's
	// parent is an epic carrying `rubric-review:pending` or
	// `rubric-review:rejected`, child claims are refused with 409 so
	// the next agent reviewing the queue surfaces the structural
	// reason instead of grinding on a ticket whose epic-level
	// journeys have not yet been approved. The companion approve /
	// reject endpoints below flip the parent's tag set; the SQL
	// claimability check stays unchanged.
	if reason, blocked := childClaimBlockedByRubricReview(r.Context(), h.Store, id, current); blocked {
		httpshared.WriteErrorDetails(w, http.StatusConflict, "rubric_review_required",
			map[string]any{"reason": reason})
		return
	}
	// warp#3976 — paused-but-resumable takeover. The third tier between
	// active (warp#405 idempotent extend) and orphan (warp#3938
	// force-takeover): a stale heartbeat WITH activity evidence is the
	// resurrection-race shape. Runs BEFORE the orphan branch so the
	// stronger reason floor (50 chars) is the one enforced when the
	// caller explicitly asked for the paused verb. Gated behind
	// WARP_FORCE_TAKEOVER_PAUSED_ENABLED for phased rollout.
	if body.ForceTakeoverPaused {
		h.claimTakeoverPaused(w, r, id, actor, body)
		return
	}
	// warp#3938 — orphan-lease takeover. Runs AFTER senior-only +
	// rubric-review gates (a takeover must still respect those) but
	// BEFORE the fresh-claim verifier (handleVerifier's sibling-done /
	// in-flight-PR checks are fresh-claim guards, not lease-reassignment
	// guards — a takeover targets a row that is BY DEFINITION already
	// in_progress). reserved_for is re-enforced inside the takeover SQL.
	// Gated behind WARP_FORCE_TAKEOVER_ENABLED for phased rollout.
	if body.ForceTakeover {
		h.claimTakeover(w, r, id, actor, body)
		return
	}
	// warp#4205 — tier-4 bootstrap-orphan takeover. Same dispatch
	// position as tier-2: after the senior-only + rubric-review gates,
	// before the fresh-claim verifier. Independent rollout flag so an
	// operator can disable just this tier if a regression is observed.
	// The handler re-probes branch_state via the gh-API inside the
	// takeover path (TOCTOU defense — the client's classification was
	// observed AT the 409 read; a force-push between then and now
	// must not let the takeover slip through).
	if body.ForceTakeoverBootstrapOrphan {
		h.claimTakeoverBootstrapOrphan(w, r, id, actor, current, body)
		return
	}
	// EFF-8 Phase 2 (warp#1635 / EPIC warp#1568): the silence-aware
	// path is opt-in via auto_release_on_silence_minutes. Decode-time
	// validation rejects zero / negative values with a structured
	// 400 BEFORE the store is touched — a malformed body must not
	// produce a useless persisted threshold the cron would either
	// auto-release immediately (zero) or never honour (negative).
	if body.AutoReleaseOnSilenceMinutes != nil && *body.AutoReleaseOnSilenceMinutes <= 0 {
		httpshared.WriteError(w, http.StatusBadRequest, "invalid_silence_minutes")
		return
	}
	// L5 verifier (warp#2421): refuses claims where a structural signal
	// says the work is already done / has a done sibling / collides with
	// an in-flight PR. Runs BEFORE Store.ClaimAsWithSilence so the 409
	// lands ahead of row-lock acquisition (the row-lock path uses SKIP
	// LOCKED and we must not add per-row contention here). Operator
	// override is `force: true + reason: <≥20 chars>` in the body.
	//
	// Same-actor re-claim short-circuit (warp#2793): when the requesting
	// agent already holds the live lease on this row, the verifier MUST
	// NOT fire — the sibling-done / in-flight-PR / closed-by-PR checks
	// are FRESH-claim guards, not lease-extension guards. Without the
	// short-circuit a holder hitting warp-claim a second time (e.g.
	// gyrum-start-work --ticket on a ticket they already own, or after
	// warp-update broke a title-token match) gets a 409 sibling_done
	// false-positive that aborts the resume flow. Pass `actor` through so
	// handleVerifier can compare against ClaimedBy.
	if h.handleVerifier(w, r, id, current, body, actor) {
		return
	}
	// warp#3028 — admin-scope force-claim with body `label` swaps the
	// stamped `claimed_by` to the named label so an operator can recover
	// a ghost-claim state by re-assigning it to the correct supervisor.
	// Returns ok=false when the request was refused (403 / 400 already
	// written); otherwise the returned actor either equals the input
	// (no override) or carries the body.Label value when the override
	// fires.
	claimActor, ok := h.applyForceLabelOverride(w, r, id, current, body, actor)
	if !ok {
		return
	}
	// warp#3076 — reservation-honor: when the row is reserved for a
	// specific label, the request's effective claim label is body.Label
	// (when supplied) rather than the auth-token's coarser identity. The
	// helper either swaps claimActor to body.Label (reservation matches),
	// passes through (no reservation, or auth-token label matches), or
	// writes a structured 409 with details.reason=reserved_for_other_label
	// (mismatch). Force-with-label is the admin-scope ownership-transfer
	// path handled by applyForceLabelOverride above. Force-without-label
	// bypasses only the L5 verifier; it still honours this reservation
	// gate and may clear a proven-dead label before the store claim.
	claimActor, ok = h.applyReservationLabel(w, r, id, current, body, claimActor)
	if !ok {
		return
	}
	// warp#3198 — promote body.Label into the per-session identity slot
	// when the caller did not supply agent_name. Multi-supervisor hosts
	// share one WARP_TOKEN (so callerLabel resolves to the same
	// hostname-derived auth label for every instance) but each supervisor
	// instance carries a distinct WARP_LABEL it sends as body.Label. With
	// no promotion the second supervisor's claim against an already-
	// in-progress row probed identical claimed_by + NULL agent_name and
	// rode the warp#405 idempotent extend, silently double-claiming the
	// row. Threading body.Label through as agent persists it as
	// claimer_agent so the wrongAgentConflict gate (warp#2185, hardened
	// by warp#3264) fires on the second supervisor's POST. body.AgentName
	// still wins when both are supplied — interactive Claude sessions
	// that already composed a CLAUDE_SESSION_ID stay in lockstep with
	// their own pre-warp#3198 audit trail.
	//
	// warp#3264 hardening: the wrongAgentConflict gate now also refuses
	// the orphan-rescue path — a non-empty request label against a row
	// whose claimer_agent is NULL/empty returns 409 wrong_holder_label
	// instead of riding the lenient NULL-row fallback and stamping
	// itself onto the orphan. The pre-3264 gate only fired when both
	// sides carried a non-empty agent, so a stale pre-warp#3198 claim
	// (or any claim that left claimer_agent NULL) was implicitly
	// transferable; this was the 2026-05-18 shape where two supervisors
	// on jon-desktop-192-168-1-18 both 200'd on the same row. The
	// operator override stays `force: true + reason: <≥20 chars>` — the
	// warp#3028 admin path applied via applyForceLabelOverride above,
	// which runs BEFORE the store call so a legitimate hand-off still
	// works.
	agent := body.AgentName
	if agent == "" {
		agent = body.Label
	}
	// warp#10688 — an anonymous claim (no agent_name AND no label)
	// stamps claimer_agent NULL, leaving same-label sessions
	// indistinguishable to the warp#405 same-actor idempotency and every
	// wrong-holder gate downstream (observed racing the loki-pile close
	// loop with raw-curl claims). The heartbeat path already refuses the
	// same shape with 400 agent_name_required (warp#3873); the claim
	// path now matches. Two identity-bearing shapes are preserved: the
	// multi-supervisor label promotion above (warp#3198), and the
	// operator FORCE claim (force:true + a ≥20-char audited reason —
	// provenance is explicit by design, so the token identity serves as
	// the agent, warp#3028).
	if agent == "" && body.Force {
		agent = claimActor
	}
	if agent == "" {
		httpshared.WriteErrorDetails(w, http.StatusBadRequest, "agent_name_required",
			map[string]any{
				"reason": "send agent_name (unique per session) or label; an anonymous claim would stamp claimer_agent NULL (warp#10688)",
			})
		return
	}
	// warp#11496 — agent_name must carry a session suffix (e.g.
	// "jon-laptop--otter-rustle-bobcat"). A bare machine label (no "--")
	// means the caller failed to derive a session identity via
	// warp_agent_name; the reservation window would then key on the
	// machine label and block every session on that machine. Refuse early
	// so the caller fixes its identity derivation rather than silently
	// degrading the reservation to machine-granularity.
	if body.AgentName != "" && body.Label != "" && body.AgentName == body.Label {
		httpshared.WriteErrorDetails(w, http.StatusBadRequest, "agent_name_is_bare_label",
			map[string]any{
				"reason": "agent_name must carry a session suffix (e.g. machine--session); got bare machine label — derive a session identity via warp_agent_name (warp#11496)",
			})
		return
	}
	// warp#12224 — close the warp#11496 hole for the label-promotion
	// path (warp#3198). warp#11496 only fires when BOTH agent_name and
	// label are supplied and equal; a caller sending ONLY body.Label (no
	// agent_name) gets that bare label promoted into the agent slot, and
	// the warp#11496 check is skipped (AgentName == "") — so a bare
	// machine label like "jon-laptop" slips through as claimer_agent,
	// making every session on that machine share one identity (the
	// "claimed by jon-laptop, not this session" claim-hoard / collision
	// shape). Refuse a bare label promoted into the agent slot when it
	// equals the token's own base label (no session suffix). An explicit
	// agent_name (same-actor re-claim, reserved-label match) is exempt —
	// those are legitimate identity-bearing claims, not the promotion
	// hole. A DISTINCT supervisor label (e.g. "supervisor-b" != the
	// token's label) still passes — that is the legitimate warp#3198
	// multi-supervisor promotion.
	if !body.Force && body.AgentName == "" && agent != "" && agent == actor && !strings.Contains(agent, "--") {
		httpshared.WriteErrorDetails(w, http.StatusBadRequest, "agent_name_is_bare_label",
			map[string]any{
				"reason": "bare machine label has no session suffix; claim as machine--session so sessions on the same machine stay distinct (warp#12224)",
			})
		return
	}
	if h.recoverAgentStateMismatchClaim(w, r, current, mismatch, hasMismatch, body, actor, claimActor) {
		return
	}
	var it items.Item
	var err error
	if body.declaredPaths != nil {
		typed, ok := h.Store.(interface {
			ClaimWithPaths(context.Context, items.ClaimPathsInput) (items.Item, error)
		})
		if !ok {
			httpshared.WriteError(w, http.StatusServiceUnavailable, "claimed_paths_store_unavailable")
			return
		}
		it, err = typed.ClaimWithPaths(r.Context(), items.ClaimPathsInput{ID: id, Actor: claimActor, Agent: agent, Paths: body.declaredPaths, CheckedAt: current.UpdatedAt, SilenceMinutes: body.AutoReleaseOnSilenceMinutes})
	} else {
		it, err = h.Store.ClaimAsWithSilence(r.Context(), id, claimActor, agent, body.AutoReleaseOnSilenceMinutes)
	}
	if errors.Is(err, items.ErrClaimedPathsChanged) {
		httpshared.WriteError(w, http.StatusConflict, "claimed_paths_changed")
		return
	}
	if writeDependsOnError(w, err) {
		var failure *items.DependsOnFailure
		if errors.As(err, &failure) && failure != nil {
			h.Store.SetClaimRefusal(r.Context(), id, string(failure.Reason), agent)
		}
		return
	}
	// warp#3976 + warp#4205 — plain-claim 409 path runs the augmented
	// writer so the recovery block names paused_but_resumable when
	// activity evidence fires (warp#3976), OR bootstrap_orphan_candidate
	// when the canonical feat/warp-<N> branch is bootstrap-only and the
	// claimer_agent parses to an owner-PID (warp#4205). The two recoveries
	// are mutually exclusive — paused wins when both fire. Falls back to
	// the legacy orphan-hint path automatically when neither augmenter
	// fires (probe unwired / disabled / quiet).
	if h.writeClaimConflictWithPausedProbe(w, r, id, body.Label, err) {
		return
	}
	if writeClaimError(w, err) {
		return
	}
	// warp#10804: same-label stale-heartbeat self-recovery writes a
	// distinct audit action so the takeover is observable in the trail.
	if it.SelfRecovered {
		h.logAudit(r.Context(), id, actor, "claim_takeover_self",
			claimAuditDetails(agent, body.AutoReleaseOnSilenceMinutes))
	} else {
		h.logAudit(r.Context(), id, actor, "claim",
			claimAuditDetails(agent, body.AutoReleaseOnSilenceMinutes))
	}
	// Auto-emit `claimed` ticket event (warp#1368 / EPIC warp#1316).
	// AFTER the ClaimAs commit so a failed emit doesn't roll back the
	// claim. Best-effort: errors are logged at the helper.
	emitTicketEventWithAgent(r, h.Events, id, agent,
		ticketevents.EventClaimed, "ready", string(it.Status), nil)
	// warp#17595: record the runtime revision this worker reported, on
	// the same AFTER-commit, best-effort footing as the emit above — a
	// board value must never be able to fail a claim.
	h.recordDevtoolsRev(r.Context(), id, body.DevtoolsRev)
	httpshared.WriteJSON(w, http.StatusOK, ClaimResponseFor(r.Context(), h.Store, it))
}

// forceTakeoverEnabled reports whether the warp#3938 orphan-lease
// takeover verb is live. Gated behind WARP_FORCE_TAKEOVER_ENABLED for
// phased rollout (ticket: ship behind the flag for 1 week so the
// operator can flip back if edge cases surface). Accepts the usual
// truthy spellings; anything else (including unset) keeps the verb off.
func forceTakeoverEnabled() bool {
	return envFlagTrue("WARP_FORCE_TAKEOVER_ENABLED")
}

// forceTakeoverPausedEnabled reports whether the warp#3976 paused-but-
// resumable takeover verb is live. Gated behind
// WARP_FORCE_TAKEOVER_PAUSED_ENABLED for a 1-week phased rollout per
// the ticket's Routing section. When disabled, the third tier is
// silently absent: the handler does NOT probe activity, the 409 wire
// shape stays in the warp#3938 binary classification, and the new
// --force-takeover-paused verb returns 403. Operators can flip back
// without redeploying.
func forceTakeoverPausedEnabled() bool {
	return envFlagTrue("WARP_FORCE_TAKEOVER_PAUSED_ENABLED")
}

// envFlagTrue is the shared truthy-spelling parser for the
// WARP_FORCE_TAKEOVER_* phased-rollout flags. Lifted to a helper so
// future flags inherit the same accepted spellings without copy-
// pasting the switch.
func envFlagTrue(name string) bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(name))) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

// staleHeartbeatThresholdSeconds resolves the warp#3938 stale-heartbeat
// cutoff from WARP_STALE_HEARTBEAT_THRESHOLD_SECONDS, falling back to
// items.DefaultStaleHeartbeatThresholdSeconds (300s) when unset or
// non-positive. A held lease whose heartbeat is older than this is a
// likely orphan and becomes takeover-eligible.
func staleHeartbeatThresholdSeconds() int {
	raw := strings.TrimSpace(os.Getenv("WARP_STALE_HEARTBEAT_THRESHOLD_SECONDS"))
	if raw == "" {
		return items.DefaultStaleHeartbeatThresholdSeconds
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 {
		return items.DefaultStaleHeartbeatThresholdSeconds
	}
	return n
}

// minTakeoverReason is the warp#3938 orphan-takeover reason-floor.
// Lifted to package scope so the warp#3976 paused-takeover handler can
// reference it for its delta-from-orphan documentation in the audit
// shape without re-declaring the constant.
const minTakeoverReason = 30

// minTakeoverPausedReason is the warp#3976 paused-but-resumable
// takeover reason-floor — 50 chars (vs 30 for orphan). The longer
// floor is the load-bearing escalation: a paused-but-resumable
// takeover may kick a live agent that resumes seconds later, so the
// operator must name the specific resurrection evidence reviewed (per
// the ticket's Decision pins) rather than the generic "heartbeat
// stale" sufficient for orphan.
const minTakeoverPausedReason = 50

// claimTakeover handles the warp#3938 force-takeover branch of /claim.
// Validates the rollout flag + the ≥30-char reason floor, then delegates
// to the store's stale-heartbeat takeover. A fresh heartbeat surfaces as
// ClaimConflictTakeoverRefusedFresh (via writeClaimConflict) so a live
// agent is never kicked. Writes one audit row naming the prior holder,
// heartbeat age, and reason — the durable forensics trail if the prior
// claim turns out to have been live after all.
//
// warp#3976: when the paused-probe surface is wired AND fires (the
// holder is likely paused, not crashed), this handler REFUSES with
// ClaimConflictTakeoverRefusedPaused so the caller switches to the
// stronger --force-takeover-paused verb. The pre-takeover probe runs
// against the row's last_heartbeat_at floor; an empty evidence map
// keeps the warp#3938 path unchanged.

// claimTakeoverBootstrapOrphan handles the warp#4205 tier-4 force-
// takeover branch of /claim. The flag-enabled + reason-length + owner-
// dead-claim + branch-state-still-bootstrap-only gates run in cheapest-
// first order so a malformed request returns 400/403 without ever
// touching the gh-API. On success the orphan branch is deleted (best-
// effort — a deletion failure is logged but does NOT roll back the
// already-committed claim transfer; the audit row records the outcome).
func (h *Handlers) claimTakeoverBootstrapOrphan(w http.ResponseWriter, r *http.Request, id, actor string, current items.Item, body claimBody) {
	if !bootstrapOrphanEnabled() {
		httpshared.WriteErrorDetails(w, http.StatusForbidden, "force_takeover_bootstrap_orphan_disabled",
			map[string]any{"reason": "set WARP_FORCE_TAKEOVER_BOOTSTRAP_ORPHAN_ENABLED=true to enable bootstrap-orphan takeover (warp#4205)"})
		return
	}
	if len([]rune(body.Reason)) < minBootstrapOrphanTakeoverReason {
		httpshared.WriteErrorDetails(w, http.StatusBadRequest, "invalid_force_takeover_bootstrap_orphan_reason",
			map[string]any{"reason": fmt.Sprintf("force_takeover_bootstrap_orphan requires a reason ≥ %d chars naming the owner-PID-dead + bootstrap-only-branch evidence", minBootstrapOrphanTakeoverReason)})
		return
	}
	// The caller MUST assert observed_owner_pid_alive=false. A nil
	// pointer or a true verdict short-circuits the takeover — the
	// whole tier exists for the dead-owner case.
	if body.ObservedOwnerPIDAlive == nil || *body.ObservedOwnerPIDAlive {
		httpshared.WriteErrorDetails(w, http.StatusBadRequest, "observed_owner_pid_alive_required_false",
			map[string]any{"reason": "force_takeover_bootstrap_orphan requires observed_owner_pid_alive=false from a host-local kill -0 probe"})
		return
	}
	if h.BootstrapOrphan == nil {
		httpshared.WriteErrorDetails(w, http.StatusServiceUnavailable, "bootstrap_orphan_unavailable",
			map[string]any{"reason": "server has no BootstrapOrphanGitHub adapter wired; takeover gate cannot re-probe branch state"})
		return
	}
	// Server-side branch-state re-probe (TOCTOU defense). The CLI's
	// classification was observed at the 409 read; a force-push or
	// merge between then and now must not let this slip through.
	state, err := h.bootstrapOrphanBranchState(r.Context(), current)
	if err != nil {
		httpshared.WriteErrorDetails(w, http.StatusInternalServerError, "bootstrap_orphan_branch_probe_failed",
			map[string]any{"reason": err.Error()})
		return
	}
	if !items.ClassifyBootstrapOrphan(state, items.ParsedOwnerPIDPresent) {
		httpshared.WriteErrorDetails(w, http.StatusConflict, "branch_not_bootstrap_only",
			map[string]any{
				"reason":       "branch_not_bootstrap_only: server re-probe found work on the branch; takeover refused so the prior session's commits are preserved",
				"branch_state": bootstrapOrphanBranchStateWire(state),
			})
		return
	}
	agent := body.AgentName
	if agent == "" {
		agent = body.Label
	}
	it, err := h.Store.ClaimTakeoverBootstrapOrphan(r.Context(), id, actor, agent)
	if writeClaimConflict(w, r, body.Label, err) {
		return
	}
	if writeClaimError(w, err) {
		return
	}
	// Branch deletion runs AFTER the claim commit. A failure here
	// must not undo the takeover — the row is already this actor's
	// and the orphan branch is at worst an inert leftover the
	// operator can drop via gh CLI. We surface the deletion result
	// in the audit log so a flaky gh-API leaves a discoverable trail.
	repoName, branchName := bootstrapOrphanRepoAndBranch(current)
	deleteErr := h.BootstrapOrphan.DeleteBranch(r.Context(), repoName, branchName)
	if deleteErr != nil {
		log.Printf("claim_takeover_bootstrap_orphan: branch delete failed for %s/%s: %v",
			repoName, branchName, deleteErr)
	}
	h.logAudit(r.Context(), id, actor, "claim_takeover_bootstrap_orphan", map[string]any{
		"agent_name":                 agent,
		"reason":                     body.Reason,
		"observed_owner_pid_alive":   false,
		"branch_state":               bootstrapOrphanBranchStateWire(state),
		"orphan_branch":              branchName,
		"orphan_branch_repo":         repoName,
		"orphan_branch_delete_ok":    deleteErr == nil,
		"orphan_branch_delete_error": errOrEmpty(deleteErr),
	})
	emitTicketEventWithAgent(r, h.Events, id, agent,
		ticketevents.EventClaimed, "in_progress", string(it.Status), nil)
	httpshared.WriteJSON(w, http.StatusOK, ClaimResponseFor(r.Context(), h.Store, it))
}

// bootstrapOrphanBranchState resolves the canonical branch-state for
// `current` via the injected BootstrapOrphanGitHub adapter. Returns the
// zero BootstrapBranchState when the row carries no repo / number
// (those rows can never have a feat/warp-<N> canonical branch, so the
// classifier correctly returns false).
func (h *Handlers) bootstrapOrphanBranchState(ctx context.Context, current items.Item) (items.BootstrapBranchState, error) {
	repoName, branchName := bootstrapOrphanRepoAndBranch(current)
	if repoName == "" || branchName == "" {
		return items.BootstrapBranchState{}, nil
	}
	return h.BootstrapOrphan.BranchState(ctx, repoName, branchName)
}

// bootstrapOrphanRepoAndBranch returns the (owner/name, feat/warp-<N>)
// pair the gh-API probe needs, or ("", "") when the row lacks the
// required fields. The branch name reuses the canonical derivation
// already used by cron_stuck_claim_detector (warp#3438) so a future
// shape change ripples through both call sites with one edit.
func bootstrapOrphanRepoAndBranch(it items.Item) (string, string) {
	if it.Repo == nil || *it.Repo == "" || it.Number == 0 {
		return "", ""
	}
	return *it.Repo, fmt.Sprintf("feat/warp-%d", it.Number)
}

// bootstrapOrphanBranchStateWire normalises the items.BootstrapBranchState
// for the 409/audit wire shape — flat-keyed map so the CLI can read
// `branch_state.bootstrap_only` without a nested decode.
func bootstrapOrphanBranchStateWire(s items.BootstrapBranchState) map[string]any {
	return map[string]any{
		"commit_count":           s.CommitCount,
		"files_changed_vs_main":  s.FilesChangedVsMain,
		"bootstrap_commit_found": s.BootstrapCommitFound,
		"bootstrap_only":         s.CommitCount == 1 && s.FilesChangedVsMain == 0 && s.BootstrapCommitFound,
	}
}

// errOrEmpty returns the error string, or "" for nil. Used in audit-
// row payloads where a present-but-empty key is awkward and a nil
// entry round-trips through json.Marshal as `null` — both noisier
// than just omitting the diagnostic.
func errOrEmpty(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func (h *Handlers) claimTakeover(w http.ResponseWriter, r *http.Request, id, actor string, body claimBody) {
	if !forceTakeoverEnabled() {
		httpshared.WriteErrorDetails(w, http.StatusForbidden, "force_takeover_disabled",
			map[string]any{"reason": "set WARP_FORCE_TAKEOVER_ENABLED=true to enable orphan-lease takeover (warp#3938)"})
		return
	}
	if len([]rune(body.Reason)) < minTakeoverReason {
		httpshared.WriteErrorDetails(w, http.StatusBadRequest, "invalid_force_takeover_reason",
			map[string]any{"reason": fmt.Sprintf("force_takeover requires a reason ≥ %d chars naming the staleness evidence reviewed", minTakeoverReason)})
		return
	}
	// warp#3976 — paused-but-resumable refusal. Probes BEFORE the
	// stale-heartbeat takeover SQL so the loser sees the structured
	// 409 instead of completing a takeover that would race a
	// resurrection. A nil probe / disabled flag / probe error degrade
	// to the legacy warp#3938 orphan path (the conservative side: a
	// false orphan classification still gets caught by the audit row).
	if evidence := h.probePausedActivityForRefusal(r.Context(), id); len(evidence) > 0 {
		details := map[string]any{
			"reason":   string(items.ClaimConflictTakeoverRefusedPaused),
			"evidence": evidence,
			"recovery": map[string]any{
				"paused_but_resumable": true,
				"reason_floor":         minTakeoverPausedReason,
				"verb":                 "POST /api/v1/items/{id}/claim",
				"body":                 map[string]any{"force_takeover_paused": true, "reason": "<≥50 chars naming specific resurrection evidence reviewed>"},
			},
		}
		httpshared.WriteErrorDetails(w, http.StatusConflict, "state_conflict", details)
		return
	}
	agent := body.AgentName
	if agent == "" {
		agent = body.Label
	}
	threshold := staleHeartbeatThresholdSeconds()
	it, err := h.Store.ClaimTakeoverStaleHeartbeat(r.Context(), id, actor, agent, threshold)
	if writeClaimConflict(w, r, body.Label, err) {
		return
	}
	if writeClaimError(w, err) {
		return
	}
	h.logAudit(r.Context(), id, actor, "claim_takeover", map[string]any{
		"agent_name":              agent,
		"reason":                  body.Reason,
		"stale_threshold_seconds": threshold,
	})
	emitTicketEventWithAgent(r, h.Events, id, agent,
		ticketevents.EventClaimed, "in_progress", string(it.Status), nil)
	httpshared.WriteJSON(w, http.StatusOK, ClaimResponseFor(r.Context(), h.Store, it))
}

// claimTakeoverPaused handles the warp#3976 paused-but-resumable
// takeover branch. Same atomic UPDATE primitive as the warp#3938
// orphan path (ClaimTakeoverStaleHeartbeat — the row-state transition
// is identical: in_progress → in_progress under new claimer); the
// classification difference lives at the handler edge in the reason
// floor (50 vs 30), the distinct audit row (claim_takeover_paused vs
// claim_takeover), and the explicit evidence-required guard that
// refuses the verb when no paused signal fires.
func (h *Handlers) claimTakeoverPaused(w http.ResponseWriter, r *http.Request, id, actor string, body claimBody) {
	if !forceTakeoverPausedEnabled() {
		httpshared.WriteErrorDetails(w, http.StatusForbidden, "force_takeover_paused_disabled",
			map[string]any{"reason": "set WARP_FORCE_TAKEOVER_PAUSED_ENABLED=true to enable paused-but-resumable takeover (warp#3976)"})
		return
	}
	if len([]rune(body.Reason)) < minTakeoverPausedReason {
		httpshared.WriteErrorDetails(w, http.StatusBadRequest, "invalid_force_takeover_paused_reason",
			map[string]any{"reason": fmt.Sprintf("force_takeover_paused requires a reason ≥ %d chars naming the specific resurrection evidence reviewed", minTakeoverPausedReason)})
		return
	}
	agent := body.AgentName
	if agent == "" {
		agent = body.Label
	}
	threshold := staleHeartbeatThresholdSeconds()
	// Re-probe at takeover time so the audit row captures the
	// evidence the operator-supplied reason was supposed to name.
	// Best-effort: an empty / nil evidence map still proceeds to the
	// UPDATE (the operator may be acting on out-of-band evidence the
	// probe doesn't cover, e.g. branch-push — see the ticket's "Out"
	// list); the audit row records that fact so the forensics trail
	// can distinguish "evidence probe agreed" from "operator override
	// on out-of-band evidence".
	evidence := h.probePausedActivityForRefusal(r.Context(), id)
	it, err := h.Store.ClaimTakeoverStaleHeartbeat(r.Context(), id, actor, agent, threshold)
	if writeClaimConflict(w, r, body.Label, err) {
		return
	}
	if writeClaimError(w, err) {
		return
	}
	h.logAudit(r.Context(), id, actor, "claim_takeover_paused", map[string]any{
		"agent_name":              agent,
		"reason":                  body.Reason,
		"stale_threshold_seconds": threshold,
		"min_reason_floor":        minTakeoverPausedReason,
		"evidence_at_takeover":    evidence,
	})
	emitTicketEventWithAgent(r, h.Events, id, agent,
		ticketevents.EventClaimed, "in_progress", string(it.Status), nil)
	httpshared.WriteJSON(w, http.StatusOK, ClaimResponseFor(r.Context(), h.Store, it))
}

// probePausedActivityForRefusal centralises the rollout-flag + probe-
// nil-check + activity-probe call into one helper so claimTakeover and
// writeClaimConflict share one rule for "is the paused tier active?".
// Returns an empty map when the probe is unwired OR the rollout flag
// is off OR no activity fired — the legacy warp#3938 binary
// classification applies. since-cutoff uses the row's last
// heartbeat as the floor; the handler reads the row once via Store.Get
// and degrades to wall-clock minus the stale threshold when the row
// has no heartbeat at all (the truly-orphaned shape — no activity
// can post-date a heartbeat that never existed).
func (h *Handlers) probePausedActivityForRefusal(ctx context.Context, id string) map[string]string {
	if h.PausedProbe == nil || !forceTakeoverPausedEnabled() {
		return nil
	}
	it, err := h.Store.Get(ctx, id)
	if err != nil {
		return nil
	}
	since := time.Now().Add(-time.Duration(staleHeartbeatThresholdSeconds()) * time.Second)
	if it.LastHeartbeatAt != nil && it.LastHeartbeatAt.Before(since) {
		// Anchor the activity cutoff at the heartbeat itself so any
		// signal post-dating the holder's last spoken word counts as
		// resurrection evidence (matches the ticket's "recent activity
		// > heartbeat-age" Decision pin).
		since = *it.LastHeartbeatAt
	}
	claimerAgent := ""
	if it.ClaimerAgent != nil {
		claimerAgent = *it.ClaimerAgent
	}
	evidence, err := h.PausedProbe.ProbePausedActivity(ctx, id, claimerAgent, since)
	if err != nil {
		return nil
	}
	return evidence
}

type claimAgentStateMismatch struct {
	ClaimedBy            string
	CurrentTicketID      string
	CurrentTicketNumber  int
	AgentStatus          agents.Status
	AgentLastHeartbeatAt time.Time
}

// loadClaimItem returns a populated item for claim-time cross-store
// checks. resolveItemID already loads the number path; UUID requests
// need one explicit read before the senior-only and agent-state gates.
func (h *Handlers) loadClaimItem(w http.ResponseWriter, r *http.Request, id string, current items.Item) (items.Item, bool) {
	if current.ID != "" {
		return current, true
	}
	it, err := h.Store.Get(r.Context(), id)
	if errors.Is(err, items.ErrNotFound) {
		httpshared.WriteError(w, http.StatusNotFound, "not_found")
		return items.Item{}, false
	}
	if err != nil {
		if errors.Is(err, items.ErrRubricAuthorityUnavailable) {
			httpshared.WriteError(w, http.StatusServiceUnavailable, "rubric_authority_unavailable")
			return items.Item{}, false
		}
		if errors.Is(err, items.ErrSourceAuthorityUnavailable) {
			httpshared.WriteError(w, http.StatusServiceUnavailable, "source_authority_unavailable")
			return items.Item{}, false
		}
		httpshared.WriteError(w, http.StatusInternalServerError, "get_failed")
		return items.Item{}, false
	}
	return it, true
}

// claimAgentStateMismatch detects the warp#3567 proof shape: an item
// claim points at label A while the fresh warp_agents row for A says it
// is working a different current_ticket_id. The agent heartbeat must be
// fresh AND newer than the item's own claim heartbeat/claim timestamp so
// a stale registry row cannot steal a valid item lease.
func (h *Handlers) claimAgentStateMismatch(ctx context.Context, it items.Item) (claimAgentStateMismatch, bool) {
	if h.Agents == nil || it.Status != items.StatusInProgress {
		return claimAgentStateMismatch{}, false
	}
	holder := claimedByLabel(it)
	if holder == "" {
		return claimAgentStateMismatch{}, false
	}
	a, err := h.Agents.Get(ctx, holder)
	if err != nil {
		if !errors.Is(err, agents.ErrNotFound) {
			log.Printf("claim: agent-state lookup failed for %s: %v", holder, err)
		}
		return claimAgentStateMismatch{}, false
	}
	if a.CurrentTicketID == "" || a.CurrentTicketID == it.ID {
		return claimAgentStateMismatch{}, false
	}
	if !a.LastHeartbeatAt.After(time.Now().Add(-agents.StaleAfter)) {
		return claimAgentStateMismatch{}, false
	}
	var itemClaimFreshness time.Time
	if it.LastHeartbeatAt != nil {
		itemClaimFreshness = *it.LastHeartbeatAt
	} else if it.ClaimedAt != nil {
		itemClaimFreshness = *it.ClaimedAt
	}
	if !itemClaimFreshness.IsZero() && !a.LastHeartbeatAt.After(itemClaimFreshness) {
		return claimAgentStateMismatch{}, false
	}
	return claimAgentStateMismatch{
		ClaimedBy:            holder,
		CurrentTicketID:      a.CurrentTicketID,
		CurrentTicketNumber:  a.CurrentTicketNumber,
		AgentStatus:          a.Status,
		AgentLastHeartbeatAt: a.LastHeartbeatAt,
	}, true
}

// gateSeniorOnlyClaim preserves the warp#3236 agent-scope senior-only
// refusal, with one narrow exception: an audited force recovery may pass
// when the current holder is provably working another ticket according
// to the fresh agent registry row (warp#3567). The actual transfer is
// still performed later by an atomic store update that rechecks the
// mismatch against warp_agents.
func (h *Handlers) gateSeniorOnlyClaim(
	w http.ResponseWriter,
	r *http.Request,
	current items.Item,
	body claimBody,
	hasMismatch bool,
) bool {
	callerID, _ := auth.FromContext(r.Context())
	if callerID.Scope != auth.ScopeAgent || !isSeniorOnly(current) {
		return false
	}
	if body.Force && hasMismatch {
		if len([]rune(body.Reason)) < minForceReasonLen {
			httpshared.WriteErrorDetails(w, http.StatusBadRequest, "invalid_force_reason",
				map[string]any{"min_length": minForceReasonLen})
			return true
		}
		return false
	}
	httpshared.WriteError(w, http.StatusForbidden,
		"senior_only: item carries manual-only/needs-senior-agent/tier:critical tag or kind=epic; fleet supervisors cannot claim — operator/senior pickup only (warp#3236)")
	return true
}

// recoverAgentStateMismatchClaim applies the warp#3567 force-recovery
// path. The handler's read is only used to decide whether recovery is
// worth attempting; Store.ClaimFromAgentMismatch atomically rechecks the
// same mismatch against warp_agents before it rewrites the item claim.
func (h *Handlers) recoverAgentStateMismatchClaim(
	w http.ResponseWriter,
	r *http.Request,
	current items.Item,
	mismatch claimAgentStateMismatch,
	hasMismatch bool,
	body claimBody,
	actor string,
	claimActor string,
) bool {
	if !body.Force || !hasMismatch {
		return false
	}
	if len([]rune(body.Reason)) < minForceReasonLen {
		httpshared.WriteErrorDetails(w, http.StatusBadRequest, "invalid_force_reason",
			map[string]any{"min_length": minForceReasonLen})
		return true
	}
	agent := body.AgentName
	if agent == "" {
		agent = body.Label
	}
	it, err := h.Store.ClaimFromAgentMismatch(
		r.Context(),
		current.ID,
		claimActor,
		agent,
		mismatch.ClaimedBy,
		mismatch.CurrentTicketID,
		time.Now().Add(-agents.StaleAfter),
		body.AutoReleaseOnSilenceMinutes,
	)
	if writeDependsOnError(w, err) {
		var failure *items.DependsOnFailure
		if errors.As(err, &failure) && failure != nil {
			h.Store.SetClaimRefusal(r.Context(), current.ID, string(failure.Reason), agent)
		}
		return true
	}
	if writeClaimConflict(w, r, body.Label, err) {
		return true
	}
	if writeClaimError(w, err) {
		return true
	}
	h.logAudit(r.Context(), current.ID, actor, "claim_force_agent_mismatch_recovery",
		claimAgentMismatchAuditDetails(agent, body, mismatch))
	emitTicketEventWithAgent(r, h.Events, current.ID, agent,
		ticketevents.EventClaimed, "in_progress", string(it.Status), map[string]any{
			"recovery":              "live_agent_current_ticket_mismatch",
			"prior_claimed_by":      mismatch.ClaimedBy,
			"prior_current_ticket":  mismatch.CurrentTicketID,
			"force_recovery_reason": body.Reason,
		})
	httpshared.WriteJSON(w, http.StatusOK, ClaimResponseFor(r.Context(), h.Store, it))
	return true
}

func claimAgentMismatchAuditDetails(agent string, body claimBody, mismatch claimAgentStateMismatch) map[string]any {
	out := map[string]any{
		"force":                              true,
		"reason":                             body.Reason,
		"recovery":                           "live_agent_current_ticket_mismatch",
		"prior_claimed_by":                   mismatch.ClaimedBy,
		"prior_claimed_by_current_ticket_id": mismatch.CurrentTicketID,
		"prior_claimed_by_agent_status":      string(mismatch.AgentStatus),
		"prior_claimed_by_last_heartbeat_at": mismatch.AgentLastHeartbeatAt,
	}
	if agent != "" {
		out["agent_name"] = agent
	}
	if body.AutoReleaseOnSilenceMinutes != nil {
		out["auto_release_on_silence_minutes"] = *body.AutoReleaseOnSilenceMinutes
	}
	if mismatch.CurrentTicketNumber != 0 {
		out["prior_claimed_by_current_ticket_number"] = mismatch.CurrentTicketNumber
	}
	return out
}

// ClaimResponse is the wire shape of POST /claim's success body
// (warp#301 + warp#1170). The bare items.Item fields stay top-level —
// every existing consumer (contract tests reading `it["status"]`, the
// warp-claim CLI decoding into items.Item) sees the same shape it
// always did. Two additive fields ride alongside:
//
//   - parent_chain (warp#301): ancestor walk nearest-first so an agent
//     sees "what is this part of" without a follow-up GET. Empty
//     slice (not null) for orphans — pinned by
//     TestClaimResponseParentChainEmptyForOrphan.
//   - context_pack (warp#1170): structured references to the area
//     README, theme feature doc, AGENT_GUIDE, and repo CLAUDE.md the
//     claiming agent should ingest. Always non-null even when every
//     sub-field is null, so a typed client can range over it
//     unconditionally.
//
// Custom MarshalJSON (rather than struct embedding) is load-bearing:
// items.Item carries its own MarshalJSON for the computed is_stale
// field, and an embedded type with a Marshaler implementation does
// NOT field-promote on the encoder side — it would land as a nested
// object instead of flat fields. We marshal the item via its own
// codec, decode into a map, splice the additive keys in, and
// re-marshal.
type ClaimResponse struct {
	item        items.Item
	parentChain []items.Item
	contextPack ContextPack
	epicContext *epicContext
}

// epicContext is the claim-time child-ticket context surface (warp#3240).
// It is present only when the claimed item has a parent_id. The parent
// block gives the epic goal without forcing the worker to fetch/parse a
// second row; siblings show prior and planned work in sequence.
type epicContext struct {
	Parent   epicContextParent    `json:"parent"`
	Siblings []epicContextSibling `json:"siblings"`
}

type epicContextParent struct {
	ID                  string `json:"id"`
	Number              int    `json:"number"`
	Title               string `json:"title"`
	Description         string `json:"description"`
	AcceptanceExtracted string `json:"acceptance_extracted"`
}

type epicContextSibling struct {
	ID                  string       `json:"id"`
	Number              int          `json:"number"`
	Title               string       `json:"title"`
	ChildOrder          int          `json:"child_order"`
	Status              items.Status `json:"status"`
	PRURLIfDone         string       `json:"pr_url_if_done,omitempty"`
	SummaryOfWorkIfDone string       `json:"summary_of_work_if_done,omitempty"`
}

// MarshalJSON merges the bare item's wire shape with parent_chain and
// context_pack at the top level. The item's MarshalJSON is invoked
// first so any future fields it gains (or computed projections like
// is_stale) flow through unchanged; we only own the additive keys.
func (c ClaimResponse) MarshalJSON() ([]byte, error) {
	itemBytes, err := json.Marshal(c.item)
	if err != nil {
		return nil, fmt.Errorf("marshal claim item: %w", err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(itemBytes, &fields); err != nil {
		return nil, fmt.Errorf("decode claim item to map: %w", err)
	}
	chainBytes, err := json.Marshal(c.parentChain)
	if err != nil {
		return nil, fmt.Errorf("marshal parent_chain: %w", err)
	}
	fields["parent_chain"] = chainBytes
	packBytes, err := json.Marshal(c.contextPack)
	if err != nil {
		return nil, fmt.Errorf("marshal context_pack: %w", err)
	}
	fields["context_pack"] = packBytes
	if c.epicContext != nil {
		epicBytes, err := json.Marshal(c.epicContext)
		if err != nil {
			return nil, fmt.Errorf("marshal epic_context: %w", err)
		}
		fields["epic_context"] = epicBytes
	}
	return json.Marshal(fields)
}

// ClaimResponseFor builds the claim wire shape for a freshly-claimed
// item, populating parent_chain via the same walker the briefing
// envelope uses and context_pack via the pure DeriveContextPack
// helper. Walker errors degrade to an empty chain rather than
// failing the verb: the claim has already committed by the time we
// get here, and a failed-but-best-effort context surface is better
// than a 500 that hides a successful state change.
func ClaimResponseFor(ctx context.Context, store contracts.ClaimStore, it items.Item) ClaimResponse {
	chain, err := walkParentChain(ctx, store, it)
	if err != nil || chain == nil {
		chain = []items.Item{}
	}
	epicContext := deriveEpicContext(ctx, store, it)
	return ClaimResponse{
		item:        it,
		parentChain: chain,
		contextPack: DeriveContextPack(it),
		epicContext: epicContext,
	}
}

func deriveEpicContext(ctx context.Context, store contracts.ClaimStore, it items.Item) *epicContext {
	if it.ParentID == nil || strings.TrimSpace(*it.ParentID) == "" {
		return nil
	}
	parent, err := store.Get(ctx, *it.ParentID)
	if err != nil {
		return nil
	}
	siblings, err := store.Children(ctx, parent.ID)
	if err != nil {
		return nil
	}
	sort.SliceStable(siblings, func(i, j int) bool {
		if siblings[i].Number != siblings[j].Number {
			return siblings[i].Number < siblings[j].Number
		}
		return siblings[i].ID < siblings[j].ID
	})

	out := &epicContext{
		Parent: epicContextParent{
			ID:                  parent.ID,
			Number:              parent.Number,
			Title:               parent.Title,
			Description:         parent.Description,
			AcceptanceExtracted: epicAcceptanceText(parent.Description),
		},
		Siblings: make([]epicContextSibling, 0, len(siblings)),
	}
	for idx, sibling := range siblings {
		row := epicContextSibling{
			ID:         sibling.ID,
			Number:     sibling.Number,
			Title:      sibling.Title,
			ChildOrder: idx + 1,
			Status:     sibling.Status,
		}
		if sibling.Status == items.StatusDone {
			if sibling.PRURL != nil {
				row.PRURLIfDone = *sibling.PRURL
			}
			row.SummaryOfWorkIfDone = doneSiblingSummary(sibling)
		}
		out.Siblings = append(out.Siblings, row)
	}
	return out
}

func epicAcceptanceText(description string) string {
	if acceptance := strings.TrimSpace(items.ExtractAcceptanceSectionText(description)); acceptance != "" {
		return acceptance
	}
	return strings.TrimSpace(description)
}

func doneSiblingSummary(sibling items.Item) string {
	if sibling.Resolution != nil && strings.TrimSpace(*sibling.Resolution) != "" {
		return strings.TrimSpace(*sibling.Resolution)
	}
	return strings.TrimSpace(sibling.Title)
}

// claimBody is the v2 request shape for /claim. Extends agentBody with
// the warp#1635 / EPIC warp#1568 (EFF-8 Phase 2) optional per-claim
// silence threshold. omitempty on both fields keeps the wire shape
// backwards-compatible: legacy callers that POST an empty body or only
// `agent_name` round-trip through Decode-with-EOF → empty pointer →
// ClaimAsWithSilence's nil-passthrough → legacy ClaimAs behaviour.
type claimBody struct {
	ClaimedPaths                json.RawMessage `json:"claimed_paths,omitempty"`
	declaredPaths               items.ClaimedPaths
	pathsError                  error
	AgentName                   string `json:"agent_name,omitempty"`
	AutoReleaseOnSilenceMinutes *int   `json:"auto_release_on_silence_minutes,omitempty"`
	// DevtoolsRev (warp#17595) is the OPTIONAL runtime revision the
	// claiming worker reports — its own `git rev-parse --short HEAD`.
	// Absent is the old-worker path and must stay valid forever: the
	// board renders "unknown" rather than the claim being rejected.
	DevtoolsRev string `json:"devtools_rev,omitempty"`
	// Force is the L5 verifier bypass (warp#2421). When true + a Reason
	// of ≥ 20 chars is supplied, the claim handler writes a
	// ClaimOverrideWriter row and proceeds even if the verifier returned
	// a Refusal. Default false keeps the verifier authoritative.
	Force bool `json:"force,omitempty"`
	// ForceTakeover is the warp#3938 orphan-lease takeover. When true +
	// a Reason of ≥ 30 chars, the handler takes over a row held by
	// another actor IFF that row's lease heartbeat is older than the
	// stale threshold (WARP_STALE_HEARTBEAT_THRESHOLD_SECONDS, default
	// 300). A fresh heartbeat refuses the takeover so a live parallel
	// agent is never kicked. Gated behind WARP_FORCE_TAKEOVER_ENABLED
	// for phased rollout. Distinct from Force (the L5 verifier bypass):
	// ForceTakeover is a liveness-gated lease reassignment, not a
	// verifier override.
	ForceTakeover bool `json:"force_takeover,omitempty"`
	// ForceTakeoverPaused is the warp#3976 paused-but-resumable
	// takeover. When true + a Reason of ≥ 50 chars, the handler takes
	// over a row classified as paused-but-resumable (stale heartbeat
	// AND server-side activity evidence). Distinct from ForceTakeover
	// (the warp#3938 orphan path): the longer reason floor names the
	// specific resurrection evidence the operator reviewed before
	// kicking a possibly-live agent. Gated behind
	// WARP_FORCE_TAKEOVER_PAUSED_ENABLED for phased rollout — flip
	// back to disable the entire third tier without redeploying.
	ForceTakeoverPaused bool `json:"force_takeover_paused,omitempty"`
	// ForceTakeoverBootstrapOrphan is the warp#4205 tier-4 takeover.
	// When true + Reason ≥ 40 chars + ObservedOwnerPIDAlive=false +
	// the server-side branch-state re-probe still proves bootstrap-
	// only, the handler reassigns the claim AND deletes the orphan
	// branch (which carries zero files of work — safe to drop). Gated
	// behind WARP_FORCE_TAKEOVER_BOOTSTRAP_ORPHAN_ENABLED for phased
	// rollout. Distinct from ForceTakeover: the warp#3938 path gates
	// on heartbeat staleness; this one gates on branch state +
	// caller-asserted owner-PID death.
	ForceTakeoverBootstrapOrphan bool `json:"force_takeover_bootstrap_orphan,omitempty"`
	// ObservedOwnerPIDAlive is the caller's local `kill -0 <pid>`
	// verdict against the owner-PID parsed from claimer_agent
	// (`claude-<pid>-<ctime>`). The warp server cannot probe remote
	// PIDs, so the bootstrap-orphan path takes the caller's verdict
	// as ground truth. Audit-logged so an erroneous-true verdict that
	// kicks a live agent leaves the operator-recoverable forensics
	// trail. *bool rather than bool so the wire shape distinguishes
	// "field omitted" (legacy / non-bootstrap-orphan path) from
	// "explicitly probed alive" (which the handler also refuses,
	// even though the takeover is gated on dead).
	ObservedOwnerPIDAlive *bool `json:"observed_owner_pid_alive,omitempty"`
	// Reason is the operator-supplied bypass justification. ≥ 20 chars
	// required when Force is true (≥ 30 when ForceTakeover is true, ≥
	// 50 when ForceTakeoverPaused is true); the handler returns 400
	// `invalid_force_reason` / `invalid_force_takeover_reason` /
	// `invalid_force_takeover_paused_reason` otherwise so the operator
	// can't issue a silent bypass.
	Reason string `json:"reason,omitempty"`
	// AllowMismatchedSiblingRef is the audited bypass for the
	// force_claim_sibling_mismatch refusal (warp#2827). When the
	// operator's `Reason` cites a `warp#NNN` that doesn't match the
	// matcher's current actual sibling, the handler refuses with a
	// new 409 unless this field is non-empty AND ≥ 30 runes (per
	// claimverify.MinAllowMismatchedReasonLen). Use only when the
	// reason genuinely references a different valid ticket — typically
	// the EPIC parent or a structural-fix ticket. Logged to
	// `~/.gyrum/findings/findings.jsonl` with
	// `kind: force-claim-mismatch-bypass`.
	AllowMismatchedSiblingRef string `json:"allow_mismatched_sibling_ref,omitempty"`
	// Label has three uses, by decreasing privilege:
	//
	//   - admin-scope force-claim ownership-transfer (warp#3028): when
	//     Force=true AND admin scope AND Label is non-empty, the handler
	//     swaps `claimed_by` to this value so an operator can recover a
	//     ghost-claim state (warp#3011) by re-assigning the row to the
	//     correct fleet supervisor. Non-admin scopes that send the field
	//     with Force=true get 403. Appended to
	//     ~/.gyrum/claim-overrides.log with
	//     kind="force-claim-label-override" so the audit trail captures
	//     `from` (previous claimed_by) and `to` (this value).
	//
	//   - reservation-honor (warp#3076): when the row carries a
	//     non-NULL `reserved_for`, the request's effective claim label
	//     for the reservation check is body.Label (when supplied), not
	//     the auth-token's coarser identity — lets a shared-host token
	//     claim a per-supervisor reservation.
	//
	//   - per-supervisor claim identity (warp#3198): when AgentName is
	//     empty, the handler promotes Label into the agent_name slot
	//     so the row's `claimer_agent` distinguishes two supervisors
	//     sharing one WARP_TOKEN. Without this, the second supervisor's
	//     claim against an in-progress row rode the warp#405 idempotent
	//     extend and silently double-claimed. AgentName still wins when
	//     both are set — interactive Claude sessions keep their
	//     CLAUDE_SESSION_ID-derived identity.
	Label string `json:"label,omitempty"`
}

// readClaimBody decodes the optional /claim request body into a
// claimBody. Same lenient-decode contract as ReadAgentName: an empty
// or malformed body returns the zero-value struct so the caller falls
// through to legacy "no agent identity, no silence opt-in" behaviour.
// AgentName is whitespace-trimmed server-side per the warp #1163
// contract; the silence-minutes pointer rides through unchanged so
// the handler edge can apply the > 0 guard with structured 400 on
// failure.
func readClaimBody(r *http.Request) claimBody {
	var body claimBody
	if r.Body == nil {
		return body
	}
	var captured bytes.Buffer
	decodeErr := json.NewDecoder(io.TeeReader(r.Body, &captured)).Decode(&body)
	if decodeErr != nil && claimBodyHasPathsKey(captured.Bytes()) {
		body.pathsError = decodeErr
	}
	body.AgentName = strings.TrimSpace(body.AgentName)
	body.Label = strings.TrimSpace(body.Label)
	return body
}

// claimBodyHasPathsKey follows the decoder's top-level field semantics. Values
// and nested keys never declare intent. A syntax failure keeps the previous
// conservative literal guard when the rest of the object cannot be parsed.
func claimBodyHasPathsKey(data []byte) bool {
	decoder := json.NewDecoder(bytes.NewReader(data))
	token, err := decoder.Token()
	uncertain := func() bool { return bytes.Contains(data, []byte(`"claimed_paths"`)) }
	if err != nil {
		return uncertain()
	}
	if token != json.Delim('{') {
		return false
	}
	for decoder.More() {
		token, err = decoder.Token()
		if err != nil {
			return uncertain()
		}
		name, ok := token.(string)
		if !ok {
			return uncertain()
		}
		if strings.EqualFold(name, "claimed_paths") {
			return true
		}
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return uncertain()
		}
	}
	_, err = decoder.Token()
	return err != nil && uncertain()
}

// claimAuditDetails returns the structured audit-log payload for a
// /claim call, capturing both the per-agent identity (warp #1163)
// and the optional EFF-8 Phase 2 silence threshold so an operator
// reading the timeline can see WHICH path the agent took. Returns
// untyped-nil for the all-default legacy path (no agent, no silence
// opt-in) so the audit-row JSON stays empty rather than `{}` —
// matches agentAuditDetails's wire shape.
func claimAuditDetails(agent string, silenceMinutes *int) any {
	if agent == "" && silenceMinutes == nil {
		return nil
	}
	out := map[string]any{}
	if agent != "" {
		out["agent_name"] = agent
	}
	if silenceMinutes != nil {
		out["auto_release_on_silence_minutes"] = *silenceMinutes
	}
	return out
}

// agentBody is the additive request shape for the claim-lifecycle
// endpoints that admit a per-agent identity (warp #1163). Both /claim
// and /heartbeat decode the same body shape — the CLI wrappers (in
// gyrum-labs/devtools) compose `agent_name` from
// $GYRUM_AGENT_NAME / $WARP_AGENT_ID / $CLAUDE_SESSION_ID /
// hostname-pid fallback per the ticket's precedence rules and POST
// it on every claim + heartbeat.
//
// `omitempty` on the JSON tag keeps the wire shape backwards-
// compatible: legacy callers that POST an empty body (the pre-warp
// #1163 behaviour for /claim) round-trip through Decode-with-EOF
// → empty struct → nullableAgent at the store layer → SQL NULL.
type agentBody struct {
	AgentName string `json:"agent_name,omitempty"`
}

// ReadAgentName extracts the optional `agent_name` field from the
// request body. Decode errors and missing bodies both yield empty
// string — the field is purely additive and an absent value must
// not gate the legacy /claim and /heartbeat paths. Body bytes are
// decoded once into a tolerant shape (no strict-decode that would
// reject extra unknown fields) so a future protocol extension does
// not retroactively break this handler.
func ReadAgentName(r *http.Request) string {
	if r.Body == nil {
		return ""
	}
	var body agentBody
	// Decode is best-effort — an empty / malformed body falls through
	// to the legacy "no agent identity" path. This matches the
	// existing lenient body handling on /complete and /unblock.
	_ = json.NewDecoder(r.Body).Decode(&body)
	return strings.TrimSpace(body.AgentName)
}

// heartbeatBody is the v2-aware request shape for /heartbeat. Extends
// agentBody with the activity-gated fields from warp #1425 / ADR-138.
//
// The `schema_version` field is the load-bearing flag: the server
// only updates last_activity_at when it reads `schema_version: 2`,
// regardless of whether `activity` is present or well-formed. This
// keeps the protocol forward-compatible — a future CLI that ships
// richer activity kinds than the server currently knows about still
// updates the timestamp; the server doesn't need to lock-step its
// schema knowledge to the CLI's.
//
// `activity` is opaque metadata in Phase 1b. Phase 4 / H4.2 (the
// auto-release sweep) is the eventual consumer that may want to
// surface the kind / ref on the dashboard for diagnostic context;
// until then, the field is ignored beyond the JSON-decode pass. A
// malformed payload (e.g. `activity` is a string instead of an
// object) round-trips cleanly because `json.RawMessage` swallows the
// shape — it just records the raw bytes for the future consumer.
type heartbeatBody struct {
	AgentName     string          `json:"agent_name,omitempty"`
	SchemaVersion int             `json:"schema_version,omitempty"`
	Activity      json.RawMessage `json:"activity,omitempty"`
	// Usage (warp#12457) is the optional telemetry object
	// {stage, tokens:{in,out,cached}, wall_s} a working session may
	// attach. RawMessage keeps the decode lenient: a malformed object
	// (wrong-typed, missing keys) round-trips through the body decode
	// and is dropped by edge validation at record time — it NEVER
	// rejects the heartbeat (fail-open is the ticket's contract).
	Usage json.RawMessage `json:"usage,omitempty"`
	// Liveness (warp#12459) is the optional caller-liveness object
	// {pid, token} a claiming session may attach: the holder's PID
	// plus a cheap caller-defined progress token, persisted per beat
	// so a wedged-but-heartbeating claim is detectable. Same lenient
	// RawMessage + fail-open contract as Usage — a malformed object
	// is dropped with a liveness_rejected audit breadcrumb, and a
	// missing one reads as unknown liveness; neither gates the lease
	// extension.
	Liveness json.RawMessage `json:"liveness,omitempty"`
	// DevtoolsRev (warp#17595) is the OPTIONAL runtime revision the
	// heartbeating worker reports. Same lenient contract as the fields
	// above: absent or unusable means unknown, never a rejected beat.
	DevtoolsRev string `json:"devtools_rev,omitempty"`
}

// readHeartbeatBody decodes the /heartbeat request body into a
// heartbeatBody. Same lenient-decode contract as ReadAgentName: an
// empty / malformed body returns the zero-value struct so the
// caller falls through to v1 behaviour. Used only by the heartbeat
// handler — /claim continues to use ReadAgentName for its narrower
// shape (claim doesn't need the schema_version + activity fields).
func readHeartbeatBody(r *http.Request) heartbeatBody {
	var body heartbeatBody
	if r.Body == nil {
		return body
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	body.AgentName = strings.TrimSpace(body.AgentName)
	return body
}

// agentAuditDetails returns the structured audit-log payload for a
// claim / heartbeat call, capturing the per-agent identity when one
// was supplied. Returns untyped-nil for the legacy "no agent" path
// so the audit-row JSON stays empty rather than `{"agent_name":""}`
// — keeps existing log-tail tooling that scans for the literal
// `null` details column working unchanged.
//
// The `any`-typed return (rather than `map[string]any`) is
// load-bearing: a typed-nil map passed through `any` becomes a
// non-nil interface, which the audit writer would marshal as `{}`
// instead of `null`. Returning untyped nil keeps the wire shape
// honest. Verified by TestClaim_NoAgentName_StoresNull.
func agentAuditDetails(agent string) any {
	if agent == "" {
		return nil
	}
	return map[string]any{"agent_name": agent}
}

// writeClaimConflict translates an items.ClaimConflict carried inside
// an ErrConflict wrap into a structured 409 body. Returns true when
// the error matched (and a response was written) so the caller stops
// processing. Bare ErrConflict (no structured payload — the
// reserved_for / blocked_by precondition fails) falls through to
// writeClaimError's flat state_conflict 409, keeping the generic
// shape stable for existing tests / clients that assert the bare
// code string. Mirrors writeHeartbeatConflict (warp #388).
func writeClaimConflict(w http.ResponseWriter, r *http.Request, bodyLabel string, err error) bool {
	_, details, ok := buildClaimConflictDetails(err)
	if !ok {
		return false
	}
	augmentIdentityDetails(r, bodyLabel, details)
	httpshared.WriteErrorDetails(w, http.StatusConflict, "state_conflict", details)
	return true
}

func augmentIdentityDetails(r *http.Request, bodyLabel string, details map[string]any) {
	reason, _ := details["reason"].(string)
	switch reason {
	case "reserved_for_other_label", "wrong_holder_label", "wrong_agent", "reserved_for_other_session":
		caller := callerLabel(r)
		details["caller_label"] = caller
		if bodyLabel != "" {
			details["effective_label"] = bodyLabel
		}
	}
}

// buildClaimConflictDetails extracts the items.ClaimConflict + builds
// the 409 details map without writing the response. Hoisted so callers
// that want to augment the details (warp#3976 paused-but-resumable
// post-processing, warp#4205 bootstrap-orphan post-processing) can
// mutate the map before the write. Returns (nil, nil, false) for
// non-ClaimConflict errors so the caller falls through to the legacy
// writeClaimError path.
func buildClaimConflictDetails(err error) (*items.ClaimConflict, map[string]any, bool) {
	if err == nil {
		return nil, nil, false
	}
	var conflict *items.ClaimConflict
	if !errors.As(err, &conflict) || conflict == nil {
		return nil, nil, false
	}
	details := map[string]any{
		"reason": string(conflict.Reason),
	}
	if conflict.Reason == items.ClaimConflictSourcePrerequisiteUnsatisfied {
		details["source_prerequisites"] = conflict.SourcePrerequisites
	}
	if conflict.CurrentlyHeldBy != "" {
		details["currently_held_by"] = conflict.CurrentlyHeldBy
	}
	// warp#3264 — wrong_holder_label carries the row's claimer_agent
	// alongside claimed_by so the loser can distinguish a label
	// mismatch (this reason) from a hostname/token mismatch
	// (wrong_holder). The field is emitted even when empty so a client
	// switching on the wire shape sees a stable "row had no label"
	// signal for the orphan-rescue refusal — the operator-felt pre-fix
	// shape where claimer_agent was NULL.
	if conflict.Reason == items.ClaimConflictWrongHolderLabel {
		details["currently_held_label"] = conflict.CurrentlyHeldLabel
	}
	// warp#4275 — session-granular reservation refusal. Name the holding
	// session + the remaining window so the loser (a sibling session under
	// the same coarse label) can wait the window out rather than thrash.
	// Distinct details from the label-level reserved_for_other_label so the
	// CLI can render "claimable in Ns" instead of "claimable only by label
	// X".
	if conflict.Reason == items.ClaimConflictReservedForOtherSession {
		details["reserved_for_session"] = conflict.ReservedForSession
		details["lapses_in_seconds"] = conflict.LapsesInSeconds
	}
	// warp#5783 — per-epic WIP-cap refusal. Name WHICH epic is full, its
	// cap, and the in_progress siblings holding the slots so the loser
	// sees exactly what to wait on (a completing sibling frees a slot).
	// Rich-error shape sister to epic #273's depends_on detail; a flat
	// 409 would be useless for diagnosing why the claim was refused.
	if conflict.Reason == items.ClaimConflictEpicWipCap {
		details["wip_cap_parent"] = conflict.WipCapParent
		details["wip_cap"] = conflict.WipCap
		// Always emit the slice (never nil) so a client switching on the
		// wire shape sees a stable array even when the sibling-list read
		// transiently failed — the cap + parent still name the blocker.
		siblings := conflict.WipInProgressSiblings
		if siblings == nil {
			siblings = []int{}
		}
		details["wip_in_progress_siblings"] = siblings
	}
	if conflict.ExpiresAt != nil {
		details["expires_at"] = conflict.ExpiresAt
	}
	// warp#3938 — surface lease-heartbeat liveness so the loser can tell
	// a live parallel agent from a likely-orphan lease. When the held
	// heartbeat is older than the stale threshold AND the takeover verb
	// is enabled, attach a `recovery` block naming the force-takeover
	// path; a fresh heartbeat omits it so the caller falls back to the
	// cooperative wait-for-expiry protocol. The TakeoverRefusedFresh
	// reason (a takeover attempt against a live row) never gets a
	// recovery hint — there is nothing to recover, the holder is alive.
	if conflict.LastHeartbeatAt != nil {
		details["last_heartbeat_at"] = conflict.LastHeartbeatAt
		ageSeconds := int(time.Since(*conflict.LastHeartbeatAt).Seconds())
		details["heartbeat_age_seconds"] = ageSeconds
		threshold := staleHeartbeatThresholdSeconds()
		stale := ageSeconds >= threshold
		if stale && conflict.Reason != items.ClaimConflictTakeoverRefusedFresh {
			recovery := map[string]any{
				"stale_heartbeat": true,
				"verb":            "POST /api/v1/items/{id}/claim",
				"body":            map[string]any{"force_takeover": true, "reason": "<≥30 chars naming the staleness evidence reviewed>"},
			}
			if !forceTakeoverEnabled() {
				recovery["note"] = "force-takeover is disabled on this deploy (WARP_FORCE_TAKEOVER_ENABLED unset); wait for lease expiry or ask an operator"
			}
			details["recovery"] = recovery
		}
	}
	return conflict, details, true
}

// writeClaimConflictWithPausedProbe is the warp#3976 sibling of
// writeClaimConflict for the plain-claim path: it runs the same
// 409-building logic, then post-processes the recovery block when the
// PausedActivityEvidenceProbe fires. Replaces the orphan-takeover
// recovery hint with a paused-but-resumable hint (stronger reason
// floor + evidence map) so the caller switches verbs cooperatively
// rather than racing the resurrection. Returns true when a response
// was written so the caller stops processing.
//
// warp#4205 composition: when paused-but-resumable did NOT fire (the
// holder is genuinely silent, not paused), the tier-4 bootstrap-orphan
// augmenter gets a turn — adds bootstrap_orphan_candidate keys to the
// recovery map iff the row's claimer_agent parses to an owner-PID AND
// the canonical feat/warp-<N> branch carries only the bootstrap commit.
// The two recoveries are mutually exclusive by design: paused says
// "wait or ping the holder"; bootstrap-orphan says "the holder is dead,
// take over and delete the orphan branch". Paused wins when both fire.
//
// The two-step shape (build → augment → write) is load-bearing: the
// existing writeClaimConflict is called from THREE handler paths
// (plain claim, claimTakeover, recoverAgentStateMismatchClaim) and
// only the plain path wants paused-augmentation; the other two have
// their own verb-specific 409 shapes. Sharing buildClaimConflictDetails
// keeps the wire shape identical for non-paused callers while letting
// the plain path branch on probe output.
func (h *Handlers) writeClaimConflictWithPausedProbe(w http.ResponseWriter, r *http.Request, id string, bodyLabel string, err error) bool {
	_, details, ok := buildClaimConflictDetails(err)
	if !ok {
		return false
	}
	pausedReplaced := false
	if recovery, hasRecovery := details["recovery"].(map[string]any); hasRecovery {
		if evidence := h.probePausedActivityForRefusal(r.Context(), id); len(evidence) > 0 {
			// Replace the orphan-takeover hint with the paused-but-
			// resumable hint. The wire-stable contract: a loser whose
			// recovery block has `paused_but_resumable=true` must NOT
			// call --force-takeover (warp#3938) — that verb refuses
			// against paused conflicts with reason
			// takeover_refused_paused_but_resumable. The CLI consumer
			// switches on this key to surface the cooperative-wait
			// guidance the ticket's Sample output artifact pins.
			details["recovery"] = map[string]any{
				"paused_but_resumable": true,
				"evidence":             evidence,
				"reason_floor":         minTakeoverPausedReason,
				"verb":                 "POST /api/v1/items/{id}/claim",
				"body":                 map[string]any{"force_takeover_paused": true, "reason": "<≥50 chars naming specific resurrection evidence reviewed>"},
				"cooperative":          "wait or ping the holder; they may resume",
			}
			_ = recovery // explicit drop of the orphan-hint for clarity
			pausedReplaced = true
		}
	}
	if !pausedReplaced {
		augmentBootstrapOrphanRecovery(r.Context(), details, err, h.BootstrapOrphan, h.currentForBootstrapOrphan(r.Context(), id))
	}
	// warp#12459 — on the FRESH-heartbeat arm (where the loser is
	// otherwise just told "holder alive, wait"), flag the holder's
	// wedged-vs-working verdict from the persisted liveness evidence.
	h.augmentHolderLiveness(r.Context(), id, details, err)
	augmentIdentityDetails(r, bodyLabel, details)
	httpshared.WriteErrorDetails(w, http.StatusConflict, "state_conflict", details)
	return true
}

// currentForBootstrapOrphan re-loads the item for the bootstrap-orphan
// recovery hint. The hint needs Repo + Number (for the gh-API probe)
// and ClaimerAgent (for ParseOwnerPID). Returns the zero item.Item on
// any error so the hint silently degrades — the legacy 409 still goes
// out unchanged.
func (h *Handlers) currentForBootstrapOrphan(ctx context.Context, id string) items.Item {
	if h == nil || h.Store == nil {
		return items.Item{}
	}
	it, err := h.Store.Get(ctx, id)
	if err != nil {
		return items.Item{}
	}
	return it
}

// augmentHolderLiveness is the warp#12459 claim-conflict augment. When
// a claim is refused against a row whose lease heartbeat is FRESH, the
// loser's only signal used to be "holder is alive, wait cooperatively"
// — the warp#12378 gap, where a wedged-but-heartbeating holder was
// indistinguishable from a working one. When the LivenessReader is
// wired, the holder's recent evidence stream is evaluated and
// `holder_liveness` rides the 409 details: "wedged" (plus the
// stagnation evidence and the warp#12440 handoff note) makes the claim
// a detectable handoff candidate; "healthy" tells the loser the holder
// is verifiably advancing. An empty stream (legacy CLI, no evidence)
// leaves details unchanged — missing evidence is unknown, never
// auto-fatal, and the pre-warp#12459 wire shape stays byte-identical.
//
// Only the FRESH arm is augmented: a stale heartbeat already routes
// through the warp#3938 orphan-takeover recovery block, the stronger
// signal. A nil reader or any read error silently degrades to the
// legacy wire shape — a liveness-read failure must never gate or
// alter the 409 itself.
func (h *Handlers) augmentHolderLiveness(ctx context.Context, id string, details map[string]any, err error) {
	if h.LivenessReader == nil {
		return
	}
	conflict, _, ok := buildClaimConflictDetails(err)
	if !ok || conflict == nil || conflict.LastHeartbeatAt == nil {
		return
	}
	if age := time.Since(*conflict.LastHeartbeatAt); age >= time.Duration(staleHeartbeatThresholdSeconds())*time.Second {
		return
	}
	points, qErr := h.LivenessReader.RecentLiveness(ctx, id, items.ClaimLivenessLimit)
	if qErr != nil {
		log.Printf("holder liveness read on claim conflict: item=%s: %v", id, qErr)
		return
	}
	switch verdict := items.EvaluateClaimLiveness(points, items.DefaultClaimLivenessConfig()); verdict {
	case items.ClaimLivenessWedged:
		beats, span := items.TrailingStagnantRun(points)
		details["holder_liveness"] = string(verdict)
		details["holder_liveness_evidence"] = map[string]any{
			"stagnant_beats":        beats,
			"stagnant_span_seconds": int(span.Seconds()),
			"handoff":               "force-takeover (warp#12440) — gated by WARP_FORCE_TAKEOVER_ENABLED on this deploy; detection only, no automatic kill",
		}
	case items.ClaimLivenessHealthy:
		details["holder_liveness"] = string(verdict)
	}
}

// augmentBootstrapOrphanRecovery is the warp#4205 helper that augments
// `details` in-place with bootstrap_orphan_candidate + parsed_owner_pid
// + branch_state when the held row's claimer_agent parses to an owner-
// PID AND the gh-API probe shows the canonical branch carries only
// the bootstrap commit. The CLI then probes the owner-PID locally
// (host-only) and decides whether to invoke
// --force-takeover-bootstrap-orphan.
//
// `gh` nil OR `current.Repo`/`current.Number` empty OR claimer_agent
// without a parseable PID silently leave `details` unchanged — the
// legacy three-tier ladder stays the wire-visible shape for every
// pre-warp#4205 client.
func augmentBootstrapOrphanRecovery(ctx context.Context, details map[string]any, err error, gh BootstrapOrphanGitHub, current items.Item) {
	if gh == nil {
		return
	}
	conflict, _, ok := buildClaimConflictDetails(err)
	if !ok || conflict == nil || conflict.CurrentlyHeldBy == "" {
		return
	}
	claimerAgent := ""
	if current.ClaimerAgent != nil {
		claimerAgent = *current.ClaimerAgent
	}
	parsedPID, hasPID := items.ParseOwnerPID(claimerAgent)
	if !hasPID {
		return
	}
	repoName, branchName := bootstrapOrphanRepoAndBranch(current)
	if repoName == "" || branchName == "" {
		return
	}
	state, probeErr := gh.BranchState(ctx, repoName, branchName)
	if probeErr != nil {
		// Probe failure must NOT fail the 409 — the caller still
		// deserves the conflict shape it would have seen pre-warp#4205.
		log.Printf("claim: bootstrap-orphan branch-state probe failed for %s/%s: %v",
			repoName, branchName, probeErr)
		return
	}
	if !items.ClassifyBootstrapOrphan(state, items.ParsedOwnerPIDPresent) {
		// Branch carries real work; the bootstrap-orphan tier is not
		// applicable. Leave `details` unchanged.
		return
	}
	recovery, _ := details["recovery"].(map[string]any)
	if recovery == nil {
		recovery = map[string]any{}
	}
	recovery["bootstrap_orphan_candidate"] = true
	recovery["parsed_owner_pid"] = parsedPID
	recovery["branch_state"] = bootstrapOrphanBranchStateWire(state)
	recovery["bootstrap_orphan_verb"] = "POST /api/v1/items/{id}/claim"
	recovery["bootstrap_orphan_body"] = map[string]any{
		"force_takeover_bootstrap_orphan": true,
		"observed_owner_pid_alive":        false,
		"reason":                          fmt.Sprintf("<≥%d chars naming the owner-PID-dead + bootstrap-only-branch evidence>", minBootstrapOrphanTakeoverReason),
	}
	if !bootstrapOrphanEnabled() {
		recovery["bootstrap_orphan_note"] = "bootstrap-orphan takeover is disabled on this deploy (WARP_FORCE_TAKEOVER_BOOTSTRAP_ORPHAN_ENABLED unset); ask an operator to enable or wait for lease expiry"
	}
	details["recovery"] = recovery
}

// writeDependsOnError translates ErrDependsOnUnsatisfied into a 412
// response carrying the structured DependsOnFailure detail. Returns
// true when the error matched (and a response was written) so the
// caller stops processing. Other errors fall through to the regular
// writeClaimError path.
func writeDependsOnError(w http.ResponseWriter, err error) bool {
	if err == nil {
		return false
	}
	if !errors.Is(err, items.ErrDependsOnUnsatisfied) {
		return false
	}
	var failure *items.DependsOnFailure
	if !errors.As(err, &failure) || failure == nil {
		// Defensive: ErrDependsOnUnsatisfied without a payload is a
		// programmer-side bug. Fall back to a bare 412 so the caller
		// at least sees the right status.
		httpshared.WriteError(w, http.StatusPreconditionFailed, "depends_on_unsatisfied")
		return true
	}
	details := map[string]any{
		"reason":          string(failure.Reason),
		"blocking_item":   failure.BlockingItem,
		"blocking_status": string(failure.BlockingStatus),
	}
	if failure.LastPassed != nil {
		details["last_passed"] = failure.LastPassed
	} else if failure.Reason == items.DependsOnReasonPipelineUnhealthy {
		details["last_passed"] = nil
	}
	httpshared.WriteErrorDetails(w, http.StatusPreconditionFailed,
		"depends_on_unsatisfied", details)
	return true
}

// gateMirror returns true if the row is a read-only mirror (and has
// already written 409 with the upstream URL). On miss / store error,
// it writes the standard not_found / get_failed shape the rest of the
// claim path would emit anyway and returns true so the caller stops.
//
// `loaded` is the row resolveItemID already fetched on the number path
// (zero-Item on the UUID path); the function avoids the duplicate Get
// when populated.
func (h *Handlers) gateMirror(w http.ResponseWriter, r *http.Request, id string, loaded items.Item) bool {
	it := loaded
	if it.ID == "" {
		var err error
		it, err = h.Store.Get(r.Context(), id)
		if errors.Is(err, items.ErrNotFound) {
			httpshared.WriteError(w, http.StatusNotFound, "not_found")
			return true
		}
		if err != nil {
			httpshared.WriteError(w, http.StatusInternalServerError, "get_failed")
			return true
		}
	}
	if it.Source.IsMirror() {
		details := map[string]any{}
		if it.ExternalURL != nil {
			details["external_url"] = *it.ExternalURL
		}
		httpshared.WriteErrorDetails(w, http.StatusConflict, "mirror_not_claimable", details)
		return true
	}
	return false
}

// ownership — GET /api/v1/items/{id}/ownership. Read-only probe used
// by gyrum-* scripts (gyrum-start-work / gyrum-review-pr /
// gyrum-complete-pr / pre-push) to verify the current session still
// holds the claim before proceeding. Returns the same fields the
// claim/heartbeat responses surface but without extending the lease
// or writing audit. Per warp#1094: catch concurrent-session races
// at every entry point of the gyrum-* chain, not just at claim time.
//
// Returns 404 when the item doesn't exist; 200 with potentially-empty
// claimed_by when the row exists but isn't currently claimed (no
// 409 — unclaimed is a valid state for this read).
func (h *Handlers) ownership(w http.ResponseWriter, r *http.Request) {
	id, _, ok := resolveItemID(w, r, h.Store)
	if !ok {
		return
	}
	it, err := h.Store.Get(r.Context(), id)
	if errors.Is(err, items.ErrNotFound) {
		httpshared.WriteError(w, http.StatusNotFound, "not_found")
		return
	}
	if err != nil {
		httpshared.WriteError(w, http.StatusInternalServerError, "get_failed")
		return
	}
	// ClaimedBy is *string under the hood; flatten to "" so consumers
	// don't have to distinguish absent vs unclaimed. The JSON wire
	// shape stays {claimed_by: string} not {claimed_by: string|null}.
	claimedBy := ""
	if it.ClaimedBy != nil {
		claimedBy = *it.ClaimedBy
	}
	body := map[string]any{
		"id":               it.ID,
		"number":           it.Number,
		"claimed_by":       claimedBy,
		"claimed_at":       it.ClaimedAt,
		"lease_expires_at": it.LeaseExpiresAt,
		"cancel_requested": it.CancelRequested,
		"status":           it.Status,
	}
	if mismatch, ok := h.claimAgentStateMismatch(r.Context(), it); ok {
		body["claim_stale_reason"] = "live_agent_current_ticket_mismatch"
		body["claimed_by_agent_status"] = string(mismatch.AgentStatus)
		body["claimed_by_current_ticket_id"] = mismatch.CurrentTicketID
		body["claimed_by_last_heartbeat_at"] = mismatch.AgentLastHeartbeatAt
		if mismatch.CurrentTicketNumber != 0 {
			body["claimed_by_current_ticket_number"] = mismatch.CurrentTicketNumber
		}
	}
	httpshared.WriteJSON(w, http.StatusOK, body)
}

// heartbeat — POST /api/v1/items/{id}/heartbeat. The response echoes
// cancel_requested so the agent can decide whether to unwind.
//
// Same-actor heartbeats are idempotent (warp #388): the lease extends
// and 200 returns even on re-entry. 409s land only when a *different*
// session holds the live claim or the row sits unclaimed (sweep
// reclaimed). The 409 body carries `reason` plus, on wrong_holder,
// `currently_held_by` + `expires_at` so the loser knows when the row
// could become claimable again instead of guessing at an opaque code.
//
// Real-claimer filter (warp #1135 Phase 3a, post-warp #1163): when the
// row's claimer_agent is non-NULL, only a heartbeat whose request body
// `agent_name` matches extends `lease_expires_at`. Missing names get 400.
// Named sibling heartbeats get 409 with a generation precondition or
// an audited 200 without extending the lease on the legacy route. This
// closes the zombie-claim class where dead-agent leases were kept
// alive indefinitely by other agents' heartbeats; the warp #70
// auto-release cron's `lease_expires_at < NOW()` filter can finally
// fire on a stale claim.
//
// Legacy fallback: rows with NULL claimer_agent (claims that pre-date
// warp #1163, or claims from CLIs that never sent agent_name) extend
// on any heartbeat — the noise filter has no comparator to apply, so
// bricking those claims would do more harm than the noise allows.
// Each such extension audits as `legacy_claim_lease_extension` so the
// transition can be observed in the timeline.
func (h *Handlers) heartbeat(w http.ResponseWriter, r *http.Request) {
	id, _, ok := resolveItemID(w, r, h.Store)
	if !ok {
		return
	}
	actor := callerLabel(r)
	body := readHeartbeatBody(r)
	agent := body.AgentName
	// Keep the established identity-bearing heartbeat error, even when the
	// request includes a generation precondition.
	mode, current, classified := h.classifyHeartbeat(r.Context(), id, actor, agent)
	if classified && mode == heartbeatModeNoise && agent == "" {
		h.logAudit(r.Context(), id, actor, "heartbeat",
			agentNameRequiredAuditDetails(current.ClaimerAgent, body.SchemaVersion))
		httpshared.WriteErrorDetails(w, http.StatusBadRequest, "agent_name_required",
			agentNameRequiredErrorDetails(current.ClaimerAgent))
		return
	}
	writeCtx, guarded, valid := h.leaseWriteContext(w, r, agent, false)
	if !valid {
		return
	}
	// warp#12457: validate the optional usage object up front (pure
	// wire-edge function, the pipelinejob schema convention). The
	// verdict rides the audit row via heartbeatDetails; a valid report
	// is persisted after the lease extension commits. Either way the
	// heartbeat itself is never gated on it — fail-open.
	usageCode := heartbeatUsageCode(body.Usage)
	// warp#12459: same fail-open edge validation for the optional
	// liveness evidence {pid, token}; a valid sample is appended to
	// warp_item_liveness after the commit.
	livenessCode := heartbeatLivenessCode(body.Liveness)
	// schemaVersion: 2 routes through HeartbeatActivity which also
	// stamps last_activity_at. Other values (0 / 1 / unrecognised
	// future versions) fall through to the v1 path; a future v3 that
	// wants different behaviour will land its own branch here without
	// retro-breaking v2 callers (warp #1425 / ADR-138).
	v2 := body.SchemaVersion == 2

	// Guarded mismatches go through the transactional generation check.
	// Keep the audited no-op response for legacy sibling heartbeats.
	if !guarded && classified && mode == heartbeatModeNoise {
		// Noise path: lease NOT extended, but audit row recorded so the
		// rate is countable from a log-tail filter. Action stays
		// "heartbeat" (existing tooling scans for it); the noise tag
		// lives in details so the wire shape is backwards-compatible.
		// schema_version is also tagged on noise rows so the rollout
		// observability covers both the extending and the rejected
		// paths — a sibling-agent's v2 noise heartbeat is just as
		// useful to count as a sibling's v1 noise heartbeat.
		h.logAudit(r.Context(), id, actor, "heartbeat",
			noiseAuditDetailsWithSchema(agent, current.ClaimerAgent, body.SchemaVersion))
		// warp #1745: noise heartbeats land on a row still claimed by
		// the actor (label) — just by a different per-agent identity
		// within that label. The actor's lease is still legitimate; only
		// the SQL extension is suppressed. lease_invalid stays false so
		// sibling agents do not self-terminate on each other's noise.
		httpshared.WriteJSON(w, http.StatusOK, map[string]any{
			"item":             current,
			"cancel_requested": current.CancelRequested,
			"lease_expires_at": current.LeaseExpiresAt,
			"lease_invalid":    false,
		})
		return
	}

	// Audit details (computed BEFORE the mutation so the in-tx chokepoint
	// can write the row on the lease-extension transaction — warp#8525):
	//   - heartbeatModeReal  → {agent_name: "..."}
	//   - heartbeatModeLegacy → {legacy_claim_lease_extension: true}
	//   - unclassified       → agentAuditDetails(agent) (legacy back-compat
	//     for tests that hit /heartbeat without going through the gate;
	//     also covers any racing-state edge cases)
	// On v2 calls (warp #1425) the schema_version flag is folded onto
	// whatever shape the classification produces so a downstream
	// observability filter can count v2 adoption per agent / per row
	// per legacy-vs-real path. The shape is byte-identical to the prior
	// logAudit call — only WHERE the row commits changed.
	heartbeatDetails := func() any {
		var details any
		switch {
		case classified && mode == heartbeatModeLegacy:
			details = legacyAuditDetails(agent)
		case classified && mode == heartbeatModeReal:
			details = agentAuditDetails(agent)
		default:
			details = agentAuditDetails(agent)
		}
		if v2 {
			details = withSchemaVersion(details, body.SchemaVersion)
		}
		if usageCode != "" {
			details = withUsageRejection(details, usageCode)
		}
		if livenessCode != "" {
			details = withLivenessRejection(details, livenessCode)
		}
		return details
	}

	// Route the lease-extension mutation and its "heartbeat" audit row
	// through the in-tx chokepoint (warp#8525): the chosen UPDATE leg and
	// the audit row commit on one transaction with the actor from context.
	// A 0-row conflict falls through to the un-audited probe ladder inside
	// the *Audited method, so writeHeartbeatConflict / writeClaimError
	// still see the structured conflict and no audit row is written.
	var (
		it  items.Item
		err error
	)
	if v2 {
		it, err = h.Store.HeartbeatActivityAudited(writeCtx, h.txWriter(), id, actor, agent, heartbeatDetails)
	} else {
		it, err = h.Store.HeartbeatAsAudited(writeCtx, h.txWriter(), id, actor, agent, heartbeatDetails)
	}
	if writeHeartbeatConflict(w, err) {
		return
	}
	if writeClaimError(w, err) {
		return
	}
	// warp#12457: persist a well-formed usage report AFTER the lease
	// extension committed — best-effort, same failure shape as the
	// warp#1368 events emit: a recorder/INSERT failure is logged, never
	// returned. An invalid report was already breadcrumbed on the audit
	// row above; neither case changes the 200 below.
	h.recordHeartbeatUsage(r.Context(), id, actor, agent, body.Usage)
	// warp#12459: same post-commit, best-effort persist for the
	// optional liveness evidence — a recorder/INSERT failure is
	// logged, never returned.
	h.recordHeartbeatLiveness(r.Context(), id, actor, agent, body.Liveness)
	h.recordDevtoolsRev(r.Context(), id, body.DevtoolsRev)
	// warp #1745: every successful heartbeat carries lease_invalid=false
	// alongside the existing cancel_requested signal. The orthogonal
	// channel lets an orphan loop (the operator's 271-stale-process
	// class) self-terminate as soon as the row stops being a legitimate
	// claim — see writeHeartbeatConflict for the lease_invalid=true side
	// of the same axis.
	httpshared.WriteJSON(w, http.StatusOK, map[string]any{
		"item":             it,
		"cancel_requested": it.CancelRequested,
		"lease_expires_at": it.LeaseExpiresAt,
		"lease_invalid":    false,
	})
}

// heartbeatMode classifies the relationship between an inbound heartbeat
// and the row's recorded claimer identity. classifyHeartbeat returns
// the mode + the row at classification time so the noise path can
// echo current state without a second Get.
type heartbeatMode int

const (
	// heartbeatModeReal — request agent_name matches row claimer_agent.
	// Lease extends, audit row carries agent_name.
	heartbeatModeReal heartbeatMode = iota
	// heartbeatModeLegacy — row has NULL claimer_agent (pre-warp #1163
	// claim, or CLI never sent the field). Lease extends, audit row
	// tagged so the migration window stays observable.
	heartbeatModeLegacy
	// heartbeatModeNoise — row has a non-NULL claimer_agent that does
	// not match the request's agent_name. Lease does NOT extend; audit
	// row records the noise. This is the zombie-claim defense.
	heartbeatModeNoise
)

// classifyHeartbeat reads the row to decide which mode this heartbeat
// falls under. The returned `ok` flag is false on read errors, item
// not found, or item not in_progress for the current actor — those
// cases fall through to HeartbeatAs which produces the existing
// structured 404 / 409 conflict responses (unchanged from pre-this-
// ticket behaviour).
func (h *Handlers) classifyHeartbeat(ctx context.Context, id, actor, agent string) (heartbeatMode, items.Item, bool) {
	it, err := h.Store.Get(ctx, id)
	if err != nil {
		return 0, items.Item{}, false
	}
	// Only filter when this caller is the recorded claimer on a live
	// in_progress row. Any other state (different actor, not
	// in_progress) lets HeartbeatAs surface the existing 409.
	if it.Status != items.StatusInProgress ||
		it.ClaimedBy == nil || *it.ClaimedBy != actor {
		return 0, items.Item{}, false
	}
	if isLegacyClaimerAgent(it.ClaimerAgent) {
		return heartbeatModeLegacy, it, true
	}
	if *it.ClaimerAgent == agent {
		return heartbeatModeReal, it, true
	}
	return heartbeatModeNoise, it, true
}

// isLegacyClaimerAgent reports whether a row carries no per-agent
// identity. NULL or empty-string both qualify — both fall back to the
// pre-warp #1163 behaviour (extend on any heartbeat) so claims taken
// before the migration aren't bricked.
func isLegacyClaimerAgent(claimerAgent *string) bool {
	return claimerAgent == nil || *claimerAgent == ""
}

// noiseAuditDetails builds the audit-row payload for a noise
// heartbeat. Records both the request's agent_name (which agent
// fired the noise) and the row's claimer_agent (who actually holds
// the claim) so operators can spot the noise pattern in the timeline.
// Empty request agent_name surfaces as the JSON literal "" rather
// than absent, so the noise rate is countable from a log-tail filter.
//
// The {lease_extended: false, reason: "noise_heartbeat_real_claimer_mismatch"}
// fields are the structured marker the warp #70 cron's observability
// would scan for. action stays "heartbeat" (the same string existing
// tooling scans for); the noise tag lives in these details fields so
// the wire shape stays backwards-compatible with row-counting tests.
func noiseAuditDetails(requestAgent string, rowClaimerAgent *string) any {
	d := map[string]any{
		"request_agent_name": requestAgent,
		"reason":             "noise_heartbeat_real_claimer_mismatch",
		"lease_extended":     false,
	}
	if rowClaimerAgent != nil {
		d["row_claimer_agent"] = *rowClaimerAgent
	}
	return d
}

// legacyAuditDetails builds the audit-row payload for a legacy-claim
// lease-extension. The row had NULL (or empty) claimer_agent at
// classification time, so the noise filter has no comparator to apply
// — extending unconditionally is the back-compat fallback. The
// {legacy_claim_lease_extension: true} flag lets operators count
// pre-warp #1163 claims still drifting through the system, so the
// migration is observable rather than silent.
func legacyAuditDetails(requestAgent string) any {
	d := map[string]any{
		"legacy_claim_lease_extension": true,
		"lease_extended":               true,
	}
	if requestAgent != "" {
		d["agent_name"] = requestAgent
	}
	return d
}

// noiseAuditDetailsWithSchema is noiseAuditDetails plus the v2 marker
// from warp #1425 / ADR-138. Folds the schema_version into the noise
// audit row so a sibling agent's v2 noise heartbeats are countable
// alongside its v1 noise heartbeats — both belong on the rollout
// dashboard. Schema versions other than 2 are dropped so the v1
// path's wire shape stays byte-identical to its pre-warp-#1425 form.
func noiseAuditDetailsWithSchema(requestAgent string, rowClaimerAgent *string, schemaVersion int) any {
	d := noiseAuditDetails(requestAgent, rowClaimerAgent)
	if schemaVersion == 2 {
		if m, ok := d.(map[string]any); ok {
			m["schema_version"] = schemaVersion
			return m
		}
	}
	return d
}

// agentNameRequiredAuditDetails builds the audit-row payload for a
// warp#3873 reject — empty agent_name against an identity-bearing
// row. Distinct from noise rows by reason
// `agent_name_required_rejected`; lease_extended:false matches the
// noise shape so a single log-tail aggregator can count both
// "silent zombie" defenses and "loud caller-error" rejects. The v2
// schema marker is folded in for the same rollout observability
// reason noise rows carry it.
func agentNameRequiredAuditDetails(rowClaimerAgent *string, schemaVersion int) any {
	d := map[string]any{
		"reason":             "agent_name_required_rejected",
		"lease_extended":     false,
		"request_agent_name": "",
	}
	if rowClaimerAgent != nil {
		d["row_claimer_agent"] = *rowClaimerAgent
	}
	if schemaVersion == 2 {
		d["schema_version"] = schemaVersion
	}
	return d
}

// agentNameRequiredErrorDetails builds the structured `details`
// payload for the 400 agent_name_required response. The
// `required_field` key gives the caller the exact JSON field name to
// add to its next request without parsing the prose; row_claimer_agent
// surfaces the identity the caller would need to match (when known)
// so a CLI can self-correct without a second round-trip.
func agentNameRequiredErrorDetails(rowClaimerAgent *string) map[string]any {
	d := map[string]any{
		"required_field": "agent_name",
	}
	if rowClaimerAgent != nil {
		d["row_claimer_agent"] = *rowClaimerAgent
	}
	return d
}

// withSchemaVersion folds the v2 schema_version flag onto an existing
// audit-detail payload (warp #1425 / ADR-138). Returns the mutated
// payload when it's a map[string]any (the shape every existing audit
// helper produces); falls through to the original value on the
// untyped-nil legacy-back-compat path so the audit writer continues
// to marshal it as `null`.
//
// The audit writer treats a typed-nil map as a non-nil interface and
// would marshal `{}`; the same trap as agentAuditDetails. Only the
// non-nil-map branch returns a mutated value.
func withSchemaVersion(details any, schemaVersion int) any {
	if schemaVersion == 0 {
		return details
	}
	if details == nil {
		return map[string]any{"schema_version": schemaVersion}
	}
	m, ok := details.(map[string]any)
	if !ok {
		return details
	}
	m["schema_version"] = schemaVersion
	return m
}

// UsageRecorder is the narrow store contract the heartbeat usage
// telemetry needs (warp#12457) — one method, satisfied by the
// production *items.Store (via RecordUsage). Interface segregation
// keeps the surface off the broad contracts.ClaimStore so the many
// existing ClaimStore fakes stay untouched (the warp#9650
// AutoHealCloser precedent).
type UsageRecorder interface {
	RecordUsage(ctx context.Context, itemID, actor, agent string, u items.UsageReport) error
}

// heartbeatUsageCode runs the warp#12457 wire-edge validation once so
// the audit fold (rejection breadcrumb) and the post-commit record
// step (valid reports only) read the same verdict. An absent usage
// object yields an empty code — unmeasured, never rejected.
func heartbeatUsageCode(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	_, code := items.ParseUsageReport(raw)
	return code
}

// withUsageRejection folds a dropped usage measurement's machine code
// onto the heartbeat audit payload (warp#12457): a heartbeat whose
// usage object failed edge validation still succeeds, but the
// rejection stays countable from a log-tail filter instead of
// vanishing silently. Same typed-nil trap as withSchemaVersion — only
// non-nil maps mutate, so the legacy `null` details shape is
// preserved when nothing else rides the row.
func withUsageRejection(details any, code string) any {
	if code == "" {
		return details
	}
	if details == nil {
		return map[string]any{"usage_rejected": code}
	}
	m, ok := details.(map[string]any)
	if !ok {
		return details
	}
	m["usage_rejected"] = code
	return m
}

// recordHeartbeatUsage persists the optional usage telemetry a
// successful heartbeat carried (warp#12457). Runs AFTER the lease
// extension committed — best-effort, mirroring the warp#1368 events
// emit: a nil recorder (test fixtures), a report that failed edge
// validation (already breadcrumbed on the audit row), or an INSERT
// failure never changes the heartbeat's 200 response.
func (h *Handlers) recordHeartbeatUsage(ctx context.Context, id, actor, agent string, raw json.RawMessage) {
	if h.UsageRecorder == nil || len(raw) == 0 {
		return
	}
	report, code := items.ParseUsageReport(raw)
	if code != "" {
		return
	}
	if err := h.UsageRecorder.RecordUsage(ctx, id, actor, agent, report); err != nil {
		log.Printf("usage record on heartbeat: item=%s: %v", id, err)
	}
}

// LivenessRecorder is the narrow store contract the heartbeat
// liveness evidence needs (warp#12459) — one method, satisfied by
// the production *items.Store (via RecordLiveness). Interface
// segregation keeps the surface off the broad contracts.ClaimStore,
// mirroring the UsageRecorder precedent.
type LivenessRecorder interface {
	RecordLiveness(ctx context.Context, itemID, actor, agent string, ev items.LivenessEvidence) error
}

// DevtoolsRevRecorder is the optional store surface that persists the
// runtime revision a worker reports on claim or heartbeat (warp#17595).
// Optional by design: a nil recorder makes the whole feature inert
// rather than failing check-ins, which is what keeps the old-worker
// path and the test fixtures working unchanged.
type DevtoolsRevRecorder interface {
	RecordDevtoolsRev(ctx context.Context, itemID, rev string) error
}

// LivenessReader is the read side of the liveness-evidence store
// (warp#12459): the recent-evidence stream the claim-conflict
// augment evaluates to flag a wedged-but-heartbeating holder.
// Satisfied by the production *items.Store (via RecentLiveness).
type LivenessReader interface {
	RecentLiveness(ctx context.Context, itemID string, limit int) ([]items.LivenessPoint, error)
}

// heartbeatLivenessCode runs the warp#12459 wire-edge validation
// once so the audit fold (rejection breadcrumb) and the post-commit
// record step (valid samples only) read the same verdict. An absent
// liveness object yields an empty code — unknown liveness, never
// rejected (fail-open, and missing evidence is never auto-fatal).
func heartbeatLivenessCode(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	_, code := items.ParseLivenessEvidence(raw)
	return code
}

// withLivenessRejection folds a dropped liveness sample's machine
// code onto the heartbeat audit payload (warp#12459): a heartbeat
// whose liveness object failed edge validation still succeeds, but
// the rejection stays countable from a log-tail filter instead of
// vanishing silently. Same typed-nil trap as withUsageRejection —
// only non-nil maps mutate, so the legacy `null` details shape is
// preserved when nothing else rides the row.
func withLivenessRejection(details any, code string) any {
	if code == "" {
		return details
	}
	if details == nil {
		return map[string]any{"liveness_rejected": code}
	}
	m, ok := details.(map[string]any)
	if !ok {
		return details
	}
	m["liveness_rejected"] = code
	return m
}

// recordHeartbeatLiveness persists the optional liveness evidence a
// successful heartbeat carried (warp#12459). Runs AFTER the lease
// extension committed — best-effort, same failure shape as the
// warp#12457 usage record: a nil recorder (test fixtures), a sample
// that failed edge validation (already breadcrumbed on the audit
// row), or an INSERT failure never changes the heartbeat's 200
// response.
func (h *Handlers) recordHeartbeatLiveness(ctx context.Context, id, actor, agent string, raw json.RawMessage) {
	if h.LivenessRecorder == nil || len(raw) == 0 {
		return
	}
	ev, code := items.ParseLivenessEvidence(raw)
	if code != "" {
		return
	}
	if err := h.LivenessRecorder.RecordLiveness(ctx, id, actor, agent, ev); err != nil {
		log.Printf("liveness record on heartbeat: item=%s: %v", id, err)
	}
}

// recordDevtoolsRev persists the optional runtime revision a successful
// check-in carried (warp#17595). Runs AFTER the claim or heartbeat has
// committed — best-effort, the same failure shape as the warp#12457
// usage and warp#12459 liveness records: a nil recorder, an absent
// report (every pre-warp#17595 worker), a value that fails edge
// validation, or a failed UPDATE never changes the check-in's response.
//
// Dropping an unusable value rather than storing it is deliberate: the
// board renders this field as the answer to "which build is driving
// this", so an unparsed value rendered as fact would be worse than the
// honest "unknown" an absent value produces.
func (h *Handlers) recordDevtoolsRev(ctx context.Context, id, raw string) {
	if h.DevtoolsRevRecorder == nil {
		return
	}
	rev, code := items.ParseDevtoolsRev(raw)
	if code != "" {
		return
	}
	if err := h.DevtoolsRevRecorder.RecordDevtoolsRev(ctx, id, rev); err != nil {
		log.Printf("devtools rev record on check-in: item=%s: %v", id, err)
	}
}

// writeHeartbeatConflict translates an items.HeartbeatConflict carried
// inside an ErrConflict wrap into a structured 409 body. Returns true
// when the error matched (and a response was written) so the caller
// stops processing. Bare ErrConflict (no structured payload) falls
// through to writeClaimError's flat state_conflict 409 — keeping the
// generic shape stable for any downstream test that asserts the bare
// code string.
func writeHeartbeatConflict(w http.ResponseWriter, err error) bool {
	if err == nil {
		return false
	}
	var conflict *items.HeartbeatConflict
	if !errors.As(err, &conflict) || conflict == nil {
		return false
	}
	details := map[string]any{
		"reason": string(conflict.Reason),
		// warp #1745: every heartbeat conflict means the caller's lease
		// is no longer legitimate (wrong holder, sweep reclaimed, item
		// terminal). Surfacing the bool sister to the existing reason
		// string lets the orphan loop self-terminate without parsing
		// the reason enum — same orthogonal axis as cancel_requested
		// rides on the 200 happy path.
		"lease_invalid": true,
	}
	if conflict.CurrentlyHeldBy != "" {
		details["currently_held_by"] = conflict.CurrentlyHeldBy
	}
	if conflict.ExpiresAt != nil {
		details["expires_at"] = conflict.ExpiresAt
	}
	httpshared.WriteErrorDetails(w, http.StatusConflict, "state_conflict", details)
	return true
}

// completeBody is the body shape for POST /complete.
//
// AgentName (warp #1237 / ADR-131 Phase A) carries the per-agent
// identity the CLI composes per warp #1163's precedence rules. When
// non-empty AND the completed item has a non-null parent_id, the
// affinity lifecycle hook upserts a (agent, parent, now()+10min)
// row so the dispatcher (Phase B, separate PR) can warm-route the
// next /warp-ready call back to this agent.
type completeBody struct {
	PRURL *string `json:"pr_url,omitempty"`
	// PreviewURL (ADR-214 r6 / warp#8427) is the deployed product's public
	// preview URL the pipeline-run runner posts alongside pr_url. Optional:
	// legacy callers sending only pr_url leave the column NULL. Persisted via
	// the Complete* COALESCE shape so it composes with the existing close paths.
	PreviewURL *string `json:"preview_url,omitempty"`
	AgentName  string  `json:"agent_name,omitempty"`

	// Resolution (warp#2909) is the close-prose the agent attached
	// to /complete — the WHY behind the closure, persisted on the
	// row so the rationale survives the API. Up to 4KB; capped at
	// the wire edge by ResolutionMaxBytes, persisted as TEXT.
	// Optional: legacy CLI clients sending only `pr_url` continue
	// to work; the column stays NULL for those closures.
	Resolution *string `json:"resolution,omitempty"`

	// Note (warp#2909) is the legacy alias the pre-2909 CLI used
	// via warp-complete --note. Decoded into the same column as
	// Resolution at the wire edge so existing CLI invocations
	// don't drop the prose. New callers should use `resolution`.
	Note *string `json:"note,omitempty"`

	// Force (warp#3075) is the audited admin-scope bypass for the
	// "ticket is stuck in a non-terminal status the agent cannot
	// close itself" recovery path — most often a tally-sweep edge
	// case where a PR merged but the ticket stayed `ready`. Admin
	// scope + Reason ≥ 20 chars is required; the handler returns
	// 403 `force_requires_admin` to non-admin callers and 400
	// `invalid_force_reason` to admins who pass a too-short reason.
	// Routes through Store.CompleteAdmin (no claimed_by filter,
	// any non-terminal status admitted) and writes one tab-
	// separated row to ~/.gyrum/claim-overrides.log with kind=
	// "force-complete-bypass" so the operator-side audit timeline
	// carries the discriminator distinct from warp#2421 force-
	// claim and warp#2917 force-release entries.
	Force bool `json:"force,omitempty"`
	// Reason is the operator-supplied bypass justification. ≥ 20
	// runes required when Force is true; the handler returns 400
	// `invalid_force_reason` otherwise so a silent admin bypass is
	// impossible. Mirrors the warp#2421 / warp#2917 contract.
	Reason string `json:"reason,omitempty"`
	// State (warp#12678) is the typed pipeline_job terminal classification
	// from the substrate paper Appendix A enum. Optional: only meaningful
	// when the item being completed is type=pipeline_job. The handler
	// validates against items.ValidCompletionStates and persists via
	// Store.SetPipelineCompletion after the status→done transition.
	State *string `json:"state,omitempty"`
	// Outputs (warp#12678) is the opaque completion outputs JSON. Only
	// persisted for type=pipeline_job items carrying a typed State.
	Outputs json.RawMessage `json:"outputs,omitempty"`
	// Trace (warp#12678) is the per-step execution trace the player
	// attaches to the completion report. Opaque JSONB; structured at the
	// pipeline-declaration layer, not here.
	Trace json.RawMessage `json:"trace,omitempty"`
	// TraceBundle (warp#1913) is the object-store reference to the full
	// trace bundle. The player uploads the trace via the reservations
	// endpoint (warp#1912) and records the URI + expiry here. The
	// handler validates expires_at is within [now, now+30d] and merges
	// it into the trace JSONB alongside the per-step block_invocations
	// so both ride on the completion_trace column without a new column.
	TraceBundle *traceBundleBody `json:"trace_bundle,omitempty"`
}

// traceBundleBody is the {uri, expires_at} pair the player attaches
// when it has uploaded a trace bundle to object storage (warp#1913).
type traceBundleBody struct {
	URI       string    `json:"uri"`
	ExpiresAt time.Time `json:"expires_at"`
}

// validateCompletePipelineCompletion pins the pre-mutation completion
// rules so a malformed close is a loud 400 at the wire edge, never a
// done row with unclassified or silently-dropped enrichment:
//
//   - warp#12678: a pipeline_job completion state must be a known enum
//     value (invalid_completion_state).
//   - warp#12848 (staff review MEDIUM-6): a pipeline_job completion
//     carrying trace_bundle but NO state is refused — the enrichment
//     block is keyed on state, so admitting it would persist nothing
//     and silently discard the bundle reference
//     (invalid_trace_bundle_requires_state).
//   - warp#1913: any trace_bundle expiry must sit within [now, now+30d]
//     (invalid_trace_bundle_expiry), for every item type.
//
// Returns (0, "") when the body is admissible.
func validateCompletePipelineCompletion(current items.Item, body completeBody) (int, string) {
	if current.Type == items.TypePipelineJob && body.State != nil {
		if !items.ValidCompletionStates[*body.State] {
			return http.StatusBadRequest, "invalid_completion_state"
		}
	}
	if current.Type == items.TypePipelineJob && body.TraceBundle != nil && body.State == nil {
		return http.StatusBadRequest, "invalid_trace_bundle_requires_state"
	}
	if body.TraceBundle != nil {
		now := time.Now()
		maxExpiry := now.Add(30 * 24 * time.Hour)
		if body.TraceBundle.ExpiresAt.Before(now) || body.TraceBundle.ExpiresAt.After(maxExpiry) {
			return http.StatusBadRequest,
				"invalid_trace_bundle_expiry: expires_at must be within [now, now+30d]"
		}
	}
	return 0, ""
}

// mergeTraceBundle serializes the trace_bundle into the trace JSONB so
// both ride on the completion_trace column. If the trace already has
// content (block_invocations), the trace_bundle is added as a sibling
// key. If the existing trace is malformed JSON, it is preserved
// verbatim inside a "raw_trace" key so no forensic data is lost.
// (Staff review finding HIGH-2b: the original silently replaced
// malformed trace with just the trace_bundle key.)
func mergeTraceBundle(trace json.RawMessage, bundle *traceBundleBody) json.RawMessage {
	merged := make(map[string]any)
	if len(trace) > 0 {
		if err := json.Unmarshal(trace, &merged); err != nil {
			// Malformed trace: preserve the original bytes verbatim
			// rather than silently dropping them.
			merged = map[string]any{"raw_trace": string(trace)}
		}
	}
	merged["trace_bundle"] = map[string]any{
		"uri":        bundle.URI,
		"expires_at": bundle.ExpiresAt,
	}
	out, err := json.Marshal(merged)
	if err != nil {
		// Marshal of a map[string]any with string values cannot fail;
		// if it somehow does, return the original trace unchanged.
		return trace
	}
	return out
}

// ResolutionMaxBytes caps the persisted close-prose at 4 KiB. Wire-
// edge guard (not a storage invariant): keeping the DB column un-
// constrained means a future cap amendment ships as a one-line
// handler change without an ALTER TABLE. Same convention every
// prose-bearing column in the warp_items schema follows.
const ResolutionMaxBytes = 4096

// complete — POST /api/v1/items/{id}/complete.
//
// Two close paths:
//
//   - Standard claimer close: the SQL UPDATE filters on
//     (status='in_progress' AND claimed_by=actor); the handler
//     translates ErrConflict → 409 state_conflict with
//     `details.reason` naming the failed invariant (warp#3075 part A).
//
//   - Admin force-close: `force: true + reason: <≥20 chars>` in the
//     body, admin-scope token required. Routes through
//     Store.CompleteAdmin (no claimer filter; any non-terminal
//     status admitted) and writes one tab-separated row to
//     ~/.gyrum/claim-overrides.log with kind="force-complete-bypass"
//     so the operator-side audit timeline carries the discriminator
//     distinct from warp#2421 force-claim and warp#2917 force-release.
//     The canonical recovery for tally-sweep edge cases where a
//     merged PR lands but the ticket stays `ready` (warp#2987/2988
//     covers the sweep itself; this verb is the manual escape).
//
// regression: warp#3075
func (h *Handlers) complete(w http.ResponseWriter, r *http.Request) {
	var body completeBody
	_ = json.NewDecoder(r.Body).Decode(&body) // body optional
	id, _, ok := resolveItemID(w, r, h.Store)
	if !ok {
		return
	}
	current, err := h.Store.Get(r.Context(), id)
	if errors.Is(err, items.ErrNotFound) {
		httpshared.WriteError(w, http.StatusNotFound, "not_found")
		return
	}
	if err != nil {
		httpshared.WriteError(w, http.StatusInternalServerError, "claim_failed")
		return
	}
	if current.Kind == items.KindInitiative {
		writeInitiativeCompletionRefusal(w)
		return
	}
	if !h.authorizeDeliveryCompletion(w, r, current, body) {
		return
	}
	if !h.healPlainSummaryBeforeComplete(w, r, current) {
		return
	}
	actor := callerLabel(r)
	resolution, ok := normalizeCompleteResolution(w, body)
	if !ok {
		return
	}
	if body.Force {
		h.completeForce(w, r, id, current, actor, body, resolution)
		return
	}
	// warp#3990: FAT-aware close path. A row tagged epic-fat:warp#<N>
	// closes both itself AND its parent epic in one TX after a
	// type:claude verifier confirms every sibling's acceptance items
	// (PR-1 stubs the verifier as always-pass; PR-2 ships the real
	// prompt + regression corpus per ADR-109). The admin-force path
	// above runs FIRST so the escape hatch is reachable even when the
	// FAT row is stuck.
	if items.IsFATTicket(current) {
		if h.completeFATPath(w, r, current, actor, body, resolution) {
			return
		}
	}
	// warp#3990 FAT-missing fallback: epics filed BEFORE this gate
	// without a FAT child must remain closeable via creator-scope
	// when (a) every child is terminal AND (b) every Acceptance
	// checkbox is ticked. Epics that DO have a FAT child get a
	// structured refusal so the operator can't accidentally bypass
	// the FAT verifier by calling /complete on the epic directly.
	if h.completeEpicFallback(w, r, current, actor, body, resolution) {
		return
	}
	h.completeStandard(w, r, id, current, actor, body, resolution)
}

// normalizeCompleteResolution canonicalises the close-prose field. The
// CLI may send either `resolution` (post-warp#2909) or the legacy
// `note` alias; both decode into the same column. Empty-string is
// treated as "no prose" so a trailing-newline-only body doesn't
// masquerade as content. Bodies over ResolutionMaxBytes are rejected
// with 400 — silent truncation would lose audit-trail content the
// agent thought they recorded; loud failure forces trim or split.
// Returns (resolution, ok); ok=false means a 400 has been written and
// the caller MUST stop processing.
func normalizeCompleteResolution(w http.ResponseWriter, body completeBody) (*string, bool) {
	resolution := body.Resolution
	if resolution == nil {
		resolution = body.Note
	}
	if resolution == nil {
		return nil, true
	}
	if *resolution == "" {
		return nil, true
	}
	if len(*resolution) > ResolutionMaxBytes {
		httpshared.WriteErrorDetails(w, http.StatusBadRequest, "resolution_too_large",
			map[string]any{
				"max_bytes": ResolutionMaxBytes,
				"got_bytes": len(*resolution),
			})
		return nil, false
	}
	return resolution, true
}

// completeStandard runs the claimer-only close path. On pre-flight
// invariant failure the handler writes a 409 with `details.reason`
// (warp#3075 part A) so the caller can diagnose without payload-shape
// guessing. The pre-warp#3075 shape was a flat
// `{"error":"state_conflict"}` carrying no diagnostic — an admin
// reconcile attempt would burn ~10 minutes cycling payloads.
func (h *Handlers) completeStandard(w http.ResponseWriter, r *http.Request, id string, current items.Item, actor string, body completeBody, resolution *string) {
	if reason := completeConflictReason(current, actor); reason != "" {
		writeCompleteConflict(w, current, reason)
		return
	}
	if current.Kind == items.KindEpic && !items.HasEpicVerificationRubric(current.Description) {
		httpshared.WriteErrorDetails(w, http.StatusPreconditionFailed, "epic_verification_required",
			map[string]any{"reason": "epic completion requires a runnable ## Verification rubric"})
		return
	}
	// warp#7137 / ADR-204: the EPIC golden-path done-guard. An epic that
	// reaches the standard close (senior claimer, or a childless epic)
	// must still satisfy the composition-tier gate — its golden-path must
	// have executed and passed. Advisory by default; hard-blocks under
	// WARP_GOLDEN_PATH_DONE_GATE_ENFORCED. Non-epic rows pass through
	// unconditionally inside the gate.
	if !h.goldenPathDoneGate(r.Context(), w, actor, current) {
		return
	}
	// warp#11012: a cited GitHub PR must be MERGED to prove completion —
	// the board must never go green over unlanded code (12+ tickets closed
	// against OPEN PRs on 2026-07-19/20). Standard path only; the audited
	// force path remains the deliberate bypass.
	if !h.verifyCompletePRMerged(w, r, body) {
		return
	}
	// warp#12678 / warp#1913 / warp#12848: validate the completion
	// report BEFORE the mutation so a malformed close is a 400, not a
	// done row with unclassified or silently-dropped enrichment.
	if status, code := validateCompletePipelineCompletion(current, body); code != "" {
		httpshared.WriteError(w, status, code)
		return
	}
	// Route the complete mutation and its "complete" audit row through
	// the in-tx chokepoint (warp#8502): the row write and the audit row
	// commit on one transaction with the actor from context.
	it, err := h.Store.CompleteAudited(h.auditedCtx(r), h.txWriter(), id, actor,
		body.PRURL, body.PreviewURL, resolution, func() any {
			auditMeta := map[string]any{"pr_url": body.PRURL}
			if resolution != nil {
				// Audit log carries the prose so the closure's
				// rationale surfaces in the audit timeline even before
				// the resolution-rendering UI lands (warp#2909).
				auditMeta["resolution"] = *resolution
			}
			return auditMeta
		})
	if writeClaimError(w, err) {
		return
	}
	// warp#12678: persist the typed completion report for pipeline_job
	// items. The status→done transition already committed; this is a
	// supplementary write that enriches the row with state/outputs/trace.
	// A failure here is logged but does not un-complete the item — the
	// report is best-effort relative to the lifecycle transition.
	if current.Type == items.TypePipelineJob && body.State != nil {
		// warp#1913: merge trace_bundle into the trace JSONB so both
		// ride on the completion_trace column without a new column.
		if body.TraceBundle != nil {
			body.Trace = mergeTraceBundle(body.Trace, body.TraceBundle)
		}
		if err := h.Store.SetPipelineCompletion(r.Context(), id, *body.State, body.Outputs, body.Trace); err != nil {
			// Staff review finding HIGH-2: log the error so a DB blip
			// (item done but no completion data) is observable. The
			// lifecycle transition already committed; this is best-effort
			// enrichment, not a rollback trigger.
			fmt.Fprintf(os.Stderr, "SetPipelineCompletion failed for item %s: %v\n", id, err)
		}
		if updated, err := h.Store.Get(r.Context(), id); err == nil {
			it = updated
		}
	}
	// fromStatus is the pre-flight row's actual status — in_progress or
	// its parked sibling awaiting_merge (warp#12463) — so the completed
	// event's from→to transition tells the truth on the tally path.
	h.afterComplete(r, it, actor, string(current.Status), body)
	httpshared.WriteJSON(w, http.StatusOK, it)
}

// completeForce runs the admin-scope force-close path (warp#3075 part
// B). Gate order: admin-scope, then reason ≥ 20 runes, then the
// (still-defended) "row is not already terminal" invariant the SQL
// preserves via CompleteAdmin's `status NOT IN ('done','cancelled')`
// filter. Every accepted force writes one warp_audit row
// (action=complete_force) and one ~/.gyrum/claim-overrides.log row
// (kind=force-complete-bypass) so the operator-facing timeline carries
// the discriminator distinct from claim / release force events.
func (h *Handlers) completeForce(w http.ResponseWriter, r *http.Request, id string, current items.Item, actor string, body completeBody, resolution *string) {
	if !h.admitForceComplete(w, r, current, actor, body) {
		return
	}
	// Route the force-complete mutation and its "complete_force" audit
	// row through the in-tx chokepoint (warp#8502). The override-log row
	// the admit gate writes is a SEPARATE operator-facing surface and
	// stays out of this transaction.
	it, err := h.Store.CompleteAdminAudited(h.auditedCtx(r), h.txWriter(), id,
		body.PRURL, body.PreviewURL, resolution, "complete_force", func() any {
			auditMeta := map[string]any{
				"pr_url":             body.PRURL,
				"force":              true,
				"reason":             body.Reason,
				"from_status":        string(current.Status),
				"claimed_by_at_call": claimedByLabel(current),
			}
			if resolution != nil {
				auditMeta["resolution"] = *resolution
			}
			return auditMeta
		})
	if err != nil {
		if errors.Is(err, items.ErrInitiativeCompletionContractMissing) {
			writeInitiativeCompletionRefusal(w)
			return
		}
		if errors.Is(err, items.ErrConflict) {
			// CompleteAdmin's SQL refuses already-terminal rows so a
			// force can never silently undo a prior `done` /
			// `cancelled` closure. Surface the specific reason for
			// symmetry with the standard path's diagnostic body.
			writeCompleteConflict(w, current, terminalConflictReason(current))
			return
		}
		httpshared.WriteError(w, http.StatusInternalServerError, "claim_failed")
		return
	}
	h.afterComplete(r, it, actor, string(current.Status), body)
	httpshared.WriteJSON(w, http.StatusOK, it)
}

// admitForceComplete validates the admin-scope + ≥20-char-reason gate
// for the force-close path and writes the operator-side audit row
// when the gate admits. Returns false (response already written) for
// every refusal: 403 force_requires_admin for non-admin tokens, 400
// invalid_force_reason for short reasons. Mirrors the gateRelease
// shape so a reader who knows one verb knows the other.
func (h *Handlers) admitForceComplete(w http.ResponseWriter, r *http.Request, current items.Item, actor string, body completeBody) bool {
	id, _ := auth.FromContext(r.Context())
	if id.Scope != auth.ScopeAdmin {
		h.logAudit(r.Context(), current.ID, actor, "complete_force_denied",
			map[string]any{"reason": "force_requires_admin", "scope": string(id.Scope)})
		httpshared.WriteErrorDetails(w, http.StatusForbidden, "forbidden",
			map[string]any{"reason": "force_requires_admin"})
		return false
	}
	if len([]rune(body.Reason)) < minForceReasonLen {
		h.logAudit(r.Context(), current.ID, actor, "complete_force_denied",
			map[string]any{"reason": "invalid_force_reason", "min_length": minForceReasonLen})
		httpshared.WriteErrorDetails(w, http.StatusBadRequest, "invalid_force_reason",
			map[string]any{"min_length": minForceReasonLen})
		return false
	}
	writer := h.ClaimOverride
	if writer == nil {
		writer = &audit.ClaimOverrideWriter{}
	}
	ticket := fmt.Sprintf("warp#%d", current.Number)
	if err := writer.Write(audit.ClaimOverrideEvent{
		Ticket: ticket,
		Agent:  body.AgentName,
		Actor:  actor,
		Reason: body.Reason,
		Kind:   "force-complete-bypass",
	}); err != nil {
		// Audit failures are operationally important but MUST NOT
		// block the close — the operator's intent is recorded in the
		// per-item warp_audit row (action=complete_force) the parent
		// writes on success. Mirror the warp#2421 / warp#2917 contract.
		log.Printf("complete: override audit write failed for %s: %v", ticket, err)
	}
	return true
}

// afterComplete fires the substrate-correctness hooks that ride every
// successful close (standard or forced): affinity-lifecycle clear,
// parent-epic cascade walk, and the warp#1368 ticket-event emit.
// fromStatus is the row's status BEFORE the mutation so the timeline
// shows `ready → done` for a force-close and `in_progress → done` for
// the standard close.
func (h *Handlers) afterComplete(r *http.Request, it items.Item, actor, fromStatus string, body completeBody) {
	h.recordAffinityOnComplete(r.Context(), it, body.AgentName)
	h.cascadeOnComplete(r.Context(), it, actor, body.PRURL)
	completeMeta := map[string]any{}
	if body.PRURL != nil {
		completeMeta["pr_url"] = *body.PRURL
	}
	emitTicketEventWithAgent(r, h.Events, it.ID, body.AgentName,
		ticketevents.EventCompleted, fromStatus, string(it.Status), completeMeta)
}

// completeConflictReason classifies why a non-force /complete cannot
// proceed against `current`. Returns "" when the row meets the
// (status IN ('in_progress','awaiting_merge') AND claimed_by=actor)
// invariant the Store.Complete SQL enforces; otherwise returns the
// most specific reason token so an operator can distinguish "ticket
// isn't claimed yet" from "you're not the claimer" from "ticket
// already done". awaiting_merge is the review-webhook-parked sibling
// of in_progress (warp#1162): the claim still holds, so the claimer
// close — the drain worker's tally, warp#12456 — must admit it
// (warp#12463).
//
// Pre-flight detection from the already-fetched row admits a TOCTOU
// race against the canonical SQL UPDATE: a row that flips between
// Get and Complete will still surface via writeClaimError's flat
// state_conflict 409. The pre-flight is purely diagnostic — when it
// fires the SQL would have refused anyway. The exact-shape ground
// truth lives in the SQL filter; this helper exists to name the
// failure for the operator.
//
// regression: warp#3075
func completeConflictReason(current items.Item, actor string) string {
	switch current.Status {
	case items.StatusDone:
		return "already_done"
	case items.StatusCancelled:
		return "already_cancelled"
	case items.StatusReady:
		return "not_claimed"
	case items.StatusBlocked:
		return "blocked"
	case items.StatusInProgress, items.StatusAwaitingMerge:
		if current.ClaimedBy == nil || *current.ClaimedBy != actor {
			return "not_claimer"
		}
	}
	return ""
}

// terminalConflictReason names the specific terminal status when the
// force-complete path hits CompleteAdmin's `NOT IN ('done',
// 'cancelled')` guard. Pre-warp#3075 the flat state_conflict body
// gave the operator no signal whether the ticket was already-done
// (idempotent retry territory) or cancelled (operator-intent we must
// not undo). Falls back to "already_terminal" on the unreachable
// branch where the SQL refused but the row is somehow neither done
// nor cancelled — defensive, since CompleteAdmin's filter only fires
// against those two states.
func terminalConflictReason(current items.Item) string {
	switch current.Status {
	case items.StatusDone:
		return "already_done"
	case items.StatusCancelled:
		return "already_cancelled"
	}
	return "already_terminal"
}

// writeCompleteConflict renders the structured 409 body for a /complete
// state_conflict. Always carries `reason` + `status`; `claimed_by` is
// included when the row is held by someone (the not_claimer case
// benefits the most — the caller sees who currently holds the lease).
// `recovery` points the caller at the admin-force escape hatch so the
// next round-trip can skip a payload-shape exploration.
func writeCompleteConflict(w http.ResponseWriter, current items.Item, reason string) {
	details := map[string]any{
		"reason": reason,
		"status": string(current.Status),
	}
	if current.ClaimedBy != nil {
		details["claimed_by"] = *current.ClaimedBy
	}
	if reason != "already_done" && reason != "already_cancelled" {
		details["recovery"] = map[string]any{
			"verb": "POST /api/v1/items/{id}/complete",
			"body": map[string]any{
				"force":  true,
				"reason": fmt.Sprintf("<≥%d chars naming why this close must bypass the standard claimer gate (admin scope required)>", minForceReasonLen),
			},
		}
	}
	httpshared.WriteErrorDetails(w, http.StatusConflict, "state_conflict", details)
}

// claimedByLabel returns the row's current claimer label or empty
// string when unclaimed. Helper because the audit-row map literal
// otherwise needs a 3-line if/else inline at every call site.
func claimedByLabel(current items.Item) string {
	if current.ClaimedBy == nil {
		return ""
	}
	return *current.ClaimedBy
}

// cascadeOnComplete fires the warp#1841 substrate-correctness walk:
// when a /complete closes a child of an EPIC, the EPIC auto-closes
// once the last sibling lands instead of staying stuck in_progress.
//
// Errors are logged but never unwind the /complete. The descendant
// has already succeeded by the time we reach here, and the cascade
// is a substrate-correctness mechanism, not a gate on the parent
// verb. One audit row is written per ancestor visited so an
// operator can trace the chain without re-deriving from item state.
//
// On every cascade close, ClearAffinityForParent fires for the
// newly-terminal ancestor so the dispatcher (warp#1237 / ADR-131
// Phase B) does not route fresh agents to a now-closed lane —
// symmetric with the same call recordAffinityOnComplete makes for
// the descendant's own terminal transition.
func (h *Handlers) cascadeOnComplete(ctx context.Context, closed items.Item, closer string, prURL *string) {
	if h.AncestorCloser == nil {
		log.Printf("cascade walk on /complete unavailable: descendant=%s: terminal service not configured", closed.ID)
		return
	}
	pr := ""
	if prURL != nil {
		pr = *prURL
	}
	events, err := h.AncestorCloser.Cascade(ctx, autotally.AncestorRequest{
		Closed: closed, Caller: closer, RequestedBy: closer, PRURL: pr,
	})
	if err != nil {
		log.Printf("cascade walk on /complete failed: descendant=%s: %v", closed.ID, err)
	}
	for _, e := range events {
		if e.Action == items.ActionClosed {
			if err := h.Store.ClearAffinityForParent(ctx, e.ParentID); err != nil {
				log.Printf("cascade affinity-clear: parent=%s: %v", e.ParentID, err)
			}
		}
	}
}

// recordAffinityOnComplete fires the warp #1237 / ADR-131 Phase A
// lifecycle hook on a successful /complete. Two operations:
//
//  1. The completed item *itself* now sits in `done` (terminal). If
//     other agents had earned affinity to this item (because it was
//     a parent epic), cascade-clear those rows so fresh agents are
//     not routed to a now-closed lane.
//
//  2. If the completed item has a non-null parent_id and the caller
//     supplied an agent identity, upsert a (agent, parent_id,
//     now()+10min) affinity row so the dispatcher can warm-route
//     the next /warp-ready call.
//
// Errors are logged but never returned — affinity is a soft signal
// and MUST NOT make /complete fail. The parent verb has already
// succeeded by the time we get here.
func (h *Handlers) recordAffinityOnComplete(ctx context.Context, it items.Item, agentName string) {
	// Cascade-clear any affinity rows pointing at *this* item — the
	// completed row is now terminal and conferring affinity at it
	// would route fresh agents to a dead lane.
	if err := h.Store.ClearAffinityForParent(ctx, it.ID); err != nil {
		log.Printf("affinity cascade clear (parent terminal): %v", err)
	}
	if it.ParentID == nil || *it.ParentID == "" {
		// Regular ticket (no parent) — no affinity to confer.
		return
	}
	expiresAt := time.Now().Add(items.AffinityDefaultDuration)
	if err := h.Store.RecordAffinity(ctx, agentName, *it.ParentID, expiresAt); err != nil {
		log.Printf("affinity record on complete: %v", err)
	}
}

// block — POST /api/v1/items/{id}/block.
func (h *Handlers) block(w http.ResponseWriter, r *http.Request) {
	var body blockBody
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		httpshared.WriteError(w, http.StatusBadRequest, "invalid_json")
		return
	}
	if body.Reason == "" {
		httpshared.WriteError(w, http.StatusBadRequest, "reason_required")
		return
	}
	if body.BlockedReason != nil {
		if !items.ValidBlockedReasonClass(body.BlockedReason.Class) {
			httpshared.WriteError(w, http.StatusBadRequest, "invalid_blocked_reason_class")
			return
		}
		if strings.TrimSpace(body.BlockedReason.ResponsibleOwner) == "" {
			httpshared.WriteError(w, http.StatusBadRequest, "blocked_responsible_owner_required")
			return
		}
		if body.BlockedReason.Class == items.BlockedReviewPending && body.BlockedReason.NextReviewAt == nil {
			httpshared.WriteError(w, http.StatusBadRequest, "blocked_review_time_required")
			return
		}
	}
	id, _, ok := resolveItemID(w, r, h.Store)
	if !ok {
		return
	}
	actor := callerLabel(r)
	// Route the block mutation and its "block" audit row through the
	// in-tx chokepoint (warp#8502). The ticket event below is a
	// post-commit best-effort emit and stays on the pool path.
	it, err := h.Store.BlockAudited(h.auditedCtx(r), h.txWriter(), id, actor, body.Reason, body.BlockedReason,
		func() any { return map[string]any{"reason": body.Reason, "blocked_reason_detail": body.BlockedReason} }, body.BlockedBy...)
	if httpshared.WriteDependencyError(w, err) || writeClaimError(w, err) {
		return
	}
	// Auto-emit `blocked` ticket event (warp#1368 / EPIC warp#1316).
	// Reason rides metadata so an operator reading the timeline sees
	// what blocked the ticket without a follow-up audit query.
	emitTicketEvent(r, h.Events, id, ticketevents.EventBlocked,
		"", string(it.Status), map[string]any{"reason": body.Reason})
	httpshared.WriteJSON(w, http.StatusOK, it)
}

// unblockBody is the body shape for POST /unblock. The note is optional
// — operators or agents who clear a blocker may want to record why, but
// requiring it would block the trivial "the precondition fixed itself"
// recovery path the endpoint exists to enable.
type unblockBody struct {
	Note string `json:"note"`
}

// unblock — POST /api/v1/items/{id}/unblock.
//
// The symmetric inverse of /block. Any agent-scope caller can flip a
// `blocked` row back to `ready`; the original claimer is irrelevant
// because Block already cleared `claimed_by`. Pre-condition is
// `status=blocked` — anything else returns 409 state_conflict so a
// concurrent unblock or a never-blocked item surfaces clearly.
//
// Note is optional but written to the audit row so the unblock leaves
// the same kind of forensic trail Block does.
func (h *Handlers) unblock(w http.ResponseWriter, r *http.Request) {
	var body unblockBody
	// Body is optional — empty body is the trivial "blocker resolved"
	// case. Decode errors are swallowed so a missing/invalid body
	// doesn't gate the recovery path; note simply stays empty.
	_ = json.NewDecoder(r.Body).Decode(&body)
	id, _, ok := resolveItemID(w, r, h.Store)
	if !ok {
		return
	}
	actor := callerLabel(r)
	it, err := h.Store.Unblock(r.Context(), id)
	if writeClaimError(w, err) {
		return
	}
	h.logAudit(r.Context(), id, actor, "unblock", map[string]any{"note": body.Note})
	// Auto-emit `unblocked` ticket event (warp#1368 / EPIC warp#1316).
	// Note rides metadata when supplied; absent note keeps the field
	// empty (the trivial "blocker resolved" recovery surface).
	unblockMeta := map[string]any{}
	if body.Note != "" {
		unblockMeta["note"] = body.Note
	}
	emitTicketEvent(r, h.Events, id, ticketevents.EventUnblocked,
		"blocked", string(it.Status), unblockMeta)
	httpshared.WriteJSON(w, http.StatusOK, it)
}

// healthBody is the request shape for POST /api/v1/items/{id}/health.
//
// Out-of-band probes call this to report whether the pipeline (the
// row identified by {id}) is currently healthy. `passed=true` updates
// health_last_passed_at to checked_at (or now() if checked_at is
// missing); `passed=false` is recorded in the audit row but does NOT
// touch the timestamp, so the 24h staleness rule eventually fires
// and downstream claims start refusing on their own — exactly the
// failure mode the enforcement-gates epic wants surfaced.
type healthBody struct {
	Passed    bool       `json:"passed"`
	CheckedAt *time.Time `json:"checked_at,omitempty"`
	Details   string     `json:"details,omitempty"`
}

// health — POST /api/v1/items/{id}/health (epic #273 / migration 012).
//
// Records a pipeline health probe. Only kind=pipeline rows make
// semantic sense here, but the route does NOT 400 on a non-pipeline
// row — it records the audit row regardless so the operator can spot
// misrouted probes via the audit trail. The /claim handler only
// consults health_last_passed_at on kind=pipeline depends_on entries,
// so a stray timestamp on a ticket is harmless.
func (h *Handlers) health(w http.ResponseWriter, r *http.Request) {
	var body healthBody
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		httpshared.WriteError(w, http.StatusBadRequest, "invalid_json")
		return
	}
	id, _, ok := resolveItemID(w, r, h.Store)
	if !ok {
		return
	}
	actor := callerLabel(r)
	now := time.Now()
	checkedAt := now
	if body.CheckedAt != nil {
		checkedAt = *body.CheckedAt
		// Clamp future timestamps to now() — Lin (security review)
		// caught that an unclamped future checked_at lets an agent-
		// scope token mark a pipeline "healthy" decades into the
		// future, permanently bypassing the 24h staleness rule the
		// enforcement-gates epic was designed around. We allow up
		// to a small skew (5min) to absorb clock drift between
		// probe hosts and the API server, then clamp anything
		// further into the future. Past timestamps are still
		// honoured because retrospective reporting (probe ran at
		// T-2min, posting at T) is a legitimate flow.
		const maxClockSkew = 5 * time.Minute
		if checkedAt.After(now.Add(maxClockSkew)) {
			checkedAt = now
		}
	}
	if body.Passed {
		if err := h.Store.MarkHealthPassed(r.Context(), id, checkedAt); err != nil {
			if errors.Is(err, items.ErrNotFound) {
				httpshared.WriteError(w, http.StatusNotFound, "not_found")
				return
			}
			httpshared.WriteError(w, http.StatusInternalServerError, "health_failed")
			return
		}
	}
	h.logAudit(r.Context(), id, actor, "health", map[string]any{
		"passed":     body.Passed,
		"checked_at": checkedAt,
		"details":    body.Details,
	})
	httpshared.WriteJSON(w, http.StatusOK, map[string]any{
		"id":         id,
		"passed":     body.Passed,
		"checked_at": checkedAt,
	})
}

// release — POST /api/v1/items/{id}/release.
//
// Permission model (warp#2917): a release call is admitted on EITHER of
//
//   - the caller's label matches `claimed_by` on the row (the standard
//     cooperative-handoff path: the agent that holds the lease drops
//     it). The SQL store enforces this via a `claimed_by=$2` filter; a
//     mismatch surfaces as ErrConflict (no rows updated).
//
//   - the request body carries `force: true` AND a `reason` of ≥ 20
//     chars. This is the audited operator-side bypass for the rare
//     "active agent is unreachable but the lease has not yet expired"
//     case (e.g. the agent's heartbeat process crashed, but the lease
//     still has minutes left). Force routes through Store.ReleaseAdmin
//     which omits the claimed_by filter; the handler writes one
//     ClaimOverrideEvent row to ~/.gyrum/claim-overrides.log naming the
//     operator + reason, mirroring the warp#2421 force-claim audit
//     contract.
//
// Pre-warp#2917 the handler returned 409 state_conflict on a non-
// claimer release because the SQL filter was the ONLY check. The
// CLAUDE.md doc said "403 not-the-claimer on complete/release" — that
// doc-vs-code drift is the structural failure this ticket retires. The
// handler now loads the row first, gates explicitly on
// (caller == claimer || force-bypass), and returns 403 forbidden with a
// `reason: not_claimer` body when neither admits. Every wrong-claimer
// release writes an `release_denied` (refused) or `release_force`
// (admitted) audit row so the cleanup-vs-rogue case is diagnosable from
// the timeline. The SQL filter is retained as a defense-in-depth
// backstop (warp#2917 retro / ADR-083 multi-layer rule).
//
// Affinity-lifecycle hook (warp #1237 / ADR-131 Phase A): on
// successful release the agent is signalling "I'm idle now", so
// every affinity row keyed on this agent_id is cleared. The body's
// agent_name is read leniently — empty / missing falls through to
// a no-op clear (the Store helper short-circuits on empty input).
//
// Idempotency (warp#3965): a release call on an already-unclaimed row
// returns 200 OK with the current row state. Desired state matches
// actual state; no DB mutation, no audit row. Distinct from "claimed
// by ANOTHER agent" which still returns 403 not_claimer.
//
// regression: warp#2917, warp#3965
func (h *Handlers) release(w http.ResponseWriter, r *http.Request) {
	body := readReleaseBody(r)
	agentName := body.AgentName
	writeCtx, _, valid := h.leaseWriteContext(w, r, agentName, body.Force)
	if !valid {
		return
	}
	id, current, ok := resolveItemID(w, r, h.Store)
	if !ok {
		return
	}
	actor := callerLabel(r)
	// Load the row so we can compare claimed_by against actor BEFORE
	// the SQL mutation. The handler-level check is the canonical gate;
	// the WHERE filter on Store.Release is defense-in-depth.
	it, ok := h.ensureItem(w, r, id, current)
	if !ok {
		return
	}
	// Idempotent no-op short-circuit (warp#3965). The release verb's
	// contract is "ensure the item is not claimed by me." If the row is
	// already unclaimed by anyone (claimed_by IS NULL — the post-complete,
	// post-cancel, post-prior-release shape) then the caller's desired
	// state already matches the actual state; REST idempotency convention
	// says this is a 200 OK no-op rather than a 403 not_claimer refusal.
	//
	// Pre-warp#3965 this path produced a 403 with a recovery hint pointing
	// at the audited force-release endpoint, forcing well-behaved retry /
	// cleanup loops to either escalate (the wrong shape) or pre-GET-then-
	// branch (extra round-trip). Neither shape is recovery from a real
	// conflict; both fall out of treating an idempotent verb as one with
	// strict ownership semantics.
	//
	// The audited force-release path (force:true + reason:≥20 chars) is
	// preserved unchanged for the genuine "claimed by another agent whose
	// heartbeat is dead but lease hasn't yet expired" recovery case; this
	// branch only fires when no one holds the row.
	//
	// No audit row is written because no state mutation happens — the
	// audit log records actions, not negative-space confirmations.
	if it.ClaimedBy == nil {
		httpshared.WriteJSON(w, http.StatusOK, it)
		return
	}
	allowed, forced, gateErr := h.gateRelease(w, r, it, body, actor)
	if gateErr {
		return
	}
	auditAction := "release"
	if forced {
		auditAction = "release_force"
	}
	// Capture the pre-mutation claimer for the audit details before the
	// release clears it; the chokepoint commits the row and this audit
	// row on one transaction (warp#8502).
	claimedAtCall := it.ClaimedBy
	detailsFn := func() any { return releaseAuditDetails(body, claimedAtCall) }
	var (
		updated items.Item
		err     error
	)
	if forced {
		updated, err = h.Store.ReleaseAdminAudited(h.auditedCtx(r), h.txWriter(), id, auditAction, detailsFn)
	} else {
		_ = allowed // standard claimer path
		updated, err = h.Store.ReleaseAudited(writeCtx, h.txWriter(), id, actor, auditAction, detailsFn)
	}
	if writeClaimError(w, err) {
		return
	}
	// warp#10034: stamp the caller's claim refusal AFTER the release
	// commits, on the standard claimer path only. Ordering matters:
	// the CLAIM-side SQL (claimUpdate + the takeover variants) clears
	// claim_refusal on every claim, and nothing between this release
	// and the next claim resets it — so a post-release stamp survives
	// exactly until the row is next claimed, which is the bench window
	// claim-next's claimableRefusalPredicate keys on. The bench is
	// row-global (the agent identity only drives the warp#7683 decay
	// count), and because claim clears the count each cycle this path
	// re-benches at the 1h rung rather than escalating — sufficient to
	// break the 30s starve loop this exists for. Fire-and-forget like
	// every other SetClaimRefusal call site: a failed stamp must not
	// fail the release the caller already earned.
	if reason := strings.TrimSpace(body.ClaimRefusalReason); reason != "" && !forced {
		refusingAgent := agentName
		if refusingAgent == "" {
			refusingAgent = actor
		}
		h.Store.SetClaimRefusal(r.Context(), id, reason, refusingAgent)
	}
	if err := h.Store.ClearAffinityForAgent(r.Context(), agentName); err != nil {
		log.Printf("affinity clear on release: %v", err)
	}
	// Auto-emit `released` ticket event (warp#1368 / EPIC warp#1316).
	emitTicketEventWithAgent(r, h.Events, id, agentName,
		ticketevents.EventReleased, "in_progress", string(updated.Status), nil)
	httpshared.WriteJSON(w, http.StatusOK, updated)
}

// gateRelease runs the warp#2917 permission gate. Returns
// (allowed, forced, errWritten):
//
//   - allowed=true,  forced=false → caller is the active claimer; proceed
//     via the standard Store.Release path.
//   - allowed=true,  forced=true  → caller passed the audited
//     `force:true + reason:<≥20 chars>` bypass; proceed via
//     Store.ReleaseAdmin.
//   - allowed=false, errWritten=true → 403 forbidden (or 400 invalid
//     force reason) has been written; caller MUST stop processing.
//
// Every wrong-claimer call lands one audit row: `release_denied` when
// the bypass is missing/invalid, `release_force` when the bypass fires
// (the latter is written by the parent handler after the mutation
// succeeds, so this gate only writes the deny case). The override is
// recorded to ~/.gyrum/claim-overrides.log via the same
// ClaimOverrideWriter the warp#2421 force-claim path uses, so the
// operator-facing audit lives in one tab-separated file regardless of
// which lifecycle verb fired.
//
// regression: warp#2917
func (h *Handlers) gateRelease(w http.ResponseWriter, r *http.Request, it items.Item, body releaseBody, actor string) (bool, bool, bool) {
	claimer := ""
	if it.ClaimedBy != nil {
		claimer = *it.ClaimedBy
	}
	if claimer != "" && claimer == actor {
		return true, false, false
	}
	// Caller is NOT the active claimer. Path admits only via the
	// audited force-bypass.
	if !body.Force {
		h.logAudit(r.Context(), it.ID, actor, "release_denied", map[string]any{
			"reason":     "not_claimer",
			"claimed_by": claimer,
		})
		httpshared.WriteErrorDetails(w, http.StatusForbidden, "forbidden", map[string]any{
			"reason":     "not_claimer",
			"claimed_by": claimer,
			"recovery": map[string]any{
				"verb": "POST /api/v1/items/{id}/release",
				"body": map[string]any{
					"force":  true,
					"reason": fmt.Sprintf("<≥%d chars naming why this lease must be cleared by a non-claimer (e.g. heartbeat-dead agent recovery)>", minForceReasonLen),
				},
			},
		})
		return false, false, true
	}
	if len([]rune(body.Reason)) < minForceReasonLen {
		h.logAudit(r.Context(), it.ID, actor, "release_denied", map[string]any{
			"reason":     "invalid_force_reason",
			"claimed_by": claimer,
			"min_length": minForceReasonLen,
		})
		httpshared.WriteErrorDetails(w, http.StatusBadRequest, "invalid_force_reason",
			map[string]any{"min_length": minForceReasonLen})
		return false, false, true
	}
	// Force bypass admitted. Write the operator-attested override row
	// to ~/.gyrum/claim-overrides.log with kind="force-release-bypass"
	// so a reader can grep this discriminator distinct from warp#2421
	// force-claim rows.
	writer := h.ClaimOverride
	if writer == nil {
		writer = &audit.ClaimOverrideWriter{}
	}
	ticket := fmt.Sprintf("warp#%d", it.Number)
	if err := writer.Write(audit.ClaimOverrideEvent{
		Ticket: ticket,
		Agent:  body.AgentName,
		Actor:  actor,
		Reason: body.Reason,
		Kind:   "force-release-bypass",
	}); err != nil {
		// Audit failures are operationally important but MUST NOT block
		// the release — the operator's intent is recorded inline in the
		// per-item warp_audit row via releaseAuditDetails (action=
		// release_force). Mirror the warp#2421 contract.
		log.Printf("release: override audit write failed for %s: %v", ticket, err)
	}
	return true, true, false
}

// releaseBody is the optional /release request body. AgentName lets
// the affinity-clear hook key on the per-agent identity (warp#1163);
// Force + Reason are the warp#2917 audited bypass for the non-claimer
// release path. Empty body decodes to the zero-value struct so the
// pre-warp#2917 wire shape (no body, claimer-only release) round-trips
// unchanged through the standard claimer path.
type releaseBody struct {
	AgentName string `json:"agent_name,omitempty"`
	// Force, when true with a Reason of ≥ 20 chars, admits a release
	// even when the caller's label doesn't match the row's claimed_by.
	// Default false keeps the claimer-only contract (the canonical
	// cooperative-handoff path).
	Force bool `json:"force,omitempty"`
	// Reason is the operator-supplied bypass justification. ≥ 20 chars
	// required when Force is true; the handler returns 400
	// `invalid_force_reason` otherwise so the operator can't issue a
	// silent bypass.
	Reason string `json:"reason,omitempty"`
	// ClaimRefusalReason, when non-empty on a standard claimer release,
	// stamps a server-side claim refusal (Store.SetClaimRefusal) AFTER
	// the release commits — so a supervisor's failed-spawn cooldown is
	// visible to claim-next's refusal bench instead of living only in
	// the supervisor's memory (warp#10034). Pre-fix, claim-next
	// re-offered the same cooled-down row every cycle and the supervisor
	// instantly re-released it (`cooldown_skipped
	// reason=server_picked_cooldown`), starving the slot of any other
	// work for the whole cooldown window (the warp#9860 incident).
	// Ignored on the forced (admin-override) path — an operator prying a
	// claim off a dead agent is not refusing the work — and on the
	// idempotent already-unclaimed no-op path.
	ClaimRefusalReason string `json:"claim_refusal_reason,omitempty"`
}

// readReleaseBody decodes the optional /release request body. Same
// lenient-decode contract as readClaimBody / ReadAgentName: an empty or
// malformed body returns the zero-value struct so legacy callers fall
// through to "no agent identity, no force, claimer-only" behaviour.
// AgentName is whitespace-trimmed so the affinity-clear hook compares
// against a canonical form.
func readReleaseBody(r *http.Request) releaseBody {
	var body releaseBody
	if r.Body == nil {
		return body
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	body.AgentName = strings.TrimSpace(body.AgentName)
	return body
}

// releaseAuditDetails returns the structured audit-log payload for a
// /release call. Includes agent_name when present (matches the warp#1163
// claim audit shape) and force / reason / claimed_by_at_call when the
// bypass fired so a reader of the per-item timeline can reconstruct
// WHO held the lease at the moment the operator overrode.
func releaseAuditDetails(body releaseBody, claimedBy *string) any {
	if body.AgentName == "" && !body.Force &&
		strings.TrimSpace(body.ClaimRefusalReason) == "" {
		return nil
	}
	out := map[string]any{}
	if body.AgentName != "" {
		out["agent_name"] = body.AgentName
	}
	if body.Force {
		out["force"] = true
		out["reason"] = body.Reason
		if claimedBy != nil && *claimedBy != "" {
			out["claimed_by_at_call"] = *claimedBy
		}
	}
	// warp#10034: record the stamped refusal on the release audit row so
	// the per-item timeline shows WHY the row was benched (a failed-spawn
	// cooldown release reads differently from a plain handoff).
	if reason := strings.TrimSpace(body.ClaimRefusalReason); reason != "" && !body.Force {
		out["claim_refusal_reason"] = reason
	}
	return out
}

// cancel — POST /api/v1/items/{id}/cancel.
//
// Resolves the row first so the per-item permission matrix in
// canCancel can inspect tags + creator + status before deciding.
// Agent-scope tokens may cancel their own items, items tagged for
// housekeeping (kind:stub|test|incident-followup), items carrying
// `meta:auto-cancellable:true`, or blocked items with a
// `superseded:*` tag — see cancelperm.go for the full matrix.
//
// Every cancel — whether admitted or denied — writes one audit row
// carrying the caller label and a `reason` field naming the matrix
// clause that admitted the call, so the timeline records WHY the
// cancel was permitted (admin override vs. agent housekeeping vs.
// supersession cleanup).
//
// warp#14832: the request may carry an optional {"reason": "..."}
// body. The caller-supplied motive persists on the audit row as a
// distinct `caller_reason` field (the matrix clause keeps `reason`)
// and rides the cancel_requested ticket-event metadata, so provenance
// like "duplicate flood — warp#NNNN" survives on the timeline instead
// of being dropped on the floor.

// CancelReasonMaxBytes caps the caller-supplied cancel reason at 4 KiB,
// mirroring ResolutionMaxBytes — a wire-edge guard, not a storage
// invariant, so a future cap amendment is a one-line handler change.
const CancelReasonMaxBytes = 4096

// cancelBody is the optional body shape for POST /items/{id}/cancel.
type cancelBody struct {
	Reason string `json:"reason"`
	// Final asks for an in_progress item to be ended when its holder
	// releases it, instead of handed back to ready (warp#17310).
	Final bool `json:"final"`
}

func (h *Handlers) cancel(w http.ResponseWriter, r *http.Request) {
	id, current, ok := resolveItemID(w, r, h.Store)
	if !ok {
		return
	}
	var body cancelBody
	if r.Body != nil {
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil && !errors.Is(err, io.EOF) {
			httpshared.WriteError(w, http.StatusBadRequest, "invalid_json")
			return
		}
	}
	callerReason := strings.TrimSpace(body.Reason)
	if len(callerReason) > CancelReasonMaxBytes {
		httpshared.WriteErrorDetails(w, http.StatusBadRequest, "reason_too_long",
			map[string]any{"max_bytes": CancelReasonMaxBytes})
		return
	}
	actor := callerLabel(r)
	if !h.gateCancel(w, r, id, current, actor) {
		return
	}
	cancelReason := cancelReasonFromContext(r, current)
	details := map[string]any{"reason": cancelReason}
	if callerReason != "" {
		details["caller_reason"] = callerReason
	}
	if body.Final {
		details["final"] = true
	}
	// Route the cancel mutation and its audit row through the in-tx
	// chokepoint (warp#8502). actionFn branches the audit verb on the
	// post-mutation state INSIDE the transaction: an immediate ready/
	// blocked transition gets `cancelled`, a cooperative in_progress
	// flag-flip gets `cancel_requested` (the agent follows up with its
	// own release/complete row when it unwinds).
	it, err := h.Store.RequestCancelAudited(h.auditedCtx(r), h.txWriter(), id, body.Final,
		func(after items.Item) (string, any) {
			action := "cancelled"
			if after.Status == items.StatusInProgress {
				action = "cancel_requested"
			}
			return action, details
		})
	if httpshared.WriteInitiativeExecutionError(w, err) {
		return
	}
	if errors.Is(err, items.ErrNotFound) {
		httpshared.WriteError(w, http.StatusNotFound, "not_found")
		return
	}
	if errors.Is(err, items.ErrConflict) {
		// Item is already terminal (done / cancelled). Cancelling a
		// done row is meaningless; cancelling an already-cancelled
		// row is the idempotency surface — both surface as 409 so
		// callers can distinguish "no-op" from "succeeded".
		httpshared.WriteError(w, http.StatusConflict, "state_conflict")
		return
	}
	if err != nil {
		httpshared.WriteError(w, http.StatusInternalServerError, "cancel_failed")
		return
	}
	// Auto-emit `cancel_requested` ticket event (warp#1368 / EPIC
	// warp#1316). Sister to warp#1342 (agents stall after review-pr)
	// — the timeline records every cooperative-stop signal so the
	// rate is observable without a separate counter. Fires on both
	// the immediate-cancel and the cooperative-pending paths so
	// downstream readers see the stop signal regardless of whether
	// the agent had picked it up yet.
	emitTicketEvent(r, h.Events, id, ticketevents.EventCancelRequested,
		"", string(it.Status), details)
	// warp#16359: mirror the caller-supplied reason into the comments
	// thread on the terminal path — the one surface every agent reads.
	// The audit row and the ticket event above already carry it, but
	// neither is reliably agent-visible (auto-cancelled rows have shown
	// timelines with only `created`). Fail-soft by contract.
	if it.Status == items.StatusCancelled && h.CancelComments != nil && callerReason != "" {
		if _, err := h.CancelComments.Write(r.Context(), id, actor,
			"cancelled: "+callerReason); err != nil {
			log.Printf("cancel-reason comment mirror for %s: %v", id, err)
		}
	}
	// Affinity cascade (warp #1237 / ADR-131 Phase A): when the row
	// reaches a terminal state (cancelled), cascade-clear every
	// affinity row pointing at it so fresh agents are not routed to
	// a now-closed lane. Cooperative-pending (status still in_progress
	// after RequestCancel sets cancel_requested=true) does NOT cascade
	// — the row is still claimed, the agent is still working, and
	// affinity remains relevant until /complete or /release fires.
	if it.Status == items.StatusCancelled {
		if err := h.Store.ClearAffinityForParent(r.Context(), it.ID); err != nil {
			log.Printf("affinity cascade clear on cancel: %v", err)
		}
	}
	httpshared.WriteJSON(w, http.StatusOK, it)
}

// reopen — POST /api/v1/items/{id}/reopen.
//
// Transitions a terminal (`done` / `cancelled`) ticket back to `ready`
// so the SAME ticket can be re-claimed for PR-2..PR-N of a multi-PR (XL)
// unit of work (warp#4149). Without it, an XL ticket auto-closes on its
// FIRST linked PR merge and every subsequent PR needs a fresh ticket
// plus stacked override flags — the ceremony tax this verb removes.
//
// Scope is the creator/senior shape (canReopen): admin / user can reopen
// anything; an agent can reopen ONLY items it created itself, else 403.
// Reopening a non-terminal row (`ready` / `in_progress` / `blocked`) is
// 409 state_conflict — it is either a no-op (ready) or would clobber a
// live claim (in_progress). A missing id is 404. The successful path
// writes one `reopened` audit row naming the prior terminal state so the
// per-item timeline records who resurrected the ticket.
func (h *Handlers) reopen(w http.ResponseWriter, r *http.Request) {
	id, current, ok := resolveItemID(w, r, h.Store)
	if !ok {
		return
	}
	actor := callerLabel(r)
	priorStatus, ok := h.gateReopen(w, r, id, current, actor)
	if !ok {
		return
	}
	// Route the reopen mutation and its "reopened" audit row through the
	// in-tx chokepoint (warp#8502).
	it, err := h.Store.ReopenAudited(h.auditedCtx(r), h.txWriter(), id, priorStatus,
		func() any { return map[string]any{"prior_status": priorStatus} })
	if httpshared.WriteInitiativeExecutionError(w, err) {
		return
	}
	if errors.Is(err, items.ErrNotFound) {
		httpshared.WriteError(w, http.StatusNotFound, "not_found")
		return
	}
	if errors.Is(err, items.ErrConflict) {
		// Row was non-terminal (ready / in_progress / blocked) — reopen
		// is a no-op (already open) or would clobber a live claim. 409
		// with a reason so the caller distinguishes "I reopened it" from
		// "it was never closed".
		httpshared.WriteErrorDetails(w, http.StatusConflict, "state_conflict",
			map[string]any{"reason": "not_terminal: only done/cancelled tickets can be reopened"})
		return
	}
	if err != nil {
		httpshared.WriteError(w, http.StatusInternalServerError, "reopen_failed")
		return
	}
	httpshared.WriteJSON(w, http.StatusOK, it)
}

// gateReopen loads the item (when the resolver only had a UUID) and runs
// the canReopen matrix. Returns the prior status (for the audit row) and
// true when the caller may proceed; on deny it writes 403 forbidden +
// a `reason` detail and returns false. The deny is audited so a
// mis-scoped reopen attempt is visible in the timeline alongside the
// admitted ones (same shape as gateCancel).
func (h *Handlers) gateReopen(w http.ResponseWriter, r *http.Request, id string, loaded items.Item, actor string) (string, bool) {
	it := loaded
	if it.ID == "" {
		var err error
		it, err = h.Store.Get(r.Context(), id)
		if errors.Is(err, items.ErrNotFound) {
			httpshared.WriteError(w, http.StatusNotFound, "not_found")
			return "", false
		}
		if err != nil {
			httpshared.WriteError(w, http.StatusInternalServerError, "get_failed")
			return "", false
		}
	}
	if it.Kind == items.KindInitiative {
		httpshared.WriteInitiativeExecutionError(w, items.ErrInitiativeNotExecutable)
		return "", false
	}
	caller, _ := auth.FromContext(r.Context())
	perm := canReopen(caller, it)
	if !perm.Allowed {
		h.logAudit(r.Context(), id, actor, "reopen_denied",
			map[string]any{"reason": perm.Reason})
		httpshared.WriteErrorDetails(w, http.StatusForbidden, "forbidden",
			map[string]any{"reason": perm.Reason})
		return "", false
	}
	return string(it.Status), true
}

// gateCancel loads the item (when the resolver only had a UUID) and
// runs the canCancel matrix. Returns true when the caller may
// proceed; on deny it writes 403 forbidden plus a `reason` detail
// (so callers / tests can distinguish "wrong scope" from
// "agent-without-housekeeping-tag") and returns false.
func (h *Handlers) gateCancel(w http.ResponseWriter, r *http.Request, id string, loaded items.Item, actor string) bool {
	it := loaded
	if it.ID == "" {
		var err error
		it, err = h.Store.Get(r.Context(), id)
		if errors.Is(err, items.ErrNotFound) {
			httpshared.WriteError(w, http.StatusNotFound, "not_found")
			return false
		}
		if err != nil {
			httpshared.WriteError(w, http.StatusInternalServerError, "get_failed")
			return false
		}
	}
	if it.Kind == items.KindInitiative {
		httpshared.WriteInitiativeExecutionError(w, items.ErrInitiativeNotExecutable)
		return false
	}
	caller, _ := auth.FromContext(r.Context())
	perm := canCancel(caller, it)
	if !perm.Allowed {
		// Audit the deny so abuse / mis-scoped sweep agents are
		// visible in the timeline alongside the successful cancels.
		h.logAudit(r.Context(), id, actor, "cancel_denied",
			map[string]any{"reason": perm.Reason})
		httpshared.WriteErrorDetails(w, http.StatusForbidden, "forbidden",
			map[string]any{"reason": perm.Reason})
		return false
	}
	stashCancelReason(r, perm.Reason)
	return true
}

// cancelReasonContextKey is the unexported request-context key
// gateCancel uses to thread the matched matrix clause through to the
// post-mutation audit write without changing the handler signature.
type cancelReasonContextKey struct{}

// stashCancelReason mutates the request's context in place so the
// post-mutation audit write can read the matched clause. We mutate
// rather than thread a new request through because the caller (the
// handler) keeps using the original *http.Request for response
// writing — passing two request values around would invite drift.
func stashCancelReason(r *http.Request, reason string) {
	ctx := context.WithValue(r.Context(), cancelReasonContextKey{}, reason)
	*r = *r.WithContext(ctx)
}

// cancelReasonFromContext retrieves the reason gateCancel stashed.
// Falls back to the scope-derived reason if absent (defensive — the
// gate always stashes when it admits).
func cancelReasonFromContext(r *http.Request, _ items.Item) string {
	if v, ok := r.Context().Value(cancelReasonContextKey{}).(string); ok {
		return v
	}
	caller, _ := auth.FromContext(r.Context())
	return "scope:" + string(caller.Scope)
}

// logAudit is the single entrypoint for every claim-lifecycle audit
// row that is NOT bound to a mutation transaction — informational rows
// (`*_denied` / `*_refused`), follow-on best-effort events, and the
// legacy pool path. Swallows writer errors — the mutation already
// happened and the caller shouldn't be asked to retry because logging
// failed. Mutation-coupled audits route through the *Audited store
// methods (warp#8502) so the row and its audit commit atomically; see
// auditedCtx / txWriter.
func (h *Handlers) logAudit(ctx context.Context, itemID, actor, action string, details any) {
	if h.Audit == nil {
		return
	}
	if err := h.Audit.Write(ctx, itemID, actor, action, details); err != nil {
		log.Printf("audit write failed: action=%s item=%s: %v", action, itemID, err)
	}
}

// auditedCtx stamps the caller's label onto the context as the acting
// identity for the in-transaction audit chokepoint (warp#8502). The
// *Audited store methods read it via audit.ActorFromContext and refuse
// an anonymous actor, so a lifecycle mutation can never commit an audit
// row that fails to name who acted. Fail-closed: a missing Identity (a
// routing/middleware misconfiguration) stamps an empty label, which the
// chokepoint rejects rather than committing anonymously.
func (h *Handlers) auditedCtx(r *http.Request) context.Context {
	id, ok := auth.FromContext(r.Context())
	if !ok {
		return audit.WithActor(r.Context(), "")
	}
	return audit.WithActor(r.Context(), id.Label)
}

// txWriter returns the transactional audit writer the chokepoint needs.
// The production audit.Writer (audit.PGWriter) also implements
// audit.TxWriter; a writer that doesn't (a test fake) degrades to a
// Noop so the mutation still commits — the audited store method still
// refuses an anonymous actor, preserving the who-acted guarantee.
func (h *Handlers) txWriter() audit.TxWriter {
	if tw, ok := h.Audit.(audit.TxWriter); ok {
		return tw
	}
	return audit.Noop{}
}

// writeClaimError maps store errors onto HTTP responses and reports
// whether the caller should stop processing.
func writeClaimError(w http.ResponseWriter, err error) bool {
	if err == nil {
		return false
	}
	if httpshared.WriteMergeTrainLeaseError(w, err) {
		return true
	}
	switch {
	case errors.Is(err, items.ErrMergeTrainClaimChanged):
		httpshared.WriteErrorDetails(w, http.StatusConflict, "state_conflict", map[string]any{
			"reason": "merge_train_claim_changed", "lease_invalid": true,
		})
	case errors.Is(err, items.ErrRubricReviewRequired):
		httpshared.WriteErrorDetails(w, http.StatusConflict, "rubric_review_required", map[string]any{"reason": err.Error()})
	case errors.Is(err, items.ErrRubricAuthorityUnavailable):
		httpshared.WriteError(w, http.StatusServiceUnavailable, "rubric_authority_unavailable")
	case errors.Is(err, items.ErrSourceAuthorityUnavailable):
		httpshared.WriteError(w, http.StatusServiceUnavailable, "source_authority_unavailable")
	case errors.Is(err, items.ErrInitiativeCompletionContractMissing):
		writeInitiativeCompletionRefusal(w)
	case errors.Is(err, items.ErrInitiativeNotExecutable):
		writeInitiativeExecutionRefusal(w)
	case errors.Is(err, items.ErrConflict):
		httpshared.WriteError(w, http.StatusConflict, "state_conflict")
	case errors.Is(err, items.ErrNotFound):
		httpshared.WriteError(w, http.StatusNotFound, "not_found")
	case errors.Is(err, items.ErrLoanConflict):
		loansrv.WriteLoanError(w, err)
	default:
		httpshared.WriteError(w, http.StatusInternalServerError, "claim_failed")
	}
	return true
}

func writeInitiativeCompletionRefusal(w http.ResponseWriter) {
	httpshared.WriteErrorDetails(w, http.StatusConflict, items.InitiativeCompletionReason,
		map[string]any{
			"reason":   items.InitiativeCompletionReason,
			"recovery": items.InitiativeCompletionRecovery,
		})
}

func writeInitiativeExecutionRefusal(w http.ResponseWriter) {
	httpshared.WriteErrorDetails(w, http.StatusConflict, items.InitiativeExecutionReason,
		map[string]any{
			"reason":   items.InitiativeExecutionReason,
			"recovery": items.InitiativeExecutionRecovery,
		})
}

// callerLabel extracts the identity label set by auth.Middleware.
// Returns empty string on a bare context — middleware prevents that in
// production but tests occasionally poke handlers directly.
func callerLabel(r *http.Request) string {
	id, _ := auth.FromContext(r.Context())
	return id.Label
}

// isSeniorOnly reports whether the item must NOT be claimed by an
// agent-scope caller (warp#3236). Senior-only is signalled by any of:
//   - tag `manual-only`
//   - tag `needs-senior-agent`
//   - tag `tier:critical`
//   - kind=epic (epics are tracking artefacts, not work units)
//
// Operator/user-scope callers bypass — this is a fleet-supervisor gate.
// Sister of the SQL exclusion in items.ClaimNext that catches the
// indirect-pick path.
func isSeniorOnly(it items.Item) bool {
	if it.Kind == items.KindEpic || it.Kind == items.KindInitiative {
		return true
	}
	for _, t := range it.Tags {
		switch t {
		case "manual-only", "needs-senior-agent", "tier:critical":
			return true
		}
	}
	return false
}

// bootstrapOrphanEnabled reports whether the warp#4205 tier-4 takeover
// verb is live. Copied from bootstrap_orphan.go (warp#9880).
func bootstrapOrphanEnabled() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("WARP_FORCE_TAKEOVER_BOOTSTRAP_ORPHAN_ENABLED"))) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

const minBootstrapOrphanTakeoverReason = 40

// childClaimBlockedByRubricReview gates claim when the parent epic's
// rubric review is pending. Copied from rubric_review.go (warp#9880).
func childClaimBlockedByRubricReview(ctx context.Context, store contracts.ItemStore, id string, child items.Item) (string, bool) {
	if child.ID == "" {
		loaded, err := store.Get(ctx, id)
		if err != nil {
			return "", false
		}
		child = loaded
	}
	if child.ParentID == nil || *child.ParentID == "" {
		return "", false
	}
	parent, err := store.Get(ctx, *child.ParentID)
	if err != nil {
		return "", false
	}
	if parent.Kind != items.KindEpic {
		return "", false
	}
	if !items.RubricReviewBlocksChildClaim(parent.Tags) {
		return "", false
	}
	state := items.ClassifyRubricReview(parent.Tags)
	return fmt.Sprintf(
		"parent epic warp#%d is in rubric-review state %q; child claims are gated until a sister agent approves the rubric via POST /items/%s/rubric-review/approve",
		parent.Number, state, parent.ID), true
}

// resolveItemID resolves {id} from a chi URL param — UUID or sequential
// number. Copied from items.go (warp#9880).
func resolveItemID(w http.ResponseWriter, r *http.Request, st contracts.ItemStore) (string, items.Item, bool) {
	raw := chi.URLParam(r, "id")
	n, isNumber := parseItemNumber(raw)
	if !isNumber {
		return raw, items.Item{}, true
	}
	it, err := st.GetByNumber(r.Context(), n)
	if errors.Is(err, items.ErrNotFound) {
		httpshared.WriteError(w, http.StatusNotFound, "not_found")
		return "", items.Item{}, false
	}
	if err != nil {
		if errors.Is(err, items.ErrRubricAuthorityUnavailable) {
			httpshared.WriteError(w, http.StatusServiceUnavailable, "rubric_authority_unavailable")
			return "", items.Item{}, false
		}
		if errors.Is(err, items.ErrSourceAuthorityUnavailable) {
			httpshared.WriteError(w, http.StatusServiceUnavailable, "source_authority_unavailable")
			return "", items.Item{}, false
		}
		httpshared.WriteError(w, http.StatusInternalServerError, "get_failed")
		return "", items.Item{}, false
	}
	return it.ID, it, true
}

func parseItemNumber(s string) (int, bool) {
	if s == "" || s[0] == '0' || s[0] == '-' || s[0] == '+' {
		return 0, false
	}
	n, err := strconv.Atoi(s)
	if err != nil || n < 1 {
		return 0, false
	}
	return n, true
}

const parentChainMaxDepth = 5

type parentChainGetter interface {
	Get(ctx context.Context, id string) (items.Item, error)
}

func walkParentChain(ctx context.Context, store parentChainGetter, it items.Item) ([]items.Item, error) {
	chain := []items.Item{}
	visited := map[string]struct{}{it.ID: {}}
	current := it
	for hop := 0; hop < parentChainMaxDepth; hop++ {
		if current.ParentID == nil || *current.ParentID == "" {
			break
		}
		parentID := *current.ParentID
		if _, seen := visited[parentID]; seen {
			break
		}
		parent, err := store.Get(ctx, parentID)
		if errors.Is(err, items.ErrNotFound) {
			break
		}
		if err != nil {
			return nil, err
		}
		chain = append(chain, parent)
		visited[parentID] = struct{}{}
		current = parent
	}
	return chain, nil
}
