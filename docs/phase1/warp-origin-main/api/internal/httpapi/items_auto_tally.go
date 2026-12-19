// items_auto_tally.go — POST /api/v1/items/auto-tally handler
// (warp #369). Lets the merge tooling (gyrum-complete-pr today, a
// GitHub webhook later) declare "this PR shipped, here are the warp
// numbers it cross-linked" and have the warp board catch up without
// any agent ever having claimed those tickets.
//
// Why an endpoint instead of a webhook listener:
//
//   - GitHub webhooks need WARP_GITHUB_WEBHOOK_SECRET. The current
//     deployment ships with the GH issue-mirror webhook disabled
//     (`github mirror webhook: disabled` in container logs); routing
//     PR-merge events through the same secret would gate this fix on
//     also enabling the mirror — out of scope for the unblock.
//   - The endpoint takes pre-extracted ticket numbers in the body,
//     so the matching regex (`warp\s*#NNN | gyrum-labs/warp#NNN`)
//     lives in the client. We can iterate the regex without a server
//     redeploy, and a future webhook receiver can compose by extracting
//     the numbers and POSTing here (single owner of the transition).
//
// Auth: agent or admin scope. The agent scope is the natural fit
// because gyrum-complete-pr already runs under an agent-scoped key
// when it talks to warp. Admin is admitted so the operator can
// re-fire over a backlog of merged PRs without minting a new key.

package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"gyrum.ai/warp/internal/audit"
	"gyrum.ai/warp/internal/auth"
	"gyrum.ai/warp/internal/autotally"
	"gyrum.ai/warp/internal/closeverb"
	"gyrum.ai/warp/internal/deliveryreceipt"
	"gyrum.ai/warp/internal/items"
)

// autoTallyActor is the canonical actor label recorded on every
// auto-tally audit row. Operators / dashboards filter by this label to
// distinguish board catch-up from hand-driven /complete activity.
const autoTallyActor = "pr_auto_tally"

// maxAutoTallyTickets caps the number of linked tickets accepted in
// a single request body. The realistic upper bound for a PR is ~10
// cross-links; anything larger is almost certainly a regex misfire
// and we'd rather 400 the caller than loop the DB through 10k id
// lookups for a single HTTP request. Operators sweeping a backlog
// of PRs should fan out one HTTP call per merged PR.
const maxAutoTallyTickets = 50

// AutoTallyStore is the narrow store contract the auto-tally handler
// needs. Kept distinct from ClaimStore so a future split (e.g. a
// dedicated read-replica handler set) does not have to re-implement
// the full claim surface.
//
// GetByNumber backs the suppress-guard preflight (warp #852): when
// the request body declares partial implementation, the handler
// records an audit row against the item without mutating its status,
// so it needs the item id without invoking AutoTallyClose.
//
// CascadeParentClose (warp#1841) walks parent_id upward after each
// successful descendant close so a multi-phase EPIC auto-closes once
// the last sub-ticket ships, instead of staying stuck in_progress
// awaiting manual reconciliation.
type AutoTallyStore interface {
	GetByNumber(ctx context.Context, number int) (items.Item, error)
	CascadeParentClose(ctx context.Context, closed items.Item, closer, prURL string) ([]items.CascadeEvent, error)
}

// autoTallyBody is the request shape. PRURL is the merged-PR HTML
// URL; MergedAt is the merge wall-clock; MergeCommitSHA is the merge
// commit SHA; LinkedTickets is the pre-extracted list of warp numbers
// in the form "warp#NNN" or just "NNN".
//
// PRBody is the merged PR's full body text. Optional for backwards
// compatibility with pre-warp-#852 clients. It is a one-way hint: a
// configured partial-implementation phrase suppresses auto-tally, while an
// empty or clean caller body cannot weaken the aggregate authority's trusted
// policy for the exact requested PR.
//
// Only LinkedTickets is required at the wire edge for compatibility.
// Receipt enforcement may defer deployable work whose exact PR/SHA
// identity is absent.
type autoTallyBody struct {
	PRURL          string     `json:"pr_url"`
	MergedAt       *time.Time `json:"merged_at,omitempty"`
	MergeCommitSHA string     `json:"merge_commit_sha"`
	LinkedTickets  []string   `json:"linked_tickets"`
	PRBody         string     `json:"pr_body,omitempty"`
}

