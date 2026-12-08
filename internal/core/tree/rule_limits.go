package tree

import (
	"context"
	"fmt"

	"github.com/pfisterer/openstack-management-api/internal/common"
	"github.com/pfisterer/openstack-management-api/internal/core/model"
	"github.com/pfisterer/openstack-management-api/internal/core/nodestore"
)

// checkAvailabilityWithdrawal refuses to take an availability away from a budget
// while something below it still holds it.
//
// The parent-child rule is enforced when a CHILD is written, so it cannot catch
// this direction: lowering a parent from 1 to 0 leaves every existing descendant
// holding a resource its parent no longer has, and nothing would ever notice.
// Quantities have the same problem and the same answer — "new limit is below
// current active usage" — so this is that check for the other kind.
//
// Refusing rather than cascading is deliberate. A cascade would silently revoke
// a network or a GPU flavour across a whole subtree, in projects whose owners
// never asked for the change; making the withdrawal fail puts the decision back
// with the person who has to take it away one node at a time.
func (s *Service) checkAvailabilityWithdrawal(ctx context.Context, node model.Node, newLimit common.ProjectQuota) error {
	withdrawn := make([]string, 0, len(s.resources()))
	for _, r := range s.resources() {
		if !r.IsBool() {
			continue
		}
		if node.Limit.Grants(r.ID) && !newLimit.Grants(r.ID) {
			withdrawn = append(withdrawn, r.ID)
		}
	}
	if len(withdrawn) == 0 {
		return nil
	}

	holders, err := s.descendantsHolding(ctx, node, withdrawn, func(l common.ProjectQuota, id string) bool { return l.Grants(id) })
	if err != nil {
		return err
	}
	for _, id := range withdrawn {
		if names := holders[id]; len(names) > 0 {
			return invalid("%q lässt sich nicht zurückziehen, solange es %d Budgets oder Projekte darunter noch haben (z. B. %s).", "%q cannot be withdrawn while %d budgets or projects below still have it (e.g. %s).", id, len(names), names[0])
		}
	}
	return nil
}

// checkRateLowering refuses to lower a budget's rate below what a budget or
// project under it already has: the counterpart of "new limit is below current
// active usage" for caps per project, which never sum and so have no usage.
func (s *Service) checkRateLowering(ctx context.Context, node model.Node, newLimit common.ProjectQuota) error {
	var lowered []string
	for _, id := range s.rateIDs() {
		next := newLimit[id]
		if next == common.UnlimitedQuota {
			continue
		}
		if cur := node.Limit[id]; cur == common.UnlimitedQuota || next < cur {
			lowered = append(lowered, id)
		}
	}
	if len(lowered) == 0 {
		return nil
	}
	holders, err := s.descendantsHolding(ctx, node, lowered, func(l common.ProjectQuota, id string) bool {
		return l[id] == common.UnlimitedQuota || l[id] > newLimit[id]
	})
	if err != nil {
		return err
	}
	for _, id := range lowered {
		if names := holders[id]; len(names) > 0 {
			return invalid("Das neue Limit für %q (%d je Projekt) liegt unter dem, was %d Budgets oder Projekte darunter haben (z. B. %s).", "The new limit for %q (%d per project) is below what %d budgets or projects below have (e.g. %s).", id, newLimit[id], len(names), names[0])
		}
	}
	return nil
}

