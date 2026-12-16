package reconciler

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math"

	"github.com/pfisterer/openstack-management-api/internal/common"
	"github.com/pfisterer/openstack-management-api/internal/core/model"
	"github.com/pfisterer/openstack-management-api/internal/core/tree"
	osclient "github.com/pfisterer/openstack-management-api/internal/provider/openstack/client"
	"github.com/pfisterer/openstack-management-api/internal/provider/openstack/rgw"
)

// bytesPerGB is the size of a GB of object storage: 1024^3 bytes.
const bytesPerGB = int64(1) << 30

// rgwOutcome is what a pass found out for the object storage of one project.
type rgwOutcome struct {
	// InUse is the used GB per rgw_quota resource, rounded up; a resource whose user does not exist yet or could not be read is absent, which leaves its stored value alone.
	InUse common.ProjectQuota
	// Overcommitted says that a resource marked OSOvercommitCheck holds more than its limit.
	Overcommitted bool
	// Attempted are the resources the pass tried, whose sync errors are cleared or set by Errs.
	Attempted []string
	// Errs are the sync errors of the resources that failed.
	Errs map[string]model.SyncError
}

// addTo puts the measurement of the object storage into the observation of the project.
func (o rgwOutcome) addTo(m *tree.Observation) {
	if len(o.InUse) == 0 {
		return
	}
	if m.InUse == nil {
		m.InUse = common.ProjectQuota{}
	}
	maps.Copy(m.InUse, o.InUse)
	m.Overcommitted = m.Overcommitted || o.Overcommitted
}

// quotaBytes is the RGW user quota for a limit in GB: negative (quota off) for an unlimited or any negative limit, 0 bytes for 0, and at most math.MaxInt64 for a limit too large to count in bytes.
func quotaBytes(limitGB int) int64 {
	switch {
	case limitGB < 0:
		return -1
	case int64(limitGB) > math.MaxInt64/bytesPerGB:
		return math.MaxInt64
	}
	return int64(limitGB) * bytesPerGB
}

// usedGB is bytes in whole GB, rounded up, so that anything stored counts. InUse holds whole numbers like every quantity, so the rounding to 0.01 GB of the design is not possible here.
func usedGB(bytes int64) int {
	if bytes <= 0 {
		return 0
	}
	gb := bytes / bytesPerGB
	if bytes%bytesPerGB != 0 {
		gb++
	}
	return int(min(gb, math.MaxInt32))
}

// syncRGW sets the user quota of the project's RGW user for each rgw_quota resource of the catalogue and reads what the user stores. The user is the bare Keystone project ID; it does not exist before the project's first access, which is skipped without an error and tried again in the next pass. Any other failure is a sync error of the resource and does not stop the pass. Nothing happens without a client, without such a resource, or in a dry run.
func (r *Reconciler) syncRGW(ctx context.Context, limit common.ProjectQuota, projectID string) rgwOutcome {
	var out rgwOutcome
	defs := osclient.RGWQuotaResources(r.resources())
	if r.cfg.RGW == nil || len(defs) == 0 || r.cfg.DryRun {
		return out
	}
	fail := func(def osclient.ManagedResource, err error) {
		r.log.Warnw("Object storage sync failed", "os_project_id", projectID, "resource", def.ID, "error", err)
		wrapped := &osclient.QuotaUpdateError{Service: osclient.QuotaServiceRGW, Err: err}
		if out.Errs == nil {
			out.Errs = map[string]model.SyncError{}
		}
		out.Errs[def.ID] = quotaSyncErrors([]osclient.ManagedResource{def}, wrapped)[def.ID]
	}
	for _, def := range defs {
		out.Attempted = append(out.Attempted, def.ID)
		if err := r.cfg.RGW.SetUserQuota(ctx, projectID, quotaBytes(limit[def.ID])); err != nil {
			if !errors.Is(err, rgw.ErrNoSuchUser) {
				fail(def, fmt.Errorf("set quota: %w", err))
			}
			continue
		}
		usage, err := r.cfg.RGW.UserStats(ctx, projectID)
		if err != nil {
			if !errors.Is(err, rgw.ErrNoSuchUser) {
				fail(def, fmt.Errorf("read usage: %w", err))
			}
			continue
		}
		used := usedGB(usage.Bytes)
		if out.InUse == nil {
			out.InUse = common.ProjectQuota{}
		}
		out.InUse[def.ID] = used
		if l := limit[def.ID]; def.OSOvercommitCheck && l > 0 && used > l {
			out.Overcommitted = true
		}
	}
	return out
}

// mergeSyncErrors is a and b in one map; either may be nil.
func mergeSyncErrors(a, b map[string]model.SyncError) map[string]model.SyncError {
	out := make(map[string]model.SyncError, len(a)+len(b))
	maps.Copy(out, a)
	maps.Copy(out, b)
	return out
}
