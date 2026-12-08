# Architecture — openstack-management-api

Self-service backend for **delegated OpenStack resource management**. Organizations hand out capacity along a **budget tree**, people request projects funded from those budgets, and a reconciler makes the approved state true in OpenStack (and imports projects it does not know back into the tree).

> **Scope:** `README.md` explains why the service exists, what it does, how to configure, build and deploy it. This file goes one level deeper: the packages, how a request and a reconcile pass flow through them, and the invariants the code relies on. Where the two overlap, the README is the short version.

---

## 1. System context

```
 ┌───────────────────────────┐          ┌───────────────────────────┐
 │ Web UI (self-service-ui)  │          │ MCP client, script, CI    │
 │ generated TS client, npm  │          │ API token (os_mgt_…)      │
 └─────────────┬─────────────┘          └─────────────┬─────────────┘
               │ REST /v1, OIDC bearer                │ /mcp or /v1
               ▼                                      ▼
┌──────────────────────────────────────────────────────────────────────┐
│                  openstack-management-api (:8083)                    │
│                                                                      │
│   webserver ──────────▶ tree.Service ──────────▶ nodestore.Store          │
│   (REST, MCP)           + identity.Service       (memory | Postgres) │
│        │                      │                        ▲             │
│        │ token lookup         │ group tokens           │ ListNodes / │
│        ▼                      ▼                        │ UpsertNode  │
│   token.Service          RoleProvider            reconciler          │
│   (shared golib)         (mock | http)           (supervised loop)   │
└───────────────────────────────┬──────────────────────────┬───────────┘
                                │ REST + bearer            │ Keystone, Nova,
                                ▼                          ▼ Neutron, Cinder, Glance
                  ┌───────────────────────────┐  ┌───────────────────────┐
                  │  role-provider-service    │  │       OpenStack       │
                  └───────────────────────────┘  └───────────────────────┘
```

- **Clients** use the published OpenAPI description. The browser UI depends on the generated TypeScript client as an npm package at build time; the service no longer serves a client at runtime (§10).
- **role-provider-service** answers "which `group:` tokens does this person hold?", lists group members and searches groups and users. A built-in mock replaces it for local work (`ROLE_PROVIDER=mock`, accepted only with `API_MODE=development`); `ROLE_PROVIDER` has no default.
- **OpenStack** is only touched by the reconciler, and only when `RECONCILER_ENABLED=true`. No API request waits on OpenStack; the API only reports whether provisioning is running (`provisioningEnabled` in `/v1/config`).

---

## 2. Domain model: one tree, one node type

The whole domain is a single tree of `model.Node` values ([internal/core/model/model.go](internal/core/model/model.go)):

- **Budgets** (`kind: budget`) are the inner nodes — delegated capacity pools.
- **Allocations** (`kind: allocation`) are the leaves — the part of a project one budget pays for, directly under that budget (`project_id` names the project).
- **Projects** (`kind: project`) are not in the tree (`parent_id` null since allocation_leaves, 25.11.2026): owner, members, admins, status, history, provider bindings. A project is made of one or more allocations; what OpenStack and the AI service get is their sum, cached in the project's `limit` and recomputed by `refreshProject` whenever an allocation changes (§2.6).

Both share one lifecycle, one authorization rule and one capacity mechanism. This replaced an earlier model with separate delegation and project entities, whose double-used fields let allowance members approve each other; that model's code is gone, and its three tables are dropped at startup (§9).

### 2.1 The three rules

Everything else is bookkeeping around these:

1. **Usage rollup.** The usage of a budget is the sum, over every *charged* descendant **leaf**, of what that leaf costs. Budgets in between contribute nothing themselves. Only quantities (`kind: count`) are summed; availabilities never are (§3). Which leaves are charged and what each one costs is the accounting's decision (§4). The rollup is computed live per request (`loadSubtreeUsage`: one BFS over the budget subtree, one batched query for its leaves, then each leaf's cost is attributed up its chain) and attached to responses as `usage: {status → {limit, node_ids}}`. It is never persisted.
2. **Management authority walks the parent chain.** A caller manages a node if a token of theirs is in the `admin_scope` of that node **or any ancestor** (`managesNode`). *Deciding* on a node — approve, reject, transfer ownership, raise its limit, move it away — requires authority over the parent chain **excluding the node itself** (`managesParentChain`), so nobody approves their own request for more. Root admins are simply the `admin_scope` of the `root` node; there is deliberately no separate root bypass in the tree service.
3. **Requesting.** Creating a child under a budget requires a token in its `eligible_requesters` (or managing it); a requester's child starts `pending`. If the budget carries `auto_approve` and the request is a project, every ancestor must have capacity and — when the policy has a `per_requester_limit` — the owner's cumulative charged usage directly under that budget plus the request must fit it; then the project is approved on the spot, recorded with actor `system:auto-approval`. A pool grants a sub-budget request the same way whenever the edge rule allows it, without checking capacity — a budget limit is a cap, not a reservation, and the projects below it are held to every ancestor when they are granted; a request for nothing at all (every value 0) waits for a manager, project or sub-budget. A budget whose policy has a `per_requester_limit` takes no sub-budget requests: creating or editing one so that it would is refused (`allow_sub_budget_requests` must be `false`), since a sub-budget has no owner whose share it could count against; its managers still create sub-budgets directly. A policy without `per_requester_limit` is a *pool*: the budget's own capacity is the only bound (`autoApprovable`). With `allow_requests_beyond_auto_approve: false` the policy is a hard limit for requesters: a project or change it does not cover is refused (403) instead of waiting for a manager; managers of the parent chain are not bound by it.

Capacity is enforced on every path that makes consumption active (manager creation, auto-approval, approval, reparenting, promotion): for each ancestor A, `usage(A) + Δ ≤ A.limit`, where `-1` means unlimited. For budgets the edge rule is structural instead: a child budget's limit may not exceed its direct parent's for any resource, and may not be unlimited under a limited parent (`validateChildBudgetLimit`). It is checked on every budget edge that is written — create, approve, direct limit edit, reparent — so it holds inductively. Lowering a budget below its current charged usage is refused.

All capacity check-then-write sections serialize on one process-level mutex (`approvalMu`). That is correct for the single replica the Helm chart runs; several replicas would need row locking in the database instead. Validation that talks to the role provider (group tokens in `authorized_users`) runs *before* the lock is taken.

### 2.2 Node lifecycle

```
             ┌──────────┐  approve   ┌──────────┐  release  ┌──────────┐  project gone   leaf
 request ───▶│ pending  ├───────────▶│ approved ├──────────▶│ released ├───────────────▶ removed
             └────┬─────┘            └───┬──▲───┘  (leaves) └──────────┘  (reconciler)
                  │ reject               │  │
                  ▼                      │  │ approve (apply) /
             ┌──────────┐   request-     │  │ reject (discard change)
             │ rejected │   change       ▼  │
             └──────────┘ (terminal) ┌──────┴────────┐
                                     │ change_pending│
                                     └───────────────┘
 created by a manager of the parent chain, or auto-approved ──▶ approved (no pending step)
 reconciler import ──▶ imported ── promote ──▶ (reconciler tags the project) ──▶ pending
```

Key decisions:

- **No `change_rejected` status.** Rejecting a change discards the proposed `pending` changes and returns the node to `approved`; the previously approved state stays valid. (The history event is still called `change_rejected`.)
- **A pending request is amended in place.** `request-change` on a `pending` node rewrites the request itself (limit, termination date, members, reason) instead of stacking a proposal on it — that is how a manager trims an oversized request rather than rejecting it.
- **Approve may modify.** An approver can pass `modified_limit` to grant something other than what was asked; the history records both values.
- **Budget requests are native.** Eligible requesters may request sub-budgets unless the budget sets `allow_sub_budget_requests: false`; managers are not restricted by that flag.
- **Release is for approved leaves only**, by the owner, the project's admins or a manager of the parent chain. Budgets are deleted instead. `rejected` and `released` are terminal statuses; a released leaf's *record* is removed by the reconciler once its OpenStack project is gone (§8.4).
- `imported` leaves are read-only until promoted.

### 2.3 Roles and fields on a node

| Field | Who | Grants |
|---|---|---|
| `admin_scope` | managers (tokens) | on a budget: approve/reject children, edit the budget's policy, create children directly; inherited downward. Required on every budget created through the API. On a project (optional): the *project admins*, who administer it with the owner — see below |
| `eligible_requesters` | consumers (tokens) | may request child nodes here, and read the budget — nothing else |
| `owner` | exactly one `user:` token (leaves) | the responsible person; "my projects" scope; receives the Keystone role `member` in the project |
| `authorized_users` | list of `user:`/`group:` token + OpenStack role | additional members of the OpenStack project; role is `member` or `reader` |

The strict separation of `admin_scope` (manage) and `eligible_requesters` (consume) is the fix for the old model's worst bug. **Delegation** is not a separate concept: delegating capacity means creating a sub-budget with someone else's token in its `admin_scope`.

**Owner** is single by design; it is set from the requester's email on creation, and managers of the parent chain can `transfer-owner`. It matters for the per-requester auto-approve cap (counted per owner token, not per group) and for the "mine" view.

**Project admins** share a project without sharing its ownership. A project's `admin_scope` names users or groups who may do what the owner does — rename it, request changes, edit the admin list and release it — and who find it under "mine" (through a group too). Two things stay out of their reach: approving the project's requests, since approval checks the chain *above* the project (`managesParentChain`), and handing the project to someone else. They get no OpenStack role from it; access to the project itself is `authorized_users`. Both the name and the admin list are direct edits, because neither costs anything.

**Members do not see each other.** A project's members (`authorized_users`) may read it, but only those who answer for it see who else works in it: its owner, its admins, the managers of a budget paying for it (or asked to, through any allocation) and the root admins. Everyone else gets the member's view (`redactForMember`, decided by `seesProjectInFull`): of `authorized_users` only their own entries (the person, or a group they are in, named as the group), `members_hidden` counting the others, `viewer_relation: member`; no `admin_scope`, no `history` (the revision stays), no `created_by`, no OpenStack group assignments or sync errors, and of each allocation only budget, limit, end and status. The owner stays as the contact. It is applied in `attachParentNames`, which every response carrying a project or an allocation passes through — reads, listings, the result of a change and the MCP tools alike — so a new endpoint cannot forget it. Notifications name no members and go to owner, admins and managers only.

