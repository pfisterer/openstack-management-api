package tree_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/pfisterer/openstack-management-api/internal/common"
	"github.com/pfisterer/openstack-management-api/internal/core/model"
	"github.com/pfisterer/openstack-management-api/internal/core/nodestore"
	"github.com/pfisterer/openstack-management-api/internal/core/tree"
	"github.com/pfisterer/openstack-management-api/internal/dev"
	"go.uber.org/zap"
)

// A count to make a project of, and a rate (a cap per project, like LLM requests per minute).
var rateResources = []common.Resource{
	{ID: "tokens", Name: "Tokens"},
	{ID: "rpm", Name: "Requests per minute", Kind: common.KindRate},
}

func newRateSvc(t *testing.T) *tree.Service {
	t.Helper()
	log := zap.NewNop().Sugar()
	svc := tree.NewService(nodestore.NewInMemoryStore(log), dev.NewMockRoleProvider(), rateResources, common.TokenList{"group:root"}, 5*time.Second, common.DefaultMaxAuthorizedUsers, testAccounting, log)
	if err := svc.Bootstrap(context.Background(), nil, nil); err != nil {
		t.Fatalf("bootstrap: %v", err)
	}
	return svc
}

func tokRPM(tokens, rpm int) common.ProjectQuota {
	return common.ProjectQuota{"tokens": tokens, "rpm": rpm}
}

// rateBudget is a budget of 100 tokens and 60 requests per minute that stud@x may request from, granting each person 10 tokens and 60 requests per minute.
func rateBudget(t *testing.T, svc *tree.Service) model.Node {
	t.Helper()
	return mustCreate(t, svc, tree.CreateNodeRequest{
		ParentID: model.RootNodeID, Kind: model.KindBudget, Name: "Staff",
		Limit: tokRPM(100, 60), EligibleRequesters: common.TokenList{"user:stud@x"},
		AutoApprove: &model.AutoApprove{PerRequesterLimit: tokRPM(10, 60)}, AllowSubBudgetRequests: new(false),
	})
}

func studProject(t *testing.T, svc *tree.Service, budget string, limit common.ProjectQuota) (model.Node, error) {
	t.Helper()
	return svc.CreateNode(tree.CreateNodeRequest{ParentID: budget, Kind: model.KindProject, Name: "p", Reason: "r", Limit: limit}, model.UIActor("stud@x"), "stud@x", studTokens)
}

// A rate is not used up: every project may have the budget's value, however many there are, and a person's limit holds per project, not over their projects together.
func TestRate_NotPooled(t *testing.T) {
	svc := newRateSvc(t)
	b := rateBudget(t, svc)
	for i := range 3 {
		p, err := studProject(t, svc, b.ID, tokRPM(3, 60))
		if err != nil {
			t.Fatalf("project %d: %v", i, err)
		}
		if p.Status != model.StatusApproved {
			t.Fatalf("project %d: want approved right away, got %q", i, p.Status)
		}
	}
	// The counts still sum: a fourth project with 3 tokens would pass the person's 10.
	p, err := studProject(t, svc, b.ID, tokRPM(3, 60))
	if err != nil {
		t.Fatal(err)
	}
	if p.Status == model.StatusApproved {
		t.Fatalf("tokens over the person's share approved")
	}
}

// More than the person's limit per project waits for a manager; more than the budget's value is refused even to its managers.
func TestRate_CappedPerProject(t *testing.T) {
	svc := newRateSvc(t)
	b := rateBudget(t, svc)
	mustCreate(t, svc, tree.CreateNodeRequest{ParentID: b.ID, Kind: model.KindBudget, Name: "Sub", Limit: tokRPM(10, 30)})

	p, err := studProject(t, svc, b.ID, tokRPM(1, 61))
	if err == nil && p.Status == model.StatusApproved {
		t.Fatalf("61 requests per minute approved under a budget of 60")
	}
	if _, err := svc.CreateNode(tree.CreateNodeRequest{ParentID: b.ID, Kind: model.KindProject, Name: "p", Reason: "r", Limit: tokRPM(1, 61)}, rootActor(), "root@x", rootTokens); err == nil {
		t.Fatalf("a manager granted more than the budget's value")
	}
	// A sub-budget's value is held like any child limit.
	if _, err := svc.CreateNode(tree.CreateNodeRequest{ParentID: b.ID, Kind: model.KindBudget, Name: "Big", Reason: "t", Limit: tokRPM(1, 61), AdminScope: common.TokenList{"group:root"}}, rootActor(), "root@x", rootTokens); err == nil {
		t.Fatalf("sub-budget above the parent's rate accepted")
	}

	strict := mustCreate(t, svc, tree.CreateNodeRequest{
		ParentID: model.RootNodeID, Kind: model.KindBudget, Name: "Students",
		Limit: tokRPM(100, 60), EligibleRequesters: common.TokenList{"user:stud@x"},
		AutoApprove: &model.AutoApprove{PerRequesterLimit: tokRPM(10, 20)}, AllowSubBudgetRequests: new(false),
	})
	p, err = studProject(t, svc, strict.ID, tokRPM(1, 30))
	if err != nil {
		t.Fatal(err)
	}
	if p.Status != model.StatusPending {
		t.Fatalf("over the person's rate: want pending, got %q", p.Status)
	}
}

// Lowering a budget's rate below what a project under it has is refused; lowering it to that value is fine.
func TestRate_LoweringBelowAProject(t *testing.T) {
	svc := newRateSvc(t)
	b := rateBudget(t, svc)
	if _, err := studProject(t, svc, b.ID, tokRPM(1, 50)); err != nil {
		t.Fatal(err)
	}
	low := tokRPM(100, 40)
	if _, err := svc.UpdateNode(b.ID, tree.UpdateNodeRequest{Limit: &low}, rootActor(), rootTokens); err == nil || !strings.Contains(err.Error(), "rpm") {
		t.Fatalf("lowering below a project: want a refusal naming rpm, got %v", err)
	}
	ok := tokRPM(100, 50)
	if _, err := svc.UpdateNode(b.ID, tree.UpdateNodeRequest{Limit: &ok}, rootActor(), rootTokens); err != nil {
		t.Fatalf("lowering to the project's value: %v", err)
	}
}

// The split grants the rate in full from the first budget that allows it, not "what is free".
func TestRate_Split(t *testing.T) {
	svc := newRateSvc(t)
	b := rateBudget(t, svc)
	for range 2 {
		if _, err := studProject(t, svc, b.ID, tokRPM(1, 60)); err != nil {
			t.Fatal(err)
		}
	}
	plan, err := svc.PlanSplit(tree.SplitRequest{Limit: tokRPM(5, 60)}, "stud@x", studTokens)
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Parts) != 1 || plan.Parts[0].AutoApproved["rpm"] != 60 || plan.Parts[0].AutoApproved["tokens"] != 5 || len(plan.Unplaced) != 0 {
		t.Fatalf("split: %+v", plan)
	}
}

func TestValidateResources_Rate(t *testing.T) {
	if err := common.ValidateResources([]common.Resource{{ID: "rpm", Kind: common.KindRate}}); err != nil {
		t.Fatalf("rate refused: %v", err)
	}
	if err := common.ValidateResources([]common.Resource{{ID: "rpm", Kind: common.KindRate, Window: "30d"}}); err == nil {
		t.Fatalf("rate with a window accepted")
	}
}
