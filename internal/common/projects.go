package common

import (
	"fmt"
	"slices"
	"strings"
	"unicode"

	"github.com/pfisterer/cloud-self-service-golib/calendar"
)

// Resource kinds. A kind decides how a value is read, validated and aggregated —
// everything else about a resource is presentation.
//
// Deliberately strings rather than a Go enum: the catalogue is deployment
// configuration now, so a kind has to survive a round trip through JSON. Unknown
// kinds are REJECTED when the catalogue loads (see ValidateResources); a
// typo must not produce a resource that quietly takes part in nothing.
const (
	// KindCount is a quantity that sums across siblings and is capped by its
	// parent's total. Cores, RAM, storage — the original behaviour, and the
	// default for a definition that names no kind.
	KindCount = "count"

	// KindBool is an availability: a network, an image, a GPU flavour. It is
	// held as 0 or 1 and never sums — three children with a network do not add
	// up to three networks. What a parent grants is not divided among children,
	// it is passed to them.
	KindBool = "bool"

	// KindWindow is an amount per time window: "200 GPU hours per 30 days".
	// It sums and caps like a count — the projects under a budget may not be
	// granted more hours per window than the budget has — but what is measured
	// against it is what was consumed in the current window, not what is held
	// right now. Window names the window.
	KindWindow = "window"

	// KindRate is a cap per project: "60 requests per minute". It never sums
	// across projects — ten projects with 60 requests per minute each do not
	// use up a budget of 600 — so a budget's value is the most one allocation
	// under it may have, as is a person's limit in an auto-approve policy. The
	// allocations of one project add up like counts: two budgets with 30 each
	// pay for 60 together.
	KindRate = "rate"
)

// Windows are the windows a KindWindow resource may have: the calendar windows of golib calendar, counted in calendar days in Europe/Berlin as the AI service books its usage. The tree offers no "total" on purpose (decided 10.11.2026, aiaas-management-api docs/refactoring-audit.md decision 7): it grants amounts per window, never one for a project's whole term.
var Windows = calendar.NamesOf(calendar.Only(calendar.Window24h, calendar.Window7d, calendar.Window30d))

// What a resource means in the usage books and in the charge of an archived
// project — told to the tree by the system that carries it out, so the tree
// does not have to know that "storage" is Cinder's gigabytes.
const (
	AccountsCores   = "cores"
	AccountsRAM     = "ram"
	AccountsStorage = "storage"
	// AccountsObjectStorage is S3 object storage (Ceph RGW), counted apart from block storage: the usage books do not read it as storage, an archived project still holds it.
	AccountsObjectStorage = "object_storage"
)

