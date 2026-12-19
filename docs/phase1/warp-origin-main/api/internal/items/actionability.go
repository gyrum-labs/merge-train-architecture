// actionability.go owns the versioned executable-work read model. It mirrors
// the authoritative claim prerequisites without treating status:* or kind:*
// tags as lifecycle data, and provides the SQL projection used by exact board
// counts and list filters.
package items

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// ErrSourceAuthorityUnavailable means prerequisite membership could not be
// established; callers must not infer a named source refusal or actionability.
var ErrSourceAuthorityUnavailable = errors.New("source authority unavailable")

func sourceAuthorityError(stage string, err error) error {
	return errors.Join(ErrSourceAuthorityUnavailable, fmt.Errorf("%s: %w", stage, err))
}

// sourceDecisionQueryError uses the error marker raised by the canonical
// source-only function in the original statement. Its exception handler
// cannot catch errors from the surrounding item scan or other UPDATE triggers.
// The exact code-and-message pair avoids treating another PZ001 user as this
// marker. A second read cannot prove whether a transient failure came from
// the source.
func sourceDecisionQueryError(stage string, queryErr error) error {
	var pgErr *pgconn.PgError
	if errors.As(queryErr, &pgErr) {
		if pgErr.Code == "PZ001" && pgErr.Message == "source authority unavailable" {
			return sourceAuthorityError(stage, queryErr)
		}
		if pgErr.Code == "PZ002" && pgErr.Message == "source transfer prerequisite unsatisfied" {
			// scanConflict carries this as ClaimConflict to the route's structured 409 writer.
			var missing []SourcePrerequisiteReason
			if err := json.Unmarshal([]byte(pgErr.Detail), &missing); err != nil || len(missing) == 0 {
				return fmt.Errorf("invalid locked source transfer decision: %w", queryErr)
			}
			return fmt.Errorf("%w: %w", ErrConflict, &ClaimConflict{
				Reason: ClaimConflictSourcePrerequisiteUnsatisfied, SourcePrerequisites: missing,
			})
		}
	}
	return fmt.Errorf("%s: %w", stage, queryErr)
}

// ActionabilityPolicyVersion identifies the server policy used to derive the
// executable-work projection. Clients must treat new versions as additive.
const ActionabilityPolicyVersion = "v2"

// ActionabilityReason is a stable machine-readable explanation for why an
// item is not executable. It deliberately does not encode lifecycle in tags.
type ActionabilityReason string

const (
	ReasonRubricReviewRequired          ActionabilityReason = "rubric_review_required"
	ReasonLifecycleNotReady             ActionabilityReason = "lifecycle_not_ready"
	ReasonMissingRepo                   ActionabilityReason = "missing_repo"
	ReasonNotAgentEligible              ActionabilityReason = "not_agent_eligible"
	ReasonQuarantined                   ActionabilityReason = "quarantined"
	ReasonBlockedDependency             ActionabilityReason = "blocked_dependency"
	ReasonDependsOnUnsatisfied          ActionabilityReason = "depends_on_unsatisfied"
	ReasonClaimRefusalCooldown          ActionabilityReason = "claim_refusal_cooldown"
	ReasonManualOnly                    ActionabilityReason = "manual_only"
	ReasonSeniorOnly                    ActionabilityReason = "senior_only"
	ReasonCriticalTier                  ActionabilityReason = "critical_tier"
	ReasonEpic                          ActionabilityReason = "epic"
	ReasonInitiative                    ActionabilityReason = "initiative_not_executable"
	ReasonControlPlane                  ActionabilityReason = "control_plane"
	ReasonEpicWIPCap                    ActionabilityReason = "epic_wip_cap"
	ReasonReviewPending                 ActionabilityReason = "review_pending"
	ReasonActionAfterNotReached         ActionabilityReason = "action_after_not_reached"
	ReasonSourcePrerequisiteUnsatisfied ActionabilityReason = "source_prerequisite_unsatisfied"
)

func ValidActionabilityReason(value string) bool {
	_, ok := actionabilityReasonSQL(value, "warp_items")
	return ok
}

