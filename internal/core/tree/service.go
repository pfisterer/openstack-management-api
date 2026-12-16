package tree

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/pfisterer/openstack-management-api/internal/core/model"
	"github.com/pfisterer/openstack-management-api/internal/core/nodestore"
	"github.com/pfisterer/openstack-management-api/internal/core/roles"

	"github.com/pfisterer/openstack-management-api/internal/common"
	"github.com/pfisterer/cloud-self-service-golib/notify"
	"github.com/pfisterer/openstack-management-api/internal/webhook"
	"go.uber.org/zap"
)

// Service implements the tree domain: one authorization rule (ancestor walk), one
// capacity mechanism (subtree usage rollup), one lifecycle for budgets and leaves.
// Who a caller is and acts as (acting on behalf of a person) is not decided here
// but in package identity; the tree is handed the effective tokens.
type Service struct {
	// store signals every write on changes; plain is the same store without, for ProviderSync (see service_changes.go).
	store nodestore.Store
	plain nodestore.Store
	// changes has one channel per ProviderSync handed out, so every provider hears of every change.
	changesMu sync.Mutex
	changes   []chan struct{}
	// budgetChanges nudges the loop of the hook "always the maximum" (RunFollowMaxLoop) whenever a budget is written.
	budgetChanges chan struct{}
	roles         roles.Provider
	// ownerTokens caches people's tokens for the "owner in group" filter.
	ownerTokens *tokenCache

	// catalog is the deployment's resource catalogue. Validation and anything
	// that has to know WHAT a resource is reads it, through resources(): root
	// admins add and withdraw availabilities at runtime (package catalog).
	catalog common.ResourceCatalog

	rootAdminTokens common.TokenList
	requestTimeout  time.Duration
	// caps are the caps the providers declare (SetCaps).
	caps common.CapCatalog
	// rules are the providers' rules by provider (SetProviderRules).
	rules map[string]ProviderRules
	// maxMembers bounds the members of a project no provider with rules concerns (see memberCeilingOf).
	maxMembers int
	// maxProjectsPerOwner bounds the live projects one person may request under one budget (see checkProjectsPerOwner); 0 or less is no bound.
	maxProjectsPerOwner int

	// accounting decides what a budget is billed for. Both switches only ever
	// make the books stricter when on; off is the older, more permissive
	// behaviour, kept so a bad number can be turned off without a release.
	accounting Accounting

	// deletionAllowed says whether a released or archived leaf may be marked
	// for deletion — only where a reconciler is configured to act on it (see
	// SetDeletionAllowed).
	// deleting are the providers that act on a deletion request; a leaf may be
	// marked only when every provider carrying it out is among them (see
	// SetDeletingProviders).
	deleting []string

	// approvalMu serializes the capacity check-then-write critical sections
	// (create with direct/auto approval, approve, reparent, promote) so concurrent
	// approvals cannot both pass the capacity check and over-allocate a budget.
	// Process-level lock — correct for the single-replica deployment; a
	// multi-replica setup would need DB-level row locking instead.
	approvalMu sync.Mutex
	// llmProjectMu serializes EnsureLLMProject, so a person gets one personal LLM project however often it is asked for at once.
	llmProjectMu sync.Mutex

	// clock is what the tree takes as now: the day a maximum project term counts from and the time a node is created. time.Now unless a test sets another (SetClock).
	clock func() time.Time

	// notifier sends events to the notification service (notify.Nop without one).
	notifier notify.Notifier
	// projectHook tells other services that a project with resources of the area llm changed (webhook.Nop without receivers, SetProjectWebhook).
	projectHook webhook.Notifier
	// expiry is how expired allocations are followed up (SetExpiry).
	expiry Expiry

	log *zap.SugaredLogger
}

