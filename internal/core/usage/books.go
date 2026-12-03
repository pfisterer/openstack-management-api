package usage

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/pfisterer/openstack-management-api/internal/common"
	"github.com/pfisterer/openstack-management-api/internal/core/model"
	"github.com/pfisterer/openstack-management-api/internal/core/nodestore"
	"go.uber.org/zap"
)

// Measured is what the system running a project counted for it over one day:
// how long its servers existed, weighted by their size.
type Measured struct {
	ServerHours float64
	VCPUHours   float64
	RAMGBHours  float64
	DiskGBHours float64
}

// DayReport is what the system running the projects reports for one day,
// keyed by a project's ID there (the node's OSProjectID). How it counts is its
// business; this package only books it.
type DayReport struct {
	Usage map[string]Measured
	// PublicIPv4 is each project's public IPv4 addresses, counted now — only
	// for a day that is sampled (see Books.Sampled); nil where nothing was
	// counted, which is not the same as zero.
	PublicIPv4 map[string]int
}

// Nodes is the tree, read-only.
type Nodes interface {
	ListNodes(ctx context.Context, q nodestore.NodeQuery, limit, offset int) ([]model.Node, error)
}

// Books writes one row per project and finished calendar day in Europe/Berlin (DayOf), from what the
// executing system reports. That system asks on every pass which days are
// missing (DaysToRecord), and there are none once yesterday is stored, so a pod
// that was down for a while catches up by itself.
type Books struct {
	store   Store
	nodes   Nodes
	catalog []common.Resource
	// provider is whose binding holds the project's ID and measurements.
	provider string
	log      *zap.SugaredLogger

	// BackfillDays is how far back the first run reaches. Nova's records go
	// back as far as they have not been archived, so the history from before
	// collection started is not lost — only its snapshot is today's.
	BackfillDays int
	// MaxDaysPerRun bounds one call, so a long backfill is spread over passes
	// instead of holding one up.
	MaxDaysPerRun int
	now           func() time.Time
}

// NewBooks keeps the books of the projects provider carries out: its binding holds the project's ID there and its measured storage.
func NewBooks(store Store, nodes Nodes, catalog []common.Resource, provider string, log *zap.SugaredLogger) *Books {
	return &Books{store: store, nodes: nodes, catalog: catalog, provider: provider, log: log,
		BackfillDays: 365, MaxDaysPerRun: 31, now: time.Now}
}

// DaysToRecord are the finished days in Europe/Berlin not stored yet, as stored (DayOf), oldest first and at
// most MaxDaysPerRun of them; the first time reaching BackfillDays back.
func (c *Books) DaysToRecord(ctx context.Context) ([]time.Time, error) {
	today := DayOf(c.now())
	last, ok, err := c.store.LastDay(ctx)
	if err != nil {
		return nil, fmt.Errorf("last usage day: %w", err)
	}
	next := today.AddDate(0, 0, -c.BackfillDays)
	if ok {
		next = last.AddDate(0, 0, 1)
	}
	var days []time.Time
	for ; next.Before(today) && len(days) < c.MaxDaysPerRun; next = next.AddDate(0, 0, 1) {
		days = append(days, next)
	}
	return days, nil
}

// Sampled reports whether a day is recent enough for what can only be counted
// now — storage, public addresses: only for yesterday is now what it was on
// the day. Older days are backfilled without them.
func (c *Books) Sampled(day time.Time) bool {
	return !label(day).Before(DayOf(c.now()).AddDate(0, 0, -1))
}