func ValidBlockedReasonClass(value BlockedReasonClass) bool {
	switch value {
	case BlockedExternalDependency, BlockedMissingAccess, BlockedMissingInformation,
		BlockedReviewPending, BlockedPolicyException, BlockedTechnicalFailure, BlockedOther:
		return true
	default:
		return false
	}
}

// Actionability is the versioned, server-derived executable-work contract.
type Actionability struct {
	Actionable          bool                       `json:"actionable"`
	PolicyVersion       string                     `json:"policy_version"`
	Reasons             []ActionabilityReason      `json:"reasons"`
	SourcePrerequisites []SourcePrerequisiteReason `json:"source_prerequisites,omitempty"`
}

// SourcePrerequisiteReason identifies one named upstream part whose verified
// merge evidence is missing. EvidenceState is the provider's stable readback
// reason. An unreadable relation returns an error instead of this detail.
type SourcePrerequisiteReason struct {
	UpstreamItem  string `json:"upstream_item"`
	Part          string `json:"part"`
	EvidenceState string `json:"evidence_state"`
}

// BlockedReasonClass is the closed operational class for a blocked item.
type BlockedReasonClass string

const (
	BlockedExternalDependency BlockedReasonClass = "external_dependency"
	BlockedMissingAccess      BlockedReasonClass = "missing_access"
	BlockedMissingInformation BlockedReasonClass = "missing_information"
	BlockedReviewPending      BlockedReasonClass = "review_pending"
	BlockedPolicyException    BlockedReasonClass = "policy_exception"
	BlockedTechnicalFailure   BlockedReasonClass = "technical_failure"
	BlockedOther              BlockedReasonClass = "other"
)

// BlockedReasonDetail makes ownership and review cadence queryable while the
// legacy BlockedReason prose remains available to existing clients.
type BlockedReasonDetail struct {
	Class            BlockedReasonClass `json:"class"`
	ResponsibleOwner string             `json:"responsible_owner"`
	NextReviewAt     *time.Time         `json:"next_review_at,omitempty"`
}

// actionabilityFacts holds the relational checks that cannot be derived from
// one warp_items row alone. A zero value is conservative for dependency rows.
type actionabilityFacts struct {
	BlockedBySatisfied  bool
	DependsOnSatisfied  bool
	RefusalElapsed      bool
	ParentRubricState   RubricReviewState
	EpicWIPAvailable    bool
	SourcePrerequisites []SourcePrerequisiteReason
}

func hasExactTag(tags []string, want string) bool {
	for _, tag := range tags {
		if tag == want {
			return true
		}
	}
	return false
}

// deriveActionability is the Go-side mirror of actionableSQLPredicate.
// status and kind are read from typed columns; status:* and kind:* tags are
// intentionally ignored.
func deriveActionability(it Item, facts actionabilityFacts) Actionability {
	reasons := make([]ActionabilityReason, 0, 6)
	add := func(reason ActionabilityReason, when bool) {
		if when {
			reasons = append(reasons, reason)
		}
	}
	add(ReasonRubricReviewRequired, blocksRubricState(facts.ParentRubricState))
	add(ReasonLifecycleNotReady, it.Status != StatusReady)
	add(ReasonMissingRepo, it.Repo == nil || strings.TrimSpace(*it.Repo) == "")
	add(ReasonNotAgentEligible, !hasExactTag(it.Tags, "agent-eligible"))
	add(ReasonQuarantined, it.QuarantinedAt != nil)
	add(ReasonBlockedDependency, len(it.BlockedBy) > 0 && !facts.BlockedBySatisfied)
	add(ReasonDependsOnUnsatisfied, len(it.DependsOn) > 0 && !facts.DependsOnSatisfied)
	add(ReasonClaimRefusalCooldown, it.ClaimRefusal != nil && !facts.RefusalElapsed)
	add(ReasonManualOnly, hasExactTag(it.Tags, "manual-only"))
	add(ReasonSeniorOnly, hasExactTag(it.Tags, "needs-senior-agent"))
	add(ReasonCriticalTier, hasExactTag(it.Tags, "tier:critical"))
	add(ReasonEpic, it.Kind == KindEpic)
	add(ReasonInitiative, it.Kind == KindInitiative)
	add(ReasonControlPlane, hasExactTag(it.Tags, "control-plane"))
	add(ReasonEpicWIPCap, it.ParentID != nil && !facts.EpicWIPAvailable)
	add(ReasonReviewPending, it.BlockedReasonDetail != nil && it.BlockedReasonDetail.Class == BlockedReviewPending)
	add(ReasonActionAfterNotReached, it.ActionAfter != nil && it.ActionAfter.After(time.Now()))
	add(ReasonSourcePrerequisiteUnsatisfied, len(facts.SourcePrerequisites) > 0)
	return Actionability{Actionable: len(reasons) == 0, PolicyVersion: ActionabilityPolicyVersion, Reasons: reasons, SourcePrerequisites: facts.SourcePrerequisites}
}

