// structural.go — POST /items structural-quality validator.
//
// Form-level checks only catch UI submissions; the CLI path
// `warp-add --file foo.md` and direct REST POSTs bypass any form. This
// validator runs at the API edge so every source — UI, CLI, raw curl —
// is held to the same Why/Scope/Acceptance shape that the
// `feedback_warp_items_need_structural_detail.md` rule mandates.
//
// Modes (env WARP_STRUCTURAL_VALIDATION):
//
//   - "off"    — bypass entirely (legacy / migration window).
//   - "warn"   — accept any payload but tag the row with
//     `meta:incomplete-structure` when a rule fails (UI surfaces a
//     warning badge). This is the deploy default for the migration
//     window so existing tooling that POSTs lax shapes keeps working.
//   - "strict" — reject 422 with the structured error body
//     `{"errors":[{"field","reason"}]}` so the CLI / form can render a
//     readable failure inline.
//
// The validator runs AFTER the cheap shape checks (priority enum, kind
// enum, etc.) so callers see the most-specific failure first; structural
// 422s only fire once the request is otherwise well-formed.
package httpapi

import (
	"encoding/json"
	"net/http"
	"os"
	"strings"

	"gyrum.ai/warp/internal/items"
)

// structuralValidationMode is the operator-tunable env that controls
// the validator behaviour. Defaults to "warn" so the first deploy
// gives every caller (CLI, automation, third-party scripts) a
// migration window before strict rejection lands.
const structuralValidationMode = "WARP_STRUCTURAL_VALIDATION"

// metaIncompleteStructureTag is appended to a row's tags when the
// validator runs in "warn" mode and the payload fails one or more
// rules. The UI surfaces this as a badge so operators can spot stub
// items without trawling the DB.
//
// Aliased to items.MetaIncompleteStructureTag so the create-time
// validator and the nightly sweep share one source of truth
// (warp#3806). Prior to the alias the constant was duplicated here
// only, and the sweep had no awareness of it — leaving the tag
// permanently set once applied even after the body was groomed.
const metaIncompleteStructureTag = items.MetaIncompleteStructureTag

// structuralError is one entry in the 422 response body. Fields are
// stable across versions so the CLI / form can branch on `field` to
// route the user to the right input.
type structuralError struct {
	Field  string `json:"field"`
	Reason string `json:"reason"`
}

// structuralErrorBody is the 422 response shape. Distinct from
// ErrorBody because callers need a list, not a single code, to render
// every failure in one round-trip.
type structuralErrorBody struct {
	Errors []structuralError `json:"errors"`
}

// validateStructure runs the rule set against in and returns any
// failures. Empty slice means the payload is well-shaped. The function
// is mode-agnostic; the caller decides whether to reject (strict),
// tag (warn), or ignore (off).
//
// skipBlockedByCheck (warp#3874) suppresses the prereq-vs-tag gate when
// the caller supplied an audited X-Skip-Blocked-By-Check bypass header.
// Every other rule still runs — the bypass is narrow by design so a
// caller can't skip the entire structural gate by waving the
// blocked-by flag.
func validateStructure(in items.CreateInput, skipBlockedByCheck bool) []structuralError {
	return validateStructureWithCoverage(in, skipBlockedByCheck, blockedByCoverage{})
}

func validateStructureWithCoverage(in items.CreateInput, skipBlockedByCheck bool, coverage blockedByCoverage) []structuralError {
	var errs []structuralError
	// The title / description / tags rule set is the SINGLE-source
	// items.CheckStructure (warp#9586) — the same checker the nightly
	// lint sweep (items.CheckItemStructure) calls, so the create-time
	// validator and the lint sweep cannot drift. The parity test
	// (kindschema_parity_test.go) asserts the two agree for every kind.
	for _, f := range items.CheckStructure(in.Title, in.Description, in.Kind, in.Tags, in.Repo) {
		errs = append(errs, structuralError{Field: f.Field, Reason: f.Reason})
	}
	if !skipBlockedByCheck {
		errs = append(errs, checkBlockedByWithCoverage(in.Description, in.Tags, coverage)...)
	}
	return errs
}

// applyEpicVerificationGate hard-refuses epic writes that lack a
// runnable Verification rubric. Unlike the broad structural validator,
// this rule is not warn/off tunable: an epic without runnable closure
// tests is unsafe to file because later evidence can be fabricated.
func applyEpicVerificationGate(w http.ResponseWriter, kind items.Kind, description string) bool {
	if kind != items.KindEpic {
		return true
	}
	if err := items.ValidateEpicVerificationRubric(description); err == nil {
		return true
	}
	writeStructuralError(w, []structuralError{{
		Field:  "description",
		Reason: "missing runnable ## Verification rubric (epic)",
	}})
	return false
}

