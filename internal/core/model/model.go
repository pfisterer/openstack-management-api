// Package tree implements the unified resource-delegation model: a single tree of
// nodes in which budgets are the inner nodes and project requests are the leaves.
//
// Three rules replace the previous delegation/project/eligibility special cases:
//
//  1. Usage(N) is the sum of the Limits of all active (approved / change_pending)
//     descendant LEAVES of N.
//  2. Managing a node (approve/reject children, edit, delete, reparent) requires a
//     token in the AdminScope of the node's PARENT CHAIN. Root admins are simply the
//     AdminScope of the root node — there is no separate bypass code path.
//  3. Requesting under N requires a token in N.EligibleRequesters; the child starts
//     pending. If N carries an AutoApprove policy and the requester's cumulative
//     active usage under N stays within the per-requester limit, if it has one
//     (and every ancestor has capacity), the request is approved immediately.
package model

import (
	"encoding/json"
	"math"
	"slices"
	"time"

	"github.com/pfisterer/openstack-management-api/internal/common"
)

// SubBudgetRequestsAllowed reports whether eligible requesters may request a
// sub-budget under this node. Unset means allowed, so existing budgets keep
// behaving as before.
func (n *Node) SubBudgetRequestsAllowed() bool {
	return n == nil || n.AllowSubBudgetRequests == nil || *n.AllowSubBudgetRequests
}

// RequestsBeyondAutoApproveAllowed reports whether eligible requesters may ask
// this budget for more than its auto-approve policy grants — a request that
// then waits for a manager. Without a policy there is nothing to go beyond, so
// it is always true there. Unset means allowed, as before the field existed.
func (n *Node) RequestsBeyondAutoApproveAllowed() bool {
	return n == nil || n.AutoApprove == nil ||
		n.AllowRequestsBeyondAutoApprove == nil || *n.AllowRequestsBeyondAutoApprove
}

// ExtensionsAutoApproved reports whether this budget's auto-approve policy also
// covers a later end date for a project below it. Unset means it does, as
// before the field existed; without a policy nothing is auto-approved anyway.
func (n *Node) ExtensionsAutoApproved() bool {
	return n != nil && n.AutoApprove != nil &&
		(n.AutoApproveExtensions == nil || *n.AutoApproveExtensions)
}

// Node kinds.
//
// Since the allocation_leaves model (25.11.2026) a project is not part of the tree: it is an object of its own (ParentID nil) made of one or more allocations, and each allocation is a leaf directly under the one budget that pays for it. The tree stays a real tree of budgets and allocations, so every subtree mechanism (usage, ends and terms carried down, withdrawals, deletion, rights) works per allocation as it did per project leaf. What OpenStack and the AI service are given is the sum of a project's allocations, cached on the project (Limit) and recomputed whenever one of them changes.
const (
	KindBudget     = "budget"     // inner node: a delegated budget
	KindProject    = "project"    // a project: owner, members, provider bindings; not in the tree
	KindAllocation = "allocation" // leaf: the part of a project one budget pays for
)

// Node lifecycle statuses.
//
// pending → approved | rejected
// approved → change_pending → approved (change applied or discarded)
// approved → released (leaves only; drives OpenStack deprovisioning)
// released → archived (set by the reconciler once the OpenStack project is
// archived — disabled, servers shelved, floating IPs released)
// released | archived → gone: once the OpenStack project is deleted the leaf is
// removed; what it used stays in the usage history
// imported: synthetic read-only leaf created by the reconciler for an OpenStack
// project that is not tracked here; lives under the "unassigned" node until promoted.
//
// Note: there is deliberately NO change_rejected status. Rejecting a change on an
// approved node discards the pending changes and returns the node to approved —
// the previously approved state stays fully valid (the old model killed the whole
// project on a rejected change, which orphaned its OpenStack resources).
const (
	StatusPending       = "pending"
	StatusApproved      = "approved"
	StatusChangePending = "change_pending"
	StatusRejected      = "rejected"
	StatusReleased      = "released"
	StatusArchived      = "archived"
	StatusImported      = "imported"
	// StatusEnded is an allocation that no longer pays for its project: given back, withdrawn by a manager, or let run out at its own end while the project was extended without it (Node.EndsAlone). Terminal and never charged; the project itself goes on with its other allocations.
	StatusEnded = "ended"
)