// actionableSQLPredicate is the exact fleet-generic executable predicate used
// for filters and exact board counts. Reservations are intentionally omitted:
// reserved work is still executable by its named owner.
func actionableSQLPredicate(alias string) string {
	if alias == "" {
		alias = "warp_items"
	}
	return fmt.Sprintf(`(
		%s.status = 'ready'
		AND NULLIF(BTRIM(%s.repo), '') IS NOT NULL
		AND 'agent-eligible' = ANY(%s.tags)
		AND %s.quarantined_at IS NULL
		AND NOT (%s.tags && ARRAY['manual-only','needs-senior-agent','tier:critical','control-plane']::text[])
		AND %s.kind NOT IN ('epic','initiative')
		AND %s.blocked_reason_class IS DISTINCT FROM 'review_pending'
		AND (%s.action_after IS NULL OR %s.action_after <= now())
		AND (%s.blocked_by = '{}' OR NOT EXISTS (
			SELECT 1 FROM warp_items ab WHERE ab.id = ANY(%s.blocked_by) AND ab.status != 'done'))
		AND (%s.depends_on = '{}' OR NOT %s)
		AND %s
		AND %s
		AND NOT %s
		AND %s IN ('','approved')
	)`, alias, alias, alias, alias, alias, alias, alias, alias, alias, alias, alias, alias,
		dependsOnUnsatisfiedExistsForAlias(alias), refusalPredicateForAlias(alias), epicWIPCapClauseForAlias(alias), unsatisfiedSourcePrerequisiteExistsForAlias(alias), rubricGateSQL(alias))
}

func actionabilityReasonSQL(reason, alias string) (string, bool) {
	switch ActionabilityReason(reason) {
	case ReasonRubricReviewRequired:
		return "(" + rubricGateSQL(alias) + " IN ('pending','rejected'))", true
	case ReasonLifecycleNotReady:
		return alias + ".status != 'ready'", true
	case ReasonMissingRepo:
		return "NULLIF(BTRIM(" + alias + ".repo), '') IS NULL", true
	case ReasonNotAgentEligible:
		return "NOT ('agent-eligible' = ANY(" + alias + ".tags))", true
	case ReasonQuarantined:
		return alias + ".quarantined_at IS NOT NULL", true
	case ReasonBlockedDependency:
		return fmt.Sprintf(`(%s.blocked_by <> '{}' AND EXISTS (SELECT 1 FROM warp_items rb WHERE rb.id = ANY(%s.blocked_by) AND rb.status != 'done'))`, alias, alias), true
	case ReasonDependsOnUnsatisfied:
		return dependsOnUnsatisfiedExistsForAlias(alias), true
	case ReasonClaimRefusalCooldown:
		return "NOT " + refusalPredicateForAlias(alias), true
	case ReasonManualOnly:
		return "'manual-only' = ANY(" + alias + ".tags)", true
	case ReasonSeniorOnly:
		return "'needs-senior-agent' = ANY(" + alias + ".tags)", true
	case ReasonCriticalTier:
		return "'tier:critical' = ANY(" + alias + ".tags)", true
	case ReasonEpic:
		return alias + ".kind = 'epic'", true
	case ReasonInitiative:
		return alias + ".kind = 'initiative'", true
	case ReasonControlPlane:
		return "'control-plane' = ANY(" + alias + ".tags)", true
	case ReasonEpicWIPCap:
		return "NOT " + epicWIPCapClauseForAlias(alias), true
	case ReasonReviewPending:
		return alias + ".blocked_reason_class = 'review_pending'", true
	case ReasonActionAfterNotReached:
		return alias + ".action_after > now()", true
	case ReasonSourcePrerequisiteUnsatisfied:
		return unsatisfiedSourcePrerequisiteExistsForAlias(alias), true
	default:
		return "", false
	}
}

