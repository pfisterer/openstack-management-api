package nodestore

import (
	"context"
	"errors"
	"slices"
	"sort"
	"strings"

	"github.com/pfisterer/openstack-management-api/internal/common"
	"github.com/pfisterer/openstack-management-api/internal/core/model"
)

// NodeQuery describes a filtered node listing. Zero-value fields are not applied;
// list fields match ANY of their values (OR semantics within a field, AND across
// fields).
type NodeQuery struct {
	// IDs restricts to nodes with one of these IDs (bulk lookup in one query).
	IDs []string
	// ParentIDs restricts to nodes whose parent is one of these IDs.
	ParentIDs []string
	// Kinds restricts to the given node kinds (KindBudget / KindProject / KindAllocation).
	Kinds []string
	// ProjectIDs restricts to allocations of one of these projects.
	ProjectIDs []string
	// Statuses restricts to the given lifecycle statuses.
	Statuses []string
	// Owner restricts to leaves with this exact owner token ("user:<email>").
	Owner string
	// AdminScopeAny restricts to nodes whose AdminScope contains any of these tokens.
	AdminScopeAny common.TokenList
	// EligibleAny restricts to nodes whose EligibleRequesters contains any of these tokens.
	EligibleAny common.TokenList
	// Responsible restricts to nodes owned by its Owner OR administered by any of its AdminAny tokens OR naming any of its MemberAny tokens as an authorized user — the projects a person answers for, alone or together, and the ones they work in.
	Responsible *ResponsibleQuery
}

// ResponsibleQuery is the OR of an owner, an admin scope and the authorized users, see NodeQuery.Responsible.
type ResponsibleQuery struct {
	Owner    string
	AdminAny common.TokenList
	// MemberAny matches a node whose AuthorizedUsers hold any of these tokens.
	MemberAny common.TokenList
}

// ErrSkipUpdate is returned from an UpdateNode callback to leave the node unchanged.
var ErrSkipUpdate = errors.New("skip update")

// Store is the persistence interface of the tree model.
type Store interface {
	// IsEmpty reports whether no nodes exist yet (drives mock seeding).
	IsEmpty(ctx context.Context) (bool, error)
	// Seed replaces the full state with the given identities and nodes.
	Seed(ctx context.Context, identities []common.Identity, nodes []model.Node) error

	// ListIdentities returns the seeded identities (dev/mock data).
	ListIdentities(ctx context.Context) ([]common.Identity, error)
	// ListParticipants returns the distinct user emails appearing as owner or
	// authorized user on any leaf (used by the principal search to surface
	// pattern-covered members).
	ListParticipants(ctx context.Context) ([]string, error)

	GetNode(ctx context.Context, id string) (*model.Node, error)
	// ListNodes returns nodes matching the query, ordered by ID, paginated.
	// limit <= 0 means no limit.
	ListNodes(ctx context.Context, q NodeQuery, limit, offset int) ([]model.Node, error)
	// CountNodes returns how many nodes match the query, ignoring pagination.
	// Same filters as ListNodes, so a page can report how much it left out.
	CountNodes(ctx context.Context, q NodeQuery) (int, error)
	UpsertNode(ctx context.Context, n model.Node) error
	DeleteNodes(ctx context.Context, ids []string) error
	// UpdateNode applies fn to the node's CURRENT stored state and writes the
	// result back in one step. It exists for writers that decided what to change
	// long before they write — the reconciler, after slow OpenStack round-trips —
	// so they change their own fields on today's node instead of writing back a
	// copy that may predate a user's change. fn returning ErrSkipUpdate leaves the
	// node as it is. Reports whether a write happened; a missing node is not an
	// error.
	UpdateNode(ctx context.Context, id string, fn func(n *model.Node) error) (bool, error)
	// DeleteNodeIf deletes the node only if pred holds for its current state, for
	// the same reason. Reports whether it deleted.
	DeleteNodeIf(ctx context.Context, id string, pred func(n model.Node) bool) (bool, error)
	// CountChildren returns the number of direct children per parent ID, by
	// kind, in one query for the whole set. Parents without children are absent
	// from the map.
	CountChildren(ctx context.Context, parentIDs []string) (map[string]ChildCounts, error)

	// HasPersonMark reports whether a person (their owner token, "user:<email>" in lower case) carries a mark, such as MarkLLMDeclined. Marks are facts about a person, not about a node, so they outlive every project of theirs; Seed leaves them as they are.
	HasPersonMark(ctx context.Context, person, mark string) (bool, error)
	// SetPersonMark sets (on) or removes a mark of a person; setting one that is set, or removing one that is not, is no error.
	SetPersonMark(ctx context.Context, person, mark string, on bool) error
}

