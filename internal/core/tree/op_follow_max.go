package tree

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/pfisterer/cloud-self-service-golib/loop"
	"github.com/pfisterer/openstack-management-api/internal/common"
	"github.com/pfisterer/openstack-management-api/internal/core/model"
	"github.com/pfisterer/openstack-management-api/internal/core/nodestore"
)

// The hook "always the maximum" (Node.FollowAutoApproveMax, decided 08.12.2026): a project with it holds, from every budget whose auto-approve policy has a per-person limit and names its owner as eligible, one allocation with the person's limit of each consumption resource there. It follows on every budget change and periodically, because who is eligible comes from the role provider: a budget that appears gets an allocation, one that grants the owner nothing any more gets its consumption back, a changed limit is followed up and down. Everything only as auto-approved: what the policy would not grant at once is left as it is. Resources accounted by allocation, availabilities and rates are never touched. Changing the amounts by hand takes the hook off (dropFollowMax).

// followMaxActor is who the hook's changes are attributed to.
const followMaxActor = "system:follow-max"

// followMaxReason is the history note of a change the hook made.
const followMaxReason = "Haken „immer das Maximum“: folgt der Grenze je Person des Budgets"

// FollowMaxResult counts what one pass of the hook did.
type FollowMaxResult struct {
	Projects int
	Changed  int
	Failed   int
}

// SyncFollowMax runs the hook over every running project that has it. A project that fails (its owner's tokens cannot be read) is counted and left for the next pass; the others go on.
func (s *Service) SyncFollowMax(ctx context.Context) (FollowMaxResult, error) {
	var res FollowMaxResult
	if len(s.consumptionIDs()) == 0 {
		return res, nil
	}
	projects, err := s.store.ListNodes(ctx, nodestore.NodeQuery{Kinds: []string{model.KindProject}, Statuses: []string{model.StatusApproved}}, 0, 0)
	if err != nil {
		return res, fmt.Errorf("load projects: %w", err)
	}
	for _, p := range projects {
		if !p.FollowAutoApproveMax {
			continue
		}
		res.Projects++
		s.approvalMu.Lock()
		changed, err := s.followMaxProject(ctx, p.ID)
		s.approvalMu.Unlock()
		if err != nil {
			res.Failed++
			s.log.Warnw("hook always the maximum failed", "project", p.ID, "error", err)
			continue
		}
		if changed {
			res.Changed++
		}
	}
	return res, nil
}

// RunFollowMaxLoop runs SyncFollowMax every interval (an hour when not positive) and right after a budget changed, until ctx ends, the first time a minute after the start.
func (s *Service) RunFollowMaxLoop(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = time.Hour
	}
	loop.Run(ctx, loop.Schedule{Interval: interval, First: time.Minute, Nudges: []<-chan struct{}{s.budgetChanges}}, func(ctx context.Context) error {
		res, err := s.SyncFollowMax(ctx)
		if err != nil {
			return err
		}
		if res.Changed > 0 || res.Failed > 0 {
			s.log.Infow("hook always the maximum", "projects", res.Projects, "changed", res.Changed, "failed", res.Failed)
		}
		return nil
	}, loop.Options{Name: "follow-max", Log: s.log, DrainBeforeFirst: true})
}

// signalBudgetChange nudges the hook's loop: a budget was written. Non-blocking with room for one, as signalChange.
func (s *Service) signalBudgetChange() {
	select {
	case s.budgetChanges <- struct{}{}:
	default:
	}
}

// followBudgets are the budgets the hook takes from for a person: approved, with an auto-approve policy with a per-person limit, naming one of the person's tokens as eligible requester; ordered by ID.
func (s *Service) followBudgets(ctx context.Context, tokens common.TokenList) ([]model.Node, error) {
	eligible, err := s.store.ListNodes(ctx, nodestore.NodeQuery{Kinds: []string{model.KindBudget}, Statuses: []string{model.StatusApproved}, EligibleAny: tokens}, 0, 0)
	if err != nil {
		return nil, fmt.Errorf("load eligible budgets: %w", err)
	}
	var out []model.Node
	for _, b := range eligible {
		if b.AutoApprove != nil && !b.AutoApprove.IsPool() && b.ID != model.UnassignedNodeID {
			out = append(out, b)
		}
	}
	slices.SortFunc(out, func(a, b model.Node) int {
		switch {
		case a.ID < b.ID:
			return -1
		case a.ID > b.ID:
			return 1
		}
		return 0
	})
	return out, nil
}

