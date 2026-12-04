// Package latex is the provider of the area LaTeX (common.AreaLaTeX): LaTeX in the browser on the Overleaf service. It carries nothing out — nothing is created anywhere. Access comes from the budgets, not from projects: whoever may request under a budget offering the area (inherited limits count) may use Overleaf, with the most generous compile time and the AI of those budgets; the Overleaf side asks per person through GET /v1/areas/latex/access (a service token of SERVICE_READ_TOKENS), behind the feature gate latex. LaTeX projects are no longer created; for the ones that still exist the deprecated GET /v1/areas/latex/projects stays, and the provider does in the tree what every provider does there: mark its projects as carried out (a binding, so the portal does not show them as being set up), and remove a released project once its deletion is due.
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
)

// The basic level: what a LaTeX project grants where it names no value (and what the catalogue presets).
const (
	DefaultCompileSeconds = 180
	DefaultAI             = 1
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

// Access is what one person may do in Overleaf, from the budgets they may request under (GET /v1/areas/latex/access): access at all, the longest compile run and the AI in the editor. No LaTeX project is needed any more: a budget offering the area is enough.
type Access struct {
	// Access is true when a budget in reach offers latex-compile-seconds (a value above 0, or unlimited).
	Access bool `json:"access"`
	// CompileSeconds is the most generous value over those budgets; unlimited (-1) counts as the catalogue's max. 0 without access.
	CompileSeconds int `json:"compile_seconds"`
	// AI is true when one of those budgets offers latex-ai as well. False without access.
	AI bool `json:"ai"`
}

// AccessOf is a person's Access from the budgets they may request under (tree.Service.BudgetsInReach: each with the limit that applies to it, inherited ones included, and its available_resources). A budget offers a resource the way the portal reads it under "Meine Ressourcen": in its available_resources (the root holds the whole catalogue, any other budget what its limit holds), with its value, unlimited or, at the root, unnamed taken as the catalogue's max. A withdrawn resource, or none in the catalogue, offers nothing.
func AccessOf(budgets []model.Node, resources []common.Resource) Access {
	compile, ok := resourceByID(resources, ResCompileSeconds)
	if !ok {
		return Access{}
	}
	ceiling := compile.Max
	if ceiling <= 0 {
		ceiling = max(compile.Default, DefaultCompileSeconds)
	}
	var out Access
	for _, b := range budgets {
		if secs, offered := offeredValue(b, ResCompileSeconds, ceiling); offered {
			out.Access = true
			out.CompileSeconds = max(out.CompileSeconds, secs)
		}
	}
	if !out.Access {
		return Access{}
	}
	if _, ok := resourceByID(resources, ResAI); ok {
		for _, b := range budgets {
			if _, offered := offeredValue(b, ResAI, 1); offered {
				out.AI = true
				break
			}
		}
	}
	return out
}

// offeredValue is what budget b offers of resource id: its value capped at ceiling, ceiling where it is unlimited (or, at the root, unnamed); offered is false when id is not in the budget's scope or its value is 0.
func offeredValue(b model.Node, id string, ceiling int) (int, bool) {
	if !slices.Contains(b.AvailableResources, id) {
		return 0, false
	}
	v, named := b.Limit[id]
	switch {
	case v > 0:
		return min(v, ceiling), true
	case v == common.UnlimitedQuota || !named:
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