// MarkLLMDeclined is the mark of a person who deleted the personal LLM project the service had created for them (model.AutoCreatedLLM): it is not created again until they undo that.
const MarkLLMDeclined = "llm_auto_project_declined"

// ChildCounts is how many budgets and allocations (Projects) sit directly under a budget.
type ChildCounts struct {
	Budgets  int
	Projects int
}

func (c *ChildCounts) add(kind string, n int) {
	if kind == model.KindBudget {
		c.Budgets += n
	} else {
		c.Projects += n
	}
}

// ParticipantEmails returns the distinct, sorted set of user emails appearing as
// owner or authorized user across the given nodes. Group tokens are ignored.
// Deduplication is case-insensitive; the first-seen spelling is preserved.
func ParticipantEmails(nodes []model.Node) []string {
	seen := map[string]string{} // lower-cased email -> first-seen spelling
	addToken := func(token string) {
		const prefix = "user:"
		if !strings.HasPrefix(token, prefix) {
			return
		}
		email := strings.TrimSpace(token[len(prefix):])
		if email == "" {
			return
		}
		if key := strings.ToLower(email); key != "" {
			if _, ok := seen[key]; !ok {
				seen[key] = email
			}
		}
	}
	for _, n := range nodes {
		if n.Owner != "" {
			addToken(n.Owner)
		}
		for _, u := range n.AuthorizedUsers {
			addToken(u.Token)
		}
	}
	out := make([]string, 0, len(seen))
	for _, orig := range seen {
		out = append(out, orig)
	}
	sort.Strings(out)
	return out
}

// matchesQuery reports whether a node satisfies the query. Shared by the
// in-memory store; the Postgres store translates the same semantics to SQL.
func matchesQuery(n model.Node, q NodeQuery) bool {
	if len(q.IDs) > 0 && !slices.Contains(q.IDs, n.ID) {
		return false
	}
	if len(q.ParentIDs) > 0 {
		if n.ParentID == nil || !slices.Contains(q.ParentIDs, *n.ParentID) {
			return false
		}
	}
	if len(q.Kinds) > 0 && !slices.Contains(q.Kinds, n.Kind) {
		return false
	}
	if len(q.ProjectIDs) > 0 && !slices.Contains(q.ProjectIDs, n.ProjectID) {
		return false
	}
	if len(q.Statuses) > 0 && !slices.Contains(q.Statuses, n.Status) {
		return false
	}
	if q.Owner != "" && n.Owner != q.Owner {
		return false
	}
	if len(q.AdminScopeAny) > 0 && !tokenListContainsAny(n.AdminScope, q.AdminScopeAny) {
		return false
	}
	if len(q.EligibleAny) > 0 && !tokenListContainsAny(n.EligibleRequesters, q.EligibleAny) {
		return false
	}
	if r := q.Responsible; r != nil &&
		!(r.Owner != "" && n.Owner == r.Owner) && !(len(r.AdminAny) > 0 && tokenListContainsAny(n.AdminScope, r.AdminAny)) && !authorizesAny(n, r.MemberAny) {
		return false
	}
	return true
}

// authorizesAny reports whether the node's authorized users hold any of the tokens.
func authorizesAny(n model.Node, tokens common.TokenList) bool {
	if len(tokens) == 0 {
		return false
	}
	set := common.NewTokenSet(tokens)
	for _, au := range n.AuthorizedUsers {
		if set.Contains(au.Token) {
			return true
		}
	}
	return false
}

func tokenListContainsAny(list common.TokenList, any common.TokenList) bool {
	set := common.NewTokenSet(list)
	return set.ContainsAny(any)
}