// autoTallyResult is one row in the response array — one entry per
// linked ticket the caller passed. WarpNumber echoes the parsed
// integer so the caller can correlate when the input was a string
// like "warp#479".
//
// MatchedPhrase is populated only when Action == skipped_partial_pr;
// it carries the verbatim seed/operator phrase that fired the guard
// so the operator sees WHY the auto-tally was suppressed without
// re-reading the PR body. Empty for every other action.
//
// CascadeEvents (warp#1841) records each ancestor visited by the
// upward parent_id walk after a successful close. Empty for skip
// paths and for closes whose item has no parent_id. Each event names
// the parent and whether it closed, was skipped (with reason), or
// halted the cascade because siblings were still open.
type autoTallyResult struct {
	WarpNumber    int                   `json:"warp_number"`
	RawInput      string                `json:"raw_input"`
	Action        items.AutoTallyAction `json:"action"`
	Reason        string                `json:"reason"`
	ItemID        string                `json:"item_id,omitempty"`
	MatchedPhrase string                `json:"matched_phrase,omitempty"`
	CascadeEvents []cascadeEventResult  `json:"cascade_events,omitempty"`
	Hold          *items.DeliveryHold   `json:"hold,omitempty"`
}

// cascadeEventResult is the wire shape for one CascadeEvent. Mirrors
// items.CascadeEvent in field semantics; the duplicate type exists so
// the JSON tags are part of the package-public contract a future
// rename can grep for.
type cascadeEventResult struct {
	ParentID         string                `json:"parent_id"`
	ParentNumber     int                   `json:"parent_number"`
	Action           items.AutoTallyAction `json:"action"`
	Reason           string                `json:"reason"`
	DescendantNumber int                   `json:"descendant_number"`
}

// autoTallyResponse wraps the per-ticket results plus a roll-up so
// the client can branch on "did anything close" without iterating.
type autoTallyResponse struct {
	Results []autoTallyResult `json:"results"`
	Closed  int               `json:"closed"`
	Skipped int               `json:"skipped"`
}

// autoTallyHandler bundles the store + audit deps for the per-route
// closure that handles POST /api/v1/items/auto-tally.
//
// SuppressPhrases is the resolved phrase list (DefaultSuppressPhrases
// + any operator override at $WARP_SUPPRESS_PHRASES_PATH or the
// canonical /etc/gyrum location). Loaded once at mount time so the
// warp #852 guard does not re-read the file on every request — the
// server is restarted to pick up phrase-list edits, same shape as
// every other operator-tuned config in the deploy.
type autoTallyHandler struct {
	Store           AutoTallyStore
	Closer          autotally.Closer
	Audit           audit.Writer
	SuppressPhrases []string
}

// mountAutoTallyRoute wires POST /api/v1/items/auto-tally onto v1.
// Agent-or-admin scope mirrors the lifecycle endpoints' actor
// admittance. The route registers only when both store and lookup
// are wired so the test harness can omit it.
//
// SuppressPhrases is loaded via items.LoadSuppressPhrases at mount
// time (warp #852). A read failure on an explicit
// WARP_SUPPRESS_PHRASES_PATH degrades to the seed list with a log
// line — better to fail-open with the seed than refuse to mount the
// route on an operator typo.
func mountAutoTallyRoute(v1 chi.Router, lookup auth.Lookuper, st AutoTallyStore, aw audit.Writer) {
	mountAutoTallyRouteWithDeliveryReceipts(v1, lookup, st, aw, deliveryreceipt.Disabled())
}