// Accounting holds the two switches that decide what a budget is billed for.
// A struct rather than two bool parameters: side by side in a call they are
// indistinguishable, and swapping them compiles cleanly and silently changes
// every budget in the deployment.
type Accounting struct {
	// ChargeInUse bills max(declared limit, measured OpenStack usage) instead
	// of the declared limit alone. See chargedQuota for why.
	ChargeInUse bool
	// ChargeReleased keeps a released leaf's limit booked against its budget.
	//
	// Releasing is a request, not a deletion: the reconciler tags the project
	// pending-deletion and hands the actual removal to OpenStack and whoever
	// acts on that tag. Until that happens the servers run and the quota is
	// held, so not charging it lets a budget be re-spent on capacity that is
	// still occupied — release everything, request it again, and the same
	// hardware is booked twice.
	//
	// It ends by itself: once the project is really gone the reconciler drops
	// our record entirely (removeReleasedLeavesWithoutProject), so nothing is
	// charged for a project that no longer exists. That cleanup is what makes
	// this switch safe to leave on — without it a released leaf would be
	// charged forever.
	//
	// Off is the pre-2026-08 behaviour: released frees the budget immediately.
	ChargeReleased bool
	// ChargeArchived keeps the storage an archived leaf still holds booked
	// against its own budget: the measured volume gigabytes, nothing else —
	// its servers are shelved, its floating IPs released, and what it was
	// allocated from budgets further up is given back. Off, archiving frees
	// the budget entirely while the volumes stay until the project is deleted.
	//
	// The usage history records the storage either way; this decides only
	// what a budget is billed for.
	ChargeArchived bool
}

// NewService constructs the tree service.
// rootAdminTokens is synchronized into the root node's AdminScope on every
// Bootstrap — the configuration is the source of truth for that one scope.
//
// maxMembers is how many members a project may list that no provider with rules (SetProviderRules) concerns; 0 or less is common.DefaultMaxAuthorizedUsers.
func NewService(store nodestore.Store, roles roles.Provider, resources []common.Resource, rootAdminTokens common.TokenList, requestTimeout time.Duration, maxMembers int, accounting Accounting, log *zap.SugaredLogger) *Service {
	if store == nil {
		panic("tree.NewService requires a non-nil store")
	}
	if len(resources) == 0 {
		panic("tree.NewService requires at least one configured resource type")
	}
	if requestTimeout <= 0 {
		requestTimeout = 30 * time.Second
	}
	if maxMembers <= 0 {
		maxMembers = common.DefaultMaxAuthorizedUsers
	}
	s := &Service{
		plain:               store,
		roles:               roles,
		ownerTokens:         newTokenCache(2 * time.Minute),
		catalog:             common.StaticCatalog(resources),
		rootAdminTokens:     common.CanonicalTokens(rootAdminTokens),
		requestTimeout:      requestTimeout,
		maxMembers:          maxMembers,
		maxProjectsPerOwner: common.DefaultMaxProjectsPerOwner,
		accounting:          accounting,
		clock:               time.Now,
		notifier:            notify.Nop{},
		projectHook:         webhook.Nop{},
		expiry:              DefaultExpiry,
		log:                 log,
		budgetChanges:       make(chan struct{}, 1),
	}
	s.store = signallingStore{Store: store, changed: s.signalChange, budgetChanged: s.signalBudgetChange, projectWritten: s.projectWritten}
	return s
}

// UseCatalog replaces the catalogue given to NewService with one that changes
// at runtime: root admins add availabilities, and the AI service adds GPU
// classes (quantities). A quantity once in the catalogue never leaves it.
func (s *Service) UseCatalog(c common.ResourceCatalog) { s.catalog = c }

// SetCaps sets the caps the providers declare (common.Cap), checked as a whole.
func (s *Service) SetCaps(defs []common.Cap) error {
	if err := common.ValidateCapDefs(defs); err != nil {
		return err
	}
	s.caps = common.CapCatalog(defs)
	return nil
}

// capDefs are the caps the providers declare.
func (s *Service) capDefs() []common.Cap { return s.caps }

// Caps are the caps the providers declare, for /v1/config.
func (s *Service) Caps() []common.Cap { return slices.Clone(s.caps) }

// SetMaxProjectsPerOwner sets how many live projects one person may request under one budget; 0 or less lifts the bound. The default is common.DefaultMaxProjectsPerOwner.
func (s *Service) SetMaxProjectsPerOwner(n int) { s.maxProjectsPerOwner = n }

// SetClock replaces the clock the tree reads now from (time.Now); for tests that need a fixed day, such as the end a maximum project term allows. nil restores time.Now.
func (s *Service) SetClock(now func() time.Time) {
	if now == nil {
		now = time.Now
	}
	s.clock = now
}

// SetNotifier sets where events go (notify.New); nil means nowhere.
func (s *Service) SetNotifier(n notify.Notifier) {
	if n == nil {
		n = notify.Nop{}
	}
	s.notifier = n
}