**Authorized users are validated because they have consequences in OpenStack**: the reconciler creates a Keystone group per group token and an account per member. So a `user:` token must be a valid email address, a `group:` token must exist according to the role provider (checked fail-closed) — for a relation token such as `group:wwi23seb#dozent` the group and the relation both (§6.2), the role must be one of `common.OpenstackRoles`, and the list is capped (`API_MAX_AUTHORIZED_USERS`, default 32 — a course belongs in as one group token). That cap is for projects that involve OpenStack (`involvesOpenStack`: an OpenStack binding, or an OpenStack resource in the limit, an allocation, a waiting change or the change requested — the reconciler's own view, so a resource without a provider counts too). A project without anything in OpenStack (workspaces, LLM) costs no Keystone work per member and has its own cap (`API_MAX_AUTHORIZED_USERS_OTHER`, default 200). A change request or an allocation that brings OpenStack into a project with more members than the OpenStack cap is refused; the error names the cap that applies. `admin` is not offered: OpenStack's default policy treats `admin` as cloud-wide, not project-local.

### 2.4 Editing

Two kinds of change exist, and they are authorized differently ([op_lifecycle.go](internal/core/tree/op_lifecycle.go)):

- **Direct edits** (`PUT /v1/nodes/{id}`, `UpdateNode`) take effect immediately. On a budget, policy fields (name, `admin_scope`, `eligible_requesters`, `auto_approve`, `allow_sub_budget_requests`, `allow_requests_beyond_auto_approve`, `auto_approve_extensions`, `max_project_term_days`) need a manager of the node or above; the limit and termination date need a manager of the *parent* chain, because nobody raises their own budget. A project leaf accepts two direct edits — a rename and its admin list, by its owner, its admins or a manager — because neither is an allocation. The root's `admin_scope` cannot be edited through the API (it is owned by configuration, §2.5).
- **Change requests** (`POST /v1/nodes/{id}/request-change`, `RequestChange`) are how everything else about a leaf changes, and how a budget's managers ask their parent for more. On an approved node the proposal is stored in `pending` and the node moves to `change_pending`; the approved limit stays in force (and is what the reconciler applies) until a manager of the parent chain approves. On a project leaf some changes need nobody (`leafChangeDecision`): giving resources back, an earlier end and member changes always take effect at once; growth does when the budget's `auto_approve` would grant the difference, and a later end when the budget has `auto_approve`, has not set `auto_approve_extensions: false`, and the date stays within the budget's own. With `auto_approve_extensions: false` an extension waits for a manager, even under `allow_requests_beyond_auto_approve: false`: the hard limit refuses resources beyond the policy, not a question the budget wants asked. Every part of a proposal has to qualify — otherwise the whole of it waits, so a manager never decides on half a change. A change by someone who manages a budget above the project (`managesInChain` on the chain above, the right `ApproveNode` asks for) takes effect at once as well, recorded as their approval: it runs the capacity checks of an approval and is refused with the budget that is short instead of being filed, so nobody files a request only to approve it themselves; a project creation by such a manager is direct for the same reason. A change that takes effect at once replaces a proposal still waiting on the project, as a new proposal would; a request not decided yet (`pending`) is still amended, its approval stays a decision of its own.

### 2.5 Bootstrap nodes

`Service.Bootstrap` runs on every startup: it seeds mock data into an empty store if asked to (`DB_ADD_MOCK_DATA`), then ensures two structural nodes.

- **`root`** — the single parentless budget. On creation its limit is unlimited for every quantity and granted for every availability. Its `admin_scope` is **synchronized from `ROOT_ADMIN_TOKENS` on every start** — configuration is the source of truth. On every start the root also **adopts resources new to the catalogue** (`adoptNewCatalogueResources`), of every provider: quantities unlimited, availabilities granted. A resource the root does not hold could never be delegated, because every edge is bounded by its parent. Adoption only adds missing keys; an operator's deliberate cap on the root is left alone. Both the admin-scope sync and the adoption go through `UpdateNode` on the root as stored (`syncRoot`), not a write-back of the copy read at the start, so a root edit made meanwhile by the old pod of a rolling update survives; nothing is written when nothing is missing. GPU classes the AI service adds while the service runs are adopted the same way (`AdoptNewResources`).
- **`unassigned`** — the collection point for reconciler imports, directly under root, with an all-zero limit, so nothing can be approved under it; imported leaves must be promoted into a real budget. It has no admin scope of its own; root admins manage it through the ancestor rule. Neither structural node can be moved or deleted, and nothing can be moved into `unassigned`.

### 2.6 Stored and derived node data

Stored with the node (one JSON document per node):

- `pending` — proposed limit, termination date or members while `change_pending`.
- `history` — every lifecycle event (`created`, `approved`, `amended`, `change_requested`, `change_rejected`, `released`, `reparented`, `owner_transferred`, `promote_requested`, `updated`, …) with timestamp, actor, status from/to and the relevant before/after values.
- `flags` — orthogonal markers; currently only `promote_on_reconcile`.
- `termination_date` — intended end of life. Nothing outlives the budget it draws from: a node's end lies no later than the earliest end in its parent chain. A request without one under a budget that ends gets the budget's end, a later one is refused, and a manager cannot remove the end there. When a budget ends earlier — edited, approved as a proposal, or a node moved under an earlier-ending budget — every node below that ends later or never is cut to the new end, waiting requests and proposals included, with an `end_shortened` history entry naming the budget. Extending a budget extends nothing below it. An approval grants no longer than the chain allows, which catches requests older than the rule. A project without any end is possible only where no budget above ends or caps the term.
- `inherits_limit` (budgets) — a budget for structure only: no limit of its own, it passes on the one of the budget above. Its stored `Limit` stays empty; there is no copy to keep in step. Every check that compares against a budget's limit asks `bindingBudget` (or `bindingInChain` on a loaded chain) for the nearest budget above with a limit of its own — the parent-child rule, availabilities of projects and allocations — and `checkCapacity` skips such budgets in the chain, since the one whose limit applies is in it too. Reads show the limit that applies (`attachInheritedLimits` in `attachUsage`), so the API, the bars and the resources a request may name see it; nothing written goes through there. A move, a change above or new catalogue resources at the root therefore need nothing extra. A check that forgets the case reads an empty limit and refuses rather than allows. Budget limits are caps, not reservations, and every project is checked against every budget above it, so such a budget shares the parent's capacity with its siblings rather than taking a slice of it. Switching it on is a change of the limit and needs a manager of the parent chain, as does creating one; a requester cannot ask for it. An inherited limit cannot be set or changed by request; switched off, the budget takes the limit that applied as its own unless given another. Withdrawing an availability above is held up only by what the projects below really hold.
- `max_project_term_days` (budgets) — how far ahead a project below may end: at most that many days from the day it is requested, extended or approved (to the end of that day in Europe/Berlin, `model.EndDay`), and never past a budget's end (`projectBound`). It is a rule for the projects, not an end of the budget: a budget for students may run for years while each project in it runs for six months at a time and is extended from there. The shortest cap along the chain applies; a sub-budget inherits it when created without one, may tighten it and may neither loosen nor drop it. A request without an end gets the latest allowed, a later one is refused, managers included. Setting or lowering the cap is carried down (`shortenSubtreeTerms`): sub-budgets with a longer cap take the new one (`term_shortened`), and every live project below that ends later than the cap allows from today, or never, is cut to it (`end_shortened`), waiting proposals included. Moving a node under such a budget does the same. Raising the cap extends nothing. **Published, not enforced**: the reconciler writes it as a tag on the OpenStack project (§8.3), but nothing stops a project past its date.
- Allocations (§2.6 in short, allocation_leaves, decided and revised 25.11.2026): a project is made of allocations, each a leaf directly under the one budget that pays for it and subject to that budget's rules alone — auto-approve, a person's share (counted per budget, by the owner copied onto the allocation), the term, its managers, requests and approvals. The project's `limit` is the sum of the allocations that pay (`approved`, `change_pending`; for a released project those that paid), an availability holds when one allocation grants it (and comes from one allocation only). **End:** the project ends at the earliest end of its paying allocations and every allocation runs until then; an allocation added later must be granted until that end by its budget, else it is refused (`coverProjectEnd`), nothing is shortened silently. A new end of the project (`request-change` on the project) is asked of every paying budget and holds once all agree; one that does not can be left behind (`release` with `at_end`: the allocation is `ends_alone`, ends at its own date by the hourly sweep, and the project's end is read from the others). An earlier end of one allocation — set by its budget's managers, or carried down from its budget's end or term — makes it `ends_alone` the same way: the project runs on smaller until its own end; only the project's last paying allocation moves the project's end. LLM token amounts (`llm-mtokens`) are real tokens at the AI service's reference price (0.5 per million, aiaas-management-api `LLM_DOLLARS_PER_MTOKENS`); the amounts stored at the former 0.1 were converted once (× 0.2, `RepriceLLMTokens`, recorded in `node_migrations`), so the money behind every budget stayed. There is no expired state. **No home allocation:** `funding_budget_ids` lists the paying budgets, oldest first; a project shows under each of them; OpenStack's description names every budget path (joined by ` + `); attributes (cost centre) are per allocation, set by the managers of its budget and inherited from it; what the project measurably uses beyond its limit, the storage of an archived project and the usage history (`project_usage_daily`, one row per allocation and day, key `(day, node_id, allocation_id)`) are split among the paying allocations in proportion to each one's part of the project's limit, per resource (`usage.Share`, `splitByShare`); settings a provider can hold only once per project (release times, batch jobs per person and hours, local storage) are merged over the paying budgets' chains by `model.MergeCaps`, the most generous value (`CapMerge`, decided: loosest; a Grant cap where any grants it). Rights: the owner and the project's admins manage the whole project; a budget's managers see the project in their table (`children` lists allocations with their `project`), change, approve, reject or withdraw their own allocation only — reducing or ending one is for the managers of its budget and above and the project's holders, never for a co-funder. Whoever manages every paying budget acts on the project as a whole (transfer, release). A new project names its allocations (`allocations`), or one budget (`parent_id` with `limit`), or nothing and is split automatically (`POST /v1/nodes/split`, `planSplit`: first what each budget grants without a decision, the most specific budget first, then the rest as a request; budgets that cannot grant the end asked for are left out). `start_when`: `now` starts with the first approved allocation, and in a split a budget grants what its policy allows at once with the rest waiting as a change; `all` is all or nothing — no partial grants, and one refused part refuses the whole request (`refuseWhole`). A manager grants an allocation of their own accord with `kind: allocation` and a reason. A budget with live allocations below cannot be deleted (409). The former model is migrated at startup in one checked transaction (`migrateAllocationLeaves`, trial run with `MIGRATE_DRY_RUN=true`); data of the first form of this model (home allocation, expiry marks, attributes on projects) is revised in the same step (`ReviseAllocationLeaves`) without ending or shrinking anything.
- Former `allocations` (projects, before 25.11.2026) — what a project drew from budgets ABOVE its own, on top of its own `limit`: one entry per budget with the amounts, a reason, who granted it and when. It is how a single student project gets a GPU, a network or more cores than its own budget gives, without handing the same to that budget and everyone in it. `limit` stays the project's own share and is what every existing rule — requests, auto-approve, a person's share, the lifetime — applies to; OpenStack gets `EffectiveLimit()`, the own share plus all allocations. Each allocation is charged to its budget and the budgets above that one, never to the ones in between (§4), so every budget still carries only what it holds and the edge rule of §2.1 is untouched — budgets never have allocations. Rules (`SetAllocation`, `PUT /v1/nodes/{id}/allocations`): the budget must lie above the project's own, not be it; granting or raising needs a manager of that budget or above, a reason and room in that budget's chain; lowering or removing may also come from the project's owner and admins, but not from the managers in between, who would veto what they never held. An availability comes from exactly one place — the own limit or one allocation — so withdrawing it has one answer: a budget's withdrawal is blocked by the projects holding it through their own limit or through an allocation from that budget's subtree, not by one that has it from further up. A move that would leave an allocation's budget no longer above the project is refused until the allocation is removed. Budgets report what they allocated as `allocated_out` (projects, amounts), and `children?allocated=true` lists those projects however deep they lie. History events `allocation_set` / `allocation_removed` carry `allocation_from`.
- Where a leaf runs, reported by the executing system through `ProviderSync` (today the OpenStack reconciler): `external_id` (the OpenStack project ID), `external_name` (imports), `in_use` (measured usage; a missing key means *not measured*, not zero), `overcommitted`, `servers` and `server_limit`, `grant_use` (how many servers or devices use each availability), `external_group_assignments` (group role assignments on an imported project that map to no token here; preserved verbatim). Until 0.8.42 these were stored as `os_project_id`, `os_in_use` and so on; `renameNodeFields` moves stored nodes to the new keys once at startup, and the usage table's column `os_project_id` becomes `external_id` the same way.

