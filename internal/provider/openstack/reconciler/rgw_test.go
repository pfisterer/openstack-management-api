package reconciler

import (
	"context"
	"errors"
	"math"
	"testing"
	"time"

	"github.com/pfisterer/openstack-management-api/internal/core/tree"

	"github.com/pfisterer/openstack-management-api/internal/common"
	"github.com/pfisterer/openstack-management-api/internal/core/model"
	osclient "github.com/pfisterer/openstack-management-api/internal/provider/openstack/client"
	"github.com/pfisterer/openstack-management-api/internal/provider/openstack/rgw"
)

const gib = int64(1024 * 1024 * 1024)

func rgwReconciler(admin rgw.Admin, defs ...osclient.ManagedResource) *Reconciler {
	r := testReconciler(nil, Config{RGW: admin})
	r.catalog = osclient.StaticManaged(defs)
	return r
}

// rgwLeaf is a leaf with limit whose OpenStack binding already stores inUse.
func rgwLeaf(limit, inUse common.ProjectQuota) model.Node {
	n := model.Node{ID: "leaf", Limit: limit}
	n.EditBinding(osclient.Provider, func(b *model.Binding) { b.ExternalID = "p"; b.InUse = inUse })
	return n
}

var objectGB = osclient.ManagedResource{ID: "object-gb", Name: "Object storage", Unit: "GB", RGWQuota: true, OSOvercommitCheck: true}

func TestSyncRGW_SetsQuotaInBytes(t *testing.T) {
	cases := map[string]struct {
		limit int
		want  int64
	}{
		"five":      {5, 5 * gib},
		"unlimited": {common.UnlimitedQuota, -1},
		"zero":      {0, 0},
		"huge":      {math.MaxInt, math.MaxInt64},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			f := rgw.NewFake()
			f.Users["proj-1"] = &rgw.FakeUser{}
			r := rgwReconciler(f, objectGB)
			r.syncRGW(context.Background(), &rgwPass{}, rgwLeaf(common.ProjectQuota{"object-gb": tc.limit}, nil), "proj-1")
			if len(f.QuotaCalls) != 1 || f.QuotaCalls[0].UID != "proj-1" || f.QuotaCalls[0].MaxBytes != tc.want {
				t.Fatalf("calls = %+v, want one for proj-1 with %d", f.QuotaCalls, tc.want)
			}
		})
	}
}

func TestSyncRGW_UsageRoundedUpToWholeGB(t *testing.T) {
	f := rgw.NewFake()
	f.Users["p"] = &rgw.FakeUser{Usage: rgw.Usage{Bytes: gib*5/2 + 1}}
	got := rgwReconciler(f, objectGB).syncRGW(context.Background(), &rgwPass{}, rgwLeaf(common.ProjectQuota{"object-gb": 10}, nil), "p")
	if got.InUse["object-gb"] != 3 || got.Overcommitted || len(got.Errs) != 0 {
		t.Fatalf("got %+v", got)
	}
}

func TestSyncRGW_ExactGBIsNotRoundedUp(t *testing.T) {
	f := rgw.NewFake()
	f.Users["p"] = &rgw.FakeUser{Usage: rgw.Usage{Bytes: 2 * gib}}
	got := rgwReconciler(f, objectGB).syncRGW(context.Background(), &rgwPass{}, rgwLeaf(common.ProjectQuota{"object-gb": 10}, nil), "p")
	if got.InUse["object-gb"] != 2 {
		t.Fatalf("in use = %d, want 2", got.InUse["object-gb"])
	}
}

func TestSyncRGW_OvercommitWhenOverLimit(t *testing.T) {
	f := rgw.NewFake()
	f.Users["p"] = &rgw.FakeUser{Usage: rgw.Usage{Bytes: 6 * gib}}
	r := rgwReconciler(f, objectGB)
	if got := r.syncRGW(context.Background(), &rgwPass{}, rgwLeaf(common.ProjectQuota{"object-gb": 5}, nil), "p"); !got.Overcommitted {
		t.Error("6 GB over a limit of 5 must be overcommitted")
	}
	if got := r.syncRGW(context.Background(), &rgwPass{}, rgwLeaf(common.ProjectQuota{"object-gb": common.UnlimitedQuota}, nil), "p"); got.Overcommitted {
		t.Error("unlimited is never overcommitted")
	}
}