// applyGoldenPathGate hard-refuses new epic writes that lack a
// golden_path ref (warp#7137 / EPIC warp#7133 / ADR-204). Like the
// verification-rubric gate above, this is not warn/off tunable: a new
// epic without an executable golden-path ref cannot be done-gated on
// EXECUTION, so the EPIC-tier acceptance primitive is structurally
// defeated. Extends the warp#6258/#3036 EPIC author-time gate — the
// rubric's prose form (above) must now also name the playbook/harness
// id the gate will run.
//
// Non-epic kinds pass through (the field is EPIC-only; a non-epic
// carrying a ref is rejected separately with golden_path_requires_epic
// at the create handler, mirroring docs_require_epic).
func applyGoldenPathGate(w http.ResponseWriter, kind items.Kind, goldenPath *string) bool {
	if err := items.ValidateGoldenPathRef(kind, goldenPath); err == nil {
		return true
	}
	writeStructuralError(w, []structuralError{{
		Field:  "golden_path",
		Reason: "missing golden_path ref (epic): the executable form of the ## Verification rubric",
	}})
	return false
}

// applyStructuralValidation runs the validator in the configured mode.
// Returns (mutated input, true) when the handler should proceed and
// (zero, false) when it has already written a 422 to w.
//
// In "warn" mode the input is mutated to append the
// meta:incomplete-structure tag (idempotent) when any rule fails;
// blocked-by failures (warp#3874) additionally append the dedicated
// meta:missing-blocked-by tag so downstream sweeps can distinguish the
// two drift classes. On structural PASS the sibling positive tag
// `agent-eligible` is added per warp#4135 — symmetric to the negative
// tag so the claim-next filter sees a real claimable pool. Callers
// should use the returned CreateInput when calling Store.Create.
//
// skipBlockedByCheck (warp#3874) is forwarded from the audited
// X-Skip-Blocked-By-Check bypass header; when true the prereq-vs-tag
// gate is silenced but every other rule still runs.
func applyStructuralValidation(w http.ResponseWriter, in items.CreateInput, skipBlockedByCheck bool, coverage blockedByCoverage) (items.CreateInput, []structuralError, bool) {
	mode := structuralMode()
	if mode == "off" {
		return in, nil, true
	}
	errs := validateStructureWithCoverage(in, skipBlockedByCheck, coverage)
	if len(errs) == 0 {
		// Symmetric positive tag (warp#4135). The negative
		// `meta:incomplete-structure` lives on the warn-branch below;
		// the positive `agent-eligible` lives here. Both are guarded
		// by the same mode check and the same input, so the producer
		// is the single point of truth the sweep + claim-next
		// consumers rely on. Gated by isAgentEligibleCandidate so
		// epics and operator-pinned rows stay opt-out of the swarm
		// pool.
		if isAgentEligibleCandidate(in.Kind, in.Tags) {
			in.Tags = appendUnique(in.Tags, items.AgentEligibleTag)
		}
		return in, nil, true
	}
	if mode == "strict" {
		writeStructuralError(w, errs)
		return items.CreateInput{}, nil, false
	}
	// warn: accept but tag. Distinguish the blocked-by drift class so
	// the nightly sweep (warp#3806 / warp#3874) can target it.
	hasBlockedByErr := false
	hasOtherErr := false
	for _, e := range errs {
		if e.Field == "blocked_by" {
			hasBlockedByErr = true
		} else {
			hasOtherErr = true
		}
		rule := items.RuleSlug(e.Field, e.Reason)
		in.Tags = appendUnique(in.Tags, metaIncompleteStructureTag+":"+rule)
	}
	if hasOtherErr {
		in.Tags = appendUnique(in.Tags, metaIncompleteStructureTag)
	}
	if hasBlockedByErr {
		in.Tags = appendUnique(in.Tags, metaMissingBlockedByTag)
	}
	// Structural failure → strip agent-eligible if the caller pre-set
	// it (warp#4135). Sister-shape to the create-time invariant: a
	// row that fails structure must NOT appear in the swarm pool,
	// even if the caller passed the tag explicitly.
	in.Tags = removeTag(in.Tags, items.AgentEligibleTag)
	return in, errs, true
}

