package aiaas

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/pfisterer/openstack-management-api/internal/common"
	"github.com/pfisterer/openstack-management-api/internal/core/model"
	"github.com/pfisterer/openstack-management-api/internal/core/tree"
	"github.com/pfisterer/openstack-management-api/internal/metrics"
	"go.uber.org/zap"
)

// Tree is what the syncer needs of the tree (tree.ProviderSync).
type Tree interface {
	Leaves(ctx context.Context, statuses []string) ([]model.Node, error)
	Budgets(ctx context.Context) (map[string]model.Node, error)
	RecordObservation(ctx context.Context, leafID, externalID string, o *tree.Observation) error
	RemoveRetired(ctx context.Context, leafID string) (bool, error)
	BlockedConsumption(ctx context.Context) (map[string][]string, error)
	Changes() <-chan struct{}
}

// Service is what the syncer needs of the AI service (Client).
type Service interface {
	List(ctx context.Context) ([]Status, error)
	Put(ctx context.Context, node string, p Project) (Status, error)
	Delete(ctx context.Context, node string) error
}

// Syncer carries the tree's projects out at the AI service, on an interval and whenever the tree changed.
type Syncer struct {
	Tree      Tree
	Service   Service
	Resources func() []common.Resource
	Interval  time.Duration
	// GraceDays: a project's Lab/AI part is deleted this many days after its end (see EndOf); 0 = never.
	GraceDays int
	Log       *zap.SugaredLogger
	now       func() time.Time
}

// Result is what one pass did.
type Result struct {
	Synced, Ended, Expired, Deleted, Removed, Orphans, Failed int
	// Blocked counts the projects carried out with no room beyond what they consumed, because a budget above them consumed its limit (BlockConsumption).
	Blocked int
}

// Run passes once right away and then on every tick and change until ctx ends (tree.RunLoop).
func (s *Syncer) Run(ctx context.Context) {
	tree.RunLoop(ctx, s.Interval, s.Tree.Changes(), nil, func(ctx context.Context) {
		res, err := s.Pass(ctx)
		if err != nil {
			s.Log.Warnw("aiaas: pass failed", "error", err)
		} else {
			s.Log.Infow("aiaas: pass complete", "synced", res.Synced, "ended", res.Ended, "expired", res.Expired, "deleted", res.Deleted, "removed", res.Removed, "orphans", res.Orphans, "failed", res.Failed, "blocked", res.Blocked)
		}
	}, metrics.Loop("aiaas_sync", s.Log))
}

var statuses = []string{model.StatusApproved, model.StatusChangePending, model.StatusReleased, model.StatusArchived}

