// cancelperm.go — permission matrix for cancel + soft-delete.
//
// Tightens the historical "admin|user only" gate so agent-scope tokens
// can perform operational housekeeping (sweeping stub items, retiring
// records of superseded work) without needing a user-scope key. The
// matrix is deliberately narrow — agents can only touch items they
// created themselves OR items the operator has explicitly tagged as
// agent-cancellable. Anything outside that envelope still returns 403.
//
// Per the warp item description (warp#131):
//
//   - admin: cancel/delete anything (existing behaviour preserved)
//   - user:  cancel/delete anything in workspace (existing behaviour)
//   - agent: cancel/delete items the agent CREATED, OR items tagged
//     `kind:stub`, `kind:test`, `kind:incident-followup`,
//     `meta:auto-cancellable:true`, OR blocked items carrying any
//     `superseded:*` tag (records of cancelled-due-to-supersession
//     work).
//
// Both /cancel and DELETE share this matrix — the operator-felt
// motivating case (sweeping stubs the agent didn't create) applies
// equally to either verb. Audit rows always carry the actor label and
// a `reason` field naming which clause of the matrix admitted the
// call, so the timeline is forensic-grade after the fact.
package httpapi

import (
	"strings"

	"gyrum.ai/warp/internal/auth"
	"gyrum.ai/warp/internal/items"
)

// agentCancellableKinds are the `kind:*` tag values the matrix admits
// for agent-scope cancel/delete on items the caller did not create.
// Stable list — adding a value loosens the matrix and needs an ADR.
var agentCancellableKinds = map[string]struct{}{
	"kind:stub":              {},
	"kind:test":              {},
	"kind:incident-followup": {},
}

// cancelPermission is the resolved decision plus the audit reason.
//
// `Reason` names the matrix clause that admitted the call (or, on
// deny, why the row failed every clause). It is written verbatim into
// the audit row's details so the operator can grep the timeline for
// "who cancelled this and under which rule".
type cancelPermission struct {
	Allowed bool
	Reason  string
}

// canCancel reports whether the identity may cancel/soft-delete the
// given item. The same matrix governs both verbs by design — the
// operator-felt motivating case (sweeping stubs an agent did not
// create) applies equally to /cancel and DELETE.
//
// On deny, Reason carries `forbidden:<short-cause>` so the 403
// response can stay generic while the audit trail (and tests)
// surface the precise rule that failed.
func canCancel(id auth.Identity, it items.Item) cancelPermission {
	switch id.Scope {
	case auth.ScopeAdmin:
		return cancelPermission{Allowed: true, Reason: "scope:admin"}
	case auth.ScopeUser:
		return cancelPermission{Allowed: true, Reason: "scope:user"}
	case auth.ScopeAgent:
		return agentCancelPermission(id, it)
	default:
		return cancelPermission{Allowed: false, Reason: "forbidden:scope"}
	}
}

// agentCancelPermission resolves the agent-scope clauses. Split out
// from canCancel so the per-clause reasons are easy to read and the
// short-circuit order matches the matrix in the package doc comment:
// own-item first (the most common case), then housekeeping tags, then
// the supersession escape hatch.
func agentCancelPermission(id auth.Identity, it items.Item) cancelPermission {
	if it.CreatedBy != nil && id.CanActAsCreator(*it.CreatedBy) {
		return cancelPermission{Allowed: true, Reason: "agent:own_item"}
	}
	if tag, ok := matchKindTag(it.Tags); ok {
		return cancelPermission{Allowed: true, Reason: "agent:tag:" + tag}
	}
	if hasAutoCancellableMeta(it.Tags) {
		return cancelPermission{Allowed: true, Reason: "agent:meta:auto-cancellable"}
	}
	if it.Status == items.StatusBlocked {
		if tag, ok := matchSupersededTag(it.Tags); ok {
			return cancelPermission{Allowed: true, Reason: "agent:" + tag}
		}
	}
	return cancelPermission{Allowed: false, Reason: "forbidden:agent_not_permitted"}
}

