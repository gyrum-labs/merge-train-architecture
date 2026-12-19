// kindschema.go — the SINGLE source of truth for what structural shape a
// warp item of each kind must carry (warp#9586).
//
// The failure this closes: the required-section / required-field rules
// were written TWICE — once in the create-time server validator
// (httpapi/structural.go: checkTitle/checkDescription/checkTags) and once
// in the nightly lint sweep (lint.go: lintCheckTitle/lintCheckDescription/
// lintCheckTags) — and kept in lockstep "by hand" (warp#3806). Two copies
// of one contract drift: the create path passes, the lint (or a client's
// pre-flight, or the server) rejects on a field the other never checked,
// and an author burns six or seven round-trips discovering the real rule
// set one field at a time.
//
// This file is that contract, declared ONCE:
//   - RequiredSections(kind)  — the per-kind `## <header>` requirements.
//   - SchemaForKind / AllKindSchemas — the emitted, machine-readable view
//     (served read-only at GET /api/v1/item-schema) that a client-side
//     `warp-add --lint` / `--scaffold` consumes, so the laptop check and
//     the server check derive from the same data.
//   - CheckStructure — the rule RUNNER both the server validator and the
//     nightly lint sweep call, so neither can drift from the other.
//
// A parity test (httpapi/kindschema_parity_test.go) asserts the lint view
// and the server view agree for every kind — RED the moment a divergence
// is reintroduced.
//
// Pattern mirrors ar-pbvet's playbook schema (GenerateSchema reflects the
// Go structs into one playbook.schema.json consumed by both the Go vet and
// the Python validator): emit from one declared contract, consume in every
// checker.
package items

import (
	"encoding/json"
	"strings"
)

// SectionRequirement is one required `## <header>` markdown section on an
// item description. A section is satisfied when the body contains a
// `## <header>` line whose first word (lowercased) is any name in AnyOf —
// one-of semantics, e.g. `## Scope` OR `## Target`. Reason is the exact
// finding text emitted when the section is absent, kept in the schema so
// the validator and the emitted contract share one wording. Runnable, when
// set, means presence alone is insufficient: the section must additionally
// carry a runnable target (the epic `## Verification` rubric), checked via
// ValidateEpicVerificationRubric rather than a bare header scan.
type SectionRequirement struct {
	Key      string   `json:"key"`
	AnyOf    []string `json:"any_of"`
	Reason   string   `json:"reason"`
	Runnable bool     `json:"runnable,omitempty"`
}

// FieldRequirement is one required non-section field on an item of a kind
// (e.g. the epic-only golden_path ref). It is enforced at the wire edge by
// a dedicated gate, not by CheckStructure; it is declared here so the
// emitted schema and a `--scaffold` surface every requirement up front
// instead of leaving the author to discover it via a server 4xx.
type FieldRequirement struct {
	Field  string `json:"field"`
	Reason string `json:"reason"`
}

// KindSchema is the full emitted contract for one item-kind: the required
// sections, the required non-section fields, and whether the kind is
// operational (its own existence is the acceptance criterion). It is the
// read-only, machine-readable view served at GET /api/v1/item-schema.
type KindSchema struct {
	Kind             Kind                 `json:"kind"`
	Operational      bool                 `json:"operational"`
	RequiredSections []SectionRequirement `json:"required_sections"`
	RequiredFields   []FieldRequirement   `json:"required_fields,omitempty"`
}

// StructureFinding is one structural defect: a well-known Field
// ("title" | "description" | "tags") and a stable Reason string. It is the
// single finding type shared by the create-time server validator and the
// nightly lint sweep so the two report identically and cannot drift.
type StructureFinding struct {
	Field  string `json:"field"`
	Reason string `json:"reason"`
}

// scopeHeaderAliases names the headers that satisfy the `## Scope` rule.
// The canonical name is "scope", but the modern ticket shape introduced
// by warp#3036 uses `## Target` to name the implementation target —
// operationally identical to scope (what is in vs out). Accepting both
// closes the warp#3865 over-match against valid tickets that ship with
// `## Target` and no `## Scope`. The aliases are intentionally narrow:
// any future header that wants to satisfy the rule must be added here
// explicitly, with a fixture, so a typo or drifted convention does not
// silently satisfy the gate.
var scopeHeaderAliases = []string{"scope", "target"}