// Pass brings the AI service in line with the tree:
//   - an approved project gets its project there, with its amounts, people and end;
//   - a released or archived one ends there (nobody can start any more) and is deleted when its deletion was requested or GraceDays after its release — then the leaf goes too, unless OpenStack still carries it out;
//   - GraceDays after an approved project's end (EndOf) its Lab/AI part is deleted there and not carried out again; the leaf and its cloud part stay. Until then the project carries the day (DeleteAt) for the warnings;
//   - a project there whose leaf is gone is deleted;
//   - a project below a budget that consumed its limit of a consumption resource in the window gets only what it consumed already (BlockConsumption), until the window moves on.
//
// What was used comes back as the leaf's in-use, per window resource.
func (s *Syncer) Pass(ctx context.Context) (Result, error) {
	var res Result
	leaves, err := s.Tree.Leaves(ctx, statuses)
	if err != nil {
		return res, err
	}
	remote, err := s.Service.List(ctx)
	if err != nil {
		return res, err
	}
	// The budgets, for the release maximums and the local storage per workspace each project inherits along its chain: loaded once per pass rather than per leaf.
	budgets, err := s.Tree.Budgets(ctx)
	if err != nil {
		return res, err
	}
	// Decided here, in the tree, and nowhere else: the AI service only gets smaller amounts. Without the answer the pass stops, rather than lifting a block for a pass.
	blocked, err := s.Tree.BlockedConsumption(ctx)
	if err != nil {
		return res, err
	}
	resources := s.Resources()
	now := time.Now
	if s.now != nil {
		now = s.now
	}
	there := map[string]bool{}
	for _, st := range remote {
		there[st.Node] = true
	}
	known := map[string]bool{}
	for _, leaf := range leaves {
		known[leaf.ID] = true
		retired := model.IsRetiredStatus(leaf.Status)
		at, planned := s.deleteAt(leaf)
		expired := planned && !now().Before(at)
		// A retired project goes for good when its deletion was requested or its grace period is over: its part here, then the leaf, unless OpenStack still carries it out.
		if retired && (expired || slices.Contains(leaf.Flags, model.FlagDeleteRequested)) {
			if there[leaf.ID] {
				if err := s.Service.Delete(ctx, leaf.ID); err != nil && !errors.Is(err, ErrNotFound) {
					s.Log.Warnw("aiaas: delete failed", "node_id", leaf.ID, "error", err)
					res.Failed++
					continue
				}
				res.Deleted++
			}
			if gone, err := s.Tree.RemoveRetired(ctx, leaf.ID); err != nil {
				s.Log.Warnw("aiaas: remove leaf failed", "node_id", leaf.ID, "error", err)
			} else if gone {
				res.Removed++
			}
			continue
		}
		if expired {
			if !there[leaf.ID] {
				continue // deleted on an earlier pass
			}
			if err := s.Service.Delete(ctx, leaf.ID); err != nil && !errors.Is(err, ErrNotFound) {
				s.Log.Warnw("aiaas: deleting an expired project failed", "node_id", leaf.ID, "error", err)
				res.Failed++
				continue
			}
			res.Expired++
			continue
		}
		p := ProjectFor(leaf, resources)
		if ids := blocked[leaf.ID]; len(ids) > 0 && !retired {
			p = BlockConsumption(p, leaf, ids, resources)
			res.Blocked++
		}
		chains := tree.BudgetChains(budgets, leaf)
		p.Release = ReleaseFor(chains)
		p.WorkspaceScratchGB = ScratchFor(chains)
		p.BatchPriority = BatchPriorityFor(chains)
		p.BatchJobs = BatchJobsFor(chains)
		if planned {
			p.DeleteAt = &at
		}
		if retired {
			// Ended the day before: the project stays, with its usage, but nobody starts in it.
			end := now().UTC().Truncate(24*time.Hour).AddDate(0, 0, -1)
			p.EndsAt = &end
			res.Ended++
		} else {
			res.Synced++
		}
		st, err := s.Service.Put(ctx, leaf.ID, p)
		if err != nil {
			s.Log.Warnw("aiaas: project not carried out", "node_id", leaf.ID, "error", err)
			res.Failed++
			continue
		}
		obs := &tree.Observation{InUse: InUseFrom(st, resources)}
		if err := s.Tree.RecordObservation(ctx, leaf.ID, st.Slug, obs); err != nil {
			s.Log.Warnw("aiaas: recording failed", "node_id", leaf.ID, "error", err)
		}
	}
	for _, st := range remote {
		if known[st.Node] {
			continue
		}
		if err := s.Service.Delete(ctx, st.Node); err != nil && !errors.Is(err, ErrNotFound) {
			s.Log.Warnw("aiaas: deleting a project without a leaf failed", "node_id", st.Node, "error", err)
			res.Failed++
			continue
		}
		res.Orphans++
	}
	return res, nil
}

// EndOf is the last day of a leaf's Lab/AI part: its termination date, or the day before it was released if that came first — a released project ends the day before (see Pass), so its part here is deleted GraceDays after the release day, the day OpenStack's pending-deletion tag names. false without either (a released leaf without a recorded release and without an end).
func EndOf(leaf model.Node) (time.Time, bool) {
	var end time.Time
	ok := false
	if leaf.TerminationDate != nil {
		end, ok = parseDay(*leaf.TerminationDate)
	}
	if model.IsRetiredStatus(leaf.Status) {
		for i := len(leaf.History) - 1; i >= 0; i-- {
			h := leaf.History[i]
			if h.StatusTo != model.StatusReleased {
				continue
			}
			if t, err := time.Parse(time.RFC3339, h.Timestamp); err == nil {
				day := t.UTC().Truncate(24*time.Hour).AddDate(0, 0, -1)
				if !ok || day.Before(end) {
					end, ok = day, true
				}
			}
			break
		}
	}
	return end.Truncate(24 * time.Hour), ok
}

// deleteAt is the day a leaf's Lab/AI part is deleted: GraceDays after the day after its end. false when it is not planned (no end, or GraceDays 0).
func (s *Syncer) deleteAt(leaf model.Node) (time.Time, bool) {
	if s.GraceDays <= 0 {
		return time.Time{}, false
	}
	end, ok := EndOf(leaf)
	if !ok {
		return time.Time{}, false
	}
	return end.AddDate(0, 0, 1+s.GraceDays), true
}