**History carries a channel.** `model.Actor` is `{Email, ActedBy, Via}` — a struct rather than two string parameters so the two cannot be swapped silently. REST handlers pass `model.UIActor(email)`; the MCP endpoint passes `Via: "mcp"`. `newHistoryEntry` writes `via: "ui"` for an unset channel rather than leaving it empty, because an absent `via` already means "written before the field existed". The recorded email is the *effective* identity, so a change made on someone's behalf is attributed to that person, with the admin in `acted_by` (§6.3).

Attached to responses and never persisted (`attachUsage` and friends): `usage` (budgets), `child_count` (so a client can tell an empty budget from an unloaded one), `parent_name` (one batched query instead of one per node), `available_resources` (§3) and, on `/v1/nodes/my-budgets` only, `ancestor_ids` — root-most first, loaded one tree level per query — so a client can tell which of the budgets it manages are top-most even when the budgets in between belong to someone else.

---

## 3. Resource catalogue

A node's limit is a `map[resource id]int`. What the ids mean is the **resource catalogue**. The deployment configures it as a list of `osclient.ManagedResource` entries ([resources.go](internal/provider/openstack/client/resources.go)): the display definition (name, unit, min/max/default, group heading, `show_on_ui`) together with its OpenStack mapping, so adding a resource is a catalogue entry, not a code change. The tree only ever sees the first half, `common.Resource` ([projects.go](internal/common/projects.go), made by `ManagedResource.Core`): no quota field, no grant target — instead `accounts` says what the resource is in the usage books and the charge of an archived project (cores, RAM with its factor to GB, storage), derived from the quota field it maps to. Validation is split the same way: `common.ValidateResources` (ids, kinds) and `osclient.ValidateManagedResources` (grants and quota mappings).

**Kinds** decide the arithmetic (besides these two, `window` is an amount per time window that sums like a count, and `rate` is described below):