func mountAutoTallyRouteWithDeliveryReceipts(
	v1 chi.Router, lookup auth.Lookuper, st AutoTallyStore, aw audit.Writer,
	receipts deliveryreceipt.Authorizer,
) {
	if st == nil || lookup == nil || aw == nil || receipts == nil {
		return
	}
	h := newAutoTallyHandler(st, aw, receipts)
	if h == nil {
		return
	}
	scopes := auth.Middleware(lookup, auth.ScopeAdmin, auth.ScopeAgent)
	v1.With(scopes).Post("/items/auto-tally", h.handle)
}

func newAutoTallyHandler(st AutoTallyStore, aw audit.Writer, receipts deliveryreceipt.Authorizer) *autoTallyHandler {
	if st == nil || aw == nil || receipts == nil {
		return nil
	}
	terminalStore, storeOK := st.(autotally.Store)
	txAudit, auditOK := aw.(autotally.AuditWriter)
	if !storeOK || !auditOK {
		log.Printf("auto-tally disabled: terminal_store=%t transaction_audit=%t", storeOK, auditOK)
		return nil
	}
	closer, err := autotally.New(terminalStore, txAudit, receipts, deliveryreceipt.ProductionEnvironment)
	if err != nil {
		return nil
	}
	phrases, err := items.LoadSuppressPhrases()
	if err != nil {
		log.Printf("auto-tally suppress: phrase file unreadable, using seed only: %v", err)
		phrases = items.DefaultSuppressPhrases
	}
	return &autoTallyHandler{Store: st, Closer: closer, Audit: aw, SuppressPhrases: phrases}
}

// handle is the request entrypoint. Decode, validate, fan out across
// each linked ticket, audit each transition, return the structured
// per-ticket result.
func (h *autoTallyHandler) handle(w http.ResponseWriter, r *http.Request) {
	var body autoTallyBody
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		WriteError(w, http.StatusBadRequest, "invalid_json")
		return
	}
	if len(body.LinkedTickets) == 0 {
		WriteError(w, http.StatusBadRequest, "linked_tickets_required")
		return
	}

	seen := make(map[int]bool)
	var uniqueTickets []string
	for _, raw := range body.LinkedTickets {
		num, ok := parseWarpNumber(raw)
		if ok {
			if seen[num] {
				continue
			}
			seen[num] = true
		}
		uniqueTickets = append(uniqueTickets, raw)
	}

	if body.PRBody != "" {
		refs := closeverb.ExtractRefs(body.PRBody)
		for _, ref := range refs {
			if !seen[ref] {
				seen[ref] = true
				uniqueTickets = append(uniqueTickets, fmt.Sprintf("warp#%d", ref))
			}
		}
	}
	body.LinkedTickets = uniqueTickets

	if len(body.LinkedTickets) > maxAutoTallyTickets {
		WriteErrorDetails(w, http.StatusBadRequest, "linked_tickets_too_many",
			map[string]any{"max": maxAutoTallyTickets, "got": len(body.LinkedTickets)})
		return
	}
	resp := h.processTickets(r.Context(), r, body)
	writeJSON(w, http.StatusOK, resp)
}

// processTickets walks LinkedTickets and produces one result per entry.
// Pulled out of handle so the loop body stays under the 40-line guide
// and the audit-side-effect remains testable in isolation.
func (h *autoTallyHandler) processTickets(ctx context.Context, r *http.Request, body autoTallyBody) autoTallyResponse {
	id, _ := auth.FromContext(r.Context())
	resp := autoTallyResponse{Results: make([]autoTallyResult, 0, len(body.LinkedTickets))}
	for _, raw := range body.LinkedTickets {
		result := h.processOne(ctx, autoTallyActor, id.Label, body, raw)
		resp.Results = append(resp.Results, result)
		if result.Action == items.ActionClosed {
			resp.Closed++
		} else {
			resp.Skipped++
		}
	}
	return resp
}

