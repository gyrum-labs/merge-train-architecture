// cron.go — background goroutines.
//
// Three crons live here: the lease-expiry sweep (returns dead-claim
// rows to ready), the affinity-expiry sweep (drops claim_affinity
// rows whose expires_at has passed; warp #1237 / ADR-131 Phase A),
// and the orphan-heartbeat sweep (Layer 3 of warp#2147 — force-
// releases in_progress rows whose last_heartbeat_at has been silent
// past the configured threshold; warp#2153). All three SQL bodies
// live in internal/items so the items package stays the single
// source of truth for item mutations; this file owns the tickers +
// audit loop.

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"gyrum.ai/warp/internal/audit"
	"gyrum.ai/warp/internal/ghtokenpool"
	"gyrum.ai/warp/internal/items"
	"gyrum.ai/warp/internal/ticketevents"
)

// envDuration reads name from the environment as a Go duration string
// (e.g. "30m", "1h"). Returns fallback when the env is unset, empty,
// unparseable, or non-positive — a mis-configured env var must never
// crash the cron registration. Hoisted here rather than per-call so
// the orphan-sweep + (future) sweep registrations share one helper.
func envDuration(name string, fallback time.Duration) time.Duration {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return fallback
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d <= 0 {
		log.Printf("env %s=%q invalid, falling back to %s", name, raw, fallback)
		return fallback
	}
	return d
}

// leaseReclaimInterval is the tick interval for the lease-expiry cron.
// One minute is frequent enough that a stuck agent's work becomes
// reclaimable within 16 minutes (15-min lease + one tick) and cheap
// enough that the UPDATE runs as a small bounded query most of the time.
const leaseReclaimInterval = 60 * time.Second

// affinitySweepInterval is the tick interval for the affinity-sweep
// cron (warp #1237 / ADR-131 Phase A). Same 60s rhythm as the
// lease-reclaim sweep — fast enough that an expired affinity cannot
// linger past one tick, and slow enough that the DELETE runs as a
// small bounded query most of the time.
const affinitySweepInterval = 60 * time.Second

// orphanSweepDefaultInterval is the default tick interval for the
// orphan-heartbeat sweep cron (warp#2153). 30m is far slower than the
// 1m lease-reclaim cron because the orphan sweep is the
// belt-and-suspenders safety-net — by the time a row is past its 1h
// threshold the lease-reclaim cron has already had ~60 chances to
// catch it; this cron exists for the cases that path missed, not as
// the primary force-release path. Override via
// WARP_ORPHAN_SWEEP_INTERVAL.
const orphanSweepDefaultInterval = 30 * time.Minute

// orphanSweepDefaultThreshold is the default silence window above
// which a heartbeat is treated as orphaned (warp#2153). 1h is
// generous enough that no legitimate heartbeat (4-min default
// interval = 15 missed beats over 1h) is ever swept, and tight
// enough that orphans don't waste fleet attention. Override via
// WARP_ORPHAN_SWEEP_THRESHOLD.
const orphanSweepDefaultThreshold = time.Hour

// leaseReclaimer is the narrow contract the cron needs. Defined here so
// tests can stand in a fake without importing pgx into the test binary.
//
// ClearAffinityForAgent (warp #1237 / ADR-131 Phase A) fires on each
// reclaimed lease so an agent that died mid-flight loses every warm-
// context routing hint. Empty PriorAgent (legacy claim with no per-
// agent identity) short-circuits inside the helper, so we always
// call it and let the items layer decide.
type leaseReclaimer interface {
	// ReclaimExpiredLeasesAudited sweeps expired leases AND writes each
	// reclaim's audit row on the SAME transaction (warp#8490) — actor
	// from context. Replaces the prior pool-mutation + separate-
	// connection audit-Write pair that could leave an un-audited
	// reclaim on a crash between the two.
	ReclaimExpiredLeasesAudited(ctx context.Context, aw audit.TxWriter) ([]items.ExpiredLease, error)
	ClearAffinityForAgent(ctx context.Context, agentID string) error
}

// reclaimActor is the named system identity the lease-reclaim cron
// stamps into context before reaching the audit chokepoint. The
// internal path refuses an anonymous actor, so a named system label —
// never empty — is mandatory (warp#8490).
const reclaimActor = "lease-cron"

// runLeaseReclaimCron ticks every interval and issues one reclaim
// sweep per tick. Stops when ctx is cancelled.
func runLeaseReclaimCron(ctx context.Context, r leaseReclaimer, aw audit.TxWriter, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			reclaimOnce(ctx, r, aw)
		}
	}
}

