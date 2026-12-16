package reconciler

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/gophercloud/gophercloud/openstack/identity/v3/projects"
	"github.com/pfisterer/openstack-management-api/internal/core/model"
	"github.com/pfisterer/openstack-management-api/internal/core/tree"
	osclient "github.com/pfisterer/openstack-management-api/internal/provider/openstack/client"
	"go.uber.org/zap"
)

// purgeClient is the part of OpenStack emptying a project needs; tests
// substitute a fake.
type purgeClient interface {
	ListProjectServers(projectID string) ([]osclient.ServerInfo, error)
	DeleteServer(id string) error
	ListProjectFloatingIPs(projectID string) ([]osclient.FloatingIPInfo, error)
	ReleaseFloatingIP(id string) error
	ListProjectBackups(projectID string) ([]osclient.Resource, error)
	DeleteBackup(id string) error
	ListProjectSnapshots(projectID string) ([]osclient.Resource, error)
	DeleteSnapshot(id string) error
	ListProjectVolumes(projectID string) ([]osclient.Resource, error)
	DeleteVolume(id string) error
	ListProjectImages(projectID string) ([]osclient.Resource, error)
	DeleteImage(id string) error
	ListProjectRouters(projectID string) ([]osclient.Resource, error)
	RemoveRouterInterface(routerID, portID string) error
	DeleteRouter(id string) error
	ListProjectPorts(projectID string) ([]osclient.Resource, error)
	DeletePort(id string) error
	ListProjectNetworks(projectID string) ([]osclient.Resource, error)
	DeleteNetwork(id string) error
	ListProjectSecurityGroups(projectID string) ([]osclient.Resource, error)
	DeleteSecurityGroup(id string) error
	DeleteProject(projectID string) error

	// Access, for the services that only work inside the project.
	ServiceUserID() (string, error)
	ListProjectMembers(projectID string) ([]osclient.ProjectRole, error)
	ListProjectGroupRoles(projectID string) ([]osclient.GroupProjectRole, error)
	RemoveProjectMember(projectID, userID, roleID string) error
	RevokeEC2Credentials(userID, projectID string) (int, error)
	UnassignGroupFromProject(projectID, groupID, roleID string) error
	AddProjectMember(projectID, userID, roleID string) error
	RoleIDByName(name string) (string, error)
	UpdateProject(projectID string, opts osclient.ProjectUpdateOpts) (*projects.Project, error)
}

// projectSession is what the services that only work inside the project
// offer (osclient.ProjectSession); tests substitute a fake.
type projectSession interface {
	ListClusters() ([]osclient.Resource, error)
	DeleteCluster(id string) error
	ListStacks() ([]osclient.Resource, error)
	DeleteStack(name, id string) error
	ListLeases() ([]osclient.Resource, error)
	DeleteLease(id string) error
	ListLoadBalancers() ([]osclient.Resource, error)
	DeleteLoadBalancer(id string) error
	HasDNS() bool
	ListZones() ([]osclient.Resource, error)
	DeleteZone(id string) error
	HasObjectStorage() bool
	ListBuckets() ([]osclient.Resource, error)
	EmptyBucket(name string, limit int) (int, bool, error)
	DeleteBucket(name string) error
	ListSecrets() ([]osclient.Resource, error)
	DeleteSecret(id string) error
	ListSecretContainers() ([]osclient.Resource, error)
	DeleteSecretContainer(id string) error
	UnemptiedServiceTypes() []string
}

// purgeRole is what the service user is given in a project it empties: Heat,
// Swift and Barbican need a token for the project itself, and deleting what
// others in it created (a colleague's secret, a stack) needs admin there.
const purgeRole = "admin"

// purgeOptions are the switches of one purge.
type purgeOptions struct {
	dryRun bool
	// dnsAndObjects deletes DNS zones and object storage. Off, they are only
	// reported and hold the project back: both exist only on production, so
	// they are switched on after a test there.
	dnsAndObjects bool
	// skip names stages that are passed over: what is in them stays behind.
	skip []string
}