// RecordDay stores the rows of one day (a label as DaysToRecord gives it) from what was reported for it,
// replacing what it held.
func (c *Books) RecordDay(ctx context.Context, day time.Time, report DayReport) error {
	day = label(day)
	byProject := report.Usage

	all, err := c.nodes.ListNodes(ctx, nodestore.NodeQuery{}, 0, 0)
	if err != nil {
		return fmt.Errorf("load tree: %w", err)
	}
	budgets := map[string]model.Node{}
	for _, n := range all {
		if n.Kind == model.KindBudget {
			budgets[n.ID] = n
		}
	}

	now := c.now()
	// The snapshot is the tree as it is now; only for yesterday is that what
	// it was on the day.
	backfilled := !c.Sampled(day)
	storageID := c.resourceFor(common.AccountsStorage)
	// Addresses are a sample of now, like storage: only for yesterday is that
	// the day being recorded. Reported for an older day, they are not used.
	ipv4 := report.PublicIPv4
	if backfilled {
		ipv4 = nil
	}

	allocs := map[string][]model.Node{}
	for _, n := range all {
		if n.Kind == model.KindAllocation {
			allocs[n.ProjectID] = append(allocs[n.ProjectID], n)
		}
	}
	coresID, ramID := c.resourceFor(common.AccountsCores), c.resourceFor(common.AccountsRAM)

	var rows []Day
	for _, n := range all {
		bound := n.Binding(c.provider)
		if n.Kind != model.KindProject || bound.ExternalID == "" {
			continue
		}
		u, used := byProject[bound.ExternalID]
		// A project that existed but ran nothing still gets its row: an idle
		// reservation is exactly what utilisation has to show.
		if !used && !holdsResources(n.Status) {
			continue
		}
		people, groups := peopleOf(n)
		row := Day{
			Day: day, NodeID: n.ID, ExternalID: bound.ExternalID,
			ProjectName: n.Name, Owner: n.OwnerEmail(), Status: n.Status,
			People: people, Groups: groups,
			ServerHours: u.ServerHours, VCPUHours: u.VCPUHours,
			RAMGBHours: u.RAMGBHours, DiskGBHours: u.DiskGBHours,
			Reserved:   c.reserved(n, n.Limit),
			Backfilled: backfilled, CollectedAt: now,
		}
		if !backfilled && storageID != "" {
			row.StorageGB = float64(bound.InUse[storageID])
		}
		if ipv4 != nil {
			v := ipv4[bound.ExternalID]
			row.PublicIPv4 = &v
		}
		paying := payingAllocations(n, allocs[n.ID])
		if len(paying) == 0 {
			rows = append(rows, row)
			continue
		}
		// One row per allocation: what the project used is split in proportion to each allocation's part of its limit, per resource (decided 25.11.2026).
		for i, a := range paying {
			r := row
			r.AllocationID = a.ID
			cores, ram, storage := Share(n, paying, a, coresID), Share(n, paying, a, ramID), Share(n, paying, a, storageID)
			r.ServerHours, r.VCPUHours, r.DiskGBHours = row.ServerHours*cores, row.VCPUHours*cores, row.DiskGBHours*cores
			r.RAMGBHours = row.RAMGBHours * ram
			r.StorageGB = row.StorageGB * storage
			// A count of addresses does not split; it is booked with the oldest allocation.
			if i > 0 {
				r.PublicIPv4 = nil
			}
			r.Reserved = c.reserved(n, a.Limit)
			if a.ParentID != nil {
				r.BudgetID = *a.ParentID
				r.BudgetPath = pathOf(*a.ParentID, budgets)
			}
			r.Attributes = attributesOf(a, budgets)
			rows = append(rows, r)
		}
	}
	if err := c.store.ReplaceDay(ctx, day, rows); err != nil {
		return fmt.Errorf("store usage of %s: %w", day.Format(time.DateOnly), err)
	}
	c.log.Infow("Usage collected", "day", day.Format(time.DateOnly), "projects", len(rows), "backfilled", backfilled)
	return nil
}

// holdsResources reports whether a project in this status holds resources even
// when nothing runs in it — released and archived ones their volumes, until
// they are deleted. Recorded whatever the budget is charged for them.
func holdsResources(status string) bool {
	switch status {
	case model.StatusApproved, model.StatusChangePending, model.StatusImported, model.StatusReleased, model.StatusArchived:
		return true
	}
	return false
}

// resourceFor names the catalogue resource that accounts as what (common.Accounts*).
func (c *Books) resourceFor(accounts string) string {
	for _, r := range c.catalog {
		if r.Accounts == accounts {
			return r.ID
		}
	}
	return ""
}

