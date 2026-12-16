package reconciler

import (
	"math"

	"github.com/pfisterer/openstack-management-api/internal/common"
	"github.com/pfisterer/openstack-management-api/internal/core/model"
	"github.com/pfisterer/openstack-management-api/internal/core/tree"
	osclient "github.com/pfisterer/openstack-management-api/internal/provider/openstack/client"
)

// multiplierOf returns the effective OS unit multiplier for a resource.
// A stored OSMultiplier of 0 is treated as 1 (identity).
func multiplierOf(r osclient.ManagedResource) int {
	if r.OSMultiplier == 0 {
		return 1
	}
	return r.OSMultiplier
}

// quotaFieldOf is the QuotaSet accessor of a resource's OSQuotaField; false for a resource without one, or with one the mapper does not know.
func quotaFieldOf(r osclient.ManagedResource) (osclient.QuotaField, bool) {
	if r.OSQuotaField == "" {
		return osclient.QuotaField{}, false
	}
	fa, ok := osclient.QuotaFields[r.OSQuotaField]
	return fa, ok
}

// applyStaticDefaults writes the Default of every resource with Static: true into qs, over what is there, where the converted default is not zero. The static defaults (network quotas, volumes, snapshots) are driven by the resource definitions alone: to change one, change its Default; no other file needs to change.
func applyStaticDefaults(qs *osclient.QuotaSet, resources []osclient.ManagedResource) {
	for _, res := range resources {
		fa, ok := quotaFieldOf(res)
		if !ok || !res.Static {
			continue
		}
		if v := toOSQuota(res.Default, multiplierOf(res)); v != 0 {
			fa.Set(qs, v)
		}
	}
}

// maxOSQuota is the largest quota value OpenStack stores: Nova and Cinder keep quotas in 32-bit integer columns, and a larger value is refused or wraps there.
const maxOSQuota = math.MaxInt32

// toOSQuota converts a domain value into OpenStack's unit: value × multiplier, clamped to what an OpenStack quota field holds. The clamp comes before the multiplication — a value that fits on its own may not once multiplied (RAM in GB × 1024), and an overflowing product would wrap negative, which OpenStack reads as unlimited. UnlimitedQuota stays -1; any other negative value, which the tree never stores, becomes 0 rather than unlimited.
func toOSQuota(value, multiplier int) int {
	switch {
	case value == common.UnlimitedQuota:
		return common.UnlimitedQuota
	case value <= 0 || multiplier <= 0:
		return 0
	case value > maxOSQuota/multiplier:
		return maxOSQuota
	}
	return value * multiplier
}

// ProjectQuotaToQuotaSet translates a ProjectQuota (domain model) into an OpenStack
// QuotaSet, driven entirely by the ManagedProject definitions.
//
// For each resource that has an OSQuotaField the domain value is multiplied by
// OSMultiplier (default 1) before being written. If OSLinkedField is set the same
// converted value is written there too (used to derive Instances from Cores).
//
// Resources without an OSQuotaField (e.g. GPU without custom quota support) are
// silently skipped.
func ProjectQuotaToQuotaSet(resources []osclient.ManagedResource, rq common.ProjectQuota) osclient.QuotaSet {
	var qs osclient.QuotaSet
	for _, res := range resources {
		fa, ok := quotaFieldOf(res)
		if !ok {
			continue
		}
		converted := toOSQuota(rq[res.ID], multiplierOf(res))
		fa.Set(&qs, converted)

		if res.OSLinkedField != "" {
			if lfa, ok := osclient.QuotaFields[res.OSLinkedField]; ok {
				lfa.Set(&qs, converted)
			}
		}
	}
	return qs
}

// QuotaSetToProjectQuota translates an OpenStack QuotaSet back to the domain model,
// driven by the ManagedProject definitions.
//
// Each resource's OS value is divided by OSMultiplier (default 1) to recover the
// domain unit (e.g. MB → GB for RAM).
func QuotaSetToProjectQuota(resources []osclient.ManagedResource, qs osclient.QuotaSet) common.ProjectQuota {
	rq := make(common.ProjectQuota, len(resources))
	for _, res := range resources {
		if fa, ok := quotaFieldOf(res); ok {
			rq[res.ID] = fa.Get(qs) / multiplierOf(res)
		}
	}
	return rq
}

// ProjectInUse translates OpenStack's in-use counters into our resource ids, so
// the platform can show what a project actually consumes next to what it claims.
//
// Only resources marked OSOvercommitCheck are mapped; the rest have no in-use
// counter we could read, and reporting 0 for them would look like "nothing is
// used" rather than "not measured" — the distinction the accounting depends on.
//
// Storage used to be among the unreadable ones and no longer is: the value came
// back as a hard-coded 0, which is exactly the confusion this comment warns
// about, and it went unnoticed because 0 is also what an empty project reports.
// See the note in quotas.go for what it actually took.
func ProjectInUse(resources []osclient.ManagedResource, detail *osclient.ProjectQuotaDetail) common.ProjectQuota {
	if detail == nil {
		return nil
	}
	inUse := make(common.ProjectQuota)
	for _, res := range resources {
		fa, ok := quotaFieldOf(res)
		if !ok || !res.OSOvercommitCheck {
			continue
		}
		inUse[res.ID] = fa.Get(detail.InUse) / multiplierOf(res)
	}
	return inUse
}

// IsProjectOvercommitted returns true when a resource marked OSOvercommitCheck has more in use (ProjectInUse) than the approved quota limit allows. A limit of common.UnlimitedQuota (-1) or zero is never treated as overcommitted.
func IsProjectOvercommitted(resources []osclient.ManagedResource, approvedRQ common.ProjectQuota, detail *osclient.ProjectQuotaDetail) bool {
	for id, inUse := range ProjectInUse(resources, detail) {
		if limit := approvedRQ[id]; limit > 0 && limit != common.UnlimitedQuota && inUse > limit {
			return true
		}
	}
	return false
}

// measure is what a project uses, as a pass read it from its quota detail: whether it holds more than limit allows, what of each resource is in use, and the counts beside them.
func measure(resources []osclient.ManagedResource, limit common.ProjectQuota, detail *osclient.ProjectQuotaDetail) *tree.Observation {
	return &tree.Observation{
		Overcommitted: IsProjectOvercommitted(resources, limit, detail),
		InUse:         ProjectInUse(resources, detail),
		Facts:         map[string]int{model.FactServers: detail.InUse.Instances, model.FactServerLimit: detail.Limit.Instances},
	}
}
