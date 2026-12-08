# OpenStack Management API

## Why

An OpenStack cloud can be handed out in exactly two unsatisfying ways. Either a central team creates every project by hand — then it is the bottleneck, and the answer to "who has what, paid from whose share?" lives in tickets. Or everyone gets admin rights — then nothing is bounded, and the first over-provisioned project is discovered when the cloud is full.

A fixed default quota does not resolve it either. Whatever size it has, it fits almost nobody: too small for a course with two dozen students, far too generous for a demo that runs for an afternoon. Every request that leaves the default behind — which is most of them — becomes a ticket again, and the wait comes back with it.

What is missing between the two is *delegated capacity*: a department gets a share it can pass on, a lecturer can hand part of theirs to a course, and a student can ask their lecturer instead of the data centre. Each step should be a decision by someone who actually owns the resources — and who can judge whether the request is reasonable, which an administrator reading a ticket usually cannot — recorded where the next person can see it, and ending in a real OpenStack project without anyone clicking it together.

Some requests should not need a decision at all. A budget can approve requests on its own — as a pool, bounded only by the budget itself, or with a cap per requester — so allocations are granted the moment they are asked for and only what exceeds that reaches a human. That is what keeps delegation from turning into a queue one level further down.

This service is that middle layer. It owns the budget tree, the request and approval cycle, and the reconciliation into OpenStack.

