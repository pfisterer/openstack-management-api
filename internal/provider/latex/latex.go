// Package latex is the provider of the area LaTeX (common.AreaLaTeX): LaTeX in the browser on the Overleaf service. It carries nothing out — nothing is created anywhere. Access comes from the budgets, not from projects: whoever an auto-approve budget grants the area at once (eligible requester, its effective limit capped by its per-requester limit) may use Overleaf, with the most generous compile time and storage and the AI of those budgets, and root admins always; the Overleaf side asks per person through GET /v1/areas/latex/access (a service token of SERVICE_READ_TOKENS). The feature gate latex only hides the area in the portal. LaTeX projects are no longer created; for the ones that still exist the deprecated GET /v1/areas/latex/projects stays, and the provider does in the tree what every provider does there: mark its projects as carried out (a binding, so the portal does not show them as being set up), and remove a released project once its deletion is due.
package latex

import (
	"context"
	"slices"
	"time"

	"go.uber.org/zap"

	"github.com/pfisterer/openstack-management-api/internal/common"
	"github.com/pfisterer/openstack-management-api/internal/core/model"
	"github.com/pfisterer/openstack-management-api/internal/core/tree"
	"github.com/pfisterer/openstack-management-api/internal/metrics"
	"github.com/pfisterer/openstack-management-api/internal/provider/aiaas"
)

// Provider is the provider name of LaTeX, as resources (PROVIDER_RESOURCES key "latex") and bindings name it.
const Provider = "latex"

// The resources of the area, configured in PROVIDER_RESOURCES (dhbw-deployment inventory.yaml, openstackManagementAPI.providerResources.latex).
const (
	// ResCompileSeconds is how long one compile run may take, in seconds (kind rate: a cap per project, never summed across projects).
	ResCompileSeconds = "latex-compile-seconds"
	// ResAI is the AI assistant in the editor (kind bool: 1 on, 0 off).
	ResAI = "latex-ai"
	// ResStorageMB is how much a person may store in Overleaf, in MB (kind rate: an upper bound per person, never summed across budgets or projects).
	ResStorageMB = "latex-storage-mb"
)

// The basic level: what a LaTeX project grants where it names no value (and what the catalogue presets).
const (
	DefaultCompileSeconds = 180
	DefaultAI             = 1
	DefaultStorageMB      = 1024
)

// Configured reports whether the catalogue has a resource of this provider: without one there are no LaTeX projects, and the provider stays out of /v1/config and the deletions.
func Configured(resources []common.Resource) bool {
	return slices.ContainsFunc(resources, func(r common.Resource) bool { return r.Provider == Provider })
}

// Project is a LaTeX project as the Overleaf side reads it (GET /v1/areas/latex/projects, deprecated).
type Project struct {
	ID              string  `json:"id"`
	Name            string  `json:"name"`
	Status          string  `json:"status"`
	TerminationDate *string `json:"termination_date"`
	// AuthorizedUsers are the members as tokens ("user:<email>", "group:<name>" as the role provider knows them), the owner first, every role alike: each of them has access.
	AuthorizedUsers []string `json:"authorized_users"`
	// CompileSeconds is how long one compile run may take; DefaultCompileSeconds where the project names none.
	CompileSeconds int `json:"compile_seconds"`
	// AI is 1 when the AI in the editor is on, 0 when off; DefaultAI where the project names nothing.
	AI int `json:"ai"`
}

// ProjectOf is what the Overleaf side is told of a leaf: its members and its level, from its effective limit (what was approved; a change waiting for a decision does not count yet).
func ProjectOf(n model.Node) Project {
	limit := n.EffectiveLimit()
	p := Project{ID: n.ID, Name: n.Name, Status: n.Status, TerminationDate: n.TerminationDate, CompileSeconds: limit[ResCompileSeconds], AI: DefaultAI, AuthorizedUsers: []string{}}
	if p.CompileSeconds <= 0 {
		p.CompileSeconds = DefaultCompileSeconds
	}
	if v, named := limit[ResAI]; named {
		p.AI = min(max(v, 0), 1)
	}
	seen := map[string]bool{}
	add := func(t string) {
		if t != "" && !seen[t] {
			seen[t] = true
			p.AuthorizedUsers = append(p.AuthorizedUsers, t)
		}
	}
	add(n.Owner)
	for _, u := range n.AuthorizedUsers {
		add(u.Token)
	}
	return p
}

