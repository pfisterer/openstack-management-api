package reconciler

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"net"
	"regexp"
	"time"

	"github.com/pfisterer/openstack-management-api/internal/common"
	"github.com/pfisterer/openstack-management-api/internal/core/model"
	"github.com/pfisterer/openstack-management-api/internal/core/tree"
	osclient "github.com/pfisterer/openstack-management-api/internal/provider/openstack/client"
	"github.com/pfisterer/openstack-management-api/internal/provider/openstack/rgw"
)

// bytesPerGB is the size of a GB of object storage: 1024^3 bytes.
const bytesPerGB = int64(1) << 30

// rgwCallTimeout bounds each call to the RGW, so that an RGW that hangs costs a pass seconds and not the 30 s of the client for every call of every project.
const rgwCallTimeout = 5 * time.Second

// rgwPass is the state of the object storage across the projects of one pass: once the RGW has proven unreachable, the rest of the pass leaves it alone.
type rgwPass struct{ down bool }

// rgwUnreachable says that err is the RGW not answering (network error, timeout, 5xx) rather than refusing or not knowing the user, which a call for the next project may well get through.
func rgwUnreachable(err error) bool {
	var netErr net.Error
	return errors.Is(err, context.DeadlineExceeded) || errors.As(err, &netErr) || serverStatus.MatchString(err.Error())
}

var serverStatus = regexp.MustCompile(`status 5\d\d`)

// rgwOutcome is what a pass found out for the object storage of one project.
type rgwOutcome struct {
	// InUse is the used GB per rgw_quota resource: the measurement, or for a resource not measured now (user missing, error, RGW skipped) the value stored on the leaf, since a binding's InUse is replaced wholesale by the observation and a missing entry would make the charge fall back to the limit.
	InUse common.ProjectQuota
	// measured says that at least one resource was read in this pass.
	measured bool
	// Overcommitted says that a resource marked OSOvercommitCheck holds more than its limit.
	Overcommitted bool
	// Attempted are the resources the pass tried, whose sync errors are cleared or set by Errs; none when the RGW was skipped.
	Attempted []string
	// Errs are the sync errors of the resources that failed.
	Errs map[string]model.SyncError
}