// processOne runs the full per-ticket pipeline: parse the raw input,
// run the partial-PR suppress guard (warp #852), invoke the shared
// authorized closer, cascade successful closes, and shape the result.
//
// The result is always populated — parse failures surface as
// ActionNotFound with raw_input set so the caller sees which entry
// fell out of the regex.
func (h *autoTallyHandler) processOne(
	ctx context.Context, caller, requestedBy string, body autoTallyBody, raw string,
) autoTallyResult {
	number, ok := parseWarpNumber(raw)
	if !ok {
		return autoTallyResult{
			WarpNumber: 0,
			RawInput:   raw,
			Action:     items.ActionNotFound,
			Reason:     "unparseable_ticket_reference",
		}
	}
	if suppressed, res := h.maybeSuppress(ctx, caller, requestedBy, body, raw, number); suppressed {
		return res
	}
	if h.Closer == nil {
		return autoTallyResult{WarpNumber: number, RawInput: raw, Action: items.ActionNotFound, Reason: "store_error"}
	}
	closed, err := h.Closer.Close(ctx, autotally.Request{
		Number: number, Caller: caller, RequestedBy: requestedBy,
		PRURL: body.PRURL, MergeSHA: body.MergeCommitSHA, MergedAt: body.MergedAt,
	})
	if err != nil {
		if !errors.Is(err, items.ErrDeliveryHoldFailed) {
			return autoTallyResult{WarpNumber: number, RawInput: raw, Action: items.ActionNotFound, Reason: "store_error"}
		}
		return autoTallyResult{
			WarpNumber: number,
			RawInput:   raw,
			Action:     items.ActionDeliveryHoldFailed,
			Reason:     deliveryHoldFailure(err),
		}
	}
	result := autoTallyResult{
		WarpNumber:    number,
		RawInput:      raw,
		Action:        closed.Action,
		Reason:        reasonFromAction(closed.Action),
		MatchedPhrase: closed.MatchedPhrase,
		Hold:          closed.Hold,
	}
	if closed.Action == items.ActionSkippedDeliveryReceipt && closed.Reason != "" {
		result.Reason = closed.Reason
	}
	item := closed.Item
	if item.ID != "" {
		result.ItemID = item.ID
	}
	if closed.Action == items.ActionClosed {
		result.CascadeEvents = h.cascadeUp(ctx, caller, requestedBy, item, body)
	}
	if closed.Action == items.ActionSkippedExplicitComplete {
		// warp#7788 — the row opted out of tally-driven status flips,
		// but the merged-PR evidence still belongs on its timeline so
		// warp-complete time (and any operator scrub) sees every leg
		// that shipped. Append-only: status untouched by contract.
		h.auditEvidence(ctx, caller, requestedBy, item, body)
	}
	return result
}

// cascadeUp walks parent_id from the just-closed item, audits each
// visit, and returns the wire-shape events for the response.
//
// Failure modes are non-fatal by design: a cascade error is logged
// but never unwinds the descendant close that already succeeded.
// The cascade is a substrate-correctness mechanism (warp#1841), not
// a gate on the close path.
func (h *autoTallyHandler) cascadeUp(
	ctx context.Context, caller, requestedBy string, closed items.Item, body autoTallyBody,
) []cascadeEventResult {
	ancestor, ok := h.Closer.(autotally.AncestorCloser)
	if !ok {
		log.Printf("cascade walk unavailable: descendant=%s: terminal service lacks ancestor policy", closed.ID)
		return nil
	}
	events, err := ancestor.Cascade(ctx, autotally.AncestorRequest{
		Closed: closed, Caller: caller, RequestedBy: requestedBy,
		PRURL: body.PRURL, MergeSHA: body.MergeCommitSHA,
	})
	if err != nil {
		log.Printf("cascade walk failed: descendant=%s: %v", closed.ID, err)
	}
	if len(events) == 0 {
		return nil
	}
	out := make([]cascadeEventResult, 0, len(events))
	for _, e := range events {
		out = append(out, cascadeEventResult{
			ParentID:         e.ParentID,
			ParentNumber:     e.ParentNumber,
			Action:           e.Action,
			Reason:           e.Reason,
			DescendantNumber: e.DescendantNumber,
		})
	}
	return out
}