// Project start modes (Node.StartWhen).
const (
	// StartNow: the project starts as soon as one of its allocations is approved; the others follow when decided.
	StartNow = "now"
	// StartAll: all or nothing — the project waits until every allocation it asked for is approved, and is refused as a whole when one of them is.
	StartAll = "all"
)

// Node flags — orthogonal markers that modify reconciler behaviour.
const (
	// FlagPromoteOnReconcile is set by the promote API on an imported leaf. The
	// reconciler tags the existing OpenStack project with the node ID, transitions
	// the node to "pending" and removes the flag; the node then flows through the
	// normal approval cycle under its new parent.
	FlagPromoteOnReconcile = "promote_on_reconcile"
	// FlagDeleteRequested is set on a released or archived leaf when someone
	// asks for it to be deleted for good. The reconciler empties and deletes the
	// OpenStack project on its next passes, whatever the grace period says, and
	// then removes the leaf.
	FlagDeleteRequested = "delete_requested"
	// FlagFollowMax marks an allocation the hook "always the maximum" (Node.FollowAutoApproveMax) keeps: it follows the person's limit of its budget, and once the budget grants the owner nothing any more it gives its consumption back and ends.
	FlagFollowMax = "follow_auto_approve_max"
)

// AutoCreatedLLM is Node.AutoCreated of the personal LLM project.
const AutoCreatedLLM = "llm"

// Well-known bootstrapped node IDs.
const (
	// RootNodeID is the single parentless node. Its AdminScope is synchronized from
	// ROOT_ADMIN_TOKENS on every startup — the config is the source of truth.
	RootNodeID = "root"
	// UnassignedNodeID is the collection point for reconciler-imported leaves. Its
	// limit is all-zero, which makes approving anything under it arithmetically
	// impossible; imported leaves must be promoted (reparented) into a real budget.
	UnassignedNodeID = "unassigned"
)

// ActiveStatuses are the leaf states that always consume capacity: the project
// is live in OpenStack and its limit is in force.
var ActiveStatuses = []string{StatusApproved, StatusChangePending}

// RetiredStatuses are the states of a leaf that was given up but whose
// OpenStack project may still exist: released, and archived after it.
var RetiredStatuses = []string{StatusReleased, StatusArchived}

// ReconcilableStatuses are the leaf states the reconciler projects into OpenStack.
// change_pending leaves keep their currently approved limit active while the
// proposed change awaits approval.
var ReconcilableStatuses = []string{StatusApproved, StatusChangePending}

// ManagedStatuses are the states in which a node awaits a manager decision.
var ManagedStatuses = []string{StatusPending, StatusChangePending}

// KnownStatuses contains every real (non-imported) status. The reconciler uses it
// to recognise OpenStack projects that are already tracked by a node in any state,
// so they are not re-imported.
var KnownStatuses = []string{
	StatusPending,
	StatusApproved,
	StatusChangePending,
	StatusRejected,
	StatusReleased,
	StatusArchived,
}

// AutoApprove is the auto-approve policy of a budget node. When set, an eligible
// requester's leaf is approved immediately as long as all ancestors have
// remaining capacity. It comes in two flavours:
//
//   - pool (PerRequesterLimit empty): the budget's own capacity is the only
//     bound — the shape of a budget handed to one person, or to a team that
//     shares it, where a per-person cap would only restate the budget.
//   - individual limits (PerRequesterLimit set): additionally, the requester's
//     cumulative active usage under this budget (matched by Owner) must stay
//     within it — the shape of a course budget split among its students.
//
// A pool also grants sub-budget requests, whenever the edge rule allows them.
// A budget with individual limits takes no sub-budget requests at all
// (AllowSubBudgetRequests must be false); its managers still create
// sub-budgets directly.
//
// The per-requester cap and the budget's own total Limit are two separate,
// independently meaningful values.
type AutoApprove struct {
	PerRequesterLimit common.ProjectQuota `json:"per_requester_limit,omitempty"`
}

// IsPool reports whether the policy grants from the whole budget, with no
// per-person cap on top.
func (a *AutoApprove) IsPool() bool {
	return a != nil && len(a.PerRequesterLimit) == 0
}