// descendantsHolding reports, per resource id, the names of nodes in the subtree
// whose limit holds it (holds: an availability granted, a rate above a new cap).
// The node itself is excluded — it is the one being changed.
func (s *Service) descendantsHolding(ctx context.Context, root model.Node, resourceIDs []string, holds func(limit common.ProjectQuota, id string) bool) (map[string][]string, error) {
	parentMap, err := s.buildSubtreeParentMap(ctx, []model.Node{root})
	if err != nil {
		return nil, fmt.Errorf("walk subtree: %w", err)
	}

	budgetIDs := make([]string, 0, len(parentMap))
	for id := range parentMap {
		budgetIDs = append(budgetIDs, id)
	}
	// Leaves are not in the parent map — it walks budgets only — so they are
	// fetched in one go under every budget of the subtree.
	leaves, err := s.store.ListNodes(ctx, nodestore.NodeQuery{ParentIDs: budgetIDs, Kinds: []string{model.KindAllocation}}, 0, 0)
	if err != nil {
		return nil, fmt.Errorf("load subtree leaves: %w", err)
	}
	budgets, err := s.store.ListNodes(ctx, nodestore.NodeQuery{IDs: budgetIDs}, 0, 0)
	if err != nil {
		return nil, fmt.Errorf("load subtree budgets: %w", err)
	}

	// An allocation of the subtree holds it through its limit; a project that has it from an allocation elsewhere does not depend on this budget at all. Ended and rejected allocations hold nothing any more.
	live := func(n model.Node, id string) bool {
		if n.Kind == model.KindAllocation && (n.Status == model.StatusEnded || n.Status == model.StatusRejected) {
			return false
		}
		return holds(n.Limit, id)
	}
	out := make(map[string][]string, len(resourceIDs))
	for _, n := range append(budgets, leaves...) {
		if n.ID == root.ID {
			continue
		}
		for _, id := range resourceIDs {
			if live(n, id) {
				out[id] = append(out[id], nodeLabel(n))
			}
		}
	}
	return out, nil
}

// nodeLabel names a node for an error message: its name where it has one,
// otherwise its id. Leaves often carry no name.
func nodeLabel(n model.Node) string {
	if n.Name != "" {
		return n.Name
	}
	return n.ID
}

// checkCapacity verifies that adding addLimit to the current committed usage of
// each budget in ancestors stays within its limit. subtractLimit is removed from
// the committed total first — used when a change_pending node's current resources
// are already in the active set and must not be double-counted.
func (s *Service) checkCapacity(ctx context.Context, ancestors []model.Node, addLimit, subtractLimit common.ProjectQuota) error {
	if len(ancestors) == 0 {
		return nil
	}
	subtreeUsage, err := s.loadSubtreeUsage(ctx, ancestors)
	if err != nil {
		return fmt.Errorf("compute subtree usage for capacity check: %w", err)
	}
	for _, ancestor := range ancestors {
		// One that inherits has no limit of its own; the budget above it
		// whose limit applies is in the chain too.
		if ancestor.InheritsLimit {
			continue
		}
		// A rate is held per allocation: the budget's value is the most one may have, whatever the others under it hold.
		if id, ok := shortfall(addLimit, ancestor.Limit, s.rateIDs()); ok {
			return invalid("Budget %q (%s) erlaubt für %s höchstens %d je Projekt, beantragt sind %d.", "Budget %q (%s) allows %s up to %d per project, %d are asked for.", ancestor.ID, ancestor.Name, id, ancestor.Limit[id], addLimit[id])
		}
		// So is a consumption resource: the budget bounds what is consumed below it, not what is granted, so an allocation may have up to its limit whatever the others have. Lowering an allocation is always allowed, also one above a limit lowered since.
		if id, ok := consumptionBeyond(addLimit, subtractLimit, ancestor.Limit, s.consumptionIDs()); ok {
			return invalid("Budget %q (%s) erlaubt für %s höchstens %d je Projekt, beantragt sind %d.", "Budget %q (%s) allows %s up to %d per project, %d are asked for.", ancestor.ID, ancestor.Name, id, ancestor.Limit[id], addLimit[id])
		}
		committed := subtreeUsage[ancestor.ID].Total(s.allocationIDs())
		deduct(committed, subtractLimit, s.allocationIDs())
		needed, err := quotaAddChecked(committed, addLimit, s.allocationIDs())
		if err != nil {
			return invalid("Budget %q (%s) reicht nicht aus: %w", "Budget %q (%s) is not enough: %w", ancestor.ID, ancestor.Name, err)
		}
		if id, ok := shortfall(needed, ancestor.Limit, s.allocationIDs()); ok {
			// Named, with the numbers: "capacity exceeded" alone leaves a
			// request with ten resources to guess which one did not fit.
			free := ancestor.Limit[id] - (needed[id] - addLimit[id])
			return invalid("Budget %q (%s) reicht nicht aus: %s braucht %d, frei sind %d.", "Budget %q (%s) is not enough: %s needs %d, %d are free.", ancestor.ID, ancestor.Name, id, addLimit[id], max(free, 0))
		}
	}
	return nil
}

