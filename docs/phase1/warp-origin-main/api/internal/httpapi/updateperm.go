// updateperm.go — permission + field-allowlist gate for PATCH.
//
// PATCH /api/v1/items/{id} (warp#797) admits agent-scope tokens so an
// agent can correct a misjudged ticket it filed (priority demotion,
// description rewrite, tag changes) without the operator round-tripping
// via the kanban UI. The widening is bounded: agents may PATCH only
// items their identity created (current label or recorded predecessors) and only
// the cosmetic / categorical fields, not the operator-ranking and
// epic-plan fields.
//
// The matrix:
//
//   - admin: any item, any allowlisted field.
//   - user:  any item, any allowlisted field (existing behaviour).
//   - agent: only own items (Identity.CanActAsCreator(CreatedBy)), only the
//     agent-allowed subset of fields. NextUp / Requirements are operator
//     concerns; the gate rejects 403 if an agent attempts them even on
//     its own item.
//
// parent_id is a half-exception (warp#2983): an agent MAY set the
// parent_id of an item it authored, so the "filed 7 siblings, realised
// they should batch under an EPIC" recovery path doesn't require an
// operator round-trip. Cross-author re-parenting is still admin-only —
// the safety property "an agent can't reorganise tickets it didn't
// author" is preserved by the own-item check that gates the whole
// agent-scope clause.
//
// reserved_for is a wider half-exception (warp#4897): an agent MAY
// reserve ANY item to its OWN label (or release a reservation it holds),
// even one it did not create, so the "reserve the work you intend to
// start" guidance works via PATCH and not only at create time.
// Reserving to a DIFFERENT label, or overriding another label's
// reservation, stays operator-only. See agentPatchPermission's
// reserved_for clause + isSelfReservation.
//
// The forbidden-field list (status / created_by / claimed_by / pr_url
// / completed_at / id / number) is enforced at the JSON-decode step
// in items.go::update — those keys never appear on UpdateInput so the
// json decoder doesn't see them, but the explicit rawForbiddenFields
// scan returns 400 instead of silently no-op'ing on the typo, which
// is the contract the brief asked for.

package httpapi

import (
	"fmt"
	"reflect"
	"strings"
	"time"

	"gyrum.ai/warp/internal/auth"
	"gyrum.ai/warp/internal/items"
)

// patchPermission is the resolved decision plus the audit reason —
// same shape as cancelPermission so the audit hook can lift either
// verbatim into the JSONB details column.
type patchPermission struct {
	Allowed bool
	Reason  string
}

// denialDetails returns the wire/audit detail for a rejected PATCH. A creator
// mismatch includes the supported identity-migration path so a rotated agent
// learns how to restore rights without asking for an admin item edit.
func (p patchPermission) denialDetails() map[string]any {
	details := map[string]any{"reason": p.Reason}
	if p.Reason == "forbidden:not_creator" {
		details["recovery"] = map[string]string{
			"action": "register_key_rotation",
			"rule":   "mint the successor agent key with rotated_from_key_id set to the predecessor token's GET /api/v1/whoami key_id; unrelated identities remain refused",
		}
	}
	return details
}

// canPatch reports whether identity may PATCH the given item with the
// requested update. admin/user scopes pass unconditionally on any
// allowlisted field; agent scope must own the item AND stay inside the
// agent-allowed field subset.
//
// On deny, Reason carries `forbidden:<short-cause>` so the 403 stays
// generic on the wire while the audit row records the precise rule
// that failed.
func canPatch(id auth.Identity, current items.Item, in items.UpdateInput) patchPermission {
	// Every declaration update requires the live holder, including mixed patches.
	// The store repeats this check under the row lock before persisting changes.
	if in.ClaimedPaths != nil {
		if !items.ClaimedPathsHolder(current, id.Label, in.AgentName, time.Now()) {
			return patchPermission{Allowed: false, Reason: "forbidden:claimed_paths_holder"}
		}
		rest := in
		rest.ClaimedPaths = nil
		rest.AgentName = ""
		if reflect.ValueOf(rest).IsZero() {
			return patchPermission{Allowed: true, Reason: "claimed_paths:holder"}
		}
	}

	switch id.Scope {
	case auth.ScopeAdmin:
		return patchPermission{Allowed: true, Reason: "scope:admin"}
	case auth.ScopeUser:
		return patchPermission{Allowed: true, Reason: "scope:user"}
	case auth.ScopeAgent:
		return agentPatchPermission(id, current, in)
	default:
		return patchPermission{Allowed: false, Reason: "forbidden:scope"}
	}
}