// Allocation is how a project shows one of its allocation leaves (attached to API responses, never persisted on the project): which budget pays for what, until when, and in which state.
type Allocation struct {
	ID       string              `json:"id"`
	BudgetID string              `json:"budget_id"`
	Status   string              `json:"status"`
	Limit    common.ProjectQuota `json:"limit"`
	// TerminationDate is how long the allocation's budget has granted it; the project ends at the earliest of these (Node.TerminationDate), and every allocation runs until then.
	TerminationDate *string `json:"termination_date,omitempty"`
	// EndsAlone marks an allocation the project was extended without: it ends at its own date and the project goes on with the others.
	EndsAlone bool `json:"ends_alone,omitempty"`
	// Attributes are the allocation's own attributes (cost centre and the like), set by its budget's managers.
	Attributes Attributes `json:"attributes,omitempty"`
	// Pending is a change of this allocation waiting for the budget's managers.
	Pending   *PendingChanges `json:"pending,omitempty"`
	Reason    string          `json:"reason,omitempty"`
	CreatedBy string          `json:"created_by,omitempty"`
	CreatedAt string          `json:"created_at,omitempty"`
	// Revision of the allocation node, for deciding on it (ApproveNodeRequest.ExpectedRevision).
	Revision int `json:"revision"`
	// BudgetName is the name of the paying budget.
	BudgetName string `json:"budget_name,omitempty"`
	// BudgetPath is the budgets from below the root down to BudgetID, root-most first.
	BudgetPath []PathEntry `json:"budget_path,omitempty"`
}

// PathEntry is one budget on the way down from the root.
type PathEntry struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// EffectiveLimit is what a node holds in total. On a project that is the sum of its allocations, cached in Limit; on every other node its Limit.
func (n Node) EffectiveLimit() common.ProjectQuota {
	return n.Limit
}

// PendingChanges holds proposed modifications awaiting approval (status change_pending).
type PendingChanges struct {
	Limit           *common.ProjectQuota     `json:"limit,omitempty"`
	TerminationDate *string                  `json:"termination_date,omitempty"`
	AuthorizedUsers *[]common.AuthorizedUser `json:"authorized_users,omitempty"`
}

// Actor is who made a change, and through which door they came.
//
// The two halves are recorded for different reasons. Email is the person the
// change is attributed to and the only one that carries authority. Via is
// provenance: a change an agent made with someone's token is exactly as
// authorised as one they made in the UI — the token carries their identity and
// their rights are fetched fresh — but "a person did this" and "something did
// this for them" are not the same sentence, and an audit trail that cannot tell
// them apart answers the first question anyone asks of it with a guess.
//
// It is a struct rather than a second string parameter because the two are both
// strings and both about the caller: side by side in a call, swapping them
// compiles cleanly and silently attributes every change to a channel name.
type Actor struct {
	// Email identifies the person the change is attributed to and whose rights it was made with. While an admin acts on behalf of somebody (X-Act-As), that somebody.
	Email string
	// ActedBy is the admin who actually made the change on Email's behalf; empty when the person acted themself.
	ActedBy string
	// Via names the channel. Empty means the web UI and the REST API; see
	// Channel, which is what actually reaches the history.
	Via string
}

// ChannelUI is what an unset channel means: a person acting in the web UI or
// through the REST API directly.
const ChannelUI = "ui"

// ChannelReconciler is the reconciler acting on what it found in OpenStack.
const ChannelReconciler = "reconciler"

// ChannelMCP is an agent acting with a person's API token.
const ChannelMCP = "mcp"

// ChannelLLMAutoProject is the route that creates a person's personal LLM project (POST /v1/areas/llm/auto-project), asked mostly by the LLM service with the person's own sign-in.
const ChannelLLMAutoProject = "llm-auto-project"

// ChannelSystem is the service acting by itself (the expiry sweep, the migration).
const ChannelSystem = "system"

// Channel returns the channel to record, defaulting an unset one to ChannelUI.
//
// Written out rather than left empty on purpose: an empty string in a stored
// entry already means something else — that the entry predates this field —
// and folding "the UI" together with "we did not know yet" would throw away the
// distinction on the day it becomes interesting.
func (a Actor) Channel() string {
	if a.Via == "" {
		return ChannelUI
	}
	return a.Via
}

// UIActor is the caller for a change arriving through the web UI or the REST
// API. Named rather than spelled out at each of some fifty call sites, so that
// the ones that are NOT the UI stand out.
func UIActor(email string) Actor { return Actor{Email: email} }

