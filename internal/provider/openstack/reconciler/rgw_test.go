package reconciler

import (
	"context"
	"errors"
	"math"
	"testing"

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
			r.syncRGW(context.Background(), common.ProjectQuota{"object-gb": tc.limit}, "proj-1")
			if len(f.QuotaCalls) != 1 || f.QuotaCalls[0].UID != "proj-1" || f.QuotaCalls[0].MaxBytes != tc.want {
				t.Fatalf("calls = %+v, want one for proj-1 with %d", f.QuotaCalls, tc.want)
			}
		})
	}
}

func TestSyncRGW_UsageRoundedUpToWholeGB(t *testing.T) {
	f := rgw.NewFake()
	f.Users["p"] = &rgw.FakeUser{Usage: rgw.Usage{Bytes: gib*5/2 + 1}}
	got := rgwReconciler(f, objectGB).syncRGW(context.Background(), common.ProjectQuota{"object-gb": 10}, "p")
	if got.InUse["object-gb"] != 3 || got.Overcommitted || len(got.Errs) != 0 {
		t.Fatalf("got %+v", got)
	}
}

func TestSyncRGW_ExactGBIsNotRoundedUp(t *testing.T) {
	f := rgw.NewFake()
	f.Users["p"] = &rgw.FakeUser{Usage: rgw.Usage{Bytes: 2 * gib}}
	got := rgwReconciler(f, objectGB).syncRGW(context.Background(), common.ProjectQuota{"object-gb": 10}, "p")
	if got.InUse["object-gb"] != 2 {
		t.Fatalf("in use = %d, want 2", got.InUse["object-gb"])
	}
}

func TestSyncRGW_OvercommitWhenOverLimit(t *testing.T) {
	f := rgw.NewFake()
	f.Users["p"] = &rgw.FakeUser{Usage: rgw.Usage{Bytes: 6 * gib}}
	r := rgwReconciler(f, objectGB)
	if got := r.syncRGW(context.Background(), common.ProjectQuota{"object-gb": 5}, "p"); !got.Overcommitted {
		t.Error("6 GB over a limit of 5 must be overcommitted")
	}
	if got := r.syncRGW(context.Background(), common.ProjectQuota{"object-gb": common.UnlimitedQuota}, "p"); got.Overcommitted {
		t.Error("unlimited is never overcommitted")
	}
}

func TestSyncRGW_NoSuchUserIsSkippedSilently(t *testing.T) {
	f := rgw.NewFake()
	got := rgwReconciler(f, objectGB).syncRGW(context.Background(), common.ProjectQuota{"object-gb": 5}, "p")
	if len(got.Errs) != 0 {
		t.Errorf("errs = %v, want none", got.Errs)
	}
	if _, ok := got.InUse["object-gb"]; ok {
		t.Error("no usage may be reported for a user that does not exist")
	}
}

func TestSyncRGW_FailurePinsSyncErrorOnTheResourceOnly(t *testing.T) {
	f := rgw.NewFake()
	f.Err = errors.New("boom")
	cores := osclient.ManagedResource{ID: "cores", OSQuotaField: "cores"}
	got := rgwReconciler(f, cores, objectGB).syncRGW(context.Background(), common.ProjectQuota{"object-gb": 5}, "p")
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
	if got := rgwReconciler(nil, objectGB).syncRGW(context.Background(), limit, "p"); got.InUse != nil || got.Attempted != nil {
		t.Errorf("nil client: %+v", got)
	}
	got := rgwReconciler(f, osclient.ManagedResource{ID: "cores", OSQuotaField: "cores"}).syncRGW(context.Background(), limit, "p")
	if len(f.QuotaCalls) != 0 || got.Attempted != nil {
		t.Errorf("no rgw resource: calls %v, %+v", f.QuotaCalls, got)
	}
}

func TestSyncRGW_DryRunDoesNothing(t *testing.T) {
	f := rgw.NewFake()
	f.Users["p"] = &rgw.FakeUser{}
	r := rgwReconciler(f, objectGB)
	r.cfg.DryRun = true
	r.syncRGW(context.Background(), common.ProjectQuota{"object-gb": 5}, "p")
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