// agentPatchPermission resolves the agent-scope clauses. The
// reserved_for self-reservation exception (warp#4897) is checked first;
// then own-item (the identity check) so a wrong-creator attempt fails
// before the field-subset check exposes which fields exist.
//
// Cross-author parent_id attempts (warp#2983) surface a scope-and-why
// hint in the audit reason so the caller learns the new shape — the
// generic `forbidden:not_creator` doesn't tell the operator that admin
// scope is the route; the parent_id-specific message does.
//
// reserved_for has two agent-scope paths, both gated by this clause
// (reserved_for is therefore not in agentForbiddenField):
//
//   - self-reservation (warp#4897): an agent may reserve ANY item to its
//     OWN label, or release a reservation it holds, even one it did not
//     create — "reserve the work you intend to start" must not need an
//     operator round-trip. Overriding another label's reservation stays
//     operator-only (see isSelfReservation).
//   - creator-scoped delegation (warp#6362): an agent may reserve a
//     ticket IT created to a DIFFERENT (delegate) label, so a Ready
//     ticket can be handed to a named agent without escalating to an
//     admin token — the same own-ticket authority warp#797 grants over
//     priority / title / tags (see isCreatorDelegation). Delegating a
//     ticket created by someone else stays operator-only.
//
// When either path is bundled with other edits, those edits still
// require own-item + the agent field subset, so the clause falls
// through to the creator + agentForbiddenField checks below.
func agentPatchPermission(id auth.Identity, current items.Item, in items.UpdateInput) patchPermission {
	// Reservation self-service. reserved_for (warp#4897) and its session
	// twin reserved_session (warp#12673) share one clause: an agent may
	// reserve ANY item to its OWN label / session (or release one it
	// holds), even one it did not create; reserving to a DIFFERENT
	// label / session is creator-delegation (own items only) or
	// operator-only. isSelfReservation verifies EVERY set reservation
	// field targets the caller's own identity so a self-reserved
	// reserved_for cannot smuggle a cross-session reserved_session.
	if in.ReservedFor != nil || in.ReservedSession != nil {
		switch {
		case isSelfReservation(id, current, in):
			if !touchesNonReservationField(in) {
				return patchPermission{Allowed: true, Reason: "agent:self_reserve"}
			}
		case isCreatorDelegation(id, current):
			if !touchesNonReservationField(in) {
				return patchPermission{Allowed: true, Reason: "agent:delegate_reserve"}
			}
		default:
			return patchPermission{Allowed: false, Reason: "forbidden:agent_field:" + refusedReservationField(id, current, in)}
		}
	}
	if current.CreatedBy == nil || !id.CanActAsCreator(*current.CreatedBy) {
		if in.ParentID != nil || in.ClearParentID {
			other := "<unknown>"
			if current.CreatedBy != nil {
				other = *current.CreatedBy
			}
			return patchPermission{
				Allowed: false,
				Reason: fmt.Sprintf(
					"forbidden:cross_author_parent_id:set parent_id on tickets you didn't author requires admin scope (you're %s, ticket was created_by %s)",
					id.Label, other),
			}
		}
		return patchPermission{Allowed: false, Reason: "forbidden:not_creator"}
	}
	if reason, ok := agentForbiddenField(in); !ok {
		return patchPermission{Allowed: false, Reason: "forbidden:agent_field:" + reason}
	}
	return patchPermission{Allowed: true, Reason: "agent:own_item"}
}

// isCreatorDelegation reports whether the caller is the creator of the
// item (warp#6362 creator-scoped delegation). When true, an agent-scope
// token may set reserved_for to ANY label on the item — including a
// DIFFERENT (delegate) label, and including re-assigning a delegation it
// previously set — because the creator owns the ticket's assignment, the
// same authority warp#797 already grants over its own ticket's priority /
// title / tags. Cross-creator delegation stays operator-only (this
// returns false), and the caller guards with in.ReservedFor != nil.
//
// Sibling of isSelfReservation (warp#4897): self-reservation works on ANY
// item; delegation works only on the caller's OWN items.
func isCreatorDelegation(id auth.Identity, current items.Item) bool {
	return current.CreatedBy != nil && id.CanActAsCreator(*current.CreatedBy)
}

