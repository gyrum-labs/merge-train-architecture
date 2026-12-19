// claim.go — atomic claim/heartbeat/release lifecycle SQL.
//
// All state transitions here run as single UPDATE statements keyed on
// the expected precondition (status, claimer, deps) so two callers
// racing for the same row safely receive one success and one no-op.
// Handlers map zero-rows-affected to 409 Conflict.

package items

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// ErrConflict signals a precondition failed — the caller isn't the
// claimer, the item isn't in the required status, a dep is incomplete,
// or another actor has the lease. Handlers translate to 409.
var ErrConflict = errors.New("item state conflict")

// ClaimConflictReason distinguishes the failure modes callable as a
// 409 from POST /items/{id}/claim. Same-holder re-claims never
// produce one of these — they extend the lease and return 200
// (warp #405 idempotency contract, sibling of warp #388 for the
// heartbeat path). Reason strings are wire-stable; CLI / web clients
// branch on them via `details.reason` in the 409 body.
type ClaimConflictReason string

// ClaimConflictReason values. The HTTP handler echoes these
// verbatim as `details.reason` so callers can distinguish a wrong-
// holder collision (someone else has the lease, wait it out) from a
// terminal-state refusal (work is done / cancelled, never claimable
// again). Self-holder collisions never surface — Claim retries once
// internally and returns 200, mirroring Heartbeat's idempotency.
const (
	// ClaimConflictWrongHolder names the case where another session
	// already holds the in_progress claim. The 409 body carries
	// `currently_held_by` + `expires_at` so the loser can decide to
	// wait the lease out or pick a different ticket — same shape as
	// HeartbeatConflictWrongHolder so clients have one switch arm
	// for both endpoints.
	ClaimConflictWrongHolder ClaimConflictReason = "wrong_holder"
	// ClaimConflictTerminal names the case where the row sits in a
	// terminal status (done / cancelled) and can never be claimed
	// again. Distinguishes "give up, this work is finished" from
	// "wait, somebody is holding it" so the operator can see the
	// real reason without a follow-up GET.
	ClaimConflictTerminal ClaimConflictReason = "terminal"
	// ClaimConflictWrongAgent names the same-token-distinct-agent
	// case (warp #2185 / parent warp #2136): the request's token
	// matches the row's claimed_by but the request's agent_name
	// differs from the row's recorded claimer_agent, both being
	// non-empty. Two Claude Code sessions sharing one host-scoped
	// WARP_TOKEN compose distinct agent_names from session ids per
	// the warp #1163 precedence rules; without this 409 the second
	// session's claim 200'd via warp #405 same-actor idempotency
	// and silently rewrote the row's identity, leaving the first
	// session shipping superseded work in parallel.
	//
	// Same wire shape as ClaimConflictWrongHolder so clients have
	// one switch arm — details.currently_held_by names the row's
	// current agent (NOT the token) so the loser knows which sibling
	// session holds the lease, and details.expires_at lets the loser
	// wait the lease out or pick a different ticket.
	ClaimConflictWrongAgent ClaimConflictReason = "wrong_agent"
	// ClaimConflictReservedForOtherLabel names the warp#3076 case:
	// the row carries a non-NULL `reserved_for` and the request's
	// effective claim label (body.label when set, else the auth-token
	// label) does not match. Pre-fix the SQL UPDATE compared
	// reserved_for against the auth-token label only, so a supervisor
	// whose shared-host token did not equal the per-agent reservation
	// label hit a bare 409 state_conflict on its OWN reservation —
	// every operator-set reservation was effectively unclaimable.
	// The handler surfaces this reason verbatim as `details.reason`
	// so the operator / CLI can distinguish "reserved for someone
	// else" from a wrong_holder / terminal 409 without a follow-up GET.
	ClaimConflictReservedForOtherLabel ClaimConflictReason = "reserved_for_other_label"
	// ClaimConflictReservedForOtherSession names the warp#4275 / EPIC
	// warp#4273 session-granular reservation refusal: the row's
	// `updated_by_session` is non-NULL, differs from the requesting
	// session, and the 120s window from `updated_at` is still open. The
	// requesting session (a sibling under the same coarse label — the
	// warp#4191 / warp#4228 intra-label collision shape) is refused until
	// the window lapses, at which point the row is fleet-fair for anyone.
	//
	// The 409 body carries `reserved_for_session` (the holding session's
	// run-id) and `lapses_in_seconds` (how long until the window closes)
	// so the loser can decide to wait it out rather than thrash. Distinct
	// wire reason from reserved_for_other_label so the CLI can tell a
	// session-level reservation (wait ~Ns, then claimable) from a
	// label-level reservation (claimable only by the named label).
	ClaimConflictReservedForOtherSession ClaimConflictReason = "reserved_for_other_session"
	// ClaimConflictWrongHolderLabel names the warp#3264 orphan-rescue
	// refusal: the row's claimed_by matches the caller's auth label
	// (same-host token) AND the row's claimer_agent is NULL/empty AND
	// the caller's body.Label is non-empty. Pre-fix the same-actor
	// idempotent extend branch rode through the NULL-row-agent fallback
	// in wrongAgentConflict, extending the lease AND stamping the new
	// label — transferring ownership to a different supervisor sharing
	// the hostname (the 2026-05-18 incident where two supervisors on
	// jon-desktop-192-168-1-18 both 200'd on warp#3038 and both spawned
	// workers). warp#3198 promoted body.Label into the claimer_agent
	// slot but did not close the rescue path because the gate it
	// hardened (ClaimConflictWrongAgent) only fired when BOTH sides
	// carried a non-empty agent — the orphan row exited via the lenient
	// fallback.
	//
	// Sister of ClaimConflictWrongHolder: the loser sees the same wire
	// shape (currently_held_by + expires_at) plus a new
	// currently_held_label field naming the row's claimer_agent (empty
	// when the row was orphaned). currently_held_by names the row's
	// claimed_by (the shared hostname/token label) so the loser can
	// distinguish a token-level collision (wrong_holder) from a
	// supervisor-label-level collision (wrong_holder_label). The
	// operator override is `force: true + reason: <≥20 chars>` — the
	// warp#3028 ownership-transfer admin path, applied before the
	// store call.
	ClaimConflictWrongHolderLabel ClaimConflictReason = "wrong_holder_label"
	// ClaimConflictTakeoverRefusedFresh (warp#3938) names the case where
	// a force-takeover was requested but the held lease's heartbeat is
	// still fresh (younger than the stale threshold). The takeover is
	// refused so a live parallel agent is never kicked off a row it is
	// actively heartbeating. The loser falls back to the cooperative
	// wait-for-lease-expiry protocol.
	ClaimConflictTakeoverRefusedFresh ClaimConflictReason = "takeover_refused_heartbeat_fresh"
	// ClaimConflictTakeoverRefusedPaused (warp#3976) names the case where
	// a plain force-takeover (the warp#3938 orphan path) was requested
	// against a held lease whose heartbeat is stale BUT the server still
	// sees recent activity attributable to the holder (comments on this
	// item / tag PATCH / sibling-ticket heartbeats under the same
	// claimer_agent). The holder is likely paused, not crashed; the
	// orphan-takeover would race a resurrection. The caller must switch
	// to --force-takeover-paused with a ≥50-char reason naming the
	// specific resurrection evidence reviewed.
	ClaimConflictTakeoverRefusedPaused ClaimConflictReason = "takeover_refused_paused_but_resumable"
	// ClaimConflictEpicWipCap (warp#5783) names the per-epic WIP-cap
	// refusal: the child's PARENT epic carries a non-NULL
	// max_concurrent_children and that many siblings are already
	// in_progress, so claiming this (N+1)th child is refused until a
	// slot frees. A soft THROUGHPUT throttle, orthogonal to the hard
	// depends_on gate (epic #273) and the session-cohesion reservation
	// (warp#5702). The 409 body carries `wip_cap_parent` (the epic's
	// item number), `wip_cap` (N), and `wip_in_progress_siblings` (the
	// item numbers of the M siblings holding the slots) so the loser
	// sees WHICH epic is full, its cap, and what to wait on — the same
	// rich-error lesson epic #273's depends_on rationale established
	// (a flat 409 is useless for diagnosing WHY). Self-healing: the
	// count is in_progress, so a sibling completing or releasing frees
	// a slot and a retry then claims.
	ClaimConflictEpicWipCap ClaimConflictReason = "epic_wip_cap"
	// ClaimConflictSourcePrerequisiteUnsatisfied identifies a named source
	// part without trusted merge evidence on the ordinary explicit claim path.
	ClaimConflictSourcePrerequisiteUnsatisfied ClaimConflictReason = "source_prerequisite_unsatisfied"
)

// ClaimConflict carries the structured detail behind a claim 409.
// ErrConflict stays the unwrap target so existing handler code
// (writeClaimError) continues to map to the correct HTTP status; the
// extra fields ride along via errors.As so the claim handler can
// emit a richer body without changing the generic claim-error path.
type ClaimConflict struct {
	// Reason is the wire-stable enum the handler echoes.
	Reason ClaimConflictReason
	// CurrentlyHeldBy is the live claimer's label (non-empty when
	// Reason is ClaimConflictWrongHolder, ClaimConflictWrongAgent, or
	// ClaimConflictWrongHolderLabel). For wrong_holder it names the
	// row's claimed_by token; for wrong_agent it names the row's
	// claimer_agent so the loser can tell which sibling session under
	// the shared token holds the lease (warp #2185); for
	// wrong_holder_label it names the row's claimed_by (the shared
	// hostname/token) so the loser sees the auth-level identity and
	// reads CurrentlyHeldLabel for the supervisor-level identity
	// (warp#3264).
	CurrentlyHeldBy string
	// CurrentlyHeldLabel is the row's claimer_agent at the time of
	// the conflict (set only when Reason == ClaimConflictWrongHolderLabel
	// — warp#3264). Empty when the row's claimer_agent was NULL (the
	// orphan-rescue refusal); a non-empty value disambiguates from a
	// pure orphan and lets the loser see WHICH supervisor's label is
	// stamped. The sister field to CurrentlyHeldBy: callers reading
	// the 409 body switch on Reason to decide which to inspect.
	CurrentlyHeldLabel string
	// ExpiresAt is the live lease's deadline (non-nil when Reason
	// is ClaimConflictWrongHolder, ClaimConflictWrongAgent, or
	// ClaimConflictWrongHolderLabel). Lets the loser know when the
	// row could become claimable again.
	ExpiresAt *time.Time
	// LastHeartbeatAt is the held row's most recent lease heartbeat
	// (warp#3938). Non-nil for the holder-alive conflicts so the
	// handler can compute heartbeat_age_seconds and decide whether to
	// surface the stale-heartbeat force-takeover recovery hint. A
	// heartbeat older than the stale threshold signals a likely
	// orphan lease (claimer crashed mid-work) vs a live parallel agent.
	LastHeartbeatAt *time.Time
	// ReservedForSession (warp#4275) is the session run-id recorded in
	// `updated_by_session` at the time of a ClaimConflictReservedForOther-
	// Session refusal. Non-empty only for that reason; names the holding
	// session so the loser knows whose window it is waiting on.
	ReservedForSession string
	// LapsesInSeconds (warp#4275) is the remaining lifetime of the
	// session-reservation window at the time of a ClaimConflictReservedFor-
	// OtherSession refusal — i.e. how many seconds until the row becomes
	// fleet-fair. Set only for that reason; the handler surfaces it as
	// `details.lapses_in_seconds` so the CLI can render "claimable in Ns"
	// instead of a bare 409.
	LapsesInSeconds int
	// PausedEvidence (warp#3976) carries the activity probes that
	// classified a stale-heartbeat conflict as paused-but-resumable
	// rather than orphan. Map key = probe name (one of
	// "comments_activity", "item_update_activity",
	// "sibling_ticket_activity"); value = a human-readable summary the
	// claim CLI surfaces verbatim under recovery.evidence so the loser
	// can decide whether the resurrection signal is real before
	// switching to --force-takeover-paused. Empty / nil keeps the
	// warp#3938 orphan-takeover path live; non-empty REQUIRES the
	// caller to use --force-takeover-paused with a ≥50-char reason.
	PausedEvidence map[string]string
	// WipCapParent (warp#5783) is the `number` of the parent epic whose
	// per-epic WIP cap refused this claim. Set only when Reason ==
	// ClaimConflictEpicWipCap; names WHICH epic is at capacity so the
	// loser can decide to wait or pick a different ticket.
	WipCapParent int
	// WipCap (warp#5783) is the parent epic's max_concurrent_children at
	// the time of an epic_wip_cap refusal — how many concurrent children
	// the epic permits. Set only for that reason.
	WipCap int
	// WipInProgressSiblings (warp#5783) lists the `number`s of the
	// sibling children currently holding the epic's WIP slots (status =
	// in_progress, same parent_id, not soft-deleted). Set only for an
	// epic_wip_cap refusal so the loser sees exactly what to wait on; a
	// completing/releasing sibling in this list frees a slot.
	WipInProgressSiblings []int
	// SourcePrerequisites is the ordered set of missing upstream parts.
	SourcePrerequisites []SourcePrerequisiteReason
}

// Error implements error so ClaimConflict can be wrapped with %w
// and surfaced via errors.As at the handler layer.
func (c *ClaimConflict) Error() string {
	if c == nil {
		return "claim conflict (nil)"
	}
	if c.CurrentlyHeldBy != "" {
		return fmt.Sprintf("claim conflict: %s (held_by=%s)",
			c.Reason, c.CurrentlyHeldBy)
	}
	return fmt.Sprintf("claim conflict: %s", c.Reason)
}

// HeartbeatConflictReason distinguishes the three failure modes
// callable as a 409 from POST /items/{id}/heartbeat. Same-holder
// heartbeats never produce one of these — they extend the lease and
// return 200 (warp #388 idempotency contract).
type HeartbeatConflictReason string

// HeartbeatConflictReason values. The HTTP handler echoes these
// verbatim as `details.reason` in the 409 body so callers / CLI / web
// can branch on them.
const (
	// HeartbeatConflictWrongHolder is the racing-writer case: the
	// UPDATE saw 0 rows but the probe still says we ARE the holder
	// (a concurrent /complete or /release racing with us). Distinct
	// from the label-mismatch case below — kept because the heartbeat
	// path's two-attempt retry still surfaces it when both attempts
	// lose to a sibling writer on the same row.
	HeartbeatConflictWrongHolder HeartbeatConflictReason = "wrong_holder"
	// HeartbeatConflictLeaseNotYoursAnymore (warp#3020) names the case
	// where the row IS claimed but by a label other than the caller's.
	// Today's specific source: a stale ghost claim that the lease-
	// reclaim cron has not yet swept, OR a fresh hand-off where a
	// different agent took over while this one slept. The companion
	// fix on the /claim side (claimUpdateStaleLease) lets the new
	// session take the row over the ghost when the lease has expired;
	// the heartbeat caller, meanwhile, MUST self-terminate. The
	// devtools heartbeat loop reads `details.reason` and exits cleanly
	// on this value per warp#2975's self-terminate logic.
	HeartbeatConflictLeaseNotYoursAnymore HeartbeatConflictReason = "lease_not_yours_anymore"
	// HeartbeatConflictNotClaimed names the case where the row sits
	// in `ready` (or any non-in_progress status) with no claimer —
	// e.g. a sweep reclaimed the lease while the agent slept.
	HeartbeatConflictNotClaimed HeartbeatConflictReason = "not_claimed"
)

// HeartbeatConflict carries the structured detail behind a heartbeat
// 409. ErrConflict stays the unwrap target so existing handler code
// (writeClaimError) continues to map to the correct HTTP status; the
// extra fields ride along via errors.As so the heartbeat handler can
// emit a richer body without changing the generic claim-error path.
type HeartbeatConflict struct {
	// Reason is the wire-stable enum the handler echoes.
	Reason HeartbeatConflictReason
	// CurrentlyHeldBy is the live claimer's label (non-empty only
	// when Reason == HeartbeatConflictWrongHolder).
	CurrentlyHeldBy string
	// ExpiresAt is the live lease's deadline (non-nil only when
	// Reason == HeartbeatConflictWrongHolder). Lets the loser know
	// when the row could become claimable again.
	ExpiresAt *time.Time
}

// Error implements error so HeartbeatConflict can be wrapped with %w
// and surfaced via errors.As at the handler layer.
func (h *HeartbeatConflict) Error() string {
	if h == nil {
		return "heartbeat conflict (nil)"
	}
	if h.CurrentlyHeldBy != "" {
		return fmt.Sprintf("heartbeat conflict: %s (held_by=%s)",
			h.Reason, h.CurrentlyHeldBy)
	}
	return fmt.Sprintf("heartbeat conflict: %s", h.Reason)
}

// ErrDependsOnUnsatisfied signals the new (epic #273 / migration 012)
// depends_on gate refused the claim — at least one referenced item is
// non-done, OR at least one referenced kind=pipeline item has a
// missing/stale (>24h) health_last_passed_at. The handler translates
// to 412 with a structured body naming the blocking item + reason so
// the operator can see exactly which dep is broken without a second
// API round-trip.
var ErrDependsOnUnsatisfied = errors.New("depends_on unsatisfied")

// DependsOnReason names which depends_on rule refused the claim.
type DependsOnReason string

// DependsOnReason values. The handler uses these verbatim as the
// `reason` field in the 412 body so callers can branch on them.
const (
	DependsOnReasonNotDone           DependsOnReason = "depends_on not done"
	DependsOnReasonPipelineUnhealthy DependsOnReason = "depends_on pipeline unhealthy"
)

// DependsOnFailure carries the structured detail behind
// ErrDependsOnUnsatisfied. The handler reads it to populate the 412
// body verbatim — no further interpretation needed at the HTTP layer.
type DependsOnFailure struct {
	// Reason is the human-readable rule name.
	Reason DependsOnReason
	// BlockingItem is the UUID of the depends_on entry that refused.
	BlockingItem string
	// BlockingStatus is the offending non-done status (only set when
	// Reason == DependsOnReasonNotDone).
	BlockingStatus Status
	// LastPassed is the offending stale/missing health timestamp
	// (only set when Reason == DependsOnReasonPipelineUnhealthy).
	// Nil pointer means the pipeline has never reported a passing
	// probe.
	LastPassed *time.Time
}

// PipelineHealthMaxAge is the staleness threshold applied to a
// kind=pipeline depends_on entry's health_last_passed_at. Anything
// older — or nil — refuses the claim with
// DependsOnReasonPipelineUnhealthy. 24h matches the operator's mental
// model of "did the smoke run today?".
const PipelineHealthMaxAge = 24 * time.Hour

// LeaseDurationMinutes is the default lease + heartbeat extension.
const LeaseDurationMinutes = 15

// MaxClaimTTLHours is the hard ceiling on claim duration (warp#11531).
// Regardless of heartbeat freshness, a claim older than this is swept
// by the lease-reclaim cron. The client-side heartbeat loop refreshes
// the lease every 4 minutes; this TTL is the server-side backstop for
// the case where the loop runs forever (idle agent, disabled watchdog).
// 12 hours comfortably exceeds the longest plausible single-PR session
// while preventing the multi-day stuck claims seen on 2026-07-25.
const MaxClaimTTLHours = 12

