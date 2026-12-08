package tree_test

import (
	"context"
	"testing"

	"github.com/pfisterer/openstack-management-api/internal/common"
	"github.com/pfisterer/openstack-management-api/internal/core/model"
	"github.com/pfisterer/openstack-management-api/internal/core/tree"
)

// hooked creates a project of a@x from Students with the hook set.
func hooked(t *testing.T, svc *tree.Service, budget string, limit common.ProjectQuota) model.Node {
	t.Helper()
	p, err := svc.CreateNode(tree.CreateNodeRequest{ParentID: budget, Kind: model.KindProject, Name: "hooked", Reason: "r", Limit: limit, FollowAutoApproveMax: true}, model.UIActor("a@x"), "a@x", common.TokenList{"user:a@x"})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// liveByBudget is the live allocations of a project by budget.
func liveByBudget(t *testing.T, svc *tree.Service, projectID string) (model.Node, map[string]model.Allocation) {
	t.Helper()
	p, err := svc.GetNode(projectID, rootTokens)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]model.Allocation{}
	for _, a := range p.Allocations {
		if a.Status == model.StatusApproved || a.Status == model.StatusChangePending {
			out[a.BudgetID] = a
		}
	}
	return *p, out
}

func syncFollow(t *testing.T, svc *tree.Service) tree.FollowMaxResult {
	t.Helper()
	res, err := svc.SyncFollowMax(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func setPolicy(t *testing.T, svc *tree.Service, budget string, req tree.UpdateNodeRequest) {
	t.Helper()
	if _, err := svc.UpdateNode(budget, req, rootActor(), rootTokens); err != nil {
		t.Fatal(err)
	}
}

// Set at creation, the hook raises the consumption resource to the person's limit at once and leaves everything else alone: cores stay as asked, GPU hours (a window accounted by allocation) stay 0.
func TestFollowMax_RaisesConsumptionOnly(t *testing.T) {
	svc := newConsumptionSvc(t)
	_, students, _ := consumptionTree(t, svc)
	p := hooked(t, svc, students.ID, q(1, 0, 5))
	got, allocs := liveByBudget(t, svc, p.ID)
	a := allocs[students.ID]
	if a.Limit["mtok"] != 20 || a.Limit["cores"] != 1 || a.Limit["gpuh"] != 0 {
		t.Fatalf("allocation after creation: %v, want mtok 20, cores 1, gpuh 0", a.Limit)
	}
	if !got.FollowAutoApproveMax || got.Limit["mtok"] != 20 {
		t.Fatalf("project: hook %v, limit %v", got.FollowAutoApproveMax, got.Limit)
	}
	if a.Status != model.StatusApproved {
		t.Fatalf("status %q, want approved", a.Status)
	}
	// A second pass changes nothing.
	if res := syncFollow(t, svc); res.Changed != 0 || res.Projects != 1 {
		t.Fatalf("second pass: %+v", res)
	}
}

// The per-person limit counts over the person's projects: what another project of theirs holds under the budget is left to it.
func TestFollowMax_PersonLimitOverProjects(t *testing.T) {
	svc := newConsumptionSvc(t)
	_, students, _ := consumptionTree(t, svc)
	mustApproved(t, svc, "a@x", students.ID, q(0, 0, 8))
	p := hooked(t, svc, students.ID, q(0, 0, 1))
	_, allocs := liveByBudget(t, svc, p.ID)
	if got := allocs[students.ID].Limit["mtok"]; got != 12 {
		t.Fatalf("mtok %d, want 12 (20 less the 8 of the other project)", got)
	}
}

// A budget that appears gets an allocation, a changed limit is followed down and up (never beyond the budget), a pool is not taken from, and a budget that no longer grants the owner anything gets its consumption back and its allocation ends.
func TestFollowMax_FollowsBudgets(t *testing.T) {
	svc := newConsumptionSvc(t)
	site, students, staff := consumptionTree(t, svc)
	p := hooked(t, svc, students.ID, q(0, 0, 1))

	course := mustCreate(t, svc, tree.CreateNodeRequest{ParentID: site.ID, Kind: model.KindBudget, Name: "Course", Limit: q(0, 0, 30),
		EligibleRequesters: common.TokenList{"user:a@x"}, AutoApprove: &model.AutoApprove{PerRequesterLimit: q(0, 0, 10)}, AllowSubBudgetRequests: new(false)})
	syncFollow(t, svc)
	_, allocs := liveByBudget(t, svc, p.ID)
	if allocs[course.ID].Limit["mtok"] != 10 || allocs[course.ID].Status != model.StatusApproved {
		t.Fatalf("new budget: %+v", allocs[course.ID])
	}
	if _, pool := allocs[staff.ID]; pool {
		t.Fatal("the hook took from a pool")
	}

	setPolicy(t, svc, students.ID, tree.UpdateNodeRequest{AutoApprove: &model.AutoApprove{PerRequesterLimit: q(4, 10, 12)}})
	syncFollow(t, svc)
	_, allocs = liveByBudget(t, svc, p.ID)
	if got := allocs[students.ID].Limit["mtok"]; got != 12 {
		t.Fatalf("lowered limit: mtok %d, want 12", got)
	}
	setPolicy(t, svc, students.ID, tree.UpdateNodeRequest{AutoApprove: &model.AutoApprove{PerRequesterLimit: q(4, 10, 60)}})
	syncFollow(t, svc)
	_, allocs = liveByBudget(t, svc, p.ID)
	if got := allocs[students.ID].Limit["mtok"]; got != 50 {
		t.Fatalf("person limit above the budget: mtok %d, want the budget's 50", got)
	}

	setPolicy(t, svc, course.ID, tree.UpdateNodeRequest{EligibleRequesters: &common.TokenList{"user:b@x"}})
	syncFollow(t, svc)
	got, allocs := liveByBudget(t, svc, p.ID)
	if _, still := allocs[course.ID]; still {
		t.Fatalf("budget no longer granting: allocation still live %+v", allocs[course.ID])
	}
	if got.Limit["mtok"] != 50 {
		t.Fatalf("project after the budget went: %v", got.Limit)
	}
}

// Changing the amounts by hand takes the hook off; afterwards nothing follows any more.
func TestFollowMax_ManualChangeTakesHookOff(t *testing.T) {
	svc := newConsumptionSvc(t)
	_, students, _ := consumptionTree(t, svc)
	p := hooked(t, svc, students.ID, q(0, 0, 1))
	if _, err := svc.RequestChange(p.ID, tree.ChangeNodeRequest{Limit: new(q(0, 0, 5))}, model.UIActor("a@x"), common.TokenList{"user:a@x"}); err != nil {
		t.Fatal(err)
	}
	got, allocs := liveByBudget(t, svc, p.ID)
	if got.FollowAutoApproveMax {
		t.Fatal("hook still set after a change by hand")
	}
	if allocs[students.ID].Limit["mtok"] != 5 {
		t.Fatalf("change by hand: %v", allocs[students.ID].Limit)
	}
	if res := syncFollow(t, svc); res.Projects != 0 {
		t.Fatalf("pass after the hook went: %+v", res)
	}
}

// The hook is switched on and off in the project's settings by its owner; a budget refuses it.
func TestFollowMax_SetInSettings(t *testing.T) {
	svc := newConsumptionSvc(t)
	_, students, _ := consumptionTree(t, svc)
	p := mustApproved(t, svc, "a@x", students.ID, q(0, 0, 3))
	updated, err := svc.UpdateNode(p.ID, tree.UpdateNodeRequest{FollowAutoApproveMax: new(true)}, model.UIActor("a@x"), common.TokenList{"user:a@x"})
	if err != nil {
		t.Fatal(err)
	}
	if !updated.FollowAutoApproveMax || updated.Limit["mtok"] != 20 {
		t.Fatalf("switched on: hook %v, limit %v", updated.FollowAutoApproveMax, updated.Limit)
	}
	if _, err := svc.UpdateNode(p.ID, tree.UpdateNodeRequest{FollowAutoApproveMax: new(false)}, model.UIActor("b@x"), common.TokenList{"user:b@x"}); err == nil {
		t.Fatal("somebody else switched the hook")
	}
	if _, err := svc.UpdateNode(students.ID, tree.UpdateNodeRequest{FollowAutoApproveMax: new(true)}, rootActor(), rootTokens); err == nil {
		t.Fatal("a budget took the hook")
	}
}

// A growth the policy does not grant at once (the budget's own limit below the person's limit, used up by allocations of others) is left alone, never asked for.
func TestFollowMax_OnlyAutoApproved(t *testing.T) {
	svc := newConsumptionSvc(t)
	site, _, _ := consumptionTree(t, svc)
	tight := mustCreate(t, svc, tree.CreateNodeRequest{ParentID: site.ID, Kind: model.KindBudget, Name: "Tight", Limit: q(0, 0, 10),
		EligibleRequesters: common.TokenList{"user:a@x"}, AutoApprove: &model.AutoApprove{PerRequesterLimit: q(0, 0, 10)}, AllowSubBudgetRequests: new(false)})
	p := hooked(t, svc, tight.ID, q(0, 0, 2))
	_, allocs := liveByBudget(t, svc, p.ID)
	if allocs[tight.ID].Limit["mtok"] != 10 || allocs[tight.ID].Pending != nil {
		t.Fatalf("within the budget: %+v", allocs[tight.ID])
	}
}
