package tree

import (
	"context"
	"fmt"
	"slices"

	"github.com/pfisterer/openstack-management-api/internal/common"
	"github.com/pfisterer/openstack-management-api/internal/core/model"
	"github.com/pfisterer/openstack-management-api/internal/core/nodestore"
)

// Consumption resources (common.AccountingConsumption, decided 08.12.2026): a budget's limit bounds what the projects below it consume together in the window, on every level. Grants are not summed against it (checkCapacity); instead the provider is told, for every project below a budget whose consumption reached its limit, to allow nothing beyond what the project consumed already (BlockedConsumption), until the window moves on and the consumption falls below the limit again. What a project consumed is its provider's in_use (for llm-mtokens what the AI service reports of the pool's window); a project paid by several budgets is split among them in proportion to their part of its limit (rollUpInUse, as the usage of a budget is).

// loadWholeTree loads the subtree of the root: every budget, the charged allocations and their projects, with the budgets themselves.
func (s *Service) loadWholeTree(ctx context.Context) (subtree, map[string]model.Node, error) {
	root, err := s.store.GetNode(ctx, model.RootNodeID)
	if err != nil {
		return subtree{}, nil, fmt.Errorf("load root: %w", err)
	}
	if root == nil {
		return subtree{}, map[string]model.Node{}, nil
	}
	st, err := s.loadSubtree(ctx, []model.Node{*root})
	if err != nil {
		return subtree{}, nil, err
	}
	ids := make([]string, 0, len(st.parentMap))
	for id := range st.parentMap {
		ids = append(ids, id)
	}
	list, err := s.store.ListNodes(ctx, nodestore.NodeQuery{IDs: ids, Kinds: []string{model.KindBudget}}, 0, 0)
	if err != nil {
		return subtree{}, nil, fmt.Errorf("load budgets: %w", err)
	}
	budgets := make(map[string]model.Node, len(list))
	for _, b := range list {
		budgets[b.ID] = b
	}
	return st, budgets, nil
}

// exhausted is, per budget with a limit of its own, the consumption resources whose consumption below it reached its limit in the window. A budget that inherits its limit is left out: the budget whose limit applies is above it and counts the same projects. An unlimited budget is never exhausted.
func (s *Service) exhausted(budgets map[string]model.Node, inUse map[string]common.ProjectQuota) map[string][]string {
	out := map[string][]string{}
	for _, id := range s.consumptionIDs() {
		for bid, b := range budgets {
			if b.InheritsLimit {
				continue
			}
			limit := b.Limit[id]
			if limit == common.UnlimitedQuota {
				continue
			}
			if inUse[bid][id] >= limit {
				out[bid] = append(out[bid], id)
			}
		}
	}
	return out
}

// BlockedConsumption is, per project, the consumption resources it may consume no more of in the current window: one of its paying allocations holds the resource and a budget above that allocation, on any level, consumed its limit. The provider then allows the project only what it consumed already (decided 08.12.2026: the whole project, not the part of the other budgets — a budget's share of the project's consumption follows its part of the limit, so a project going on with another budget's part would go on consuming from the exhausted one too). Projects without any are absent.
func (s *Service) BlockedConsumption(ctx context.Context) (map[string][]string, error) {
	if len(s.consumptionIDs()) == 0 {
		return map[string][]string{}, nil
	}
	st, budgets, err := s.loadWholeTree(ctx)
	if err != nil {
		return nil, err
	}
	return s.blockedIn(st, budgets), nil
}

// blockedIn is BlockedConsumption on a loaded tree.
func (s *Service) blockedIn(st subtree, budgets map[string]model.Node) map[string][]string {
	out := map[string][]string{}
	ex := s.exhausted(budgets, st.inUse())
	if len(ex) == 0 {
		return out
	}
	for _, leaf := range st.leaves {
		if leaf.ParentID == nil || !isPaying(leaf) {
			continue
		}
		seen := map[string]bool{}
		for current := *leaf.ParentID; !seen[current]; {
			seen[current] = true
			for _, id := range ex[current] {
				if leaf.Limit[id] > 0 && !slices.Contains(out[leaf.ProjectID], id) {
					out[leaf.ProjectID] = append(out[leaf.ProjectID], id)
				}
			}
			parent, tracked := st.parentMap[current]
			if !tracked || parent == nil {
				break
			}
			current = *parent
		}
	}
	for id := range out {
		slices.Sort(out[id])
	}
	return out
}

// BudgetFigure is one budget's figure of one resource for the metrics: for a consumption resource what the projects below consumed in the window, for one accounted by allocation what is granted below it (charged, as the usage of a budget), each with the budget's limit (-1 unlimited).
type BudgetFigure struct {
	BudgetID    string
	Resource    string
	Consumption bool
	Value       int
	Limit       int
}

// BudgetFigures are the figures of every budget with a limit of its own, for every count resource its limit names or something below it uses; nothing about a person or a project. Budgets that inherit their limit are left out (the one above counts the same), as are availabilities and rates, which are not summed.
func (s *Service) BudgetFigures(ctx context.Context) ([]BudgetFigure, error) {
	st, budgets, err := s.loadWholeTree(ctx)
	if err != nil {
		return nil, err
	}
	usage := st.usage(s)
	inUse := st.inUse()
	consumption := s.consumptionIDs()
	ids := slices.Sorted(func(yield func(string) bool) {
		for id := range budgets {
			if !yield(id) {
				return
			}
		}
	})
	var out []BudgetFigure
	for _, bid := range ids {
		b := budgets[bid]
		if b.InheritsLimit || bid == model.UnassignedNodeID {
			continue
		}
		granted := usage[bid].Total(s.allocationIDs())
		for _, rid := range s.countIDs() {
			isConsumption := slices.Contains(consumption, rid)
			value := granted[rid]
			if isConsumption {
				value = inUse[bid][rid]
			}
			limit, named := b.Limit[rid]
			if !named && value == 0 {
				continue
			}
			out = append(out, BudgetFigure{BudgetID: bid, Resource: rid, Consumption: isConsumption, Value: value, Limit: limit})
		}
	}
	return out, nil
}