// PurgeStages are the stages of emptying a project, in the order they run —
// what builds on other things goes first: a cluster owns a stack, a stack
// owns servers and load balancers, a load balancer holds a port. The names
// are what RECONCILER_PURGE_SKIP_STAGES takes.
var PurgeStages = []string{
	"clusters", "stacks", "leases", "load-balancers", "floating-ips", "servers",
	"backups", "snapshots", "volumes", "images", "dns-zones", "object-storage",
	"secret-containers", "secrets", "routers", "ports", "networks", "security-groups",
}

// ValidatePurgeSkipStages refuses a stage name it does not know — loudly at
// startup, rather than by quietly skipping nothing.
func ValidatePurgeSkipStages(names []string) error {
	for _, n := range names {
		if !slices.Contains(PurgeStages, n) {
			return fmt.Errorf("RECONCILER_PURGE_SKIP_STAGES: unknown stage %q, known are %s", n, strings.Join(PurgeStages, ", "))
		}
	}
	return nil
}

// purgeResult counts what one pass of emptying a project did.
type purgeResult struct {
	// deleted is true once the Keystone project itself is gone.
	deleted bool
	// stage names what the project is still waiting for: "access", a stage of
	// PurgeStages, "project" — or "refused".
	stage   string
	removed int
	// blocked says why the stage cannot finish, beyond waiting for OpenStack
	// to complete deletions it has started (Blocked*); detail names what.
	blocked, detail string
}

// Why emptying a project is held up, as shown to its owner. Empty means it
// is just waiting for OpenStack to finish what it was asked to delete.
const (
	// BlockedUnreachable: a service did not answer a listing (detail: kind).
	BlockedUnreachable = "unreachable"
	// BlockedFailed: something could not be deleted (detail: kind and name).
	BlockedFailed = "failed"
	// BlockedNotSwitchedOn: DNS zones or object storage are there and their
	// deleting is not switched on (detail: kind).
	BlockedNotSwitchedOn = "not_switched_on"
	// BlockedNoSession: signing in to the project failed.
	BlockedNoSession = "no_session"
)

// PurgeSteps are the steps of emptying a project in order, as counted for
// its owner: the way in, the stages not skipped, the project itself.
func PurgeSteps(skip []string) []string {
	steps := []string{"access"}
	for _, s := range PurgeStages {
		if !slices.Contains(skip, s) {
			steps = append(steps, s)
		}
	}
	return append(steps, "project")
}

// deletionDue decides whether a retired leaf's project is deleted now. The pending-deletion tag names a UTC date (deletionDay); the project is due from midnight UTC of that day.
func deletionDue(mode string, leaf model.Node, tags []string, pendingPrefix string, now time.Time) bool {
	requested := slices.Contains(leaf.Flags, model.FlagDeleteRequested)
	switch mode {
	case ReleasedDeleteOnRequest:
		return requested
	case ReleasedDeleteAfterGrace:
		if requested {
			return true
		}
		for _, t := range tags {
			if day, ok := strings.CutPrefix(t, pendingPrefix); ok {
				due, err := time.Parse(time.DateOnly, day)
				return err == nil && !now.UTC().Before(due)
			}
		}
		return false
	case ReleasedDeleteImmediately:
		return true
	}
	return false
}

// purgeRetiredProject empties the OpenStack project of a released or archived
// leaf and deletes it, then removes the leaf. Spread over passes: deleting is
// asynchronous in most services, and a stage only starts once the one before
// it is empty — volumes cannot go while servers still hold them, networks not
// while ports are on them. A pass does what it can and leaves the rest to the
// next one, so a project takes a few passes, and one that cannot be emptied
// (a protected image, a port somebody else put on its network) stays, named
// in the log on every pass, instead of being deleted with things left in it.
func (r *Reconciler) purgeRetiredProject(ctx context.Context, osProject osclient.ProjectInfo, leaf model.Node, res *Counters) {
	log := r.log.With("node_id", leaf.ID, "os_project_id", osProject.ID)
	open := func(id string) (projectSession, error) { return r.osClient.OpenProjectSession(id) }
	out := purgeProject(r.osClient, open, osProject, r.scopeParentID,
		purgeOptions{dryRun: r.cfg.DryRun, dnsAndObjects: r.cfg.PurgeDNSAndObjectStorage, skip: r.cfg.PurgeSkipStages}, log)
	res.ResourcesPurged += out.removed
	if !out.deleted {
		if out.stage != "refused" && !r.cfg.DryRun {
			res.PurgesPending++
			r.recordPurgeProgress(ctx, leaf.ID, out, log)
		}
		return
	}
	res.ProjectsDeleted++
	// What the project was granted outlives it in Neutron, Glance and Nova.
	revokeGrants(r.osClient, r.resources(), osProject.ID, r.cfg.DryRun, log)
	// The project is gone; the leaf goes with it. Should this fail, the next
	// pass finds the project missing and removes the leaf there.
	if _, err := r.nodes.RemoveRetired(ctx, leaf.ID); err != nil {
		log.Warnw("Purge: project deleted, but the leaf could not be removed", "error", err)
		return
	}
	res.ReleasedLeavesRemoved++
}