// isSelfReservation reports whether every set reservation field targets
// the caller's OWN identity — label for reserved_for (warp#4897), session
// for reserved_session (warp#12673) — or clears a reservation the caller
// currently holds. Any reservation write to a DIFFERENT identity (a
// different label, a different session, or overriding another identity's
// reservation) is operator-only. Callers guard with ReservedFor != nil ||
// ReservedSession != nil before calling.
//
// Verifying every set field (not just the first) closes the cross-field
// smuggling hole: a reserved_for self-reservation bundled with a
// reserved_session write targeting a DIFFERENT session must NOT clear
// the self-reservation fast path. Factored into reservedForIsSelf +
// reservedSessionIsSelf so refusedReservationField can name the exact
// field that failed.
func isSelfReservation(id auth.Identity, current items.Item, in items.UpdateInput) bool {
	if in.ReservedFor == nil && in.ReservedSession == nil {
		return false
	}
	return reservedForIsSelf(id, current, in) && reservedSessionIsSelf(id, current, in)
}

// reservedForIsSelf is the reserved_for leg (warp#4897). Returns true
// vacuously when no reserved_for write is present so the combined
// isSelfReservation check treats a reserved_session-only PATCH on its
// own.
func reservedForIsSelf(id auth.Identity, current items.Item, in items.UpdateInput) bool {
	if in.ReservedFor == nil {
		return true
	}
	target := strings.TrimSpace(*in.ReservedFor)
	held := ""
	if current.ReservedFor != nil {
		held = strings.TrimSpace(*current.ReservedFor)
	}
	switch {
	case target == id.Label:
		// Reserve to own label — unless a different label already holds it.
		return held == "" || held == id.Label
	case target == "":
		// Clear — only a reservation the caller currently holds.
		return held == id.Label
	default:
		return false
	}
}

// reservedSessionIsSelf is the reserved_session leg (warp#12673). The
// caller's session identity is the agent_name the wrapper sends
// (in.AgentName — the label--session composite). Reserve-to-own-session
// requires a non-empty agent_name so the target is verifiable: a
// no-agent-name caller has no session identity to reserve to, so it
// cannot self-reserve a session (it must identify itself first).
func reservedSessionIsSelf(id auth.Identity, current items.Item, in items.UpdateInput) bool {
	if in.ReservedSession == nil {
		return true
	}
	target := strings.TrimSpace(*in.ReservedSession)
	held := ""
	if current.ReservedSession != nil {
		held = strings.TrimSpace(*current.ReservedSession)
	}
	caller := strings.TrimSpace(in.AgentName)
	switch {
	case target == caller && caller != "":
		// Reserve to own session — unless a different session holds it.
		return held == "" || held == caller
	case target == "":
		// Clear — only a session reservation the caller currently holds.
		return held == caller && caller != ""
	default:
		return false
	}
}

// refusedReservationField names the reservation field that failed the
// self / creator-delegation check, so the 403 reason tells the caller
// WHICH identity it tried to set cross-owner. Returns reserved_for /
// reserved_session; the fallback names whichever field is set when
// neither leg was the failure (defensive — the switch's default branch
// only fires when at least one reservation field is non-self on a
// non-own item).
func refusedReservationField(id auth.Identity, current items.Item, in items.UpdateInput) string {
	if in.ReservedFor != nil && !reservedForIsSelf(id, current, in) {
		return "reserved_for"
	}
	if in.ReservedSession != nil && !reservedSessionIsSelf(id, current, in) {
		return "reserved_session"
	}
	if in.ReservedFor != nil {
		return "reserved_for"
	}
	return "reserved_session"
}