// isAgentEligibleCandidate reports whether a structurally-passing row
// is admissible to the swarm claim pool (warp#4135). Mirrors the
// claim-next SQL exclusion set in api/internal/items/claim_next.go and
// the run-time gate in httpapi/claim.go's isSeniorOnly so the
// producer, the picker, and the SQL stay in lockstep:
//
//   - kind=epic is never eligible (epics are tracking artefacts, not
//     work units; the SQL already filters `kind != 'epic'` but the
//     producer-side guard matters for the badge surface + future
//     consumers).
//   - any of {manual-only, needs-senior-agent, tier:critical} is an
//     operator-pinned opt-out. Operator intent is sacred — the
//     auto-tagger NEVER overrides it.
//
// Returns true when the row passes both gates and may carry the
// positive `agent-eligible` tag.
func isAgentEligibleCandidate(kind items.Kind, tags []string) bool {
	if kind == items.KindEpic || kind == items.KindInitiative {
		return false
	}
	for _, t := range tags {
		switch t {
		case "manual-only", "needs-senior-agent", "tier:critical":
			return false
		}
	}
	return true
}

// removeTag returns tags with every occurrence of tag stripped. Used
// to enforce the warp#4135 invariant that a row failing structure
// cannot carry `agent-eligible` even when the caller passed it
// explicitly. Returns a new slice; the input is not mutated.
func removeTag(tags []string, tag string) []string {
	if len(tags) == 0 {
		return tags
	}
	out := make([]string, 0, len(tags))
	for _, t := range tags {
		if t == tag {
			continue
		}
		out = append(out, t)
	}
	return out
}

// applyAgentEligibleOnPatch is the PATCH-side counterpart of the
// create-time symmetric tagger (warp#4135). The handler runs this on
// every PATCH so the `agent-eligible` tag tracks current state, not
// just create-time state — an operator grooming a stub into a
// well-shaped row gets the tag added; an editor regressing a
// well-shaped row into a stub gets the tag removed.
//
// Inputs:
//
//   - current: the pre-patch row (used as the fallback for fields the
//     PATCH didn't touch).
//   - in: the PATCH input. Mutated in place — Tags is materialised
//     onto the input if absent so Store.Update sees the new value.
//
// Skipped entirely when structuralMode() == "off" (the migration
// window escape hatch — sister-shape to applyStructuralValidation).
// Otherwise the function builds the effective (Description, Tags,
// Kind, Repo) the row would carry post-patch, runs the same
// validateStructure() check the create path uses, and adjusts the tag
// set accordingly.
//
// The blocked-by classifier runs immediately upstream and materialises its
// dedicated marker. This helper consumes that marker while rebuilding every
// rule-specific tag and the agent-eligible verdict from the effective row.
//
// warp#25120: the helper RETURNS the structural findings whenever the
// rebuild strips an agent-eligible tag the effective row already carried
// (caller-supplied on the PATCH or present pre-patch). The PATCH handler
// surfaces them on the 200 response (`structural_warnings`, mirroring the
// create path) so the silent strip is NAMED — warn mode still returns 200,
// but a client that asked for the tag now sees exactly why it did not
// stick. Returns nil when the tag survives, was absent, or the rebuild
// kept the row eligible.
func applyAgentEligibleOnPatch(current items.Item, in *items.UpdateInput) []structuralError {
	if structuralMode() == "off" {
		return nil
	}
	// Build the effective post-patch view of the row's structural
	// inputs. PATCH-absent fields fall back to the pre-patch value so
	// the validator sees the row as it will look after Store.Update.
	effDesc := current.Description
	if in.Description != nil {
		effDesc = *in.Description
	}
	effTags := current.Tags
	if in.Tags != nil {
		effTags = *in.Tags
	}
	effKind := current.Kind
	if in.Kind != nil {
		effKind = *in.Kind
	}
	effRepo := current.Repo
	if in.Repo != nil {
		// PATCH supplies a value — pointer-clone so the validator's
		// nil-vs-empty discriminator works.
		v := *in.Repo
		effRepo = &v
	}
	probe := items.CreateInput{
		Title:       current.Title,
		Description: effDesc,
		Tags:        effTags,
		Kind:        effKind,
		Repo:        effRepo,
	}
	if in.Title != nil {
		probe.Title = *in.Title
	}
	errs := validateStructure(probe, true)
	// warp#10797: the create-time acceptance gate (warp#3995) produces
	// the same meta:incomplete-structure tag from a rule CheckStructure
	// never runs. Fold it into the pass/fail decision so a byte-identical
	// PATCH cannot strip a mark the create path would re-apply — and so
	// the PATCH-side acceptance warn-tag (applyAcceptanceMappingOnPatch,
	// which runs upstream) is not stripped again here.
	for _, finding := range items.ValidateAcceptanceMapping(effDesc) {
		errs = append(errs, structuralError{Field: finding.Field, Reason: finding.Reason})
	}
	// applyBlockedByWarnOnPatch runs immediately before this helper and
	// recomputes the dedicated marker. Fold that verdict into the same metadata
	// rebuild so blocked rows cannot retain agent-eligible.
	hasBlockedByErr := false
	for _, tag := range effTags {
		if tag == metaMissingBlockedByTag {
			hasBlockedByErr = true
			errs = append(errs, structuralError{
				Field:  "blocked_by",
				Reason: "prose prerequisite lacks a matching blocked-by tag",
			})
			break
		}
	}
	newTags := append([]string(nil), effTags...)
	newTags = removeTag(newTags, items.AgentEligibleTag)
	newTags = removeTag(newTags, metaIncompleteStructureTag)
	newTags = removeRuleTags(newTags)
	if len(errs) == 0 {
		newTags = removeTag(newTags, metaMissingBlockedByTag)
		if isAgentEligibleCandidate(effKind, newTags) {
			newTags = appendUnique(newTags, items.AgentEligibleTag)
		}
	} else {
		hasOtherErr := false
		for _, e := range errs {
			if e.Field != "blocked_by" {
				hasOtherErr = true
			}
			rule := items.RuleSlug(e.Field, e.Reason)
			newTags = appendUnique(newTags, metaIncompleteStructureTag+":"+rule)
		}
		if hasOtherErr {
			newTags = appendUnique(newTags, metaIncompleteStructureTag)
		}
		if hasBlockedByErr {
			newTags = appendUnique(newTags, metaMissingBlockedByTag)
		}
	}
	// Only materialise Tags onto the PATCH if we actually changed
	// them — avoids spuriously writing an unchanged tag array (which
	// would still bump updated_at via Store.Update). Cheap order-
	// insensitive compare via the existing tagsEqual shape.
	if !tagSlicesEqual(effTags, newTags) {
		in.Tags = &newTags
	}
	// warp#25120: surface the strip's cause when the effective row
	// carried agent-eligible and the rebuild removed it.
	if hasTagInSlice(effTags, items.AgentEligibleTag) && !hasTagInSlice(newTags, items.AgentEligibleTag) {
		return errs
	}
	return nil
}

