package latex

import (
	"context"
	"slices"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/pfisterer/openstack-management-api/internal/common"
	"github.com/pfisterer/openstack-management-api/internal/core/model"
)

func TestProjectOf(t *testing.T) {
	end := "2027-03-31"
	n := model.Node{ID: "p_1", Name: "Thesis", Status: model.StatusApproved, Owner: "user:o@example.org", TerminationDate: &end,
		AuthorizedUsers: []common.AuthorizedUser{{Token: "group:course", Role: "reader"}, {Token: "user:o@example.org", Role: "member"}, {Token: "user:t@example.org", Role: "member"}},
		Limit:           common.ProjectQuota{ResCompileSeconds: 300, ResAI: 0}}
	p := ProjectOf(n)
	if p.ID != "p_1" || p.Name != "Thesis" || p.Status != model.StatusApproved || p.TerminationDate == nil || *p.TerminationDate != end {
		t.Errorf("project = %+v", p)
	}
	if !slices.Equal(p.AuthorizedUsers, []string{"user:o@example.org", "group:course", "user:t@example.org"}) {
		t.Errorf("members = %v (owner first, each once, every role)", p.AuthorizedUsers)
	}
	if p.CompileSeconds != 300 || p.AI != 0 {
		t.Errorf("level = %d s, ai %d; want 300 s, ai 0 (named values hold)", p.CompileSeconds, p.AI)
	}

	// Nothing named: the basic level.
	basic := ProjectOf(model.Node{ID: "p_2", Limit: common.ProjectQuota{ResAI: 1}})
	if basic.CompileSeconds != DefaultCompileSeconds || basic.AI != 1 || basic.AuthorizedUsers == nil {
		t.Errorf("basic = %+v, want %d s, ai 1, members [] not null", basic, DefaultCompileSeconds)
	}
	if p := ProjectOf(model.Node{ID: "p_3", Limit: common.ProjectQuota{ResCompileSeconds: 60}}); p.AI != DefaultAI {
		t.Errorf("ai not named = %d, want the default %d", p.AI, DefaultAI)
	}
}

func TestConfigured(t *testing.T) {
	if Configured([]common.Resource{{ID: "cores", Provider: "openstack"}, {ID: "llm-rpm", Provider: "aiaas"}}) {
		t.Error("configured without a latex resource")
	}
	if !Configured([]common.Resource{{ID: ResCompileSeconds, Provider: Provider, Area: common.AreaLaTeX}}) {
		t.Error("not configured with a latex resource")
	}
}

type fakeTree struct {
	leaves  []model.Node
	marked  map[string]string
	removed []string
}

func (f *fakeTree) Leaves(_ context.Context, statuses []string) ([]model.Node, error) {
	var out []model.Node
	for _, n := range f.leaves {
		if slices.Contains(statuses, n.Status) {
			out = append(out, n)
		}
	}
	return out, nil
}
func (f *fakeTree) Changes() <-chan struct{} { return nil }
func (f *fakeTree) RecordExternalID(_ context.Context, leafID, externalID string) error {
	f.marked[leafID] = externalID
	return nil
}
func (f *fakeTree) RemoveRetired(_ context.Context, leafID string) (bool, error) {
	f.removed = append(f.removed, leafID)
	return true, nil
}