// followTarget is what the hook holds of budget b for owner in an allocation that holds held now (nil for a new one): per consumption resource the person's limit in b's policy — where that is unlimited, the least limit along the chain —, less what the person holds of it in their other allocations under b (the per-person limit counts over all of them), and never more than a budget up the chain has. Resources the policy gives nothing of are absent; so is one no budget bounds at all (nothing to follow).
func (s *Service) followTarget(ctx context.Context, b model.Node, chain []model.Node, owner string, held common.ProjectQuota) (common.ProjectQuota, error) {
	used, err := s.ownerActiveUsage(ctx, b.ID, owner)
	if err != nil {
		return nil, err
	}
	out := common.ProjectQuota{}
	for _, id := range s.consumptionIDs() {
		want := b.AutoApprove.PerRequesterLimit[id]
		if want == 0 {
			continue
		}
		bound := common.UnlimitedQuota
		for _, a := range chain {
			if a.InheritsLimit || a.Limit[id] == common.UnlimitedQuota {
				continue
			}
			if bound == common.UnlimitedQuota || a.Limit[id] < bound {
				bound = a.Limit[id]
			}
		}
		if want == common.UnlimitedQuota || (bound != common.UnlimitedQuota && bound < want) {
			want = bound
		}
		if want == common.UnlimitedQuota {
			continue
		}
		if v := want - max(used[id]-held[id], 0); v > 0 {
			out[id] = v
		}
	}
	return out, nil
}

// followMaxProject runs the hook on one project and reports whether it changed anything. Callers hold approvalMu.
func (s *Service) followMaxProject(ctx context.Context, projectID string) (bool, error) {
	project, err := s.loadNode(ctx, projectID)
	if err != nil {
		return false, err
	}
	if !project.FollowAutoApproveMax || project.Status != model.StatusApproved || len(s.consumptionIDs()) == 0 {
		return false, nil
	}
	email := project.OwnerEmail()
	if email == "" {
		return false, nil
	}
	tokens, err := s.ownerTokens.get(ctx, s.roles, email)
	if err != nil {
		return false, fmt.Errorf("tokens of the owner: %w", err)
	}
	budgets, err := s.followBudgets(ctx, tokens)
	if err != nil {
		return false, err
	}
	allocs, err := s.allocationsOf(ctx, project.ID)
	if err != nil {
		return false, err
	}
	live := map[string]model.Node{}
	for _, a := range allocs[project.ID] {
		if slices.Contains(liveAllocationStatuses, a.Status) {
			live[derefParent(a.ParentID)] = a
		}
	}
	actor := model.Actor{Email: followMaxActor, Via: model.ChannelSystem}
	changed := false
	kept := map[string]bool{}
	for _, b := range budgets {
		chain, err := s.nodeChain(ctx, b.ID)
		if err != nil {
			return changed, err
		}
		cur, has := live[b.ID]
		var held common.ProjectQuota
		if has {
			held = cur.Limit
		}
		target, err := s.followTarget(ctx, b, chain, project.Owner, held)
		if err != nil {
			return changed, err
		}
		if len(target) == 0 {
			continue
		}
		kept[b.ID] = true
		if has {
			did, err := s.followAllocation(ctx, b, cur, target, actor)
			if err != nil {
				return changed, err
			}
			changed = changed || did
			continue
		}
		did, err := s.followNewAllocation(ctx, *project, b, chain, target, actor)
		if err != nil {
			return changed, err
		}
		changed = changed || did
	}
	// A budget that grants the owner nothing any more: what the hook holds of it is given back; an allocation left with nothing ends.
	for budgetID, a := range live {
		if kept[budgetID] || !slices.Contains(a.Flags, model.FlagFollowMax) || a.Status != model.StatusApproved {
			continue
		}
		did, err := s.followAllocation(ctx, model.Node{}, a, common.ProjectQuota{}, actor)
		if err != nil {
			return changed, err
		}
		changed = changed || did
	}
	if changed {
		if _, err := s.refreshProject(ctx, project.ID, actor); err != nil {
			return changed, err
		}
	}
	return changed, nil
}

