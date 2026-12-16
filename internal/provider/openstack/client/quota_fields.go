package osclient

// QuotaField pairs a getter and setter for a named field on QuotaSet, so the mapper can drive field access from OSQuotaField strings without reflection.
type QuotaField struct {
	Get func(QuotaSet) int
	Set func(*QuotaSet, int)
}

// QuotaFields maps every OSQuotaField / OSLinkedField value that ManagedResources may reference to the corresponding QuotaSet accessor. It is also the list of allowed names: ValidateManagedResources rejects any other at startup. Add a new entry here whenever a new OS-level quota field needs to be exposed.
var QuotaFields = map[string]QuotaField{
	// Compute
	"cores":     {Get: func(q QuotaSet) int { return q.Cores }, Set: func(q *QuotaSet, v int) { q.Cores = v }},
	"ram":       {Get: func(q QuotaSet) int { return q.RAM }, Set: func(q *QuotaSet, v int) { q.RAM = v }},
	"instances": {Get: func(q QuotaSet) int { return q.Instances }, Set: func(q *QuotaSet, v int) { q.Instances = v }},
	// Block storage
	"gigabytes": {Get: func(q QuotaSet) int { return q.Gigabytes }, Set: func(q *QuotaSet, v int) { q.Gigabytes = v }},
	"volumes":   {Get: func(q QuotaSet) int { return q.Volumes }, Set: func(q *QuotaSet, v int) { q.Volumes = v }},
	"snapshots": {Get: func(q QuotaSet) int { return q.Snapshots }, Set: func(q *QuotaSet, v int) { q.Snapshots = v }},
	// Network
	"networks":        {Get: func(q QuotaSet) int { return q.Networks }, Set: func(q *QuotaSet, v int) { q.Networks = v }},
	"subnets":         {Get: func(q QuotaSet) int { return q.Subnets }, Set: func(q *QuotaSet, v int) { q.Subnets = v }},
	"ports":           {Get: func(q QuotaSet) int { return q.Ports }, Set: func(q *QuotaSet, v int) { q.Ports = v }},
	"routers":         {Get: func(q QuotaSet) int { return q.Routers }, Set: func(q *QuotaSet, v int) { q.Routers = v }},
	"floating_ips":    {Get: func(q QuotaSet) int { return q.FloatingIPs }, Set: func(q *QuotaSet, v int) { q.FloatingIPs = v }},
	"security_groups": {Get: func(q QuotaSet) int { return q.SecurityGroups }, Set: func(q *QuotaSet, v int) { q.SecurityGroups = v }},
}