// ActorFor is the caller of a change made as user, by actor, through via (empty: the UI): the person acted as, with the admin who acted for them in ActedBy where that is somebody else (X-Act-As). The REST handlers and the MCP tools both build their actor here, so acting on behalf lands in the history the same way from either.
func ActorFor(user, actor, via string) Actor {
	a := Actor{Email: user, Via: via}
	if actor != user {
		a.ActedBy = actor
	}
	return a
}

// PurgeProgress is one pass of emptying a project: the step it is in, of how
// many, and — when it is not just waiting for OpenStack to finish deleting —
// why it is held up.
type PurgeProgress struct {
	// Step is "access" (taking over the project), a stage of emptying it
	// ("servers", "volumes", …) or "project" (deleting the project itself).
	Step  string `json:"step"`
	Index int    `json:"index"` // 1-based
	Steps int    `json:"steps"`
	// Blocked is empty while things go their way, else "unreachable" (a
	// service did not answer), "failed" (something could not be deleted),
	// "not_switched_on" (DNS zones or object storage, whose deleting is off)
	// or "no_session" (signing in to the project failed). Detail names what.
	Blocked string `json:"blocked,omitempty"`
	Detail  string `json:"detail,omitempty"`
	// Removed counts what has been deleted so far, over all passes.
	Removed   int    `json:"removed"`
	UpdatedAt string `json:"updated_at"`
}

// HistoryEntry records a lifecycle event on a node.
type HistoryEntry struct {
	Timestamp string `json:"timestamp"`
	Event     string `json:"event"`
	Actor     string `json:"actor"`
	// Via is the channel the change came through — "ui" or "mcp"; see Actor.
	// Entries written before this field existed have no key at all, which is
	// why an unset channel is stored as "ui" rather than left empty: the two
	// mean different things. The node lives in a jsonb column, so nothing
	// needed migrating.
	Via string `json:"via,omitempty"`
	// ActedBy is the admin who made the change on behalf of Actor, e.g. working on a ticket; absent when Actor acted themself.
	ActedBy             string               `json:"acted_by,omitempty"`
	StatusFrom          *string              `json:"status_from,omitempty"`
	StatusTo            string               `json:"status_to"`
	LimitFrom           *common.ProjectQuota `json:"limit_from,omitempty"`
	LimitTo             *common.ProjectQuota `json:"limit_to,omitempty"`
	TerminationDateFrom *string              `json:"termination_date_from,omitempty"`
	TerminationDateTo   *string              `json:"termination_date_to,omitempty"`
	ParentFrom          *string              `json:"parent_from,omitempty"`
	ParentTo            *string              `json:"parent_to,omitempty"`
	OwnerFrom           *string              `json:"owner_from,omitempty"`
	OwnerTo             *string              `json:"owner_to,omitempty"`
	// AllocationFrom names the budget an allocation entry is about; LimitFrom
	// and LimitTo then hold that allocation, not the project's own limit.
	AllocationFrom *string `json:"allocation_from,omitempty"`
	// AttributesFrom and AttributesTo are the node's own attributes before and
	// after an "attributes_changed" entry.
	AttributesFrom Attributes `json:"attributes_from,omitempty"`
	AttributesTo   Attributes `json:"attributes_to,omitempty"`
	// CapsFrom and CapsTo are the budget's own caps (common.Cap) that an entry changed, before and after: only the ids that differ; an id missing on one side was not set there.
	CapsFrom common.Caps `json:"caps_from,omitempty"`
	CapsTo   common.Caps `json:"caps_to,omitempty"`
	// ReasonFrom and ReasonTo are the node's purpose (Node.Reason) before and after an edit that changed it; Reason below is the note of the entry itself.
	ReasonFrom *string `json:"reason_from,omitempty"`
	ReasonTo   *string `json:"reason_to,omitempty"`
	Reason     *string `json:"reason,omitempty"`
}

// StatusUsage groups the aggregated limits and contributing leaf IDs for one status.
type StatusUsage struct {
	Limit   common.ProjectQuota `json:"limit"`
	NodeIDs []string            `json:"node_ids"`
}

// UsageByStatus maps leaf status → aggregated usage for that status.
type UsageByStatus map[string]StatusUsage

