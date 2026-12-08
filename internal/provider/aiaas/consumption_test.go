package aiaas

import (
	"context"
	"testing"
	"time"

	"github.com/pfisterer/openstack-management-api/internal/common"
	"github.com/pfisterer/openstack-management-api/internal/core/model"
	"github.com/pfisterer/openstack-management-api/internal/core/nodestore"
	"github.com/pfisterer/openstack-management-api/internal/core/tree"
	"go.uber.org/zap"
)

// A blocked project gets what it consumed already, never more than its limit and never 0: 0 LLM tokens is a project without a pool at the AI service, 0 of a window budget is no cap.
func TestBlockConsumption(t *testing.T) {
	n := model.Node{ID: "p_1", Limit: common.ProjectQuota{"llm-mtokens": 80, "ws-vcpu-hours": 100},
		Bindings: map[string]model.Binding{Provider: {InUse: common.ProjectQuota{"llm-mtokens": 30, "ws-vcpu-hours": 40}}}}
	p := BlockConsumption(ProjectFor(n, catalog), n, []string{"llm-mtokens", "ws-vcpu-hours"}, catalog)
	if p.LLMMTokens != 30 {
		t.Errorf("LLM tokens = %d, want the 30 consumed", p.LLMMTokens)
	}
	if len(p.Budgets) != 1 || p.Budgets[0].Amount != 40 {
		t.Errorf("budgets = %+v, want the 40 hours used", p.Budgets)
	}

	// Nothing consumed (or nothing measured yet): the least amount, not 0.
	n.Bindings = nil
	p = BlockConsumption(ProjectFor(n, catalog), n, []string{"llm-mtokens", "ws-vcpu-hours"}, catalog)
	if p.LLMMTokens != minBlockedLLM || p.Budgets[0].Amount != minBlockedHours {
		t.Errorf("nothing consumed: LLM %d, hours %v; never 0", p.LLMMTokens, p.Budgets[0].Amount)
	}

	// More consumed than granted (the window began under a larger limit): the limit, never more.
	n.Bindings = map[string]model.Binding{Provider: {InUse: common.ProjectQuota{"llm-mtokens": 95}}}
	if p := BlockConsumption(ProjectFor(n, catalog), n, []string{"llm-mtokens"}, catalog); p.LLMMTokens != 80 {
		t.Errorf("LLM tokens = %d, want at most the limit 80", p.LLMMTokens)
	}

	// Only what is blocked: the hours stay as granted, and a project without tokens gets none.
	if p := BlockConsumption(ProjectFor(n, catalog), n, []string{"llm-mtokens"}, catalog); p.Budgets[0].Amount != 100 {
		t.Errorf("hours = %v, want 100 (not blocked)", p.Budgets[0].Amount)
	}
	none := model.Node{ID: "p_2", Limit: common.ProjectQuota{"ws-vcpu-hours": 100}}
	if p := BlockConsumption(ProjectFor(none, catalog), none, []string{"llm-mtokens"}, catalog); p.LLMMTokens != 0 {
		t.Errorf("a project without tokens got %d", p.LLMMTokens)
	}
}

// blockingTree is the tree with a decision of which projects are blocked.
type blockingTree struct {
	*tree.ProviderSync
	blocked map[string][]string
}

func (b blockingTree) BlockedConsumption(context.Context) (map[string][]string, error) {
	return b.blocked, nil
}

// The pass sends a blocked project's consumption as its amount and an unblocked one its full grant; a released project is not counted as blocked.
func TestPass_Blocked(t *testing.T) {
	ctx := context.Background()
	log := zap.NewNop().Sugar()
	store := nodestore.NewInMemoryStore(log)
	svc := tree.NewService(store, nil, catalog, nil, time.Second, 0, tree.Accounting{}, log)
	used := func(v int) map[string]model.Binding {
		return map[string]model.Binding{Provider: {ExternalID: "t", InUse: common.ProjectQuota{"llm-mtokens": v}}}
	}
	for _, n := range migrated(t, []model.Node{
		{ID: "p_block", Kind: model.KindProject, Status: model.StatusApproved, Name: "B", Limit: common.ProjectQuota{"llm-mtokens": 80}, Bindings: used(30)},
		{ID: "p_zero", Kind: model.KindProject, Status: model.StatusApproved, Name: "Z", Limit: common.ProjectQuota{"llm-mtokens": 20}, Bindings: used(0)},
		{ID: "p_free", Kind: model.KindProject, Status: model.StatusApproved, Name: "F", Limit: common.ProjectQuota{"llm-mtokens": 50}, Bindings: used(10)},
	}) {
		if err := store.UpsertNode(ctx, n); err != nil {
			t.Fatal(err)
		}
	}
	fake := &fakeService{projects: map[string]Project{}}
	s := &Syncer{Tree: blockingTree{ProviderSync: svc.ProviderSync(Provider), blocked: map[string][]string{"p_block": {"llm-mtokens"}, "p_zero": {"llm-mtokens"}}},
		Service: fake, Resources: func() []common.Resource { return catalog }, Log: log}
	res, err := s.Pass(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if res.Blocked != 2 || res.Synced != 3 {
		t.Errorf("result = %+v", res)
	}
	if got := fake.projects["p_block"].LLMMTokens; got != 30 {
		t.Errorf("blocked: %d, want the 30 consumed", got)
	}
	if got := fake.projects["p_zero"].LLMMTokens; got != 1 {
		t.Errorf("blocked without consumption: %d, want 1 (0 would take the pool away)", got)
	}
	if got := fake.projects["p_free"].LLMMTokens; got != 50 {
		t.Errorf("not blocked: %d, want the full 50", got)
	}
}

// Only what the AI service measures per window can be accounted by consumption; llm-mtokens is, unless the catalogue says otherwise.
func TestMeasuresAndAccounting(t *testing.T) {
	for _, r := range catalog {
		want := r.ID == "llm-mtokens" || r.ID == "ws-vcpu-hours" || r.ID == "ws-gpu-hours-l4-3q"
		if got := Measures(r); got != want {
			t.Errorf("Measures(%s) = %v, want %v", r.ID, got, want)
		}
	}
	got := WithAccounting(catalog)
	for _, r := range got {
		want := ""
		if r.ID == "llm-mtokens" {
			want = common.AccountingConsumption
		}
		if r.Accounting != want {
			t.Errorf("%s: accounting %q, want %q", r.ID, r.Accounting, want)
		}
	}
	if catalog[4].Accounting != "" {
		t.Error("WithAccounting changed its argument")
	}
	named := []common.Resource{{ID: "llm-mtokens", Provider: Provider, Kind: common.KindWindow, Window: "30d", Accounting: common.AccountingAllocation}}
	if WithAccounting(named)[0].Accounting != common.AccountingAllocation {
		t.Error("an accounting named in the catalogue was replaced")
	}
}
