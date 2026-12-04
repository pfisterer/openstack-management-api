package tree_test

import (
	"slices"
	"testing"

	"github.com/pfisterer/openstack-management-api/internal/common"
	"github.com/pfisterer/openstack-management-api/internal/core/model"
	"github.com/pfisterer/openstack-management-api/internal/core/tree"
)

// BudgetsInReach is what a person may request under: budgets naming them as eligible requester and budgets they manage directly, approved only, each once, with the limit that applies (inherited ones resolved through every level) and its available_resources.
func TestBudgetsInReach(t *testing.T) {
	svc, _ := newSvc(t, rootTokens)
	pool := mustCreate(t, svc, tree.CreateNodeRequest{ParentID: model.RootNodeID, Kind: model.KindBudget, Name: "Pool", Limit: cores(10)})
	campus := mustCreate(t, svc, tree.CreateNodeRequest{ParentID: pool.ID, Kind: model.KindBudget, Name: "Campus", Limit: common.ProjectQuota{}, InheritsLimit: true})
	course := mustCreate(t, svc, tree.CreateNodeRequest{ParentID: campus.ID, Kind: model.KindBudget, Name: "Course", Limit: common.ProjectQuota{}, InheritsLimit: true, EligibleRequesters: common.TokenList{"group:course"}})
	managed := mustCreate(t, svc, tree.CreateNodeRequest{ParentID: pool.ID, Kind: model.KindBudget, Name: "Managed", Limit: cores(2), AdminScope: common.TokenList{"user:p@x"}, EligibleRequesters: common.TokenList{"user:p@x"}})
	mustCreate(t, svc, tree.CreateNodeRequest{ParentID: pool.ID, Kind: model.KindBudget, Name: "Empty", Limit: cores(0), EligibleRequesters: common.TokenList{"user:p@x"}})
	mustCreate(t, svc, tree.CreateNodeRequest{ParentID: pool.ID, Kind: model.KindBudget, Name: "Other", Limit: cores(3), EligibleRequesters: common.TokenList{"user:else@x"}})

	got, err := svc.BudgetsInReach(common.TokenList{"user:p@x", "group:course"})
	if err != nil {
		t.Fatal(err)
	}
	byName := map[string]model.Node{}
	for _, n := range got {
		if _, twice := byName[n.Name]; twice {
			t.Errorf("%s listed twice", n.Name)
		}
		byName[n.Name] = n
	}
	if len(got) != 3 {
		t.Fatalf("budgets = %v, want Course, Managed and Empty", names(got))
	}
	c, ok := byName["Course"]
	if !ok || c.ID != course.ID || c.Limit["cores"] != 10 || !slices.Contains(c.AvailableResources, "cores") {
		t.Errorf("Course = %+v, want the pool's 10 cores inherited over two levels and cores in scope", c)
	}
	if m := byName["Managed"]; m.ID != managed.ID || m.Limit["cores"] != 2 {
		t.Errorf("Managed = %+v", m)
	}
	if e := byName["Empty"]; slices.Contains(e.AvailableResources, "cores") {
		t.Errorf("a budget with 0 cores has cores in scope: %v", e.AvailableResources)
	}

	// A manager of a budget reaches it without being an eligible requester: the root for its admins.
	got, err = svc.BudgetsInReach(common.TokenList{"group:root"})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(got, func(n model.Node) bool {
		return n.ID == model.RootNodeID && slices.Contains(n.AvailableResources, "cores")
	}) {
		t.Errorf("root admins reach %v, want the root with the whole catalogue", names(got))
	}

	if _, err := svc.BudgetsInReach(nil); err == nil {
		t.Error("no tokens accepted")
	}
}

func names(nodes []model.Node) []string {
	out := make([]string, 0, len(nodes))
	for _, n := range nodes {
		out = append(out, n.Name)
	}
	return out
}
