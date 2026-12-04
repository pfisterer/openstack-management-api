package tree

import (
	"cmp"
	"context"
	"fmt"
	"math"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/pfisterer/openstack-management-api/internal/core/model"
	"github.com/pfisterer/openstack-management-api/internal/core/nodestore"
	"github.com/pfisterer/openstack-management-api/internal/core/roles"

	"github.com/pfisterer/openstack-management-api/internal/common"
)

// ChildFilter narrows and orders the children of one budget — the table under
// a budget in the management view, where a budget for all students of a
// location holds hundreds of projects.
type ChildFilter struct {
	// Kind restricts to KindBudget or KindAllocation (KindProject means the same: a budget's projects are its allocations); empty means both.
	Kind string
	// Query matches the same fields as SearchNodes (name, purpose, id, owner,
	// OpenStack project, tokens), case-insensitively.
	Query string
	// Statuses restricts to these lifecycle statuses.
	Statuses []string
	// Group, with GroupMode, restricts by a group (or any token):
	//   GroupAccess: the token is the owner, an admin, or a member of the project;
	//   GroupOwner:  the owner holds the token — is in that group, or holds that
	//                relation in it — as the role provider resolves it.
	Group     string
	GroupMode string
	// Sort is one of the ChildSort* keys; empty keeps the store's order.
	Sort string
	Desc bool
	// Deep lists the allocations of the whole subtree — the budget's own and
	// those of every sub-budget below it — instead of its direct children.
	// Allocations only: the sub-budgets themselves are what the tree shows.
	Deep bool
	// Area restricts to the projects of one area ("cloud", "workspaces", "llm", "latex"):
	// those holding or asking for more than zero of its resources, and those
	// holding nothing yet (they could become any).
	Area string
}

// Group filter modes.
const (
	GroupAccess = "access"
	GroupOwner  = "owner"
)

// Sort keys for ListChildren.
const (
	ChildSortName    = "name"
	ChildSortOwner   = "owner"
	ChildSortStatus  = "status"
	ChildSortEnd     = "termination_date"
	ChildSortCreated = "created_at"
	// ChildSortServers orders by how many servers the project has.
	ChildSortServers = "servers"
	// ChildSortReservedPrefix and ChildSortUsedPrefix are followed by a
	// resource id: "reserved:cores" orders by what was granted (own share plus
	// special allocations), "used:cores" by what OpenStack measured in use.
	// "used:a,b" orders by the sum of several in use (the budget table's summary columns, e.g. the GPU hours of all classes).
	ChildSortReservedPrefix = "reserved:"
	ChildSortUsedPrefix     = "used:"
)

// numericSort tells whether key orders by a number, and reads that number off
// a node. Unlimited sorts above every amount; not measured below every one, so
// a project nobody has looked at yet is not mistaken for an idle one.
func numericSort(key string) (func(model.Node) float64, bool) {
	switch {
	case key == ChildSortServers:
		return func(n model.Node) float64 {
			servers, measured := subject(n).ServerCount()
			if !measured {
				return -1
			}
			return float64(servers)
		}, true
	case strings.HasPrefix(key, ChildSortReservedPrefix) && len(key) > len(ChildSortReservedPrefix):
		id := strings.TrimPrefix(key, ChildSortReservedPrefix)
		return func(n model.Node) float64 {
			v := n.EffectiveLimit()[id]
			if v == common.UnlimitedQuota {
				return math.Inf(1)
			}
			return float64(v)
		}, true
	case strings.HasPrefix(key, ChildSortUsedPrefix) && len(key) > len(ChildSortUsedPrefix):
		ids := strings.Split(strings.TrimPrefix(key, ChildSortUsedPrefix), ",")
		if slices.Contains(ids, "") {
			return nil, false
		}
		return func(n model.Node) float64 {
			inUse := subject(n).InUse()
			sum, measured := 0, false
			for _, id := range ids {
				if v, ok := inUse[id]; ok {
					sum, measured = sum+v, true
				}
			}
			if !measured {
				return -1
			}
			return float64(sum)
		}, true
	}
	return nil, false
}

func (f ChildFilter) needsMemory() bool {
	return f.Query != "" || f.Group != "" || f.Sort != "" || f.Deep || f.Area != ""
}

// subject is what a row stands for: an allocation's project where it is attached (attachAllocations), else the node.
func subject(n model.Node) model.Node {
	if n.Kind == model.KindAllocation && n.Project != nil {
		return *n.Project
	}
	return n
}