// hasTagInSlice reports whether the tag set contains tag. Local to the
// structural helpers so the strip-surfacing check reads without
// importing the report-package helper set.
func hasTagInSlice(tags []string, tag string) bool {
	for _, t := range tags {
		if t == tag {
			return true
		}
	}
	return false
}

// tagSlicesEqual is a small order-insensitive equality check sized for
// the typical warp tag count (≤20). Mirrors items.tagsEqual without
// crossing the package boundary.
func tagSlicesEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	seen := make(map[string]int, len(a))
	for _, t := range a {
		seen[t]++
	}
	for _, t := range b {
		seen[t]--
		if seen[t] < 0 {
			return false
		}
	}
	return true
}

// structuralMode returns the lowercased, trimmed value of the
// WARP_STRUCTURAL_VALIDATION env, defaulting to "warn" on empty.
// Shared by every structural-quality validator (section headers,
// parent_id-when-referencing-epic, future rules) so the operator
// has one knob, not N.
func structuralMode() string {
	mode := strings.ToLower(strings.TrimSpace(os.Getenv(structuralValidationMode)))
	if mode == "" {
		return "warn"
	}
	return mode
}

// appendUnique appends tag iff it is not already present. Stable
// against repeated retries from clients that re-POST the same body.
func appendUnique(tags []string, tag string) []string {
	for _, t := range tags {
		if t == tag {
			return tags
		}
	}
	return append(tags, tag)
}

// writeStructuralError emits the 422 response with the dedicated
// `{"errors":[...]}` shape. Distinct from WriteError so the CLI / form
// can render every failure in one pass.
func writeStructuralError(w http.ResponseWriter, errs []structuralError) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusUnprocessableEntity)
	_ = json.NewEncoder(w).Encode(structuralErrorBody{Errors: errs})
}

// removeRuleTags returns tags with all meta:incomplete-structure:<rule> tags removed.
func removeRuleTags(tags []string) []string {
	if len(tags) == 0 {
		return tags
	}
	out := make([]string, 0, len(tags))
	for _, t := range tags {
		if strings.HasPrefix(t, metaIncompleteStructureTag+":") {
			continue
		}
		out = append(out, t)
	}
	return out
}