// reclaimOnce is the single-tick body, broken out so tests can exercise
// it without sleeping for the full ticker interval.
func reclaimOnce(ctx context.Context, r leaseReclaimer, aw audit.TxWriter) {
	// Defensive: production always wires a writer; a nil writer would
	// mean an un-audited sweep, which the warp#8490 contract forbids, so
	// skip the tick rather than reclaim without an audit trail.
	if aw == nil {
		return
	}
	// Stamp the named system actor into context — the audit chokepoint
	// reads the actor from context and refuses an anonymous one, so the
	// reclaim's audit rows are always attributed (warp#8490).
	ctx = audit.WithActor(ctx, reclaimActor)
	// The sweep AND its per-row audit rows commit on one transaction
	// inside ReclaimExpiredLeasesAudited — no separate-connection audit
	// write, no dropped audit error.
	expired, err := r.ReclaimExpiredLeasesAudited(ctx, aw)
	if err != nil {
		log.Printf("lease reclaim: %v", err)
		return
	}
	if len(expired) == 0 {
		return
	}
	cancelled := 0
	for _, e := range expired {
		if e.Cancelled {
			cancelled++
		}
	}
	// warp#17310: a reclaimed row with a pending final cancel ends cancelled.
	log.Printf("lease reclaim: %d item(s) reclaimed (%d returned to ready, %d cancelled by a final cancel)",
		len(expired), len(expired)-cancelled, cancelled)
	// Affinity hygiene (warp #1237 / ADR-131 Phase A): each agent
	// whose claim just got reclaimed is now idle by definition (its
	// session died), so its affinity rows are stale routing hints.
	// Track distinct prior agents to avoid N redundant DELETEs when
	// one agent had several expired claims at once.
	cleared := map[string]struct{}{}
	for _, e := range expired {
		if e.PriorAgent == "" {
			continue
		}
		if _, done := cleared[e.PriorAgent]; done {
			continue
		}
		cleared[e.PriorAgent] = struct{}{}
		if err := r.ClearAffinityForAgent(ctx, e.PriorAgent); err != nil {
			log.Printf("affinity clear for reclaimed agent %q: %v",
				e.PriorAgent, err)
		}
	}
	// Audit rows were written in-transaction by ReclaimExpiredLeasesAudited
	// (warp#8490) — no separate-connection audit-Write loop here, so a
	// crash can no longer leave a reclaimed row un-audited. The audit
	// action/details derivation now lives beside the sweep in the items
	// package (reclaimAuditAction / reclaimAuditDetails).
}

// affinitySweeper is the narrow contract the affinity cron needs.
// Defined here so tests can stand in a fake without importing pgx
// into the test binary — same shape as leaseReclaimer.
type affinitySweeper interface {
	SweepExpiredAffinities(ctx context.Context) (int, error)
}

// runAffinitySweepCron ticks every interval and issues one
// claim_affinity sweep per tick. Stops when ctx is cancelled.
//
// Why a separate goroutine + ticker rather than piggy-backing on the
// lease-reclaim cron: the two sweeps share a cadence today but the
// data they touch is unrelated, and a sibling sweep that grew its
// own cadence (e.g. 5min on the affinity side once the table is
// proven cheap) would have to be split out anyway. Keeping them
// distinct from day one means future cadence drift does not require
// a refactor.
func runAffinitySweepCron(ctx context.Context, s affinitySweeper, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			affinitySweepOnce(ctx, s)
		}
	}
}

// affinitySweepOnce is the single-tick body, broken out so tests can
// exercise it without sleeping for the full ticker interval. Errors
// are logged and swallowed — a transient DB error must not crash the
// goroutine and stop every subsequent tick. Zero-row sweeps log
// nothing (steady-state silence) so the log doesn't spam every minute.
func affinitySweepOnce(ctx context.Context, s affinitySweeper) {
	n, err := s.SweepExpiredAffinities(ctx)
	if err != nil {
		log.Printf("affinity sweep: %v", err)
		return
	}
	if n == 0 {
		return
	}
	log.Printf("affinity sweep: %d expired row(s) deleted", n)
}

// orphanSweepActorLabel is the actor_label recorded on every
// warp_audit row the orphan sweep emits. Distinct from the
// "lease-cron" label the lease-reclaim sweep uses so an operator
// timeline filter can pick out the Layer 3 belt-and-suspenders
// sweeps (warp#2153 / warp#2147) separately from the primary
// lease-reclaim path.
const orphanSweepActorLabel = "orphan-sweep"

