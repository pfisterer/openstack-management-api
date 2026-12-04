package tree_test

import (
	"context"
	"slices"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/pfisterer/openstack-management-api/internal/common"
	"github.com/pfisterer/openstack-management-api/internal/core/model"
	"github.com/pfisterer/openstack-management-api/internal/core/nodestore"
	"github.com/pfisterer/openstack-management-api/internal/core/tree"
	"github.com/pfisterer/openstack-management-api/internal/dev"
	"github.com/pfisterer/openstack-management-api/internal/provider/latex"
)

var latexCatalog = common.StaticCatalog{{ID: "cores", Name: "Cores"}, {ID: latex.ResCompileSeconds, Provider: latex.Provider, Area: common.AreaLaTeX, Kind: common.KindRate, Default: 180, Max: 600}, {ID: latex.ResAI, Provider: latex.Provider, Area: common.AreaLaTeX, Kind: common.KindBool, Default: 1}, {ID: latex.ResStorageMB, Provider: latex.Provider, Area: common.AreaLaTeX, Kind: common.KindRate, Default: 1024, Max: 10240}}

func latexSvc(t *testing.T) *tree.Service {
	t.Helper()
	svc := tree.NewService(nodestore.NewInMemoryStore(zap.NewNop().Sugar()), dev.NewMockRoleProvider(), latexCatalog, rootTokens, 5*time.Second, common.DefaultMaxAuthorizedUsers, testAccounting, zap.NewNop().Sugar())
	if err := svc.Bootstrap(context.Background(), nil, nil); err != nil {
		t.Fatal(err)
	}
	return svc
}

// AutoApproveBudgetsFor: the approved budgets with an auto-approve policy naming a token as eligible requester, with the limit that applies (inherited through every level) and the scope; not the ones the person only manages, not the ones without auto-approve.
func TestAutoApproveBudgetsFor(t *testing.T) {
	svc := latexSvc(t)
	site := mustCreate(t, svc, tree.CreateNodeRequest{ParentID: model.RootNodeID, Kind: model.KindBudget, Name: "Site", Limit: common.ProjectQuota{}, InheritsLimit: true})
	mustCreate(t, svc, tree.CreateNodeRequest{ParentID: site.ID, Kind: model.KindBudget, Name: "Course", Limit: common.ProjectQuota{}, InheritsLimit: true, EligibleRequesters: common.TokenList{"group:course"}, AutoApprove: &model.AutoApprove{}})
	mustCreate(t, svc, tree.CreateNodeRequest{ParentID: site.ID, Kind: model.KindBudget, Name: "Asked", Limit: cores(4), EligibleRequesters: common.TokenList{"group:course"}})
	mustCreate(t, svc, tree.CreateNodeRequest{ParentID: site.ID, Kind: model.KindBudget, Name: "Managed", Limit: cores(4), AdminScope: common.TokenList{"group:course"}, AutoApprove: &model.AutoApprove{}})

	got, err := svc.AutoApproveBudgetsFor(common.TokenList{"group:course"})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Name != "Course" {
		t.Fatalf("budgets = %d (%v), want Course alone", len(got), got)
	}
	if got[0].Limit[latex.ResCompileSeconds] != common.UnlimitedQuota || !slices.Contains(got[0].AvailableResources, latex.ResCompileSeconds) {
		t.Errorf("Course = %+v, want the root's -1 inherited over two levels, in scope", got[0])
	}
	if _, err := svc.AutoApproveBudgetsFor(nil); err == nil {
		t.Error("no tokens accepted")
	}
	if !svc.IsRootAdmin(common.TokenList{"GROUP:root"}) || svc.IsRootAdmin(common.TokenList{"group:course"}) {
		t.Error("IsRootAdmin")
	}
}