// SetExpiry sets how expired allocations are followed up; zero fields keep the defaults.
func (s *Service) SetExpiry(e Expiry) {
	if e.EndingNoticeDays <= 0 {
		e.EndingNoticeDays = DefaultExpiry.EndingNoticeDays
	}
	s.expiry = e
}

// now is the current time by the service's clock (SetClock).
func (s *Service) now() time.Time { return s.clock() }

// resources is the current catalogue.
func (s *Service) resources() []common.Resource { return s.catalog.Resources() }

// countIDs are the resources that take part in arithmetic — summing across
// siblings, capacity checks, usage roll-ups. Availabilities and rates are absent. Read
// from the catalogue each time: GPU classes of the AI service join it while
// the service runs. The name is the guard rail: a plain `resourceIDs` was what
// let an availability slip into a sum, since nothing at the call site said
// which set it was.
func (s *Service) countIDs() []string {
	var out []string
	for _, r := range s.resources() {
		if r.IsCount() {
			out = append(out, r.ID)
		}
	}
	return out
}

// allocationIDs are the countIDs accounted by allocation (common.AccountingAllocation): what the projects below a budget are granted together has to fit into it — the capacity checks, the room of a split, a budget's limit against what is in use below it. The consumption resources (consumptionIDs) are the rest of countIDs.
func (s *Service) allocationIDs() []string {
	var out []string
	for _, r := range s.resources() {
		if r.IsCount() && !r.IsConsumption() {
			out = append(out, r.ID)
		}
	}
	return out
}

// consumptionIDs are the resources accounted by consumption (common.AccountingConsumption, decided 08.12.2026): a limit bounds what is consumed in the window, on every level, so grants are not summed against a budget. An allocation is held to the limit of every budget above it, as an amount; what the projects below a budget consumed together is held to its limit by the provider (ExhaustedConsumption). They are still summed for showing what was granted (usage) and per person (a person's limit of an auto-approve policy).
func (s *Service) consumptionIDs() []string {
	var out []string
	for _, r := range s.resources() {
		if r.IsCount() && r.IsConsumption() {
			out = append(out, r.ID)
		}
	}
	return out
}

// rateIDs are the caps per project (common.KindRate): never summed, each
// allocation held to its budget's value and to a person's limit on its own.
func (s *Service) rateIDs() []string {
	var out []string
	for _, r := range s.resources() {
		if r.IsRate() {
			out = append(out, r.ID)
		}
	}
	return out
}

// storageIDs are the count resources that account as storage, block or object — what an archived leaf still holds (see Accounting.ChargeArchived).
func (s *Service) storageIDs() []string {
	var out []string
	for _, r := range s.resources() {
		if r.IsCount() && (r.Accounts == common.AccountsStorage || r.Accounts == common.AccountsObjectStorage) {
			out = append(out, r.ID)
		}
	}
	return out
}

// newCtx returns a context with the configured request deadline.
func (s *Service) newCtx() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), s.requestTimeout)
}

// loadNode loads the node an operation acts on; a missing one is ErrNotFound.
func (s *Service) loadNode(ctx context.Context, id string) (*model.Node, error) {
	n, err := s.store.GetNode(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("load node: %w", err)
	}
	if n == nil {
		return nil, errNodeNotFound
	}
	return n, nil
}

// loadLive is loadNode for an operation that changes a node of the managed
// tree. An import mirrors OpenStack until somebody promotes it — whatever is
// changed here would be overwritten by the next reconcile, and promoting is
// where it gets a budget, an owner and a limit — and a node that is retired or
// rejected is past changing.
func (s *Service) loadLive(ctx context.Context, id string) (*model.Node, error) {
	n, err := s.loadNode(ctx, id)
	if err != nil {
		return nil, err
	}
	if n.Status == model.StatusImported {
		return nil, refuse(common.ErrForbidden, "Ein importiertes Projekt ändert sich nur durch Übernehmen.", "An imported project changes only by adopting it.")
	}
	if model.IsTerminalStatus(n.Status) {
		return nil, refuse(common.ErrConflict, "Im Status %q lässt sich nichts mehr ändern.", "Nothing can be changed in status %q.", n.Status)
	}
	return n, nil
}

// parentChainNodes returns the node's ancestor budgets (parent upward, exclusive).
func (s *Service) parentChainNodes(ctx context.Context, node *model.Node) ([]model.Node, error) {
	if node.ParentID == nil {
		return nil, nil
	}
	return s.nodeChain(ctx, *node.ParentID)
}