// canReopen reports whether the identity may reopen the given terminal
// item back to `ready` (warp#4149). The matrix is the creator/senior
// shape the ticket pins, deliberately TIGHTER than canCancel: admin /
// user scopes can reopen anything; an agent can reopen ONLY items it
// created itself. There is no housekeeping-tag or supersession escape
// hatch — reopening is a deliberate "this multi-PR work continues" act
// that belongs to the work's owner or an operator, not to any sweep
// agent. On deny, Reason carries `forbidden:<short-cause>` so the audit
// trail surfaces the precise rule that failed.
func canReopen(id auth.Identity, it items.Item) cancelPermission {
	switch id.Scope {
	case auth.ScopeAdmin:
		return cancelPermission{Allowed: true, Reason: "scope:admin"}
	case auth.ScopeUser:
		return cancelPermission{Allowed: true, Reason: "scope:user"}
	case auth.ScopeAgent:
		if it.CreatedBy != nil && id.CanActAsCreator(*it.CreatedBy) {
			return cancelPermission{Allowed: true, Reason: "agent:own_item"}
		}
		return cancelPermission{Allowed: false, Reason: "forbidden:agent_not_creator"}
	default:
		return cancelPermission{Allowed: false, Reason: "forbidden:scope"}
	}
}

// canReparent reports whether the identity may re-parent / detach the
// given item (warp#8758). The matrix is the self-edit shape the ticket
// pins ("authorised like other self-edits — creator/claimer or admin"):
// admin / user scopes may move anything; an agent may move ONLY items it
// CREATED itself OR currently CLAIMS. There is no housekeeping-tag or
// supersession escape hatch — a structural move is a deliberate act that
// belongs to the work's owner or an operator, not to any sweep agent. On
// deny, Reason carries `forbidden:<short-cause>` so the audit trail
// surfaces the precise rule that failed.
func canReparent(id auth.Identity, it items.Item) cancelPermission {
	switch id.Scope {
	case auth.ScopeAdmin:
		return cancelPermission{Allowed: true, Reason: "scope:admin"}
	case auth.ScopeUser:
		return cancelPermission{Allowed: true, Reason: "scope:user"}
	case auth.ScopeAgent:
		if it.CreatedBy != nil && id.CanActAsCreator(*it.CreatedBy) {
			return cancelPermission{Allowed: true, Reason: "agent:own_item"}
		}
		if it.ClaimedBy != nil && *it.ClaimedBy == id.Label {
			return cancelPermission{Allowed: true, Reason: "agent:claimer"}
		}
		return cancelPermission{Allowed: false, Reason: "forbidden:agent_not_owner"}
	default:
		return cancelPermission{Allowed: false, Reason: "forbidden:scope"}
	}
}

// matchKindTag returns the first agent-cancellable `kind:*` tag on the
// item, if any. The lookup is exact-match against
// agentCancellableKinds so a typo'd tag (kind:stubs) doesn't admit by
// accident.
func matchKindTag(tags []string) (string, bool) {
	for _, t := range tags {
		if _, ok := agentCancellableKinds[t]; ok {
			return t, true
		}
	}
	return "", false
}

// hasAutoCancellableMeta reports whether the item carries the explicit
// escape-hatch tag `meta:auto-cancellable:true`. Operators set this
// when they want a specific item agent-cancellable that does not match
// any kind/superseded clause — e.g. a one-off long-lived placeholder.
func hasAutoCancellableMeta(tags []string) bool {
	for _, t := range tags {
		if t == "meta:auto-cancellable:true" {
			return true
		}
	}
	return false
}

// matchSupersededTag returns the first `superseded:*` tag on the item,
// if any. Used by the agent-cancel matrix to admit cleanup of records
// that name the ADR/PR/decision that obsoleted them.
func matchSupersededTag(tags []string) (string, bool) {
	for _, t := range tags {
		if strings.HasPrefix(t, "superseded:") && len(t) > len("superseded:") {
			return t, true
		}
	}
	return "", false
}