// Resource is a resource type as the tree knows it: how it is entered,
// validated, summed and shown. How it is carried out — which OpenStack quota
// field, which network — is the executing system's business and not here
// (for OpenStack: osclient.ManagedResource).
type Resource struct {
	// ── UI definition (returned to the frontend via /v1/config) ──────────────
	ID      string `json:"id"`
	Name    string `json:"name"`
	Default int    `json:"default"`
	Min     int    `json:"min"`
	Max     int    `json:"max"`
	Unit    string `json:"unit,omitempty"`
	Message string `json:"message,omitempty"`

	// Kind decides the arithmetic (see the Kind* constants). Empty means
	// KindCount, which is what every resource was before kinds existed — an
	// older catalogue keeps working unchanged.
	Kind string `json:"kind,omitempty"`

	// Provider is the system that carries the resource out ("openstack",
	// "aiaas"). A project is that provider's business as soon as it holds
	// more than zero of one of its resources. Empty only in catalogues written
	// before providers existed, and then it counts for every provider.
	Provider string `json:"provider,omitempty"`

	// Area is the concern the resource serves (AreaCloud, AreaWorkspaces, AreaLLM, AreaLaTeX): the UI arranges projects and forms by it, and a project belongs to every area it holds more than zero of. Independent of the provider: the AI service carries out two areas. Empty means cloud for OpenStack's resources (see InArea); every other provider's resources name it.
	Area string `json:"area,omitempty"`

	// Window is the time window of a KindWindow resource (see Windows); empty
	// for every other kind.
	Window string `json:"window,omitempty"`

	// Accounting says what a limit of the resource bounds (Accounting* constants): what is handed out (allocation, the default when empty) or what is consumed in the window (consumption). It holds for the whole tree, never per budget, so there are no mixed forms.
	Accounting string `json:"accounting,omitempty"`

	// Group is a heading the UI sorts resources under ("Compute", "Networks",
	// "GPU flavours"). Purely presentational, and the reason a catalogue of
	// fifty entries can still be read at the root of the tree.
	Group string `json:"group,omitempty"`

	// GPUClass is set on the two resources of a GPU class of the AI service: its pool and tier, so the UI can arrange them by pool.
	GPUClass *GPUClassInfo `json:"gpu_class,omitempty"`

	// Models are the real model names an availability of the AI service grants (llm-model-<id>), for names the id pattern cannot carry (dots, underscores, colons). Empty means the id's suffix is the name, as before the field existed. Only on availabilities.
	Models []string `json:"models,omitempty"`

	// ShowOnUI controls whether this resource is returned to the frontend via
	// /v1/config. Set to true for user-configurable resources; leave false for
	// static infrastructure quotas that should not be exposed in the UI.
	ShowOnUI bool `json:"show_on_ui,omitempty"`

	// Static marks a resource whose quota is fixed at Default and is not
	// user-configurable per-project. Static resources are applied once at
	// project creation using their Default value; nobody is asked for a value.
	Static bool `json:"static,omitempty"`

	// Withdrawn marks an availability on its way out of the catalogue: still
	// known, so stored zeros validate and the executing system revokes it
	// everywhere, but no longer offered and never grantable.
	Withdrawn bool `json:"-"`

	// Accounts is what the resource reserves in the usage books (Accounts*
	// constants), empty for everything else; AccountsPerGB converts its value
	// to GB where the books count GB (RAM). 0 means 1.
	Accounts      string  `json:"-"`
	AccountsPerGB float64 `json:"-"`

	// GrantType is the kind of an availability (a network, a flavour, an
	// image), for showing how its use is counted. The target is not here.
	GrantType string `json:"-"`
}

// GPUClassInfo is what the UI shows of a GPU class: the pool it belongs to (with the GPU types of its nodes and whether it lends idle GPUs to the other pools of the tier) and its tier.
type GPUClassInfo struct {
	Pool     string `json:"pool"`
	PoolName string `json:"pool_name"`
	Tier     string `json:"tier"`
	TierName string `json:"tier_name"`
	Products string `json:"products,omitempty"`
	Lends    bool   `json:"lends"`
}

// ResourceCatalog is where the current catalogue is read. Root admins add and
// remove availabilities while the service runs, so anything that outlives a
// request asks it each time instead of keeping a copy.
type ResourceCatalog interface {
	Resources() []Resource
}

// StaticCatalog is a catalogue that never changes — configuration without
// runtime additions, and tests.
type StaticCatalog []Resource

func (c StaticCatalog) Resources() []Resource { return c }

// CombinedCatalog is the catalogues of several providers read as one, in order.
type CombinedCatalog []ResourceCatalog

func (c CombinedCatalog) Resources() []Resource {
	var out []Resource
	for _, part := range c {
		out = append(out, part.Resources()...)
	}
	return out
}

// How a limit of a resource is accounted (Resource.Accounting), decided 08.12.2026 as a property of the resource in the catalogue, not a setting of a budget.
const (
	// AccountingAllocation: what a project holds is gone for the others, so what the projects below a budget are granted together has to fit into it. Cores, RAM, storage, GPUs — every resource before the field existed, and the default.
	AccountingAllocation = "allocation"
	// AccountingConsumption: a limit bounds what is consumed in the window — on a project for the project, on a budget for all projects below it together, on every level. Grants may add up to more than a budget; they are ceilings, not reservations. Only for amounts per window whose consumption the provider measures (llm-mtokens first); a budget whose consumption reached its limit stops every project below it until the window moves on.
	AccountingConsumption = "consumption"
)

// IsConsumption reports whether a limit of the resource bounds consumption (AccountingConsumption) rather than what is handed out.
func (m Resource) IsConsumption() bool { return m.Accounting == AccountingConsumption }

// The areas of resources.
const (
	AreaCloud      = "cloud"
	AreaWorkspaces = "workspaces"
	AreaLLM        = "llm"
	// AreaLaTeX is LaTeX in the browser (Overleaf): root admins and whoever an auto-approve budget grants it at once may use the service, with the compile time, the storage and the AI in the editor of their most generous such budget. Nothing is created anywhere: the Overleaf side asks per person (GET /v1/areas/latex/access).
	AreaLaTeX = "latex"
)