func TestSyncRGW_CreatesMissingUserWithQuota(t *testing.T) {
	f := rgw.NewFake()
	leaf := rgwLeaf(common.ProjectQuota{"object-gb": 5}, nil)
	leaf.Name = "Labor"
	got := rgwReconciler(f, objectGB).syncRGW(context.Background(), &rgwPass{}, leaf, "p")
	if len(got.Errs) != 0 {
		t.Fatalf("errs = %v, want none", got.Errs)
	}
	if len(f.CreateCalls) != 1 || f.CreateCalls[0].UID != "p" || f.CreateCalls[0].DisplayName != buildProjectName(leaf) {
		t.Fatalf("create calls = %+v, want one for p named as the Keystone project", f.CreateCalls)
	}
	if u := f.Users["p"]; u == nil || u.QuotaBytes != 5*gib {
		t.Fatalf("user = %+v, want the quota set right away", u)
	}
	if v, ok := got.InUse["object-gb"]; !ok || v != 0 {
		t.Errorf("in use = %v, want 0 measured", got.InUse)
	}
}

func TestSyncRGW_ExistingUserIsNotCreated(t *testing.T) {
	f := rgw.NewFake()
	f.Users["p"] = &rgw.FakeUser{}
	rgwReconciler(f, objectGB).syncRGW(context.Background(), &rgwPass{}, rgwLeaf(common.ProjectQuota{"object-gb": 5}, nil), "p")
	if len(f.CreateCalls) != 0 {
		t.Fatalf("create calls = %+v, want none", f.CreateCalls)
	}
}

func TestSyncRGW_FailedCreateIsASyncError(t *testing.T) {
	f := rgw.NewFake()
	f.CreateErr = errors.New("denied")
	got := rgwReconciler(f, objectGB).syncRGW(context.Background(), &rgwPass{}, rgwLeaf(common.ProjectQuota{"object-gb": 5}, nil), "p")
	if len(got.Errs) != 1 {
		t.Fatalf("errs = %+v, want one on object-gb", got.Errs)
	}
	if _, ok := got.InUse["object-gb"]; ok {
		t.Error("no usage may be reported for a user that could not be created")
	}
}

func TestSyncRGW_FailurePinsSyncErrorOnTheResourceOnly(t *testing.T) {
	f := rgw.NewFake()
	f.Err = errors.New("boom")
	cores := osclient.ManagedResource{ID: "cores", OSQuotaField: "cores"}
	got := rgwReconciler(f, cores, objectGB).syncRGW(context.Background(), &rgwPass{}, rgwLeaf(common.ProjectQuota{"object-gb": 5}, nil), "p")
	if len(got.Errs) != 1 || got.Errs["object-gb"].Kind != model.SyncKindQuota {
		t.Fatalf("errs = %+v, want one quota error on object-gb", got.Errs)
	}
	if _, ok := got.InUse["object-gb"]; ok {
		t.Error("a failed read must not report usage")
	}
	if len(got.Attempted) != 1 || got.Attempted[0] != "object-gb" {
		t.Errorf("attempted = %v", got.Attempted)
	}
}

func TestSyncRGW_OffWithoutClientOrResource(t *testing.T) {
	f := rgw.NewFake()
	f.Users["p"] = &rgw.FakeUser{}
	limit := common.ProjectQuota{"object-gb": 5}
	if got := rgwReconciler(nil, objectGB).syncRGW(context.Background(), &rgwPass{}, rgwLeaf(limit, nil), "p"); got.InUse != nil || got.Attempted != nil {
		t.Errorf("nil client: %+v", got)
	}
	got := rgwReconciler(f, osclient.ManagedResource{ID: "cores", OSQuotaField: "cores"}).syncRGW(context.Background(), &rgwPass{}, rgwLeaf(limit, nil), "p")
	if len(f.QuotaCalls) != 0 || got.Attempted != nil {
		t.Errorf("no rgw resource: calls %v, %+v", f.QuotaCalls, got)
	}
}

func TestSyncRGW_DryRunDoesNothing(t *testing.T) {
	f := rgw.NewFake()
	f.Users["p"] = &rgw.FakeUser{}
	r := rgwReconciler(f, objectGB)
	r.cfg.DryRun = true
	r.syncRGW(context.Background(), &rgwPass{}, rgwLeaf(common.ProjectQuota{"object-gb": 5}, nil), "p")
	if len(f.QuotaCalls) != 0 {
		t.Errorf("calls = %v", f.QuotaCalls)
	}
}