// touchesNonReservationField reports whether in sets any field other
// than the reservation fields (reserved_for + reserved_session).
// agentPatchPermission uses it to tell a pure self-reservation (allowed
// on any item) from one bundled with edits that still require own-item +
// the agent field subset.
//
// This enumerates every items.UpdateInput field except ReservedFor and
// ReservedSession; a field added there without a clause here would let
// a bundled self-reservation write it on a non-own item. The reflection
// guard in updateperm_reserved_for_test.go fails when UpdateInput grows,
// forcing this list (and the count) to be updated in the same PR.
//
// AgentName (warp#4275) is DELIBERATELY excluded: it is session-
// attribution metadata the warp-* wrappers attach to every mutating
// request (it stamps updated_by_session), not editable ticket content.
// Counting it would deny a wrapper-issued pure self-reservation on any
// non-own item — every wrapper request carries agent_name — defeating
// the self-reserve-on-any-item path. Writing updated_by_session while
// self-reserving is correct (it grants the reserver the window); a
// reservation targeting another label is already denied wholesale by
// agentPatchPermission, so the exclusion smuggles nothing in.
func touchesNonReservationField(in items.UpdateInput) bool {
	return in.Title != nil || in.Description != nil || in.Repo != nil ||
		in.ClaimedPaths != nil || in.Priority != nil || in.Acceptance != nil || in.Tags != nil ||
		in.EstimatedSize != nil || in.BlockedBy != nil || in.ContextLinks != nil ||
		in.ParentID != nil || in.ClearParentID || in.Size != nil || in.ClearSize ||
		in.TargetDate != nil || in.ClearTargetDate ||
		in.ActionAfter != nil || in.ClearActionAfter || in.NextUp != nil ||
		in.Requirements != nil || in.Kind != nil || in.Type != nil ||
		in.Model != nil || in.ClearModel ||
		in.ExpectedMaxMinutes != nil || in.ClearExpectedMaxMinutes ||
		in.MaxConcurrentChildren != nil || in.ClearMaxConcurrentChildren ||
		in.Category != nil || in.ClearCategory || in.ExecutionKind != nil ||
		in.ClearExecutionKind || in.EngineProfile != nil || in.ClearEngineProfile ||
		in.ExpectedOutput != nil || in.ClearExpectedOutput ||
		in.Budget != nil || in.ClearBudget || in.RequiredCapabilities != nil ||
		in.GoldenPath != nil || in.ClearGoldenPath || in.GoldenPathLastResult != nil ||
		in.DependsOn != nil || in.OperatorRating != nil || in.ClearOperatorRating ||
		in.VersionBump != nil || in.ClearVersionBump || in.Initiative != nil ||
		// super_doc (warp#6406) MUST be counted here even though it joins
		// the agent-allowed subset (agentForbiddenField does not list it):
		// this function's job is "did the PATCH touch anything besides
		// the reservation window", not "is this field agent-allowed" —
		// that second question is agentForbiddenField's, checked only
		// AFTER this fast path is bypassed. Leaving super_doc uncounted
		// would let {reserved_for: self, super_doc: "x"} bundled on a
		// NON-OWN item take the self-reserve fast path (which skips the
		// own-item check entirely) and smuggle a super_doc write onto an
		// item the caller doesn't own — exactly the hole this doc's
		// opening paragraph warns a forgotten field creates. Proven by
		// Test_canPatch_bundled_self_reservation_with_super_doc_on_non_own_item_refused.
		in.SuperDoc != nil
}