// consumptionBeyond is the first consumption resource of ids where an allocation going from held to want rises above limit; lowering, also to a value still above a limit lowered since, never is (decided 08.12.2026).
func consumptionBeyond(want, held, limit common.ProjectQuota, ids []string) (string, bool) {
	for _, id := range ids {
		if limit[id] != common.UnlimitedQuota && want[id] > limit[id] && want[id] > held[id] {
			return id, true
		}
	}
	return "", false
}

// validateLeafLimit rejects a leaf limit that is negative, above its bound, set on an unmanaged resource, or empty. A leaf limit is a concrete allocation with no "unlimited" sentinel: a negative value would lower the tracked usage and map to Nova's unlimited, letting a request grab unbounded resources. The bound is the catalogue's maximum for a project where it has one (see leafBound).
func (s *Service) validateLeafLimit(q common.ProjectQuota) error {
	return s.validateCounts(q, s.leafBound)
}

// validateRequesterLimit is validateLeafLimit for the per-requester limit of an auto-approve policy: what one person may hold in several projects together, so it is not held to the maximum of one project.
func (s *Service) validateRequesterLimit(q common.ProjectQuota) error {
	return s.validateCounts(q, func(string) int { return common.MaxQuotaValue })
}

// validateCounts is the leaf rule for every count of q: not negative and at most bound(id).
func (s *Service) validateCounts(q common.ProjectQuota, bound func(id string) int) error {
	if err := s.validateKnownResources(q); err != nil {
		return err
	}
	if err := s.validateAvailabilities(q); err != nil {
		return err
	}
	for key, val := range q {
		if s.isBool(key) {
			continue
		}
		if val < 0 {
			return invalid("Das Limit für %q darf nicht negativ sein (angegeben: %d).", "The limit for %q must not be negative (given: %d).", key, val)
		}
		if limit := bound(key); val > limit {
			return invalid("Das Limit für %q darf höchstens %d sein (angegeben: %d).", "The limit for %q may be at most %d (given: %d).", key, limit, val)
		}
	}
	return nil
}

// leafBound is the most a single project may hold of a count: the catalogue's maximum where it names one, never more than common.MaxQuotaValue.
func (s *Service) leafBound(id string) int {
	for _, r := range s.resources() {
		if r.ID == id && r.Max > 0 && r.Max < common.MaxQuotaValue {
			return r.Max
		}
	}
	return common.MaxQuotaValue
}

// validateBudgetLimit rejects unknown resources, values above common.MaxQuotaValue and negative values other than the UnlimitedQuota sentinel. Missing keys count as 0 — an intentionally hard cap. A budget is not held to the catalogue's maximum: that is the most for one project, and a budget holds many.
func (s *Service) validateBudgetLimit(q common.ProjectQuota) error {
	if err := s.validateKnownResources(q); err != nil {
		return err
	}
	if err := s.validateAvailabilities(q); err != nil {
		return err
	}
	for key, val := range q {
		if s.isBool(key) {
			continue
		}
		if val < 0 && val != common.UnlimitedQuota {
			return invalid("Das Limit für %q muss >= 0 sein oder %d für unbegrenzt (angegeben: %d).", "The limit for %q must be >= 0, or %d for unlimited (given: %d).", key, common.UnlimitedQuota, val)
		}
		if val > common.MaxQuotaValue {
			return invalid("Das Limit für %q darf höchstens %d sein (angegeben: %d).", "The limit for %q may be at most %d (given: %d).", key, common.MaxQuotaValue, val)
		}
	}
	return nil
}