func TestQuotaSyncErrors_RGWServicePinsOnlyRGWResources(t *testing.T) {
	defs := []osclient.ManagedResource{{ID: "cores", OSQuotaField: "cores"}, objectGB}
	got := quotaSyncErrors(defs, &osclient.QuotaUpdateError{Service: osclient.QuotaServiceRGW, Err: errors.New("x")})
	if _, ok := got["object-gb"]; !ok || len(got) != 1 {
		t.Errorf("got %v", got)
	}
	got = quotaSyncErrors(defs, &osclient.QuotaUpdateError{Service: osclient.QuotaServiceCompute, Err: errors.New("x")})
	if _, ok := got["object-gb"]; ok {
		t.Errorf("a compute failure must not pin on object-gb: %v", got)
	}
}

func TestQuotaDefs_ExcludeRGWResources(t *testing.T) {
	got := quotaDefs([]osclient.ManagedResource{{ID: "cores", OSQuotaField: "cores"}, objectGB})
	if len(got) != 1 || got[0].ID != "cores" {
		t.Errorf("quotaDefs = %v, want only cores, or a compute failure would pin on object-gb", resourceIDs(got))
	}
}

// What the pass stores is the observation, which replaces the stored usage wholesale: a stored object-gb has to be in it when RGW did not measure, or the charge falls back to the limit.
func TestSyncRGW_StoredUsageSurvivesAnError(t *testing.T) {
	f := rgw.NewFake()
	f.Err = errors.New("boom")
	r := rgwReconciler(f, objectGB)
	leaf := rgwLeaf(common.ProjectQuota{"object-gb": 5}, common.ProjectQuota{"object-gb": 4, "cores": 2})
	out := r.syncRGW(context.Background(), &rgwPass{}, leaf, "p")
	obs := out.observation(&tree.Observation{InUse: common.ProjectQuota{"cores": 2}}, leaf.Binding(osclient.Provider))
	tree.Observe(&leaf, osclient.Provider, "p", obs)
	if got := leaf.Binding(osclient.Provider).InUse; got["object-gb"] != 4 || got["cores"] != 2 {
		t.Fatalf("in use = %v, want object-gb 4 kept", got)
	}
	if len(out.Errs) != 1 {
		t.Fatalf("errs = %v", out.Errs)
	}
	// Recovery: measured again, attempted and without an error, which clears the stored one.
	f.Err = nil
	f.Users["p"] = &rgw.FakeUser{Usage: rgw.Usage{Bytes: 2 * gib}}
	out = r.syncRGW(context.Background(), &rgwPass{}, leaf, "p")
	if len(out.Errs) != 0 || len(out.Attempted) != 1 || out.InUse["object-gb"] != 2 {
		t.Fatalf("after recovery: %+v", out)
	}
}

func TestSyncRGW_StoredUsageSurvivesMissingUser(t *testing.T) {
	f := rgw.NewFake()
	f.CreateErr = errors.New("denied")
	r := rgwReconciler(f, objectGB)
	leaf := rgwLeaf(common.ProjectQuota{"object-gb": 5}, common.ProjectQuota{"object-gb": 4})
	out := r.syncRGW(context.Background(), &rgwPass{}, leaf, "p")
	obs := out.observation(&tree.Observation{InUse: common.ProjectQuota{}}, leaf.Binding(osclient.Provider))
	if obs.InUse["object-gb"] != 4 {
		t.Fatalf("in use = %v", obs.InUse)
	}
}

// A nil observation of OpenStack must not lose a measurement of RGW, and must not wipe the other stored usage either.
func TestSyncRGW_MeasurementWithoutOpenStackObservation(t *testing.T) {
	f := rgw.NewFake()
	f.Users["p"] = &rgw.FakeUser{Usage: rgw.Usage{Bytes: 3 * gib}}
	r := rgwReconciler(f, objectGB)
	leaf := rgwLeaf(common.ProjectQuota{"object-gb": 5}, common.ProjectQuota{"cores": 2})
	out := r.syncRGW(context.Background(), &rgwPass{}, leaf, "p")
	obs := out.observation(nil, leaf.Binding(osclient.Provider))
	if obs == nil || obs.InUse["object-gb"] != 3 || obs.InUse["cores"] != 2 {
		t.Fatalf("obs = %+v", obs)
	}
	f.Users["p"].Usage.Bytes = 0
	f.Err = errors.New("boom")
	if obs := r.syncRGW(context.Background(), &rgwPass{}, leaf, "p").observation(nil, leaf.Binding(osclient.Provider)); obs != nil {
		t.Errorf("nothing measured and no observation: want nil, got %+v", obs)
	}
}