// agentForbiddenField returns ("",true) when in only touches the
// agent-allowed subset; (<field>,false) otherwise. The agent-allowed
// surface is the cosmetic + categorical set the brief named:
// priority, description, tags, title, repo, plus the kind-neutral
// patch fields (acceptance, estimated_size, blocked_by, context_links,
// type) that already round-trip through agent-created items at create
// time. NextUp / Requirements / size / target date / model /
// expected_max_minutes are operator concerns — agents never set them on
// items they file via warp-add today, and we keep that invariant on
// update.
//
// reserved_for is intentionally absent (warp#4897): self-reservation is
// gated entirely by agentPatchPermission's reserved_for clause, which
// allows reserving to the caller's own label on any item. Re-adding it
// here would double-reject a valid self-reservation.
//
// parent_id is intentionally absent (warp#2983): on own items an agent
// may set/clear it so the "filed N siblings, realised they batch under
// an EPIC" recovery path works without operator UI clicks. The
// cross-author guard in agentPatchPermission keeps the safety property
// — an agent still cannot re-parent tickets it didn't author.
//
// super_doc is intentionally absent (warp#6406): it is cosmetic
// narrative metadata (a pointer to an item's doc, not an acceptance
// contract like golden_path), so it joins the agent-allowed subset —
// own-item creator-scope PATCH, gated by agentPatchPermission's
// not_creator check same as priority / title / tags, never an
// operator-only field.
//
// expected_max_minutes (warp#3095) is operator-only on PATCH because
// the per-ticket lifeguard-sizing hint is a fleet-policy lever: an
// agent that could widen its own kill threshold would defeat the
// purpose of the lifeguard (escape silence-kill by patching the
// threshold up). The create-time path is open to agents (an estimator
// agent IS the documented filer) — the asymmetry between create-time
// declaration and PATCH-time override is the structural invariant.
func agentForbiddenField(in items.UpdateInput) (string, bool) {
	if in.NextUp != nil {
		return "next_up", false
	}
	// operator_rating (migration 086 / warp#9762) is operator-only on
	// PATCH: the operator's 1–5 star prioritisation is a fleet-steering
	// lever, not an agent self-promotion surface — an agent that could
	// star its own filed work would defeat the operator's binding input.
	// The create-time path is operator-only too (warp-add), so the
	// asymmetry holds at both ends.
	if in.OperatorRating != nil || in.ClearOperatorRating {
		return "operator_rating", false
	}
	if in.Requirements != nil {
		return "requirements", false
	}
	if in.Kind != nil {
		return "kind", false
	}
	if in.Size != nil || in.ClearSize {
		return "size", false
	}
	if in.TargetDate != nil || in.ClearTargetDate {
		return "target_date", false
	}
	if in.ActionAfter != nil || in.ClearActionAfter {
		return "action_after", false
	}
	if in.Model != nil || in.ClearModel {
		return "model", false
	}
	if in.ExpectedMaxMinutes != nil || in.ClearExpectedMaxMinutes {
		return "expected_max_minutes", false
	}
	// max_concurrent_children (warp#5783) is operator-only on PATCH for
	// the same reason expected_max_minutes is: the per-epic WIP cap is an
	// epic-structuring policy lever. A worker agent that could raise its
	// own epic's cap would defeat the throttle the operator set to
	// serialise conflict-prone phases. The create-time path stays open (an
	// epic author / estimator agent declares it at file time, like model);
	// only the PATCH-time override is operator-gated — the same asymmetry.
	if in.MaxConcurrentChildren != nil || in.ClearMaxConcurrentChildren {
		return "max_concurrent_children", false
	}
	// Execution-profile fields (warp#4263 / migration 062) are
	// operator-only on PATCH — the same create-open / PATCH-operator-only
	// asymmetry Model and ExpectedMaxMinutes enforce above. They are
	// scheduling-policy levers: an agent that could re-route its own
	// engine_profile, relax its own budget, or drop a required_capability
	// on an in-flight ticket it authored would defeat the scheduler's
	// compatibility guarantee. The create-time path stays open (a filer /
	// estimator agent declares them at file time, like type); only the
	// in-flight override is locked to admin/user.
	if in.Category != nil || in.ClearCategory {
		return "category", false
	}
	if in.ExecutionKind != nil || in.ClearExecutionKind {
		return "execution_kind", false
	}
	if in.EngineProfile != nil || in.ClearEngineProfile {
		return "engine_profile", false
	}
	if in.RequiredCapabilities != nil {
		return "required_capabilities", false
	}
	if in.Budget != nil || in.ClearBudget {
		return "budget", false
	}
	if in.ExpectedOutput != nil || in.ClearExpectedOutput {
		return "expected_output", false
	}
	// golden_path + golden_path_last_result (warp#7137 / migration 070)
	// are operator-only on PATCH. golden_path is the epic's acceptance
	// contract (an agent rewriting its own epic's golden-path would
	// defeat the gate). golden_path_last_result is the VERDICT the gate
	// runner writes — locking it to operator/admin is the load-bearing
	// invariant of this EPIC: an agent that could stamp its own epic
	// `pass` would forge the acceptance signal, the exact "one agent
	// pasting 'I ran it'" failure mode warp#7133 exists to retire. The
	// create-time golden_path declaration stays open (the epic author
	// declares the ref, like model); only the PATCH override + the
	// verdict-write are operator-gated.
	if in.GoldenPath != nil || in.ClearGoldenPath {
		return "golden_path", false
	}
	if in.GoldenPathLastResult != nil {
		return "golden_path_last_result", false
	}
	return "", true
}

// rawForbiddenPatchFields is the set of JSON keys that may never
// appear in a PATCH body, regardless of scope. They map to columns
// that are immutable (id, number, created_by, created_at) or
// lifecycle-managed by the dedicated claim/complete/release/block
// endpoints (status, claimed_by, claimed_at, lease_expires_at,
// completed_at, pr_url, last_heartbeat_at). Surfacing them as 400
// invalid_field — rather than silently no-op'ing because UpdateInput
// has no matching field — gives clients a clear "wrong endpoint"
// signal.
var rawForbiddenPatchFields = []string{
	"id",
	"number",
	"status",
	"created_by",
	"created_at",
	"claimed_by",
	"claimed_at",
	"lease_expires_at",
	"completed_at",
	"pr_url",
	"last_heartbeat_at",
	"updated_at",
	// Source generation evidence is server-owned audit provenance. A client
	// cannot choose its row ID or replace it with a claimed wall-clock time.
	"source_edge_generation_id",
	"source_edge_generation_at",
	// Plain-English explainer columns (migration 076 / warp#8280). These
	// are SYSTEM-written by the create-path inbound validator and the
	// write-back endpoint (the office backfill); a client PATCH attempting
	// to set one is the "I'll write my own summary" mistake we surface as
	// 400 invalid_field rather than silently no-op (UpdateInput has no
	// matching field). The author-submitted summary rides on CreateInput's
	// plain_summary at create time, not PATCH. Sister to the golden_path
	// operator-gated columns above — both machine-curated.
	"plain_summary",
	"plain_summary_source_hash",
	"plain_summary_model",
	"plain_summary_generated_at",
	"plain_summary_prompt_version",
}