// Total collapses all status buckets into a single quota by summing each resource. A sum past the int range stays at its end instead of wrapping negative, which would read as free capacity.
func (u UsageByStatus) Total(resourceIDs []string) common.ProjectQuota {
	out := make(common.ProjectQuota)
	for _, statusUsage := range u {
		for _, id := range resourceIDs {
			a, b := out[id], statusUsage.Limit[id]
			sum := a + b
			switch {
			case b > 0 && sum < a:
				sum = math.MaxInt
			case b < 0 && sum > a:
				sum = math.MinInt
			}
			out[id] = sum
		}
	}
	return out
}

// UsagePerNode maps node ID → UsageByStatus rolled up over that node's subtree.
type UsagePerNode map[string]UsageByStatus

// Node is the single entity of the model. Budgets are inner nodes, project
// requests are leaves; both share one lifecycle, one authorization rule and one
// capacity mechanism.
type Node struct {
	ID       string  `json:"id"`
	Kind     string  `json:"kind" enums:"budget,project,allocation"`
	ParentID *string `json:"parent_id"`
	Status   string  `json:"status"`

	// Name is the human-readable label (budgets always, leaves optionally).
	Name string `json:"name,omitempty"`
	// Reason documents why the node was requested/created.
	Reason string `json:"reason,omitempty"`

	// Limit is the capacity cap for budgets and the concrete allocation for leaves.
	// Budget limits may use common.UnlimitedQuota (-1); leaf limits must be >= 0.
	Limit common.ProjectQuota `json:"limit"`

	// AdminScope holds the MANAGER tokens of this node: they approve/reject child
	// requests, edit this node's policy and create children directly. Managing
	// authority additionally flows down from every ancestor's AdminScope.
	// Consumption rights are deliberately NOT part of AdminScope (see
	// EligibleRequesters) — the old model's dual use of admin scope let allowance
	// members approve each other.
	//
	// On a project it names the people who administer it together with the
	// owner: they may rename it, request changes, edit this list and release it.
	// They cannot approve its requests (approval checks the chain ABOVE the
	// project) or transfer it, and they get no OpenStack role from it — access to
	// the project itself is AuthorizedUsers.
	AdminScope common.TokenList `json:"admin_scope,omitempty"`
	// EligibleRequesters holds the tokens allowed to request child nodes under
	// this node.
	EligibleRequesters common.TokenList `json:"eligible_requesters,omitempty"`
	// AutoApprove, when set on a budget, enables auto-approval — from the whole
	// budget (pool) or up to a per-requester limit.
	AutoApprove *AutoApprove `json:"auto_approve,omitempty"`
	// AllowSubBudgetRequests controls whether EligibleRequesters may ask for a
	// sub-budget here, or only for projects. It does NOT restrict managers: they
	// create sub-budgets directly and this governs requests only.
	// nil means allowed — the default, and the meaning of every node written
	// before this field existed.
	AllowSubBudgetRequests *bool `json:"allow_sub_budget_requests,omitempty"`
	// AllowRequestsBeyondAutoApprove controls whether EligibleRequesters may
	// ask for more than AutoApprove grants. False makes the policy a hard
	// limit: such a request — a new project or a change — is refused rather
	// than queued for a manager. Managers are not restricted, and without an
	// AutoApprove policy the field has no effect. nil means allowed.
	AllowRequestsBeyondAutoApprove *bool `json:"allow_requests_beyond_auto_approve,omitempty"`
	// AutoApproveExtensions controls whether the auto-approve policy also lets
	// a project's owner move its end later without a manager. False sends every
	// extension to a manager — a budget that hands out projects freely but
	// wants to hear when one is meant to keep running. nil means covered.
	AutoApproveExtensions *bool `json:"auto_approve_extensions,omitempty"`
	// MaxProjectTermDays caps how far ahead a project below this budget may
	// end: at most this many days from the day it is created or extended, and
	// never past a budget's end. Unlike TerminationDate it is a rule for the
	// projects, not an end of the budget itself — a budget for students may run
	// for years while each project in it runs for six months at a time. A
	// sub-budget may tighten it, never loosen it; lowering it shortens the
	// projects below. nil means no cap of its own.
	MaxProjectTermDays *int `json:"max_project_term_days,omitempty"`
	// Caps are the budget's own caps (common.Cap, declared by the providers): upper bounds for every project below it, which a budget below may only tighten; what applies to a project is the strictest value along its chain (ResolveCaps). Set by the budget's managers like the other policy fields. Nil means none of its own.
	Caps common.Caps `json:"caps,omitempty"`

	// InheritsLimit makes a budget a node for structure only: it has no limit
	// of its own but passes on the one of the budget above — a campus that
	// groups its faculties, a faculty that groups its courses. Its Limit stays
	// empty; checks that compare against a budget's limit ask bindingBudget
	// for the nearest one above with a limit of its own, and reads show that
	// limit (attachInheritedLimits). Rights, requests, auto-approve and terms
	// stay the node's own. Only managers above it switch it on, like any
	// change of a limit.
	InheritsLimit bool `json:"inherits_limit,omitempty"`

	// ── Projects and their allocations (allocation_leaves) ───────────────────

	// ProjectID is, on an allocation, the project it pays for.
	ProjectID string `json:"project_id,omitempty"`
	// EndsAlone marks, on an allocation, that the project was extended without it: it ends at its own date (an allocation runs out only so), and the project's end is read from the others.
	EndsAlone bool `json:"ends_alone,omitempty"`
	// StartWhen is, on a project, when it starts: StartNow (as soon as one allocation is approved, the default) or StartAll (once every allocation asked for is decided).
	StartWhen string `json:"start_when,omitempty" enums:"now,all"`
	// FundingBudgetIDs are, on a project, the budgets of its paying allocations, oldest first, recomputed with Limit: where a project is listed, whose paths OpenStack's description names, whose settings the providers merge (MergeCaps).
	FundingBudgetIDs []string `json:"funding_budget_ids,omitempty"`
	// WaitingKey is, on a node waiting for a decision, the key of the approval.waiting notification sent for it, so the decision can resolve it.
	WaitingKey string `json:"waiting_key,omitempty"`
	// EndingNotified is, on a project, the end date project.ending was sent for.
	EndingNotified string `json:"ending_notified,omitempty"`
	// FollowAutoApproveMax is, on a project, the hook "always the maximum": the service keeps, from every budget whose auto-approve policy has a per-person limit and grants the owner, one allocation holding of each consumption resource (common.AccountingConsumption) the person's limit there, and follows when budgets appear or go and limits change, always as auto-approved (SyncFollowMax). Nothing else of the project is touched. Changing the amounts by hand (a change of an allocation's limit, adding or ending an allocation) takes it off.
	FollowAutoApproveMax bool `json:"follow_auto_approve_max,omitempty"`
	// AutoCreated names, on a project the service created by itself for its owner, what for: AutoCreatedLLM is the personal LLM project (POST /v1/areas/llm/auto-project). A person deleting it declines it, and it is not created again until they undo that.
	AutoCreated string `json:"auto_created,omitempty" enums:"llm"`

	// Allocations is attached to API responses for projects (never persisted): its allocations, live ones first.
	Allocations []Allocation `json:"allocations,omitempty"`
	// Project is attached to API responses for allocations (never persisted): the project it pays for, with its allocations but without history.
	Project *Node `json:"project,omitempty"`

	// Attributes are the node's own free-form facts, set by managers — a cost
	// centre, a project number — and inherited group by group by the nodes
	// below (see Attributes). EffectiveAttributes is what applies.
	Attributes Attributes `json:"attributes,omitempty"`

	// Owner is the single responsible person of a leaf ("user:<email>").
	// Additional participants are granted via AuthorizedUsers. Managers of the
	// parent chain may transfer ownership.
	Owner           string                  `json:"owner,omitempty"`
	AuthorizedUsers []common.AuthorizedUser `json:"authorized_users,omitempty"`

	// TerminationDate is the intended end of life (leaves) or validity end
	// (budgets, formerly EndDate). Informative for now; enforcement is a
	// follow-up task (expiry sweep in the reconciler). nil means no end, which a
	// project may only have where no budget above ends or caps its term.
	TerminationDate *string `json:"termination_date,omitempty"`

	Pending *PendingChanges `json:"pending,omitempty"`
	History []HistoryEntry  `json:"history,omitempty"`
	// HistoryDropped counts the oldest history entries dropped to keep History within common.MaxHistoryEntries (see CapHistory).
	HistoryDropped int      `json:"history_dropped,omitempty"`
	Flags          []string `json:"flags,omitempty"`

	// Revision is how many history entries the node has had, dropped ones included (see CurrentRevision). Every change of a request writes one, so it changes whenever what a manager is deciding on does. Set on every serialisation; the value read in is ignored. A client approving a request sends back the revision it showed (ApproveNodeRequest.ExpectedRevision), and an approval of a request that changed since is refused.
	Revision int `json:"revision"`

	CreatedBy string `json:"created_by,omitempty"`
	CreatedAt string `json:"created_at,omitempty"`

	// ── Where the project runs (leaves, reported by the providers) ─────────────
	//
	// Bindings holds, per provider that carries the project out (today only
	// "openstack"), what that provider reports about it. Written only through
	// ProviderSync; read through Binding, changed through EditBinding.
	Bindings map[string]Binding `json:"bindings,omitempty"`

	// ChildCount is attached to API responses (never persisted): the number of
	// direct children, so a client can tell an empty budget from one whose
	// children have not been fetched yet. Children are loaded lazily, so without
	// this every budget looks expandable.
	ChildCount int `json:"child_count"`
	// ChildBudgetCount and ChildProjectCount split ChildCount by kind: a tree
	// that shows budgets only needs to know whether there are any budgets to
	// expand into, and how many projects to list beside it.
	ChildBudgetCount  int `json:"child_budget_count"`
	ChildProjectCount int `json:"child_project_count"`
	// AncestorIDs is attached to /v1/nodes/my-budgets (never persisted): every
	// node above this one, root-most first, excluding the node itself.
	//
	// It exists because "which of my budgets are the top-most ones" cannot be
	// answered from ParentID alone. A client holding the budgets it manages sees
	// only those — the nodes BETWEEN two of them belong to someone else and are
	// not in the list. Comparing parents therefore mistakes a budget two levels
	// under another managed budget for a root, and it is then drawn twice: once
	// as a root and once in its real place. Observed on staging on 2026-08-25
	// with a budget under an unmanaged "Mannheim" under the managed root.
	AncestorIDs []string `json:"ancestor_ids,omitempty"`
	// Usage is attached to API responses (never persisted): the rollup of active
	// descendant leaves for budgets.
	Usage UsageByStatus `json:"usage,omitempty"`
	// SubtreeInUse is attached to API responses for budgets (never persisted): what the projects below actually consume, summed per resource over the whole subtree from their providers' in_use. Usage says what is handed out, this what of it is used, so a budget that is fully allocated but idle does not read as a shortage. Only resources some project measures appear; a missing key means "not measured", not zero.
	SubtreeInUse common.ProjectQuota `json:"subtree_in_use,omitempty"`
	// ParentName is attached to API responses (never persisted): the display name
	// of ParentID, so a client can name the budget a node is paid from without
	// fetching each parent separately. Empty for roots.
	ParentName string `json:"parent_name,omitempty"`
	// ParentPath is attached to API responses (never persisted): the budgets
	// from below the root down to ParentID, root-most first, so a client can
	// tell two budgets of the same name apart. Empty when the parent is the root.
	ParentPath []PathEntry `json:"parent_path,omitempty"`
	// ViewerRelation is attached to the caller's own project list (never persisted): how the caller comes to see the project — "owner", "admin" (its admin scope names them or a group of theirs) or "member" (only an authorized user, who reads it and works in it but cannot change it). Only the server knows the caller's group tokens, so only it can tell an admin by group from a member by group. Every other response sets it to "member" where it shows a project in a member's view (MembersHidden).
	ViewerRelation string `json:"viewer_relation,omitempty" enums:"owner,admin,member"`
	// MembersHidden is attached to the view a member gets of a project (never persisted): how many entries of AuthorizedUsers are not shown because they are not the caller's own. A member sees only their own entries (the person, or a group they are in); the owner, the project's admins, the managers of a budget paying for it and the root admins see the whole list and no count. Wherever it applies, viewer_relation is "member" and admin_scope and history are left out.
	MembersHidden int `json:"members_hidden,omitempty"`
	// EffectiveAttributes is attached to API responses (never persisted): the
	// attribute groups that apply at this node, its own and inherited, each with
	// the node it comes from. Like Attributes, only for those who look after the
	// node — its managers and those above, on a project its owner and admins.
	EffectiveAttributes map[string]AttributeGroup `json:"effective_attributes,omitempty"`
	// InheritedCaps is attached to API responses (never persisted): what the budgets above this node set of caps (ResolveCaps over its ancestors). On a budget it is what its own caps may only tighten; on a project, what applies to it. An id missing is set by nobody above (for a Grant cap: none).
	InheritedCaps common.Caps `json:"inherited_caps,omitempty"`

	// AvailableResources is attached to API responses (never persisted): the
	// resources that are in scope AT THIS NODE, root-most first as the catalogue
	// orders them.
	//
	// It exists because a catalogue that holds every GPU flavour and every
	// network in the organisation is unreadable at a budget that was granted two
	// of them. A resource is in scope at the root — where the whole catalogue
	// lives and everything is delegated FROM — and below that only where this
	// node's own limit actually carries it.
	//
	// Presentation only. What may be requested is decided server-side by
	// validateKnownResources and validateChildBudgetLimit; hiding a field has
	// never been a permission check.
	AvailableResources []string `json:"available_resources,omitempty"`
}