// Access is what one person may do in Overleaf (GET /v1/areas/latex/access): access at all, the longest compile run, the AI in the editor and the storage. No LaTeX project is needed: a budget that grants the area at once is enough.
type Access struct {
	// Access is true for a root admin, and for whoever an auto-approve budget grants latex-compile-seconds at once (above 0, or unlimited).
	Access bool `json:"access"`
	// CompileSeconds is the most generous value over those budgets, capped by each one's per-requester limit; unlimited (-1) counts as the catalogue's max, as it does for a root admin. 0 without access.
	CompileSeconds int `json:"compile_seconds"`
	// AI is true when one of those budgets grants latex-ai at once as well, and always for a root admin. False without access.
	AI bool `json:"ai"`
	// StorageMB is how much the person may store, in MB: the most generous value of latex-storage-mb over those budgets, capped by each one's per-requester limit, read like CompileSeconds (a budget with a limit of its own that does not name it grants 0; unlimited (-1) counts as the catalogue's max, as it does for a root admin). It does not decide access. With access it is never 0, since the Overleaf side reads 0 as unlimited: when no budget grants storage (a budget that sets latex-compile-seconds but not latex-storage-mb, or 0) it is the catalogue's default of latex-storage-mb (1024; DefaultStorageMB when the catalogue names none or has no latex-storage-mb). 0 only without access.
	StorageMB int `json:"storage_mb"`
}

// AccessOf is a person's Access. budgets are the auto-approve budgets naming the person as eligible requester (tree.Service.AutoApproveBudgetsFor: each with the limit that applies to it, inherited ones included, and its available_resources); only what they grant without a decision counts, the way the portal's "Meine Ressourcen" reads "Sofort". A budget offers a resource when it is in its available_resources with a value above 0 or unlimited (a budget with a limit of its own has 0 of what it does not name; at the root an unnamed one is the whole catalogue). A policy with a per-requester limit caps that offer: its value for the resource (unlimited leaves the offer as it is, missing is 0, nothing at once); a pool policy (no per-requester limit) grants the budget's offer. latex-storage-mb is read like latex-compile-seconds (the most generous value, capped the same way) but does not decide access; with access and no storage granted it is the catalogue's default of latex-storage-mb, never 0 (0 is unlimited for the Overleaf side). rootAdmin gets the catalogue's max (compile time and storage; DefaultStorageMB without a latex-storage-mb in the catalogue) and the AI: the root grants nothing at once, and root admins run the service. A withdrawn resource, or none in the catalogue, grants nothing.
func AccessOf(budgets []model.Node, resources []common.Resource, rootAdmin bool) Access {
	compile, ok := resourceByID(resources, ResCompileSeconds)
	if !ok {
		return Access{}
	}
	ceiling := ceilingOf(compile, DefaultCompileSeconds)
	_, withAI := resourceByID(resources, ResAI)
	storage, withStorage := resourceByID(resources, ResStorageMB)
	storageCeiling, storageDefault := DefaultStorageMB, DefaultStorageMB
	if withStorage {
		storageCeiling = ceilingOf(storage, DefaultStorageMB)
		if storage.Default > 0 {
			storageDefault = min(storage.Default, storageCeiling)
		}
	}
	if rootAdmin {
		return Access{Access: true, CompileSeconds: ceiling, AI: withAI, StorageMB: storageCeiling}
	}
	var out Access
	for _, b := range budgets {
		if secs, granted := grantedAtOnce(b, ResCompileSeconds, ceiling); granted {
			out.Access = true
			out.CompileSeconds = max(out.CompileSeconds, secs)
		}
	}
	if !out.Access {
		return Access{}
	}
	if withAI {
		for _, b := range budgets {
			if _, granted := grantedAtOnce(b, ResAI, 1); granted {
				out.AI = true
				break
			}
		}
	}
	if withStorage {
		for _, b := range budgets {
			if mb, granted := grantedAtOnce(b, ResStorageMB, storageCeiling); granted {
				out.StorageMB = max(out.StorageMB, mb)
			}
		}
	}
	// The Overleaf side reads 0 as unlimited: with access, no budget granting storage means the catalogue's default, never 0.
	if out.StorageMB <= 0 {
		out.StorageMB = storageDefault
	}
	return out
}

// ceilingOf is what unlimited (-1) stands for with resource r: its max in the catalogue, else its default but at least fallback.
func ceilingOf(r common.Resource, fallback int) int {
	if r.Max > 0 {
		return r.Max
	}
	return max(r.Default, fallback)
}

// grantedAtOnce is what budget b grants of resource id without a decision: nothing without an auto-approve policy; else its offer (offeredValue), capped by the policy's per-requester limit where it has one.
func grantedAtOnce(b model.Node, id string, ceiling int) (int, bool) {
	if b.AutoApprove == nil {
		return 0, false
	}
	v, offered := offeredValue(b, id, ceiling)
	if !offered || b.AutoApprove.IsPool() {
		return v, offered
	}
	switch p := b.AutoApprove.PerRequesterLimit[id]; {
	case p == common.UnlimitedQuota:
		return v, true
	case p > 0:
		return min(v, p), true
	}
	return 0, false
}