// orphanSweepAuditAction names the audit-row action verb for an
// orphan-sweep force-release. Distinct from "lease_expired" /
// "silent_death" (the two reasons the primary lease-reclaim cron
// picks between) — the orphan sweep is the safety-net path that
// catches what those missed.
const orphanSweepAuditAction = "orphan_lease_swept"

// orphanSweeper is the narrow contract the orphan-sweep cron needs.
// Defined here so tests can stand in a fake without importing pgx
// into the test binary — same shape as leaseReclaimer / affinitySweeper.
type orphanSweeper interface {
	SweepOrphanHeartbeats(ctx context.Context, threshold time.Duration) ([]items.SweptOrphan, error)
}

// runOrphanSweepCron ticks every interval and issues one orphan
// sweep per tick. Stops when ctx is cancelled.
//
// threshold is the silence window above which a heartbeat is treated
// as orphaned (default 1h, override via WARP_ORPHAN_SWEEP_THRESHOLD
// in main.go). interval is the cron cadence (default 30m, override
// via WARP_ORPHAN_SWEEP_INTERVAL).
//
// Why a separate goroutine + ticker rather than piggy-backing on the
// lease-reclaim cron: the two sweeps share a "force-release stale
// claim" concern but ride on different filters and different cadences
// (1m primary vs 30m belt-and-suspenders). Keeping them distinct
// from day one means future cadence drift does not require a refactor,
// matches the affinitySweepCron precedent.
func runOrphanSweepCron(ctx context.Context, s orphanSweeper, aw audit.Writer, te ticketevents.Writer, interval, threshold time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			orphanSweepOnce(ctx, s, aw, te, threshold)
		}
	}
}

// orphanSweepOnce is the single-tick body, broken out so tests can
// exercise it without sleeping for the full ticker interval. Errors
// are logged and swallowed — a transient DB error must not crash the
// goroutine and stop every subsequent tick. Zero-row sweeps log
// nothing (steady-state silence) so the log doesn't spam every 30 min.
func orphanSweepOnce(ctx context.Context, s orphanSweeper, aw audit.Writer, te ticketevents.Writer, threshold time.Duration) {
	swept, err := s.SweepOrphanHeartbeats(ctx, threshold)
	if err != nil {
		log.Printf("orphan sweep: %v", err)
		return
	}
	if len(swept) == 0 {
		return
	}
	log.Printf("orphan sweep: %d orphan(s) force-released", len(swept))
	now := time.Now().UTC()
	for _, so := range swept {
		details := orphanSweepAuditDetails(so, now)
		action := orphanSweepAuditAction
		if so.Cancelled {
			// warp#17310: the sweep ended the item through a pending final
			// cancel, recorded as a cancellation like release and lease reclaim.
			action = "cancelled"
		}
		if aw != nil {
			if err := aw.Write(ctx, so.ID, orphanSweepActorLabel, action, details); err != nil {
				log.Printf("orphan sweep: audit write for %s: %v", so.ID, err)
			}
		}
		if te != nil {
			next := "ready"
			if so.Cancelled {
				next = "cancelled" // warp#17310: a final cancel ended the item.
			}
			ev := ticketevents.Insert{
				TicketID:   so.ID,
				AgentID:    orphanSweepActorLabel,
				EventType:  ticketevents.EventOrphanLeaseSwept,
				PrevStatus: "in_progress",
				NextStatus: next,
				Metadata:   details,
			}
			if _, err := te.RecordOne(ctx, ev); err != nil {
				log.Printf("orphan sweep: ticket-event for %s: %v", so.ID, err)
			}
		}
	}
}

// orphanSweepAuditDetails composes the JSONB payload landed on both
// the warp_audit row and the warp_ticket_events metadata field. The
// shape is documented in the warp#2153 ticket scope — three keys:
//
//   - previous_claimer: the agent label that held the lease.
//   - last_heartbeat_at: the timestamp of the last successful
//     heartbeat seen on the row before the sweep nulled it.
//   - swept_at: the wall-clock at which the sweep ran. Distinct from
//     the audit-row's own ts (which the DB stamps); carried in the
//     payload too so a downstream consumer reading the metadata in
//     isolation does not need to re-join warp_audit.
func orphanSweepAuditDetails(so items.SweptOrphan, sweptAt time.Time) map[string]any {
	d := map[string]any{
		"previous_claimer":  so.PriorClaimer,
		"last_heartbeat_at": so.LastHeartbeatAt.UTC().Format(time.RFC3339Nano),
		"swept_at":          sweptAt.Format(time.RFC3339Nano),
	}
	// warp#17310: the row carried a final cancel, so the sweep ended it.
	if so.Cancelled {
		d["cancel_final"] = true
	}
	return d
}