// Validate refuses values that would otherwise be silently ignored.
func (f ChildFilter) Validate() error {
	switch f.Kind {
	case "", model.KindBudget, model.KindProject, model.KindAllocation:
	default:
		return invalid("kind muss %q oder %q sein.", "kind must be %q or %q.", model.KindBudget, model.KindAllocation)
	}
	switch f.Sort {
	case "", ChildSortName, ChildSortOwner, ChildSortStatus, ChildSortEnd, ChildSortCreated:
	default:
		if _, ok := numericSort(f.Sort); !ok {
			return invalid("Unbekannte Sortierung %q.", "Unknown sort order %q.", f.Sort)
		}
	}
	if f.Group != "" {
		switch f.GroupMode {
		case "", GroupAccess, GroupOwner:
		default:
			return invalid("group_mode muss %q oder %q sein.", "group_mode must be %q or %q.", GroupAccess, GroupOwner)
		}
	}
	return nil
}

// ListChildren returns the direct children of a budget. Management view: only
// managers of the budget (or its ancestors) may list children.
//
// Without a text, group or sort filter the store pages directly. With one, the
// budget's direct children are loaded and filtered here — the set SearchNodes
// already handles for a whole subtree, so one budget's is well within reach —
// and only the page shown is decorated.
func (s *Service) ListChildren(parentID string, f ChildFilter, userTokens common.TokenList, limit, offset int) (NodePage, error) {
	if len(userTokens) == 0 {
		return NodePage{}, errNoPermission
	}
	if err := f.Validate(); err != nil {
		return NodePage{}, err
	}
	limit, offset = normalizePagination(limit, offset)
	ctx, cancel := s.newCtx()
	defer cancel()

	parent, err := s.store.GetNode(ctx, parentID)
	if err != nil {
		return NodePage{}, fmt.Errorf("load parent node: %w", err)
	}
	if parent == nil {
		return NodePage{}, errNodeNotFound
	}
	if manages, err := s.managesNode(ctx, userTokens, parent); err != nil {
		return NodePage{}, err
	} else if !manages {
		return NodePage{}, errNoPermission
	}

	q := nodestore.NodeQuery{ParentIDs: []string{parentID}, Statuses: f.Statuses}
	switch f.Kind {
	case "":
	case model.KindProject, model.KindAllocation:
		q.Kinds = []string{model.KindAllocation}
	default:
		q.Kinds = []string{f.Kind}
	}
	if !f.needsMemory() {
		return s.listPage(ctx, q, limit, offset, userTokens)
	}

	if f.Deep {
		parentMap, err := s.buildSubtreeParentMap(ctx, []model.Node{*parent})
		if err != nil {
			return NodePage{}, fmt.Errorf("walk subtree: %w", err)
		}
		q.ParentIDs = q.ParentIDs[:0]
		for id := range parentMap {
			q.ParentIDs = append(q.ParentIDs, id)
		}
		q.Kinds = []string{model.KindAllocation}
	}
	children, err := s.store.ListNodes(ctx, q, 0, 0)
	if err != nil {
		return NodePage{}, fmt.Errorf("load children: %w", err)
	}
	// What is filtered and sorted by — owner, members, what is measured — is the project's.
	if children, err = s.attachAllocations(ctx, children); err != nil {
		return NodePage{}, err
	}
	if needle := strings.ToLower(strings.TrimSpace(f.Query)); needle != "" {
		children = slices.DeleteFunc(children, func(n model.Node) bool { return !nodeMatches(n, needle) })
	}
	if f.Area != "" {
		resources := s.resources()
		children = slices.DeleteFunc(children, func(n model.Node) bool {
			if n.Kind != model.KindAllocation {
				return false
			}
			areas := projectAreas(n, resources)
			return len(areas) > 0 && !areas[f.Area]
		})
	}
	if f.Group != "" {
		children, err = s.filterByGroup(ctx, children, common.CanonicalToken(f.Group), f.GroupMode)
		if err != nil {
			return NodePage{}, err
		}
	}
	sortChildren(children, f.Sort, f.Desc)

	decorated, err := s.attachUsage(ctx, nodestore.PaginateInMemory(children, limit, offset), userTokens)
	if err != nil {
		return NodePage{}, err
	}
	return newNodePage(decorated, len(children), limit, offset), nil
}

// projectAreas are the areas a project holds or asks for more than zero of (an
// unlimited amount counts).
func projectAreas(n model.Node, resources []common.Resource) map[string]bool {
	limits := []common.ProjectQuota{n.EffectiveLimit()}
	if n.Project != nil {
		limits = append(limits, n.Project.Limit)
	}
	if n.Pending != nil && n.Pending.Limit != nil {
		limits = append(limits, *n.Pending.Limit)
	}
	out := map[string]bool{}
	for _, r := range resources {
		area := r.InArea()
		if area == "" {
			continue
		}
		for _, l := range limits {
			if l.Holds(r.ID) {
				out[area] = true
			}
		}
	}
	return out
}