// observation puts the object storage into the observation m of OpenStack for a leaf whose stored binding is b and returns the one to apply. Without m (the quota detail could not be read) a measurement still goes into an observation made from the stored binding, so it is not lost and the other stored usage is not replaced; with nothing measured and no m the result is nil, which leaves the binding alone.
func (o rgwOutcome) observation(m *tree.Observation, b model.Binding) *tree.Observation {
	if m == nil {
		if !o.measured {
			return nil
		}
		m = &tree.Observation{Overcommitted: b.Overcommitted, InUse: maps.Clone(b.InUse)}
	}
	if len(o.InUse) == 0 {
		return m
	}
	if m.InUse == nil {
		m.InUse = common.ProjectQuota{}
	}
	maps.Copy(m.InUse, o.InUse)
	m.Overcommitted = m.Overcommitted || o.Overcommitted
	return m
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

// syncRGW sets the user quota of the project's RGW user for each rgw_quota resource of the catalogue and reads what the user stores. The user is the one rgwUser names; one that does not exist yet is created (without keys, named as the Keystone project) and gets its quota right away, so a project never stores without its quota. Any other failure is a sync error of the resource and does not stop the pass; an RGW that does not answer also makes pass skip it for the remaining projects. Nothing happens without a client, without such a resource, or in a dry run.
func (r *Reconciler) syncRGW(ctx context.Context, pass *rgwPass, leaf model.Node, projectID string) rgwOutcome {
	var out rgwOutcome
	defs := osclient.RGWQuotaResources(r.resources())
	if r.cfg.RGW == nil || len(defs) == 0 || r.cfg.DryRun {
		return out
	}
	limit := leaf.EffectiveLimit()
	stored := leaf.Binding(osclient.Provider).InUse
	carry := func(def osclient.ManagedResource) {
		if v, ok := stored[def.ID]; ok {
			if out.InUse == nil {
				out.InUse = common.ProjectQuota{}
			}
			out.InUse[def.ID] = v
		}
	}
	if pass.down {
		for _, def := range defs {
			carry(def)
		}
		return out
	}
	timeout := cmp.Or(r.rgwTimeout, rgwCallTimeout)
	fail := func(def osclient.ManagedResource, err error) {
		r.log.Warnw("Object storage sync failed", "os_project_id", projectID, "resource", def.ID, "error", err)
		if rgwUnreachable(err) {
			pass.down = true
		}
		wrapped := &osclient.QuotaUpdateError{Service: osclient.QuotaServiceRGW, Err: err}
		if out.Errs == nil {
			out.Errs = map[string]model.SyncError{}
		}
		out.Errs[def.ID] = quotaSyncErrors([]osclient.ManagedResource{def}, wrapped)[def.ID]
	}
	resolveCtx, cancel := context.WithTimeout(ctx, timeout)
	uid, err := r.rgwUser(resolveCtx, leaf, projectID)
	cancel()
	if err != nil {
		for _, def := range defs {
			out.Attempted = append(out.Attempted, def.ID)
			fail(def, fmt.Errorf("object storage: %w", err))
			carry(def)
		}
		return out
	}
	for _, def := range defs {
		out.Attempted = append(out.Attempted, def.ID)
		if pass.down {
			carry(def)
			continue
		}
		callCtx, cancel := context.WithTimeout(ctx, timeout)
		err := r.cfg.RGW.SetUserQuota(callCtx, uid, quotaBytes(limit[def.ID]))
		if errors.Is(err, rgw.ErrNoSuchUser) {
			// Not used yet: create the user now, so that it has its quota from the first access on (RGW would create it at that access, without one).
			if err = r.cfg.RGW.CreateUser(callCtx, uid, buildProjectName(leaf)); err == nil {
				r.log.Infow("Created the object storage user of a project", "os_project_id", projectID, "rgw_uid", uid, "node_id", leaf.ID)
				err = r.cfg.RGW.SetUserQuota(callCtx, uid, quotaBytes(limit[def.ID]))
			}
		}
		var usage rgw.Usage
		if err == nil {
			usage, err = r.cfg.RGW.UserStats(callCtx, uid)
		}
		cancel()
		if err != nil {
			fail(def, fmt.Errorf("object storage: %w", err))
			carry(def)
			continue
		}
		used := usedGB(usage.Bytes)
		out.measured = true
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

// rgwUser is the RGW user of the project projectID: the one RGW logs the project's people in as (rgw.ProjectUIDs), which may not exist yet. Without RGWTenants it is the bare project ID. With it, the tenant's user where that exists; else the user without a tenant where it owns buckets, since a project that stored before the switch keeps it (RGW still logs it in there, with its buckets); else the tenant's user, after deleting the user without a tenant if there is one (it owns nothing: the reconciler created it before the switch, and left there RGW would keep logging the project in to the shared namespace). RGW deletes no user that owns buckets, so a bucket made meanwhile fails the delete and keeps the user, and the next pass finds its buckets.
func (r *Reconciler) rgwUser(ctx context.Context, leaf model.Node, projectID string) (string, error) {
	if !r.cfg.RGWTenants {
		return projectID, nil
	}
	tenant := rgw.TenantUID(projectID)
	if _, err := r.cfg.RGW.UserStats(ctx, tenant); err == nil {
		return tenant, nil
	} else if !errors.Is(err, rgw.ErrNoSuchUser) {
		return "", err
	}
	buckets, err := r.cfg.RGW.UserBuckets(ctx, projectID)
	switch {
	case errors.Is(err, rgw.ErrNoSuchUser):
		return tenant, nil
	case err != nil:
		return "", err
	case len(buckets) > 0:
		return projectID, nil
	}
	if err := r.cfg.RGW.DeleteUser(ctx, projectID); err != nil {
		return "", fmt.Errorf("deleting the user without a tenant: %w", err)
	}
	r.log.Infow("Moved the object storage user of a project to its own tenant", "os_project_id", projectID, "rgw_uid", tenant, "node_id", leaf.ID)
	return tenant, nil
}

// mergeSyncErrors is a and b in one map; either may be nil.
func mergeSyncErrors(a, b map[string]model.SyncError) map[string]model.SyncError {
	out := make(map[string]model.SyncError, len(a)+len(b))
	maps.Copy(out, a)
	maps.Copy(out, b)
	return out
}