// offeredValue is what budget b offers of resource id: its value capped at ceiling, ceiling where it is unlimited (or, at the root only, unnamed); offered is false when id is not in the budget's scope or its value is 0.
func offeredValue(b model.Node, id string, ceiling int) (int, bool) {
	if !slices.Contains(b.AvailableResources, id) {
		return 0, false
	}
	v, named := b.Limit[id]
	switch {
	case v > 0:
		return min(v, ceiling), true
	case v == common.UnlimitedQuota || (!named && b.ID == model.RootNodeID):
		return ceiling, true
	}
	return 0, false
}

func resourceByID(resources []common.Resource, id string) (common.Resource, bool) {
	for _, r := range resources {
		if r.ID == id && !r.Withdrawn {
			return r, true
		}
	}
	return common.Resource{}, false
}

// TreeSync is what the syncer needs of the tree (tree.ProviderSync).
type TreeSync interface {
	Leaves(ctx context.Context, statuses []string) ([]model.Node, error)
	Changes() <-chan struct{}
	RecordExternalID(ctx context.Context, leafID, externalID string) error
	RemoveRetired(ctx context.Context, leafID string) (bool, error)
}

// Active are the statuses in which a project grants access.
var Active = model.ReconcilableStatuses

// statuses are the leaves a pass looks at: the active ones (marked as carried out) and the retired ones (removed when due).
var statuses = []string{model.StatusApproved, model.StatusChangePending, model.StatusReleased, model.StatusArchived}

// Syncer marks the LaTeX projects as carried out and removes released ones when their deletion is due.
type Syncer struct {
	Tree TreeSync
	// GraceDays is how long a released project stays in the portal before it goes (the same as for OpenStack and the AI service, deletionGraceDays); 0 = until its deletion is asked for.
	GraceDays int
	Interval  time.Duration
	Log       *zap.SugaredLogger
	now       func() time.Time
}

// Result counts what a pass did.
type Result struct{ Marked, Removed, Failed int }

// Pass runs once over the tree.
func (s *Syncer) Pass(ctx context.Context) (Result, error) {
	var res Result
	leaves, err := s.Tree.Leaves(ctx, statuses)
	if err != nil {
		return res, err
	}
	now := time.Now
	if s.now != nil {
		now = s.now
	}
	for _, leaf := range leaves {
		if model.IsRetiredStatus(leaf.Status) {
			if !slices.Contains(leaf.Flags, model.FlagDeleteRequested) && !s.due(leaf, now()) {
				continue
			}
			gone, err := s.Tree.RemoveRetired(ctx, leaf.ID)
			if err != nil {
				s.Log.Warnw("latex: removing a released project failed", "node_id", leaf.ID, "error", err)
				res.Failed++
			} else if gone {
				res.Removed++
			}
			continue
		}
		// Nothing is created anywhere: the leaf's own id stands for the project at the provider, so the portal sees it as carried out.
		if leaf.Binding(Provider).ExternalID == leaf.ID {
			continue
		}
		if err := s.Tree.RecordExternalID(ctx, leaf.ID, leaf.ID); err != nil {
			s.Log.Warnw("latex: marking a project failed", "node_id", leaf.ID, "error", err)
			res.Failed++
			continue
		}
		res.Marked++
	}
	return res, nil
}

// due reports whether a retired leaf's grace period is over: GraceDays after the day after its end (aiaas.EndOf: its termination date, or the day before its release), the day the AI service deletes its part too.
func (s *Syncer) due(leaf model.Node, now time.Time) bool {
	if s.GraceDays <= 0 {
		return false
	}
	end, ok := aiaas.EndOf(leaf)
	if !ok {
		return false
	}
	return !now.Before(end.AddDate(0, 0, 1+s.GraceDays))
}

// Run passes over the tree right away, on every change and every Interval, until ctx ends.
func (s *Syncer) Run(ctx context.Context) {
	tree.RunLoop(ctx, s.Interval, s.Tree.Changes(), nil, func(ctx context.Context) {
		res, err := s.Pass(ctx)
		if err != nil {
			s.Log.Warnw("latex: pass failed", "error", err)
			return
		}
		if res.Marked > 0 || res.Removed > 0 || res.Failed > 0 {
			s.Log.Infow("latex: pass", "marked", res.Marked, "removed", res.Removed, "failed", res.Failed)
		}
	}, metrics.Loop("latex", s.Log))
}