// ── Janitor crons (warp#11591, warp#11593) ─────────────────────────

const (
	// infraExpiryDefaultTTL is the default age above which an unclaimed
	// infra_request is cancelled. 7 days: deploy requests are time-
	// sensitive; the target state moves on within a week.
	infraExpiryDefaultTTL = 7 * 24 * time.Hour

	// stalePRRateLimitAlertDefaultThreshold is the X-RateLimit-Remaining
	// floor below which the stale-PR sweep alerts on its GitHub token
	// (warp#11700). 100: the sweep itself spends single-digit points per
	// run against a 5000/hr budget, so a remaining count this low means
	// something ELSE is burning the token — catch the runaway early
	// instead of discovering it via silent 403s. Override via
	// WARP_STALE_PR_SWEEP_RATE_LIMIT_ALERT_THRESHOLD.
	stalePRRateLimitAlertDefaultThreshold = 100

	// stalePRRateLimitDedupeTag anchors the alert ticket's dedupe: one
	// OPEN ticket carrying it suppresses a re-file (a CLOSED ticket
	// cold-re-emits — same contract as the ci-failure-signature
	// observer, warp#9608).
	stalePRRateLimitDedupeTag = "stale-pr-janitor-rate-limit"

	// stalePRRateLimitActorLabel is the createdBy stamp on the alert
	// ticket.
	stalePRRateLimitActorLabel = "stale-pr-janitor"
)

// stalePRGitHubAPIBase is the GitHub API root the stale-PR sweep calls.
// A package var so tests can point the sweep at an httptest server with
// a mocked X-RateLimit-Remaining header (warp#11700 verification).
// Lives in THIS file (which imports ghtokenpool) so the warp#9529
// gateway gate sees the host literal paired with the pool import — the
// sweep hands every URL built on it to ghtokenpool.Get.
var stalePRGitHubAPIBase = "https://api.github.com"

// janitorStore is the narrow contract the janitor crons need.
type janitorStore interface {
	SweepStaleInfraRequests(ctx context.Context, ttl time.Duration) ([]items.StaleInfraRequest, error)
	ListStalePRCandidates(ctx context.Context) ([]items.StalePRTicket, error)
	// CancelStalePRTicket reports whether THIS call transitioned the
	// row; the warp#12281 cross-link fires only on a true transition.
	CancelStalePRTicket(ctx context.Context, id, reason string) (bool, error)
	// List + Create power the rate-limit alert's tag-scoped dedupe +
	// auto-file (warp#11700) — same shape as the ci-failure-signature
	// observer's store contract.
	List(ctx context.Context, f items.ListFilter) ([]items.Item, error)
	Create(ctx context.Context, in items.CreateInput, createdBy string) (items.Item, error)
}

// ── Queue hygiene cron (warp#11591, warp#11593) ───────────────────
//
// A single cron goroutine that runs all queue-hygiene sweeps on one
// ticker. The infra expiry sweep runs every tick; the stale-PR sweep
// runs every Nth tick (stalePREveryN). This consolidates what were
// two separate goroutines into one, so the warp server has a single
// "queue hygiene" entry point declared in the gyrum-catalog manifest.
//
// Config (all via env, declared in gyrum-catalog warp.deploy.yaml):
//   WARP_QUEUE_HYGIENE_INTERVAL  — tick interval (default 1h)
//   WARP_INFRA_EXPIRY_TTL        — infra_request age threshold (default 168h/7d)
//   WARP_STALE_PR_SWEEP_EVERY_N  — run stale-PR sweep every Nth tick (default 6)
//   WARP_GITHUB_TOKEN            — required for stale-PR sweep (disabled when unset)
//   WARP_QUEUE_HYGIENE_DISABLED  — set to "1" to disable entirely

const (
	queueHygieneDefaultInterval = time.Hour
	stalePRSweepDefaultEveryN   = 6
)

func runQueueHygieneCron(ctx context.Context, store janitorStore, interval, infraTTL time.Duration, stalePREveryN int, ghToken string, alertThreshold int) {
	var pool *ghtokenpool.Pool
	if ghToken != "" {
		pool = ghtokenpool.Single(ghToken)
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	tick := 0
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			tick++
			// Infra expiry: every tick.
			sweepInfraRequests(ctx, store, infraTTL)
			// Stale-PR sweep: every Nth tick (default every 6h).
			if pool != nil && tick%stalePREveryN == 0 {
				sweepStalePRTickets(ctx, store, pool, alertThreshold)
			}
		}
	}
}

