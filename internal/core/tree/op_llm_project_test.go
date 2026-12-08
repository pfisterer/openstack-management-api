package tree_test

import (
	"context"
	"testing"
	"time"

	"github.com/pfisterer/openstack-management-api/internal/common"
	"github.com/pfisterer/openstack-management-api/internal/core/model"
	"github.com/pfisterer/openstack-management-api/internal/core/nodestore"
	"github.com/pfisterer/openstack-management-api/internal/core/tree"
	"github.com/pfisterer/openstack-management-api/internal/dev"
	"go.uber.org/zap"
)

// The catalogue of consumptionResources with a language model (an availability of the area llm) and a rate of it.
var llmResources = append(append([]common.Resource{}, consumptionResources...),
	common.Resource{ID: "llm-model-x", Name: "Model X", Kind: common.KindBool, Provider: "aiaas", Area: common.AreaLLM},
	common.Resource{ID: "rpm", Name: "Requests per minute", Kind: common.KindRate, Provider: "aiaas", Area: common.AreaLLM},
)

// llmTree is root → Site (everything) → Students (each person 2 cores, 20 mtok, 30 rpm, the model; a@x, b@x eligible), Site → Course (each person 10 mtok; only a@x) and Site → Pool (a pool with mtok, everybody).
func llmTree(t *testing.T) (svc *tree.Service, students, course, pool model.Node) {
	t.Helper()
	log := zap.NewNop().Sugar()
	svc = tree.NewService(nodestore.NewInMemoryStore(log), dev.NewMockRoleProvider(), llmResources, common.TokenList{"group:root"}, 5*time.Second, common.DefaultMaxAuthorizedUsers, testAccounting, log)
	if err := svc.Bootstrap(context.Background(), nil, nil); err != nil {
		t.Fatal(err)
	}
	all := common.ProjectQuota{"cores": 10, "gpuh": 100, "mtok": 100, "llm-model-x": 1, "rpm": 100}
	site := mustCreate(t, svc, tree.CreateNodeRequest{ParentID: model.RootNodeID, Kind: model.KindBudget, Name: "Site", Limit: all})
	students = mustCreate(t, svc, tree.CreateNodeRequest{ParentID: site.ID, Kind: model.KindBudget, Name: "Students", Limit: all,
		EligibleRequesters: common.TokenList{"user:a@x", "user:b@x"}, AllowSubBudgetRequests: new(false),
		AutoApprove: &model.AutoApprove{PerRequesterLimit: common.ProjectQuota{"cores": 2, "mtok": 20, "rpm": 30}}})
	course = mustCreate(t, svc, tree.CreateNodeRequest{ParentID: site.ID, Kind: model.KindBudget, Name: "Course", Limit: common.ProjectQuota{"mtok": 50},
		EligibleRequesters: common.TokenList{"user:a@x"}, AllowSubBudgetRequests: new(false),
		AutoApprove: &model.AutoApprove{PerRequesterLimit: common.ProjectQuota{"mtok": 10}}})
	pool = mustCreate(t, svc, tree.CreateNodeRequest{ParentID: site.ID, Kind: model.KindBudget, Name: "Pool", Limit: common.ProjectQuota{"mtok": 50},
		EligibleRequesters: common.TokenList{"user:a@x", "user:b@x", "user:c@x"}, AutoApprove: &model.AutoApprove{}})
	return svc, students, course, pool
}