It is an API and usable on its own — everything below is reachable over HTTP, and it ships a generated TypeScript client. If you would rather not build a frontend, [**self-service-ui**](https://github.com/pfisterer/self-service-ui) is one: a web interface covering the whole flow (requesting, approving, delegating, releasing, plus the DNS half of the platform). Its README has screenshots of what that looks like.

## What it does

The whole domain is **one tree of nodes** (`internal/core/tree`):

- **Budget** — an inner node: a delegated pool of capacity. Its `admin_scope` tokens manage it (approve or reject children, edit it, delegate further); its `eligible_requesters` tokens may request child nodes under it. Delegation *is* creating a sub-budget with someone else in `admin_scope` — there is no separate concept for it. A budget may carry `auto_approve`: without a `per_requester_limit` it grants whatever it has room for (a pool), with one only up to that per-person cap. A pool grants sub-budget requests too, any the budget's limit allows; a budget with a per-person cap takes none (`allow_sub_budget_requests` must be `false`), its managers still create sub-budgets directly. It covers later changes to a project as well, and `allow_requests_beyond_auto_approve: false` turns it into a hard limit: what it does not cover is refused instead of waiting for a manager. `auto_approve_extensions: false` leaves later end dates to a manager while new projects are still granted automatically. A project can also draw from a budget further up — a GPU or a network for one student project, more cores than its own budget gives — without the budgets in between holding it: an *allocation*, granted by that budget's managers and charged only to it and above. A budget may also set `max_project_term_days`: a project below it then ends at most that many days after the day it is requested or extended (at the end of that day in Europe/Berlin), never past a budget's end; lowering it shortens the projects below. A budget with `inherits_limit: true` only structures the tree — a campus grouping its faculties — and passes on the limit of the budget above instead of having one of its own; it follows when that limit changes, and everything else about it (managers, requesters, auto-approve, terms) is its own. Only managers above it switch it on.
- **Project** — a leaf: a concrete allocation with exactly one `owner`. Lifecycle `pending → approved → released → archived`, plus `change_pending` while a change is proposed (rejecting a change returns the node to `approved`). Budgets go through the same cycle up to `approved`. A released or archived project can be deleted for good on request, where the deployment allows it; its record then disappears.
- **Resource catalogue** — what a node's limit is made of. A resource is either a quantity (`kind: count`, the default: cores, RAM, storage — sums across children and is capped by the parent) or an *availability* (`kind: bool`: a network, an image, a GPU flavour — granted or not, passed down rather than divided). An availability carries a `grant` naming what it means in OpenStack by ID: a shared network (Neutron RBAC), an image membership (Glance) or flavour access (Nova). The target has to be prepared for it: an image with visibility `shared` owned by the scope parent project (Glance takes members only there, and only from the owner), a flavour that is not public (Nova keeps an access list only for private ones). Quantities are deployment configuration (`RESOURCE_DEFINITIONS`), which replaces the built-in set (cores, RAM, storage and the static network and volume quotas) rather than extending it; an invalid entry stops the service at startup instead of producing a resource that governs nothing. Availabilities are managed by root admins in the portal (`/v1/admin/catalog`): configured ones seed the database once, after that it is the only source. Adding one checks the target in OpenStack and gives it to the root; removing one goes through *withdraw* (set to 0 on every node and revoked by the reconciler, undoable) and *remove* (only once nothing holds it and OpenStack grants it to no managed project). A quantity new to the configuration is added to the root, so it can be delegated; an availability cannot be withdrawn from a single budget while a node below still holds it. Each node reports the resources in scope at it (`available_resources`), so a budget granted two of forty shows two. Every resource is accounted one way in the whole tree (`accounting`): by *allocation* (the default: what the projects below a budget are granted together has to fit into it) or by *consumption* (`llm-mtokens`, decided 08.12.2026; only for an amount per window whose consumption the provider measures, checked at startup): a limit then bounds what is consumed in the window — on a project for the project, on a budget for all projects below it together, on every level. Grants may add up to more than the budget, each allocation is held only to the limits above it and to a person's limit of an auto-approve policy, a budget's limit may always be lowered, and the free room of a split is the limit itself. Once the projects below a budget consumed its limit in the window, the AI service is told for every project below it to allow only what it consumed already (never 0, which it reads as no tokens), until the window moves on; a project paid by several budgets counts for each in proportion to its part of the limit.
- **Caps** — upper bounds a budget sets for every project below it, declared by the provider that carries them out; today they are the AI service's: release times of CPU and GPU workspaces, local storage per workspace, the priority of batch jobs, and batch jobs per person with their run time. Unlike a resource a cap is not summed or divided: a budget below may only tighten it, and the strictest value along the chain applies. `/v1/config` lists them with their names and hints in the caller's language.
- **Usage rollup** — approved and `change_pending` leaves consume capacity (for resources accounted by consumption only for showing what was granted, see above), aggregated live over every subtree; availabilities never sum. By default a released leaf with an OpenStack project stays charged until that project is archived or gone (`API_CHARGE_RELEASED`; one without frees its budget at once), an archived one costs the volume storage it still holds if `API_CHARGE_ARCHIVED` is on, and a leaf is charged the larger of its limit and what OpenStack reports it uses (`API_CHARGE_OS_IN_USE`), so shrinking a project after filling it frees nothing on paper. Approving anything checks capacity along the whole ancestor chain, not just the direct parent.
- **Attributes** — managers attach free-form groups of key/value pairs to a budget or project, such as a cost centre (`PUT /v1/nodes/{id}/attributes`): on a budget its managers and those above, on a project the managers of its budgets, not its owner. The platform does not interpret them. A node inherits each group whole from the nearest node at or above it that sets it — never keys of one group from two levels — and a group set to empty stops that inheritance below it. Only those who look after a node see them (its managers and those above, on a project also its owner and admins), each group with the node it comes from.
- **Usage history** — with the reconciler running, the consumption of each finished day (a calendar day in Europe/Berlin, as in the AI service) per project is recorded from Nova's accounting (server, core and RAM hours, plus a daily sample of volume storage and public IPv4 addresses), with a snapshot of the project's name, owner, budget path and attributes on that day; the rows outlive the project. A report covers a project, or everything below a budget for its managers (`/v1/nodes/{id}/usage`), with utilisation against what was reserved; root admins get every project, with a euro value if `API_USAGE_PRICES` is set (`/v1/admin/usage`). A report covers the last 30 finished days unless it names a period (`from`, `to`), at most 1098 days. A project whose attributes changed within the period appears once per set, and a project's members see its usage without them.
- **Listings** — a budget's children can be filtered and sorted, also by resources: `reserved:<resource>`, `used:<resource>` (what OpenStack measured) and `servers`; unlimited sorts above every amount, a project not measured yet below every measured one. Every node carries the path of budgets down to its parent (`parent_path`) and every allocation the path down to the budget it draws from (`budget_path`), so two budgets of the same name can be told apart. Every list is paged with `limit` and `offset` (default 100, at most 500) and answered as `{items, total, limit, offset}`, `total` counting the matches before the page.
- **Authorization walks the parent chain** — deciding on a node requires a token in an *ancestor's* `admin_scope`, so nobody approves their own request. Root admins are simply the `admin_scope` of the `root` node, synchronised from `ROOT_ADMIN_TOKENS` at startup.
- **Acting on behalf** — a root admin may act on behalf of another person (`X-Act-As` header, e.g. for a ticket), seeing and doing what that person would; the history records the admin beside the person.
- **Role provider** — pluggable source of a caller's group tokens and of group search: `http` (the external [role-provider-service](https://github.com/pfisterer/role-provider-service), called through its Go client module `github.com/pfisterer/role-provider-service/client`) or `mock` (built-in test identities, no external dependency, development only). `ROLE_PROVIDER` has no default: the service refuses to start without it, and with `mock` outside `API_MODE=development`.
- **The AI service as a second provider** — with `AIAAS_URL` set, the projects that hold resources of the AI service (aiaas-management-api: workspaces, LLM tokens, GPUs; declared in `PROVIDER_RESOURCES`) are carried out there by a sync loop, as the reconciler does for OpenStack, and every GPU class the AI service has becomes two resources of the tree (`ws-gpus-<class>`, `ws-gpu-hours-<class>`), adopted by the root without a configuration change.
- **LaTeX as a provider that creates nothing** — with resources of the provider `latex` in `PROVIDER_RESOURCES` (area `latex`: `latex-compile-seconds`, kind rate, `latex-storage-mb`, kind rate, and `latex-ai`, kind bool), access to Overleaf comes from the budgets, not from projects: root admins always (the catalogue's max, AI on); anybody else when an approved budget with auto-approve that names them as eligible requester grants `latex-compile-seconds` at once (its effective limit, inherited where it inherits, a key its own limit does not name being 0, capped by the per-requester limit of the policy, where a missing key is 0; the same reading as "Sofort" under the portal's "Meine Ressourcen"), with the most generous compile time (unlimited = the catalogue's max), the most generous storage in MB from `latex-storage-mb` (read the same way, without deciding access; with access never 0, because the Overleaf side reads 0 as unlimited: none granted, e.g. a budget that sets `latex-compile-seconds` but not `latex-storage-mb`, gives the catalogue's default of `latex-storage-mb`, 1024) and the AI when such a budget grants `latex-ai`. A budget where requests wait for a decision gives no access. The Overleaf side asks per person with a service token (`GET /v1/areas/latex/access?token=user:<email>&token=group:<name>…`, `SERVICE_READ_TOKENS`, answer `{"access", "compile_seconds", "ai", "storage_mb"}`); the feature gate `latex` only hides the area in the portal. LaTeX projects are no longer created in the portal; existing ones are still marked as carried out (binding `latex`) and removed once released and due, and the deprecated `GET /v1/areas/latex/projects` still lists them until overleaf-sync no longer reads it. The reconciler leaves such projects alone: they hold nothing of OpenStack.
- **Resource estimator** (`/v1/estimate`, package `internal/estimate`) — computes what a project would ask for from its intended use: an LLM tool (chat, coding assistant, agent mode, own scripts) with people and times, a composition of the flavours the person may use, or workspaces of a kind; the usage profiles are configuration with their date and source (`internal/estimate/profiles.json`), the numbers are deterministic, the assumptions come with them, and with a budget the result says what that budget grants on its own (the split of `/v1/nodes/split`). Optionally a language model reads a free-text description and fills only the estimator's input.
- **Portal assistant** (`/v1/assistant/ask`, package `internal/assistant`, stage 1: read only) — a person asks in their own words ("Was läuft bei mir bald aus?"), a language model of the platform (default alias `assistant`: GPUs incl. partner sites, Strata Macs as overflow, never the Ollama Macs of the fleet) answers from what the read tools of `/mcp` return, called in process as that person; nothing can be changed through it, the loop is bounded in steps, tool calls, tokens and time, the answer lists every tool call it rests on, and nothing is stored. Design and stage 2: [docs/portal-assistant.md](docs/portal-assistant.md).
- **History** — every node keeps a history of its lifecycle events, recording who made a change and through which channel (`ui` for the web UI and REST API, `mcp` for an agent acting with a person's token).

Editing follows the same idea. A project leaf accepts two direct edits — a rename and its list of project admins, the people who administer it together with the owner — because neither is an allocation. Everything else goes through a change request, which for a *pending* node is amended in place: that is how a manager trims an over-sized request instead of rejecting it. On an active project a change that gives resources back, ends sooner or only changes members takes effect at once, and so does growth or an extension the budget's auto-approve covers, or any change by someone who manages a budget above the project and could approve it anyway (if it fits); the rest waits for a manager.

➡️ **Architecture:** [`ARCHITECTURE.md`](ARCHITECTURE.md) — domain model, authorization rules, API surface, storage, reconciler, SDK pipeline.

## The reconciler

An optional background loop (`RECONCILER_ENABLED`) that makes the tree true in OpenStack: it creates a project per approved leaf, keeps name, description, quota, members and group assignments in sync, grants and revokes the leaf's availabilities, records what each project uses and how many servers it has (`in_use`, `servers`), imports unknown OpenStack projects as `imported` leaves so they can be adopted, and handles released ones — their projects are tagged with a deletion day and, with `RECONCILER_RELEASED_ARCHIVE`, archived (disabled, servers shelved, floating IPs released), and the released leaf is removed once its project is gone from the reconciler's scope. That scope is the scope parent project (`RECONCILER_SCOPE_PARENT_ID`, or `RECONCILER_SCOPE_PARENT_NAME`, which is created if it does not exist yet): new projects are created under it, and only projects under it are considered for import. Keystone users the reconciler pre-created and that no longer hold any role assignment are pruned. If OpenStack is unreachable at startup, the connection is retried in the background instead of leaving provisioning off until a restart.

Grants only ever touch targets the catalogue names. Flavour access and image members carry no marker saying who created them, so a grant made by hand on anything outside the catalogue is left exactly as it is.

It marks what it owns with Keystone tags, and those tags are the contract with anyone holding only OpenStack credentials (every name and prefix below is configurable):

| Tag | Written when | Purpose |
|---|---|---|
| `managed` | on create | this project belongs to the platform |
| `managed-resource-id:<node>` | on create | which node it belongs to |
| `termination:<RFC3339>` | when the node's termination date changes | read "what runs out when" straight from OpenStack, no access to this API needed |
| `status:<status>` | when the leaf's status changes, including on release | select projects by lifecycle state (above all the released ones) without querying this API |
| `pending-deletion:<date>` | when a leaf is released | scheduled deletion day (grace period) |
| `contact:<email>` | when the owner changes, and on release | who to ask — the owner, on every managed project, so an expiring one has someone to write to |

Tag writes happen only when a value actually changed — this loop runs every interval for every leaf, and an unconditional update would be one Keystone write per project per tick for a value that changes twice in a project's lifetime.

**Credentials and scopes.** The reconciler authenticates either with an application credential or as a service user with a password; configure exactly one (with both complete, the application credential wins). An application credential is always scoped to a single project, which on a cloud enforcing the modern RBAC scope defaults is not enough to create projects or assign roles across them. A service user can ask for a domain-scoped token instead, and a user that is admin on one domain can do everything the reconciler needs inside that domain and nothing outside it. Those clouds then split the work in two: Keystone wants the domain scope for creating projects, while Nova, Neutron and Cinder accept quota and grant calls only from a project-scoped token. A domain-scoped client therefore builds a second, project-scoped token against the scope parent — the one project that outlives every managed one — and routes compute, network and block-storage calls through it. For every other auth method nothing changes.

**Pre-seeding federated users.** A role can only be assigned to an account that exists, and Keystone creates a federated account on the user's first login. So the reconciler pre-creates one, carrying the federation link `(idp_id, protocol_id, unique_id)` — and that link, not the user ID, is what a login resolves by. Two facts about this are easy to get wrong and were verified against a live cloud:

- Keystone assigns the ID itself on `POST /v3/users` and **ignores** one supplied in the request, so a pre-created account can never carry the ID that a login-created shadow user would have. That difference is not an error.
- Keystone's user **list** omits federated attributes; only a single-user **GET** returns them. Judging an account's link on a list payload declares every pre-created account link-less.

If a login nevertheless creates its own shadow account, the next pass notices, moves the role there and removes the stand-in. Accounts the platform did not create are never touched or reused; those are reported as pre-seeding conflicts in the reconciler status instead of resolved by guessing.

## Quick start

```bash
make dev            # live-reload dev server on :8083 (API_MODE=development), needs air
make test           # go test -cover -coverpkg=./... ./...
make all            # tests + embedded docs + binary
docker build -t openstack-management-api .
```

The in-memory store is the default, so a local run needs no database. `ROLE_PROVIDER` has no default; `ROLE_PROVIDER=mock` needs no role-provider-service but is accepted only with `API_MODE=development`. `OIDC_ISSUER_URL`, `OIDC_CLIENT_ID` and `OPENSTACK_AUTH_URL` are validated at startup even when nothing uses them. To work without an identity provider, add `API_DUMMY_AUTH=true` (and `DB_ADD_MOCK_DATA=true` for a populated tree); then any well-formed values for those three will do. A minimal local run:

```bash
API_MODE=development API_DUMMY_AUTH=true DB_TYPE=memory DB_ADD_MOCK_DATA=true \
ROLE_PROVIDER=mock ROOT_ADMIN_TOKENS=group:root_uni METRICS_BIND=:9083 \
OIDC_ISSUER_URL=https://sso.invalid/realms/dev OIDC_CLIENT_ID=dev \
OPENSTACK_AUTH_URL=https://keystone.invalid/v3 make dev
```

**Ports.** The API listens on `:8083` (`API_BIND`) and `GET /metrics` on `:8084` (`METRICS_BIND`) by default — the port the self-service-ui dev server uses. Next to the UI, move the metrics elsewhere (`METRICS_BIND=:9083`, as above) or switch them off (`METRICS_BIND=off`); otherwise one of the two fails to bind. The development script that runs the whole platform locally starts this service on `:8083` with `API_MODE=development API_DUMMY_AUTH=true DB_TYPE=memory ROLE_PROVIDER=mock ROOT_ADMIN_TOKENS=group:root_uni METRICS_BIND=:9083`, plus `AIAAS_URL`, `AIAAS_TREE_TOKEN`, `AIAAS_INTERVAL_SECONDS` and `PROVIDER_RESOURCES` when aiaas-management-api runs beside it (on `:8086`). To develop against the real role-provider-service instead of the mock, set `ROLE_PROVIDER=http ROLE_PROVIDER_URL=http://localhost:8085` (and `ROLE_PROVIDER_API_TOKEN`).

A `.env` in the working directory overrides all of these, also variables set on the command line (see *Configuration*).

## API

The REST API is served under `/v1`, and the service publishes its own OpenAPI description — that spec is the reference, so it cannot drift from the implementation the way a hand-written endpoint list does:

- **`GET /swagger.json`** — the OpenAPI spec
- **`GET /config.json`** — unauthenticated bootstrap data for a frontend: the running version and the OIDC settings
- **`GET /healthz`** and **`GET /readyz`** — the probes, unauthenticated: alive while the process serves; ready while the database answers (503 with the failing checks under `failed`). The identity provider's keys are listed under `degraded` without making it 503, since API tokens work without the provider
- **`GET /metrics`** on its own listener (`METRICS_BIND`, no ingress): the reconciler's last run (`osmgt_reconciler_last_run_timestamp_seconds`, `osmgt_reconciler_last_run_failed`, one gauge `osmgt_reconciler_last_run_<count>` per count of the status), whether it is on and connected, the panics recovered in the background loops (`osmgt_loop_panics_total{loop}`), and per budget with a limit of its own and resource (labels `budget` and `resource`, the ids only): for a resource accounted by consumption what was consumed in the window and the limit (`osmgt_budget_consumed`, `osmgt_budget_consumption_limit`; warn at 0.8, alarm at 1, when the projects below stop), for one accounted by allocation what is granted and the limit (`osmgt_budget_granted`, `osmgt_budget_limit`); an unlimited limit has no series, the figures are read at most once a minute, and `osmgt_budget_figures_failed` is 1 when the tree could not be read
- A generated TypeScript client is published to npm as `@dhbw-cloud/os-mgt-client`. It used to be served from `/client` and loaded by the browser at startup; consumers now depend on a version at build time, so a missing operation is a build error there instead of a silent no-op in the browser.

Besides the tree itself (`/v1/nodes`), the spec covers API tokens (`/v1/tokens`), acting on behalf of a person (`/v1/act-as`), principal search for token fields (`/v1/principals/search`), the resource catalogue as a frontend sees it (`/v1/config`) and, for root admins, the availabilities of the catalogue (`/v1/admin/catalog`), the usage report (`/v1/admin/usage`) and the reconciler's status — including the warnings and errors of its recent runs — and a manual trigger (`/v1/admin/reconcile/status`, `/v1/admin/reconcile/trigger`).

**MCP.** `/mcp` serves the [Model Context Protocol](https://modelcontextprotocol.io) (streamable HTTP), so an LLM client can work with projects and budgets on a person's behalf. It sits behind the same authentication as `/v1` — typically an API token — and contains no authorization of its own: every tool calls the same service method the REST handler calls, with that person's rights. Its tools cover reading (`list_my_projects`, `list_my_budgets`, `get_project`, `search_projects`, `list_requestable_budgets`, `list_requests_to_decide`, `list_budget_contents`), estimating (`estimate_options`, `estimate_resources`), requesting and deciding (`create_project`, `request_project_change`, `approve_request`, `reject_request`), editing projects (`rename_project`, `set_project_admins`, `set_project_allocation`, `transfer_ownership`, `adopt_imported_project`, `release_project`, `delete_project`) and budgets (`create_budget`, `move_to_budget`, `delete_budget`); the listing tools page with `limit` and `offset` like REST, but in smaller pages (default 50, at most 200), since a page lands in a model's context. A read-only token is not offered the tools that change anything, releasing or deleting a project and deleting a budget require repeating its exact name (`confirm_name`), and every change is recorded in the node's history as coming through `mcp`.

**Errors** are answered as `{"error": "<text for people>", "code": "<stable reason>"}`; a client matches on `code` (`unauthenticated`, `auth_unavailable`, `forbidden`, `not_found`, `conflict`, `invalid`, `internal`, …), never on the text. A validation message of the tree is the `error` of a 400 as the operation wrote it. The text is German, or English for `Accept-Language: en` (golib `msg`: the tag with the highest q that names `de` or `en`, German when the header is missing or names neither); the same holds for the errors of the MCP tools and for the names and hints of the caps in `/v1/config`. Texts the server stores (the notes it writes into a node's history, the purpose of imported projects) stay as they were written, in German.

[self-service-ui](https://github.com/pfisterer/self-service-ui) renders the same spec in the browser under *Cloud Projects → API Documentation*, which is usually the quickest way to look something up and try it out. For the reasoning behind the endpoints — the domain model, the authorization rules, the storage layout — see [`ARCHITECTURE.md`](ARCHITECTURE.md).

## Configuration

Everything is environment variables; a `.env` in the working directory is loaded automatically and **overrides already-set variables** (`godotenv.Overload`), which matters when a sourced `openrc` is in the same shell.

| Variable | Default | Purpose |
|---|---|---|
| `API_MODE` | `production` | `development` enables verbose mode and permits dummy auth |
| `API_BIND` | `:8083` | Listen address |
| `METRICS_BIND` | `:8084` | Listen address of `GET /metrics` (Prometheus text format); `off` or `none` switches it off. Keep it out of the ingress. `:8084` is also the self-service-ui dev server's port: next to it, use another (see *Quick start*) |
| `API_DUMMY_AUTH` | `false` | Dev-only: every request is signed in as `API_DEV_AUTH_USER`; the service **refuses to start** with it unless `API_MODE=development` |
| `API_DEV_AUTH_USER` | `root.admin@uni.example` | Who dummy auth signs in; other people are reached with `X-Act-As` |
| `CORS_ALLOWED_ORIGINS` | — | Comma-separated browser origins allowed to call `/v1` cross-origin; empty allows none (right when the UI reaches the API same-origin) |
| `DB_TYPE` | `memory` | `memory` \| `postgres` |
| `DB_CONNECTION_STRING` | local `postgres` DSN | DSN for `postgres` |
| `DB_ADD_MOCK_DATA` | `false` | Seed the mock budget tree (only into an empty store) |
| `ROLE_PROVIDER` | — (required) | `http` \| `mock`; `mock` only with `API_MODE=development`, the service refuses to start otherwise |
| `ROLE_PROVIDER_URL`, `ROLE_PROVIDER_API_TOKEN` | — | Required for `http` |
| `ROOT_ADMIN_TOKENS` | — | Comma-separated `user:`/`group:` tokens that become root admins |
| `OIDC_ISSUER_URL`, `OIDC_CLIENT_ID` | — | Bearer-token verification; required at startup |
| `OIDC_JWKS_URL` | — | The provider's key set (`…/protocol/openid-connect/certs` on Keycloak). Set it and startup asks the provider nothing; empty discovers it from the issuer, which is tried again for up to a minute before the start fails |
| `API_TOKEN_TTL_HOURS`, `API_TOKEN_ALLOW_NEVER_EXPIRES` | `24`, `false` | API token lifetime when a request names none, and whether tokens without expiry may be issued |
| `API_TOKEN_MAX_TTL_HOURS` | `8760` | Longest lifetime a request may ask for (a year); 0 or less is no bound |
| `OPENSTACK_DASHBOARD_URL` | — | Public address of the OpenStack dashboard (Horizon); set, the UI links each project that exists in OpenStack to it |
| `API_MAX_AUTHORIZED_USERS` | `32` | Cap on additional members per project that involves OpenStack (holds an OpenStack resource, also through an allocation or a waiting change, or has an OpenStack project) |
| `API_MAX_AUTHORIZED_USERS_OTHER` | `200` | Cap on additional members per project without anything in OpenStack (workspaces, LLM); their members cost no Keystone work |
| `API_MAX_PROJECTS_PER_OWNER` | `10` | Live projects (pending, active, released) one person may request under one budget; 0 or less is no cap |
| `API_CHARGE_OS_IN_USE` | `true` | Charge a leaf the larger of its limit and its measured OpenStack usage |
| `API_CHARGE_RELEASED` | `true` | Keep a released leaf with an OpenStack project charged until that project is archived or gone |
| `API_CHARGE_ARCHIVED` | `false` | Charge an archived leaf the volume storage it still holds; the usage history records it either way |
| `API_USAGE_PRICES` | _(empty)_ | Public-cloud list prices in euro for the root admins' usage evaluation, as JSON: `{"vcpu_hour": 0.02, "ram_gb_hour": 0.003, "storage_gb_day": 0.003}`; empty shows no value |
| `RESOURCE_DEFINITIONS` | built-in set | The resource catalogue as a JSON array; replaces the built-in set, an invalid entry stops startup |
| `PROVIDER_RESOURCES` | _(empty)_ | The resources of other providers as a JSON object of provider name to resources, e.g. `{"aiaas": [...]}`; each needs an `area`, OpenStack's belong in `RESOURCE_DEFINITIONS`. An invalid entry stops startup |
| `SERVICE_READ_TOKENS` | _(empty)_ | Tokens other services read the service routes with, `name=secret,name=secret` (each secret at least 32 characters): `GET /v1/areas/latex/access`, whether one person (their tokens, `token=` repeated) may use Overleaf (root admin, or an auto-approve budget granting it), with `compile_seconds`, `ai` and `storage_mb`, for the Overleaf side (`overleaf-sync`); the deprecated `GET /v1/areas/latex/projects`, every active LaTeX project with its members. Empty = the routes answer 401. A malformed entry stops startup |
| `AIAAS_URL`, `AIAAS_TREE_TOKEN` | — | The AI service (aiaas-management-api) as a second provider; empty leaves it off, a URL without a token stops startup |
| `AIAAS_INTERVAL_SECONDS`, `AIAAS_CLASS_INTERVAL_SECONDS` | `300`, `30` | How often the AI service's projects are synced, and how often its GPU classes are fetched |
| `AIAAS_DELETE_GRACE_DAYS` | `14` | Days a project's workspaces and their files outlive its end or release before they are deleted; 0 = never |
| `ESTIMATE_PROFILES_FILE` | _(built in)_ | A file replacing the estimator's profiles (same form as `internal/estimate/profiles.json`); an invalid one stops startup |
| `ESTIMATE_LLM_URL`, `ESTIMATE_LLM_API_KEY` | — | OpenAI-compatible base URL (the platform's LiteLLM, ending in `/v1`) and key for reading free-text descriptions; without both the description answers 503 and the rest of the estimator works |
| `FEATURE_GATES` | — | Feature gates, JSON: gate name → tokens it is open to, e.g. `{"estimator": ["group:leiter-zwr"]}`; a gate not named or with `"*"` is open to everyone, `[]` closes it. UI-only: `GET /v1/config` answers `features` per caller, the API behind a gated feature stays open (ARCHITECTURE §7.3) |
| `ESTIMATE_LLM_MODEL`, `ESTIMATE_LLM_TIMEOUT_SECONDS` | `chat-large`, `60` | The model that reads descriptions, and how long it may take |
| `ASSISTANT_LLM_URL`, `ASSISTANT_LLM_API_KEY` | — | OpenAI-compatible base URL (the platform's LiteLLM, ending in `/v1`) and key of the portal assistant; without both `/v1/assistant/ask` answers 503 and `/v1/config` has no `assistant` |
| `ASSISTANT_LLM_MODEL`, `ASSISTANT_LLM_TIMEOUT_SECONDS`, `ASSISTANT_TIMEOUT_SECONDS` | `assistant`, `60`, `120` | The model (the platform's alias for the assistant: GPUs incl. partner sites first, Strata Macs as overflow, never the ordinary Ollama Macs of the fleet), how long one call and a whole question may take |
| `ASSISTANT_QUESTIONS_PER_HOUR`, `ASSISTANT_CONCURRENT` | `30`, `4` | Questions per person and hour, and at once over everyone (per replica; 0 = no bound) |
| `ASSISTANT_MAX_STEPS`, `ASSISTANT_MAX_TOOL_CALLS`, `ASSISTANT_MAX_TOKENS` | `6`, `12`, `60000` | Bounds of one question's loop (0 = these defaults) |
| `SERVICE_TIMEOUT_SECONDS` | `30` | Timeout for calls to the role provider and for service requests |
| `RECONCILER_ENABLED` | `false` | Turn the OpenStack loop on |
| `RECONCILER_INTERVAL_SECONDS` | `300` | How often it runs on its own; every change made through the API starts a run right away |
| `RECONCILER_DRY_RUN` | `false` | Log what it would do, write nothing |
| `RECONCILER_SCOPE_PARENT_NAME` / `_ID` | — | Confine it to one parent project, created by name if missing (`_ID` wins); **never** point this at the domain root |
| `RECONCILER_GROUP_PREFIX` | `managed-` | Prefix of the Keystone groups it creates for group tokens |
| `RECONCILER_MANAGED_PROJECT_TAG`, `RECONCILER_RESOURCE_ID_TAG_PREFIX` | `managed`, `managed-resource-id:` | Ownership tags |
| `RECONCILER_TERMINATION_TAG_PREFIX`, `RECONCILER_STATUS_TAG_PREFIX` | `termination:`, `status:` | Empty disables the tag |
| `RECONCILER_USAGE_ENABLED`, `RECONCILER_USAGE_BACKFILL_DAYS` | `true`, `365` | Record each finished day's consumption per project from Nova's accounting (table `project_usage_daily`); the first run reaches this many days back |
| `RECONCILER_USAGE_PUBLIC_NETWORKS` | _(empty)_ | Comma-separated network IDs whose IPv4 addresses count as public in the usage history, besides floating IPs — networks VMs attach to directly |
| `RECONCILER_RELEASED_ARCHIVE` | `false` | Archive a released leaf's project: disable it, shelve its servers, release its floating IPs, set the quotas for new servers to zero; marked `archived:<date>` and left alone afterwards |
| `RECONCILER_RELEASED_DELETE` | `never` | When a released or archived leaf's project is emptied and deleted, and then the leaf: `never`, `on-request` (when someone asks for it), `after-grace` (on request or after the grace days), `immediately` |
| `RECONCILER_RELEASED_DELETE_GRACE_DAYS` | `30` | Release day plus this is the deletion day in the `pending-deletion:` tag |
| `RECONCILER_PURGE_DNS_AND_OBJECT_STORAGE` | `false` | Deleting a project also deletes its Designate zones and Swift containers; off, they are reported and keep the project |
| `RECONCILER_PURGE_SKIP_STAGES` | _(empty)_ | Comma-separated stages of emptying a project to pass over (`clusters`, `stacks`, `leases`, `load-balancers`, `floating-ips`, `servers`, `backups`, `snapshots`, `volumes`, `images`, `dns-zones`, `object-storage`, `secret-containers`, `secrets`, `routers`, `ports`, `networks`, `security-groups`), for a service that is broken for good; the project is deleted anyway and what the stage would have removed stays behind. An unknown name stops the start |
| `RECONCILER_DELETE_ORPHANED_USERS` | `false` | Delete Keystone accounts this service created once they hold no project role. Only safe for a service user that sees every role assignment: with admin limited to one domain, roles on projects elsewhere are invisible and an account still in use there would be deleted |
| `RECONCILER_PENDING_DELETION_TAG_PREFIX`, `RECONCILER_ARCHIVED_TAG_PREFIX`, `RECONCILER_CONTACT_TAG_PREFIX` | `pending-deletion:`, `archived:`, `contact:` | Release handling |
| `OPENSTACK_AUTH_URL`, `OPENSTACK_REGION`, `OPENSTACK_INSECURE` | —, `microstack`, `false` | Endpoint (the URL is required at startup); each falls back to its `OS_*` equivalent (`OS_REGION_NAME` for the region) |
| `OPENSTACK_APPLICATION_CREDENTIAL_ID`, `OPENSTACK_APPLICATION_CREDENTIAL_SECRET` | — | Application-credential auth; falls back to `OS_*` |
| `OPENSTACK_USERNAME`, `OPENSTACK_PASSWORD`, `OPENSTACK_USER_DOMAIN_NAME` | —, —, `Default` | Service-user auth (see *Credentials and scopes*); falls back to `OS_*` |
| `OPENSTACK_SYSTEM_SCOPE`, `OPENSTACK_DOMAIN_NAME`, `OPENSTACK_PROJECT_ID`, `OPENSTACK_PROJECT_NAME`, `OPENSTACK_PROJECT_DOMAIN_NAME` | — | Token scope for service-user auth, in that order of precedence (`OPENSTACK_SYSTEM_SCOPE=all`); falls back to `OS_*` |
| `OPENSTACK_FEDERATED_PROVISIONING`, `OPENSTACK_FEDERATED_IDP_ID`, `_PROTOCOL_ID`, `_DOMAIN_ID` | `false`, `keycloak`, `openid`, `default` | Pre-seed federated accounts (see above) |

At startup the service logs one line `Application configuration` built from an allowlist (`startupConfig` in [`internal/config.go`](internal/config.go)): a field appears only if it is named there, secrets (OpenStack password and application credential secret, role provider, AI service and notification tokens, LLM keys) only as `set` or empty, the database as `user@host:port/db` without the password, root admin tokens as a count, service read tokens and feature gates by name only. A new secret in the configuration therefore stays out of the log until it is added there deliberately.

[`internal/config.go`](internal/config.go) has the complete list; the `RECONCILER_DEFAULT_*` network-quota defaults, which apply to the built-in catalogue only, are read in [`default_catalogue.go`](internal/provider/openstack/client/default_catalogue.go).

## Authentication

Callers authenticate with an **OIDC bearer token**, verified against `OIDC_ISSUER_URL`, or with an **API token** issued by this service. While the identity provider is unreachable, an OIDC token that needs a key not yet cached is answered with **503**, never 401: a 401 tells the browser to drop its session and sign in again, which is the one thing that cannot work just then. API tokens are unaffected — they are checked against this service's own database — so scripts and MCP clients keep working through an outage of the provider, and the public `/config.json` reports `auth.sign_in_available: false` so the UI can say what is wrong. Either way their group tokens come from the configured role provider, fetched fresh per request; `ROOT_ADMIN_TOKENS` elevates matching callers to root admin and lets them act on behalf of others.

API tokens (prefix `os_mgt_`) are for non-interactive callers — a CI job, a script, an MCP client. They are created, listed and revoked under `/v1/tokens`, carry a description and a lifetime (see the `API_TOKEN_*` settings), record when they were last used, and can be read-only, which rejects every write. A token belongs to the person the request acts as: an admin acting on somebody's behalf manages that person's tokens. With `DB_TYPE=memory` tokens do not survive a restart.

In development, `API_DUMMY_AUTH=true` signs every request in as `API_DEV_AUTH_USER`, the seed's root admin by default, who reaches the other mock identities with `X-Act-As`; the service refuses to start with it unless `API_MODE=development`.

## Build & CI

- `make all` — tests + bundle + build (the local default).
- `make image` — like `all` **without tests**; this is what the Docker build runs.
- `make bundle` — regenerate `swagger.json` and the embedded docs the server compiles in; a fresh clone does not build without it.
- `make dev` — live-reload server, needs [air](https://github.com/air-verse/air).
- `make npm-package` / `make npm-publish` — build and publish the TypeScript client `@dhbw-cloud/os-mgt-client` (a prerelease goes to the `next` dist-tag). Publishing is a manual step, not part of CI.
- `make bump V=x.y.z` — set `VERSION` and the chart's `version`/`appVersion` together.

**Releasing from this machine.** Waiting for CI is optional: `make bump V=x.y.z`, commit as `release x.y.z`, then `make publish`. It runs the tests (`make test`), builds the image for linux/amd64 (the build stage runs on the building machine and cross-compiles, so an arm64 Mac builds at native speed), pushes the image and the chart to GHCR and only then pushes the commits — well under a minute. CI then publishes the same commit once more under an automatic prerelease (harmless, the same code); Git tags and GitHub releases of stable versions are still made by CI. `make publish` refuses uncommitted changes and a version that is already published, so a registry version is always exactly one commit. It needs `docker login ghcr.io` and `helm registry login ghcr.io` with a token that may write packages.

**From push to staging.** Every commit on `main` whose checks are green is published, not only the ones that raise the version: CI builds the image once (tagged `sha-<commit>`), runs the checks in parallel, and after both gives the image a version by retagging, without a second build. If `VERSION` names a version that is not published yet, that is the version (a deliberate release). Otherwise the commit gets an automatic prerelease that sorts right after it: `X.Y.Z-test.N.<run>` after `X.Y.Z-test.N`, or `X.Y.(Z+1)-0.ci.<run>` after a stable `X.Y.Z`; the repository keeps `VERSION` and `Chart.yaml` as they are, the chart is packaged with that version. The umbrella chart `cloud-self-service` picks the newest chart up within five minutes, and staging, which follows `>=0.0.0-0`, runs it about a minute after that, so roughly ten minutes from push to staging without any release commit. Production is unaffected: it pins exact umbrella versions, and a stable umbrella takes stable subcharts only. A commit that only changes the version numbers (`release x.y.z`) reuses the previous commit's image instead of building again. Retention keeps the newest three automatic versions and the newest ten commit images. On `main` the checks (`checks.yml`) run as the first job of the CI workflow, on pull requests by themselves.

GitHub Actions runs two workflows. **CI** (`docker-image.yml`) runs on every push to `main`: the checks (`checks.yml` as its first job), the `linux/amd64` image for `ghcr.io/pfisterer/openstack-management-api`, and the publishing described above. **Checks** (`checks.yml`: `make bundle`, `go vet`, `make test`, `govulncheck`) runs by itself on pull requests; on `main` its run appears inside CI, not as a workflow of its own. Tests deliberately do not run inside the image build — the emulated arm64 build OOM-killed the in-image test run — so the image build uses `make image`. An image or chart version that is already published is never overwritten, a stable `VERSION` (`X.Y.Z`) additionally gets a Git tag and a GitHub release with notes from the commit subjects, and a prerelease (`X.Y.Z-test.N`) gets neither.

## Deployment

**Normally deployed as part of [cloud-self-service](https://github.com/pfisterer/cloud-self-service)**, the umbrella chart that composes this service with the other three and pins it by version — and a pinned chart version pins its `appVersion`, which pins the image tag. Installing this chart on its own works, but then nothing keeps it in step with the services it talks to.

A Helm chart lives in [`helm-chart/`](helm-chart). Production needs PostgreSQL; `DB_TYPE=memory` exists for development and demos only.

The chart is published as an OCI artifact whenever a push to `main` carries a chart version that is not published yet:

```sh
helm pull oci://ghcr.io/pfisterer/charts/openstack-management-api --version 0.8.34
```

Values for this chart go under its chart name in the umbrella:

```yaml
openstack-management-api:
  openstackManagementApi:
    ...
```

## Related projects

- [cloud-self-service](https://github.com/pfisterer/cloud-self-service) — the umbrella chart that composes all four
- [self-service-ui](https://github.com/pfisterer/self-service-ui) — the web interface
- [role-provider-service](https://github.com/pfisterer/role-provider-service) — group membership and token resolution
- [dynamic-zones](https://github.com/pfisterer/dynamic-zones) — the DNS half of the platform

## License

See [LICENSE](./LICENSE).