func sweepInfraRequests(ctx context.Context, store janitorStore, ttl time.Duration) {
	swept, err := store.SweepStaleInfraRequests(ctx, ttl)
	if err != nil {
		log.Printf("infra expiry sweep: %v", err)
		return
	}
	if len(swept) == 0 {
		return
	}
	log.Printf("infra expiry sweep: cancelled %d stale infra_request(s) (ttl=%s)", len(swept), ttl)
	for _, r := range swept {
		log.Printf("  #%d %s (age %s)", r.Number, r.Title, r.Age.Round(time.Hour))
	}
}

// sweepStalePRTickets cancels auto-merge-stall and needs-rebase
// tickets whose referenced PR is closed/merged. Called by
// runQueueHygieneCron every Nth tick. warp#11591.
func sweepStalePRTickets(ctx context.Context, store janitorStore, pool *ghtokenpool.Pool, alertThreshold int) {
	candidates, err := store.ListStalePRCandidates(ctx)
	if err != nil {
		log.Printf("stale-PR sweep: list candidates: %v", err)
		return
	}
	if len(candidates) == 0 {
		// warp#11700 hardening: with no candidates the sweep makes no PR calls,
		// so the token's budget would go unsampled and the rate-limit alert
		// could never fire even if something else is exhausting the shared
		// token. Issue one cheap /rate_limit probe so the threshold check still
		// runs on idle sweeps.
		remaining := probeRateLimit(ctx, pool)
		if remaining >= 0 {
			log.Printf("stale-PR sweep: no candidates; github rate-limit remaining=%d (rate_limit probe; alert threshold=%d)",
				remaining, alertThreshold)
		} else {
			log.Printf("stale-PR sweep: no candidates; github rate-limit remaining unknown (rate_limit probe failed)")
		}
		if remaining >= 0 && remaining < alertThreshold {
			alertStalePRRateLimit(ctx, store, remaining, alertThreshold)
		}
		return
	}
	cancelled := 0
	apiCalls := 0
	minRemaining := -1
	for _, c := range candidates {
		repo, prNum := extractPRRef(c.Title)
		if repo == "" || prNum == "" {
			continue
		}
		state, remaining := checkPRState(ctx, pool, repo, prNum)
		apiCalls++
		if remaining >= 0 && (minRemaining < 0 || remaining < minRemaining) {
			minRemaining = remaining
		}
		if state == "closed" {
			reason := fmt.Sprintf("PR %s#%s is closed — orphaned auto-filed ticket (stale-PR sweep, warp#11591)", repo, prNum)
			didCancel, err := store.CancelStalePRTicket(ctx, c.ID, reason)
			if err != nil {
				log.Printf("stale-PR sweep: cancel #%d: %v", c.Number, err)
				continue
			}
			if didCancel {
				cancelled++
				// warp#12281: the ticket just moved away from every
				// open PR citing it — leave a note at each so the
				// displaced PR is never silently orphaned.
				crossLinkDisplacedPRs(ctx, pool, c.Number, c.Title, reason)
			}
		}
	}
	// warp#11700 — surface the token's rate-limit budget on EVERY run so
	// a runaway is a log line, not a surprise 403.
	if minRemaining >= 0 {
		log.Printf("stale-PR sweep: github rate-limit remaining=%d (min over %d api call(s); alert threshold=%d)",
			minRemaining, apiCalls, alertThreshold)
	} else {
		log.Printf("stale-PR sweep: github rate-limit remaining unknown (no X-RateLimit-Remaining over %d api call(s))", apiCalls)
	}
	if cancelled > 0 {
		log.Printf("stale-PR sweep: cancelled %d/%d candidate(s)", cancelled, len(candidates))
	}
	if minRemaining >= 0 && minRemaining < alertThreshold {
		alertStalePRRateLimit(ctx, store, minRemaining, alertThreshold)
	}
}