// validateAvailabilities holds availabilities to 0 or 1.
//
// The value that matters here is UnlimitedQuota. "Unlimited access to a network"
// is not a thing, and letting it through would be worse than meaningless: the
// parent-child rule reads UnlimitedQuota as "no cap", so a -1 on an availability
// would act as a wildcard that hands the resource to every descendant.
//
// Anything above 1 is refused for the same reason a boolean has two values —
// a 2 would sort above a 1 in the edge check and mean nothing at all.
func (s *Service) validateAvailabilities(q common.ProjectQuota) error {
	for key, val := range q {
		if !s.isBool(key) {
			continue
		}
		if val != 0 && val != 1 {
			return invalid("%q ist eine Verfügbarkeit: freigegeben (1) oder nicht (0), angegeben: %d.", "%q is an availability: granted (1) or not (0), given: %d.", key, val)
		}
	}
	return nil
}

// isBool reports whether a resource id names an availability. Unknown ids answer
// false; validateKnownResources is what rejects those, and it runs first.
func (s *Service) isBool(id string) bool {
	for _, r := range s.resources() {
		if r.ID == id {
			return r.IsBool()
		}
	}
	return false
}

// validateKnownResources rejects ids the catalogue does not know, and any value
// but zero for an availability that is being withdrawn: it stays known so the
// zeros the withdrawal wrote validate, but it cannot be granted again.
func (s *Service) validateKnownResources(q common.ProjectQuota) error {
	known := make(map[string]common.Resource, len(s.resources()))
	for _, r := range s.resources() {
		known[r.ID] = r
	}
	for key, v := range q {
		r, ok := known[key]
		if !ok {
			return invalid("Unbekannte Ressource %q.", "Unknown resource %q.", key)
		}
		if r.Withdrawn && v != 0 {
			return invalid("%q wird zurückgezogen und lässt sich nicht mehr vergeben.", "%q is being withdrawn and can no longer be granted.", key)
		}
	}
	return nil
}

// bindingBudget returns the budget whose limit applies at n: n itself, or,
// where n inherits its limit (Node.InheritsLimit), the nearest budget above it
// with one of its own. A budget that inherits stores no limit, so reading its
// own would read zero everywhere. The checks have the chain in hand and use
// bindingInChain; this is for showing a single node.
func (s *Service) bindingBudget(ctx context.Context, n *model.Node) (*model.Node, error) {
	if !n.InheritsLimit {
		return n, nil
	}
	chain, err := s.nodeChain(ctx, n.ID)
	if err != nil {
		return nil, err
	}
	if b := bindingInChain(chain); b != nil {
		return b, nil
	}
	return nil, invalid("Das Budget %q übernimmt sein Limit, aber kein Budget darüber hat eines.", "The budget %q inherits its limit, but no budget above has one.", nodeLabel(*n))
}

// withDefaultAvailabilities gives a new project the availabilities whose default is 1 and that the budget it draws from holds, where the request does not name them — only in the areas the project asks something of (a cloud project gets no workspace server types). The project form presets them, but the start page, an auto-approve budget's preset and API clients send only quantities; so every way to a project gets them (e.g. the server types ws-profile-*), and an explicit 0 stays 0.
func (s *Service) withDefaultAvailabilities(chain []model.Node, limit common.ProjectQuota) common.ProjectQuota {
	binding := bindingInChain(chain)
	if binding == nil {
		return limit
	}
	areas := map[string]bool{}
	for _, r := range s.resources() {
		if !r.IsBool() && limit[r.ID] != 0 {
			areas[r.InArea()] = true
		}
	}
	var out common.ProjectQuota
	for _, r := range s.resources() {
		if !r.IsBool() || r.Withdrawn || r.Default != 1 || !areas[r.InArea()] {
			continue
		}
		if _, named := limit[r.ID]; named {
			continue
		}
		if !grantsAvailability(binding, r.ID) {
			continue
		}
		if out == nil {
			out = make(common.ProjectQuota, len(limit)+1)
			for k, v := range limit {
				out[k] = v
			}
		}
		out[r.ID] = 1
	}
	if out == nil {
		return limit
	}
	return out
}