// The lease sweep and owned renewal use the same claim deadlines.
var claimSilenceExpirySQL = fmt.Sprintf(`COALESCE(GREATEST(last_activity_at, last_heartbeat_at), claimed_at, updated_at) +
		  (COALESCE(auto_release_on_silence_minutes, %d) || ' minutes')::interval`, LeaseDurationMinutes)
var claimHardExpirySQL = fmt.Sprintf(`claimed_at + interval '%d hours'`, MaxClaimTTLHours)

// ReservationLapseWindow (warp#20139) is how long a LABEL reservation
// (`reserved_for` with no — or not-yet-expired — `reserved_until`) may
// sit with its reserving label showing no live claim and no fresh
// heartbeat anywhere before applyReservationLabel (claim_verifier.go)
// treats the label as dead and lets another claimant through.
//
// Deliberately longer than LeaseDurationMinutes: clearing a reservation
// is a more consequential, less reversible act than the routine lease
// sweep (reclaimExpiredLeasesSQL) returning ONE stale row to ready, so
// the bar for "the reserving label is gone for good" is set higher than
// the bar for "this one claim went stale". It is also the window
// LabelHasLiveActivity measures against, and the minimum age a
// reservation itself must reach (see applyReservationLabel) before the
// dead-label check runs at all — a reservation set moments ago for a
// label that simply hasn't claimed anything YET must not read
// identically to a label that is actually gone.
const ReservationLapseWindow = 60 * time.Minute

// SessionReservationWindowSeconds is the warp#4275 / EPIC warp#4273
// session-granular reservation window: within this many seconds of a
// row's most recent update (`updated_at`), only the session recorded in
// `updated_by_session` may claim it; after the window lapses the row is
// fleet-fair again (any session may claim). 120s matches the EPIC pin —
// long enough to bridge the file→claim gap that produced the
// warp#4191 / warp#4228 intra-label races, short enough that a genuinely
// abandoned row returns to the pool promptly. Expiry is a timestamp
// comparison at claim time (NOT a stored reserved_until), so a dead
// session leaves nothing to reap — the deliberate contrast with
// warp#4083 orphan heartbeat leases.
const SessionReservationWindowSeconds = 120

// sessionReservationClause is the SQL fragment, spliced into every
// status='ready' claim UPDATE, that enforces the session-granular
// reservation window. $N is the requesting session bind parameter.
//
// The row is claimable by the requesting session when ANY of:
//
//   - the row carries no recorded session (`updated_by_session IS NULL`
//     — fleet-fair; pre-migration rows and mutations by a caller that
//     supplied no session), OR
//   - the recorded session equals the requesting session (the
//     last-updater / creator grace: the session that just touched the
//     row keeps first refusal), OR
//   - the requesting session is empty (`$N = ”` — a caller that predates
//     warp#4281's wrappers; degrade to today's label behaviour, never
//     refuse a no-session caller on session grounds), OR
//   - the window has lapsed (`updated_at <= now() - 120s` — fleet-fair).
//
// Splicing the window literal via fmt.Sprintf (not a bind parameter)
// keeps SessionReservationWindowSeconds the single source of truth and
// avoids Postgres's "no parameter inside an interval literal" limitation
// the lease-duration interval already works around. make_interval(secs =>
// N) composes the interval from the integer constant without a string
// cast. The session id rides a bind parameter ($N) so it is never
// string-spliced — no injection surface.
func sessionReservationClause(sessionParam int) string {
	return fmt.Sprintf(
		"(updated_by_session IS NULL OR updated_by_session=$%d OR $%d='' "+
			// warp#11496: same machine, different session suffix → claimable.
			// The reservation exists for cross-machine fairness; split_part
			// extracts the bare machine label (everything before the first
			// '--') from both the stored session and the requesting session.
			"OR split_part(updated_by_session,'--',1) = split_part($%d,'--',1) "+
			"OR updated_at <= now() - make_interval(secs => %d))",
		sessionParam, sessionParam, sessionParam, SessionReservationWindowSeconds)
}

// parentReservationClause is the warp#5702 / EPIC warp#4273 NOT-YET-DONE
// #1 fragment: the PARENT-EPIC reservation gate, spliced into both the
// claim UPDATE (claim.go) and the ready-queue filter (list.go) so the
// two sides agree on every case. $N is the requesting session bind
// parameter — the SAME one sessionReservationClause uses (re-bound, not
// doubled), so the own-row gate and the parent-epic gate share one
// session value.
//
// warp#4276's cascade keeps a PARENT epic warm (a child update refreshes
// the parent's updated_at / updated_by_session), but warp#4275's claim
// gate and warp#4277's filter keyed on the row's OWN recency only — a
// ready SIBLING the session hasn't touched yet (its own updated_by_session
// stale/NULL) stayed fleet-fair. This clause adds the missing parent-epic
// predicate so a session working any child of an epic holds first-refusal
// on the epic's UNSTARTED siblings for the window.
//
// The predicate is the LOGICAL COMPLEMENT of sessionReservationClause
// applied to the JOINed parent row (depth 1, immediate parent — matching
// warp#4276's default cascade depth). The row is ADMITTED (claimable /
// visible) when ANY of:
//
//   - the row has no parent (`parent_id IS NULL` — a top-level row is
//     never gated by a non-existent epic), OR
//   - the requesting session is empty (`$N = ”` — a legacy no-session
//     caller; degrade to today's behaviour, never refuse on parent
//     grounds), OR
//   - NO live parent row is reserved-in-window to a DIFFERENT session —
//     i.e. NOT EXISTS a parent epic that BLOCKS. A parent BLOCKS exactly
//     when sessionReservationClause would refuse it: it carries a
//     non-NULL updated_by_session that differs from $N and its 120s
//     window from updated_at is still open. Soft-deleted parents
//     (`p.deleted_at IS NULL` excluded from the subquery) never gate.
//
// Reusing SessionReservationWindowSeconds (the 120s constant) is the
// single source of truth — the parent check and the own-row check fire
// on the identical boundary; no parallel scheme. The session id rides a
// bind parameter ($N), never string-spliced — no injection surface.
func parentReservationClause(sessionParam int) string {
	return fmt.Sprintf(
		"(warp_items.parent_id IS NULL OR $%d = '' OR NOT EXISTS ("+
			"SELECT 1 FROM warp_items p "+
			"WHERE p.id = warp_items.parent_id "+
			"AND p.deleted_at IS NULL "+
			"AND p.updated_by_session IS NOT NULL "+
			"AND p.updated_by_session <> $%d "+
			"AND $%d <> '' "+
			"AND p.updated_at > now() - make_interval(secs => %d)))",
		sessionParam, sessionParam, sessionParam, SessionReservationWindowSeconds)
}

// epicWipCapClause is the warp#5783 per-epic WIP-cap fragment: the
// SHARED admission predicate spliced into both the claim UPDATE
// (claim.go) and the ready-queue filter (list.go) so the two sides
// agree on every case — a row HIDDEN from the queue is exactly a row
// the claim gate REFUSES (the warp#5702 hide⇔refuse symmetry pin,
// applied to this throttle).
//
// Same JOIN-on-parent shape as parentReservationClause (depth 1,
// immediate parent — matching warp#4276's cascade depth), but the
// predicate is SESSION-AGNOSTIC: a WIP cap counts in_progress siblings
// regardless of WHO holds them, so this clause takes no bind parameter
// (contrast parentReservationClause, which binds the requesting
// session). The row is ADMITTED (claimable / visible) when EITHER:
//
//   - the row has no parent (`parent_id IS NULL` — a top-level row is
//     never gated by a non-existent epic), OR
//   - NO live parent epic is AT capacity — i.e. NOT EXISTS a parent
//     that BLOCKS. A parent BLOCKS exactly when it carries a non-NULL
//     max_concurrent_children AND the count of its in_progress,
//     non-soft-deleted children has already reached that cap. Soft-
//     deleted parents (`p.deleted_at IS NULL` excluded) never gate, and
//     a NULL cap (the dominant unset case) never blocks → unlimited
//     concurrency, zero behaviour change for epics that don't opt in.
//
// The inner count is `status = 'in_progress'` (not claimed-ever), so a
// child that completes or releases frees a slot — self-healing as
// siblings finish (the warp#5783 "count is in_progress" pin). The
// claiming child itself is still `ready` at gate-evaluation time, so it
// never counts toward its own parent's total; the cap admits exactly N
// concurrent in_progress children and refuses the (N+1)th.
//
// No bind parameter and no string interpolation of caller data — the
// predicate is built from fixed column names only, no injection
// surface. Paren-balance is pinned by sql_balanced_parens_test.go.
func epicWipCapClause() string {
	return "(warp_items.parent_id IS NULL OR NOT EXISTS (" +
		"SELECT 1 FROM warp_items p " +
		"WHERE p.id = warp_items.parent_id " +
		"AND p.deleted_at IS NULL " +
		"AND p.max_concurrent_children IS NOT NULL " +
		"AND (SELECT count(*) FROM warp_items c " +
		"WHERE c.parent_id = p.id " +
		"AND c.status = 'in_progress' " +
		"AND c.deleted_at IS NULL) >= p.max_concurrent_children))"
}

// epicChildPriorityBoostExpr is the warp#3051 fragment: a SQL integer
// expression that computes a row's EFFECTIVE priority rank for the
// claim/ready ordering, applying the "active-epic child" boost. It is
// spliced as an ORDER BY tier into both the claim UPDATE candidate CTE
// (claim_next.go) and the supervisor ready-queue sort
// (listWithAffinitySQLTemplate in list.go) so the two paths agree on
// which row a supervisor sees next vs. claims next — the same
// hide⇔refuse symmetry the warp#5702 / warp#5783 sibling clauses pin.
//
// Mechanics (read as one CASE expression):
//
//   - BASE rank mirrors priorityRank (suggest.go): urgent=4, high=3,
//     med=2, low=1, unknown=0. Higher is more urgent; the ORDER BY
//     splices this DESC.
//   - BOOST: +1 iff the row's IMMEDIATE parent (depth 1, same shape as
//     parentReservationClause / epicWipCapClause) is a kind='epic' row
//     that is status='in_progress' and not soft-deleted. The
//     subquery's `kind = 'epic' AND status = 'in_progress'` is the
//     whole gate — a done / blocked / cancelled / non-epic parent
//     never matches, so its children get base rank only (acceptance
//     test 2). A row with no parent never matches → base rank
//     (top-level work is never boosted).
//   - CAP at 4 via LEAST(...): a boosted high (3+1) becomes 4 =
//     urgent-equivalent and stops there; a boosted urgent (4+1) is
//     clamped back to 4. The boost is therefore EXACTLY one tier and
//     can never overflow the band (acceptance test 3). One tier only:
//     the expression reads the IMMEDIATE parent's status, never
//     recurses, so an EPIC-of-EPICs cannot compound the boost (ticket
//     "no nested EPIC support — single tier only for v1").
//
// Anti-starvation (acceptance test 4): the boost lifts a child by ONE
// tier, never more. A boosted med child (rank 3) ties — does NOT beat
// — an unboosted high non-child (rank 3); the tie falls through to the
// existing created_at tiebreak, so a high-base-priority non-child is
// never starved by a med-priority active-epic child. Before this
// change the claim/ready ORDER BY did not rank by priority at all
// (next_up, bug, created_at only); adding this DESC tier makes the
// queue HONOUR the priority field it already stored — strictly more
// faithful, not a re-weighting of unrelated work against each other.
//
// SESSION-AGNOSTIC: the boost depends only on the parent epic's
// status, not on who is asking, so it takes no bind parameter and
// splices no caller data (no injection surface). Same constant
// ranks as priorityRank — single source of truth for the band.
// Paren-balance is pinned by sql_balanced_parens_test.go.
func epicChildPriorityBoostExpr() string {
	return "LEAST(4, " +
		"CASE warp_items.priority " +
		"WHEN 'urgent' THEN 4 WHEN 'high' THEN 3 " +
		"WHEN 'med' THEN 2 WHEN 'low' THEN 1 ELSE 0 END " +
		"+ CASE WHEN EXISTS (" +
		"SELECT 1 FROM warp_items p " +
		"WHERE p.id = warp_items.parent_id " +
		"AND p.deleted_at IS NULL " +
		"AND p.kind = 'epic' " +
		"AND p.status = 'in_progress') THEN 1 ELSE 0 END)"
}

// operatorRatingRankExpr is the warp#9762 fragment: a SQL integer
// expression computing a row's EFFECTIVE operator_rating for the
// claim/ready ordering, applying epic propagation. It is spliced as an
// ORDER BY tier directly BELOW epicChildPriorityBoostExpr and ABOVE
// created_at in both the claim UPDATE candidate CTE (claim_next.go) and
// the supervisor ready-queue sort (listWithAffinitySQLTemplate), so a
// supervisor SEES the next row in the same order a claim would PICK it
// (the same hide⇔refuse symmetry the priority-boost fragment pins).
//
// Mechanics:
//
//   - BASE: COALESCE(own operator_rating, 0). NULL unrated rows rank 0
//     and sink within their priority band. The 1–5 envelope is enforced
//     by the column CHECK + the handler's wire-edge gate, so a value
//     reaching this expression is already in [1,5] (or NULL).
//   - EPIC PROPAGATION: GREATEST with the immediate parent's rating when
//     that parent is a non-deleted kind='epic'. A 5-star epic therefore
//     lifts every ready child to ≥5-equivalent WITHIN the child's own
//     priority band (the boost never crosses bands — it sits below the
//     priority-boost tier). Unlike the priority boost, propagation does
//     NOT gate on the epic's status: the operator set the rating
//     deliberately, so a ready/done epic still propagates it (the
//     operator's explicit signal is the gate, not the lifecycle state).
//     depth-1 immediate parent only, same shape as the priority boost.
//
// ALONGSIDE, NOT REPLACE: this tier is intentionally BELOW the priority
// boost. A higher priority band always wins regardless of stars; stars
// only break ties WITHIN a band (acceptance: an urgent unrated ticket
// still beats a high 5-star ticket). Session-agnostic, no bind param,
// paren-balance pinned by sql_balanced_parens_test.go.
func operatorRatingRankExpr() string {
	return "GREATEST(COALESCE(warp_items.operator_rating, 0), " +
		"COALESCE((SELECT p.operator_rating FROM warp_items p " +
		"WHERE p.id = warp_items.parent_id " +
		"AND p.deleted_at IS NULL " +
		"AND p.kind = 'epic'), 0))"
}

// CheckDependsOn enforces the epic #273 depends_on gate as a pre-flight
// for Claim. Returns ErrDependsOnUnsatisfied with a *DependsOnFailure
// payload (extractable via errors.As) when any depends_on entry is
// non-done, or any kind=pipeline entry's health_last_passed_at is nil
// or older than PipelineHealthMaxAge. nil error means the row's
// dependency chain is currently satisfied — the caller may proceed
// to the atomic Claim UPDATE.
//
// Rationale for a separate pre-flight rather than an extra WHERE
// clause: the existing claim UPDATE rolls back to "0 rows affected" on
// any precondition miss and the handler maps that to 409 with no
// structured detail. Operators reported (epic #273 §Why) that a flat
// 409 was useless for diagnosing which dep was broken. The pre-flight
// runs a single query, returns rich structured detail on failure, and
// the Claim UPDATE remains atomic for the genuine race-loser case
// where two actors both pass the pre-flight and only one wins the
// status='ready' SELECT FOR UPDATE.
//
// Soft-deleted depends_on entries are treated as non-done — the
// operator deleted the planned dependency, so its work is by
// definition not finished and the gate must not silently let the
// downstream claim through.
func (s *Store) CheckDependsOn(ctx context.Context, id string) error {
	// unnest the declared depends_on array so EACH declared UUID yields
	// exactly one row (warp#9093). The prior `LEFT JOIN ... ON d.id =
	// ANY(parent.depends_on)` collapsed the list to matched rows only: a
	// mixed list [done, soft-deleted] emitted a single row (for the done
	// dep) and the soft-deleted entry produced NO row, so the depID==nil
	// refusal branch never fired alongside a valid dep — the gate let the
	// claim through. Joining off `unnest(...) AS dep_id` keeps the declared
	// UUID even when the target row is soft-deleted/non-existent, so the
	// missing entry surfaces as a joined-NULL row and is refused.
	rows, err := s.Pool.Query(ctx, `
		SELECT dep_id::text, d.status, d.kind, d.health_last_passed_at
		FROM warp_items parent
		CROSS JOIN LATERAL unnest(parent.depends_on) AS dep_id
		LEFT JOIN warp_items d
		  ON d.id = dep_id AND d.deleted_at IS NULL
		WHERE parent.id = $1::uuid AND parent.deleted_at IS NULL
		  AND parent.depends_on <> '{}'
	`, id)
	if err != nil {
		return fmt.Errorf("check depends_on: %w", err)
	}
	defer rows.Close()
	cutoff := time.Now().Add(-PipelineHealthMaxAge)
	for rows.Next() {
		var (
			depID        string
			status, kind *string
			lastPassed   *time.Time
		)
		if err := rows.Scan(&depID, &status, &kind, &lastPassed); err != nil {
			return fmt.Errorf("scan dep: %w", err)
		}
		if failure := dependsOnFailure(depID, status, kind, lastPassed, cutoff); failure != nil {
			return failure
		}
	}
	return rows.Err()
}

// dependsOnFailure is shared by the ordinary preflight and the locked
// agent-mismatch snapshot, preserving the pipeline-kind-first 412 detail.
func dependsOnFailure(depID string, status, kind *string, lastPassed *time.Time, cutoff time.Time) error {
	if status == nil && kind == nil && lastPassed == nil {
		return fmt.Errorf("%w: %w", ErrDependsOnUnsatisfied, &DependsOnFailure{
			Reason: DependsOnReasonNotDone, BlockingItem: depID,
		})
	}
	if kind != nil && Kind(*kind) == KindPipeline {
		if lastPassed == nil || lastPassed.Before(cutoff) {
			return fmt.Errorf("%w: %w", ErrDependsOnUnsatisfied, &DependsOnFailure{
				Reason: DependsOnReasonPipelineUnhealthy, BlockingItem: depID, LastPassed: lastPassed,
			})
		}
		return nil
	}
	if status == nil || Status(*status) != StatusDone {
		blockingStatus := Status("")
		if status != nil {
			blockingStatus = Status(*status)
		}
		return fmt.Errorf("%w: %w", ErrDependsOnUnsatisfied, &DependsOnFailure{
			Reason: DependsOnReasonNotDone, BlockingItem: depID, BlockingStatus: blockingStatus,
		})
	}
	return nil
}

// Error implements error so DependsOnFailure can be wrapped with
// %w and surfaced via errors.As at the handler layer.
func (f *DependsOnFailure) Error() string {
	if f == nil {
		return "depends_on failure (nil)"
	}
	return fmt.Sprintf("%s: blocking_item=%s status=%s",
		f.Reason, f.BlockingItem, f.BlockingStatus)
}