// firstForbiddenPatchField returns the first key in raw that matches
// rawForbiddenPatchFields, or "" when the body is clean. raw is the
// decoded JSON object the client sent; we scan it before the typed
// UpdateInput decode so the rejection can name the exact key the
// client got wrong.
func firstForbiddenPatchField(raw map[string]any) string {
	for _, k := range rawForbiddenPatchFields {
		if _, ok := raw[k]; ok {
			return k
		}
	}
	return ""
}

// createOnlyPatchFields (warp#6380) is the set of JSON keys that are
// real CREATE-time inputs (they appear on CreateInput / warp-add) but
// have no UpdateInput equivalent, so the typed PATCH decode silently
// drops them and the handler 200s — a false-success: the caller is told
// the write succeeded while the field was ignored. These keys are the
// dangerous case a bare "unknown key" is not: a client legitimately
// believes they are settable because they ARE settable at file time.
// Surfacing them as 400 invalid_field (the same loud-reject shape the
// immutable / wrong-endpoint keys in rawForbiddenPatchFields get) turns
// the silent-drop into an honest "this field is create-time only" signal.
//
//   - reserved_until / spec / health_check_url / docs — real CreateInput
//     fields with no PATCH path (they are seeded once at file time and
//     not editable via the generic update endpoint).
//   - depends_on was create-time-only until warp#9727 relaxed it: a
//     ticket author may now PATCH a structured depends_on edge onto its
//     OWN not-yet-started (ready, unclaimed) item. It is therefore a real
//     UpdateInput field (see canPatchDependsOn + resolveDependsOnRefs)
//     and is DELIBERATELY absent from this list — the author-gated PATCH
//     path replaces the blanket create_time_only reject.
//   - super_doc left this set at warp#6406, the same shape depends_on's
//     departure took: migration 146 gave it real storage, and it is now
//     a creator-scope UpdateInput field (agentForbiddenField does NOT
//     list it, so an agent's own-item PATCH falls through to allowed —
//     see agentForbiddenField's doc). Before warp#6406 it did not exist
//     as an item column at all (no migration, absent from Item /
//     CreateInput / UpdateInput), so a PATCH here was a false-success
//     (200, field still null); it stayed in this list purely to make
//     that false-success a loud reject until real storage landed.
//
// Kept disjoint from rawForbiddenPatchFields so the two reasons stay
// distinct: rawForbiddenPatchFields = "wrong endpoint / immutable",
// createOnlyPatchFields = "set this at create time".
var createOnlyPatchFields = []string{
	"docs",
	"spec",
	"reserved_until",
	"health_check_url",
}

// firstCreateOnlyPatchField returns the first key in raw that matches
// createOnlyPatchFields, or "" when the body carries none. Scanned
// alongside firstForbiddenPatchField before the typed decode so the
// rejection can name the exact create-time-only key the client sent.
func firstCreateOnlyPatchField(raw map[string]any) string {
	for _, k := range createOnlyPatchFields {
		if _, ok := raw[k]; ok {
			return k
		}
	}
	return ""
}

// jsonKeyIsExplicitNull reports whether raw carries key with a literal
// JSON null value, as opposed to key being absent (warp#18315). Decoding
// `{"k": null}` into a map[string]any keeps the entry with a nil value;
// decoding a body that never mentions k leaves it out of the map
// entirely — this is the one place that distinction survives, because
// unmarshalling the SAME bytes into a typed *string field collapses both
// cases to nil. Used to recover a caller's explicit-clear intent for
// reserved_for before that collapse swallows it.
func jsonKeyIsExplicitNull(raw map[string]any, key string) bool {
	if raw == nil {
		return false
	}
	v, present := raw[key]
	return present && v == nil
}