func TestPass(t *testing.T) {
	now := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)
	released := func(id string, day time.Time, flags ...string) model.Node {
		return model.Node{ID: id, Kind: model.KindProject, Status: model.StatusReleased, Flags: flags,
			History: []model.HistoryEntry{{Timestamp: day.Format(time.RFC3339), StatusTo: model.StatusReleased}}}
	}
	bound := model.Node{ID: "p_bound", Kind: model.KindProject, Status: model.StatusApproved}
	bound.EditBinding(Provider, func(b *model.Binding) { b.ExternalID = "p_bound" })
	f := &fakeTree{marked: map[string]string{}, leaves: []model.Node{
		{ID: "p_new", Kind: model.KindProject, Status: model.StatusApproved},
		{ID: "p_change", Kind: model.KindProject, Status: model.StatusChangePending},
		bound,
		{ID: "p_pending", Kind: model.KindProject, Status: model.StatusPending},
		released("p_recent", now.AddDate(0, 0, -3)),
		released("p_due", now.AddDate(0, 0, -40)),
		released("p_asked", now.AddDate(0, 0, -1), model.FlagDeleteRequested),
	}}
	s := &Syncer{Tree: f, GraceDays: 30, Log: zap.NewNop().Sugar(), now: func() time.Time { return now }}
	res, err := s.Pass(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(f.marked) != 2 || f.marked["p_new"] != "p_new" || f.marked["p_change"] != "p_change" {
		t.Errorf("marked = %v, want the two active ones without a binding, by their own id", f.marked)
	}
	slices.Sort(f.removed)
	if !slices.Equal(f.removed, []string{"p_asked", "p_due"}) {
		t.Errorf("removed = %v, want the one past its grace and the one whose deletion was asked for", f.removed)
	}
	if res.Marked != 2 || res.Removed != 2 || res.Failed != 0 {
		t.Errorf("result = %+v", res)
	}

	// Without a grace period a released project stays until its deletion is asked for.
	f.removed = nil
	s.GraceDays = 0
	if _, err := s.Pass(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(f.removed, []string{"p_asked"}) {
		t.Errorf("removed without grace = %v", f.removed)
	}
}

func TestAccessOf(t *testing.T) {
	catalog := []common.Resource{{ID: "cores"}, {ID: ResCompileSeconds, Provider: Provider, Kind: common.KindRate, Default: 180, Max: 600}, {ID: ResAI, Provider: Provider, Kind: common.KindBool, Default: 1}, {ID: ResStorageMB, Provider: Provider, Kind: common.KindRate, Default: 1024, Max: 10240}}
	pool := &model.AutoApprove{}
	budget := func(policy *model.AutoApprove, limit common.ProjectQuota, scope ...string) model.Node {
		return model.Node{Kind: model.KindBudget, Limit: limit, AvailableResources: scope, AutoApprove: policy}
	}
	share := func(q common.ProjectQuota) *model.AutoApprove { return &model.AutoApprove{PerRequesterLimit: q} }
	cases := []struct {
		name    string
		budgets []model.Node
		want    Access
	}{
		{"no budget", nil, Access{}},
		{"no latex offered", []model.Node{budget(pool, common.ProjectQuota{"cores": 4}, "cores")}, Access{}},
		{"no auto-approve", []model.Node{budget(nil, common.ProjectQuota{ResCompileSeconds: -1, ResAI: -1}, ResCompileSeconds, ResAI)}, Access{}},
		{"0 is no offer", []model.Node{budget(pool, common.ProjectQuota{ResCompileSeconds: 0, ResAI: 1}, ResAI)}, Access{}},
		{"AI alone gives no access", []model.Node{budget(pool, common.ProjectQuota{ResAI: 1}, ResAI)}, Access{}},
		{"the most generous value, AI from any budget", []model.Node{budget(pool, common.ProjectQuota{ResCompileSeconds: 120}, ResCompileSeconds), budget(pool, common.ProjectQuota{ResCompileSeconds: 300, ResAI: 0}, ResCompileSeconds), budget(pool, common.ProjectQuota{ResAI: 1}, ResAI)}, Access{Access: true, CompileSeconds: 300, AI: true, StorageMB: 1024}},
		{"unlimited is the catalogue's max", []model.Node{budget(pool, common.ProjectQuota{ResCompileSeconds: -1, ResAI: -1}, ResCompileSeconds, ResAI)}, Access{Access: true, CompileSeconds: 600, AI: true, StorageMB: 1024}},
		{"above the max is capped", []model.Node{budget(pool, common.ProjectQuota{ResCompileSeconds: 900}, ResCompileSeconds)}, Access{Access: true, CompileSeconds: 600, StorageMB: 1024}},
		{"out of scope counts nothing", []model.Node{budget(pool, common.ProjectQuota{ResCompileSeconds: 300})}, Access{}},
		{"unnamed counts only at the root", []model.Node{budget(pool, common.ProjectQuota{"cores": -1}, "cores", ResCompileSeconds)}, Access{}},
		{"per-requester limit caps", []model.Node{budget(share(common.ProjectQuota{ResCompileSeconds: 200, ResAI: 1}), common.ProjectQuota{ResCompileSeconds: -1, ResAI: -1}, ResCompileSeconds, ResAI)}, Access{Access: true, CompileSeconds: 200, AI: true, StorageMB: 1024}},
		{"per-requester limit unlimited", []model.Node{budget(share(common.ProjectQuota{ResCompileSeconds: -1}), common.ProjectQuota{ResCompileSeconds: 400, ResAI: 1}, ResCompileSeconds, ResAI)}, Access{Access: true, CompileSeconds: 400, StorageMB: 1024}},
		{"per-requester limit without latex", []model.Node{budget(share(common.ProjectQuota{"cores": 2}), common.ProjectQuota{ResCompileSeconds: -1}, ResCompileSeconds)}, Access{}},
		{"storage alone gives no access", []model.Node{budget(pool, common.ProjectQuota{ResStorageMB: 2048}, ResStorageMB)}, Access{}},
		{"storage from the budget's limit", []model.Node{budget(pool, common.ProjectQuota{ResCompileSeconds: 180, ResStorageMB: 2048}, ResCompileSeconds, ResStorageMB)}, Access{Access: true, CompileSeconds: 180, StorageMB: 2048}},
		{"storage not named is the catalogue default, never 0 (unlimited downstream)", []model.Node{budget(pool, common.ProjectQuota{ResCompileSeconds: 180}, ResCompileSeconds, ResStorageMB)}, Access{Access: true, CompileSeconds: 180, StorageMB: 1024}},
		{"compile seconds without storage in scope: the default", []model.Node{budget(pool, common.ProjectQuota{ResCompileSeconds: 180}, ResCompileSeconds)}, Access{Access: true, CompileSeconds: 180, StorageMB: 1024}},
		{"storage 0: the default", []model.Node{budget(pool, common.ProjectQuota{ResCompileSeconds: 180, ResStorageMB: 0}, ResCompileSeconds, ResStorageMB)}, Access{Access: true, CompileSeconds: 180, StorageMB: 1024}},
		{"explicit storage below the default is kept", []model.Node{budget(pool, common.ProjectQuota{ResCompileSeconds: 180, ResStorageMB: 300}, ResCompileSeconds, ResStorageMB)}, Access{Access: true, CompileSeconds: 180, StorageMB: 300}},
		{"storage unlimited is the catalogue's max", []model.Node{budget(pool, common.ProjectQuota{ResCompileSeconds: 180, ResStorageMB: -1}, ResCompileSeconds, ResStorageMB)}, Access{Access: true, CompileSeconds: 180, StorageMB: 10240}},
		{"storage above the max is capped", []model.Node{budget(pool, common.ProjectQuota{ResCompileSeconds: 180, ResStorageMB: 20000}, ResCompileSeconds, ResStorageMB)}, Access{Access: true, CompileSeconds: 180, StorageMB: 10240}},
		{"storage: the max over budgets, from another budget than the compile time", []model.Node{budget(pool, common.ProjectQuota{ResCompileSeconds: 300, ResStorageMB: 512}, ResCompileSeconds, ResStorageMB), budget(pool, common.ProjectQuota{ResStorageMB: 4096}, ResStorageMB)}, Access{Access: true, CompileSeconds: 300, StorageMB: 4096}},
		{"storage capped by the per-requester limit", []model.Node{budget(share(common.ProjectQuota{ResCompileSeconds: 200, ResStorageMB: 1024}), common.ProjectQuota{ResCompileSeconds: -1, ResStorageMB: -1}, ResCompileSeconds, ResStorageMB)}, Access{Access: true, CompileSeconds: 200, StorageMB: 1024}},
		{"storage missing in the per-requester limit: the default", []model.Node{budget(share(common.ProjectQuota{ResCompileSeconds: 200}), common.ProjectQuota{ResCompileSeconds: -1, ResStorageMB: -1}, ResCompileSeconds, ResStorageMB)}, Access{Access: true, CompileSeconds: 200, StorageMB: 1024}},
		{"storage per-requester unlimited", []model.Node{budget(share(common.ProjectQuota{ResCompileSeconds: -1, ResStorageMB: -1}), common.ProjectQuota{ResCompileSeconds: 300, ResStorageMB: 3000}, ResCompileSeconds, ResStorageMB)}, Access{Access: true, CompileSeconds: 300, StorageMB: 3000}},
		{"storage without auto-approve counts nothing: the default", []model.Node{budget(pool, common.ProjectQuota{ResCompileSeconds: 180}, ResCompileSeconds), budget(nil, common.ProjectQuota{ResStorageMB: 4096}, ResStorageMB)}, Access{Access: true, CompileSeconds: 180, StorageMB: 1024}},
	}
	for _, c := range cases {
		if got := AccessOf(c.budgets, catalog, false); got != c.want {
			t.Errorf("%s: %+v, want %+v", c.name, got, c.want)
		}
	}
	root := model.Node{ID: model.RootNodeID, Kind: model.KindBudget, Limit: common.ProjectQuota{"cores": -1}, AvailableResources: []string{"cores", ResCompileSeconds, ResStorageMB}, AutoApprove: pool}
	if got := AccessOf([]model.Node{root}, catalog, false); got != (Access{Access: true, CompileSeconds: 600, StorageMB: 10240}) {
		t.Errorf("the root naming nothing: %+v, want the whole catalogue", got)
	}
	if got := AccessOf(nil, catalog, true); got != (Access{Access: true, CompileSeconds: 600, AI: true, StorageMB: 10240}) {
		t.Errorf("root admin: %+v", got)
	}
	if got := AccessOf(nil, []common.Resource{{ID: "cores"}}, true); got != (Access{}) {
		t.Errorf("without latex in the catalogue, even a root admin: %+v", got)
	}
	if got := AccessOf(nil, []common.Resource{{ID: ResCompileSeconds, Kind: common.KindRate}}, true); got.CompileSeconds != DefaultCompileSeconds || got.AI {
		t.Errorf("catalogue without max and without latex-ai: %+v, want the default %d, no AI", got, DefaultCompileSeconds)
	}
	if got := AccessOf(nil, []common.Resource{{ID: ResCompileSeconds, Kind: common.KindRate}, {ID: ResStorageMB, Kind: common.KindRate}}, true); got.StorageMB != DefaultStorageMB {
		t.Errorf("storage without max for a root admin: %+v, want the default %d", got, DefaultStorageMB)
	}
	if got := AccessOf(nil, []common.Resource{{ID: ResCompileSeconds, Kind: common.KindRate}, {ID: ResStorageMB, Kind: common.KindRate, Withdrawn: true}}, true); got.StorageMB != DefaultStorageMB {
		t.Errorf("withdrawn storage for a root admin: %+v, want the default %d (0 would be unlimited)", got, DefaultStorageMB)
	}
	// Access never comes with storage 0: the Overleaf side reads 0 as unlimited.
	withCompile := []model.Node{budget(pool, common.ProjectQuota{ResCompileSeconds: 180}, ResCompileSeconds)}
	if got := AccessOf(withCompile, []common.Resource{{ID: ResCompileSeconds, Kind: common.KindRate}}, false); got.StorageMB != DefaultStorageMB {
		t.Errorf("catalogue without latex-storage-mb: %+v, want the default %d", got, DefaultStorageMB)
	}
	if got := AccessOf(withCompile, []common.Resource{{ID: ResCompileSeconds, Kind: common.KindRate}, {ID: ResStorageMB, Kind: common.KindRate, Default: 2048, Max: 10240}}, false); got.StorageMB != 2048 {
		t.Errorf("the catalogue's own default: %+v, want 2048", got)
	}
}