// followAllocation sets the consumption resources of an allocation the hook keeps to target (a resource absent from it to 0), the rest as it is, and marks it as kept. A growth the policy of budget would not grant at once is left alone; giving back always goes. An allocation left with nothing ends. Reports whether it wrote anything.
func (s *Service) followAllocation(ctx context.Context, budget model.Node, cur model.Node, target common.ProjectQuota, actor model.Actor) (bool, error) {
	if cur.Status != model.StatusApproved {
		// A change waits for a manager, or the request itself does: theirs to decide, not the hook's.
		return false, nil
	}
	next := maps.Clone(cur.Limit)
	if next == nil {
		next = common.ProjectQuota{}
	}
	for _, id := range s.consumptionIDs() {
		if v := target[id]; v > 0 {
			next[id] = v
		} else if _, named := next[id]; named {
			next[id] = 0
		}
	}
	flagged := slices.Contains(cur.Flags, model.FlagFollowMax)
	if nodestore.QuotaEqual(next, cur.Limit) {
		if flagged {
			return false, nil
		}
		return s.markFollowed(ctx, cur.ID)
	}
	if !s.limitShrinks(cur.Limit, next) {
		ok, err := s.autoApprovable(ctx, &budget, cur.Owner, next, cur.Limit)
		if err != nil || !ok {
			return false, err
		}
	}
	if allZero(next) {
		if err := s.setAllocationStatus(ctx, cur.ID, model.StatusEnded, "allocation_ended", actor, "Haken „immer das Maximum“: das Budget gibt der Person nichts mehr"); err != nil {
			return false, err
		}
		return true, nil
	}
	if _, err := s.store.UpdateNode(ctx, cur.ID, func(n *model.Node) error {
		if n.Status != model.StatusApproved || !nodestore.QuotaEqual(n.Limit, cur.Limit) {
			return nodestore.ErrSkipUpdate
		}
		entry := model.NewHistoryEntry("change_requested", actor, model.StatusChangePending)
		entry.StatusFrom = new(model.StatusApproved)
		entry.LimitFrom = new(maps.Clone(n.Limit))
		entry.LimitTo = new(maps.Clone(next))
		entry.Reason = new(followMaxReason)
		n.Limit = next
		if !slices.Contains(n.Flags, model.FlagFollowMax) {
			n.Flags = append(slices.Clone(n.Flags), model.FlagFollowMax)
		}
		n.History = append(slices.Clone(n.History), entry, autoApprovedEntry(actor, model.StatusChangePending, followMaxReason))
		return nil
	}); err != nil {
		return false, err
	}
	return true, nil
}

// markFollowed marks an allocation as kept by the hook, so it is given back once its budget grants the owner nothing any more.
func (s *Service) markFollowed(ctx context.Context, id string) (bool, error) {
	return s.store.UpdateNode(ctx, id, func(n *model.Node) error {
		if slices.Contains(n.Flags, model.FlagFollowMax) {
			return nodestore.ErrSkipUpdate
		}
		n.Flags = append(slices.Clone(n.Flags), model.FlagFollowMax)
		return nil
	})
}

// followNewAllocation adds an allocation of target from budget, where its policy grants it at once and everything a person's own request would have to pass holds (the number of projects per person, an end the budget covers, the availabilities). Otherwise nothing happens: the hook never asks anybody. Reports whether it added one.
func (s *Service) followNewAllocation(ctx context.Context, project model.Node, budget model.Node, chain []model.Node, target common.ProjectQuota, actor model.Actor) (bool, error) {
	ok, err := s.autoApprovable(ctx, &budget, project.Owner, target, nil)
	if err != nil || !ok {
		return false, err
	}
	if s.checkProjectsPerOwner(ctx, &budget, project.OwnerEmail()) != nil {
		return false, nil
	}
	end, err := s.coverProjectEnd(project, budget, chain, nil)
	if err != nil {
		return false, nil
	}
	if s.checkLeafLimit(ctx, model.Node{ProjectID: project.ID}, chain, target, nil, false) != nil {
		return false, nil
	}
	a, err := s.placeAllocation(ctx, project, budget, chain, target, end, followMaxReason, false, false, actor, followMaxActor)
	if err != nil {
		return false, err
	}
	if a.Status != model.StatusApproved {
		// Cannot happen after autoApprovable under the lock; never leave a request behind the person did not make.
		_ = s.store.DeleteNodes(ctx, []string{a.ID})
		return false, nil
	}
	if _, err := s.markFollowed(ctx, a.ID); err != nil {
		return false, err
	}
	entry := model.NewHistoryEntry("allocation_added", actor, project.Status)
	entry.AllocationFrom = &budget.ID
	entry.LimitTo = new(maps.Clone(a.Limit))
	entry.Reason = new(followMaxReason)
	if _, err := s.store.UpdateNode(ctx, project.ID, func(n *model.Node) error {
		n.History = append(slices.Clone(n.History), entry)
		return nil
	}); err != nil {
		return false, err
	}
	return true, nil
}

// dropFollowMax takes the hook off a project: its amounts were changed by hand. Callers hold approvalMu.
func (s *Service) dropFollowMax(ctx context.Context, projectID string, actor model.Actor) error {
	_, err := s.store.UpdateNode(ctx, projectID, func(n *model.Node) error {
		if !n.FollowAutoApproveMax {
			return nodestore.ErrSkipUpdate
		}
		n.FollowAutoApproveMax = false
		entry := model.NewHistoryEntry("updated", actor, n.Status)
		entry.Reason = new("Haken „immer das Maximum“ aufgehoben: Mengen von Hand geändert")
		n.History = append(slices.Clone(n.History), entry)
		return nil
	})
	return err
}

// dropFollowMaxOn is dropFollowMax for a change of an allocation that sets its limit.
func (s *Service) dropFollowMaxOn(ctx context.Context, project *model.Node, req ChangeNodeRequest, actor model.Actor) error {
	if project == nil || req.Limit == nil || !project.FollowAutoApproveMax {
		return nil
	}
	return s.dropFollowMax(ctx, project.ID, actor)
}