// maybeSuppress checks the caller-provided merged-PR body against the
// configured suppress phrases (warp #852). On match it looks up the live item
// (so the audit row carries the correct item id), writes the
// auto_tally_suppressed audit row, and returns (true, result). On no
// match it returns (false, zero) and the caller falls through to the shared
// authorized close path, which independently enforces server-owned aggregate
// completion policy (warp#17302).
//
// Lookup-then-skip-update beats UPDATE-then-rollback: the SQL guard
// in items.AutoTallyClose is for race-safety, not policy. The
// suppress decision is policy.
func (h *autoTallyHandler) maybeSuppress(
	ctx context.Context, caller, requestedBy string, body autoTallyBody, raw string, number int,
) (bool, autoTallyResult) {
	if body.PRBody == "" || len(h.SuppressPhrases) == 0 {
		return false, autoTallyResult{}
	}
	hit, phrase := items.SuppressTallyForPartialBody(body.PRBody, h.SuppressPhrases)
	if !hit {
		return false, autoTallyResult{}
	}
	item, err := h.Store.GetByNumber(ctx, number)
	if err != nil {
		// Lookup failed — surface as not_found so the caller sees
		// which entry fell out, mirroring the AutoTallyClose lookup-
		// failure shape. Do NOT attempt the close path: the suppress
		// signal already fired, and a partial-implementation PR must
		// not silently degrade into a successful tally.
		return true, autoTallyResult{
			WarpNumber: number,
			RawInput:   raw,
			Action:     items.ActionNotFound,
			Reason:     "store_error",
		}
	}
	result := autoTallyResult{
		WarpNumber:    number,
		RawInput:      raw,
		Action:        items.ActionSkippedPartialPR,
		Reason:        reasonFromAction(items.ActionSkippedPartialPR),
		ItemID:        item.ID,
		MatchedPhrase: phrase,
	}
	h.auditSuppressed(ctx, caller, requestedBy, item, body, phrase)
	return true, result
}

// auditSuppressed writes the audit row that records WHY the tally
// was suppressed. The shape mirrors auditClosed's contract so a
// timeline scrub can join on (item_id, action) without translating
// field names.
func (h *autoTallyHandler) auditSuppressed(
	ctx context.Context, caller, requestedBy string, it items.Item, body autoTallyBody, phrase string,
) {
	details := map[string]any{
		"closed_by":      caller,
		"pr_url":         body.PRURL,
		"merge_sha":      body.MergeCommitSHA,
		"requested_by":   requestedBy,
		"matched_phrase": phrase,
	}
	if body.MergedAt != nil {
		details["merged_at"] = body.MergedAt
	}
	if err := h.Audit.Write(ctx, it.ID, caller, "auto_tally_suppressed", details); err != nil {
		log.Printf("audit write failed: action=auto_tally_suppressed item=%s: %v", it.ID, err)
	}
}

// auditEvidence writes the append-only evidence row for a row that
// carries the warp#7788 explicit-complete opt-out. Field shape mirrors
// auditClosed (pr_url / merge_sha / requested_by / merged_at) minus
// closed_by — nothing closed — so a timeline scrub can join the two
// actions with one decoder. The action token `auto_tally_evidence`
// is the operator's grep handle for "which PRs cross-linked this
// multi-leg ticket before warp-complete fired".
func (h *autoTallyHandler) auditEvidence(
	ctx context.Context, caller, requestedBy string, it items.Item, body autoTallyBody,
) {
	details := map[string]any{
		"pr_url":       body.PRURL,
		"merge_sha":    body.MergeCommitSHA,
		"requested_by": requestedBy,
		"skip_reason":  string(items.ActionSkippedExplicitComplete),
	}
	if body.MergedAt != nil {
		details["merged_at"] = body.MergedAt
	}
	if err := h.Audit.Write(ctx, it.ID, caller, "auto_tally_evidence", details); err != nil {
		log.Printf("audit write failed: action=auto_tally_evidence item=%s: %v", it.ID, err)
	}
}

