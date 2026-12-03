package tree

import (
	"context"
	"fmt"

	"github.com/pfisterer/openstack-management-api/internal/common"
	"github.com/pfisterer/openstack-management-api/internal/core/model"
)

// validateAutoApprove checks the per-requester limit of an auto-approve policy.
// An empty limit is valid: it is the pool flavour, bounded by the budget alone.
func (s *Service) validateAutoApprove(a *model.AutoApprove) error {
	if a == nil || a.IsPool() {
		return nil
	}
	return s.validateRequesterLimit(a.PerRequesterLimit)
}

// validateSubBudgetRequests refuses a budget whose auto-approve policy has a per-requester limit while it accepts sub-budget requests (allowSubBudgetRequests nil means it does): a sub-budget has no owner whose share it could count against. Managers still create sub-budgets under such a budget directly.
func validateSubBudgetRequests(a *model.AutoApprove, allowSubBudgetRequests *bool) error {
	if a == nil || a.IsPool() || (allowSubBudgetRequests != nil && !*allowSubBudgetRequests) {
		return nil
	}
	return invalid("Ein Budget mit persönlichen Grenzen der automatischen Genehmigung kann keine Teilbudget-Anfragen annehmen: allow_sub_budget_requests auf false setzen.", "A budget with personal limits of automatic approval cannot accept sub-budget requests: set allow_sub_budget_requests to false.")
}

// autoApprovable reports whether budget's auto-approve policy grants a leaf of
// owner going from subtractLimit (what it holds now; nil for a new leaf) to
// addLimit: within the per-requester limit, if the policy has one (counts
// summed over the person's projects, rates per project), and within the
// capacity of every budget up the chain.
func (s *Service) autoApprovable(ctx context.Context, budget *model.Node, owner string, addLimit, subtractLimit common.ProjectQuota) (bool, error) {
	if budget == nil || budget.AutoApprove == nil || budget.Status != model.StatusApproved {
		return false, nil
	}
	if !budget.AutoApprove.IsPool() {
		usage, err := s.ownerActiveUsage(ctx, budget.ID, owner)
		if err != nil {
			return false, fmt.Errorf("compute per-requester usage: %w", err)
		}
		deduct(usage, subtractLimit, s.countIDs())
		need, err := quotaAddChecked(usage, addLimit, s.countIDs())
		if err != nil {
			return false, nil
		}
		if _, short := shortfall(need, budget.AutoApprove.PerRequesterLimit, s.countIDs()); short {
			return false, nil
		}
		// A rate is a person's limit per project, not a share summed over their projects.
		if _, short := shortfall(addLimit, budget.AutoApprove.PerRequesterLimit, s.rateIDs()); short {
			return false, nil
		}
	}
	ancestors, err := s.nodeChain(ctx, budget.ID)
	if err != nil {
		return false, err
	}
	return s.checkCapacity(ctx, ancestors, addLimit, subtractLimit) == nil, nil
}

// autoApproveReason is the history note of a grant made by budget's policy.
func autoApproveReason(budget *model.Node) string {
	if budget.AutoApprove.IsPool() {
		return "Automatisch genehmigt (im Budget ist Platz)"
	}
	return "Automatisch genehmigt (innerhalb der Grenze pro Person)"
}

// autoApprovedEntry records an approval nobody had to give.
func autoApprovedEntry(actor model.Actor, statusFrom, reason string) model.HistoryEntry {
	entry := model.NewHistoryEntry("approved", model.Actor{Email: "system:auto-approval", Via: actor.Channel()}, model.StatusApproved)
	entry.StatusFrom = new(statusFrom)
	entry.Reason = new(reason)
	return entry
}