// recordPurgeProgress reports where emptying the project stands; the tree
// keeps the running total and skips a report that changes nothing.
func (r *Reconciler) recordPurgeProgress(ctx context.Context, leafID string, out purgeResult, log *zap.SugaredLogger) {
	steps := PurgeSteps(r.cfg.PurgeSkipStages)
	report := tree.PurgeReport{
		Step: out.stage, Index: slices.Index(steps, out.stage) + 1, Steps: len(steps),
		Blocked: out.blocked, Detail: out.detail, Removed: out.removed,
	}
	if err := r.nodes.RecordPurgeProgress(ctx, leafID, report); err != nil {
		log.Warnw("Purge: could not record the progress", "error", err)
	}
}

func purgeProject(c purgeClient, open func(string) (projectSession, error), project osclient.ProjectInfo, scopeParentID string, o purgeOptions, log *zap.SugaredLogger) purgeResult {
	projectID := project.ID
	if projectID == "" || projectID == scopeParentID {
		log.Errorw("Purge refused: not a project that may be deleted", "scope_parent_id", scopeParentID)
		return purgeResult{stage: "refused"}
	}
	p := purger{c: c, projectID: projectID, dryRun: o.dryRun, log: log}

	// First the way in: nobody else in the project, the service user in it,
	// the project enabled — a token for a disabled project is refused.
	if !p.access(project) {
		log.Infow("Purge: waiting for a stage to empty", "stage", "access", "dry_run", o.dryRun)
		return p.result("access")
	}
	var s projectSession
	if !o.dryRun {
		var err error
		if s, err = open(projectID); err != nil {
			log.Warnw("Purge: could not sign in to the project, nothing deleted", "error", err)
			p.block(BlockedNoSession, "")
			return p.result("access")
		}
		if left := s.UnemptiedServiceTypes(); len(left) > 0 {
			log.Warnw("Purge: the cloud offers services whose resources are not emptied and may be left behind", "service_types", left)
		}
	}
	// scoped is a stage over a service of the project session. The session is the project's, but a listing is checked against the project all the same.
	scoped := func(kind string, list func() ([]osclient.Resource, error), del func(osclient.Resource) error) func() bool {
		return func() bool {
			if s == nil {
				return true // dry run: no session to look with
			}
			return p.stage(kind, list, waiting, del)
		}
	}
	reportOnly := func(kind string, has func() bool, list func() ([]osclient.Resource, error), stage func() bool) func() bool {
		return func() bool {
			if s == nil || !has() {
				return true
			}
			if o.dnsAndObjects {
				return stage()
			}
			items, err := list()
			if err != nil {
				p.listFailed(kind, err)
				return false
			}
			for _, it := range items {
				log.Warnw("Purge: would delete, but deleting this kind is not switched on (RECONCILER_PURGE_DNS_AND_OBJECT_STORAGE) — the project is kept", "kind", kind, "id", it.ID, "name", it.Name)
			}
			if len(items) > 0 {
				p.block(BlockedNotSwitchedOn, kind)
			}
			return len(items) == 0
		}
	}

	// One stage per pass at most; each returns false while it still has work.
	stages := map[string]func() bool{
		"clusters": scoped("cluster", func() ([]osclient.Resource, error) { return s.ListClusters() },
			func(r osclient.Resource) error { return s.DeleteCluster(r.ID) }),
		"stacks": scoped("stack", func() ([]osclient.Resource, error) { return s.ListStacks() },
			func(r osclient.Resource) error { return s.DeleteStack(r.Name, r.ID) }),
		"leases": scoped("lease", func() ([]osclient.Resource, error) { return s.ListLeases() },
			func(r osclient.Resource) error { return s.DeleteLease(r.ID) }),
		"load-balancers": scoped("load balancer", func() ([]osclient.Resource, error) { return s.ListLoadBalancers() },
			func(r osclient.Resource) error { return s.DeleteLoadBalancer(r.ID) }),
		"floating-ips": p.floatingIPs,
		"servers":      p.servers,
		"backups":      p.simple("backup", c.ListProjectBackups, c.DeleteBackup),
		"snapshots":    p.simple("snapshot", c.ListProjectSnapshots, c.DeleteSnapshot),
		"volumes":      p.simple("volume", c.ListProjectVolumes, c.DeleteVolume),
		"images":       p.simple("image", c.ListProjectImages, c.DeleteImage),
		"dns-zones": reportOnly("DNS zone", func() bool { return s.HasDNS() }, func() ([]osclient.Resource, error) { return s.ListZones() },
			scoped("DNS zone", func() ([]osclient.Resource, error) { return s.ListZones() },
				func(r osclient.Resource) error { return s.DeleteZone(r.ID) })),
		"object-storage": reportOnly("object storage container", func() bool { return s.HasObjectStorage() },
			func() ([]osclient.Resource, error) { return s.ListBuckets() }, func() bool { return p.buckets(s) }),
		"secret-containers": scoped("secret container", func() ([]osclient.Resource, error) { return s.ListSecretContainers() },
			func(r osclient.Resource) error { return s.DeleteSecretContainer(r.ID) }),
		"secrets": scoped("secret", func() ([]osclient.Resource, error) { return s.ListSecrets() },
			func(r osclient.Resource) error { return s.DeleteSecret(r.ID) }),
		"routers":         p.routers,
		"ports":           p.ports,
		"networks":        p.simple("network", c.ListProjectNetworks, c.DeleteNetwork),
		"security-groups": p.securityGroups,
	}
	for _, name := range PurgeStages {
		// A stage whose service is broken for good would hold every project
		// back; skipped, the project is deleted and whatever the stage would
		// have removed stays behind without an owner.
		if slices.Contains(o.skip, name) {
			log.Warnw("Purge: stage skipped (RECONCILER_PURGE_SKIP_STAGES), anything in it stays behind", "stage", name)
			continue
		}
		if !stages[name]() {
			log.Infow("Purge: waiting for a stage to empty", "stage", name, "removed", p.removed, "dry_run", o.dryRun)
			return p.result(name)
		}
	}
	if o.dryRun {
		log.Infow("Dry run: would delete the emptied project")
		return purgeResult{stage: "project"}
	}
	if err := c.DeleteProject(projectID); err != nil {
		log.Warnw("Purge: could not delete the emptied project", "error", err)
		p.block(BlockedFailed, "project")
		return p.result("project")
	}
	log.Infow("Purge: project deleted")
	p.removeDefaultSecurityGroups()
	return purgeResult{deleted: true, removed: p.removed}
}