// grantsAvailability reports whether budget b grants availability id to what draws from it: the root grants every one it offers, any other budget only with 1 in its limit (decided 10.11.2026: a -1 there is no grant). b is the budget whose limit applies (bindingInChain), not one that inherits.
func grantsAvailability(b *model.Node, id string) bool {
	return b.ID == model.RootNodeID || b.Limit.Grants(id)
}

// bindingInChain is bindingBudget on a chain already loaded, nearest first:
// its first node with a limit of its own, nil for an empty chain.
func bindingInChain(chain []model.Node) *model.Node {
	for i := range chain {
		if !chain[i].InheritsLimit {
			return &chain[i]
		}
	}
	return nil
}

// validateChildBudgetLimit enforces the static invariant that a child budget's
// limit cannot exceed its direct parent's limit for any resource (and cannot be
// unlimited under a limited parent). Enforced on every edge — create, approve,
// direct limit edit and reparent — so it holds inductively across the tree.
func (s *Service) validateChildBudgetLimit(parent *model.Node, childLimit common.ProjectQuota) error {
	for _, r := range s.resources() {
		id := r.ID
		parentCap := parent.Limit[id]
		childCap := childLimit[id]
		if parentCap == common.UnlimitedQuota {
			continue
		}
		if childCap == common.UnlimitedQuota {
			return invalid("Das Limit für %q kann nicht unbegrenzt sein, wenn das Budget darüber %d hat.", "The limit for %q cannot be unlimited when the budget above has %d.", id, parentCap)
		}
		if childCap > parentCap {
			return invalid("Das Limit für %q (%d) ist größer als das des Budgets darüber (%d).", "The limit for %q (%d) is larger than that of the budget above (%d).", id, childCap, parentCap)
		}
	}
	return nil
}

// validateLeafAvailabilities refuses a project limit that grants an availability
// the project's budget does not hold.
//
// Budgets get this rule on every edge from validateChildBudgetLimit; projects
// need it separately, because nothing else would catch it — the capacity and
// per-requester checks count quantities only, and availabilities never sum.
// Without it anyone who may request under a budget could grant themselves any
// availability by naming it, and an auto-approve budget would even approve it
// on the spot. The UI hides what a budget does not carry, but that is only
// presentation.
//
// The root holds the whole catalogue (see availableResourcesFor).
func (s *Service) validateLeafAvailabilities(parent *model.Node, limit common.ProjectQuota) error {
	for _, r := range s.resources() {
		if !r.IsBool() || !limit.Grants(r.ID) {
			continue
		}
		if parent == nil {
			return invalid("%q lässt sich ohne Budget nicht vergeben.", "%q cannot be granted without a budget.", r.ID)
		}
		if grantsAvailability(parent, r.ID) {
			continue
		}
		return invalid("%q ist im Budget %q nicht verfügbar; es muss diesem Budget erst freigegeben werden.", "%q is not available in the budget %q; it has to be granted to that budget first.", r.ID, nodeLabel(*parent))
	}
	return nil
}

// checkBudgetLimit checks limit as the new limit of budget n against the
// chain above it, nearest first: a valid limit, and no more than the budget
// whose limit applies there. inForce says the limit replaces one that budgets
// and projects below already rely on — then it may neither withdraw an
// availability somebody below still holds nor fall below what is in use.
// Every path that sets a budget's limit comes through here.
func (s *Service) checkBudgetLimit(ctx context.Context, n model.Node, chain []model.Node, limit common.ProjectQuota, inForce bool) error {
	if err := s.validateBudgetLimit(limit); err != nil {
		return err
	}
	if b := bindingInChain(chain); b != nil {
		if err := s.validateChildBudgetLimit(b, limit); err != nil {
			return err
		}
	}
	if !inForce {
		return nil
	}
	if err := s.checkAvailabilityWithdrawal(ctx, n, limit); err != nil {
		return err
	}
	if err := s.checkRateLowering(ctx, n, limit); err != nil {
		return err
	}
	probe := n
	probe.Limit = limit
	subtreeUsage, err := s.loadSubtreeUsage(ctx, []model.Node{probe})
	if err != nil {
		return fmt.Errorf("compute subtree usage for limit check: %w", err)
	}
	// Only what is handed out binds a budget's limit: a consumption resource's limit may always be lowered (decided 08.12.2026), what is granted below it then stops at the lower limit once consumed.
	inUse := subtreeUsage[n.ID].Total(s.allocationIDs())
	if id, short := shortfall(inUse, limit, s.allocationIDs()); short {
		return invalid("Das neue Limit für %q (%d) liegt unter dem, was derzeit belegt ist (%d).", "The new limit for %q (%d) is below what is in use now (%d).", id, limit[id], inUse[id])
	}
	return nil
}