// haveAny reports whether the headers set contains any of the candidates.
// Expresses "## Scope OR ## Target satisfies the scope rule" without N
// nested if-statements as more aliases are added.
func haveAny(headers map[string]bool, candidates []string) bool {
	for _, name := range candidates {
		if headers[name] {
			return true
		}
	}
	return false
}

// Section-requirement singletons. Declared once and referenced from
// RequiredSections so every kind's list points at the same object — no
// per-kind restatement of the Reason wording.
var (
	sectionWhy          = SectionRequirement{Key: "why", AnyOf: []string{"why"}, Reason: "missing ## Why section"}
	sectionScope        = SectionRequirement{Key: "scope", AnyOf: scopeHeaderAliases, Reason: "missing ## Scope section"}
	sectionAcceptance   = SectionRequirement{Key: "acceptance", AnyOf: []string{"acceptance"}, Reason: "missing ## Acceptance section"}
	sectionRequirements = SectionRequirement{Key: "requirements", AnyOf: []string{"requirements"}, Reason: "missing ## Requirements section (epic)"}
	sectionVerification = SectionRequirement{Key: "verification", AnyOf: []string{"verification"}, Reason: "missing runnable ## Verification rubric (epic)", Runnable: true}
)

// operationalKind reports whether kind's own existence is its acceptance
// criterion (a hotfix is "fixed", a smoke is "passes"), so it is exempt
// from the `## Acceptance` requirement. The set is declared here — the
// single source — replacing the twin operationalKinds / lintOperationalKinds
// maps that previously lived in httpapi/structural.go and lint.go.
func operationalKind(k Kind) bool {
	switch k {
	case "test", "smoke", "hotfix":
		return true
	// KindPlaybookFire (warp#16509): the run report IS the acceptance —
	// the executor's verified run completes the fire, so the envelope
	// carries Why + Scope only.
	case KindPlaybookFire:
		return true
	}
	return false
}

// RequiredSections returns the ordered `## <header>` requirements for kind.
// This is THE per-kind rule, derived once and consumed by CheckStructure
// (which both the server validator and the lint sweep call) and by the
// emitted schema. Every kind requires Why + Scope; epics additionally
// require Requirements + a runnable Verification rubric; operational kinds
// and initiatives skip Acceptance; everything else requires Acceptance.
func RequiredSections(kind Kind) []SectionRequirement {
	secs := []SectionRequirement{sectionWhy, sectionScope}
	switch {
	case kind == KindEpic:
		secs = append(secs, sectionRequirements, sectionVerification)
	case kind == KindInitiative:
		// Initiative acceptance is a GOVERNED field on the initiative
		// record, managed via PATCH /api/v1/items/{id}/initiative/governance
		// — not a create-time markdown section. The create handler rejects
		// item-level Acceptance with ErrInitiativeGovernanceEndpoint, so
		// requiring the section here contradicted the handler and made
		// initiatives unfileable (warp#22851). The programme goal lives in
		// the initiative governance object, so the description carries
		// Why + Scope only.
	case operationalKind(kind):
		// operational: the kind is its own acceptance criterion.
	default:
		secs = append(secs, sectionAcceptance)
	}
	return secs
}

// requiredFields returns the non-section field requirements for kind. Only
// epics carry one today (the golden_path ref, warp#7137). Declared here so
// the emitted schema surfaces it; enforced at the wire edge by
// ValidateGoldenPathRef.
func requiredFields(kind Kind) []FieldRequirement {
	if kind == KindEpic {
		return []FieldRequirement{{
			Field:  "golden_path",
			Reason: "missing golden_path ref (epic): the executable form of the ## Verification rubric",
		}}
	}
	return nil
}

// SchemaForKind returns the full emitted contract for kind.
func SchemaForKind(kind Kind) KindSchema {
	return KindSchema{
		Kind:             kind,
		Operational:      operationalKind(kind),
		RequiredSections: RequiredSections(kind),
		RequiredFields:   requiredFields(kind),
	}
}

// schemaKinds is the set of kinds the emitted schema advertises — the
// wire-valid kinds (mirrors httpapi.validKind). Operational kinds are a
// legacy of the lint sweep and are not create-time-valid, so they are not
// advertised as first-class filing targets.
// KindPlaybookFire (warp#16509) is the first create-time-valid operational
// kind: the signed-fire envelope is a transport item whose acceptance is
// its verified run report.
var schemaKinds = []Kind{KindTicket, KindEpic, KindInitiative, KindPrinciple, KindPlaybookFire}