func TestSyncRGW_BreakerSkipsTheRestOfThePassAfterAnUnreachableRGW(t *testing.T) {
	f := rgw.NewFake()
	f.Err = context.DeadlineExceeded
	r := rgwReconciler(f, objectGB)
	pass := &rgwPass{}
	var outs []rgwOutcome
	for _, uid := range []string{"a", "b", "c"} {
		outs = append(outs, r.syncRGW(context.Background(), pass, rgwLeaf(common.ProjectQuota{"object-gb": 5}, common.ProjectQuota{"object-gb": 4}), uid))
	}
	if len(f.QuotaCalls) != 1 {
		t.Fatalf("calls = %d, want 1: the others are skipped", len(f.QuotaCalls))
	}
	if len(outs[0].Errs) != 1 || len(outs[1].Errs) != 0 || outs[1].Attempted != nil {
		t.Errorf("the first pins the error, the skipped ones neither set nor clear: %+v %+v", outs[0], outs[1])
	}
	if outs[1].InUse["object-gb"] != 4 {
		t.Errorf("a skipped project keeps its stored usage: %v", outs[1].InUse)
	}
	// A new pass tries again.
	r.syncRGW(context.Background(), &rgwPass{}, rgwLeaf(common.ProjectQuota{"object-gb": 5}, nil), "d")
	if len(f.QuotaCalls) != 2 {
		t.Errorf("calls = %d, want 2", len(f.QuotaCalls))
	}
}

func TestSyncRGW_BreakerIgnoresOtherFailures(t *testing.T) {
	for name, err := range map[string]error{"4xx": errors.New("rgw: PUT /admin/user: status 403 AccessDenied"), "other": errors.New("boom")} {
		f := rgw.NewFake()
		f.Err = err
		r := rgwReconciler(f, objectGB)
		pass := &rgwPass{}
		r.syncRGW(context.Background(), pass, rgwLeaf(common.ProjectQuota{"object-gb": 5}, nil), "a")
		r.syncRGW(context.Background(), pass, rgwLeaf(common.ProjectQuota{"object-gb": 5}, nil), "b")
		if len(f.QuotaCalls) != 2 {
			t.Errorf("%s: calls = %d, want 2", name, len(f.QuotaCalls))
		}
	}
	f := rgw.NewFake()
	f.Err = errors.New("rgw: PUT /admin/user: status 503 ")
	pass := &rgwPass{}
	r := rgwReconciler(f, objectGB)
	r.syncRGW(context.Background(), pass, rgwLeaf(common.ProjectQuota{"object-gb": 5}, nil), "a")
	r.syncRGW(context.Background(), pass, rgwLeaf(common.ProjectQuota{"object-gb": 5}, nil), "b")
	if len(f.QuotaCalls) != 1 {
		t.Errorf("5xx must trip the breaker: calls = %d", len(f.QuotaCalls))
	}
}

// hangingAdmin never answers until its context ends.
type hangingAdmin struct{ rgw.Admin }

func (hangingAdmin) SetUserQuota(ctx context.Context, _ string, _ int64) error {
	<-ctx.Done()
	return ctx.Err()
}

