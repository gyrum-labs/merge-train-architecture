// open_pr_park.go — warp#18201. Store surface for parking a released
// ticket whose PR is still open: candidate pairing by the fleet PR title
// convention `[ID:warp#N]`, the guarded ready ⇄ awaiting_merge
// transitions driven by internal/openprpark (see its README for why),
// and the status precondition that lets an explicit claim resume a
// parked ticket (warp#18294).

package items

import (
	"context"
	"fmt"
)

// claimByIDStatusClause is the status precondition of the explicit
// claim-by-ID UPDATEs (claimUpdateSQL, claimUpdateWithSilenceSQL). It
// admits `ready`, and an `awaiting_merge` row that nobody holds, which
// only ParkAwaitingMerge produces. Claiming a parked row resumes it, so
// the author of a PR that left the merge train can take the ticket back
// and push rework (warp#18294). An awaiting_merge row that keeps its
// claimer (the warp#1162 approval flip) stays refused. claim-next and the
// claimable listing keep `status = 'ready'`, so parking still hides the
// ticket from automatic pickup. Neither limb matches in_progress, so the
// loser of a claim race re-reads the winner's row and updates nothing.
const claimByIDStatusClause = "(status='ready' OR (status='awaiting_merge' AND claimed_by IS NULL))"

// OpenPRParkCandidate pairs a ready or awaiting_merge ticket with every
// PR whose title cites it, newest first with ties by repository then
// number, the same order CitingPRs uses.
type OpenPRParkCandidate struct {
	ItemID  string
	Number  int
	Status  Status
	Claimed bool
	PRs     []CitingPR
}

// openPRParkCandidatesSQL pairs each ready or awaiting_merge ticket with
// the PRs citing it, in citingPROrder. The ticket number is compared as text
// with the title's cited digits: casting those digits to int failed every
// pass once a title cited a number past int4 (warp#20970).
const openPRParkCandidatesSQL = `
	SELECT i.id::text, i.number, i.status, i.claimed_by IS NOT NULL, ` + citingPRColumns + `
	FROM github_pr_states AS p
	JOIN warp_items AS i ON i.number::text = ` + citedTicketSQL + `
	WHERE i.deleted_at IS NULL
	  AND i.source = 'warp'
	  AND i.status IN ('ready', 'awaiting_merge')
	ORDER BY i.number, ` + citingPROrder

// OpenPRParkCandidates lists every ready or awaiting_merge ticket that at
// least one PR title cites, with those PRs.
func (s *Store) OpenPRParkCandidates(ctx context.Context) ([]OpenPRParkCandidate, error) {
	rows, err := s.Pool.Query(ctx, openPRParkCandidatesSQL)
	if err != nil {
		return nil, fmt.Errorf("open-pr park candidates: %w", err)
	}
	defer rows.Close()
	var out []OpenPRParkCandidate
	for rows.Next() {
		var c OpenPRParkCandidate
		var pr CitingPR
		dest := append([]any{&c.ItemID, &c.Number, &c.Status, &c.Claimed}, citingPRDest(&pr)...)
		if err := rows.Scan(dest...); err != nil {
			return nil, fmt.Errorf("open-pr park candidates: scan: %w", err)
		}
		if n := len(out); n > 0 && out[n-1].ItemID == c.ItemID {
			out[n-1].PRs = append(out[n-1].PRs, pr)
			continue
		}
		c.PRs = []CitingPR{pr}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("open-pr park candidates: rows: %w", err)
	}
	return out, nil
}

// ParkAwaitingMerge moves an unclaimed ready ticket to awaiting_merge and
// stamps prURL when pr_url is empty. Returns ErrConflict when the row is
// no longer unclaimed and ready (a claim or transition won the race).
func (s *Store) ParkAwaitingMerge(ctx context.Context, id, prURL string) (Item, error) {
	row := s.Pool.QueryRow(ctx, `
		UPDATE warp_items
		SET status = 'awaiting_merge',
		    pr_url = COALESCE(NULLIF(pr_url, ''), $2),
		    updated_at = now()
		WHERE id = $1::uuid AND deleted_at IS NULL
		  AND status = 'ready' AND claimed_by IS NULL
		RETURNING `+selectColumns, id, prURL)
	return scanConflict(row)
}

// UnparkToReady returns an unclaimed awaiting_merge ticket to ready. A
// claimed awaiting_merge row (flipped by the approval webhook with its
// claimer kept) is not the reconciler's to move and yields ErrConflict.
func (s *Store) UnparkToReady(ctx context.Context, id string) (Item, error) {
	row := s.Pool.QueryRow(ctx, `
		UPDATE warp_items
		SET status = 'ready', updated_at = now()
		WHERE id = $1::uuid AND deleted_at IS NULL
		  AND status = 'awaiting_merge' AND claimed_by IS NULL
		RETURNING `+selectColumns, id)
	return scanConflict(row)
}