// access prepares the project for the services that only work inside it:
// every user and group role in it is removed — from here on nobody but the
// service user gets in —, the service user is given purgeRole, and the project
// is enabled again, since a token for a disabled one is refused. Reports
// whether all of that is in place.
func (p *purger) access(project osclient.ProjectInfo) bool {
	self, err := p.c.ServiceUserID()
	if err != nil {
		p.log.Warnw("Purge: could not tell the service user's ID", "error", err)
		p.block(BlockedUnreachable, "identity")
		return false
	}
	roleID, err := p.c.RoleIDByName(purgeRole)
	if err != nil {
		p.log.Warnw("Purge: could not find the role", "role", purgeRole, "error", err)
		p.block(BlockedUnreachable, "identity")
		return false
	}
	ready := true

	members, err := p.c.ListProjectMembers(p.projectID)
	if err != nil {
		p.log.Warnw("Purge: could not list the members", "error", err)
		p.block(BlockedUnreachable, "identity")
		return false
	}
	hasSelf := false
	for _, m := range members {
		if m.UserID == "" {
			continue // a group's, listed below
		}
		if m.UserID == self {
			hasSelf = hasSelf || m.RoleID == roleID
			continue
		}
		ready = false
		p.do("member", m.UserID, m.RoleName, func() error {
			if err := p.c.RemoveProjectMember(p.projectID, m.UserID, m.RoleID); err != nil {
				return err
			}
			// Their S3 keys of this project end with their access, right away. A failure is logged and not a reason to hold the purge up: the project's keys are gone with the project in any case, and those created in the portal are taken back by the sweep of retired projects (sweepS3Keys) on the next pass while the leaf remains.
			if _, err := p.c.RevokeEC2Credentials(m.UserID, p.projectID); err != nil {
				p.log.Warnw("Purge: could not revoke EC2 credentials", "user_id", m.UserID, "error", err)
			}
			return nil
		})
	}
	groups, err := p.c.ListProjectGroupRoles(p.projectID)
	if err != nil {
		p.log.Warnw("Purge: could not list the group roles", "error", err)
		p.block(BlockedUnreachable, "identity")
		return false
	}
	for _, g := range groups {
		ready = false
		p.do("group role", g.GroupID, g.RoleName, func() error { return p.c.UnassignGroupFromProject(p.projectID, g.GroupID, g.RoleID) })
	}
	if !hasSelf {
		if p.dryRun {
			p.log.Infow("Dry run: would give the service user a role in the project", "role", purgeRole)
		} else if err := p.c.AddProjectMember(p.projectID, self, roleID); err != nil {
			p.log.Warnw("Purge: could not give the service user a role in the project", "role", purgeRole, "error", err)
			p.block(BlockedFailed, "role "+purgeRole)
			return false
		}
	}
	if !project.Enabled {
		if p.dryRun {
			p.log.Infow("Dry run: would enable the project to sign in to it")
		} else {
			enabled := true
			opts := osclient.ProjectUpdateOpts{}
			opts.Enabled = &enabled
			if _, err := p.c.UpdateProject(p.projectID, opts); err != nil {
				p.log.Warnw("Purge: could not enable the project", "error", err)
				p.block(BlockedFailed, "project")
				return false
			}
		}
	}
	// Members just removed are checked again next pass before anything is
	// deleted with the project open; the service user's role and the enable
	// count as done once the calls went through.
	return ready || p.dryRun
}