// checkLeafLimit checks limit as the limit of an allocation placed under chain,
// nearest first: a valid limit, every availability in it held by the budget
// whose limit applies there, and no availability in it that another allocation
// of the same project already grants (project is the allocation; a new one
// carries only its ProjectID). commit says the limit is being granted: then
// every budget in the chain must have room for it, subtract being what the
// project holds there already. A request that only waits for a decision
// commits nothing, so capacity is checked when it is decided. Every path that
// sets a project's limit comes through here.
func (s *Service) checkLeafLimit(ctx context.Context, project model.Node, chain []model.Node, limit, subtract common.ProjectQuota, commit bool) error {
	if err := s.validateLeafLimit(limit); err != nil {
		return err
	}
	if b := bindingInChain(chain); b != nil {
		if err := s.validateLeafAvailabilities(b, limit); err != nil {
			return err
		}
	}
	if err := s.checkProjectAvailabilities(ctx, project.ProjectID, project.ID, limit); err != nil {
		return err
	}
	if commit {
		return s.checkCapacity(ctx, chain, limit, subtract)
	}
	return nil
}

// loadTarget loads the budget a node is to be moved under — by a move or the
// promotion of an import — and checks that the caller may take the node away
// from where it is and put it there. Returns the target and its chain,
// nearest first.
func (s *Service) loadTarget(ctx context.Context, userTokens common.TokenList, current *model.Node, targetID string) (*model.Node, []model.Node, error) {
	target, err := s.store.GetNode(ctx, targetID)
	if err != nil {
		return nil, nil, fmt.Errorf("load new parent: %w", err)
	}
	if target == nil {
		return nil, nil, refuse(common.ErrNotFound, "Das Ziel-Budget wurde nicht gefunden.", "The target budget was not found.")
	}
	if target.Kind != model.KindBudget || target.Status != model.StatusApproved {
		return nil, nil, invalid("Das Ziel muss ein genehmigtes Budget sein.", "The target must be an approved budget.")
	}
	// A wrong target is a wrong request, not a missing right.
	if target.ID == model.UnassignedNodeID {
		return nil, nil, invalid("Nach „Nicht zugeordnet“ lässt sich nichts verschieben.", "Nothing can be moved to “Unassigned”.")
	}
	chain, err := s.nodeChain(ctx, target.ID)
	if err != nil {
		return nil, nil, err
	}
	if manages, err := s.managesParentChain(ctx, userTokens, current); err != nil {
		return nil, nil, err
	} else if !manages {
		return nil, nil, errNoPermission
	}
	// chain starts at the target, so this is managesNode on it.
	if !managesInChain(common.NewTokenSet(userTokens), chain) {
		return nil, nil, errNoPermission
	}
	return target, chain, nil
}

// limitShrinks reports whether next asks for nothing that current does not
// already hold: no count grows and no availability is newly switched on.
// Giving something back never needs anybody's permission. A project's own
// limit (leafChangeDecision) and an allocation (SetAllocation) are told apart
// from growth by this alone.
func (s *Service) limitShrinks(current, next common.ProjectQuota) bool {
	for id := range next {
		if s.isBool(id) {
			if next.Grants(id) && !current.Grants(id) {
				return false
			}
			continue
		}
		v := next[id]
		if v > current[id] {
			return false
		}
	}
	return true
}