func unsatisfiedSourcePrerequisiteExistsForAlias(alias string) string {
	return fmt.Sprintf("warp_unsatisfied_source_prerequisite(%s.id)", alias)
}

// CheckSourcePrerequisites reads the provider's persisted evidence state and
// refuses a claim when any active named part lacks a verified merge bundle.
// A read error is returned, never interpreted as an empty prerequisite set.
func (s *Store) CheckSourcePrerequisites(ctx context.Context, id string) error {
	return checkSourcePrerequisites(ctx, s.Pool, id)
}

// sourcePrerequisiteQuerier lets a claim check use the same evaluator either
// outside a transaction or after the item row has been locked inside one.
type sourcePrerequisiteQuerier interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
}

func checkSourcePrerequisites(ctx context.Context, q sourcePrerequisiteQuerier, id string) error {
	rows, err := q.Query(ctx, `SELECT upstream_item,part,evidence_state
		FROM jsonb_to_recordset(warp_unmet_source_parts($1::uuid))
		AS unmet(upstream_item text,part text,evidence_state text)
		ORDER BY upstream_item,part,evidence_state`, id)
	if err != nil {
		return sourceAuthorityError("read source prerequisites", err)
	}
	defer rows.Close()
	var missing []SourcePrerequisiteReason
	for rows.Next() {
		var detail SourcePrerequisiteReason
		if err := rows.Scan(&detail.UpstreamItem, &detail.Part, &detail.EvidenceState); err != nil {
			return sourceAuthorityError("scan source prerequisite", err)
		}
		missing = append(missing, detail)
	}
	if err := rows.Err(); err != nil {
		// Function errors can arrive during row iteration; keep that phase
		// label distinct from failures to open the query.
		return sourceAuthorityError("iterate source prerequisites", err)
	}
	if len(missing) == 0 {
		return nil
	}
	return fmt.Errorf("%w: %w", ErrConflict, &ClaimConflict{
		Reason: ClaimConflictSourcePrerequisiteUnsatisfied, SourcePrerequisites: missing,
	})
}

func dependsOnUnsatisfiedExistsForAlias(alias string) string {
	return fmt.Sprintf(`EXISTS (
		SELECT 1 FROM unnest(%s.depends_on) AS dep_id
		LEFT JOIN warp_items ad ON ad.id = dep_id AND ad.deleted_at IS NULL
		WHERE ad.id IS NULL
		 OR (ad.kind = '%s' AND (ad.health_last_passed_at IS NULL OR ad.health_last_passed_at < now() - (interval '1 second' * %d)))
		 OR (ad.kind IS DISTINCT FROM '%s' AND ad.status <> '%s'))`, alias, KindPipeline, int(PipelineHealthMaxAge.Seconds()), KindPipeline, StatusDone)
}

func refusalPredicateForAlias(alias string) string {
	return fmt.Sprintf(`(%s.claim_refusal IS NULL OR %s.claim_refusal_at < now() - (CASE
		WHEN COALESCE(%s.claim_refusal_count, 0) <= 1 THEN interval '1 hour'
		WHEN %s.claim_refusal_count = 2 THEN interval '4 hours'
		ELSE interval '24 hours' END))`, alias, alias, alias, alias)
}

func epicWIPCapClauseForAlias(alias string) string {
	return fmt.Sprintf(`NOT EXISTS (
		SELECT 1 FROM warp_items ap
		WHERE ap.id = %s.parent_id
		  AND ap.max_concurrent_children IS NOT NULL
		  AND (SELECT COUNT(*) FROM warp_items ac
		       WHERE ac.parent_id = ap.id AND ac.status = 'in_progress' AND ac.deleted_at IS NULL) >= ap.max_concurrent_children
	)`, alias)
}

// hydrateActionability reads only the returned page's IDs and attaches the
// policy result to each item. An empty page needs no source read.
func (s *Store) hydrateActionability(ctx context.Context, rows []Item) error {
	return hydrateActionabilityRead(ctx, s.Pool, rows)
}