// stage lists one kind of the project's resources and deletes them. classify says of each item whether it is deleted and whether it holds the stage: one already in deletion is not asked again but holds it until it is gone, one that stays for good (a DHCP port, the "default" security group) does neither. Reports whether the stage is empty.
func (p *purger) stage(kind string, list func() ([]osclient.Resource, error), classify func(osclient.Resource) (remove, holds bool), del func(osclient.Resource) error) bool {
	items, err := list()
	if err != nil {
		p.listFailed(kind, err)
		return false
	}
	left := 0
	for _, it := range p.owned(kind, items) {
		remove, holds := classify(it)
		if holds {
			left++
		}
		if remove {
			p.do(kind, it.ID, it.Name, func() error { return del(it) })
		}
	}
	return left == 0
}

// waiting classifies for a stage whose items are deleted unless already on their way out (inDeletion), and all of them hold the stage.
func waiting(r osclient.Resource) (bool, bool) { return !inDeletion(r.Status), true }

// every classifies for a stage that deletes all of its items.
func every(osclient.Resource) (bool, bool) { return true, true }

// unless classifies for a stage that leaves the items keep says alone, for good: they neither are deleted nor hold the stage.
func unless(keep func(osclient.Resource) bool) func(osclient.Resource) (bool, bool) {
	return func(r osclient.Resource) (bool, bool) {
		if keep(r) {
			return false, false
		}
		return true, true
	}
}

// resources is what a listing of another type is, as the stage reads it.
func resources[T any](list []T, as func(T) osclient.Resource) []osclient.Resource {
	out := make([]osclient.Resource, 0, len(list))
	for _, it := range list {
		out = append(out, as(it))
	}
	return out
}

// serverResource and floatingIPResource read a server and a floating IP as a stage's resource; a floating IP is named by its address.
func serverResource(s osclient.ServerInfo) osclient.Resource {
	return osclient.Resource{ID: s.ID, Name: s.Name, Status: s.Status, ProjectID: s.ProjectID}
}