// alertStalePRRateLimit fires the warp#11700 alert: a loud log line plus
// ONE deduped warp ticket (the repo's observe-and-file pattern — an OPEN
// ticket carrying the dedupe tag suppresses a re-file; a CLOSED one
// cold-re-emits). Filing failures are logged and swallowed — the sweep's
// primary job (cancelling orphaned tickets) must never fail because the
// alert path did.
func alertStalePRRateLimit(ctx context.Context, store janitorStore, remaining, threshold int) {
	log.Printf("ALERT stale-PR sweep: github rate-limit remaining=%d below threshold=%d — the janitor token (WARP_GITHUB_TOKEN) is nearing exhaustion; failing loudly per warp#11700",
		remaining, threshold)
	open, err := stalePRAlertOpenTicket(ctx, store)
	if err != nil {
		log.Printf("stale-PR sweep: rate-limit alert dedupe list: %v", err)
		return
	}
	if open != nil {
		log.Printf("stale-PR sweep: rate-limit alert already filed as warp#%d — not filing a sibling", open.Number)
		return
	}
	repo := "gyrum-labs/warp"
	title := fmt.Sprintf("stale-PR janitor GitHub token nearing rate limit (remaining=%d < %d)", remaining, threshold)
	desc := fmt.Sprintf(`# Rate-limit alert — auto-filed by the stale-PR sweep janitor (warp#11700)

The stale-PR ticket sweep (warp#11591) saw its GitHub token
(WARP_GITHUB_TOKEN) return X-RateLimit-Remaining=%d, below the alert
threshold of %d. The sweep itself spends single-digit points per run, so
a remaining count this low means something else is burning the token —
or the budget is genuinely exhausted. Either way the janitor's next runs
will start failing (silently, as "error" PR states) unless the burn is
stopped.

## What to check

- Which job is sharing this token and whether its call volume spiked.
- The token's rate budget on warp-04 (WARP_GITHUB_TOKEN).
- Rotate / re-scope the token only after the burn source is known
  (rotation is explicitly out of the janitor's scope).

## Idempotency

Carries the dedupe tag `+"`%s`"+`: no sibling while an OPEN ticket with
this tag exists; a CLOSED ticket does not suppress re-filing (a
recurrence after close re-alerts). Filed %s by %s.
`,
		remaining, threshold,
		stalePRRateLimitDedupeTag,
		time.Now().UTC().Format(time.RFC3339),
		stalePRRateLimitActorLabel,
	)
	created, err := store.Create(ctx, items.CreateInput{
		Title:       title,
		Description: desc,
		Repo:        &repo,
		Priority:    items.PriorityHigh,
		Type:        items.TypeBug,
		Tags: []string{
			stalePRRateLimitDedupeTag,
			"meta:monitoring-alert",
			"discovered_during:stale-pr-janitor",
		},
		// ReservedFor intentionally nil — unreserved so the fleet
		// auto-claims.
	}, stalePRRateLimitActorLabel)
	if err != nil {
		log.Printf("stale-PR sweep: rate-limit alert create: %v", err)
		return
	}
	log.Printf("stale-PR sweep: filed rate-limit alert warp#%d (remaining=%d threshold=%d)", created.Number, remaining, threshold)
}

// stalePRAlertOpenTicket returns the first OPEN ticket carrying the
// rate-limit dedupe tag, or nil. Open = ready / in_progress /
// awaiting_merge (same open set as the ci-failure-signature observer).
func stalePRAlertOpenTicket(ctx context.Context, store janitorStore) (*items.Item, error) {
	for _, status := range []string{
		string(items.StatusReady),
		string(items.StatusInProgress),
		string(items.StatusAwaitingMerge),
	} {
		rows, err := store.List(ctx, items.ListFilter{Status: status, Tags: []string{stalePRRateLimitDedupeTag}})
		if err != nil {
			return nil, err
		}
		if len(rows) > 0 {
			it := rows[0]
			return &it, nil
		}
	}
	return nil, nil
}

// extractPRRef parses "PR #NNN" and "gyrum-labs/repo" from a ticket
// title. Returns ("", "") if the pattern is not found.
func extractPRRef(title string) (repo, prNum string) {
	// Extract PR number: "PR #1234" or "PR#1234"
	for i := 0; i < len(title)-3; i++ {
		if title[i] == 'P' && title[i+1] == 'R' {
			j := i + 2
			for j < len(title) && (title[j] == ' ' || title[j] == '#') {
				j++
			}
			k := j
			for k < len(title) && title[k] >= '0' && title[k] <= '9' {
				k++
			}
			if k > j {
				prNum = title[j:k]
				break
			}
		}
	}
	// Extract repo: "gyrum-labs/word" or "jonathanleahy/word"
	for _, prefix := range []string{"gyrum-labs/", "jonathanleahy/"} {
		idx := strings.Index(title, prefix)
		if idx >= 0 {
			end := idx + len(prefix)
			for end < len(title) && title[end] != ' ' && title[end] != ')' && title[end] != ',' {
				end++
			}
			repo = title[idx:end]
			break
		}
	}
	return repo, prNum
}