// AllKindSchemas returns the emitted contract for every advertised kind,
// in stable order.
func AllKindSchemas() []KindSchema {
	out := make([]KindSchema, 0, len(schemaKinds))
	for _, k := range schemaKinds {
		out = append(out, SchemaForKind(k))
	}
	return out
}

// KindSchemasJSON returns the canonical JSON for the emitted per-kind
// schema, the body served at GET /api/v1/item-schema. Shape:
// {"kinds":[<KindSchema>, ...]}.
func KindSchemasJSON() ([]byte, error) {
	return json.MarshalIndent(struct {
		Kinds []KindSchema `json:"kinds"`
	}{Kinds: AllKindSchemas()}, "", "  ")
}

// CheckStructure runs the per-kind structural rule set — the SINGLE
// checker both the create-time server validator (httpapi.validateStructure)
// and the nightly lint sweep (CheckItemStructure) delegate to. title, desc,
// tags, kind, repo are the item's structural inputs; the returned slice is
// empty when the item is well-shaped. It never mutates its inputs.
func CheckStructure(title, desc string, kind Kind, tags []string, repo *string) []StructureFinding {
	var out []StructureFinding
	if f := checkStructTitle(title); f != nil {
		out = append(out, *f)
	}
	out = append(out, checkStructDescription(desc, kind)...)
	out = append(out, checkStructTags(tags, kind, repo)...)
	return out
}

const (
	structMinTitleLen = 10
	structMaxTitleLen = 120
)

// checkStructTitle enforces the title length envelope.
func checkStructTitle(title string) *StructureFinding {
	t := strings.TrimSpace(title)
	switch {
	case len(t) < structMinTitleLen:
		return &StructureFinding{Field: "title", Reason: "too short (min 10 chars)"}
	case len(t) > structMaxTitleLen:
		return &StructureFinding{Field: "title", Reason: "too long (max 120 chars)"}
	}
	return nil
}

// checkStructDescription verifies the required `## <header>` sections for
// kind, deriving the list from RequiredSections. Header matching is
// case-insensitive and tolerates trailing whitespace. A Runnable section
// (the epic Verification rubric) is satisfied by ValidateEpicVerificationRubric
// rather than bare presence.
func checkStructDescription(desc string, kind Kind) []StructureFinding {
	have := scanStructHeaders(desc)
	var out []StructureFinding
	for _, s := range RequiredSections(kind) {
		if s.Runnable {
			if err := ValidateEpicVerificationRubric(desc); err != nil {
				out = append(out, StructureFinding{Field: "description", Reason: s.Reason})
			}
			continue
		}
		if !haveAny(have, s.AnyOf) {
			out = append(out, StructureFinding{Field: "description", Reason: s.Reason})
		}
	}
	return out
}

// scanStructHeaders returns the lowercased set of `## <header>` first-words
// found in desc. `## Why this exists` counts as `why`.
func scanStructHeaders(desc string) map[string]bool {
	out := map[string]bool{}
	for _, raw := range strings.Split(desc, "\n") {
		line := strings.TrimSpace(raw)
		if !strings.HasPrefix(line, "## ") {
			continue
		}
		name := strings.ToLower(strings.TrimSpace(strings.TrimPrefix(line, "##")))
		if i := strings.IndexAny(name, " \t"); i >= 0 {
			name = name[:i]
		}
		out[name] = true
	}
	return out
}

// checkStructTags enforces the repo:* AND kind:* discoverability invariant.
// Each is satisfied either by an explicit tag OR by the corresponding typed
// column (warp#3865 Kind, warp#3163 Repo) — the typed columns are the
// schema source of truth. A *string pointing at "" is not a real repo
// association and does not satisfy the invariant.
func checkStructTags(tags []string, kind Kind, repo *string) []StructureFinding {
	var hasRepo, hasKind bool
	for _, t := range tags {
		if strings.HasPrefix(t, "repo:") && len(t) > len("repo:") {
			hasRepo = true
		}
		if strings.HasPrefix(t, "kind:") && len(t) > len("kind:") {
			hasKind = true
		}
	}
	if !hasKind && kind != "" {
		hasKind = true
	}
	if !hasRepo && repo != nil && *repo != "" {
		hasRepo = true
	}
	var out []StructureFinding
	if !hasRepo {
		out = append(out, StructureFinding{Field: "tags", Reason: "no repo:* tag"})
	}
	if !hasKind {
		out = append(out, StructureFinding{Field: "tags", Reason: "no kind:* tag"})
	}
	return out
}
