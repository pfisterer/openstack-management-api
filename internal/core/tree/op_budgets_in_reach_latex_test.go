package tree_test

import (
	"context"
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

// The Overleaf access over the real tree: the root offers LaTeX unlimited (-1). A budget inheriting the root's limit offers it through every level; a budget with a limit of its own that names no latex key offers nothing (a missing key is 0, a hard cap, never "take the parent's"), even right under the root.
func TestLaTeXAccessOverTheTree(t *testing.T) {
	catalog := common.StaticCatalog{{ID: "cores", Name: "Cores"}, {ID: latex.ResCompileSeconds, Provider: latex.Provider, Area: common.AreaLaTeX, Kind: common.KindRate, Default: 180, Max: 600}, {ID: latex.ResAI, Provider: latex.Provider, Area: common.AreaLaTeX, Kind: common.KindBool, Default: 1}}
	svc := tree.NewService(nodestore.NewInMemoryStore(zap.NewNop().Sugar()), dev.NewMockRoleProvider(), catalog, rootTokens, 5*time.Second, common.DefaultMaxAuthorizedUsers, testAccounting, zap.NewNop().Sugar())
	if err := svc.Bootstrap(context.Background(), nil, nil); err != nil {
		t.Fatal(err)
	}
	root := mustGet(t, svc, model.RootNodeID)
	if root.Limit[latex.ResCompileSeconds] != common.UnlimitedQuota {
		t.Fatalf("root limit = %v, want latex-compile-seconds -1", root.Limit)
	}
	site := mustCreate(t, svc, tree.CreateNodeRequest{ParentID: model.RootNodeID, Kind: model.KindBudget, Name: "Site", Limit: common.ProjectQuota{}, InheritsLimit: true})
	mustCreate(t, svc, tree.CreateNodeRequest{ParentID: site.ID, Kind: model.KindBudget, Name: "Faculty", Limit: common.ProjectQuota{}, InheritsLimit: true, EligibleRequesters: common.TokenList{"group:faculty"}})
	mustCreate(t, svc, tree.CreateNodeRequest{ParentID: site.ID, Kind: model.KindBudget, Name: "Studierende", Limit: cores(4), EligibleRequesters: common.TokenList{"group:students"}})
	mustCreate(t, svc, tree.CreateNodeRequest{ParentID: model.RootNodeID, Kind: model.KindBudget, Name: "Base", Limit: cores(4), EligibleRequesters: common.TokenList{"group:staff"}})
	mustCreate(t, svc, tree.CreateNodeRequest{ParentID: site.ID, Kind: model.KindBudget, Name: "Thesis", Limit: common.ProjectQuota{latex.ResCompileSeconds: 240}, EligibleRequesters: common.TokenList{"group:thesis"}})

	access := func(tokens ...string) latex.Access {
		t.Helper()
		budgets, err := svc.BudgetsInReach(common.TokenList(tokens))
		if err != nil {
			t.Fatal(err)
		}
		return latex.AccessOf(budgets, catalog)
	}
	if got := access("group:faculty"); got != (latex.Access{Access: true, CompileSeconds: 600, AI: true}) {
		t.Errorf("inheriting the root's -1 over two levels: %+v, want access, 600 s, AI", got)
	}
	if got := access("group:students"); got != (latex.Access{}) {
		t.Errorf("own limit without a latex key, under an inheriting budget: %+v, want no access", got)
	}
	if got := access("group:staff"); got != (latex.Access{}) {
		t.Errorf("own limit without a latex key, right under the root (-1): %+v, want no access", got)
	}
	if got := access("group:thesis"); got != (latex.Access{Access: true, CompileSeconds: 240}) {
		t.Errorf("own limit with 240 s and no AI key: %+v, want 240 s without AI", got)
	}
	if got := access("group:root"); got != (latex.Access{Access: true, CompileSeconds: 600, AI: true}) {
		t.Errorf("root admins (managers of the root): %+v, want access through the root", got)
	}
}