// checkPRState returns "open", "closed", or "error" for a GitHub PR,
// plus the X-RateLimit-Remaining header value (-1 when absent or
// unparseable). The remaining value feeds the warp#11700 rate-limit
// alert — the sweep logs it every run and alerts below threshold.
//
// The call routes through ghtokenpool.Get (warp#11742): Authorization
// is stamped by the pool (Bearer, not a hand-set header), a rate-limit
// 403 cools the PAT instead of being retried into, and a Limited pool
// refuses the call upfront (ErrBackingOff — zero budget spent against
// a dead identity). When the gateway errors out with the pool Limited,
// the pool's snapshot still carries the last-seen remaining (typically
// 0 at exhaustion), so the warp#11700 alert fires exactly as the
// pre-pool direct call did on the exhaustion 403.
func checkPRState(ctx context.Context, pool *ghtokenpool.Pool, repo, prNum string) (string, int) {
	url := fmt.Sprintf("%s/repos/%s/pulls/%s", stalePRGitHubAPIBase, repo, prNum)
	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := ghtokenpool.Get(ctx, client, pool, url, ghtokenpool.GitHubAcceptHeaders(),
		ghtokenpool.Attribution(ghtokenpool.OpPullState, ghtokenpool.CallerStalePRSweep))
	if err != nil {
		if snap := pool.RateLimitSnapshot(); snap.Limited && snap.PrimaryRemainingKnown {
			return "error", snap.PrimaryRemaining
		}
		return "error", -1
	}
	defer resp.Body.Close()
	remaining := parseRateLimitRemaining(resp.Header.Get("X-RateLimit-Remaining"))
	if resp.StatusCode != 200 {
		return "error", remaining
	}
	var pr struct {
		State string `json:"state"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&pr); err != nil {
		return "error", remaining
	}
	return pr.State, remaining
}

// ── warp#12281: retarget cross-link ──────────────────────────────
//
// When the sweep cancels a needs-rebase / auto-merge-stall ticket,
// every open PR whose title/body cites that ticket ("Fixes warp#N")
// is displaced: its ticket reference now points at a cancelled row,
// the ticket-resolution gates fail on every later attempt, and
// nothing says why. crossLinkDisplacedPRs makes the move visible at
// the PR itself: one comment per citing open PR naming the ticket's
// last focus and the cancel reason.
//
// Idempotency is structural, not a dedupe store: the cron only calls
// this after CancelStalePRTicket reports a ready→cancelled
// transition, and ListStalePRCandidates never returns cancelled rows,
// so a re-sweep cannot re-comment. Failures are logged and swallowed
// per PR — the sweep's primary job (cancelling orphaned tickets)
// must never fail because a comment did (same contract as the
// warp#11700 alert path).

// citingPR is one open pull request whose title/body cites the
// cancelled ticket, distilled from the GitHub search payload.
type citingPR struct {
	Repo   string
	Number int
}

// crossLinkDisplacedPRs finds open PRs citing ticketNumber and posts
// exactly one comment on each naming the ticket's last focus.
func crossLinkDisplacedPRs(ctx context.Context, pool *ghtokenpool.Pool, ticketNumber int, title, reason string) {
	prs, err := searchOpenPRsCitingTicket(ctx, pool, ticketNumber)
	if err != nil {
		log.Printf("stale-PR sweep: cross-link warp#%d: search citing PRs: %v", ticketNumber, err)
		return
	}
	if len(prs) == 0 {
		return
	}
	body := items.StalePRCrossLinkComment(ticketNumber, title, reason)
	for _, pr := range prs {
		if err := postPRComment(ctx, pool, pr.Repo, pr.Number, body); err != nil {
			log.Printf("stale-PR sweep: cross-link warp#%d: comment on %s#%d: %v", ticketNumber, pr.Repo, pr.Number, err)
			continue
		}
		log.Printf("stale-PR sweep: cross-linked warp#%d cancellation on %s#%d", ticketNumber, pr.Repo, pr.Number)
	}
}

// searchOpenPRsCitingTicket queries GitHub issue search for open PRs
// citing warp#<ticketNumber> in title or body, then re-filters
// through items.TextCitesTicket — search is substring-based, so a
// query for 1199 would also return "warp#11990" citations without the
// boundary check. repository_url's last two path segments give the
// owner/repo (host-agnostic so tests can point the base at httptest).
func searchOpenPRsCitingTicket(ctx context.Context, pool *ghtokenpool.Pool, ticketNumber int) ([]citingPR, error) {
	q := url.Values{}
	q.Set("q", fmt.Sprintf("warp#%d in:title,body type:pr state:open", ticketNumber))
	searchURL := fmt.Sprintf("%s/search/issues?%s", stalePRGitHubAPIBase, q.Encode())
	client := &http.Client{Timeout: 10 * time.Second}
	body, _, err := ghtokenpool.GetJSON(ctx, client, pool, searchURL, ghtokenpool.GitHubAcceptHeaders(),
		ghtokenpool.Attribution(ghtokenpool.OpSearchIssues, ghtokenpool.CallerStalePRSweep))
	if err != nil {
		return nil, fmt.Errorf("search issues citing warp#%d: %w", ticketNumber, err)
	}
	var result struct {
		Items []struct {
			Number        int    `json:"number"`
			Title         string `json:"title"`
			Body          string `json:"body"`
			RepositoryURL string `json:"repository_url"`
		} `json:"items"`
	}
	if err := json.Unmarshal(body, &result); err != nil {
		return nil, fmt.Errorf("decode search issues citing warp#%d: %w", ticketNumber, err)
	}
	var prs []citingPR
	for _, it := range result.Items {
		if !items.TextCitesTicket(it.Title+" "+it.Body, ticketNumber) {
			continue
		}
		parts := strings.Split(strings.TrimSuffix(it.RepositoryURL, "/"), "/")
		if len(parts) < 2 {
			continue
		}
		prs = append(prs, citingPR{
			Repo:   parts[len(parts)-2] + "/" + parts[len(parts)-1],
			Number: it.Number,
		})
	}
	return prs, nil
}

// postPRComment posts one comment on the given PR (issues-comments
// endpoint; PRs are issues for commenting). Authorize/ObserveResponse
// go through the token pool directly — ghtokenpool.Get is GET-only —
// so cooldown bookkeeping stays intact for writes too (gate warp#9529:
// the URL is built on stalePRGitHubAPIBase in this pool-importing
// file, and the Bearer stamp stays inside the pool's Authorize).
func postPRComment(ctx context.Context, pool *ghtokenpool.Pool, repo string, prNumber int, body string) error {
	commentURL := fmt.Sprintf("%s/repos/%s/issues/%d/comments", stalePRGitHubAPIBase, repo, prNumber)
	payload, err := json.Marshal(map[string]string{"body": body})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, commentURL, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	for k, vs := range ghtokenpool.GitHubAcceptHeaders() {
		for _, v := range vs {
			req.Header.Set(k, v)
		}
	}
	req.Header.Set("Content-Type", "application/json")
	label, err := pool.Authorize(req)
	if err != nil {
		return fmt.Errorf("authorize comment on %s#%d: %w", repo, prNumber, err)
	}
	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("comment on %s#%d: %w", repo, prNumber, err)
	}
	defer resp.Body.Close()
	pool.ObserveResponse(label, resp)
	if resp.StatusCode != http.StatusCreated {
		return fmt.Errorf("comment on %s#%d: HTTP %d", repo, prNumber, resp.StatusCode)
	}
	return nil
}

// parseRateLimitRemaining parses an X-RateLimit-Remaining header value;
// -1 when empty or non-numeric (unknown never suppresses the sweep, it
// just never fires the alert).
func parseRateLimitRemaining(raw string) int {
	n, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || n < 0 {
		return -1
	}
	return n
}

// probeRateLimit makes a single cheap GET /rate_limit call through the pool
// and returns the token's core X-RateLimit-Remaining (-1 when unknown).
// GitHub does not count /rate_limit against the core budget, so this samples
// headroom without spending it. The authoritative core remaining is read from
// the response body (the header on this endpoint can reflect a secondary
// bucket); a pointer distinguishes a real 0 — exactly when the warp#11700
// alert must fire — from an absent field. Used by the zero-candidates sweep
// path so the alert can fire even when the janitor has no PRs to check.
func probeRateLimit(ctx context.Context, pool *ghtokenpool.Pool) int {
	url := fmt.Sprintf("%s/rate_limit", stalePRGitHubAPIBase)
	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := ghtokenpool.Get(ctx, client, pool, url, ghtokenpool.GitHubAcceptHeaders(),
		ghtokenpool.Attribution(ghtokenpool.OpRateLimit, ghtokenpool.CallerStalePRSweep))
	if err != nil {
		if snap := pool.RateLimitSnapshot(); snap.Limited && snap.PrimaryRemainingKnown {
			return snap.PrimaryRemaining
		}
		return -1
	}
	defer resp.Body.Close()
	var rl struct {
		Resources struct {
			Core struct {
				Remaining *int `json:"remaining"`
			} `json:"core"`
		} `json:"resources"`
	}
	if json.NewDecoder(resp.Body).Decode(&rl) == nil && rl.Resources.Core.Remaining != nil {
		return *rl.Resources.Core.Remaining
	}
	return parseRateLimitRemaining(resp.Header.Get("X-RateLimit-Remaining"))
}