// Claim atomically moves a ready item to in_progress for actor, iff
// every precondition (status, reserved_for, blocked_by, depends_on +
// pipeline-health) holds. A parked awaiting_merge item that nobody holds
// passes the status precondition too, so a claim by ID resumes it
// (claimByIDStatusClause, warp#18294). The depends_on / pipeline-health gate runs
// as a pre-flight (CheckDependsOn) so 412 carries structured detail;
// the SELECT FOR UPDATE then handles the race-loser case where two
// actors both pass the pre-flight at once.
//
// Idempotency contract (warp #405): when the caller's actor label
// matches `claimed_by` on an in_progress row, the call MUST succeed
// and return the row with a fresh lease (mirrors warp #388's
// Heartbeat fix). The canonical agent flow is `warp-claim NNN` then
// `gyrum-start-work --ticket warp#NNN`, where the second step
// re-POSTs /claim under the same session — pre-fix the re-POST hit
// 409 because the row was already in_progress, blocking every agent
// brief that follows the documented script.
//
// On UPDATE-zero-rows we probe the row to distinguish:
//   - same-holder + in_progress (the warp #405 self-claim):
//     redirect to the heartbeat path, extending the lease and
//     returning the row with 200.
//   - different holder: ClaimConflict{wrong_holder, currently_held_by, expires_at}.
//   - terminal (done / cancelled): ClaimConflict{terminal}.
//   - reserved_for mismatch / blocked_by unsatisfied: bare
//     ErrConflict (the handler emits the flat 409 shape — these
//     are precondition fails, not a holder collision, and the
//     pre-fix shape is the right one).
//   - row missing or soft-deleted: ErrNotFound.
//
// ClaimConflict wraps ErrConflict so handler code (writeClaimError)
// keeps mapping the bare error to 409. The richer fields ride along
// via errors.As for the claim-specific body.
func (s *Store) Claim(ctx context.Context, id, actor string) (Item, error) {
	return s.ClaimAs(ctx, id, actor, "")
}

// checkClaimPrerequisites keeps a known delivery refusal ahead of a readable
// source refusal. An unreadable source relation takes priority over either:
// Jan v3 requires availability rather than a policy decision when source
// membership is unknown for an item-bearing claim.
func (s *Store) checkClaimPrerequisites(ctx context.Context, id string) error {
	deliveryErr := s.CheckDependsOn(ctx, id)
	sourceErr := s.CheckSourcePrerequisites(ctx, id)
	if errors.Is(sourceErr, ErrSourceAuthorityUnavailable) {
		return sourceErr
	}
	if deliveryErr != nil {
		return deliveryErr
	}
	return sourceErr
}

// ClaimAs is Claim plus the optional agent identity from warp #1163.
// `agent` is the per-runtime label the CLI composes (operator-named
// `KK2` / `LL`, claude-session-derived `claude-3a7b…`, or
// hostname-pid fallback). Empty string means the caller did not
// supply an identity — the column persists as NULL, matching every
// pre-this-ticket claim. The CLI owns the precedence rules
// (GYRUM_AGENT_NAME → CLAUDE_SESSION_ID → hostname-pid); the API
// just stores whatever it is given. See warp #1163 §"Identity
// composition rules" and §"Don't bake the precedence rules into
// the API".
//
// The same-actor idempotency contract (warp #405) extends naturally:
// the self-holder probe matches on `claimed_by` (the token-derived
// machine label) AND, when both sides supply a non-empty identity,
// on `claimer_agent` (warp #2185 hardening of warp #2136). Two
// different agents on one host that share a token both pass the
// claimed_by self-holder check but the SECOND non-matching agent
// gets a 409 wrong_agent — without it the second claim 200'd via
// idempotent extend and silently rewrote the row's identity, leaving
// the first session shipping superseded work in parallel.
//
// Backwards-compat lanes preserved:
//   - empty request agent OR row's claimer_agent IS NULL → fall through
//     to the warp #405 idempotent extend (legacy CLI / migration window).
//   - matching non-empty agents → same as today (true idempotent retry).
func (s *Store) ClaimAs(ctx context.Context, id, actor, agent string) (Item, error) {
	if err := s.refuseInitiativeExecution(ctx, id, "claim"); err != nil {
		return Item{}, err
	}
	if err := s.checkClaimPrerequisites(ctx, id); err != nil {
		return Item{}, err
	}
	// Loan-aware gate (warp #1133 / ADR-128). A row inside a loan
	// owned by another agent refuses with ErrLoanConflict; the
	// handler maps to 409 with a structured body naming the loan
	// root + holder + lease deadline so the loser can coordinate.
	// Same-agent (caller owns the loan-root claim) and unloaned
	// rows fall through to the regular claim path.
	if err := s.CheckLoanGate(ctx, id, actor); err != nil {
		return Item{}, err
	}
	it, err := s.claimUpdate(ctx, id, actor, agent)
	if err == nil {
		// warp#3585 Phase 1: emit pipeline_stage=ready_to_claimed on
		// the happy claim path. The stale-lease-recovery branch below
		// also fires this event (see its own emit call) — both are
		// genuine ready→in_progress transitions from the dashboard's
		// vantage point. The idempotent-extend / self-holder /
		// wrong-holder paths are NOT transitions and do not emit.
		emitReadyToClaimed(ctx, s.PipelineStage, it, actor, agent, s.now())
		return it, nil
	}
	if !errors.Is(err, ErrConflict) {
		return Item{}, err
	}
	// A zero-row UPDATE may have many causes. Recheck before calling it a
	// generic conflict: a newly added unmet part must surface its structured
	// source refusal, and an unreadable relation must surface Jan v3's
	// availability error. Migration 141's post-lock trigger prevents a
	// source part committed during an UPDATE lock wait from recording a
	// holder. CheckDependsOn kept a known delivery refusal
	// ahead of a readable source refusal in the precheck.
	if sourceErr := s.CheckSourcePrerequisites(ctx, id); sourceErr != nil {
		return Item{}, sourceErr
	}
	// Warp#3020 stale-lease recovery: the primary `status='ready'`
	// UPDATE missed, but the row may still be claimable as an
	// in_progress row whose lease has expired (a stale ghost claim
	// the lease-reclaim cron has not yet swept). The recovery
	// statement's WHERE clause is row-locked + re-evaluates the
	// lease deadline so two callers racing for the same expired
	// lease both pass SELECT but only one's UPDATE matches; the
	// second falls through to the probe path below and receives
	// the structured wrong_holder 409.
	if p := pathsOption(ctx); p != nil && !p.holder {
		return Item{}, err
	}
	if rec, recErr := s.claimUpdateStaleLease(ctx, id, actor, agent); recErr == nil {
		log.Printf("claim: stale-lease recovery on item=%s by actor=%s", id, actor)
		// warp#3585 Phase 1: a stale-lease recovery is also a
		// ready→in_progress transition from the dashboard's vantage —
		// the previous holder's claim has lapsed and a new holder has
		// taken the row. Emit so the dashboard's Rate panel reflects
		// reality.
		emitReadyToClaimed(ctx, s.PipelineStage, rec, actor, agent, s.now())
		return rec, nil
	} else if !errors.Is(recErr, ErrConflict) {
		return Item{}, recErr
	}
	// Probe to distinguish self-holder (idempotent extend) from
	// every other 0-row path. A missing row surfaces as ErrNotFound;
	// the handler maps that to 404 the same way it does for the bare
	// ErrConflict path the pre-warp#405 code returned.
	probe, probeErr := s.probeHeartbeat(ctx, id)
	if probeErr != nil {
		return Item{}, probeErr
	}
	if probe.Kind == KindInitiative {
		return Item{}, initiativeExecutionError("claim")
	}
	// Self-holder: redirect to the heartbeat path so the lease ratchets
	// forward exactly as a same-actor heartbeat would. Returning the
	// updated row keeps the response shape identical to a fresh claim,
	// so the caller can't tell (and shouldn't have to tell) whether
	// it won the race or rode the idempotent retry. The heartbeat
	// path also refreshes claimer_agent so a stale orphan's identity
	// does not survive a same-actor re-entry.
	//
	// Warp #2185 hardening: when both the request and the row carry a
	// non-empty claimer_agent and they DIFFER, the second session is
	// not a same-actor retry — it is a sibling session under the same
	// host token. Refuse with ClaimConflictWrongAgent so the loser
	// sees the collision at /claim time rather than failing silently
	// via noise_heartbeat_real_claimer_mismatch on the next heartbeat.
	//
	// Warp #10804 relaxation: when the holder's heartbeat is stale
	// (beyond DefaultStaleHeartbeatThresholdSeconds), the sibling is
	// not a concurrent collision — it is a crashed/orphaned session.
	// Allow the claim to proceed (self-recovery) so the operator's
	// own sessions can reclaim their own stale work without needing
	// the force-takeover ladder. Cross-label guards remain fully
	// adversarial (the different-holder branch below is unchanged).
	if probe.Status == StatusInProgress &&
		probe.ClaimedBy != nil && *probe.ClaimedBy == actor {
		if conflict := wrongAgentConflict(probe, agent); conflict != nil {
			// warp#10804: same-label stale-heartbeat self-recovery.
			// The holder's heartbeat went stale — the session is
			// dead. Allow the sibling to take over.
			if isHeartbeatStale(probe.LastHeartbeatAt, DefaultStaleHeartbeatThresholdSeconds) {
				rec, err := s.claimRetryUpdate(ctx, id, actor, agent)
				if err != nil {
					return Item{}, err
				}
				rec.SelfRecovered = true
				return rec, nil
			}
			return Item{}, conflict
		}
		// Self-holder claim retry is NOT a v2 heartbeat — claim is the
		// initial-handshake path, not the activity-gated tick path. The
		// last_activity_at column stays untouched until a real /heartbeat
		// with schema_version: 2 arrives. Pass recordActivity=false.
		return s.claimRetryUpdate(ctx, id, actor, agent)
	}
	// Different holder still alive: structured conflict naming the
	// live claimer + lease deadline so the loser knows when the row
	// could become claimable again.
	if probe.Status == StatusInProgress &&
		probe.ClaimedBy != nil && *probe.ClaimedBy != actor {
		return Item{}, fmt.Errorf("%w: %w", ErrConflict, &ClaimConflict{
			Reason:          ClaimConflictWrongHolder,
			CurrentlyHeldBy: *probe.ClaimedBy,
			ExpiresAt:       probe.LeaseExpiresAt,
			LastHeartbeatAt: probe.LastHeartbeatAt,
		})
	}
	// Terminal (done / cancelled): no amount of waiting will let a
	// future claim succeed. Naming the case lets the caller stop
	// retrying and pick a different ticket.
	if probe.Status == StatusDone || probe.Status == StatusCancelled {
		return Item{}, fmt.Errorf("%w: %w", ErrConflict, &ClaimConflict{
			Reason: ClaimConflictTerminal,
		})
	}
	// Session-granular reservation (warp#4275): the row is still ready
	// but reserved to a DIFFERENT session inside the 120s window. Surface
	// the structured reason naming the holding session + remaining window
	// so the loser can wait it out rather than thrash. Checked before the
	// catch-all so a session collision gets a precise 409 instead of the
	// flat code. nil → fall through (unreserved / own-session / lapsed /
	// no-session caller — fleet-fair, never worse than today).
	if conflict := sessionReservationConflict(probe, agent); conflict != nil {
		return Item{}, conflict
	}
	// PARENT-EPIC reservation (warp#5702): the row's own session is
	// fleet-fair, but its PARENT epic may be reserved-in-window to a
	// DIFFERENT session — the claim UPDATE's parentReservationClause
	// refused on that ground. Probe the parent so the 409 names the
	// holding session + remaining window, exactly the shape the own-row
	// reservation surfaces. nil → fall through (no parent / fleet-fair
	// parent / own-session parent / no-session caller).
	if conflict := s.parentReservationConflict(ctx, probe, agent); conflict != nil {
		return Item{}, conflict
	}
	// PER-EPIC WIP cap (warp#5783): the row is still ready and not
	// reservation-blocked, but its PARENT epic may be at its
	// max_concurrent_children cap — the claim UPDATE's epicWipCapClause
	// refused on that ground. Probe the parent so the 409 names the
	// epic, its cap, and the in_progress siblings holding the slots,
	// exactly the rich-error shape epic #273's depends_on gate surfaces.
	// nil → fall through (no parent / no cap / cap not yet met).
	if conflict := s.epicWipCapConflict(ctx, probe); conflict != nil {
		return Item{}, conflict
	}
	// Anything else (reserved_for mismatch / blocked_by unsatisfied /
	// blocked status) — keep the pre-warp#405 bare ErrConflict shape
	// so existing tests + clients that branch on the flat code keep
	// working. These are precondition fails, not holder collisions,
	// and they already surface clearly via the row's status + tags.
	return Item{}, ErrConflict
}

// wrongAgentConflict refuses the same-token self-holder retry when
// the request's agent identity does not match the row's. Returns nil
// for the lone remaining same-actor lane: empty request agent (legacy
// CLI that has not adopted the warp #1163 precedence rules) AND a
// NULL/empty row agent (a claim that pre-dates the agent column or
// was stamped by a legacy caller). Anything else — distinct non-empty
// agents on both sides, OR a non-empty request against an orphan row,
// OR an empty request against a stamped row — is refused with a
// structured 409. Hoisted so ClaimAs and ClaimAsWithSilence apply the
// gate identically; both paths must agree on what counts as a
// distinct-agent collision.
//
// Two reason codes flow out of one gate, distinguishing the operator-
// felt cases:
//
//   - ClaimConflictWrongAgent (warp #2185): row already carries a
//     non-empty claimer_agent that differs from the request's. The
//     2026-05-09 Claude-session-collision shape (warp#2097 +
//     warp#2106 audit) where two sub-agents under one operator token
//     compose distinct session-derived agent_names.
//
//   - ClaimConflictWrongHolderLabel (warp#3264): row's claimer_agent
//     is NULL/empty but the request supplies a non-empty body.Label.
//     Pre-fix this was the lenient orphan-rescue fallback — the new
//     claimer silently extended the lease AND stamped its own label,
//     transferring ownership. The 2026-05-18 incident where two
//     supervisors on a shared hostname both 200'd on warp#3038. Now
//     the new claimer must explicitly take ownership via
//     `force: true + reason: <≥20 chars>` (the warp#3028 admin path)
//     instead of riding the rescue.
//
// The mirror inversion (empty request against a stamped row) also
// routes through wrong_holder_label: the caller has dropped its label
// but the row still has one, so the structural shape is the same as
// the orphan-rescue inverse — a label mismatch — and the loser sees
// currently_held_label naming the row's stamped agent.
func wrongAgentConflict(probe Item, agent string) error {
	rowAgent := ""
	if probe.ClaimerAgent != nil {
		rowAgent = *probe.ClaimerAgent
	}
	if rowAgent == agent {
		return nil
	}
	if agent != "" && rowAgent != "" {
		return fmt.Errorf("%w: %w", ErrConflict, &ClaimConflict{
			Reason:          ClaimConflictWrongAgent,
			CurrentlyHeldBy: rowAgent,
			ExpiresAt:       probe.LeaseExpiresAt,
			LastHeartbeatAt: probe.LastHeartbeatAt,
		})
	}
	holder := ""
	if probe.ClaimedBy != nil {
		holder = *probe.ClaimedBy
	}
	return fmt.Errorf("%w: %w", ErrConflict, &ClaimConflict{
		Reason:             ClaimConflictWrongHolderLabel,
		CurrentlyHeldBy:    holder,
		CurrentlyHeldLabel: rowAgent,
		ExpiresAt:          probe.LeaseExpiresAt,
		LastHeartbeatAt:    probe.LastHeartbeatAt,
	})
}

// sessionReservationConflict returns a structured
// ClaimConflictReservedForOtherSession when the row is still reserved to
// a DIFFERENT session inside the warp#4275 window, else nil. Called from
// the claim probe path AFTER the primary status='ready' UPDATE returned
// 0 rows: when the only reason the UPDATE missed is the session gate
// (the row is still ready, unreserved-by-label, deps satisfied), this
// names the holder + remaining window so the handler can emit a precise
// 409 instead of the flat catch-all ErrConflict.
//
// Fleet-fair fallbacks (return nil → fall through to the existing
// catch-all so behaviour is never WORSE than today):
//   - row carries no session (UpdatedBySession nil/empty),
//   - recorded session == requesting session (the claimer's own grace —
//     this should have won the UPDATE, but a concurrent restamp could
//     race; returning nil lets the caller retry/probe rather than emit a
//     spurious other-session refusal),
//   - requesting session empty (legacy no-session caller),
//   - window already lapsed (updated_at older than the window).
//
// machineLabel extracts the bare machine label from a full session
// identity: everything before the first "--" separator. A session
// identity is "<machine>--<context>" (warp#9597); the machine label is
// the stable operator identity, the context is the per-session suffix.
// Returns the input unchanged when no separator is present (bare label).
func machineLabel(session string) string {
	if i := strings.Index(session, "--"); i >= 0 {
		return session[:i]
	}
	return session
}

// The window math mirrors sessionReservationClause exactly so the probe
// and the UPDATE agree on the boundary; computed in Go here because the
// probe row is already in memory (no second round-trip).
func sessionReservationConflict(probe Item, agent string) error {
	if agent == "" || probe.UpdatedBySession == nil || *probe.UpdatedBySession == "" {
		return nil
	}
	if *probe.UpdatedBySession == agent {
		return nil
	}
	// warp#11496: same machine, different session suffix → no conflict.
	// The reservation exists for cross-machine fairness; two sessions on
	// the same machine (same bare label prefix) are the same operator.
	if machineLabel(*probe.UpdatedBySession) == machineLabel(agent) {
		return nil
	}
	elapsed := time.Since(probe.UpdatedAt)
	window := time.Duration(SessionReservationWindowSeconds) * time.Second
	if elapsed >= window {
		return nil
	}
	remaining := int((window - elapsed).Seconds())
	if remaining < 1 {
		remaining = 1
	}
	return fmt.Errorf("%w: %w", ErrConflict, &ClaimConflict{
		Reason:             ClaimConflictReservedForOtherSession,
		ReservedForSession: *probe.UpdatedBySession,
		LapsesInSeconds:    remaining,
	})
}