// payingAllocations are the allocations that pay for the project in its status (or paid, for one given up), oldest first.
func payingAllocations(p model.Node, allocs []model.Node) []model.Node {
	statuses := nodestore.ProjectChargedStatuses(p.Status)
	out := slices.DeleteFunc(slices.Clone(allocs), func(a model.Node) bool { return !slices.Contains(statuses, a.Status) })
	slices.SortStableFunc(out, func(a, b model.Node) int {
		if c := strings.Compare(a.CreatedAt, b.CreatedAt); c != 0 {
			return c
		}
		return strings.Compare(a.ID, b.ID)
	})
	return out
}

// Share is the part of a project's use of resource id that allocation a bears (decided 25.11.2026): its part of what the paying allocations hold of it together; where they hold none of it, an equal part. Every share of one resource adds up to 1. The usage books and the budgets' rollup split by it.
func Share(project model.Node, paying []model.Node, a model.Node, id string) float64 {
	if len(paying) == 0 {
		return 0
	}
	if id != "" {
		total := 0
		for _, p := range paying {
			if v := p.Limit[id]; v > 0 {
				total += v
			}
		}
		if total > 0 {
			return float64(max(a.Limit[id], 0)) / float64(total)
		}
	}
	return 1 / float64(len(paying))
}

// reserved is what is held back: limit (a project's or an allocation's) — and once the project is archived only the storage, the rest is frozen at zero.
func (c *Books) reserved(n model.Node, limit common.ProjectQuota) common.ProjectQuota {
	q := c.quantities(limit)
	if n.Status != model.StatusArchived {
		return q
	}
	out := common.ProjectQuota{}
	for _, r := range c.catalog {
		if r.Accounts == common.AccountsStorage && q[r.ID] != 0 {
			out[r.ID] = q[r.ID]
		}
	}
	return out
}

// quantities keeps the counted resources of a limit — availabilities and rates
// (caps per project) say nothing about consumption.
func (c *Books) quantities(limit common.ProjectQuota) common.ProjectQuota {
	out := common.ProjectQuota{}
	for _, r := range c.catalog {
		if r.IsBool() || r.IsRate() || r.Static {
			continue
		}
		if v := limit[r.ID]; v != 0 {
			out[r.ID] = v
		}
	}
	return out
}

// pathOf lists the budgets from start up to the root.
func pathOf(start string, budgets map[string]model.Node) []PathEntry {
	var path []PathEntry
	seen := map[string]bool{}
	for id := start; id != "" && !seen[id]; {
		seen[id] = true
		b, ok := budgets[id]
		if !ok {
			break
		}
		path = append(path, PathEntry{ID: b.ID, Name: b.Name})
		if b.ParentID == nil {
			break
		}
		id = *b.ParentID
	}
	return path
}

// attributesOf is what applies to an allocation: its own attribute groups and
// those inherited from its budget, values only.
func attributesOf(n model.Node, budgets map[string]model.Node) model.Attributes {
	chain := []model.Node{n}
	seen := map[string]bool{n.ID: true}
	for p := n.ParentID; p != nil && !seen[*p]; {
		seen[*p] = true
		b, ok := budgets[*p]
		if !ok {
			break
		}
		chain = append(chain, b)
		p = b.ParentID
	}
	groups := model.ResolveAttributes(chain)
	if len(groups) == 0 {
		return nil
	}
	out := make(model.Attributes, len(groups))
	for name, g := range groups {
		out[name] = g.Values
	}
	return out
}

// peopleOf counts the distinct persons named on a project and the groups among
// its members.
func peopleOf(n model.Node) (people, groups int) {
	persons := map[string]bool{}
	if e := n.OwnerEmail(); e != "" {
		persons[e] = true
	}
	add := func(token string) {
		switch {
		case strings.HasPrefix(token, "user:"):
			persons[strings.TrimPrefix(token, "user:")] = true
		case strings.HasPrefix(token, "group:"):
			groups++
		}
	}
	for _, t := range n.AdminScope {
		add(t)
	}
	for _, u := range n.AuthorizedUsers {
		add(u.Token)
	}
	return len(persons), groups
}
