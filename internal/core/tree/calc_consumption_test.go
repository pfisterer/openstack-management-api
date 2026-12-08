package tree_test

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/pfisterer/openstack-management-api/internal/common"
	"github.com/pfisterer/openstack-management-api/internal/core/model"
	"github.com/pfisterer/openstack-management-api/internal/core/nodestore"
	"github.com/pfisterer/openstack-management-api/internal/core/tree"
	"github.com/pfisterer/openstack-management-api/internal/dev"
	"go.uber.org/zap"
)

// A quantity accounted by allocation, a window accounted by allocation (GPU hours) and one accounted by consumption (LLM tokens, as llm-mtokens).
var consumptionResources = []common.Resource{
	{ID: "cores", Name: "Cores"},
	{ID: "gpuh", Name: "GPU hours", Kind: common.KindWindow, Window: "30d", Provider: "aiaas", Area: common.AreaWorkspaces},
	{ID: "mtok", Name: "LLM tokens", Kind: common.KindWindow, Window: "30d", Provider: "aiaas", Area: common.AreaLLM, Accounting: common.AccountingConsumption},
}

func newConsumptionSvc(t *testing.T) *tree.Service {
	t.Helper()
	log := zap.NewNop().Sugar()
	svc := tree.NewService(nodestore.NewInMemoryStore(log), dev.NewMockRoleProvider(), consumptionResources, common.TokenList{"group:root"}, 5*time.Second, common.DefaultMaxAuthorizedUsers, testAccounting, log)
	if err := svc.Bootstrap(context.Background(), nil, nil); err != nil {
		t.Fatalf("bootstrap: %v", err)
	}
	return svc
}

func q(cores, gpuh, mtok int) common.ProjectQuota {
	return common.ProjectQuota{"cores": cores, "gpuh": gpuh, "mtok": mtok}
}

// consumptionTree is root → Site (cores 10, gpuh 100, mtok 100) → Students (cores 4, gpuh 20, mtok 50; each person 4 cores, 10 gpuh, 20 mtok, at once) and Site → Staff (same limits, a pool).
func consumptionTree(t *testing.T, svc *tree.Service) (site, students, staff model.Node) {
	t.Helper()
	site = mustCreate(t, svc, tree.CreateNodeRequest{ParentID: model.RootNodeID, Kind: model.KindBudget, Name: "Site", Limit: q(10, 100, 100)})
	people := common.TokenList{"user:a@x", "user:b@x", "user:c@x", "user:d@x"}
	students = mustCreate(t, svc, tree.CreateNodeRequest{ParentID: site.ID, Kind: model.KindBudget, Name: "Students", Limit: q(4, 20, 50),
		EligibleRequesters: people, AutoApprove: &model.AutoApprove{PerRequesterLimit: q(4, 10, 20)}, AllowSubBudgetRequests: new(false)})
	staff = mustCreate(t, svc, tree.CreateNodeRequest{ParentID: site.ID, Kind: model.KindBudget, Name: "Staff", Limit: q(4, 20, 80),
		EligibleRequesters: people, AutoApprove: &model.AutoApprove{}})
	return site, students, staff
}

func personProject(t *testing.T, svc *tree.Service, email, budget string, limit common.ProjectQuota) (model.Node, error) {
	t.Helper()
	return svc.CreateNode(tree.CreateNodeRequest{ParentID: budget, Kind: model.KindProject, Name: "p " + email, Reason: "r", Limit: limit}, model.UIActor(email), email, common.TokenList{"user:" + email})
}

func mustApproved(t *testing.T, svc *tree.Service, email, budget string, limit common.ProjectQuota) model.Node {
	t.Helper()
	p, err := personProject(t, svc, email, budget, limit)
	if err != nil {
		t.Fatalf("project of %s: %v", email, err)
	}
	if p.Status != model.StatusApproved {
		t.Fatalf("project of %s: want approved at once, got %q", email, p.Status)
	}
	return p
}

// consumed records what the AI service reports a project consumed in the window.
func consumed(t *testing.T, svc *tree.Service, projectID string, mtok int) {
	t.Helper()
	if err := svc.ProviderSync("aiaas").RecordObservation(context.Background(), projectID, "slug-"+projectID, &tree.Observation{InUse: common.ProjectQuota{"mtok": mtok}}); err != nil {
		t.Fatal(err)
	}
}