// parentReservationConflict returns a structured
// ClaimConflictReservedForOtherSession when the row's PARENT epic is
// reserved-in-window to a DIFFERENT session (warp#5702), else nil. The
// READ-side complement is parentReservationClause; this is the
// claim-path probe that names the holder so the 409 says WHICH session
// holds the epic and HOW LONG the window has left, instead of a flat
// ErrConflict. It is the parent-row analogue of sessionReservationConflict
// — same wire reason, same fields — because reservation-via-epic is the
// same conceptual lease as reservation-via-own-row (the EPIC pin: reuse
// the existing scheme, do not fork). No new API field is introduced.
//
// Fleet-fair fast-returns (nil → fall through to the catch-all so
// behaviour is never WORSE than today), mirroring parentReservationClause:
//   - no requesting session (legacy no-session caller),
//   - the row has no parent (top-level row).
//
// Only when both hold does it query the immediate parent (depth 1,
// matching warp#4276's cascade depth). The parent BLOCKS exactly when
// sessionReservationClause would refuse it: a non-NULL updated_by_session
// that differs from the requesting session AND a 120s window from the
// parent's updated_at still open. The query mirrors the clause's boundary
// (make_interval(secs => 120)) so the probe and the UPDATE agree; it
// returns the parent's holding session + the remaining seconds so the
// loser can wait the epic's window out rather than thrash. A missing /
// soft-deleted / fleet-fair parent yields no row → nil.
func (s *Store) parentReservationConflict(ctx context.Context, probe Item, agent string) error {
	if agent == "" || probe.ParentID == nil || *probe.ParentID == "" {
		return nil
	}
	row := s.Pool.QueryRow(ctx, fmt.Sprintf(`
		SELECT p.updated_by_session,
		       GREATEST(1, CEIL(EXTRACT(epoch FROM (
		           p.updated_at + make_interval(secs => %d) - now()))))::int
		FROM warp_items p
		WHERE p.id = $1::uuid
		  AND p.deleted_at IS NULL
		  AND p.updated_by_session IS NOT NULL
		  AND p.updated_by_session <> $2
		  AND $2 <> ''
		  AND p.updated_at > now() - make_interval(secs => %d)
	`, SessionReservationWindowSeconds, SessionReservationWindowSeconds),
		*probe.ParentID, agent)
	var holder string
	var lapsesIn int
	if err := row.Scan(&holder, &lapsesIn); err != nil {
		// pgx.ErrNoRows: no live parent is reserved-in-window to a
		// different session — fleet-fair, fall through. Any other scan
		// error is also treated as non-conflict so a transient parent
		// read never converts a genuine claimable row into a spurious
		// 409 (the UPDATE already refused; this is only the reason
		// enrichment). The claim still returns ErrConflict via the
		// caller's catch-all if the parent genuinely blocked.
		return nil
	}
	if lapsesIn < 1 {
		lapsesIn = 1
	}
	return fmt.Errorf("%w: %w", ErrConflict, &ClaimConflict{
		Reason:             ClaimConflictReservedForOtherSession,
		ReservedForSession: holder,
		LapsesInSeconds:    lapsesIn,
	})
}

// epicWipCapConflict returns a structured ClaimConflictEpicWipCap when
// the row's PARENT epic is at its per-epic WIP cap (warp#5783), else
// nil. The READ-side complement is epicWipCapClause; this is the
// claim-path probe that names WHICH epic is full, its cap N, and the M
// in_progress siblings holding the slots — the rich-error shape epic
// #273's depends_on gate established, because a flat 409 is useless for
// diagnosing why a claim was refused.
//
// Fleet-fair fast-return (nil → fall through to the catch-all so
// behaviour is never WORSE than today), mirroring epicWipCapClause: the
// row has no parent (a top-level row is never WIP-gated).
//
// The probe runs two small reads against the immediate parent (depth 1,
// matching the clause's scope). The first fetches the parent's number +
// cap and the live in_progress sibling count; it returns nil unless the
// parent carries a non-NULL cap AND that count has reached it (the exact
// condition epicWipCapClause refuses on). Only then does the second read
// collect the in_progress sibling numbers for the 409 body. A missing /
// soft-deleted / uncapped / under-cap parent yields nil, so a transient
// parent read never converts a genuine claimable row into a spurious
// 409 (the UPDATE already refused; this is only reason enrichment).
func (s *Store) epicWipCapConflict(ctx context.Context, probe Item) error {
	if probe.ParentID == nil || *probe.ParentID == "" {
		return nil
	}
	var parentNumber, capN, inProgress int
	row := s.Pool.QueryRow(ctx, `
		SELECT p.number,
		       p.max_concurrent_children,
		       (SELECT count(*) FROM warp_items c
		        WHERE c.parent_id = p.id
		          AND c.status = 'in_progress'
		          AND c.deleted_at IS NULL)
		FROM warp_items p
		WHERE p.id = $1::uuid
		  AND p.deleted_at IS NULL
		  AND p.max_concurrent_children IS NOT NULL
	`, *probe.ParentID)
	if err := row.Scan(&parentNumber, &capN, &inProgress); err != nil {
		// pgx.ErrNoRows: parent missing / soft-deleted / uncapped —
		// fleet-fair, fall through. Any other scan error is also treated
		// as non-conflict for the same reason parentReservationConflict
		// does: the enrichment must never manufacture a 409.
		return nil
	}
	if inProgress < capN {
		// Under cap — the claim UPDATE refused for some OTHER reason;
		// leave it to the catch-all so the right reason surfaces.
		return nil
	}
	return fmt.Errorf("%w: %w", ErrConflict, &ClaimConflict{
		Reason:                ClaimConflictEpicWipCap,
		WipCapParent:          parentNumber,
		WipCap:                capN,
		WipInProgressSiblings: s.inProgressSiblingNumbers(ctx, *probe.ParentID),
	})
}

// inProgressSiblingNumbers returns the `number`s of the children of
// parentID currently in_progress (not soft-deleted), ordered for a
// stable 409 body. Used only to populate the epic_wip_cap conflict
// detail; a query error yields a nil slice (the 409 still names the
// epic + cap, only the sibling list is omitted) so reason enrichment
// never converts to a hard failure.
func (s *Store) inProgressSiblingNumbers(ctx context.Context, parentID string) []int {
	rows, err := s.Pool.Query(ctx, `
		SELECT number FROM warp_items
		WHERE parent_id = $1::uuid
		  AND status = 'in_progress'
		  AND deleted_at IS NULL
		ORDER BY number
	`, parentID)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var numbers []int
	for rows.Next() {
		var n int
		if err := rows.Scan(&n); err != nil {
			return numbers
		}
		numbers = append(numbers, n)
	}
	return numbers
}

// claimUpdate is the single-statement UPDATE the public Claim
// retries on self-holder. Hoisted so the retry path stays readable
// and the SQL stays in one place — same shape as heartbeatUpdate.
//
// `agent` (warp #1163) is the per-agent identity supplied by the CLI;
// empty string round-trips through nullableAgent → SQL NULL so the
// column stays NULL when the caller did not supply one (legacy CLI,
// ad-hoc curl). The wire shape distinguishes these via JSON null vs
// JSON string, see Item.ClaimerAgent.
func (s *Store) claimUpdate(ctx context.Context, id, actor, agent string) (Item, error) {
	row := s.rubricClaimRow(ctx, claimUpdateSQL, id, actor, nullableAgent(agent), agent)
	return scanConflict(row)
}

// claimUpdateSQL is the primary claim UPDATE. Its status precondition is
// claimByIDStatusClause: ready, or a parked awaiting_merge row nobody
// holds (warp#18294). It is hoisted to
// a package-level var (built once via fmt.Sprintf over LeaseDuration-
// Minutes + the warp#4275 session window) so the substring-pinning
// tests (claim_session_reservation_test.go) can assert its shape without
// a live DB — same pattern as claimUpdateWithSilenceSQL.
//
// warp#4275 session gate: the SET stamps `updated_by_session=$4` so the
// claim (the claiming session's first mutation of the row) refreshes the
// reservation to the claimer — a sibling session is then refused for the
// next window, while the claimer can re-claim idempotently. The WHERE
// adds sessionReservationClause($4): the row is claimable only when it
// is unreserved (NULL session), reserved to THIS session ($4), claimed
// by a no-session caller ($4=”), or the window has lapsed. $3 (the
// nullable claimer_agent) and $4 (the bare requesting session) carry the
// same value via two binds: $3 round-trips empty→NULL for the
// claimer_agent column's wire-shape contract (warp#1163), while $4 stays
// the raw string so the `$4=”` fleet-fair fallback is reachable for a
// no-session caller (a NULL bind would make `$4=”` neither true nor
// false and silently refuse every legacy caller).
var claimUpdateSQL = fmt.Sprintf(`
	UPDATE warp_items
	SET claimed_by=$2, claimed_at=now(),
	    lease_expires_at=now() + interval '%d minutes',
	    last_heartbeat_at=now(),
	    status='in_progress', updated_at=now(),
	    claimer_agent=$3,
	    updated_by_session=NULLIF($4, ''),
	    cancel_requested=false, cancel_final=false,
	    claim_refusal=NULL, claim_refusal_at=NULL,
	    claim_refusal_count=0, claim_refusal_agent=NULL,
	    sibling_refused_count=0
	WHERE id=$1::uuid
	  AND deleted_at IS NULL
	  AND kind != 'initiative'
	  AND `+claimByIDStatusClause+`
	  AND quarantined_at IS NULL
	  AND (NULLIF(reserved_for,'') IS NULL OR reserved_for=$2 OR (reserved_until IS NOT NULL AND reserved_until < now()))
	  AND `+sessionReservationClause(4)+`
	  AND `+parentReservationClause(4)+`
	  AND `+epicWipCapClause()+`
	  AND (blocked_by='{}' OR NOT EXISTS (
	      SELECT 1 FROM warp_items b
	      WHERE b.id = ANY(warp_items.blocked_by) AND b.status != 'done'))
	  AND NOT `+unsatisfiedSourcePrerequisiteExistsForAlias("warp_items")+`
	RETURNING `+selectColumns, LeaseDurationMinutes)

// claimUpdateStaleLeaseSQL is the warp#3020 stale-lease recovery
// statement — the second attempt the claim path runs when the primary
// `status='ready'` UPDATE finds 0 rows. It takes an `in_progress` row
// whose lease has unambiguously expired (`lease_expires_at IS NOT NULL
// AND lease_expires_at < now()`) and rewrites it to the caller's
// identity, healing the structural class where a stale ghost claim
// would otherwise survive the lease-reclaim cron's next sweep window.
//
// Three subtleties:
//
//  1. The WHERE clause is the load-bearing race-safety guarantee. Two
//     callers racing to recover the same expired lease both see
//     `lease_expires_at < now()` true at SELECT-time, but Postgres re-
//     evaluates the WHERE after acquiring the row lock under READ
//     COMMITTED isolation — the second loser sees the just-extended
//     deadline and the UPDATE returns 0 rows. Same atomicity contract
//     as the primary `status='ready'` UPDATE; the recovery path is not
//     a second-class citizen.
//
//  2. `auto_release_on_silence_minutes=NULL` resets the per-claim
//     silence threshold the prior (now-defunct) session may have set
//     via ClaimAsWithSilence. The new claimer's preference, if any,
//     is applied via the silence-aware recovery sibling
//     (claimUpdateStaleLeaseWithSilenceSQL); the lease-only path
//     clears it so the prior session's choice does not silently
//     survive into the new claim.
//
//  3. We do NOT re-check blocked_by here. The row is already
//     in_progress, so it must have passed the gate when first
//     claimed; rechecking would introduce a regression-vs-stale-
//     blocker race that the primary path doesn't carry. Reserved_for
//     IS re-checked — the reservation contract is row-level and
//     orthogonal to who currently holds the lease.
var claimUpdateStaleLeaseSQL = fmt.Sprintf(`
	UPDATE warp_items
	SET claimed_by=$2, claimed_at=now(),
	    lease_expires_at=now() + interval '%d minutes',
	    last_heartbeat_at=now(),
	    last_activity_at=NULL,
	    status='in_progress', updated_at=now(),
	    claimer_agent=$3,
	    auto_release_on_silence_minutes=NULL,
	    cancel_requested=false,
	    claim_refusal=NULL, claim_refusal_at=NULL,
	    claim_refusal_count=0, claim_refusal_agent=NULL
	WHERE id=$1::uuid
	  AND deleted_at IS NULL
	  AND kind != 'initiative'
	  AND status='in_progress'
	  -- warp#17310: a final-cancelled row is never taken over; the lease sweep cancels it.
	  AND NOT cancel_final
	  AND lease_expires_at IS NOT NULL
	  AND lease_expires_at < now()
	  AND (NULLIF(reserved_for,'') IS NULL OR reserved_for=$2 OR (reserved_until IS NOT NULL AND reserved_until < now()))
	  AND NOT `+unsatisfiedSourcePrerequisiteExistsForAlias("warp_items")+`
	RETURNING `+selectColumns, LeaseDurationMinutes)

// claimUpdateStaleLeaseWithSilenceSQL is the silence-aware sibling of
// claimUpdateStaleLeaseSQL (warp#3020). Identical race-safety + reserved-
// for re-check; the only delta is `$4` for the new caller's silence
// threshold (mirrors claimUpdateWithSilenceSQL). The split keeps each
// statement greppable and the substring-pinning unit tests (claim_test.go)
// can assert each SQL shape independently.
var claimUpdateStaleLeaseWithSilenceSQL = fmt.Sprintf(`
	UPDATE warp_items
	SET claimed_by=$2, claimed_at=now(),
	    lease_expires_at=now() + interval '%d minutes',
	    last_heartbeat_at=now(),
	    last_activity_at=NULL,
	    status='in_progress', updated_at=now(),
	    claimer_agent=$3,
	    auto_release_on_silence_minutes=$4,
	    cancel_requested=false,
	    claim_refusal=NULL, claim_refusal_at=NULL,
	    claim_refusal_count=0, claim_refusal_agent=NULL
	WHERE id=$1::uuid
	  AND deleted_at IS NULL
	  AND kind != 'initiative'
	  AND status='in_progress'
	  -- warp#17310: a final-cancelled row is never taken over; the lease sweep cancels it.
	  AND NOT cancel_final
	  AND lease_expires_at IS NOT NULL
	  AND lease_expires_at < now()
	  AND (NULLIF(reserved_for,'') IS NULL OR reserved_for=$2 OR (reserved_until IS NOT NULL AND reserved_until < now()))
	  AND NOT `+unsatisfiedSourcePrerequisiteExistsForAlias("warp_items")+`
	RETURNING `+selectColumns, LeaseDurationMinutes)

// claimUpdateStaleLease runs the warp#3020 lease-only stale-lease
// recovery UPDATE. Returns ErrConflict (via scanConflict) when no row
// matches — i.e. the row is no longer in stale-lease state by the time
// the statement runs (sibling recovery won the race, cron swept it,
// reservation now points elsewhere). Caller threads ErrConflict up
// alongside the primary attempt's ErrConflict so the public Claim
// method's probe path is the single source of structured 409 detail.
func (s *Store) claimUpdateStaleLease(ctx context.Context, id, actor, agent string) (Item, error) {
	// A checked typed claim may never take over a stale holder's lease.
	if pathsOption(ctx) != nil {
		return Item{}, ErrConflict
	}
	row := s.rubricClaimRow(ctx, claimUpdateStaleLeaseSQL,
		id, actor, nullableAgent(agent))
	return scanConflict(row)
}

// claimUpdateStaleLeaseWithSilence is the silence-aware sibling of
// claimUpdateStaleLease (warp#3020). Same ErrConflict contract; the
// per-claim silence threshold rides through $4 the same way
// claimUpdateWithSilence threads it.
func (s *Store) claimUpdateStaleLeaseWithSilence(ctx context.Context, id, actor, agent string, silenceMinutes *int) (Item, error) {
	if pathsOption(ctx) != nil {
		return Item{}, ErrConflict
	}
	row := s.rubricClaimRow(ctx, claimUpdateStaleLeaseWithSilenceSQL,
		id, actor, nullableAgent(agent), silenceMinutes)
	return scanConflict(row)
}

// DefaultStaleHeartbeatThresholdSeconds is the warp#3938 default for
// "a held lease whose heartbeat is this old is a likely orphan". 5
// minutes — live agents heartbeat every 4-5 min (the devtools
// warp-claim keepalive loop), so a gap beyond 5 min means nobody is
// home. Tunable per deploy via WARP_STALE_HEARTBEAT_THRESHOLD_SECONDS;
// the handler reads the env var and passes the resolved value down.
const DefaultStaleHeartbeatThresholdSeconds = 300

// isHeartbeatStale reports whether the last heartbeat is older than
// thresholdSeconds (warp#10804). A nil heartbeat (never received) is
// treated as stale — a row claimed but never heartbeated is definitionally
// orphaned. Used by the same-label self-recovery path in ClaimAs /
// ClaimAsWithSilence to distinguish a crashed sibling (stale → allow
// takeover) from a live concurrent session (fresh → refuse).
func isHeartbeatStale(lastHeartbeatAt *time.Time, thresholdSeconds int) bool {
	if lastHeartbeatAt == nil {
		return true
	}
	return time.Since(*lastHeartbeatAt) >= time.Duration(thresholdSeconds)*time.Second
}

// claimTakeoverStaleHeartbeatSQL is the warp#3938 orphan-lease takeover
// statement. Sibling of claimUpdateStaleLeaseSQL (warp#3020) but gated
// on a stale HEARTBEAT rather than an expired LEASE: it rewrites an
// in_progress row held by ANOTHER actor whose last_heartbeat_at is
// older than $4 seconds to the caller's identity. The lease may still
// be notionally alive — the heartbeat is the liveness signal, not the
// lease deadline. The WHERE clause is the load-bearing race-safety
// guarantee: Postgres re-evaluates `last_heartbeat_at < now() - …`
// after acquiring the row lock under READ COMMITTED, so two callers
// racing to take over the same orphan both pass the SELECT-time check
// but only one wins the UPDATE (the loser sees the just-refreshed
// last_heartbeat_at and gets 0 rows → ErrConflict). reserved_for is
// re-checked (row-level contract, orthogonal to liveness); blocked_by
// is NOT (the row is already in_progress, so it passed that gate when
// first claimed — same reasoning as claimUpdateStaleLeaseSQL).
var claimTakeoverStaleHeartbeatSQL = fmt.Sprintf(`
	UPDATE warp_items
	SET claimed_by=$2, claimed_at=now(),
	    lease_expires_at=now() + interval '%d minutes',
	    last_heartbeat_at=now(),
	    last_activity_at=NULL,
	    status='in_progress', updated_at=now(),
	    claimer_agent=$3,
	    auto_release_on_silence_minutes=NULL,
	    cancel_requested=false,
	    claim_refusal=NULL, claim_refusal_at=NULL,
	    claim_refusal_count=0, claim_refusal_agent=NULL
	WHERE id=$1::uuid
	  AND deleted_at IS NULL
	  AND kind != 'initiative'
	  AND status='in_progress'
	  -- warp#17310: a final-cancelled row is never taken over; releasing it cancels the item.
	  AND NOT cancel_final
	  AND claimed_by IS NOT NULL
	  AND claimed_by <> $2
	  AND last_heartbeat_at IS NOT NULL
	  AND last_heartbeat_at < now() - make_interval(secs => $4::double precision)
	  AND (NULLIF(reserved_for,'') IS NULL OR reserved_for=$2 OR (reserved_until IS NOT NULL AND reserved_until < now()))
	RETURNING `+selectColumns, LeaseDurationMinutes)