// CurrentRevision is the number of history entries the node has ever had: what it holds plus what CapHistory dropped. Unchanged by trimming, so it only ever grows.
func (n *Node) CurrentRevision() int { return n.HistoryDropped + len(n.History) }

// MarshalJSON writes the node with its current revision.
func (n Node) MarshalJSON() ([]byte, error) {
	type plain Node
	out := plain(n)
	out.Revision = n.CurrentRevision()
	return json.Marshal(out)
}

// CapHistory drops the oldest history entries beyond common.MaxHistoryEntries and counts them in HistoryDropped. The stores call it on every write, so no path can grow a node's history without bound — a requester amending a request in a loop would otherwise make every read of the node, and every listing that carries it, larger without end.
func CapHistory(n *Node) {
	if over := len(n.History) - common.MaxHistoryEntries; over > 0 {
		n.History = slices.Clone(n.History[over:])
		n.HistoryDropped += over
	}
}

// IsLeaf reports whether the node is a leaf of the tree: an allocation.
func (n *Node) IsLeaf() bool { return n.Kind == KindAllocation }

// IsProject reports whether the node is a project.
func (n *Node) IsProject() bool { return n.Kind == KindProject }

// FundingBudgets are the budgets a node draws from: a project's funding budgets, else its parent.
func (n *Node) FundingBudgets() []string {
	if n.Kind == KindProject {
		return n.FundingBudgetIDs
	}
	if n.ParentID == nil {
		return nil
	}
	return []string{*n.ParentID}
}