func blocked(t *testing.T, svc *tree.Service) map[string][]string {
	t.Helper()
	out, err := svc.BlockedConsumption(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// Grants of a consumption resource may add up to more than the budget: three people with 20 each under a budget of 50, each granted at once by the policy. What is accounted by allocation is held to the sum as before, also a window (GPU hours).
func TestConsumption_OverbookingAllowed(t *testing.T) {
	svc := newConsumptionSvc(t)
	_, students, _ := consumptionTree(t, svc)
	for _, who := range []string{"a@x", "b@x", "c@x"} {
		mustApproved(t, svc, who, students.ID, q(0, 0, 20))
	}
	// Allocation unchanged: cores (4 in the budget) and GPU hours (20) still sum.
	mustApproved(t, svc, "a@x", students.ID, q(3, 10, 0))
	p, err := personProject(t, svc, "b@x", students.ID, q(3, 0, 0))
	if err != nil {
		t.Fatal(err)
	}
	if p.Status == model.StatusApproved {
		t.Fatal("6 cores granted in a budget of 4")
	}
	mustApproved(t, svc, "c@x", students.ID, q(0, 10, 0))
	p, err = personProject(t, svc, "d@x", students.ID, q(0, 1, 0))
	if err != nil {
		t.Fatal(err)
	}
	if p.Status == model.StatusApproved {
		t.Fatal("21 GPU hours granted in a budget of 20: a window accounted by allocation sums")
	}
}

// A person's limit still holds over their projects, and no allocation may have more than a budget above it.
func TestConsumption_PersonLimitAndChildAtMostParent(t *testing.T) {
	svc := newConsumptionSvc(t)
	site, students, _ := consumptionTree(t, svc)
	mustApproved(t, svc, "a@x", students.ID, q(0, 0, 15))
	p, err := personProject(t, svc, "a@x", students.ID, q(0, 0, 10))
	if err != nil {
		t.Fatal(err)
	}
	if p.Status == model.StatusApproved {
		t.Fatal("25 tokens granted to a person whose limit is 20")
	}
	// A manager cannot grant more than the budget holds, nor make a sub-budget larger than its parent.
	if _, err := svc.CreateNode(tree.CreateNodeRequest{ParentID: students.ID, Kind: model.KindProject, Name: "big", Reason: "r", Limit: q(0, 0, 51)}, rootActor(), "root@x", rootTokens); err == nil {
		t.Fatal("an allocation of 51 under a budget of 50")
	}
	if _, err := svc.CreateNode(tree.CreateNodeRequest{ParentID: site.ID, Kind: model.KindBudget, Name: "Big", Reason: "r", Limit: q(0, 0, 101), AdminScope: common.TokenList{"group:root"}}, rootActor(), "root@x", rootTokens); err == nil {
		t.Fatal("a sub-budget of 101 under 100")
	}
	// The split offers the whole limit, not what is "free".
	mustApproved(t, svc, "b@x", students.ID, q(0, 0, 20))
	mustApproved(t, svc, "c@x", students.ID, q(0, 0, 20))
	plan, err := svc.PlanSplit(tree.SplitRequest{Limit: q(0, 0, 20), BudgetIDs: []string{students.ID}}, "d@x", common.TokenList{"user:d@x"})
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Parts) != 1 || plan.Parts[0].AutoApproved["mtok"] != 20 {
		t.Fatalf("split after 55 granted in a budget of 50: %+v", plan)
	}
}

// Lowering a budget's limit of a consumption resource is always allowed, also below what is granted and what is consumed; lowering one accounted by allocation below what is granted is not. An allocation above the lowered limit may still be lowered, not raised.
func TestConsumption_LoweringAlwaysAllowed(t *testing.T) {
	svc := newConsumptionSvc(t)
	_, students, _ := consumptionTree(t, svc)
	p := mustApproved(t, svc, "a@x", students.ID, q(2, 0, 20))
	consumed(t, svc, p.ID, 15)
	low := q(4, 20, 5)
	if _, err := svc.UpdateNode(students.ID, tree.UpdateNodeRequest{Limit: &low}, rootActor(), rootTokens); err != nil {
		t.Fatalf("lowering the tokens below what is granted and consumed: %v", err)
	}
	tooLow := q(1, 20, 5)
	if _, err := svc.UpdateNode(students.ID, tree.UpdateNodeRequest{Limit: &tooLow}, rootActor(), rootTokens); err == nil {
		t.Fatal("cores lowered below what is granted")
	}
	down := q(2, 0, 10)
	if _, err := svc.RequestChange(p.ID, tree.ChangeNodeRequest{Limit: &down}, model.UIActor("a@x"), common.TokenList{"user:a@x"}); err != nil {
		t.Fatalf("lowering an allocation still above the lowered limit: %v", err)
	}
	up := q(2, 0, 12)
	if _, err := svc.RequestChange(p.ID, tree.ChangeNodeRequest{Limit: &up}, rootActor(), rootTokens); err == nil {
		t.Fatal("an allocation raised above the budget's limit by a manager")
	}
}

// A budget whose consumption reached its limit blocks every project below it that holds the resource, on every level; consumption below the limit blocks nothing.
func TestConsumption_ExhaustionBlocksBelow(t *testing.T) {
	svc := newConsumptionSvc(t)
	_, students, staff := consumptionTree(t, svc)
	a := mustApproved(t, svc, "a@x", students.ID, q(0, 0, 20))
	b := mustApproved(t, svc, "b@x", students.ID, q(0, 0, 20))
	c := mustApproved(t, svc, "c@x", students.ID, q(1, 0, 0)) // holds no tokens
	s := mustApproved(t, svc, "d@x", staff.ID, q(0, 0, 50))

	consumed(t, svc, a.ID, 20)
	consumed(t, svc, b.ID, 29)
	consumed(t, svc, s.ID, 10)
	if got := blocked(t, svc); len(got) != 0 {
		t.Fatalf("49 of 50 consumed: nothing blocked, got %v", got)
	}

	// Students reaches its limit: its projects with tokens stop, Staff's does not.
	consumed(t, svc, b.ID, 30)
	got := blocked(t, svc)
	if !slices.Equal(got[a.ID], []string{"mtok"}) || !slices.Equal(got[b.ID], []string{"mtok"}) {
		t.Fatalf("Students exhausted: want a and b blocked, got %v", got)
	}
	if _, ok := got[c.ID]; ok {
		t.Fatal("a project without tokens blocked")
	}
	if _, ok := got[s.ID]; ok {
		t.Fatal("a project of another budget blocked")
	}

	// Site (100) reached through both: Students 30 + 20, Staff 50 — everything below Site stops, Staff too, although Staff is below its own 80.
	consumed(t, svc, b.ID, 10)
	consumed(t, svc, s.ID, 70)
	got = blocked(t, svc)
	if len(got[s.ID]) == 0 || len(got[a.ID]) == 0 || len(got[b.ID]) == 0 {
		t.Fatalf("Site exhausted (30+70): want every project below blocked, got %v", got)
	}

	// The window moves on: what was consumed falls, and the full grants apply again.
	for _, id := range []string{a.ID, b.ID, s.ID} {
		consumed(t, svc, id, 0)
	}
	if got := blocked(t, svc); len(got) != 0 {
		t.Fatalf("new window: nothing blocked, got %v", got)
	}
}

// A budget lowered to below what is consumed blocks at once.
func TestConsumption_LoweredLimitBlocks(t *testing.T) {
	svc := newConsumptionSvc(t)
	_, students, _ := consumptionTree(t, svc)
	a := mustApproved(t, svc, "a@x", students.ID, q(0, 0, 20))
	consumed(t, svc, a.ID, 8)
	if len(blocked(t, svc)) != 0 {
		t.Fatal("blocked before the limit was lowered")
	}
	low := q(4, 20, 8)
	if _, err := svc.UpdateNode(students.ID, tree.UpdateNodeRequest{Limit: &low}, rootActor(), rootTokens); err != nil {
		t.Fatal(err)
	}
	if got := blocked(t, svc); len(got[a.ID]) == 0 {
		t.Fatalf("limit lowered to what is consumed: want blocked, got %v", got)
	}
}

// A project paid by two budgets is split among them by their part of its limit: 30 from Students and 10 from Staff, 20 consumed → 15 and 5. Staff's limit of 5 is reached, so the whole project stops.
func TestConsumption_ShareOfSeveralBudgets(t *testing.T) {
	svc := newConsumptionSvc(t)
	site, students, staff := consumptionTree(t, svc)
	if _, err := svc.UpdateNode(students.ID, tree.UpdateNodeRequest{AutoApprove: &model.AutoApprove{PerRequesterLimit: q(4, 10, 30)}}, rootActor(), rootTokens); err != nil {
		t.Fatal(err)
	}
	p, err := svc.CreateNode(tree.CreateNodeRequest{Kind: model.KindProject, Name: "two", Reason: "r", Allocations: []tree.AllocationSpec{
		{BudgetID: students.ID, Limit: q(0, 0, 30)}, {BudgetID: staff.ID, Limit: q(0, 0, 10)},
	}}, model.UIActor("a@x"), "a@x", common.TokenList{"user:a@x"})
	if err != nil || p.Status != model.StatusApproved {
		t.Fatalf("project from two budgets: %v %q", err, p.Status)
	}
	consumed(t, svc, p.ID, 20)
	figures, err := svc.BudgetFigures(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	value := func(budget, resource string) (int, int, bool) {
		for _, f := range figures {
			if f.BudgetID == budget && f.Resource == resource {
				return f.Value, f.Limit, f.Consumption
			}
		}
		t.Fatalf("no figure for %s %s", budget, resource)
		return 0, 0, false
	}
	if v, l, c := value(students.ID, "mtok"); v != 15 || l != 50 || !c {
		t.Fatalf("Students: consumed %d of %d (consumption %v), want 15 of 50", v, l, c)
	}
	if v, _, _ := value(staff.ID, "mtok"); v != 5 {
		t.Fatalf("Staff: consumed %d, want 5", v)
	}
	if v, _, _ := value(site.ID, "mtok"); v != 20 {
		t.Fatalf("Site: consumed %d, want 20", v)
	}
	if len(blocked(t, svc)) != 0 {
		t.Fatal("blocked below every limit")
	}
	low := q(4, 20, 5)
	if _, err := svc.UpdateNode(staff.ID, tree.UpdateNodeRequest{Limit: &low}, rootActor(), rootTokens); err != nil {
		t.Fatal(err)
	}
	if got := blocked(t, svc); !slices.Equal(got[p.ID], []string{"mtok"}) {
		t.Fatalf("Staff's share reached its limit: want the project blocked, got %v", got)
	}
}

// The figures of the metrics: granted against the limit for what is accounted by allocation.
func TestBudgetFigures_Allocation(t *testing.T) {
	svc := newConsumptionSvc(t)
	_, students, _ := consumptionTree(t, svc)
	mustApproved(t, svc, "a@x", students.ID, q(3, 5, 20))
	figures, err := svc.BudgetFigures(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	found := 0
	for _, f := range figures {
		if f.BudgetID != students.ID {
			continue
		}
		switch f.Resource {
		case "cores":
			found++
			if f.Value != 3 || f.Limit != 4 || f.Consumption {
				t.Errorf("cores: %+v", f)
			}
		case "gpuh":
			found++
			if f.Value != 5 || f.Limit != 20 || f.Consumption {
				t.Errorf("gpuh: %+v", f)
			}
		case "mtok":
			found++
			if f.Value != 0 || f.Limit != 50 || !f.Consumption {
				t.Errorf("mtok (nothing consumed yet): %+v", f)
			}
		}
	}
	if found != 3 {
		t.Fatalf("want three figures of Students, got %d: %+v", found, figures)
	}
}

func TestValidateResources_Accounting(t *testing.T) {
	ok := []common.Resource{{ID: "mtok", Kind: common.KindWindow, Window: "30d", Accounting: common.AccountingConsumption}, {ID: "cores", Accounting: common.AccountingAllocation}}
	if err := common.ValidateResources(ok); err != nil {
		t.Fatalf("valid accounting refused: %v", err)
	}
	for _, bad := range []common.Resource{
		{ID: "cores", Accounting: common.AccountingConsumption},
		{ID: "rpm", Kind: common.KindRate, Accounting: common.AccountingConsumption},
		{ID: "net", Kind: common.KindBool, Accounting: common.AccountingConsumption},
		{ID: "mtok", Kind: common.KindWindow, Window: "30d", Accounting: "usage"},
	} {
		if err := common.ValidateResources([]common.Resource{bad}); err == nil {
			t.Errorf("accepted %+v", bad)
		}
	}
}