func floatingIPResource(ip osclient.FloatingIPInfo) osclient.Resource {
	return osclient.Resource{ID: ip.ID, Name: ip.Address, ProjectID: ip.ProjectID}
}

// objectsPerPass bounds how many objects one pass deletes, so a big bucket is
// spread over passes instead of holding one up.
const objectsPerPass = 500

// buckets empties and deletes the project's object storage containers.
func (p *purger) buckets(s projectSession) bool {
	items, err := s.ListBuckets()
	if err != nil {
		p.listFailed("object storage container", err)
		return false
	}
	budget := objectsPerPass
	for _, b := range items {
		if p.dryRun {
			p.log.Infow("Dry run: would empty and delete", "kind", "object storage container", "name", b.Name)
			continue
		}
		if budget <= 0 {
			break
		}
		n, empty, err := s.EmptyBucket(b.Name, budget)
		p.removed += n
		budget -= n
		if err != nil {
			p.log.Warnw("Purge: could not empty", "kind", "object storage container", "name", b.Name, "error", err)
			p.block(BlockedFailed, "object storage container "+b.Name)
			continue
		}
		if empty {
			p.do("object storage container", b.Name, b.Name, func() error { return s.DeleteBucket(b.Name) })
		}
	}
	return len(items) == 0
}

type purger struct {
	c         purgeClient
	projectID string
	dryRun    bool
	log       *zap.SugaredLogger
	removed   int
	// blocked and detail keep the first reason this pass could not finish
	// its stage (Blocked*).
	blocked, detail string
}

// block records why the stage is held up; the first reason of a pass counts.
func (p *purger) block(reason, detail string) {
	if p.blocked == "" {
		p.blocked, p.detail = reason, detail
	}
}

// listFailed logs and records a service that did not answer a listing.
func (p *purger) listFailed(kind string, err error) {
	p.log.Warnw("Purge: could not list", "kind", kind, "error", err)
	p.block(BlockedUnreachable, kind)
}

func (p *purger) result(stage string) purgeResult {
	return purgeResult{stage: stage, removed: p.removed, blocked: p.blocked, detail: p.detail}
}

// removeDefaultSecurityGroups deletes what Neutron keeps of a deleted
// project: its "default" security group. The last stage has to leave it —
// Neutron recreates it whenever the project's resources are listed — and once
// the project is gone nothing does. A failure leaves an empty group behind
// and is only logged.
func (p *purger) removeDefaultSecurityGroups() {
	p.stage("default security group", func() ([]osclient.Resource, error) { return p.c.ListProjectSecurityGroups(p.projectID) },
		unless(func(g osclient.Resource) bool { return g.Name != "default" }),
		func(g osclient.Resource) error { return p.c.DeleteSecurityGroup(g.ID) })
}

// owned keeps what belongs to the project (ownedBy).
func (p *purger) owned(kind string, items []osclient.Resource) []osclient.Resource {
	return ownedBy(p.log, kind, p.projectID, items, func(r osclient.Resource) (string, string) { return r.ID, r.ProjectID })
}

// ownedBy keeps the items that belong to the project, and says so loudly about anything else: a service that ignored the project filter must not turn into acting on somebody else's resources. identify gives an item's id and its project.
func ownedBy[T any](log *zap.SugaredLogger, kind, projectID string, items []T, identify func(T) (id, project string)) []T {
	var out []T
	for _, it := range items {
		if id, project := identify(it); project != projectID {
			log.Errorw("Listing returned a resource of another project — skipped", "kind", kind, "id", id, "its_project_id", project)
			continue
		}
		out = append(out, it)
	}
	return out
}

// do runs one deletion unless this is a dry run.
func (p *purger) do(kind, id, name string, fn func() error) {
	if p.dryRun {
		p.log.Infow("Dry run: would delete", "kind", kind, "id", id, "name", name)
		return
	}
	if err := fn(); err != nil {
		p.log.Warnw("Purge: could not delete", "kind", kind, "id", id, "name", name, "error", err)
		p.block(BlockedFailed, strings.TrimSpace(kind+" "+name))
		return
	}
	p.log.Infow("Purge: deleted", "kind", kind, "id", id, "name", name)
	p.removed++
}