func TestSyncRGW_EachCallHasATimeout(t *testing.T) {
	r := rgwReconciler(hangingAdmin{}, objectGB)
	r.rgwTimeout = 20 * time.Millisecond
	done := make(chan rgwOutcome, 1)
	go func() {
		done <- r.syncRGW(context.Background(), &rgwPass{}, rgwLeaf(common.ProjectQuota{"object-gb": 5}, nil), "p")
	}()
	select {
	case out := <-done:
		if len(out.Errs) != 1 {
			t.Errorf("errs = %v", out.Errs)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("a hanging RGW blocked the pass")
	}
}

// With implicit tenants (RGWTenants) a project's user is <id>$<id>, as RGW names it at the first access (tested on the HA test cluster 18.12.2026); one the RGW does not know yet is created with its quota.
func TestSyncRGW_TenantsCreateTheTenantsUser(t *testing.T) {
	f := rgw.NewFake()
	r := rgwReconciler(f, objectGB)
	r.cfg.RGWTenants = true
	got := r.syncRGW(context.Background(), &rgwPass{}, rgwLeaf(common.ProjectQuota{"object-gb": 5}, nil), "p")
	if len(got.Errs) != 0 || len(f.CreateCalls) != 1 || f.CreateCalls[0].UID != "p$p" || f.Users["p$p"] == nil || f.Users["p$p"].QuotaBytes != 5*gib {
		t.Fatalf("got %+v, creates %+v, users %+v", got, f.CreateCalls, f.Users)
	}
}

func TestSyncRGW_TenantsUseAnExistingTenantsUser(t *testing.T) {
	f := rgw.NewFake()
	f.Users["p$p"] = &rgw.FakeUser{Usage: rgw.Usage{Bytes: 2 * gib}}
	r := rgwReconciler(f, objectGB)
	r.cfg.RGWTenants = true
	got := r.syncRGW(context.Background(), &rgwPass{}, rgwLeaf(common.ProjectQuota{"object-gb": 5}, nil), "p")
	if got.InUse["object-gb"] != 2 || len(f.CreateCalls) != 0 || len(f.DeleteCalls) != 0 || f.Users["p$p"].QuotaBytes != 5*gib {
		t.Fatalf("got %+v, creates %+v, deletes %+v", got, f.CreateCalls, f.DeleteCalls)
	}
}

// A project that stored before the switch keeps its user without a tenant: RGW still logs it in there, and its buckets are there.
func TestSyncRGW_TenantsKeepAUserWithBuckets(t *testing.T) {
	f := rgw.NewFake()
	f.Users["p"] = &rgw.FakeUser{Usage: rgw.Usage{Bytes: gib}, Buckets: []rgw.Bucket{{Name: "daten"}}}
	r := rgwReconciler(f, objectGB)
	r.cfg.RGWTenants = true
	got := r.syncRGW(context.Background(), &rgwPass{}, rgwLeaf(common.ProjectQuota{"object-gb": 5}, nil), "p")
	if got.InUse["object-gb"] != 1 || len(f.CreateCalls) != 0 || len(f.DeleteCalls) != 0 || f.Users["p"].QuotaBytes != 5*gib || f.Users["p$p"] != nil {
		t.Fatalf("got %+v, creates %+v, deletes %+v, users %+v", got, f.CreateCalls, f.DeleteCalls, f.Users)
	}
}

// The users without a tenant the reconciler created before the switch own nothing: they go, and the project gets the tenant's user, so its people get their own namespace.
func TestSyncRGW_TenantsMoveAnEmptyUser(t *testing.T) {
	f := rgw.NewFake()
	f.Users["p"] = &rgw.FakeUser{QuotaBytes: 5 * gib}
	r := rgwReconciler(f, objectGB)
	r.cfg.RGWTenants = true
	got := r.syncRGW(context.Background(), &rgwPass{}, rgwLeaf(common.ProjectQuota{"object-gb": 5}, nil), "p")
	if len(got.Errs) != 0 || f.Users["p"] != nil || f.Users["p$p"] == nil || f.Users["p$p"].QuotaBytes != 5*gib {
		t.Fatalf("got %+v, users %+v", got, f.Users)
	}
	if len(f.DeleteCalls) != 1 || f.DeleteCalls[0] != "p" {
		t.Fatalf("deletes %+v", f.DeleteCalls)
	}
}

// Without tenants nothing is looked up, deleted or created under another name: the user is the bare project ID, as before.
func TestSyncRGW_WithoutTenantsTheBareID(t *testing.T) {
	f := rgw.NewFake()
	f.Users["p"] = &rgw.FakeUser{}
	r := rgwReconciler(f, objectGB)
	r.syncRGW(context.Background(), &rgwPass{}, rgwLeaf(common.ProjectQuota{"object-gb": 5}, nil), "p")
	if len(f.DeleteCalls) != 0 || len(f.CreateCalls) != 0 || f.Users["p"].QuotaBytes != 5*gib {
		t.Fatalf("deletes %+v, creates %+v", f.DeleteCalls, f.CreateCalls)
	}
}

// A failure while finding the user is a sync error of every object storage resource and keeps the stored usage.
func TestSyncRGW_TenantsLookupFailureIsASyncError(t *testing.T) {
	f := rgw.NewFake()
	f.Err = errors.New("rgw: status 403 AccessDenied")
	r := rgwReconciler(f, objectGB)
	r.cfg.RGWTenants = true
	got := r.syncRGW(context.Background(), &rgwPass{}, rgwLeaf(common.ProjectQuota{"object-gb": 5}, common.ProjectQuota{"object-gb": 3}), "p")
	if _, ok := got.Errs["object-gb"]; !ok || got.InUse["object-gb"] != 3 || len(f.DeleteCalls) != 0 {
		t.Fatalf("got %+v, deletes %+v", got, f.DeleteCalls)
	}
}