// The Overleaf access over the real tree (root -1): only what an auto-approve budget grants at once counts.
func TestLaTeXAccessOverTheTree(t *testing.T) {
	svc := latexSvc(t)
	if root := mustGet(t, svc, model.RootNodeID); root.Limit[latex.ResCompileSeconds] != common.UnlimitedQuota || root.Limit[latex.ResStorageMB] != common.UnlimitedQuota {
		t.Fatalf("root limit = %v, want latex-compile-seconds and latex-storage-mb -1", root.Limit)
	}
	site := mustCreate(t, svc, tree.CreateNodeRequest{ParentID: model.RootNodeID, Kind: model.KindBudget, Name: "Site", Limit: common.ProjectQuota{}, InheritsLimit: true})
	// Requests wait for a decision there, although LaTeX is inherited (-1): no access.
	mustCreate(t, svc, tree.CreateNodeRequest{ParentID: site.ID, Kind: model.KindBudget, Name: "ZWR", Limit: common.ProjectQuota{}, InheritsLimit: true, EligibleRequesters: common.TokenList{"group:leiter"}})
	// Auto-approve with a limit of its own without latex: nothing (a missing key is 0, not the parent's -1), even right under the root.
	mustCreate(t, svc, tree.CreateNodeRequest{ParentID: site.ID, Kind: model.KindBudget, Name: "Studierende", Limit: cores(4), EligibleRequesters: common.TokenList{"group:students"}, AutoApprove: &model.AutoApprove{}})
	mustCreate(t, svc, tree.CreateNodeRequest{ParentID: model.RootNodeID, Kind: model.KindBudget, Name: "Base", Limit: cores(4), EligibleRequesters: common.TokenList{"group:staff"}, AutoApprove: &model.AutoApprove{}})
	// Auto-approve with latex: a pool grants the budget's value; a per-requester limit caps it, and where it names no latex nothing is granted at once.
	mustCreate(t, svc, tree.CreateNodeRequest{ParentID: site.ID, Kind: model.KindBudget, Name: "Thesis", Limit: common.ProjectQuota{latex.ResCompileSeconds: 240}, EligibleRequesters: common.TokenList{"group:thesis"}, AutoApprove: &model.AutoApprove{}})
	mustCreate(t, svc, tree.CreateNodeRequest{ParentID: site.ID, Kind: model.KindBudget, Name: "Lab", Limit: common.ProjectQuota{"cores": 8, latex.ResCompileSeconds: 600, latex.ResAI: 1, latex.ResStorageMB: 4096}, EligibleRequesters: common.TokenList{"group:lab"}, AutoApprove: &model.AutoApprove{PerRequesterLimit: common.ProjectQuota{"cores": 2, latex.ResCompileSeconds: 300, latex.ResAI: 1, latex.ResStorageMB: 1024}}, AllowSubBudgetRequests: new(false)})
	// Storage from an inheriting auto-approve budget: the root's -1, the catalogue's max.
	mustCreate(t, svc, tree.CreateNodeRequest{ParentID: site.ID, Kind: model.KindBudget, Name: "Inherits", Limit: common.ProjectQuota{}, InheritsLimit: true, EligibleRequesters: common.TokenList{"group:inherits"}, AutoApprove: &model.AutoApprove{}})
	mustCreate(t, svc, tree.CreateNodeRequest{ParentID: site.ID, Kind: model.KindBudget, Name: "Explicit storage", Limit: common.ProjectQuota{latex.ResCompileSeconds: 200, latex.ResStorageMB: 3000}, EligibleRequesters: common.TokenList{"group:explicit"}, AutoApprove: &model.AutoApprove{}})
	mustCreate(t, svc, tree.CreateNodeRequest{ParentID: site.ID, Kind: model.KindBudget, Name: "Unlimited storage", Limit: common.ProjectQuota{latex.ResCompileSeconds: 200, latex.ResStorageMB: -1}, EligibleRequesters: common.TokenList{"group:unlimited"}, AutoApprove: &model.AutoApprove{}})
	mustCreate(t, svc, tree.CreateNodeRequest{ParentID: site.ID, Kind: model.KindBudget, Name: "Lab without latex share", Limit: common.ProjectQuota{"cores": 8, latex.ResCompileSeconds: 600}, EligibleRequesters: common.TokenList{"group:lab2"}, AutoApprove: &model.AutoApprove{PerRequesterLimit: common.ProjectQuota{"cores": 2}}, AllowSubBudgetRequests: new(false)})

	access := func(tokens ...string) latex.Access {
		t.Helper()
		list := common.TokenList(tokens)
		budgets, err := svc.AutoApproveBudgetsFor(list)
		if err != nil {
			t.Fatal(err)
		}
		return latex.AccessOf(budgets, latexCatalog, svc.IsRootAdmin(list))
	}
	cases := []struct {
		name   string
		tokens []string
		want   latex.Access
	}{
		{"approval required, latex inherited (-1)", []string{"group:leiter"}, latex.Access{}},
		{"auto-approve without latex, under an inheriting budget", []string{"group:students"}, latex.Access{}},
		{"auto-approve without latex, right under the root", []string{"group:staff"}, latex.Access{}},
		{"auto-approve pool with compile seconds but without storage: the catalogue default", []string{"group:thesis"}, latex.Access{Access: true, CompileSeconds: 240, StorageMB: 1024}},
		{"explicit storage", []string{"group:explicit"}, latex.Access{Access: true, CompileSeconds: 200, StorageMB: 3000}},
		{"storage -1 is the catalogue's max", []string{"group:unlimited"}, latex.Access{Access: true, CompileSeconds: 200, StorageMB: 10240}},
		{"per-requester limit caps", []string{"group:lab"}, latex.Access{Access: true, CompileSeconds: 300, AI: true, StorageMB: 1024}},
		{"inherited -1 is the catalogue's max", []string{"group:inherits"}, latex.Access{Access: true, CompileSeconds: 600, AI: true, StorageMB: 10240}},
		{"per-requester limit without latex", []string{"group:lab2"}, latex.Access{}},
		{"the max over several budgets", []string{"group:thesis", "group:lab", "group:students", "group:leiter"}, latex.Access{Access: true, CompileSeconds: 300, AI: true, StorageMB: 1024}},
		{"root admin", []string{"user:root@x", "group:root"}, latex.Access{Access: true, CompileSeconds: 600, AI: true, StorageMB: 10240}},
	}
	for _, c := range cases {
		if got := access(c.tokens...); got != c.want {
			t.Errorf("%s: %+v, want %+v", c.name, got, c.want)
		}
	}
}