// reasonFromAction returns a short human-readable string per action,
// shaped so dashboards / CLIs can render it without a translation
// table. The value is part of the per-ticket result and stable across
// versions.
func reasonFromAction(a items.AutoTallyAction) string {
	switch a {
	case items.ActionClosed:
		return "transitioned_to_done"
	case items.ActionSkippedAlreadyDone:
		return "already_done"
	case items.ActionSkippedCancelled:
		return "cancelled_not_reopened"
	case items.ActionSkippedBlocked:
		return "blocked_requires_manual_unblock"
	case items.ActionSkippedMirror:
		return "mirror_owned_by_upstream"
	case items.ActionSkippedPartialPR:
		return "pr_body_declares_partial_implementation"
	case items.ActionSkippedEpicVerification:
		return "epic_verification_required"
	case items.ActionSkippedExplicitComplete:
		return "complete_via_explicit_opt_out"
	case items.ActionSkippedDeliveryReceipt:
		return "delivery_receipt_required"
	case items.ActionNotFound:
		return "no_warp_item_with_that_number"
	}
	return ""
}

// parseWarpNumber accepts the loose set of references the client may
// extract from a PR body and reduces them to the integer warp number.
//
// Accepted forms (case-insensitive on the prefix):
//
//	warp#479            — the canonical CLI rendering
//	warp #479           — the human-typed variant with a space
//	gyrum-labs/warp#479 — full GH cross-repo notation
//	#479                — bare hash (when context is unambiguous)
//	479                 — bare integer
//
// Returns (n, true) on a successful parse, (0, false) when the input
// does not contain a recognisable number. The function never panics
// on garbage input — bad refs surface as ActionNotFound with
// raw_input set so the caller sees which entry fell out of the parser.
func parseWarpNumber(raw string) (int, bool) {
	s := strings.TrimSpace(strings.ToLower(raw))
	if s == "" {
		return 0, false
	}
	// Strip the longest known prefix that resolves to "warp" so the
	// remainder is a hash + digits (or just digits).
	for _, prefix := range []string{"gyrum-labs/warp", "warp"} {
		if strings.HasPrefix(s, prefix) {
			s = strings.TrimSpace(s[len(prefix):])
			break
		}
	}
	s = strings.TrimSpace(strings.TrimPrefix(s, "#"))
	if s == "" {
		return 0, false
	}
	n, err := atoiPositive(s)
	if err != nil {
		return 0, false
	}
	return n, true
}

// atoiPositive parses s as a positive integer. Reject leading zeros,
// signed values, anything wider than INT32 — the same constraints
// parseItemNumber applies upstream so the auto-tally and number-or-
// uuid resolver behave identically on edge inputs.
func atoiPositive(s string) (int, error) {
	if s == "" || s[0] == '0' || s[0] == '-' || s[0] == '+' {
		return 0, fmt.Errorf("not a positive int: %q", s)
	}
	var n int
	for _, c := range s {
		if c < '0' || c > '9' {
			return 0, fmt.Errorf("not a positive int: %q", s)
		}
		n = n*10 + int(c-'0')
		if n > 1<<31-1 {
			return 0, fmt.Errorf("overflow: %q", s)
		}
	}
	if n < 1 {
		return 0, fmt.Errorf("not positive: %q", s)
	}
	return n, nil
}

func deliveryHoldFailure(err error) string {
	for _, known := range []error{items.ErrDeliveryHoldIdentity, items.ErrDeliveryHoldState, items.ErrDeliveryHoldUncertain} {
		if errors.Is(err, known) {
			return known.Error()
		}
	}
	return "delivery_hold_store_error"
}