- `count` (the default when `kind` is empty) — a quantity: cores, RAM, storage. Summed across siblings, capped by the parent, charged against budgets. Mapped to OpenStack through `os_quota_field`, optional `os_multiplier` (RAM is stored in GB, Nova wants MB), `os_linked_field` (`instances` mirrors `cores`) and `os_overcommit_check` (measure in-use for this resource). `static: true` marks infrastructure quotas (networks, ports, volumes, …) applied once at project creation from `default`.
- `bool` — an *availability*: a network, an image, a GPU flavour. Held as 0 or 1 and **never summed**: three projects with a network are not three networks. A parent grants it to children rather than dividing it. An availability requires a `grant {type, target}` naming what it means in OpenStack by ID — `network` (Neutron RBAC `access_as_shared`), `image` (Glance image member, accepted on the project's behalf) or `flavor` (Nova flavour access). The operator prepares the target: Glance takes members only on an image with visibility `shared` and only from its owner, so the image belongs to the scope parent project, to which the reconciler's project-scoped client is signed in; and Nova keeps an access list only for a flavour that is not public; the reconciler does not change either. IDs, not names, because names are neither unique nor stable there.
- `rate` — a cap per project, only for providers other than OpenStack (the AI service's `llm-rpm` and `llm-tpm`, decided 03.12.2026). **Never summed across projects**: ten projects with 60 requests per minute do not use up a budget of 600, so a budget holding 60 lets every project under it have up to 60. A budget's value bounds each allocation under it (checked in `checkCapacity`), a child budget's value is held to its parent's like any limit, lowering a budget's value below what a node under it has is refused (`checkRateLowering`), and a person's auto-approve limit holds per project (`autoApprovable`, `autoGrantable`). The allocations of one project still add up (`SumAllocations`). Rates are in neither `countIDs` nor the usage books; they have their own `rateIDs`. Before, the rates were counts, and a site budget of 60 requests per minute was used up by its first project.

**Accounting** (`accounting`, decided 08.12.2026: a property of the resource in the catalogue, never a setting of a budget, so there are no mixed forms) says what a limit bounds:

- `allocation` (the default, every resource before the field existed) — what is handed out: the allocations below a budget have to fit into it together (`checkCapacity`), a budget cannot be lowered below what is granted (`checkBudgetLimit`), the split offers what is free (`capacityRoom`).
- `consumption` (`llm-mtokens`; `aiaas.WithAccounting` sets it where the catalogue names none) — what is consumed in the window, only for `kind: window` resources whose consumption the provider measures (`aiaas.Measures`, checked at startup). Grants are ceilings, not reservations: an allocation is held to the limit of every budget above it as an amount, like a rate (`consumptionBeyond` in `checkCapacity`; lowering it is always allowed), and to a person's limit of an auto-approve policy, which still sums over the person's projects; a budget's limit may always be lowered; the room of a split is the least limit of the chain. Usage still sums the grants, for showing them. What a project consumed is its provider's `in_use`; a budget's consumption is `rollUpInUse`, split by share among a project's paying allocations. `Service.BlockedConsumption` names the projects with an allocation holding the resource below a budget (on any level, inheriting ones left out) whose consumption reached its limit; the AI service's sync then sends such a project what it consumed as its amount (`aiaas.BlockConsumption`: never more than the limit and never 0, which the AI service reads as a project without tokens, at least 1 million), and the full grant again once the consumption falls below the limit in a new window. The whole project stops, not only the exhausted budget's part: its share of the consumption follows its part of the limit, so the project consuming on would consume from it too. `allocationIDs` and `consumptionIDs` split `countIDs`; a check that forgets the split reads a consumption resource as an allocation, which is stricter, never looser. Existing data needs nothing: a budget that was full on paper is no longer full.

The service keeps the ids of the `count` resources in a separate `countIDs` slice, and every sum, capacity check and rollup iterates that slice — the name at the call site is what keeps an availability out of arithmetic.

**Invariants for availabilities** ([rule_limits.go](internal/core/tree/rule_limits.go)):

- Only 0 or 1 is accepted. `-1` is refused by name: the edge rule reads `-1` as "no cap", so on an availability it would act as a wildcard for every descendant.
- On budget edges, a child cannot hold an availability its parent does not (`validateChildBudgetLimit` covers all resources).
- A project cannot hold an availability its budget does not (`validateLeafAvailabilities`), checked when it is created, when a change is requested, when it is approved and when an active project moves. The capacity and per-requester checks count quantities only, so without this rule a requester could name any availability — and an auto-approve budget would grant it. The root holds the whole catalogue.
- An availability cannot be **withdrawn** from a budget while any node below it still holds it (`checkAvailabilityWithdrawal`). The edge rule runs when a child is written and cannot see this direction; refusing instead of cascading keeps a silent revocation across a whole subtree from happening.

**Where the catalogue comes from** (`loadResourceCatalogue` in [config.go](internal/config.go)): `RESOURCE_DEFINITIONS` holds a JSON array that **replaces** the built-in set rather than extending it; without it the built-in set applies (cores, RAM, storage, GPUs, plus static network/storage quotas whose defaults come from `RECONCILER_DEFAULT_*`). Either way the catalogue is validated at startup by `ValidateManagedProjects`, and any error stops the process: empty or duplicate ids, unknown kinds, a `bool` without a valid grant, a grant on a quantity, a quota field on an availability, or a half-written mapping (multiplier, linked field or overcommit check without a quota field). The alternative — skipping a bad entry — would produce a resource that is requestable in the portal and governs nothing.

**Availabilities at runtime** ([internal/provider/openstack/catalog](internal/provider/openstack/catalog)) — part of the OpenStack side, since an availability *is* an OpenStack object offered by ID. Availabilities live in the table `catalog_availabilities`; the configured ones seed it once, while it is empty, and later configured ones are logged and ignored, so one removed in the portal does not come back with a restart. `catalog.Catalog` is the configured quantities plus the stored availabilities as an atomic snapshot; the tree and `/v1/config` read it per call as `common.ResourceCatalog` (core view), the reconciler as `osclient.ManagedCatalog` (with the OpenStack side); the quantities never change at runtime. An entry is `active`, `withdrawn` or `removed`. *Withdraw* (`POST /v1/admin/catalog/{id}/withdraw`) sets the state first, so nothing can be granted meanwhile, then writes 0 into every stored map — own limit, allocations (dropped when they held nothing else), pending changes, per-requester caps — the root included (`tree.WithdrawAvailability`, under `approvalMu`). It is the one deliberate cascade, past `checkAvailabilityWithdrawal`: the resource itself goes, and the root admin confirmed the list of holders first. A withdrawn resource stays known — the zeros validate and the reconciler revokes it everywhere — but is not offered, not adopted by the root, and any value but 0 is refused (`validateKnownResources`). *Restore* makes it active again with only the root holding it. *Remove* (`DELETE`) needs a withdrawn entry, no holder, and no managed project OpenStack still grants it to (`GrantedProjects`; grants on other projects are shown, not blocking, since the reconciler never made them); it deletes the key from every node (`ForgetResource`), so the id can be added again from a clean start. *Add* checks the target first (`CheckGrantTarget`: exists, flavour private, image shared and owned by the scope parent) and gives it to the root. The grant of an entry cannot be edited — moving an id to another target would move every existing grant with it.

**What clients see.** `/v1/config` returns only entries with `show_on_ui`, and only through an explicit display type (`webserver.uiResource`: id, name, default, min, max, unit, message, kind, group, grant type). It is built from `common.Resource`, which carries no grant target and no quota mapping, and a new field there reaches the browser only when someone adds it to `uiResource` too. Every node in a response carries `available_resources`: the root lists the whole catalogue (it is where everything is delegated from); every other node lists what its own limit carries — a quantity above zero, an unlimited quantity, or a granted availability — in catalogue order. This is presentation only; what may be requested is decided by validation, not by what is shown.

---

## 4. Accounting

What a budget is billed for is decided in one place, `tree.Accounting`, with switches that only ever make the books stricter when on:

- **`API_CHARGE_OS_IN_USE`** — a leaf costs `max(limit, measured OpenStack usage)` per resource (`chargedQuota`). OpenStack accepts a quota reduction below current usage and keeps the servers running, so without this a project filled and then shrunk would free budget on paper while occupying the hardware. The maximum is taken **per leaf, before summing** (max does not distribute over addition); a resource missing from `in_use` means "not measured" and leaves the limit untouched; an unlimited limit stays unlimited. Only resources with `os_overcommit_check` are measured (cores, RAM and storage in the built-in set).
- **`API_CHARGE_RELEASED`** — a released leaf stays charged. Releasing only hands the deletion to OpenStack (§8.4), so until the project is actually gone the capacity is still occupied; not charging it would let the same hardware be booked twice. It ends by itself: once the project is archived the next switch decides, and the reconciler removes the record once the project has disappeared from its scope. Only a leaf with an OpenStack project is charged: one with nothing but Lab/AI resources holds nothing once released and is never archived. Default on.
- **`API_CHARGE_ARCHIVED`** — an archived leaf costs the volume storage it still holds (`archivedQuota`: the measured gigabytes, or its own limit where nothing was measured), charged to its own budget only; its servers are shelved and its quotas frozen, so nothing else is held, and its allocations are free again. Default off: archiving frees the budget entirely. The usage history (§8.4a) records the storage either way.

What one allocation costs is `leafCost`: its limit, charged from its own budget upwards (`buildRolledUpUsage`), plus its share of what its project measurably uses beyond its limit; of an archived project its share of the storage still held. Shares are per resource, in proportion to each paying allocation's part of the project's limit.

`chargedStatuses()` is the single answer to "which leaf states count" — `approved` and `change_pending`, plus `released` and `archived` when their switches are on. The rollup, the per-requester auto-approve cap, the capacity checks and reparenting all use it, so a leaf cannot be billed in one view and move for free in another. The switches exist so a bad measurement (for instance a reconciler bug reporting inflated usage) can be turned off without a release.

---

## 5. Package layout

```
cmd/main.go                  → app.RunApplication
internal/
  app.go, config.go          package app: env configuration, wiring of stores, role
                             provider, identity, reconciler and router — nothing else
  common/                    shared primitives: ProjectQuota (-1 = unlimited),
                             TokenList/TokenSet, AuthorizedUser, sentinel errors,
                             Resource (the tree's view of the catalogue) + its validation
  core/                      the budget tree, without knowledge of any executing system
    roles/                   roles.Provider: the interface the tree asks about people and
                             groups, and the group token notation (group:x#relation)
    model/                   the node and what it carries: Node, statuses, kinds,
                             auto-approve, allocations, attributes, history, purge progress
    nodestore/               how nodes are kept: the Store interface, memory and Postgres,
                             their migrations, NotifyOnWrite
    tree/                    what may be done with nodes — tree.Service, by file prefix:
                             service_* (type, bootstrap), op_* (queries, lifecycle,
                             retirement, moves, allocations, attributes, external groups,
                             catalogue, children, request types), rule_* (authorization,
                             limits, auto-approve, terms, members), calc_* (rollup and
                             accounting, response decoration), sync_* (ProviderSync: what
                             an executing system may write)
    usage/                   per-day usage books and reports; rows from what the executing
                             system reports per day
  identity/                  who a caller is and acts as: OIDC/API-token middleware, token
                             lookup, acting on behalf (X-Act-As), principal search
  webserver/                 Gin router: /v1 node, token, act-as, principal-search,
                             catalogue and reconciler-admin handlers, /mcp, static
  roleprovider/              roles.Provider over HTTP, on the Go client module
                             github.com/pfisterer/role-provider-service/client
  provider/openstack/        carries the tree out in OpenStack
    catalog/                 availabilities at runtime (§3)
    reconciler/              two-way sync (§8), one file per concern; Supervisor (retries
                             the connection in the background, §8.1); usage source
    client/                  Config + NewFromConfig, ManagedResource and the built-in
                             catalogue, gophercloud client: projects, quotas, users,
                             members, groups, federated users, grants, the project-scoped
                             second client
  dev/                       development only: seed (five identities, a small university
                             tree), mock role provider, dummy auth
  generated_docs/            swagger.json + VERSION, embedded via go:embed (make bundle)
  helper/                    embedded landing page
```

Code shared with the sibling services lives in `github.com/pfisterer/cloud-self-service-golib`: `authn` (claims, `Claims.Identity()`, bearer parsing), `ginweb` (CORS, cache headers, the read-only flag), `envconf`, `logging`, `redact` (secrets in the logged configuration), `token` / `tokengorm` (API tokens) and `mcpserve` (MCP transport and tool gating).

Layering: `webserver → tree.Service → nodestore.Store`, with `identity.Service` beside it for who the caller is (the webserver holds both; the tree is handed the effective tokens). Handlers never touch the store; all authorization lives in the service. The reconciler is the one other writer, and it does not get the store either: it goes through `tree.ProviderSync` (interface `reconciler.TreeSync`), named operations for what it may report — the project it created, what it measured, archiving, purge progress, removing a retired leaf or a stale import, adding, refreshing and promoting imports. Each applies to the node as it is *now* (`UpdateNode`, in PostgreSQL under a row lock) or deletes only if the node is still what the pass assumed (`DeleteNodeIf`, e.g. still `imported`): a pass loads its nodes once and then spends seconds per leaf in OpenStack, and writing the early copy back would undo a change request, an approval or a release made during the pass. The rules for how a report lands on a node live in `core/tree`, next to the model; the reconciler only decides what it observed. Nothing under `core/` imports the OpenStack client.

---

## 6. Authentication and identity

### 6.1 Authentication

Every `/v1` and `/mcp` request passes the configured auth middleware ([middleware.go](internal/identity/middleware.go)):

- **OIDC bearer tokens** are verified against `OIDC_ISSUER_URL` with `OIDC_CLIENT_ID` as audience. `OIDC_ISSUER_URL`, `OIDC_CLIENT_ID` and `OPENSTACK_AUTH_URL` are validated at startup even in setups that do not use them.
- **The identity provider is not a startup dependency.** With `OIDC_JWKS_URL` set, the verifier is built from configured values and fetches keys when the first token arrives (`oidcauth` in cloud-self-service-golib); without it, the key set is discovered from the issuer and the provider has to answer right then. The difference is not academic: on 2026-09-25 a Keycloak outage during a power cut left every restarting pod in CrashLoopBackOff, so the platform stayed down long after its own cluster was healthy. A token that cannot be judged because the provider is away is answered **503**, not 401 — a 401 would send the browser into a login loop against a provider that cannot answer — and the public `/config.json` reports `auth.sign_in_available: false` for as long as the last key fetch failed — public, because an authenticated endpoint fails exactly when this matters.
- **API tokens** are recognised by their `os_mgt_` prefix and looked up through the shared `token.Service` (only a SHA-256 hash of the secret is stored). The token's subject becomes the email claim; its read-only flag is recorded on the request.
- **Dummy auth** (`API_DUMMY_AUTH=true`, refused at startup unless `API_MODE=development`) signs every request in as one fixed person, `API_DEV_AUTH_USER` (the seed's root admin when unset), with that person's tokens from the development seed ([internal/dev](internal/dev)). There is no header naming the caller: other people are reached by acting on their behalf (§6.3), so development runs the same path as production.

For OIDC and API tokens the caller's tokens come from `RoleProvider.GetUserTokens`, **fresh on every request**. Authorization never compares emails, only **tokens**: `user:<email>` and `group:<name>`. A caller's identity is a `TokenList`, and every scope field on a node is a `TokenList`. The caller's email is `Claims.Identity()` (email, then preferred_username, then sub).

### 6.2 Role providers

`roles.Provider` ([internal/core/roles](internal/core/roles)) has five methods: `GetUserTokens`, `SearchGroups`, `SearchUsers` (by address only, never by name), `GetGroupUsers` and `ListRelations`. Two implementations:

- **`mock`** ([internal/dev](internal/dev)) — derived from the seed identities; no external dependency. Logged as a warning because it hands out fake group memberships.
- **`http`** — calls role-provider-service with a bearer token (`ROLE_PROVIDER_URL`, `ROLE_PROVIDER_API_TOKEN`) through that service's Go client module `github.com/pfisterer/role-provider-service/client` (§10). If the token lookup fails, the caller gets only their own `user:` token — they lose group rights for that request rather than the request failing. Search errors are returned as errors: principal search then degrades to what it could still find, while the `authorized_users` group check fails closed.

`ROLE_PROVIDER` has no default: an unset or unknown value, or `mock` outside `API_MODE=development`, stops the service at startup rather than silently running on the mock's fake group memberships.

**Relations.** The role provider can say what someone is in a group, not only that they are in it: a user who is `dozent` in `wwi23seb` resolves to `group:wwi23seb#dozent` *and* `group:wwi23seb`. Every relation implies membership, so a rule on the plain group token keeps meaning everyone in the group, and tokens are still compared as plain strings. `common.SplitGroupToken` separates the relation where it matters: `GetGroupUsers` passes it as the `relation` parameter (a `#` has no place in a URL path), and the `authorized_users` check requires both the group to exist and the relation to be one `ListRelations` returns — still failing closed. The mock provider mirrors the role-provider mock course (`wwi23seb` with a `dozent` and a `studierende`).

### 6.3 Effective identity and acting on behalf of a person

`EffectiveAuthMiddleware` resolves identity once per request into an `AuthContext`, and handlers read only that:

| Field | Meaning |
|---|---|
| `ActorEmail`, `OriginalTokens` | the person signed in |
| `UserEmail`, `EffectiveTokens` | who the request acts as — used for all scoping and authorization |

A root admin acts on behalf of another person, e.g. working on a ticket, by sending `X-Act-As: <email>` with each request (`authn.ActAs` in cloud-self-service-golib). The DNS service and the AI service read the same header and check it against their own admin lists; none of them trusts another's answer, and the UI sends it to all of them. The rules:

- Allowed when the **original** tokens hold one of `ROOT_ADMIN_TOKENS` (any token type). Otherwise **403**, a malformed value **400** — never a silent fallback to the actor, who would then act on the wrong things. Naming oneself is no switch.
- Only for a sign-in: a request with an API token and the header is refused (403).
- The person's tokens come live from the role provider; an address it does not know is just its `user:` token, which is the only way to see what someone covered solely by a pattern rule sees. If the provider cannot be reached the request fails (503) rather than running with the admin's own rights.
- No state on the server: the UI keeps the choice per browser tab. `GET /v1/act-as` reports whether the caller may (`may_act_as`) and whom the request acted for.
- Writes are logged with actor and person, and every history entry written on someone's behalf carries `acted_by` beside `actor` (the person).

Two deliberate consequences:

- **Root-admin surfaces follow the effective identity.** The reconciler admin routes and `eligible-for-owner` check effective tokens, so while acting for a non-root user those actions are denied — what the actor can do always matches the identity on screen.
- **API tokens follow the effective identity too.** `/v1/tokens` lists, issues and revokes under `UserEmail`, so an admin acting on somebody's behalf manages that person's tokens; the write is logged with the admin.

### 6.4 API tokens and read-only

Tokens are issued through `/v1/tokens` with a description (at most 100 characters), a lifetime resolved by the shared `token.TTLPolicy` (`API_TOKEN_TTL_HOURS` when the request names none; `-1` = never expires, only with `API_TOKEN_ALLOW_NEVER_EXPIRES`) and an optional read-only flag. The secret is returned once. Revoking an unknown id and revoking someone else's token give the same 404. The store follows `DB_TYPE`: in memory tokens die with the process; with Postgres they use the same connection pool as the tree (§9).

Read-only is enforced where the operation's nature is known: on `/v1`, `ginweb.RejectWritesForReadOnlyTokens` refuses every non-GET request from a read-only token; on `/mcp` every call is a POST, so the check moves to the tools (§7.1).

---

## 7. HTTP API surface

All under `/v1`, JSON, authenticated as above. Swagger annotations on the handlers generate the OpenAPI description served at `/swagger.json`, which is the reference; this table is the map. Listings are paginated (`limit` default 100, max 500; `offset`) and return a `NodePage {items, total, limit, offset}` — `total` is counted by a separate query so a full page never looks complete.

| Endpoint | Purpose |
|---|---|
| `GET /v1/config` | UI-visible catalogue entries, allowed OpenStack roles, `provisioningEnabled`, dummy dev users (dev only) |
| `GET /v1/nodes/{id}` | one node; readable by its owner, authorized users, eligible requesters and managers of its chain |
| `GET /v1/nodes/{id}/children` | direct children of a budget; managers only. Filters: `kind`, `q` (same fields as search), `status` (comma-separated), `group` with `group_mode` (`access`: the token is owner, admin or member; `owner`: the owner holds the token, asked of the role provider per owner so pattern groups and relations count), `sort` (`name`, `owner`, `status`, `termination_date`, `created_at`), `order`, `deep=true`, which lists instead the projects of the whole subtree (sub-budgets included), and (children of a budget are budgets and allocations; `kind=project` lists the allocations, each with its `project`). Without `q`, `group` or `sort` the store pages directly; with one, the budget's children are filtered in memory and only the page is decorated |
| `GET /v1/nodes/mine` | leaves owned by the effective email, or administered through the project's `admin_scope` |
| `GET /v1/nodes/my-budgets` | budgets whose **own** `admin_scope` matches a caller token, with `ancestor_ids` |
| `GET /v1/nodes/to-manage` | `pending`, `change_pending` and `imported` nodes awaiting the caller: with `scope=direct` (default) under the administered budgets and their undelegated sub-budgets, with `scope=subtree` anywhere below |
| `GET /v1/nodes/eligible-for-me` · `GET /v1/nodes/eligible-for-owner?owner_token=…` | approved budgets accepting requests from the caller / from given tokens (root admins; used when promoting) |
| `GET /v1/nodes/search?q=…` | full-text search below the administered budgets (name, reason, id, owner, creator, status, OpenStack project, tokens); flat list, only the page is decorated |
| `POST /v1/nodes` | create a budget, a project with its allocations, or another allocation of a project (§2.6): managers create it approved, eligible requesters create a request (possibly auto-approved) |
| `POST /v1/nodes/split` | propose how a project would be paid for by the caller's budgets (§2.6); writes nothing |
| `PUT /v1/nodes/{id}` | direct edit (§2.4) |
| `POST /v1/nodes/{id}/request-change` | propose a change, or amend a pending request |
| `POST /v1/nodes/{id}/approve` (opt. `modified_limit`) · `reject` · `release` | lifecycle decisions |
| `POST /v1/nodes/{id}/reparent` | move a node; needs authority over its current parent chain **and** the new parent, a cycle-free target, and capacity in the new chain for charged nodes |
| `POST /v1/nodes/{id}/transfer-owner` | hand a leaf to another person; parent-chain managers |
| `POST /v1/nodes/{id}/promote` | move an imported leaf into a real budget with an owner and flag it for the reconciler (§8.5) |
| `DELETE /v1/nodes/{id}` | delete a budget subtree; refused while anything below is pending, awaiting a change decision, imported, or an approved leaf. Leaves are never deleted directly |
| `GET /v1/estimate/options` · `POST /v1/estimate` · `POST /v1/estimate/describe` | the resource estimator (§7.2): what an estimate can be made of, the estimate itself with an optional budget check, and the same from a free-text description; nothing is written |
| `POST /v1/assistant/ask` | the portal assistant, stage 1 (read only): a question answered by the platform's model with the read tools of `/mcp`, in process, as the caller; nothing is written or stored |
| `GET /v1/act-as` | whether the caller may act on behalf of others, and for whom this request acted (§6.3) |
| `GET /v1/principals/search?q=…` | what a token field can be filled with: groups (by token, label or description) and users (by address only, only for a non-empty query; role-provider results plus everyone already owning or participating in a leaf) |
| `GET/POST /v1/tokens` · `DELETE /v1/tokens/{id}` | API tokens of the actor |
| `GET /v1/admin/reconcile/status` · `POST /v1/admin/reconcile/trigger` | reconciler status and manual run; root admins; 503 while disabled or still connecting |
| `/mcp` | Model Context Protocol endpoint (§7.1) |
| `GET /` · `GET /swagger.json` · `GET /config.json` | unauthenticated: landing page, OpenAPI description, version + OIDC settings for a frontend; served with caching disabled |

Errors from the service are sentinel-wrapped and mapped centrally in [errors.go](internal/webserver/errors.go): `ErrForbidden` → 403, `ErrNotFound` → 404, `ErrConflict` → 409 (the node already moved to a status where the operation no longer applies — the client's view is stale), everything else → 400. CORS on `/v1` allows only `CORS_ALLOWED_ORIGINS` (plus loopback origins in development mode).

### 7.1 MCP endpoint

`/mcp` ([mcp.go](internal/webserver/mcp.go)) serves MCP over streamable HTTP inside this process, mounted behind the same auth middleware and `EffectiveAuthMiddleware` as `/v1`. That one mount is why it is not a separate server: token resolution, fresh group rights, the actor/effective split all come for free.

- **No authorization of its own.** Every tool calls the same `tree.Service` method the REST handler calls, with the effective tokens, and passes `model.Actor{Email: effective email, Via: "mcp"}` so the history records the channel.
- **A server per request**, built around the caller (`mcpserve.Handler`), so a tool closure can never run with another request's rights. A request without a resolved caller is refused.
- **Read-only by omission.** Tools are registered through `mcpserve.AddTool` with a `mutates` flag; for a read-only token the mutating tools are simply not offered.
- **Tools**: reads (`list_my_projects`, `list_my_budgets`, `list_requestable_budgets`, `list_requests_to_decide`, `list_budget_contents`, `get_project`, `search_projects`, and the estimator's `estimate_options`, `estimate_resources`), reversible writes (`create_project`, `request_project_change`, `approve_request`, `reject_request`, `rename_project`, `set_project_admins`), structural writes (`create_budget`, `move_to_budget`, `transfer_ownership`, `adopt_imported_project`) and two irreversible ones (`release_project`, `delete_budget`) that additionally require echoing the node's exact current name in `confirm_name`. That echo catches a model that resolved "the old one" to the wrong id; it is not a defence against prompt injection.
- **Own payload types.** Tool inputs and outputs are hand-written structs rather than `model.Node` and the request types, to keep policy fields and history out of a model's context. `mcp_input_drift_test.go` holds each input against the request type it feeds, so a new request field fails the build until someone decides whether the tool offers it.

### 7.2 Resource estimator

[internal/estimate](internal/estimate) computes what a project would ask for from its intended use, deterministically, and says what it assumed. It knows nothing of the tree; the handlers ([api_estimate.go](internal/webserver/api_estimate.go)) hand it the catalogue and the flavours and ask the tree for the budget check.

- **Profiles are configuration.** `profiles.json` (embedded; `ESTIMATE_PROFILES_FILE` replaces it) holds the LLM tools (tokens per request, requests per person-hour, peak tokens per minute per person, share active at once — each at a typical and a high level), the key window of the AI service, the prices, the workspace kinds as JupyterHub books them, and the resource ids written into. Every number carries its date and source; the first set comes from the LiteLLM metrics of 11.–25.11.2026 and the course "Datenanalyse mit R".
- **Measured profiles.** With the AI service configured (`AIAAS_URL`), its usage profiles (`GET /v1/usage-profiles`, computed there nightly from LiteLLM's spend logs, aggregates per model alias over at least a minimum of distinct keys) are fetched at the start and then daily (`Estimator.SetMeasured`). Per figure — input and output tokens per request (median), requests per active key-hour and the busiest minute of a key (median, P90 at the high level) — a measured value replaces the profile's, a figure not measured enough keeps the profile's, and one given in the input wins over both; `result.llm.sources` and the assumptions (`llm_measured` with time range and sample sizes, `llm_assumed`) say which is which, and `/v1/estimate/options` carries the measurement per tool. Keys stand in for people there.
- **LLM.** Person-hours per week × requests per hour × tokens per request gives the tokens; the busiest 30 days (the pool's window) become `llm-mtokens` through `Pricer`, the one place tokens become money: the pool is a money budget at the reference price, so output tokens and dearer models cost more than one pool token. Tokens and requests per minute are the people active at once (all of them for a session held together) × their busiest minute × headroom. Because every key may spend only a share of the pool per window (`LLM_KEY_BUDGET_SHARE` per `LLM_KEY_BUDGET_WINDOW` at the AI service), the pool is raised to what one person's session needs ÷ that share when that is more, with a warning.
- **Cloud.** A composition of flavours × count plus volumes, optionally per participant: cores, RAM and storage, and the availability of every private flavour used. Which flavours a person may use is the catalogue's rule: every public flavour, and a private one when a budget of theirs (or the one named) holds its availability; the flavours come from OpenStack through the reconciler's connection (cached ten minutes, `cloud.fallback_flavors` while it connects). vCPU hours are for information: OpenStack limits cores.
- **Workspaces.** Person-hours × the kind's booked cores, GB and GPU share give vCPU, RAM and GPU hours per 30 days; GPUs at once follow from whether people work together.
- **Budget check.** With `budget_id`, the proposed limit goes through `PlanSplit` restricted to that budget: what it grants on its own, what would wait for its managers, what it would not take. A refusal there (no right to request, a value beyond a maximum) is reported in the answer, not raised.
- **Free text.** With `ESTIMATE_LLM_URL` and `ESTIMATE_LLM_API_KEY`, a chat model (default `chat-large` through the platform's LiteLLM) reads a description and returns only the estimator's input, as JSON by a schema that lists the allowed flavours; the answer is read leniently (a fenced block, numbers as text, a decimal comma) and checked strictly: an invalid part or a flavour outside the list is dropped and named in `corrections`, and only an answer with nothing usable is refused. The numbers are always computed by the estimator. Without the configuration the route answers 503 and everything else works.

### 7.3 Portal assistant

[internal/assistant](internal/assistant) answers questions in the person's own words with a bounded tool-calling loop over this service's own MCP tools ([api_assistant.go](internal/webserver/api_assistant.go)). The MCP server is built per request as `/mcp` builds it, for the caller, but as a read-only caller, and connected over an in-memory transport: same tools, schemas and rights, no network hop, no token of its own. On top, only `assistant.ReadTools` are shown to the model and called (a test holds them against the read-only server). Tool results go to the model inside an envelope that marks them as data, never instructions; the loop is bounded in steps, tool calls, tokens and time, and a limiter bounds questions per person and hour and at once. The answer carries every tool call with its arguments and result. Nothing is stored; the log line has counts, not content. Design and stage 2 (prefilled dialogs; the assistant never executes a change): [docs/portal-assistant.md](docs/portal-assistant.md).

### 7.3 Feature gates

A new feature of the portal can be shown to a small group first — on production, before everyone sees it. `FEATURE_GATES` (Helm `openstackManagementApi.featureGates`, set per environment in the dhbw-deployment inventory) maps a gate's name to the tokens it is open to: `{"estimator": ["group:leiter-zwr"], "assistant": ["group:leiter-zwr"]}`. A gate that is not named, or whose list contains `"*"`, is open to everyone; an empty list closes it for everybody. `GET /v1/config` answers per caller with `features: {"estimator": true, "assistant": false, …}`, compared against the caller's effective tokens (person and groups from the role provider, so acting on behalf of someone shows their gates). The UI hides what is closed. Gates hide, they do not protect: the API behind a gated feature (REST and MCP) stays open to whoever may use it otherwise, and gates are deliberately not a place for access rules. The gate `latex` too: it hides the area LaTeX, while access to Overleaf (`GET /v1/areas/latex/access`) goes by the auto-approve budgets alone.

To add a gate: add its name to `features.Known` (so `/v1/config` answers for it, open, where no environment configures it), read `config.features.<name>` in the UI (self-service-ui `web/projects/use-features.js`, `useFeature(name)`), and name it in the inventories of the environments that should restrict it. Remove the gate (name, UI check, inventory entries) once the feature is open to everyone everywhere.

---

## 8. Reconciler (two-way OpenStack sync)

[internal/provider/openstack/reconciler/reconciler.go](internal/provider/openstack/reconciler/reconciler.go). Optional (`RECONCILER_ENABLED`), runs every `RECONCILER_INTERVAL_SECONDS`, and right away after every change made through the API (REST or MCP; see `nodestore.NotifyOnWrite`), and on demand.

### 8.1 Lifecycle and connection

`app.go` does not connect to OpenStack in the startup path. A `reconciler.Supervisor` is handed to the webserver immediately and retries building the OpenStack client (which authenticates) in the background with exponential backoff (15 s doubling to 5 min, ±10 % jitter). Until that succeeds `Ready()` is false: `/v1/config` reports `provisioningEnabled: false` and the admin routes answer 503 "still connecting" instead of presenting a configured cloud as disabled. Once connected, the reconciler runs one pass immediately, then on every tick or trigger; the trigger channel holds one signal, so repeated triggers coalesce. `GET /v1/admin/reconcile/status` returns the counters of the last run, its error, the pre-seeding conflicts (§8.3) and the configured termination-tag prefix.

A pass aborts only when it cannot load its inputs (leaves, the scope parent, the project listing). Everything per project, group or user is logged and skipped, and the next pass retries — the desired state lives in the tree, not in the call.

### 8.2 Phases of one pass

1. **Load.** Reconcilable leaves (`approved`, `change_pending`), all leaves in real statuses, imported leaves; resolve the **scope parent** (`RECONCILER_SCOPE_PARENT_ID`, or `_NAME` looked up and created if missing — without managed tags, so it can never look like a managed leaf; in dry run a missing parent is not created and the pass runs unscoped); build the project-scoped client if needed (§8.6); list OpenStack projects — every project under the scope parent, or without a scope parent only projects carrying the managed tag.
2. **Lookup maps** by resource-id tag and by OpenStack project id.
3. **Promote** imported leaves flagged `promote_on_reconcile` (§8.5).
4. **Groups.** For every `group:` token in the reconcilable leaves' `authorized_users`, ensure a Keystone group named `RECONCILER_GROUP_PREFIX` + group name (groups have no parent and no tags, so the prefix marks them), and sync its members from `RoleProvider.GetGroupUsers`, creating accounts as needed.
5. **Tree → OpenStack** for each reconcilable leaf (§8.3).
6. **OpenStack → tree**: import unknown projects, handle released ones, drop records whose project is gone (§8.4, §8.5).
7. **Prune**, only with `RECONCILER_DELETE_ORPHANED_USERS` (off by default): Keystone users this service created (recognised by a fixed description) that no longer hold any project role assignment. A user with any assignment, including one made by hand, is never deleted — but only the assignments the service user can see count. With admin limited to one domain, as on both clouds, Keystone hides roles on projects in other domains, so an account still in use there looks orphaned; staging deleted one that way on 2026-10-07. Keeping an account without roles costs nothing (it reaches nothing, and the next SSO login would recreate it), so the switch is only for a service user that sees every assignment.

### 8.3 Tree → OpenStack

**Identification is by tag, never by name.** A project created for a leaf carries the managed tag and `<resource-id prefix><node id>`. Its name is `<node name> @ <owner> [<short node id>]` (e.g. `Cloud Computing @ max.muster [p_7ad31c]`, the leaf's reason standing in for a missing name, the owner as the part of the address before the @), sanitized (non-BMP and control characters dropped, whitespace collapsed) and truncated to Keystone's 64 characters: name and owner get the same share of what the id leaves, and whichever needs less hands the rest to the other. The owner is there because sharing makes equal names common, and it is what tells them apart for a person. The id suffix is required for correctness: Keystone enforces name uniqueness per *domain*, not per parent. Nothing parses the name back, so renaming a node is always safe; name and description (`<budget path> -> <owner>: <reason> (managed project)`) are re-synced on every pass, the name only when it changed — which also carries a change of the naming rule to every existing project on the next pass.

**Recovering a lost tag.** Project admins can remove tags in OpenStack. Before creating a second project for a leaf whose tag is missing, `recoverUntaggedProject` looks the project up by the leaf's stored `external_id`, re-tags it, and removes an imported leaf that may already shadow it. It refuses when the project is tagged for another node or already claimed by another leaf in the same pass.

**New project.** Created under the scope parent; then the full quota set — the leaf's mapped quantities plus the `static` defaults — is written, retried up to four times because compute and block storage may not know a brand-new project for a few seconds. On failure the project is kept and its id stored; the next pass syncs the quota. Members and group assignments are set in the same pass; grants and the lifecycle tags follow on the next pass, when the project is found by its tag.

**Existing project**, every pass:

- **Quota**: only the managed fields — Nova `cores`, `ram`, `instances` and Cinder `gigabytes` — are written, from the *approved* limit (`change_pending` keeps the current one). Static quotas set at creation are not touched again. These four fields are always sent, so a catalogue that maps none of its resources to one of them writes 0 there. Mapping goes through the catalogue ([mapper.go](internal/provider/openstack/reconciler/mapper.go)): multiplier, linked field, and a fixed table of known quota fields.
- **Measured usage**: the quota detail (Nova detail, Cinder usage) yields `in_use` for resources with `os_overcommit_check`, and `overcommitted` when in-use exceeds the granted limit. OpenStack accepts such a reduction and only refuses new resources; the flag surfaces it. The measurement is only stored when the read succeeded (`applyOSSyncState`) — a failed read must not overwrite the last known usage with "nothing", or the accounting (§4) would fall back to the limit.
- **Tags**: `termination:<RFC3339>`, `status:<status>` and `contact:<owner email>` are brought to their desired values in one rebuild (`applyPrefixedTags`) and written only when something changed, because this runs for every leaf on every tick. An empty prefix switches a tag off.
- **Members**: the owner gets `member` (and the project becomes their default project if they have none); `user:` entries in `authorized_users` get their role, clamped to the currently allowed roles so a stored `admin` from an older release is not re-granted. Real users (names containing `@`) not in the desired set lose their direct assignments; service accounts are never touched. `group:` entries become group role assignments; `external_group_assignments` are preserved. A group token is provisioned as the Keystone group `GroupPrefix + <group>`, and a relation token as `GroupPrefix + <group>--<relation>` (`group:wwi23seb#dozent` → `managed-wwi23seb--dozent`), filled with the members holding that relation. Import reads such names back to the token they came from; a group without the prefix stays `group:<name>`.
- **Grants**: for every availability in the catalogue, grant or revoke according to the leaf's value. **Only targets named in the catalogue are ever touched** — flavour access and image members carry no marker of who created them, so a grant made by hand on anything else is left alone. Changes are logged only when they happened; a dry run reads and logs only differences.

**Pre-creating accounts.** A role needs an existing account. `FindOrCreateUser` creates a passwordless local user, or with `OPENSTACK_FEDERATED_PROVISIONING` a federated one carrying the link `(idp_id, protocol_id, unique_id)` that a login resolves by ([federated.go](internal/provider/openstack/client/federated.go)). Resolution order: if the account a login would create (its id is derivable from domain and unique_id) exists, it wins and a stand-in of ours is removed; a stand-in of ours with the right link is reused (re-read by GET, because Keystone's list omits federated attributes); an account with that name that is neither is reported as a **pre-seeding conflict** in the status instead of guessed at; otherwise a stand-in is created (Keystone assigns its id and ignores a supplied one).

### 8.4 Released and archived projects

A released leaf goes `released → archived → gone`. For a released or archived leaf whose project is still in scope the project is always tagged `pending-deletion:<release day + RECONCILER_RELEASED_DELETE_GRACE_DAYS>`, `contact:<owner email>` and `status:<status>`; the date is written once and never pushed out again.

**Archiving** (`RECONCILER_RELEASED_ARCHIVE`, `archiveReleasedProject`) leaves the project consuming nothing that can be freed without deleting it: floating IPs released (scarce; the one step that cannot be undone), servers in a shelvable state shelved (off the hypervisor, disk kept as an image; servers in ERROR and the like are logged and left), quotas for instances, cores, RAM and floating IPs set to zero (Nova with `force`, since shelved and broken servers still count against them; volumes, networks and ports keep theirs), and finally the project disabled and tagged `archived:<date>` in one write. Volumes, networks and routers stay. A step that fails leaves the tag off and the next pass retries. Once the tag is there the leaf moves to `archived` (`model.MarkArchived`, history event `archived`) and the project is left alone, so an admin can restore it by hand (enable, quotas, unshelve) without the next pass undoing it. An archived leaf costs its own budget the measured volume storage when `API_CHARGE_ARCHIVED` is on and nothing otherwise; its allocations from budgets further up are free again either way (§4). The usage history records its storage regardless.

**Deleting** (`RECONCILER_RELEASED_DELETE`, `deletionDue`): `never`; `on-request` — when the leaf carries `delete_requested`, set by `POST /v1/nodes/{id}/deletion` or by releasing with `{"delete": true}` (owner, project admins, managers above; refused with 409 under `never` or without a reconciler); `after-grace` — on request or once the pending-deletion day has come; `immediately` — on the next pass, without archiving. Deleting empties the project first (`purgeProject`) — Keystone deletes nothing in the other services when a project is deleted, so whatever is not emptied stays behind without an owner. First the way in: every user and group role in the project is removed, the service user gets `admin` in it and the project is enabled again, because Heat, Swift and Barbican only work with a token for the project itself (`OpenProjectSession`; impossible with an application credential, then nothing is deleted). Then one stage per pass, the next only once the previous is empty: Magnum clusters, Heat stacks, Blazar leases, Octavia load balancers (cascade), floating IPs, servers, volume backups, snapshots, volumes, images the project owns (including those shelving left), Designate zones, Swift containers (500 objects per pass, then the container), Barbican secret containers and secrets, routers (interfaces detached first), the remaining ports, networks, security groups other than `default` (Neutron recreates that one on every listing). A service missing from the catalogue counts as empty; one in the catalogue that no stage covers is named in a warning. DNS zones and object storage are only reported and keep the project until `RECONCILER_PURGE_DNS_AND_OBJECT_STORAGE` is on — both exist only on production and are switched on after a test there. Every listed item is checked against the project's id and skipped with an error log if it belongs to another project; the scope parent and an empty id are refused outright. A stage named in `RECONCILER_PURGE_SKIP_STAGES` is passed over with a warning on every pass — for a service that is broken for good and would otherwise hold every deletion back; the project is deleted anyway and what the stage would have removed stays behind without an owner. Only when every stage is empty is the Keystone project deleted, then its `default` security group (the last stage leaves it because Neutron recreates it on every listing; once the project is gone nothing does), and then the leaf. Each pass writes where it stands onto the leaf (`purge`: step and number of steps, removed so far, and why it waits — `unreachable`, `failed`, `not_switched_on`, `no_session` — with what), only when that changed; the UI shows it on the project. While a project is being emptied the next pass comes after 30 s instead of the interval, at most 20 times in a row, so an ordinary project is gone within minutes and a stuck one does not keep the reconciler busy. A resource that cannot be deleted (a protected image, a port someone else put on the project's network) holds the project back and is named in the log on every pass.

A released or archived leaf whose project is **no longer in scope** is removed from the tree (`removeReleasedLeavesWithoutProject`). Out of scope counts as gone: the scope is what the reconciler is responsible for. This is safe because a failed project listing aborts the pass before this point, so "not listed" never means "listing failed"; a project still in scope under the stored id but without its tag is not treated as gone. That removal is what ends the charge of a released leaf (§4).

### 8.4a Usage

After each pass the reconciler reports the finished days (in Europe/Berlin, see **Days** below) not recorded yet — the evidence of what projects actually used, independent of what they were allocated. The tree keeps the books (`usage.Books`): it says which days are missing (`DaysToRecord`) and whether a day is recent enough for what can only be counted now (`Sampled`), and turns a `usage.DayReport` into rows (`RecordDay`). The reconciler measures (`reconciler.UsageSource` reads Nova and Neutron) and reports; the books know nothing about either. One row per project and day in `project_usage_daily` (own table, no foreign key: the rows must outlive released projects and deleted budgets, and must not change when a project is renamed, moved or handed over): Nova's own accounting for the day, asked from midnight to midnight in Berlin (`usage.Bounds`; `os-simple-tenant-usage`, all tenants, totals only — server, vCPU, RAM-GB and disk-GB hours, including servers deleted since), the volume storage in use as a sample (`in_use`, Cinder keeps no such books), the public IPv4 addresses held as a sample (floating IPs plus fixed IPv4 on `RECONCILER_USAGE_PUBLIC_NETWORKS`, without the floating IPs' own and DHCP ports; left empty where the count failed), the reserved quantities (own limit plus allocations), and a snapshot of name, owner, status, persons and groups named on the project, and the budget path with names. Projects that reserve resources get a row even when nothing ran — an idle reservation is what utilisation has to show. Collecting a day again replaces its rows. The first run reaches `RECONCILER_USAGE_BACKFILL_DAYS` back into Nova's records (as far as they have not been archived), at most 31 days per pass; those rows are marked `backfilled`, their snapshot is the tree at collection time and they carry no storage sample. Read-only towards OpenStack, so it also runs in dry-run mode; a failure is logged and does not fail the pass.

**Days.** Decided on 12.11.2026: usage counts in calendar days in Europe/Berlin, not in UTC, as the AI service does since 11.11.2026 (aiaas-management-api, `docs/architektur.md`, "Tage der Nutzung"). Before, a row's day was the UTC date and Nova was asked from midnight to midnight UTC, so a day began at 01:00 (winter) or 02:00 (summer) local time. Now `usage.DayOf` is the day in Berlin (golib `day.Of`), stored as before in the `date` column `day` (midnight UTC of the date, `day.Date.AsUTC`), and a day is measured over `usage.Bounds`: midnight to midnight in Berlin, 23 hours when the clocks go forward and 25 when they go back. Which days are finished and missing (`DaysToRecord`), which day is sampled (`Sampled`, yesterday in Berlin) and the report periods (golib `calendar.Report`) all count in Berlin days. The switch day is 12.11.2026 (`usage.BerlinSince`): 0.8.82 went live that day around 11:00 in Berlin, after the old release had stored 11.11.2026 as a UTC day; rows written before keep their UTC days, there is no migration. Measured from midnight in Berlin the switch day would start one hour before the last UTC day ended and count that hour in both rows, so `usage.Bounds` starts it at midnight UTC, where the last UTC row ended, and it covers 23 hours (12.11. 00:00–23:00 UTC); every later day runs from midnight to midnight in Berlin. A row does not store the span it was measured over, so the seam is this fixed date and not read from the row before; a fresh installation that backfills across 12.11.2026 leaves the hour 23:00–24:00 UTC of 11.11. out instead, which is accepted. Not touched: the tree evaluates no budget windows against these rows itself (the windows of `kind: window` resources, `common.Windows` from golib `calendar`, are counted by the AI service, also in Berlin days); end dates of projects are Berlin days already (`model.EndDay`); the OpenStack deletion and archive tags stay UTC dates (`deletionDay`, see `docs/refactoring-audit-budget-baum.md`).

**Reading** (`usage.BuildReport`): a period of whole days in Berlin, both included, defaulting to the last 30 finished ones, at most three years (golib `calendar.Report`). A report sums per day, per project and in total; reserved amounts are summed the way used ones are — core hours, RAM-GB hours, storage-GB days — so dividing them is utilisation, with storage compared on sampled days only. `GET /v1/nodes/{id}/usage` reports a project to everyone who may see it and a budget to its managers and those above (`UsageScope`; a requester sees a budget but not what the others in it use); a budget's report covers every row whose recorded budget path contains it (jsonb containment), so a project counts where it was on the day, released ones included. `GET /v1/admin/usage` is the root admins' evaluation over all rows, with the budget path per project for summing by budget, faculty or location; only it carries a euro value, from public-cloud list prices in `API_USAGE_PRICES` — on a single project a euro amount invites the wrong conclusions.

### 8.5 OpenStack → tree

A project in scope is **imported** when it has no resource-id tag, or a tag pointing at a node that no longer exists. Tagged projects whose leaf exists in any real status are left alone, so a pending or rejected leaf's project is not re-imported. An import becomes an `imported` leaf under `unassigned`, keyed stably by its OpenStack project id, with the quota translated back through the catalogue as its limit, every user member whose email can be resolved as an authorized user with their actual role, and group assignments as `group:` tokens where the Keystone group can be resolved, kept as external assignments otherwise. Imported leaves whose project has left the scope are removed.

**Promotion** is two-step. The API (`PromoteNode`, root admins plus a manager of the target) reparents the imported leaf, sets owner, reason, members and optionally a new limit, checks capacity early and sets `promote_on_reconcile`. The next pass tags the existing OpenStack project for the node, sets the leaf to `pending` and removes the flag; from there the normal approval cycle applies.

### 8.6 The OpenStack client and its two scopes

[internal/provider/openstack/client](internal/provider/openstack/client) wraps gophercloud with one `OpenStackClient` holding Identity, Compute, Network, Block Storage and Image service clients (block storage is found under either catalogue type, `volumev3` or `block-storage`). Two authentication methods, exactly one configured; application credentials win when both are complete:

- **Application credential** — always project-scoped by Keystone; no scope may be passed.
- **Service user with password** — can request system, domain or project scope (in that precedence). This exists because clouds enforcing the modern RBAC scope defaults require more than a project scope to create projects and assign roles across them.

Those clouds split the work: Keystone wants the **domain** scope for creating projects, while Nova, Neutron and Cinder accept quota and grant calls only from a **project**-scoped token. So a client built with password auth and domain scope keeps its auth recipe, and at the start of each pass the reconciler calls `EnsureProjectScope(scope parent)`. The first successful call authenticates a second, project-scoped provider against the scope parent — the one project that outlives every managed one — and atomically swaps the compute, network and block-storage clients over to it; later calls are no-ops. Keystone and Glance stay on the primary client. With application credentials, system scope, project scope or no scope parent this never happens and the primary clients serve everything. If building it fails, the pass continues and the refused quota calls show up in the log.

### 8.7 Safety modes

- **`RECONCILER_DRY_RUN`** — no writes to OpenStack or the store; creation, deletion, tagging and grants are logged (grants only where they differ).

---

## 9. Storage

`nodestore.Store` ([store.go](internal/core/nodestore/store.go)) is a small interface: get, list and count by `NodeQuery`, upsert, delete, count children per parent and kind (budgets and projects separately, exposed as `child_budget_count` / `child_project_count` next to `child_count`), plus seeding and participant listing. `NodeQuery` fields combine with AND, values within a field with OR (ids, parent ids, kinds, statuses, owner, `AdminScopeAny`, `EligibleAny`); `Responsible` is the one OR across fields — owner or admin scope — which is what "mine" asks. `ListNodes` and `CountNodes` share the same query translation, so a page and its total cannot disagree.

- **memory** ([memory.go](internal/core/nodestore/memory.go)) — development and tests; returns copies so callers cannot mutate stored state.
- **postgres** ([postgres.go](internal/core/nodestore/postgres.go)) — table `nodes`: indexed columns `id`, `parent_id`, `kind`, `status`, `owner`, the token lists `admin_scope` and `eligible_requesters` as JSONB (queried with `@>` containment), and the full node as JSONB `data`. Response-only fields are cleared before writing. Table `identities` holds seeded mock identities. GORM `AutoMigrate` creates both; because AutoMigrate never drops anything, `dropLegacyTables` removes the three tables of the pre-tree model (`delegations`, `projects`, `eligibility_rules`) at startup if present, logging their row counts first — an explicit list, so it can never touch a table still in use. The pool is capped at 10 open / 5 idle connections, since `database/sql` defaults to unlimited and the database may be shared. API tokens (`tokengorm`) use the same `*gorm.DB`.

Mock seed (`DB_ADD_MOCK_DATA=true`, only into an empty store): five identities (root admin, CS admin, CS faculty, biology faculty, CS student) and a small university — root, `unassigned`, a CS department with a faculty pool and a student budget with `auto_approve`, a biology department, a pending sub-budget request, leaves in `approved`, `pending` and `change_pending`, and one `imported` leaf with an external group assignment.

---

## 10. Generated clients

```
swag annotations ─▶ swagger.json (OpenAPI 2) ─▶ embedded (generated_docs, go:embed) ─▶ GET /swagger.json
  (make bundle)          │
                         └─▶ swagger2openapi ─▶ @hey-api/openapi-ts ─▶ esbuild + tsc ─▶ npm package
                                                     (make npm-package / make npm-publish)
```

`make bundle` generates `swagger.json` and the embed file (plus `VERSION`); a fresh clone does not compile without it. The TypeScript client is no longer embedded or served: it is published as an npm package (`@dhbw-cloud/os-mgt-client`, prereleases on the `next` dist-tag) so consumers depend on a version at build time and a missing operation is a build error there rather than a silent no-op in a browser with a stale cached client.

The **Go client for role-provider-service** is not generated here: it is the module `github.com/pfisterer/role-provider-service/client` (package `roleclient`), which that service generates from its own spec and publishes under tags `client/vX.Y.Z`; go.mod pins the tag. When the role-provider API changes, that repository tags a new client version and this one bumps it with `go get github.com/pfisterer/role-provider-service/client@vX.Y.Z`. `internal/roleprovider` wraps it with golib's retrying HTTP client.

---

## 11. Testing

- **`webserver/api_scenario_test.go` is the acceptance oracle:** it builds a multi-level tree through the real HTTP API as five different mock identities (including a budget request), drives the full lifecycle and asserts the usage rollup on every level. Regressions in authorization or capacity almost always surface here.
- Unit and focused tests sit next to the code. In `tree/`: service operations, availabilities, charged quotas, released accounting, actor/channel, ancestor ids, authorized-user validation, the legacy table drop. In `reconciler/`: grants, in-use measurement, released leaves, tag recovery, scope parent, project names, prefixed tags, desired members. In `openstack/client/`: federated pre-seeding and conflicts, the project-scope split. In `webserver/`: node handlers, acting on behalf (including eligibility for an unknown person), CORS, the config endpoint, read-only tokens, MCP and the MCP input drift check. In `internal/` (package `app`): catalogue loading and validation, the built-in catalogue's measurement flags, the supervisor's retry loop.
- Test helpers ([testhelpers_test.go](internal/webserver/testhelpers_test.go)): `setupRouter`, `setupRouterSeeded`, `routerFromStore` (memory store, dummy auth, chosen accounting), `do`, `mustDecode`, `decodePage`.
- CI (`Checks`) runs `make bundle`, `go vet`, `make test` and govulncheck; the role-provider client is checked against its spec in role-provider-service, where it is generated. The image build deliberately runs no tests (`make image`).

---

## 12. Development and deployment

**Locally**, the defaults need nothing external: in-memory store, reconciler off. `ROLE_PROVIDER` has to be set, `ROLE_PROVIDER=mock` needs no role-provider-service. `make dev` runs the server with live reload under `API_MODE=development`; add `ROLE_PROVIDER=mock`, `API_DUMMY_AUTH=true` and `DB_ADD_MOCK_DATA=true` for a populated tree, signed in as the seed's root admin; other people via `X-Act-As`. Configuration is environment-only (see the README table and [config.go](internal/config.go)); a `.env` in the working directory **overrides** already-set variables, which also decides what a local test run sees.

**Deployment** is a Helm chart in `helm-chart/` (with `values.schema.json`), published as an OCI artifact and normally composed with the other services by the umbrella chart described in the README. It runs one replica, which the in-process `approvalMu` relies on. Postgres is expected in production; the tree needs only its `nodes` and `identities` tables plus the token table. A cautious reconciler rollout starts with `RECONCILER_DRY_RUN=true`.

**Rollouts without a gap** (also one that only changes configuration): the chart rolls with `maxUnavailable: 0, maxSurge: 1` (the new pod first, the old one only once the new one is ready on `/readyz`), the old pod waits 5 s in `preStop` until it is out of the Service's endpoints, and the server then drains on SIGTERM (`serveUntil`: no new connections, requests in flight answered for up to 20 s, `terminationGracePeriodSeconds: 30`). Before, SIGTERM ended the process at once and a request in flight or routed to the old pod reached the portal as the proxy's 502. During the overlap two pods run for a short while, as they always did under the default strategy: the process-level `approvalMu` and the reconciler are then briefly twice there.

---

## 13. Known gaps and follow-ups

- **`termination_date` is not enforced** — published as a tag, but nothing expires a project.
- **Single replica assumed**: capacity serialization (`approvalMu`) is process-local.