// OwnerEmail returns the email part of the owner token ("" when unset).
func (n *Node) OwnerEmail() string {
	const prefix = "user:"
	if len(n.Owner) > len(prefix) && n.Owner[:len(prefix)] == prefix {
		return n.Owner[len(prefix):]
	}
	return ""
}

// MarkArchived moves a released leaf to archived, recording it in the history.
// The reconciler calls it once the OpenStack project is archived; it reports
// false and changes nothing for a leaf in any other status.
func MarkArchived(n *Node) bool {
	if n.Status != StatusReleased {
		return false
	}
	entry := NewHistoryEntry("archived", Actor{Via: ChannelReconciler}, StatusArchived)
	entry.StatusFrom = new(StatusReleased)
	n.Status = StatusArchived
	n.History = append(slices.Clone(n.History), entry)
	return true
}

// IsRetiredStatus reports whether a leaf in this status was given up but may
// still have an OpenStack project.
func IsRetiredStatus(status string) bool { return slices.Contains(RetiredStatuses, status) }

// IsTerminalStatus reports whether a node in this status must not transition further.
func IsTerminalStatus(status string) bool {
	return status == StatusRejected || status == StatusEnded || IsRetiredStatus(status)
}

// NewHistoryEntry creates a HistoryEntry with the current timestamp.
func NewHistoryEntry(event string, actor Actor, statusTo string) HistoryEntry {
	return HistoryEntry{
		Timestamp: time.Now().UTC().Format(time.RFC3339),
		Event:     event,
		Actor:     actor.Email,
		ActedBy:   actor.ActedBy,
		Via:       actor.Channel(),
		StatusTo:  statusTo,
	}
}
