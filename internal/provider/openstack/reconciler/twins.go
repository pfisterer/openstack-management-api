package reconciler

import (
	"github.com/gophercloud/gophercloud/openstack/identity/v3/users"
	"github.com/pfisterer/openstack-management-api/internal/core/model"
	osclient "github.com/pfisterer/openstack-management-api/internal/provider/openstack/client"
)

// twinClient is the slice of the OpenStack client that the twin phase needs. Narrow and declared here, like grantClient, so the phase can be tested without a cloud.
type twinClient interface {
	ListTwins() (map[string]osclient.Twin, error)
	FindUserInDomain(name, domainID string) (*users.User, error)
	MirrorTwin(*users.User, osclient.Twin) (osclient.MirrorResult, error)
	DeleteTwin(osclient.Twin) error
	ListAppCredentials(userID string) ([]osclient.AppCredential, error)
	DeleteAppCredential(userID, id string) error
	TwinProjectIDs(userID string) (map[string]bool, error)
}

// loadTwins reads the robot twins once at the start of a pass, so that syncGroupMembers knows which group members are twins and leaves them to mirrorTwins. Does nothing unless twins are enabled, and never in a dry run. When the list cannot be read, twinsUnknown stays set for the pass: group sync then removes nobody (it could not tell a twin from a stranger) and the twin phase is skipped, so the next pass starts over.
func (r *Reconciler) loadTwins() {
	r.twinIDs = nil
	r.twinsUnknown = false
	r.twinList = nil
	if !r.cfg.Twins || r.cfg.DryRun || r.twins == nil {
		return
	}
	list, err := r.twins.ListTwins()
	if err != nil {
		r.twinsUnknown = true
		r.log.Warnw("Could not list robot twins, group sync keeps all members and the twin phase is skipped for this pass", "error", err)
		return
	}
	r.twinList = list
	r.twinIDs = make(map[string]struct{}, len(list))
	for _, t := range list {
		r.twinIDs[t.UserID] = struct{}{}
	}
}

// mirrorTwins runs after members and groups are in sync: every twin takes over the groups and member/reader roles of its person and is enabled exactly when its person is, its application credentials for projects on which it holds no role (deleted project, lost roles) are pruned, and a twin whose person no longer exists in the twin's domain is deleted together with its application credentials. A failing lookup never deletes (only a clean not-found does), and a failure on one twin is logged and does not stop the others. Pruning decides per project only, never per role, and deletes nothing when the mirroring or either listing failed, nor in a pass in which group membership is uncertain (prune is false, see membershipCertain): a group emptied by a bad import heals with the next one, but a deleted credential cannot be restored.
func (r *Reconciler) mirrorTwins(res *Counters, prune bool) {
	if r.twinsUnknown || len(r.twinList) == 0 {
		return
	}
	if !prune {
		r.log.Warnw("Group membership is uncertain in this pass (a role provider answer is missing or empty), mirroring robot twins without pruning their application credentials")
	}
	for _, twin := range r.twinList {
		// In the twin's own domain only: the twin was made there for the person found there, and a namesake in another domain is somebody else.
		person, err := r.twins.FindUserInDomain(twin.Email, twin.DomainID)
		if err != nil {
			r.log.Warnw("Could not look up the person of a robot twin, leaving the twin as it is", "email", twin.Email, "error", err)
			continue
		}
		if person == nil {
			if err := r.twins.DeleteTwin(twin); err != nil {
				r.log.Warnw("Could not delete the robot twin of a vanished person", "email", twin.Email, "twin_user_id", twin.UserID, "error", err)
				continue
			}
			r.log.Infow("Deleted robot twin of a vanished person", "email", twin.Email, "twin_user_id", twin.UserID)
			res.TwinsDeleted++
			continue
		}
		m, err := r.twins.MirrorTwin(person, twin)
		if err != nil {
			r.log.Warnw("Could not mirror robot twin", "email", twin.Email, "twin_user_id", twin.UserID, "error", err)
			continue
		}
		if m != (osclient.MirrorResult{}) {
			r.log.Infow("Mirrored robot twin", "email", twin.Email, "groups_added", m.GroupsAdded, "groups_removed", m.GroupsRemoved, "roles_added", m.RolesAdded, "roles_removed", m.RolesRemoved, "enabled_changed", m.EnabledChanged)
		}
		res.TwinsMirrored++
		if prune {
			r.pruneTwinCredentials(twin, res)
		}
	}
}

// pruneTwinCredentials deletes the application credentials of the twin whose project the twin holds no role on. Fail safe: when either listing fails nothing is deleted, and a failing delete does not stop the others. Credentials without a project are left alone.
func (r *Reconciler) pruneTwinCredentials(twin osclient.Twin, res *Counters) {
	creds, err := r.twins.ListAppCredentials(twin.UserID)
	if err != nil {
		r.log.Warnw("Could not list application credentials of robot twin, not pruning", "email", twin.Email, "twin_user_id", twin.UserID, "error", err)
		return
	}
	if len(creds) == 0 {
		return
	}
	projects, err := r.twins.TwinProjectIDs(twin.UserID)
	if err != nil {
		r.log.Warnw("Could not list role assignments of robot twin, not pruning", "email", twin.Email, "twin_user_id", twin.UserID, "error", err)
		return
	}
	for _, c := range creds {
		if c.ProjectID == "" || projects[c.ProjectID] {
			continue
		}
		if err := r.twins.DeleteAppCredential(twin.UserID, c.ID); err != nil && !osclient.IsNotFound(err) {
			r.log.Warnw("Could not delete application credential of robot twin", "email", twin.Email, "credential_id", c.ID, "project_id", c.ProjectID, "error", err)
			continue
		}
		r.log.Infow("Deleted application credential of robot twin without a role on its project", "email", twin.Email, "credential_id", c.ID, "project_id", c.ProjectID)
		res.TwinCredentialsPruned++
	}
}

// membershipCertain reports whether every group token the active leaves reference has a known answer in this pass's groupMembers (from syncGroups), the same condition under which sweepS3Keys takes keys back, and none of them is in unresolved (a member lookup or the listing of the Keystone group failed, so the Keystone group may lack people who belong in it). Without group tokens it is true; with tokens but no role provider it is false.
func (r *Reconciler) membershipCertain(activeLeaves []model.Node, groupMembers map[string]map[string]struct{}, unresolved map[string]struct{}) bool {
	tokens := collectGroupTokens(activeLeaves)
	if len(tokens) == 0 {
		return true
	}
	if r.roleProvider == nil {
		return false
	}
	for token := range tokens {
		if _, ok := groupMembers[token]; !ok {
			return false
		}
		if _, bad := unresolved[token]; bad {
			return false
		}
	}
	return true
}