// Areas are the areas in their display order.
var Areas = []string{AreaCloud, AreaWorkspaces, AreaLLM, AreaLaTeX}

// InArea is the resource's area: its own, or cloud for OpenStack's (the catalogue of the portal has no field for it, and OpenStack serves nothing else).
func (m Resource) InArea() string {
	if m.Area != "" {
		return m.Area
	}
	if m.Provider == "" || m.Provider == ProviderOpenStack {
		return AreaCloud
	}
	return ""
}

// BelongsTo reports whether the resource is provider's to carry out. One
// without a provider belongs to every provider, as before there were several.
func (m Resource) BelongsTo(provider string) bool {
	return m.Provider == "" || m.Provider == provider
}

// IsBool reports whether this resource is an availability rather than a
// quantity. Everything that sums, caps or charges asks this first.
func (m Resource) IsBool() bool { return m.Kind == KindBool }

// IsCount reports whether this resource takes part in the arithmetic — summing
// across siblings, capacity checks, usage roll-ups.
//
// An empty kind counts, which is what keeps a catalogue written before kinds
// existed behaving exactly as it did. A rate does not: it caps each project on
// its own (IsRate).
func (m Resource) IsCount() bool { return m.Kind == "" || m.Kind == KindCount || m.Kind == KindWindow }

// IsRate reports whether this resource is a cap per project (KindRate): no sums
// across projects, no capacity, a budget's value bounds each allocation.
func (m Resource) IsRate() bool { return m.Kind == KindRate }

// IsWindow reports whether this resource is an amount per time window.
func (m Resource) IsWindow() bool { return m.Kind == KindWindow }

// ValidateResources checks what the tree needs of a catalogue: unique ids and
// known kinds. What an entry means in the executing system is checked there
// (for OpenStack: osclient.ValidateManagedResources).
//
// It runs at startup and returns an error rather than dropping bad entries: a
// resource with a misspelled kind would take part in no arithmetic while still
// being requestable, which looks like the feature working.
func ValidateResources(defs []Resource) error {
	if len(defs) == 0 {
		return fmt.Errorf("resource catalogue is empty")
	}

	seen := make(map[string]struct{}, len(defs))
	for _, d := range defs {
		if d.ID == "" {
			return fmt.Errorf("resource with an empty id")
		}
		if _, dup := seen[d.ID]; dup {
			// Duplicates cannot be resolved by picking one: quota maps are keyed
			// by id, so the second definition would silently govern the first
			// one's stored values.
			return fmt.Errorf("duplicate resource id %q", d.ID)
		}
		seen[d.ID] = struct{}{}

		switch d.Kind {
		case "", KindCount, KindBool, KindRate:
			if d.Window != "" {
				return fmt.Errorf("resource %q: only kind %q has a window", d.ID, KindWindow)
			}
		case KindWindow:
			if !slices.Contains(Windows, d.Window) {
				return fmt.Errorf("resource %q: window %q is not one of %v", d.ID, d.Window, Windows)
			}
		default:
			return fmt.Errorf("resource %q: unknown kind %q", d.ID, d.Kind)
		}

		switch d.Accounting {
		case "", AccountingAllocation:
		case AccountingConsumption:
			// Consumption is counted per window: a quantity without one would bound a sum that never resets, and an availability or a rate consumes nothing.
			if d.Kind != KindWindow {
				return fmt.Errorf("resource %q: accounting %q needs kind %q", d.ID, AccountingConsumption, KindWindow)
			}
		default:
			return fmt.Errorf("resource %q: unknown accounting %q (%s or %s)", d.ID, d.Accounting, AccountingAllocation, AccountingConsumption)
		}

		// Checked loosely: what a model is called is the AI service's business, but an empty name or one with spaces is always a typo, and a model list on a quantity would be read by nothing.
		if len(d.Models) > 0 && d.Kind != KindBool {
			return fmt.Errorf("resource %q: only kind %q has models", d.ID, KindBool)
		}
		for _, m := range d.Models {
			if m == "" || strings.ContainsFunc(m, unicode.IsSpace) {
				return fmt.Errorf("resource %q: model name %q is empty or contains spaces", d.ID, m)
			}
		}
	}

	return nil
}