func (s *Service) filterByGroup(ctx context.Context, nodes []model.Node, token, mode string) ([]model.Node, error) {
	if mode != GroupOwner {
		return slices.DeleteFunc(nodes, func(n model.Node) bool { return !grantsAccess(n, token) }), nil
	}

	owners := map[string]bool{}
	for _, n := range nodes {
		if n.Owner != "" {
			owners[n.OwnerEmail()] = true
		}
	}
	holds, err := s.ownersHolding(ctx, owners, token)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(nodes, func(n model.Node) bool { return !holds[n.OwnerEmail()] }), nil
}

// grantsAccess reports whether the token is named on the node — on an allocation, its project: as its owner,
// an admin, or a member.
func grantsAccess(n model.Node, token string) bool {
	n = subject(n)
	if n.Owner == token || slices.Contains(n.AdminScope, token) {
		return true
	}
	for _, u := range n.AuthorizedUsers {
		if u.Token == token {
			return true
		}
	}
	return false
}

// ownersHolding asks the role provider, per owner, whether they hold the
// token. Per owner rather than by expanding the group: a group may be defined
// by a pattern ("everyone @student…"), which has no member list, and asking
// for a person's tokens answers patterns and relations alike.
func (s *Service) ownersHolding(ctx context.Context, owners map[string]bool, token string) (map[string]bool, error) {
	if s.roles == nil {
		return nil, invalid("Kein Dienst für Rollen und Gruppen eingerichtet.", "No service for roles and groups is set up.")
	}
	type result struct {
		email string
		holds bool
		err   error
	}
	emails := make(chan string)
	results := make(chan result)
	const workers = 8
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for email := range emails {
				tokens, err := s.ownerTokens.get(ctx, s.roles, email)
				results <- result{email, slices.Contains(tokens, token), err}
			}
		}()
	}
	go func() {
		for email := range owners {
			emails <- email
		}
		close(emails)
		wg.Wait()
		close(results)
	}()

	holds := map[string]bool{}
	var firstErr error
	for r := range results {
		if r.err != nil && firstErr == nil {
			firstErr = r.err
		}
		holds[r.email] = r.holds
	}
	if firstErr != nil {
		return nil, fmt.Errorf("resolve owners' groups: %w", firstErr)
	}
	return holds, nil
}

// tokenCache keeps a person's tokens for a short while: filtering a table by
// group asks for every owner in it, and a person who types a few letters into
// the filter would otherwise ask for all of them again with each.
type tokenCache struct {
	mu      sync.Mutex
	ttl     time.Duration
	entries map[string]tokenCacheEntry
}

type tokenCacheEntry struct {
	tokens common.TokenList
	at     time.Time
}

func newTokenCache(ttl time.Duration) *tokenCache {
	return &tokenCache{ttl: ttl, entries: map[string]tokenCacheEntry{}}
}

func (c *tokenCache) get(ctx context.Context, roles roles.Provider, email string) (common.TokenList, error) {
	c.mu.Lock()
	e, ok := c.entries[email]
	c.mu.Unlock()
	if ok && time.Since(e.at) < c.ttl {
		return e.tokens, nil
	}
	tokens, err := roles.GetUserTokens(ctx, &common.UserClaims{Email: email})
	if err != nil {
		return nil, err
	}
	tokens = common.CanonicalTokens(tokens)
	c.mu.Lock()
	c.entries[email] = tokenCacheEntry{tokens: tokens, at: time.Now()}
	c.mu.Unlock()
	return tokens, nil
}

// sortChildren orders by the key, ties broken by id so a page boundary never
// moves between two requests.
func sortChildren(nodes []model.Node, key string, desc bool) {
	if key == "" {
		return
	}
	if num, ok := numericSort(key); ok {
		slices.SortStableFunc(nodes, func(a, b model.Node) int {
			c := cmp.Compare(num(a), num(b))
			if desc {
				c = -c
			}
			if c == 0 {
				c = strings.Compare(a.ID, b.ID)
			}
			return c
		})
		return
	}
	value := func(n model.Node) string {
		switch key {
		case ChildSortName:
			return strings.ToLower(cmp.Or(n.Name, n.Reason))
		case ChildSortOwner:
			return n.Owner
		case ChildSortStatus:
			return n.Status
		case ChildSortEnd:
			if n.TerminationDate != nil {
				return model.EndLabel(*n.TerminationDate) // as a day, so ends written differently sort by date
			}
			return "~" // no end sorts last
		case ChildSortCreated:
			return n.CreatedAt
		}
		return ""
	}
	slices.SortStableFunc(nodes, func(a, b model.Node) int {
		c := strings.Compare(value(a), value(b))
		if desc {
			c = -c
		}
		if c == 0 {
			c = strings.Compare(a.ID, b.ID)
		}
		return c
	})
}