func ensureLLM(t *testing.T, svc *tree.Service, email string) tree.LLMProjectAnswer {
	t.Helper()
	out, err := svc.EnsureLLMProject(email, common.TokenList{"user:" + email}, model.UIActor(email))
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// The project holds one allocation per budget with a per-person limit that gives tokens at once, with only the language-model resources: the tokens at the person's limit, the model and the rate where the budget gives them (each rate from the allocation offering the highest only); nothing from a pool, no cores. It carries the hook and the mark of the service.
func TestLLMProject_Created(t *testing.T) {
	svc, students, course, pool := llmTree(t)
	got := ensureLLM(t, svc, "a@x")
	if got.Status != tree.LLMProjectCreated || got.Project == nil {
		t.Fatalf("answer %+v", got)
	}
	p, allocs := liveByBudget(t, svc, got.Project.ID)
	if p.Status != model.StatusApproved || !p.FollowAutoApproveMax || p.AutoCreated != model.AutoCreatedLLM || p.Name != "LLM persönlich" || p.Owner != "user:a@x" {
		t.Fatalf("project %+v", p)
	}
	if len(allocs) != 2 {
		t.Fatalf("allocations %+v", allocs)
	}
	s := allocs[students.ID].Limit
	if s["mtok"] != 20 || s["llm-model-x"] != 1 || s["rpm"] != 30 || s["cores"] != 0 || s["gpuh"] != 0 {
		t.Fatalf("from Students: %v", s)
	}
	c := allocs[course.ID].Limit
	if c["mtok"] != 10 || c["rpm"] != 0 || c["llm-model-x"] != 0 {
		t.Fatalf("from Course: %v", c)
	}
	if _, from := allocs[pool.ID]; from {
		t.Fatal("took from a pool")
	}
	for _, a := range p.Allocations {
		if a.Status != model.StatusApproved || a.Pending != nil {
			t.Fatalf("allocation not granted at once: %+v", a)
		}
	}
}

// With several budgets giving a rate, the project gets the highest one, not the sum: the rate stays only in the allocation offering it (decided 08.12.2026).
func TestLLMProject_HighestRate(t *testing.T) {
	log := zap.NewNop().Sugar()
	svc := tree.NewService(nodestore.NewInMemoryStore(log), dev.NewMockRoleProvider(), llmResources, common.TokenList{"group:root"}, 5*time.Second, common.DefaultMaxAuthorizedUsers, testAccounting, log)
	if err := svc.Bootstrap(context.Background(), nil, nil); err != nil {
		t.Fatal(err)
	}
	site := mustCreate(t, svc, tree.CreateNodeRequest{ParentID: model.RootNodeID, Kind: model.KindBudget, Name: "Site", Limit: common.ProjectQuota{"mtok": 100, "rpm": 100}})
	low := mustCreate(t, svc, tree.CreateNodeRequest{ParentID: site.ID, Kind: model.KindBudget, Name: "Low", Limit: common.ProjectQuota{"mtok": 100, "rpm": 100},
		EligibleRequesters: common.TokenList{"user:a@x"}, AllowSubBudgetRequests: new(false),
		AutoApprove: &model.AutoApprove{PerRequesterLimit: common.ProjectQuota{"mtok": 20, "rpm": 30}}})
	high := mustCreate(t, svc, tree.CreateNodeRequest{ParentID: site.ID, Kind: model.KindBudget, Name: "High", Limit: common.ProjectQuota{"mtok": 100, "rpm": 100},
		EligibleRequesters: common.TokenList{"user:a@x"}, AllowSubBudgetRequests: new(false),
		AutoApprove: &model.AutoApprove{PerRequesterLimit: common.ProjectQuota{"mtok": 10, "rpm": 60}}})
	got := ensureLLM(t, svc, "a@x")
	if got.Status != tree.LLMProjectCreated || got.Project == nil {
		t.Fatalf("answer %+v", got)
	}
	p, allocs := liveByBudget(t, svc, got.Project.ID)
	if allocs[low.ID].Limit["rpm"] != 0 || allocs[low.ID].Limit["mtok"] != 20 {
		t.Fatalf("from Low: %v", allocs[low.ID].Limit)
	}
	if allocs[high.ID].Limit["rpm"] != 60 || allocs[high.ID].Limit["mtok"] != 10 {
		t.Fatalf("from High: %v", allocs[high.ID].Limit)
	}
	if p.Limit["rpm"] != 60 || p.Limit["mtok"] != 30 {
		t.Fatalf("project limit %v, want rpm 60 and mtok 30", p.Limit)
	}
}

// Asked again, the same project comes back; nobody gets a second one.
func TestLLMProject_Idempotent(t *testing.T) {
	svc, _, _, _ := llmTree(t)
	first := ensureLLM(t, svc, "a@x")
	again := ensureLLM(t, svc, "a@x")
	if again.Status != tree.LLMProjectExists || again.Project == nil || again.Project.ID != first.Project.ID {
		t.Fatalf("second answer %+v", again)
	}
	page, err := svc.ListMine("a@x", common.TokenList{"user:a@x"}, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if page.Total != 1 {
		t.Fatalf("%d projects, want 1", page.Total)
	}
}

// Without a budget with a per-person limit that gives tokens at once there is no project: c@x only has a pool, d@x nothing.
func TestLLMProject_NoOffer(t *testing.T) {
	svc, _, _, _ := llmTree(t)
	for _, who := range []string{"c@x", "d@x"} {
		if got := ensureLLM(t, svc, who); got.Status != tree.LLMProjectNoOffer || got.Project != nil {
			t.Fatalf("%s: %+v", who, got)
		}
		state, err := svc.LLMProjectStateOf(who, common.TokenList{"user:" + who})
		if err != nil {
			t.Fatal(err)
		}
		if state.Offer || state.Project != nil {
			t.Fatalf("%s: state %+v", who, state)
		}
	}
}

// The owner deleting it declines it: it is not created again until they undo that. A manager deleting it leaves no mark.
func TestLLMProject_Declined(t *testing.T) {
	svc, _, _, _ := llmTree(t)
	state, err := svc.LLMProjectStateOf("a@x", common.TokenList{"user:a@x"})
	if err != nil || !state.Offer || state.Declined {
		t.Fatalf("before: %+v %v", state, err)
	}
	first := ensureLLM(t, svc, "a@x")
	if _, err := svc.ReleaseNode(first.Project.ID, tree.ReleaseNodeRequest{}, model.UIActor("a@x"), common.TokenList{"user:a@x"}); err != nil {
		t.Fatal(err)
	}
	if got := ensureLLM(t, svc, "a@x"); got.Status != tree.LLMProjectDeclined || got.Project != nil {
		t.Fatalf("after deleting: %+v", got)
	}
	if state, _ = svc.LLMProjectStateOf("a@x", common.TokenList{"user:a@x"}); !state.Declined {
		t.Fatalf("state after deleting: %+v", state)
	}
	if err := svc.ResetLLMDeclined("a@x"); err != nil {
		t.Fatal(err)
	}
	second := ensureLLM(t, svc, "a@x")
	if second.Status != tree.LLMProjectCreated || second.Project.ID == first.Project.ID {
		t.Fatalf("after undoing: %+v", second)
	}

	// A root admin deletes b@x's project: no decision of b@x's.
	b := ensureLLM(t, svc, "b@x")
	if _, err := svc.ReleaseNode(b.Project.ID, tree.ReleaseNodeRequest{}, rootActor(), rootTokens); err != nil {
		t.Fatal(err)
	}
	if got := ensureLLM(t, svc, "b@x"); got.Status != tree.LLMProjectCreated {
		t.Fatalf("after a manager deleted it: %+v", got)
	}
}

// A project the person made by hand is not the personal LLM project, whatever it holds.
func TestLLMProject_OwnProjectDoesNotCount(t *testing.T) {
	svc, students, _, _ := llmTree(t)
	if _, err := svc.CreateNode(tree.CreateNodeRequest{ParentID: students.ID, Kind: model.KindProject, Name: "mine", Reason: "r", Limit: common.ProjectQuota{"mtok": 5}}, model.UIActor("a@x"), "a@x", common.TokenList{"user:a@x"}); err != nil {
		t.Fatal(err)
	}
	got := ensureLLM(t, svc, "a@x")
	if got.Status != tree.LLMProjectCreated {
		t.Fatalf("%+v", got)
	}
	_, allocs := liveByBudget(t, svc, got.Project.ID)
	if allocs[students.ID].Limit["mtok"] != 15 {
		t.Fatalf("Students gives the rest of the person's limit: %v", allocs[students.ID].Limit)
	}
}