// ClaimTakeoverStaleHeartbeat performs the warp#3938 orphan-lease
// takeover. It probes the row first so it can return a precise refusal:
//   - row not in_progress / not held by another → ClaimConflictWrongHolder
//     (the normal claim path is the right tool; nothing to take over).
//   - heartbeat fresher than thresholdSeconds → ClaimConflictTakeoverRefusedFresh
//     (protect the live agent; the loser waits cooperatively).
//   - heartbeat stale → atomic takeover via claimTakeoverStaleHeartbeatSQL.
//
// The probe-then-UPDATE shape carries an inherent TOCTOU window, but the
// UPDATE's WHERE clause re-checks staleness under the row lock, so a
// heartbeat that arrives between probe and UPDATE causes the UPDATE to
// match 0 rows and return ErrConflict — never a takeover of a row that
// became live. thresholdSeconds is resolved by the handler from
// WARP_STALE_HEARTBEAT_THRESHOLD_SECONDS (default
// DefaultStaleHeartbeatThresholdSeconds).
func (s *Store) ClaimTakeoverStaleHeartbeat(ctx context.Context, id, actor, agent string, thresholdSeconds int) (Item, error) {
	probe, probeErr := s.probeHeartbeat(ctx, id)
	if probeErr != nil {
		return Item{}, probeErr
	}
	// Not a takeover scenario: the row is not actively held by someone
	// else. Surface the standard wrong_holder/terminal shape so the
	// caller learns the force-takeover was inapplicable.
	if probe.Status == StatusDone || probe.Status == StatusCancelled {
		return Item{}, fmt.Errorf("%w: %w", ErrConflict, &ClaimConflict{
			Reason: ClaimConflictTerminal,
		})
	}
	if probe.Status != StatusInProgress || probe.ClaimedBy == nil || *probe.ClaimedBy == actor {
		return Item{}, fmt.Errorf("%w: %w", ErrConflict, &ClaimConflict{
			Reason:          ClaimConflictWrongHolder,
			CurrentlyHeldBy: derefString(probe.ClaimedBy),
			ExpiresAt:       probe.LeaseExpiresAt,
			LastHeartbeatAt: probe.LastHeartbeatAt,
		})
	}
	// Fresh heartbeat: refuse the takeover to protect a live agent.
	if probe.LastHeartbeatAt == nil ||
		time.Since(*probe.LastHeartbeatAt) < time.Duration(thresholdSeconds)*time.Second {
		return Item{}, fmt.Errorf("%w: %w", ErrConflict, &ClaimConflict{
			Reason:          ClaimConflictTakeoverRefusedFresh,
			CurrentlyHeldBy: *probe.ClaimedBy,
			ExpiresAt:       probe.LeaseExpiresAt,
			LastHeartbeatAt: probe.LastHeartbeatAt,
		})
	}
	// Stale heartbeat: atomic takeover. The UPDATE re-checks staleness
	// under the row lock; a 0-row result (sibling won the race, or a
	// heartbeat landed) scans as ErrConflict.
	row := s.Pool.QueryRow(ctx, claimTakeoverStaleHeartbeatSQL,
		id, actor, nullableAgent(agent), thresholdSeconds)
	return scanConflict(row)
}