// simple is a stage that lists and deletes one kind of resource of the client.
func (p *purger) simple(kind string, list func(string) ([]osclient.Resource, error), del func(string) error) func() bool {
	return func() bool {
		return p.stage(kind, func() ([]osclient.Resource, error) { return list(p.projectID) }, waiting, func(r osclient.Resource) error { return del(r.ID) })
	}
}

func (p *purger) floatingIPs() bool {
	return p.stage("floating IP", func() ([]osclient.Resource, error) {
		ips, err := p.c.ListProjectFloatingIPs(p.projectID)
		return resources(ips, floatingIPResource), err
	}, every, func(r osclient.Resource) error { return p.c.ReleaseFloatingIP(r.ID) })
}

// servers deletes the project's servers; one Nova has deleted, or soft-deleted and keeps for a while, is not asked again but holds the stage until it is gone.
func (p *purger) servers() bool {
	return p.stage("server", func() ([]osclient.Resource, error) {
		list, err := p.c.ListProjectServers(p.projectID)
		return resources(list, serverResource), err
	}, func(r osclient.Resource) (bool, bool) {
		return r.Status != "DELETED" && r.Status != "SOFT_DELETED", true
	}, func(r osclient.Resource) error { return p.c.DeleteServer(r.ID) })
}

// routers detaches every router from its subnets first — Neutron refuses to
// delete a router that still has interfaces.
func (p *purger) routers() bool {
	routers, err := p.c.ListProjectRouters(p.projectID)
	if err != nil {
		p.listFailed("router", err)
		return false
	}
	routers = p.owned("router", routers)
	if len(routers) == 0 {
		return true
	}
	ports, err := p.c.ListProjectPorts(p.projectID)
	if err != nil {
		p.listFailed("port", err)
		return false
	}
	for _, rt := range routers {
		for _, port := range ports {
			if port.DeviceID == rt.ID && strings.HasPrefix(port.DeviceOwner, "network:router_interface") {
				p.do("router interface", port.ID, rt.Name, func() error { return p.c.RemoveRouterInterface(rt.ID, port.ID) })
			}
		}
		p.do("router", rt.ID, rt.Name, func() error { return p.c.DeleteRouter(rt.ID) })
	}
	return false
}

// ports deletes what is left once servers and routers are gone — ports made
// by hand, or left over. DHCP ports belong to their network and go with it.
func (p *purger) ports() bool {
	return p.stage("port", func() ([]osclient.Resource, error) { return p.c.ListProjectPorts(p.projectID) },
		unless(func(port osclient.Resource) bool { return port.DeviceOwner == "network:dhcp" }),
		func(port osclient.Resource) error { return p.c.DeletePort(port.ID) })
}

// securityGroups deletes every group except "default": Neutron creates that
// one again whenever the project's groups are listed, so deleting it would
// never finish, and it holds nothing.
func (p *purger) securityGroups() bool {
	return p.stage("security group", func() ([]osclient.Resource, error) { return p.c.ListProjectSecurityGroups(p.projectID) },
		unless(func(g osclient.Resource) bool { return g.Name == "default" }),
		func(g osclient.Resource) error { return p.c.DeleteSecurityGroup(g.ID) })
}

// inDeletion: already on its way out, asking again only produces an error.
func inDeletion(status string) bool {
	switch strings.ToLower(status) {
	case "deleting", "pending_delete", "deleted":
		return true
	}
	return false
}

// Emptying a project takes a stage per pass, and most stages only finish once
// OpenStack has deleted in the background. At the normal interval that is half
// an hour for an ordinary project, so while one is being emptied the next pass
// comes after followUpDelay instead. At most maxFollowUps in a row: something
// that cannot be deleted must not turn into a pass every half minute for good —
// after that the normal interval takes over again.
const (
	followUpDelay = 30 * time.Second
	maxFollowUps  = 20
)

func (r *Reconciler) scheduleFollowUp(purgesPending int) {
	if purgesPending == 0 {
		r.followUps = 0
		return
	}
	if r.followUps >= maxFollowUps {
		return
	}
	r.followUps++
	time.AfterFunc(followUpDelay, r.Trigger)
}