func hydrateActionabilityRead(ctx context.Context, reader actionabilityReader, rows []Item) error {
	if len(rows) == 0 {
		return nil
	}
	ids := make([]string, 0, len(rows))
	for i := range rows {
		ids = append(ids, rows[i].ID)
	}
	factsByID := make(map[string]actionabilityFacts, len(rows))
	detailsByID := make(map[string]*BlockedReasonDetail, len(rows))
	qrows, err := reader.Query(ctx, fmt.Sprintf(`
		SELECT wi.id::text,
		       (wi.blocked_by = '{}' OR NOT EXISTS (SELECT 1 FROM warp_items b WHERE b.id = ANY(wi.blocked_by) AND b.status != 'done')),
		       (wi.depends_on = '{}' OR NOT %s),
		       %s,
		       %s,
		       wi.blocked_reason_class,
		       wi.blocked_responsible_owner,
		       wi.blocked_review_at,
		       CASE WHEN wi.status='ready' THEN %s ELSE '' END
		FROM warp_items wi WHERE wi.id = ANY($1::uuid[])`,
		dependsOnUnsatisfiedExistsForAlias("wi"), refusalPredicateForAlias("wi"), epicWIPCapClauseForAlias("wi"), rubricReviewStateSQL("wi")), ids)
	if err != nil {
		return fmt.Errorf("hydrate actionability: %w", err)
	}
	defer qrows.Close()
	for qrows.Next() {
		var id string
		var facts actionabilityFacts
		var class, owner *string
		var reviewAt *time.Time
		if err := qrows.Scan(&id, &facts.BlockedBySatisfied, &facts.DependsOnSatisfied, &facts.RefusalElapsed, &facts.EpicWIPAvailable, &class, &owner, &reviewAt, &facts.ParentRubricState); err != nil {
			return fmt.Errorf("scan actionability: %w", err)
		}
		if facts.ParentRubricState == "unavailable" {
			return ErrRubricAuthorityUnavailable
		}
		factsByID[id] = facts
		if class != nil && owner != nil {
			detailsByID[id] = &BlockedReasonDetail{Class: BlockedReasonClass(*class), ResponsibleOwner: *owner, NextReviewAt: reviewAt}
		}
	}
	if err := qrows.Err(); err != nil {
		return fmt.Errorf("iterate actionability: %w", err)
	}
	sourceByID := make(map[string][]SourcePrerequisiteReason)
	sourceRows, err := reader.Query(ctx, `SELECT selected.id::text,unmet.upstream_item,unmet.part,unmet.evidence_state
		FROM unnest($1::uuid[]) AS selected(id)
		CROSS JOIN LATERAL jsonb_to_recordset(warp_unmet_source_parts(selected.id))
		AS unmet(upstream_item text,part text,evidence_state text)
		ORDER BY selected.id,unmet.upstream_item,unmet.part,unmet.evidence_state`, ids)
	if err != nil {
		// Every item on this page needs an authoritative source decision.
		// A failed lateral evaluation invalidates the whole page; return no
		// partial rows or misleading actionable candidates.
		return sourceAuthorityError("hydrate source prerequisites", err)
	}
	defer sourceRows.Close()
	for sourceRows.Next() {
		var id string
		var detail SourcePrerequisiteReason
		if err := sourceRows.Scan(&id, &detail.UpstreamItem, &detail.Part, &detail.EvidenceState); err != nil {
			return sourceAuthorityError("scan source prerequisite", err)
		}
		sourceByID[id] = append(sourceByID[id], detail)
	}
	if err := sourceRows.Err(); err != nil {
		return sourceAuthorityError("iterate source prerequisites", err)
	}
	for i := range rows {
		facts, ok := factsByID[rows[i].ID]
		if !ok {
			facts = actionabilityFacts{BlockedBySatisfied: len(rows[i].BlockedBy) == 0, DependsOnSatisfied: len(rows[i].DependsOn) == 0, RefusalElapsed: rows[i].ClaimRefusal == nil, EpicWIPAvailable: rows[i].ParentID == nil}
		}
		rows[i].BlockedReasonDetail = detailsByID[rows[i].ID]
		facts.SourcePrerequisites = sourceByID[rows[i].ID]
		rows[i].Actionability = deriveActionability(rows[i], facts)
	}
	return nil
}