// derefString returns the pointed-at string or "" for a nil pointer.
func derefString(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// claimTakeoverBootstrapOrphanSQL is the warp#4205 tier-4 takeover
// statement. Sibling of claimTakeoverStaleHeartbeatSQL (warp#3938)
// without the heartbeat-staleness gate: the bootstrap-orphan case
// (warp#4200, the warp#4205 trigger) has a FRESH heartbeat that the
// orphan daemon keeps writing after the owner shell crashed. The
// out-of-SQL gate is branch-state (zero commits beyond the
// gyrum-start-work bootstrap), re-probed by the handler immediately
// before invoking this path. The SQL just performs the atomic
// claim-identity transfer.
//
// reserved_for is honoured (orthogonal to liveness); blocked_by is NOT
// re-checked (the row passed it when first claimed — same reasoning as
// claimTakeoverStaleHeartbeatSQL). A 0-row result (sibling won the race
// or the row terminated between probe and UPDATE) scans as ErrConflict
// — never a silent re-flip of a terminal status.
var claimTakeoverBootstrapOrphanSQL = fmt.Sprintf(`
	UPDATE warp_items
	SET claimed_by=$2, claimed_at=now(),
	    lease_expires_at=now() + interval '%d minutes',
	    last_heartbeat_at=now(),
	    last_activity_at=NULL,
	    status='in_progress', updated_at=now(),
	    claimer_agent=$3,
	    auto_release_on_silence_minutes=NULL,
	    cancel_requested=false,
	    claim_refusal=NULL, claim_refusal_at=NULL,
	    claim_refusal_count=0, claim_refusal_agent=NULL
	WHERE id=$1::uuid
	  AND deleted_at IS NULL
	  AND kind != 'initiative'
	  AND status='in_progress'
	  -- warp#17310: a final-cancelled row is never taken over; releasing it cancels the item.
	  AND NOT cancel_final
	  AND claimed_by IS NOT NULL
	  AND claimed_by <> $2
	  AND (NULLIF(reserved_for,'') IS NULL OR reserved_for=$2 OR (reserved_until IS NOT NULL AND reserved_until < now()))
	RETURNING `+selectColumns, LeaseDurationMinutes)

// ClaimTakeoverBootstrapOrphan performs the warp#4205 tier-4 takeover.
// The branch-state gate (commit_count == 1, files_changed_vs_main == 0,
// bootstrap-commit-found) is the caller's responsibility — re-probed by
// the handler via the gh-API immediately before this call. The store
// just confirms a different actor still holds the row in_progress and
// atomically transfers the claim identity.
//
// Returns ClaimConflictTerminal for done/cancelled rows, ClaimConflictWrongHolder
// when the row is unclaimed / held by the same actor / not in_progress,
// and ErrConflict on a 0-row UPDATE (lost a race to a sibling takeover
// or the row terminated between probe and UPDATE).
func (s *Store) ClaimTakeoverBootstrapOrphan(ctx context.Context, id, actor, agent string) (Item, error) {
	probe, probeErr := s.probeHeartbeat(ctx, id)
	if probeErr != nil {
		return Item{}, probeErr
	}
	if probe.Status == StatusDone || probe.Status == StatusCancelled {
		return Item{}, fmt.Errorf("%w: %w", ErrConflict, &ClaimConflict{
			Reason: ClaimConflictTerminal,
		})
	}
	if probe.Status != StatusInProgress || probe.ClaimedBy == nil || *probe.ClaimedBy == actor {
		return Item{}, fmt.Errorf("%w: %w", ErrConflict, &ClaimConflict{
			Reason:          ClaimConflictWrongHolder,
			CurrentlyHeldBy: derefString(probe.ClaimedBy),
			ExpiresAt:       probe.LeaseExpiresAt,
			LastHeartbeatAt: probe.LastHeartbeatAt,
		})
	}
	row := s.Pool.QueryRow(ctx, claimTakeoverBootstrapOrphanSQL,
		id, actor, nullableAgent(agent))
	return scanConflict(row)
}

var claimUpdateAgentMismatchSQL = fmt.Sprintf(`
	WITH agent_proof AS (
		SELECT wa.label,
		       wa.current_ticket_id,
		       wa.last_heartbeat_at AS agent_last_heartbeat_at
		FROM warp_agents wa
		WHERE wa.label=$4
		  AND wa.current_ticket_id IS NOT NULL
		  AND wa.current_ticket_id=$7::uuid
		  AND wa.last_heartbeat_at > $6
		FOR UPDATE
	)
	UPDATE warp_items
	SET claimed_by=$2, claimed_at=now(),
	    lease_expires_at=now() + interval '%d minutes',
	    last_heartbeat_at=now(),
	    last_activity_at=NULL,
	    status='in_progress', updated_at=now(),
	    claimer_agent=$3,
	    auto_release_on_silence_minutes=$5,
	    cancel_requested=false,
	    claim_refusal=NULL, claim_refusal_at=NULL,
	    claim_refusal_count=0, claim_refusal_agent=NULL
	FROM agent_proof
	WHERE id=$1::uuid
	  AND deleted_at IS NULL
	  AND kind != 'initiative'
	  AND status='in_progress'
	  -- warp#17310: a final-cancelled row is never taken over; releasing it cancels the item.
	  AND NOT cancel_final
	  AND claimed_by=$4
	  AND (NULLIF(reserved_for,'') IS NULL OR reserved_for=$2 OR (reserved_until IS NOT NULL AND reserved_until < now()))
	  AND agent_proof.label=warp_items.claimed_by
	  AND agent_proof.current_ticket_id <> warp_items.id
	  AND agent_proof.agent_last_heartbeat_at > COALESCE(warp_items.last_heartbeat_at, warp_items.claimed_at, '-infinity'::timestamptz)
	RETURNING `+selectColumns, LeaseDurationMinutes)

// ClaimFromAgentMismatch transfers a live claim when warp_agents proves
// the current holder is working a different ticket (warp#3567). The
// caller supplies the stale holder and current_ticket_id observed at the
// handler edge plus a freshness cutoff; the UPDATE locks and rechecks
// that exact agent proof so a stale pre-read cannot steal a valid lease
// after the holder switches back to this item or another item.
func (s *Store) ClaimFromAgentMismatch(
	ctx context.Context,
	id, actor, agent, staleHolder, currentTicketID string,
	agentFreshAfter time.Time,
	silenceMinutes *int,
) (Item, error) {
	// Match the ordinary preflight's health-time boundary even if the
	// transfer later waits for the item lock.
	cutoff := time.Now().Add(-PipelineHealthMaxAge)
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return Item{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	// The UPDATE's agent-proof CTE locks the agent before the item. Keep
	// the same lock order while taking the item lock for the preflight.
	var proofLabel string
	err = tx.QueryRow(ctx, `SELECT label FROM warp_agents WHERE label=$1 FOR UPDATE`, staleHolder).Scan(&proofLabel)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return Item{}, fmt.Errorf("lock agent proof: %w", err)
	}
	var lockedID string
	err = tx.QueryRow(ctx, `SELECT id::text FROM warp_items WHERE id=$1::uuid AND deleted_at IS NULL FOR UPDATE`, id).Scan(&lockedID)
	if errors.Is(err, pgx.ErrNoRows) {
		return Item{}, ErrNotFound
	}
	if err != nil {
		return Item{}, fmt.Errorf("lock force recovery item: %w", err)
	}
	if err := s.checkAgentMismatchPrerequisites(ctx, tx, id, cutoff); err != nil {
		return Item{}, err
	}
	if err := checkLoanGate(ctx, tx, id, actor); err != nil {
		return Item{}, err
	}
	row := tx.QueryRow(ctx, claimUpdateAgentMismatchSQL,
		id, actor, nullableAgent(agent), staleHolder, silenceMinutes, agentFreshAfter, currentTicketID)
	it, err := scanConflict(row)
	if err != nil {
		return Item{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return Item{}, fmt.Errorf("commit agent mismatch recovery: %w", err)
	}
	return it, nil
}

// The item lock serializes source writers with this read and the transfer.
// Both prerequisite families are read by one statement snapshot, so a
// delivery transition cannot interleave with the source explanation.
func (s *Store) checkAgentMismatchPrerequisites(ctx context.Context, tx pgx.Tx, id string, cutoff time.Time) error {
	rows, err := tx.Query(ctx, `WITH source_parts AS MATERIALIZED (
		SELECT warp_unmet_source_parts($1::uuid)::text AS missing
	)
	SELECT dep.dep_id::text, d.status, d.kind, d.health_last_passed_at, source_parts.missing
	FROM warp_items parent
	CROSS JOIN source_parts
	LEFT JOIN LATERAL unnest(parent.depends_on) WITH ORDINALITY AS dep(dep_id, ordinal) ON true
	LEFT JOIN warp_items d ON d.id=dep.dep_id AND d.deleted_at IS NULL
	WHERE parent.id=$1::uuid AND parent.deleted_at IS NULL
	ORDER BY dep.ordinal`, id)
	if err != nil {
		return sourceDecisionQueryError("agent mismatch prerequisites", err)
	}
	defer rows.Close()
	var deliveryErr error
	var sourceJSON string
	// The LEFT JOIN still yields one row for empty depends_on, carrying sourceJSON.
	for rows.Next() {
		var depID, status, kind *string
		var lastPassed *time.Time
		if err := rows.Scan(&depID, &status, &kind, &lastPassed, &sourceJSON); err != nil {
			return sourceDecisionQueryError("scan agent mismatch prerequisites", err)
		}
		if depID != nil && deliveryErr == nil {
			deliveryErr = dependsOnFailure(*depID, status, kind, lastPassed, cutoff)
		}
	}
	if err := rows.Err(); err != nil {
		return sourceDecisionQueryError("iterate agent mismatch prerequisites", err)
	}
	var missing []SourcePrerequisiteReason
	if err := json.Unmarshal([]byte(sourceJSON), &missing); err != nil {
		return sourceAuthorityError("decode agent mismatch source prerequisites", err)
	}
	if deliveryErr != nil {
		return deliveryErr
	}
	if len(missing) > 0 {
		return fmt.Errorf("%w: %w", ErrConflict, &ClaimConflict{
			Reason: ClaimConflictSourcePrerequisiteUnsatisfied, SourcePrerequisites: missing,
		})
	}
	return nil
}

// claimUpdateWithSilenceSQL is the warp#1635 / EPIC warp#1568 (EFF-8
// Phase 2) variant of claimUpdate that additionally persists the per-
// claim silence threshold. Hoisted to a package-level constant so the
// SQL invariants are pinned by auto_release_on_silence_test.go without
// needing a live DB — same pattern as reclaimExpiredLeasesSQL.
//
// $4 = auto_release_on_silence_minutes (nullable INT). The handler
// passes a *int that nullifies to "off; cron falls back to the
// LeaseDurationMinutes default" — every caller of the legacy
// claimUpdate path keeps that behaviour because they never invoke
// this statement; only the new public ClaimAsWithSilence does.
//
// We splice LeaseDurationMinutes into the literal SQL because Postgres
// does not allow parameter binding inside `interval` literals; the
// constant is the single source-of-truth for both the heartbeat-
// extension and the sweep.
var claimUpdateWithSilenceSQL = fmt.Sprintf(`
	UPDATE warp_items
	SET claimed_by=$2, claimed_at=now(),
	    lease_expires_at=now() + interval '%d minutes',
	    last_heartbeat_at=now(),
	    status='in_progress', updated_at=now(),
	    claimer_agent=$3,
	    updated_by_session=NULLIF($5, ''),
	    auto_release_on_silence_minutes=$4,
	    cancel_requested=false, cancel_final=false,
	    claim_refusal=NULL, claim_refusal_at=NULL,
	    claim_refusal_count=0, claim_refusal_agent=NULL,
	    sibling_refused_count=0
	WHERE id=$1::uuid
	  AND deleted_at IS NULL
	  AND kind != 'initiative'
	  AND `+claimByIDStatusClause+`
	  AND quarantined_at IS NULL
	  AND (NULLIF(reserved_for,'') IS NULL OR reserved_for=$2 OR (reserved_until IS NOT NULL AND reserved_until < now()))
	  AND `+sessionReservationClause(5)+`
	  AND `+parentReservationClause(5)+`
	  AND `+epicWipCapClause()+`
	  AND (blocked_by='{}' OR NOT EXISTS (
	      SELECT 1 FROM warp_items b
	      WHERE b.id = ANY(warp_items.blocked_by) AND b.status != 'done'))
	  AND NOT `+unsatisfiedSourcePrerequisiteExistsForAlias("warp_items")+`
	RETURNING `+selectColumns, LeaseDurationMinutes)

// claimUpdateWithSilence is the silence-aware sibling of claimUpdate
// (warp#1635 / EPIC warp#1568 — EFF-8 Phase 2). Used by
// ClaimAsWithSilence when the caller supplies an
// auto_release_on_silence_minutes value at /claim time. Without the
// value the handler routes through the legacy claimUpdate so existing
// callers and the legacy lease-only path stay byte-identical.
//
// silenceMinutes is a *int rather than int + sentinel so the wire-
// shape contract is honest: nil = "agent did not opt in; the cron
// falls back to the 15-min lease default"; a non-nil positive integer
// = "auto-release after N minutes of silence". Negative / zero values
// are rejected by the handler before this function ever runs (decode-
// time validation is the right edge per the same pattern as
// estimated_size and priority).
func (s *Store) claimUpdateWithSilence(ctx context.Context, id, actor, agent string, silenceMinutes *int) (Item, error) {
	row := s.rubricClaimRow(ctx, claimUpdateWithSilenceSQL,
		id, actor, nullableAgent(agent), silenceMinutes, agent)
	return scanConflict(row)
}

// ClaimAsWithSilence is ClaimAs plus the optional EFF-8 Phase 2
// per-claim silence threshold (warp#1635 / EPIC warp#1568). When
// silenceMinutes is non-nil and > 0 the lease-reclaim cron will
// auto-release the row after that many minutes of silence (no v1 or
// v2 heartbeat) instead of waiting for the universal 15-minute lease
// default; the per-row column the cron's COALESCE consults is set on
// the same atomic claim UPDATE so the threshold takes effect from the
// instant the claim succeeds.
//
// Belt-and-suspenders to Phase 1's wrapper-side rate-limit detection
// from devtools PR #349. Phase 1 covers the loud-failure path
// (wrapper sees the RL-shaped stderr and releases). Phase 2 covers
// the silent-death path (OOM, segfault, wrapper crash before the
// detection loop runs). They compose: an agent that declares a tight
// threshold gets the silent-death floor too.
//
// nil silenceMinutes means "no opt-in; behave exactly like ClaimAs"
// — the row's auto_release_on_silence_minutes column persists as
// NULL and the cron falls back to the LeaseDurationMinutes default.
// Validation of "> 0" lives at the handler edge; the store accepts
// whatever the caller passes so a contract-level positive-integer
// rule shipped tomorrow doesn't require touching this method.
func (s *Store) ClaimAsWithSilence(ctx context.Context, id, actor, agent string, silenceMinutes *int) (Item, error) {
	if silenceMinutes == nil {
		return s.ClaimAs(ctx, id, actor, agent)
	}
	if err := s.refuseInitiativeExecution(ctx, id, "claim"); err != nil {
		return Item{}, err
	}
	if err := s.checkClaimPrerequisites(ctx, id); err != nil {
		return Item{}, err
	}
	if err := s.CheckLoanGate(ctx, id, actor); err != nil {
		return Item{}, err
	}
	it, err := s.claimUpdateWithSilence(ctx, id, actor, agent, silenceMinutes)
	if err == nil {
		return it, nil
	}
	if !errors.Is(err, ErrConflict) {
		return Item{}, err
	}
	// Match ClaimAs: an unreadable source relation remains a server error,
	// never an inferred absence of prerequisites or a fabricated 409.
	if sourceErr := s.CheckSourcePrerequisites(ctx, id); sourceErr != nil {
		return Item{}, sourceErr
	}
	// Warp#3020 stale-lease recovery (silence-aware sibling): same
	// contract as ClaimAs's recovery branch; the only delta is the
	// silence threshold rides through so a new caller opting into
	// silent-death detection gets their value persisted on recovery
	// rather than inheriting the prior session's choice.
	if p := pathsOption(ctx); p != nil && !p.holder {
		return Item{}, err
	}
	if rec, recErr := s.claimUpdateStaleLeaseWithSilence(ctx, id, actor, agent, silenceMinutes); recErr == nil {
		log.Printf("claim: stale-lease recovery on item=%s by actor=%s (silence-aware)", id, actor)
		return rec, nil
	} else if !errors.Is(recErr, ErrConflict) {
		return Item{}, recErr
	}
	// Self-holder + different-holder + terminal probe: identical
	// shape to ClaimAs. Hoisted into a shared probe helper would
	// remove the duplication but coupling that helper to two callers'
	// future divergence (e.g. silence-aware self-holder may want to
	// refresh the threshold; the legacy path does not) is the
	// standing concern. Today the bodies are identical; revisit on
	// the first divergence.
	probe, probeErr := s.probeHeartbeat(ctx, id)
	if probeErr != nil {
		return Item{}, probeErr
	}
	if probe.Kind == KindInitiative {
		return Item{}, initiativeExecutionError("claim")
	}
	if probe.Status == StatusInProgress &&
		probe.ClaimedBy != nil && *probe.ClaimedBy == actor {
		// Warp #2185 hardening, mirror of ClaimAs: refuse the second
		// session's claim when the request's agent_name differs from
		// the row's recorded claimer_agent (both non-empty). Empty
		// request or NULL row agent fall through to the warp #405
		// idempotent extend so legacy CLI clients keep working.
		if conflict := wrongAgentConflict(probe, agent); conflict != nil {
			// warp#10804: same-label stale-heartbeat self-recovery,
			// mirror of ClaimAs. The holder's heartbeat went stale —
			// the session is dead. Allow the sibling to take over.
			if isHeartbeatStale(probe.LastHeartbeatAt, DefaultStaleHeartbeatThresholdSeconds) {
				rec, err := s.claimRetryUpdate(ctx, id, actor, agent)
				if err != nil {
					return Item{}, err
				}
				rec.SelfRecovered = true
				return rec, nil
			}
			return Item{}, conflict
		}
		// Self-holder retry routes through the heartbeat path so the
		// lease ratchets forward — same idempotent contract as ClaimAs.
		// The silence threshold is NOT refreshed: a same-actor re-
		// claim is the documented `gyrum-start-work --ticket` pattern
		// from warp #405, which re-POSTs /claim under the same session
		// AFTER the initial claim already set the threshold; refreshing
		// it would silently extend the silence allowance every retry.
		return s.claimRetryUpdate(ctx, id, actor, agent)
	}
	if probe.Status == StatusInProgress &&
		probe.ClaimedBy != nil && *probe.ClaimedBy != actor {
		return Item{}, fmt.Errorf("%w: %w", ErrConflict, &ClaimConflict{
			Reason:          ClaimConflictWrongHolder,
			CurrentlyHeldBy: *probe.ClaimedBy,
			ExpiresAt:       probe.LeaseExpiresAt,
			LastHeartbeatAt: probe.LastHeartbeatAt,
		})
	}
	if probe.Status == StatusDone || probe.Status == StatusCancelled {
		return Item{}, fmt.Errorf("%w: %w", ErrConflict, &ClaimConflict{
			Reason: ClaimConflictTerminal,
		})
	}
	// Session-granular reservation (warp#4275): same probe-path check as
	// ClaimAs above — a row still ready but reserved to a different
	// session inside the window surfaces the structured reason.
	if conflict := sessionReservationConflict(probe, agent); conflict != nil {
		return Item{}, conflict
	}
	// PARENT-EPIC reservation (warp#5702): same probe-path check as
	// ClaimAs above — a row whose parent epic is reserved-in-window to a
	// different session surfaces the structured reason naming the parent's
	// holder. Keeps the silence-aware path symmetric with the plain path.
	if conflict := s.parentReservationConflict(ctx, probe, agent); conflict != nil {
		return Item{}, conflict
	}
	// PER-EPIC WIP cap (warp#5783): same probe-path check as ClaimAs
	// above — a row whose parent epic is at its max_concurrent_children
	// cap surfaces the structured epic_wip_cap reason. Keeps the
	// silence-aware path symmetric with the plain path.
	if conflict := s.epicWipCapConflict(ctx, probe); conflict != nil {
		return Item{}, conflict
	}
	return Item{}, ErrConflict
}

// nullableAgent collapses the empty-string sentinel to *string=nil so
// the SQL driver writes a real NULL rather than an empty string —
// matches the warp #1163 wire-shape contract that distinguishes
// "agent did not supply identity" (JSON null) from any non-empty
// supplied value. Trims whitespace so a CLI that picks up a stray
// newline from an env var does not accidentally store "KK2\n".
func nullableAgent(agent string) *string {
	trimmed := strings.TrimSpace(agent)
	if trimmed == "" {
		return nil
	}
	return &trimmed
}

// MarkHealthPassed records a successful health probe for a
// kind=pipeline row (epic #273). Only passed=true updates the
// timestamp; passed=false leaves health_last_passed_at unchanged so
// the staleness rule (>24h) eventually fires and downstream claims
// start refusing on their own. Returns ErrNotFound when the row is
// missing or soft-deleted.
func (s *Store) MarkHealthPassed(ctx context.Context, id string, checkedAt time.Time) error {
	tag, err := s.Pool.Exec(ctx, `
		UPDATE warp_items
		SET health_last_passed_at = $2, updated_at = now()
		WHERE id = $1::uuid AND deleted_at IS NULL
	`, id, checkedAt)
	if err != nil {
		return fmt.Errorf("mark health passed: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// Heartbeat extends the claimer's lease by LeaseDurationMinutes.
//
// Idempotency contract (warp #388): when the caller's actor label
// matches `claimed_by` on an in_progress row, the call MUST succeed
// and return the row with a fresh lease. Same-actor heartbeats are
// the agent's only liveness signal — refusing them flips the row
// back to `ready` mid-task and the operator's kanban loses the card.
//
// On UPDATE-zero-rows we probe the row to distinguish:
//   - same-holder + in_progress (transient race / visibility blip):
//     retry the UPDATE once. Postgres' read-committed visibility lets
//     a follow-up statement see a sibling transaction's commit, so a
//     legitimate race-loser succeeds on the second try.
//   - different holder: HeartbeatConflict{wrong_holder, currently_held_by, expires_at}.
//   - no claimer (status=ready/blocked/...): HeartbeatConflict{not_claimed}.
//   - row missing or soft-deleted: ErrNotFound.
//
// Both HeartbeatConflict variants wrap ErrConflict so handler code
// (writeClaimError) keeps mapping the bare error to 409. The richer
// fields ride along via errors.As for the heartbeat-specific body.
func (s *Store) Heartbeat(ctx context.Context, id, actor string) (Item, error) {
	return s.HeartbeatAs(ctx, id, actor, "")
}

// HeartbeatAs is Heartbeat plus the optional agent identity from
// warp #1163. Same precedence rules as ClaimAs — the CLI composes,
// the API stores. Empty `agent` keeps the existing claimer_agent
// column value untouched (so a heartbeat from a CLI that has not
// been updated yet does NOT clobber a previously-recorded identity);
// non-empty refreshes the column to the supplied value (so a same-
// agent re-entry under a re-spawned name updates correctly).
//
// This is the v1 entry point: last_activity_at is NOT updated. Use
// HeartbeatActivity for v2 callers that have observed real agent
// progress (warp #1425 / ADR-138).
func (s *Store) HeartbeatAs(ctx context.Context, id, actor, agent string) (Item, error) {
	return s.heartbeatAs(ctx, id, actor, agent, false)
}

// HeartbeatActivity is HeartbeatAs plus the activity-gated flag from
// ADR-138 / warp #1425. Sets last_activity_at = now() in the same
// UPDATE that extends the lease. The caller (the heartbeat HTTP
// handler) only routes here when the request body declares
// `schema_version: 2`; v1 callers stay on HeartbeatAs and the column
// remains at whatever value it last held (NULL for rows that pre-date
// the activity-gated rollout).
//
// Phase 1b ships this method; Phase 4 / H4.2 (auto-release on stall)
// is the consumer that finally reads the column. The two travel
// independently so the data path can deploy and bake before the
// behaviour-changing sweep flips on.
func (s *Store) HeartbeatActivity(ctx context.Context, id, actor, agent string) (Item, error) {
	return s.heartbeatAs(ctx, id, actor, agent, true)
}

// heartbeatAs is the shared implementation of the v1 (HeartbeatAs)
// and v2 (HeartbeatActivity) entry points. The recordActivity flag is
// the single load-bearing difference between the two — see
// heartbeatUpdate's doc comment for the SQL split.
func (s *Store) heartbeatAs(ctx context.Context, id, actor, agent string, recordActivity bool) (Item, error) {
	it, err := s.heartbeatUpdate(ctx, id, actor, agent, recordActivity)
	if err == nil {
		return it, nil
	}
	if !errors.Is(err, ErrConflict) {
		return Item{}, err
	}
	// Probe to distinguish the four 0-row cases.
	probe, probeErr := s.probeHeartbeat(ctx, id)
	if probeErr != nil {
		return Item{}, probeErr
	}
	// Same-holder + in_progress: a sibling commit may have shifted
	// the row's MVCC snapshot under us. Retry once. If it still
	// misses, surface a structured conflict naming the holder so the
	// caller (us) is visible — better than a flat 409 the operator
	// has to spelunk to interpret.
	if probe.Status == StatusInProgress &&
		probe.ClaimedBy != nil && *probe.ClaimedBy == actor {
		it, err := s.heartbeatUpdate(ctx, id, actor, agent, recordActivity)
		if err == nil {
			return it, nil
		}
		if !errors.Is(err, ErrConflict) {
			return Item{}, err
		}
		// Two attempts both saw 0 rows but the probe says we are
		// the claimer — the row is being mutated by another writer
		// (e.g. a /complete or /release racing with us). Surface
		// as wrong_holder pointing at ourselves so the caller can
		// see the contention rather than guess at an opaque 409.
		return Item{}, fmt.Errorf("%w: %w", ErrConflict, &HeartbeatConflict{
			Reason:          HeartbeatConflictWrongHolder,
			CurrentlyHeldBy: actor,
			ExpiresAt:       probe.LeaseExpiresAt,
		})
	}
	if probe.ClaimedBy != nil && *probe.ClaimedBy != actor {
		// Warp#3020: the row IS claimed, but by a label other than the
		// caller's token-derived label. Emit the lease_not_yours_anymore
		// reason so the devtools heartbeat loop self-terminates (per
		// warp#2975) without the operator having to parse the difference
		// from the racing-writer wrong_holder case below.
		return Item{}, fmt.Errorf("%w: %w", ErrConflict, &HeartbeatConflict{
			Reason:          HeartbeatConflictLeaseNotYoursAnymore,
			CurrentlyHeldBy: *probe.ClaimedBy,
			ExpiresAt:       probe.LeaseExpiresAt,
		})
	}
	// claimed_by is NULL — the row sits ready/blocked/done/cancelled
	// with no live tenant. Most commonly: a sweep reclaimed the lease
	// because the agent stopped heartbeating. Naming the case lets the
	// caller decide to /claim again rather than retrying /heartbeat
	// forever.
	return Item{}, fmt.Errorf("%w: %w", ErrConflict, &HeartbeatConflict{
		Reason: HeartbeatConflictNotClaimed,
	})
}

// claimRetryUpdate rechecks admission for POST /claim retries.
// Ongoing POST /heartbeat renewal uses heartbeatUpdate directly.
func (s *Store) claimRetryUpdate(ctx context.Context, id, actor, agent string) (Item, error) {
	row := s.rubricClaimRow(ctx, heartbeatUpdateSQL(false), id, actor, nullableAgent(agent))
	return scanConflict(row)
}

// heartbeatUpdate is the single-statement UPDATE the public Heartbeat
// retries on transient race. Hoisted so the retry path stays readable
// and the SQL stays in one place.
//
// `agent` (warp #1163) refreshes claimer_agent to the supplied value
// when non-empty; nil preserves whatever the column already holds
// (COALESCE($3, claimer_agent)). This matters for the back-compat
// path where the heartbeat is initiated by a CLI that has not yet
// learned about claimer_agent — the column stays at whatever the
// original claim wrote, instead of getting clobbered to NULL on
// every legacy heartbeat.
//
// `recordActivity` (warp #1425 / ADR-138) — when true, the UPDATE
// also sets `last_activity_at = now()`. This is the v2 heartbeat
// shape: a CLI that emits `schema_version: 2` in the request body
// is asserting "the agent did real work since the last tick". v1
// heartbeats (no body, or body without `schema_version: 2`) leave
// the column untouched so legacy CLIs are not penalised during the
// rollout window per ADR-138 §Backward-compat. The lease-extension
// behaviour itself is identical for both shapes — Phase 1b ships the
// recording path; Phase 3 (post-adoption) is when the lease-expiry
// sweep flips to read last_activity_at.
func (s *Store) heartbeatUpdate(ctx context.Context, id, actor, agent string, recordActivity bool) (Item, error) {
	row := s.claimRow(ctx, heartbeatUpdateSQL(recordActivity), id, actor, nullableAgent(agent))
	return scanConflict(row)
}

// heartbeatUpdateSQL builds the canonical heartbeat UPDATE — the single
// source of truth for both the pool heartbeatUpdate and the
// chokepoint-routed heartbeatUpdateTx (warp#8525), so the lease-extension
// SQL and its claimer-state WHERE filter can never drift between the
// audited and un-audited paths.
//
// Two SQL shapes — one for the v1 path (single timestamp column) and one
// for the v2 path (additionally writes last_activity_at). The split keeps
// each statement greppable and the v1 path's wire shape byte-identical to
// its pre-warp-#1425 form so review history's "what does heartbeat do?"
// answer doesn't drift.
func heartbeatUpdateSQL(recordActivity bool) string {
	if recordActivity {
		return fmt.Sprintf(`
			UPDATE warp_items
			SET lease_expires_at = now() + interval '%d minutes',
			    last_heartbeat_at = now(), last_activity_at = now(),
			    updated_at = now(),
			    claimer_agent = COALESCE($3, claimer_agent)
			WHERE id=$1::uuid AND deleted_at IS NULL
			  AND status='in_progress' AND claimed_by=$2
			RETURNING `+selectColumns, LeaseDurationMinutes)
	}
	return fmt.Sprintf(`
		UPDATE warp_items
		SET lease_expires_at = now() + interval '%d minutes',
		    last_heartbeat_at = now(), updated_at = now(),
		    claimer_agent = COALESCE($3, claimer_agent)
		WHERE id=$1::uuid AND deleted_at IS NULL
		  AND status='in_progress' AND claimed_by=$2
		RETURNING `+selectColumns, LeaseDurationMinutes)
}

// probeHeartbeat reads the (live, non-soft-deleted) row so the
// Heartbeat retry path can distinguish "same-holder race" from
// "different holder" from "not claimed". Returns ErrNotFound when the
// row is missing or soft-deleted.
func (s *Store) probeHeartbeat(ctx context.Context, id string) (Item, error) {
	row := s.Pool.QueryRow(ctx, `
		SELECT `+selectColumns+`
		FROM warp_items
		WHERE id=$1::uuid AND deleted_at IS NULL
	`, id)
	it, err := scanRow(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return Item{}, ErrNotFound
	}
	if err != nil {
		return Item{}, fmt.Errorf("heartbeat probe: %w", err)
	}
	return it, nil
}

// Complete marks the claimer's item done, optionally attaching a PR URL.
// Complete marks the in-progress item done. Optionally persists
// close-prose (warp#2909) via the `resolution` arg — non-nil values
// overwrite any existing prose; nil leaves the column as-is so a
// retry that omits the field doesn't clobber a previously-recorded
// rationale. Same COALESCE shape `pr_url` follows so the field
// composes cleanly with the existing terminal-state guard.
func (s *Store) Complete(ctx context.Context, id, actor string, prURL, previewURL, resolution *string) (Item, error) {
	row := s.Pool.QueryRow(ctx, completeSQL, id, actor, prURL, previewURL, resolution)
	return scanCompletionConflict(ctx, s.Pool, id, row)
}

// completeSQL is the canonical /complete UPDATE, hoisted to a package
// const (warp#8502) so the pool path (Complete) and the in-transaction
// audited path (CompleteAudited → completeTx) run one statement and can
// never drift in column order or claimer-state filter.
//
// The status filter admits awaiting_merge alongside in_progress
// (warp#12463, EPIC warp#12450): awaiting_merge is the parked
// in-flight state the review-approval webhook flips a claimed row into
// (SetAwaitingMerge keeps claimed_by), and the claimer closing it once
// the PR has merged IS the post-review tail — the drain worker's tally
// (warp#12456) and the merge-triggered warp-complete sweep both ride
// this verb. Pre-fix the filter refused awaiting_merge rows with a
// flat 409, so the tally could never land on exactly the rows the
// drain candidate query prioritises — the answerer acceptance harness
// caught it end-to-end.
//
// The filter also admits delivery_pending (warp#15405): the
// delivery-receipt gate's parked state for a merged-but-undeployed PR.
// ParkDeliveryPending retains claimed_by, so the claimer's /complete
// retry once the deploy receipt goes healthy closes the row through
// this same verb — no dedicated unpark-then-complete round trip.
//
// completed_by capture (warp#4196): the supervisor /complete path
// preserves claimed_by, but the throughput JOIN in
// internal/agents/agents.go reads from completed_by for one canonical
// column across every done-path (Complete + CompleteAdmin +
// CompleteEpicVerified + AutoTallyClose + parent_cascade). Setting it to
// the actor (which under the WHERE must equal claimed_by) mirrors the
// existing attribution into the new column without per-path branching.
const completeSQL = `
		UPDATE warp_items
		SET status='done', completed_at=now(),
		    completed_by=COALESCE(completed_by, $2),
		    pr_url=COALESCE($3, pr_url),
		    preview_url=COALESCE($4, preview_url),
		    resolution=COALESCE($5, resolution),
		    updated_at=now()
		WHERE id=$1::uuid AND deleted_at IS NULL
		  AND kind != 'initiative'
		  AND status IN ('in_progress','awaiting_merge','delivery_pending') AND claimed_by=$2
		RETURNING ` + selectColumns

// CompleteAdmin is the operator/audited-bypass sibling of Complete: same
// terminal-state mutation but WITHOUT the `status='in_progress' AND
// claimed_by=$2` filter, so an admin-scope caller can close a row that
// is stuck in a non-terminal status (e.g. tally-sweep missed a merged
// PR and the ticket stayed `ready`). The non-terminal status filter
// (`NOT IN ('done','cancelled')`) keeps the override from clobbering a
// row that has already reached a terminal state — `done` is idempotent
// no-op territory and `cancelled` is operator-intent we must not undo
// silently. The handler owns the operator-attested audit row; this
// method keeps the SQL one-shot and free of conditional WHERE branches.
//
// regression: warp#3075
func (s *Store) CompleteAdmin(ctx context.Context, id string, prURL, previewURL, resolution *string) (Item, error) {
	row := s.Pool.QueryRow(ctx, completeAdminSQL, id, prURL, previewURL, resolution)
	return scanCompletionConflict(ctx, s.Pool, id, row)
}

// completeAdminSQL is the admin/audited-bypass /complete UPDATE, hoisted
// to a package const (warp#8502) for the pool (CompleteAdmin) and
// audited (CompleteAdminAudited → completeAdminTx) paths.
//
// completed_by capture (warp#4196): mirror claimed_by into completed_by
// so the throughput JOIN counts admin-closes too. COALESCE preserves any
// value a prior path may have written. Rows with NULL claimed_by
// (operator force-close of a stuck never-claimed ticket) yield NULL
// completed_by — that path has no agent attribution to record;
// /agents/<label> correctly excludes it.
const completeAdminSQL = `
		UPDATE warp_items
		SET status='done', completed_at=now(),
		    completed_by=COALESCE(completed_by, claimed_by),
		    pr_url=COALESCE($2, pr_url),
		    preview_url=COALESCE($3, preview_url),
		    resolution=COALESCE($4, resolution),
		    updated_at=now()
		WHERE id=$1::uuid AND deleted_at IS NULL
		  AND kind != 'initiative'
		  AND status NOT IN ('done','cancelled')
		RETURNING ` + selectColumns

// CompleteEpicVerified is the warp#4147 creator-scope epic-close path:
// the same terminal mutation as Complete but WITHOUT the
// (status='in_progress' AND claimed_by=$2) filter, so the agent that
// did the work can close a done+verified epic it could never have
// claimed (epics are senior-only on /claim per warp#3236). It is the
// persistence primitive behind the FAT-missing fallback's no-claim
// close; the handler MUST have already established the three
// preconditions (every child terminal + every Acceptance box ticked +
// a runnable ## Verification rubric) before calling — this method does
// NOT itself relax any gate beyond the claimer-state filter.
//
// The `NOT IN ('done','cancelled')` guard is preserved (same shape as
// CompleteAdmin) so a verified-close can never silently undo a prior
// `done`/`cancelled` closure. Unlike CompleteAdmin this is NOT an
// admin-scope bypass: no override-log row, no ≥20-char reason — it is
// the legitimate close path for an epic whose work is provably
// complete, distinguished in the audit trail by its own action name.
//
// regression: warp#4147
func (s *Store) CompleteEpicVerified(ctx context.Context, id string, prURL, previewURL, resolution *string) (Item, error) {
	row := s.Pool.QueryRow(ctx, completeEpicVerifiedSQL, id, prURL, previewURL, resolution)
	return scanCompletionConflict(ctx, s.Pool, id, row)
}

// completeEpicVerifiedSQL is the creator-scope verified-epic-close
// UPDATE (warp#4147), hoisted to a package const (warp#8502) for the
// pool (CompleteEpicVerified) and audited (CompleteEpicVerifiedAudited →
// completeEpicVerifiedTx) paths.
//
// completed_by capture (warp#4196): same mirror-from-claimed_by shape as
// CompleteAdmin so verified-close epics show up on the agent throughput
// counter even though they bypass the standard in_progress/claimed_by
// gate. NULL claimed_by on a senior-only epic that nobody claimed via
// heartbeat yields NULL completed_by — correctly attribution-less.
const completeEpicVerifiedSQL = `
		UPDATE warp_items
		SET status='done', completed_at=now(),
		    completed_by=COALESCE(completed_by, claimed_by),
		    pr_url=COALESCE($2, pr_url),
		    preview_url=COALESCE($3, preview_url),
		    resolution=COALESCE($4, resolution),
		    updated_at=now()
		WHERE id=$1::uuid AND deleted_at IS NULL
		  AND kind='epic'
		  AND status NOT IN ('done','cancelled')
		RETURNING ` + selectColumns

// Block marks the item blocked and releases the claim, recording reason.
// claimer_agent (warp #1163) clears alongside claimed_by for the same
// reason as Release: a blocked row has no live tenant, so leaving the
// per-agent identity behind would mis-label the row on the kanban.
func (s *Store) Block(ctx context.Context, id, actor, reason string) (Item, error) {
	return s.BlockDetailed(ctx, id, actor, reason, nil)
}

// BlockDetailed is the structured sibling used by callers that can name an
// operational class, responsible owner, and review cadence.
func (s *Store) BlockDetailed(ctx context.Context, id, actor, reason string, detail *BlockedReasonDetail) (Item, error) {
	class, owner, reviewAt := blockedReasonArgs(detail)
	row := s.Pool.QueryRow(ctx, blockSQL, id, actor, reason, class, owner, reviewAt)
	return scanBlockedConflict(row)
}

func blockedReasonArgs(detail *BlockedReasonDetail) (*string, *string, *time.Time) {
	if detail == nil {
		return nil, nil, nil
	}
	class := string(detail.Class)
	return &class, &detail.ResponsibleOwner, detail.NextReviewAt
}

// blockedReasonRow extends the canonical item scanner with the three
// structured blocker columns returned only by blockSQL. Keeping the extension
// local avoids changing every selectColumns consumer while ensuring the block
// response is built from the committed database row, not echoed request data.
type blockedReasonRow struct {
	scanner
	class    *string
	owner    *string
	reviewAt *time.Time
}

// Scan appends the structured blocker columns to the canonical item scan.
func (r *blockedReasonRow) Scan(dest ...any) error {
	dest = append(dest, &r.class, &r.owner, &r.reviewAt)
	return r.scanner.Scan(dest...)
}

func scanBlockedConflict(row scanner) (Item, error) {
	extended := &blockedReasonRow{scanner: row}
	it, err := scanConflict(extended)
	if err != nil {
		return Item{}, err
	}
	if extended.class != nil && extended.owner != nil {
		it.BlockedReasonDetail = &BlockedReasonDetail{
			Class:            BlockedReasonClass(*extended.class),
			ResponsibleOwner: *extended.owner,
			NextReviewAt:     extended.reviewAt,
		}
	}
	return it, nil
}

// blockSQL is the canonical /block UPDATE, hoisted to a package const
// (warp#8502) for the pool (Block) and audited (BlockAudited → blockTx)
// paths. claimer_agent (warp #1163) clears alongside claimed_by because
// a blocked row has no live tenant. Blocking takes the row off its holder, so
// a pending final cancel (warp#17310) ends the item instead.
const blockSQL = `
		UPDATE warp_items
		SET status = CASE WHEN cancel_final THEN 'cancelled' ELSE 'blocked' END,
		    blocked_reason=$3,
		    blocked_reason_class=$4, blocked_responsible_owner=$5,
		    blocked_review_at=$6,
		    claimed_by=NULL, claimed_at=NULL,
		    lease_expires_at=NULL, last_heartbeat_at=NULL,
		    claimer_agent=NULL,
		    cancel_requested = CASE WHEN cancel_final THEN false ELSE cancel_requested END,
		    cancel_final=false,
		    updated_at=now()
		WHERE id=$1::uuid AND deleted_at IS NULL
		  AND status='in_progress' AND claimed_by=$2
		RETURNING ` + selectColumns + `,
		          blocked_reason_class, blocked_responsible_owner, blocked_review_at`

// Unblock returns a blocked item to ready, clearing blocked_reason.
//
// Symmetric inverse of Block: any agent-scope caller can run it (no
// claimer check — by definition the item has no claimer while it sits
// in `blocked`). Pre-condition is `status='blocked'`; anything else
// signals a workflow bug (e.g. the item was already unblocked by a
// concurrent caller, or it never reached blocked) and yields
// ErrConflict so the handler can return 409.
func (s *Store) Unblock(ctx context.Context, id string) (Item, error) {
	row := s.Pool.QueryRow(ctx, `
		UPDATE warp_items
		SET status='ready', blocked_reason=NULL,
		    blocked_reason_class=NULL, blocked_responsible_owner=NULL,
		    blocked_review_at=NULL,
		    updated_at=now()
		WHERE id=$1::uuid AND deleted_at IS NULL
		  AND status='blocked'
		RETURNING `+selectColumns, id)
	return scanConflict(row)
}

// Release voluntarily drops the claim, returning the item to ready.
// claimer_agent (warp #1163) clears alongside claimed_by — without the
// pair the column would surface a stale identity on the next claimer's
// SetClaimRefusal persists the machine-readable claim refusal reason on
// the item row (warp#2527). Called by the claim handler when a verifier
// check or depends_on gate refuses the claim. The refusal is cleared on
// successful claim (claimUpdate) and on release (Release). Best-effort:
// errors are logged but never propagated — a failed refusal write must
// not block the 409 response the caller is about to send.
//
// warp#7683 decay ladder: the call also increments claim_refusal_count
// (per-(item, agent)) and stamps claim_refusal_agent so the read-side
// cooldown filter benches the row for the decay interval (1h/4h/24h)
// rather than a flat 24h. The count increments when the SAME agent
// refuses the SAME row again and resets to 1 when a DIFFERENT agent
// refuses — computed atomically in SQL so two concurrent refusal writes
// can't both read the same prior count and both stamp count=1. agent is
// the refusing supervisor's label; an empty agent is treated as a
// distinct identity from any named agent.
func (s *Store) SetClaimRefusal(ctx context.Context, id, reason, agent string) {
	// The CASE computes NextRefusalCount's escalate-or-reset logic
	// inside the UPDATE: a prior refusal by the SAME agent increments,
	// any other case (first refusal, or a different agent) resets to 1.
	// COALESCE guards the legacy NULL/empty claim_refusal_agent and the
	// migration-defaulted claim_refusal_count=0.
	_, err := s.Pool.Exec(ctx, `
		UPDATE warp_items
		SET claim_refusal=$2,
		    claim_refusal_at=now(),
		    claim_refusal_count = CASE
		        WHEN COALESCE(claim_refusal_count, 0) > 0
		             AND COALESCE(claim_refusal_agent, '') = $3
		        THEN claim_refusal_count + 1
		        ELSE 1
		    END,
		    claim_refusal_agent = $3,
		    updated_at=now()
		WHERE id=$1::uuid AND deleted_at IS NULL
	`, id, reason, agent)
	if err != nil {
		log.Printf("set claim_refusal for %s: %v", id, err)
	}
}

// row, fooling the kanban into showing "this row is held by KK2"
// after KK2 already released.
// releaseUpdateSQL / releaseAdminUpdateSQL — the lease-drop UPDATEs,
// hoisted to package consts so the warp#6236 SQL-shape pin can assert
// they clear `updated_by_session` (same substring-pin pattern as
// claimUpdateSQL / warp#4275). selectColumns is appended at the call
// site for the RETURNING list.
//
// warp#6236: both SET clauses clear `updated_by_session=NULL` so a
// released row is fleet-fair IMMEDIATELY. Without it, updated_at=now()
// with a non-NULL updated_by_session re-reserves the row to the
// RELEASING session for the warp#4275 120s window — the agent that just
// gave the ticket up wins its own reservation and re-grabs before any
// other session can. Release means "I'm done with this", the opposite
// of "reserve it back to me"; clearing the session is what makes
// cooperative handoff (and POST /cancel → release → reclaim) work.
//
// warp#17310: a row carrying a final cancel (cancel_final) is cancelled
// instead of returned to ready, so the holder letting go ends the item.
const releaseUpdateSQL = `
		UPDATE warp_items
		SET status = CASE WHEN cancel_final THEN 'cancelled' ELSE 'ready' END,
		    claimed_by=NULL, claimed_at=NULL,
		    lease_expires_at=NULL, last_heartbeat_at=NULL,
		    claimer_agent=NULL,
		    updated_by_session=NULL,
		    cancel_requested=false, cancel_final=false,
		    claim_refusal=NULL, claim_refusal_at=NULL,
	    claim_refusal_count=0, claim_refusal_agent=NULL,
		    updated_at=now()
		WHERE id=$1::uuid AND deleted_at IS NULL
		  AND status='in_progress' AND claimed_by=$2
		RETURNING `

func (s *Store) Release(ctx context.Context, id, actor string) (Item, error) {
	row := s.Pool.QueryRow(ctx, releaseUpdateSQL+selectColumns, id, actor)
	return scanConflict(row)
}

// ReleaseAdmin is the operator/audited-bypass sibling of Release: same
// state mutation but WITHOUT the `claimed_by=$2` filter, so a caller who
// is not the active claimer can clear the lease (warp#2917). Used by the
// release handler when an operator/agent passes the
// `force: true + reason: <≥20 chars>` bypass to recover from a stuck
// lease on a row whose claimer is unreachable. The handler — not the
// store — owns the operator-attested audit row; this method exists to
// keep the SQL one-shot and free of conditional WHERE branches.
//
// regression: warp#2917
// releaseAdminUpdateSQL — the admin/force sibling: identical SET clause
// (incl. the warp#6236 updated_by_session=NULL clear — a reclaiming
// operator would otherwise hit the same 120s re-reserve window) WITHOUT
// the `claimed_by=$2` filter (warp#2917).
const releaseAdminUpdateSQL = `
		UPDATE warp_items
		SET status = CASE WHEN cancel_final THEN 'cancelled' ELSE 'ready' END,
		    claimed_by=NULL, claimed_at=NULL,
		    lease_expires_at=NULL, last_heartbeat_at=NULL,
		    claimer_agent=NULL,
		    updated_by_session=NULL,
		    cancel_requested=false, cancel_final=false,
		    claim_refusal=NULL, claim_refusal_at=NULL,
	    claim_refusal_count=0, claim_refusal_agent=NULL,
		    updated_at=now()
		WHERE id=$1::uuid AND deleted_at IS NULL
		  AND status='in_progress'
		RETURNING `

func (s *Store) ReleaseAdmin(ctx context.Context, id string) (Item, error) {
	row := s.Pool.QueryRow(ctx, releaseAdminUpdateSQL+selectColumns, id)
	return scanConflict(row)
}

// releaseAdminScopedUpdateSQL — the claimer-scoped sibling of
// releaseAdminUpdateSQL (warp#9103). Identical SET clause, but the
// WHERE re-adds `claimed_by=$2` so the force-release only acts on a row
// STILL held by the claimer that was flagged. The single statement is
// the atomicity boundary: the `claimed_by=$2` predicate is evaluated
// against the live row under the UPDATE's row lock, so a different agent
// that re-claimed the item between a caller's snapshot and this call
// (fresh claimer, fresh heartbeat, status back to `in_progress`) yields
// 0 rows — scanConflict returns ErrConflict — instead of clobbering that
// healthy claim. Mirrors the atomic single-statement shape the orphan
// sweep (orphan_sweep.go) uses. Distinct from ReleaseAdmin, which keeps
// the unscoped force-release for the operator `force: true` bypass where
// the live claimer is intentionally unknown.
const releaseAdminScopedUpdateSQL = `
		UPDATE warp_items
		SET status = CASE WHEN cancel_final THEN 'cancelled' ELSE 'ready' END,
		    claimed_by=NULL, claimed_at=NULL,
		    lease_expires_at=NULL, last_heartbeat_at=NULL,
		    claimer_agent=NULL,
		    updated_by_session=NULL,
		    cancel_requested=false, cancel_final=false,
		    claim_refusal=NULL, claim_refusal_at=NULL,
	    claim_refusal_count=0, claim_refusal_agent=NULL,
		    updated_at=now()
		WHERE id=$1::uuid AND deleted_at IS NULL
		  AND status='in_progress' AND claimed_by=$2
		RETURNING `

// ReleaseAdminScoped force-releases id back to `ready` ONLY when the row
// is still held by claimer. It returns ErrConflict (0 rows) when the row
// has since been re-claimed by a different agent, released, or completed
// — letting the caller skip rather than evict whoever holds it now
// (warp#9103). Used by the stuck-claim detector, which flags a claimer
// from a List() snapshot and must not yank a fresh, heartbeating lease
// that legitimately took over in the gap before the sweep reached it.
//
// regression: warp#9103
func (s *Store) ReleaseAdminScoped(ctx context.Context, id, claimer string) (Item, error) {
	row := s.Pool.QueryRow(ctx, releaseAdminScopedUpdateSQL+selectColumns, id, claimer)
	return scanConflict(row)
}

// RequestCancel transitions the item according to its current status.
//
//   - in_progress → set cancel_requested=true, leave status (cooperative:
//     the claiming agent reads the flag on next heartbeat and unwinds).
//   - ready, blocked → immediate transition to status='cancelled' with
//     cancel_requested cleared. No agent is heartbeating these rows, so
//     a cooperative flag would sit forever (operator-felt bug, warp#226).
//   - done, cancelled → ErrConflict (terminal; handler returns 409).
//
// Returned item carries the post-update state so the caller can branch
// audit-row wording on whether the cancel was cooperative-pending or
// already-final.
func (s *Store) RequestCancel(ctx context.Context, id string) (Item, error) {
	row := s.Pool.QueryRow(ctx, requestCancelSQL, id, false)
	it, err := scanRow(row)
	if errors.Is(err, pgx.ErrNoRows) {
		// Distinguish missing row from terminal-state. We re-fetch to
		// decide: a row in done/cancelled returns ErrConflict so the
		// handler emits 409; a truly missing row returns ErrNotFound.
		var status string
		var kind Kind
		err2 := s.Pool.QueryRow(ctx,
			`SELECT status, kind FROM warp_items WHERE id=$1::uuid AND deleted_at IS NULL`,
			id).Scan(&status, &kind)
		if errors.Is(err2, pgx.ErrNoRows) {
			return Item{}, ErrNotFound
		}
		if err2 != nil {
			return Item{}, fmt.Errorf("cancel status probe: %w", err2)
		}
		if kind == KindInitiative {
			return Item{}, initiativeExecutionError("cancel")
		}
		// status is done or cancelled — terminal.
		return Item{}, ErrConflict
	}
	if err != nil {
		return Item{}, fmt.Errorf("cancel: %w", err)
	}
	return it, nil
}

// requestCancelSQL is the status-dependent /cancel UPDATE, hoisted to a
// package const (warp#8502) for the pool (RequestCancel) and audited
// (RequestCancelAudited → requestCancelTx) paths. The CASE arms encode
// the contract: ready/blocked → immediate `cancelled` with the claim
// tuple cleared; in_progress → cooperative cancel_requested=true with
// status left for the agent to unwind.
const requestCancelSQL = `
		UPDATE warp_items
		SET status = CASE
		      WHEN status IN ('ready','blocked','awaiting_artifact','awaiting_catalog') THEN 'cancelled'
		      ELSE status
		    END,
		    cancel_requested = CASE
		      WHEN status='in_progress' THEN true
		      ELSE false
		    END,
		    -- warp#17310: a final cancel ends the item when its holder lets go;
		    -- a later plain cancel does not withdraw it.
		    cancel_final = CASE
		      WHEN status='in_progress' THEN cancel_final OR $2::boolean
		      ELSE false
		    END,
		    claimed_by = CASE
		      WHEN status IN ('ready','blocked','awaiting_artifact','awaiting_catalog') THEN NULL
		      ELSE claimed_by
		    END,
		    claimed_at = CASE
		      WHEN status IN ('ready','blocked','awaiting_artifact','awaiting_catalog') THEN NULL
		      ELSE claimed_at
		    END,
		    lease_expires_at = CASE
		      WHEN status IN ('ready','blocked','awaiting_artifact','awaiting_catalog') THEN NULL
		      ELSE lease_expires_at
		    END,
		    last_heartbeat_at = CASE
		      WHEN status IN ('ready','blocked','awaiting_artifact','awaiting_catalog') THEN NULL
		      ELSE last_heartbeat_at
		    END,
		    claimer_agent = CASE
		      WHEN status IN ('ready','blocked','awaiting_artifact','awaiting_catalog') THEN NULL
		      ELSE claimer_agent
		    END,
		    updated_at = now()
		WHERE id=$1::uuid
		  AND deleted_at IS NULL
		  AND kind <> 'initiative'
		  AND status IN ('ready','blocked','awaiting_artifact','awaiting_catalog','in_progress')
		RETURNING ` + selectColumns

// Reopen transitions a terminal (`done` / `cancelled`) item back to
// `ready` so the SAME ticket can be re-claimed for the next PR of a
// multi-PR (XL) unit of work (warp#4149). Without it, an XL ticket
// auto-closes on its FIRST linked PR merge and PR-2..PR-N each need a
// fresh ticket plus stacked `--force-already-shipped` + `--ignore-stale-
// tags` overrides — pure ceremony tax on exactly the work the fleet most
// wants tracked coherently.
//
// The mutation is the inverse of Complete + the claim stamp: it clears
// completed_at, the entire claim/lease tuple (claimed_by, claimed_at,
// lease_expires_at, last_heartbeat_at, claimer_agent), cancel_requested,
// and any stale claim_refusal so the next claimer starts from a clean
// row. resolution / pr_url are LEFT in place: they record the PR(s)
// already landed and remain part of the ticket's history.
//
// The `WHERE status IN ('done','cancelled')` guard is the load-bearing
// idempotency + safety check. A row in `ready` / `in_progress` /
// `blocked` is non-terminal — reopening it is either a meaningless no-op
// (ready) or would clobber a live claim (in_progress); both surface as
// ErrConflict so the handler emits 409 with a clear reason. A truly
// missing row surfaces ErrNotFound (the re-fetch probe distinguishes the
// two, same shape as RequestCancel).
//
// regression: warp#4149
func (s *Store) Reopen(ctx context.Context, id string) (Item, error) {
	row := s.Pool.QueryRow(ctx, reopenSQL, id)
	it, err := scanRow(row)
	if errors.Is(err, pgx.ErrNoRows) {
		// Distinguish a missing row from an already-open one. A row in
		// ready / in_progress / blocked returns ErrConflict (handler →
		// 409); a truly missing row returns ErrNotFound (handler → 404).
		var status string
		var kind Kind
		err2 := s.Pool.QueryRow(ctx,
			`SELECT status, kind FROM warp_items WHERE id=$1::uuid AND deleted_at IS NULL`,
			id).Scan(&status, &kind)
		if errors.Is(err2, pgx.ErrNoRows) {
			return Item{}, ErrNotFound
		}
		if err2 != nil {
			return Item{}, fmt.Errorf("reopen status probe: %w", err2)
		}
		if kind == KindInitiative {
			return Item{}, initiativeExecutionError("reopen")
		}
		// status is ready / in_progress / blocked — non-terminal.
		return Item{}, ErrConflict
	}
	if err != nil {
		return Item{}, fmt.Errorf("reopen: %w", err)
	}
	return it, nil
}

// reopenSQL is the terminal→ready /reopen UPDATE, hoisted to a package
// const (warp#8502) for the pool (Reopen) and audited (ReopenAudited →
// reopenTx) paths. It clears completed_at, the entire claim/lease tuple,
// cancel_requested, and any stale claim_refusal so the next claimer
// starts from a clean row; resolution / pr_url are deliberately left in
// place as the ticket's landed-PR history. The
// `status IN ('done','cancelled')` guard is the load-bearing
// idempotency + safety check (warp#4149).
const reopenSQL = `
		UPDATE warp_items
		SET status='ready', completed_at=NULL,
		    claimed_by=NULL, claimed_at=NULL,
		    lease_expires_at=NULL, last_heartbeat_at=NULL,
		    claimer_agent=NULL,
		    cancel_requested=false, cancel_final=false,
		    claim_refusal=NULL, claim_refusal_at=NULL,
	    claim_refusal_count=0, claim_refusal_agent=NULL,
		    sibling_refused_count=0,
		    updated_at=now()
		WHERE id=$1::uuid AND deleted_at IS NULL
		  AND kind <> 'initiative'
		  AND status IN ('done','cancelled')
		RETURNING ` + selectColumns

// ExpiredLease is the minimal row returned by ReclaimExpiredLeases.
//
// PriorAgent (warp #1237 / ADR-131 Phase A) carries the claimer_agent
// of the row at the moment its lease expired. The lease-reclaim cron
// uses it to call Store.ClearAffinityForAgent so an agent whose
// session died mid-flight loses every warm-context routing hint —
// otherwise the dispatcher would route fresh work to a corpse.
// Empty when the row had no per-agent identity (legacy CLI / pre-
// warp #1163 claims), in which case the cron skips the affinity
// clear (there is no key to clear on).
//
// SilenceTriggered (warp#1635 / EPIC warp#1568 — EFF-8 Phase 2) is
// true when the row's per-claim silence threshold (auto_release_on_
// silence_minutes, set by ClaimAsWithSilence) was the rule that fired
// for this reclaim, false when the legacy 15-min lease default fired.
// The lease-reclaim cron uses it to choose the audit-row reason —
// `silent-death` for true, `lease_expired` for false — so the EPIC
// warp#1568 dashboard can distinguish the two paths without a second
// query. Same shape Phase 1 (devtools PR #349) emits via the warp
// comment when the wrapper-side detection fires, so an operator
// reading the timeline sees consistent diagnostic vocabulary across
// both belt-and-suspenders surfaces.
type ExpiredLease struct {
	ID               string
	PriorClaimer     string
	PriorAgent       string
	SilenceTriggered bool
	// Cancelled reports that the row carried a final cancel and was
	// cancelled instead of returned to ready (warp#17310).
	Cancelled bool
}

// reclaimExpiredLeasesSQL is the load-bearing sweep statement, hoisted
// to a package-level variable (built once at init from a fmt.Sprintf
// over LeaseDurationMinutes) so its invariants are pinned by
// claim_test.go without needing a live DB.
//
// Four subtleties to keep in mind on review:
//
//  1. The CTE captures the *pre-update* row so RETURNING can surface
//     the prior claimer. A naive `UPDATE … SET claimed_by=NULL …
//     RETURNING claimed_by` returns NULL because the SET clause has
//     already fired by the time RETURNING evaluates — the audit row
//     would then name no one.
//
//  2. `deleted_at IS NULL` is non-negotiable. Every other read/write
//     in the items package filters soft-deleted rows out of view; the
//     sweep agreeing keeps tombstoned-then-restored rows from getting
//     their claim stripped while invisible.
//
//  3. `GREATEST(last_activity_at, last_heartbeat_at) + (COALESCE(
//     auto_release_on_silence_minutes, <LeaseDurationMinutes>) ||
//     ' minutes')::interval < now()` (warp #1318 / ADR-138 Phase 4
//     H4.2, extended by warp#1635 / EPIC warp#1568 — EFF-8 Phase 2)
//     is the load-bearing freshness check. The two timestamp columns
//     are the v1 and v2 freshness signals respectively: v1 callers
//     stamp only last_heartbeat_at; v2 callers (schema_version: 2 per
//     warp #1425) stamp both. `GREATEST(NULL, last_heartbeat_at) =
//     last_heartbeat_at` per Postgres semantics, so v1 lease-expiry
//     stays byte-identical to the pre-Phase-2 shape.
//
//     The COALESCE picks the per-row threshold from
//     auto_release_on_silence_minutes when set (the EFF-8 Phase 2
//     opt-in path) and falls back to LeaseDurationMinutes when NULL
//     (the legacy lease-only path every existing in_progress row
//     uses). The `(<minutes-as-text> || ' minutes')::interval` cast
//     is the existing way this sweep composes an `interval`
//     from a column value — `interval '<n> minutes'` requires a
//     literal and would force a CASE WHEN over every plausible N.
//     The static LeaseDurationMinutes value still rides into the
//     statement via fmt.Sprintf so a future bump of the constant
//     stays the single source-of-truth.
//
//  4. The RETURNING clause includes a non-null check on the per-row
//     threshold so the cron sees a boolean-shaped tell of WHICH path
//     fired (silence threshold vs legacy lease default). The cron
//     uses that tell to pick the audit-row reason — `silent-death`
//     vs `lease_expired` — so the EPIC warp#1568 dashboard can
//     distinguish the two paths without a second query.
//
//  5. warp#11531: COALESCE wraps the GREATEST so a row where BOTH
//     last_activity_at and last_heartbeat_at are NULL (a claim that
//     bypassed the normal claim verbs, or a row corrupted by an
//     external write) falls back to claimed_at, then updated_at —
//     both are always set on an in_progress row. Without this,
//     GREATEST(NULL, NULL) → NULL → NULL + interval → NULL < now()
//     → NULL (unknown) → the WHERE clause treats it as false and the
//     row is immortal. The COALESCE chain guarantees a non-NULL
//     timestamp for the freshness check.
//
//  6. warp#11531: the OR branch enforces MaxClaimTTLHours — a hard
//     ceiling on claim duration regardless of heartbeat freshness.
//     A heartbeat loop that keeps POSTing (even for an idle agent
//     whose client-side watchdog is disabled) extends the lease
//     forever without this. The client code in heartbeat.sh references
//     "the server-side lease TTL" as the backstop; this is it.
//
//  7. warp#18315: the SET clause also clears `reserved_for` (the
//     warp#3076 label-scoped reservation) and `updated_by_session` (the
//     warp#4275 session-granular reservation). Two DISTINCT,
//     independently-load-bearing effects, not one:
//
//     - reserved_for=NULLIF(reserved_for, e.claimed_by): clears the
//     reservation ONLY when it names the SAME actor whose lease just
//     expired — i.e. only the reservation this claim itself carried,
//     not a reservation some OTHER actor independently holds on a row
//     it does not currently claim. A row that was self-reserved
//     (warp#4897: "reserve the work you intend to start") BEFORE being
//     claimed — so it was status='in_progress' and matched this
//     statement's WHERE clause when its lease expired — keeps
//     reserved_for set to the now-dead claimer's label forever without
//     this: reserved_until is NULL on a self-reservation, so nothing
//     else ages it out, and applyReservationLabel (claim_verifier.go)
//     409s every future claimant with reserved_for_other_label
//     indefinitely. warp#15844 is exactly this shape — its own audit
//     trail names this cron's `lease_expired` as the row's last
//     recorded write, which is what makes it reachable here. The
//     NULLIF guard matters because reserved_for is NOT stamped by the
//     claim path (claimUpdateSQL never writes it — see its own
//     comment) — it is set independently via PATCH, so an admin may
//     have reserved this row for a DIFFERENT, unrelated actor (e.g.
//     "give it to Y next") while this claim was still live; that
//     reservation did not come from the lease that just died and must
//     survive it (seam contract: only DEAD reservations stop blocking).
//     warp#18315's retro flags a DIFFERENT, NOT-reachable set of rows
//     (the 2026-10-02 label-reservation evidence) that never passed
//     through this WHERE clause at all — see the retro for that gap;
//     it is not what this bullet describes.
//     - updated_by_session=NULL: unconditional, independently of
//     reserved_for. updated_by_session IS always stamped by the claim
//     path itself (claimUpdateSQL sets it on every claim), so unlike
//     reserved_for there is no "someone else's" value to protect —
//     clearing it always means "clear what this claim wrote". Without
//     it, this statement's own updated_at=now() write would make a
//     dead session look freshly reserved to sessionReservationClause
//     for the next ~120s, on EVERY lease expiry, whether or not
//     reserved_for was ever set on that row. Same shape as warp#6236's
//     fix to Release/ReleaseAdmin/ReleaseAdminScoped, extended to the
//     ONE lease-drop statement it missed.
var reclaimExpiredLeasesSQL = fmt.Sprintf(`
	WITH expired AS (
	  SELECT id, claimed_by, claimer_agent, auto_release_on_silence_minutes
	  FROM warp_items
	  WHERE status='in_progress'
	    AND (
	      %s < now()
	      OR (claimed_at IS NOT NULL AND %s < now())
	    )
	    AND deleted_at IS NULL
	  FOR UPDATE SKIP LOCKED
	)
	UPDATE warp_items w
	SET claimed_by=NULL, claimed_at=NULL,
	    lease_expires_at=NULL, last_heartbeat_at=NULL,
	    claimer_agent=NULL,
	    updated_by_session=NULL,
	    reserved_for=NULLIF(reserved_for, e.claimed_by),
	    auto_release_on_silence_minutes=NULL,
	    cancel_requested=false, cancel_final=false,
	    status = CASE WHEN cancel_final THEN 'cancelled' ELSE 'ready' END,
	    updated_at=now()
	FROM expired e
	WHERE w.id = e.id
	RETURNING w.id::text,
	          COALESCE(e.claimed_by, ''),
	          COALESCE(e.claimer_agent, ''),
	          (e.auto_release_on_silence_minutes IS NOT NULL),
	          (w.status = 'cancelled')
`, claimSilenceExpirySQL, claimHardExpirySQL)

// ReclaimExpiredLeases moves every in_progress item whose
// lease_expires_at has passed back to ready and returns the ids +
// prior claimer labels so the caller can audit each reclaim.
//
// Soft-deleted rows are skipped. Concurrent sweepers cooperate via
// SKIP LOCKED so a slow run doesn't double-process rows already
// being released by a faster one.
func (s *Store) ReclaimExpiredLeases(ctx context.Context) ([]ExpiredLease, error) {
	rows, err := s.Pool.Query(ctx, reclaimExpiredLeasesSQL)
	if err != nil {
		return nil, fmt.Errorf("reclaim leases: %w", err)
	}
	defer rows.Close()
	return scanExpiredLeases(rows)
}

// reclaimExpiredLeasesTx runs the same sweep on a caller-supplied tx so
// the reclaim and its audit rows commit atomically through the
// chokepoint (ReclaimExpiredLeasesAudited). Sharing reclaimExpiredLeasesSQL
// keeps the in-transaction sweep byte-identical to the pool path.
func (s *Store) reclaimExpiredLeasesTx(ctx context.Context, tx pgx.Tx) ([]ExpiredLease, error) {
	rows, err := tx.Query(ctx, reclaimExpiredLeasesSQL)
	if err != nil {
		return nil, fmt.Errorf("reclaim leases (tx): %w", err)
	}
	defer rows.Close()
	return scanExpiredLeases(rows)
}

// labelHasLiveActivitySQL answers "does this LABEL hold a live claim
// anywhere" — scoped to the label, not to any one row, because a label
// reservation (warp#3076) is independent of whichever row currently
// names it in `reserved_for`. Hoisted the same way reclaimExpiredLeasesSQL
// is, with ReservationLapseWindow baked in via fmt.Sprintf so the
// substring-pinning tests can assert its shape without a live DB.
//
// Mirrors reclaimExpiredLeasesSQL's freshness signal — COALESCE(GREATEST
// (last_activity_at, last_heartbeat_at), claimed_at, updated_at), the
// same warp#11531 fallback chain for a row whose heartbeat columns are
// both NULL — so "is this claim alive" never drifts between the two
// call sites. It deliberately does NOT fold in each row's
// auto_release_on_silence_minutes override: that per-row dial answers
// "should THIS row return to the pool", not "is this LABEL still out
// there", so every row is judged against the flat ReservationLapseWindow.
var labelHasLiveActivitySQL = fmt.Sprintf(`
	SELECT EXISTS (
	  SELECT 1 FROM warp_items
	  WHERE claimed_by = $1
	    AND status = 'in_progress'
	    AND deleted_at IS NULL
	    AND COALESCE(GREATEST(last_activity_at, last_heartbeat_at), claimed_at, updated_at)
	        >= now() - interval '%d minutes'
	)
`, int(ReservationLapseWindow.Minutes()))

// LabelHasLiveActivity reports whether `label` currently holds an
// in_progress claim with a heartbeat fresher than ReservationLapseWindow
// on ANY item — used by applyReservationLabel (claim_verifier.go,
// warp#20139) to decide whether a label reservation with no (or
// not-yet-expired) TTL is still backed by a live agent or has lapsed.
func (s *Store) LabelHasLiveActivity(ctx context.Context, label string) (bool, error) {
	var live bool
	if err := s.Pool.QueryRow(ctx, labelHasLiveActivitySQL, label).Scan(&live); err != nil {
		return false, fmt.Errorf("label live activity: %w", err)
	}
	return live, nil
}

// clearDeadLabelReservationSQL compare-and-clears a label reservation:
// only when `reserved_for` STILL equals the label the caller just
// evaluated as dead. The guard matters because the read (liveness
// probe) and this write are two statements, not one transaction — a
// concurrent admin PATCH or a fresh claim could have changed the
// reservation in between. reserved_until clears with its owner: the
// column means nothing once reserved_for is gone (item.go's own
// "TTL companion to ReservedFor" contract).
//
// updated_by_session=NULL (warp#20139 persona-review finding, a direct
// recurrence of warp#18315's own lesson on reclaimExpiredLeasesSQL):
// this statement's own updated_at=now() write would otherwise make a
// STALE session reservation (warp#4275) look freshly reserved to
// sessionReservationClause for the next SessionReservationWindowSeconds
// (120s), on every dead-label clear, whether or not the row's
// updated_by_session had anything to do with the label just cleared.
// Unconditional, same as reclaimExpiredLeasesSQL's own clear of the
// column — there is no "someone else's" updated_by_session to protect
// the way reserved_for sometimes carries a DIFFERENT actor's intent;
// it is always a byproduct of this row's own claim history.
const clearDeadLabelReservationSQL = `
	UPDATE warp_items
	SET reserved_for = NULL, reserved_until = NULL,
	    updated_by_session = NULL, updated_at = now()
	WHERE id = $1::uuid AND reserved_for = $2 AND deleted_at IS NULL
`

// ClearDeadLabelReservation clears item `id`'s reservation IFF
// `reserved_for` still equals `deadLabel`, returning whether it
// actually fired. Best-effort by design (warp#20139): the caller
// (applyReservationLabel) has already decided to let the claim through
// before calling this — a false return (lost race, or the row no
// longer exists) just means there is nothing stale left to clear, not
// an error the claim attempt should see.
func (s *Store) ClearDeadLabelReservation(ctx context.Context, id, deadLabel string) (bool, error) {
	tag, err := s.Pool.Exec(ctx, clearDeadLabelReservationSQL, id, deadLabel)
	if err != nil {
		return false, fmt.Errorf("clear dead label reservation: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

// scanExpiredLeases drains the reclaim sweep's RETURNING rows into
// ExpiredLease values. Shared by the pool and tx reclaim paths so the
// column order stays a single source of truth.
func scanExpiredLeases(rows pgx.Rows) ([]ExpiredLease, error) {
	var out []ExpiredLease
	for rows.Next() {
		var e ExpiredLease
		if err := rows.Scan(&e.ID, &e.PriorClaimer, &e.PriorAgent, &e.SilenceTriggered, &e.Cancelled); err != nil {
			return nil, fmt.Errorf("scan reclaimed lease: %w", err)
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// scanConflict is scanRow with ErrConflict mapped onto pgx.ErrNoRows.
// Every claim-lifecycle UPDATE uses this because zero rows means
// "precondition failed" rather than "row missing".
func scanConflict(row scanner) (Item, error) {
	it, err := scanRow(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return Item{}, ErrConflict
	}
	if err != nil {
		return Item{}, sourceDecisionQueryError("claim update", err)
	}
	return it, nil
}
