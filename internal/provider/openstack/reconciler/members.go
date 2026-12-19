package reconciler

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/gophercloud/gophercloud/openstack/identity/v3/groups"
	"github.com/gophercloud/gophercloud/openstack/identity/v3/users"
	"github.com/pfisterer/openstack-management-api/internal/core/model"
	"github.com/pfisterer/openstack-management-api/internal/core/roles"

	"github.com/pfisterer/openstack-management-api/internal/common"
	osclient "github.com/pfisterer/openstack-management-api/internal/provider/openstack/client"
)

// pruneOrphanedUsers finds auto-created Keystone users that have no project role
// assignments and deletes them. Non-fatal: errors for individual users are logged
// but do not abort the reconciliation run.
// pruneOrphanedUsers deletes the accounts this service created that hold no
// project role any more.
//
// Switched off by default (Config.DeleteOrphanedUsers), because "no role" is
// only what the service user can SEE. With admin limited to its own domain —
// the setup on both clouds, where svc-os-mgt is admin on dhbw-managed only —
// Keystone hides the role assignments on projects in other domains. An
// account that still has a role elsewhere, granted by someone else, then
// looks orphaned and is deleted, and the person loses that access too. It
// happened on staging (2026-10-07): an account whose only role was on a
// project in the default domain was deleted as soon as the service user
// switched to domain-limited admin.
//
// Keeping such an account costs nothing: without a role it reaches nothing,
// and the next SSO login would bring it back anyway. Turn it on only where
// the service user sees every assignment (system or cloud-wide admin).
func (r *Reconciler) pruneOrphanedUsers(res *Counters) {
	if r.osClient == nil {
		return
	}

	orphans, err := r.osClient.CollectOrphanedManagedUsers()
	if err != nil {
		r.log.Warnw("Could not collect orphaned managed users, skipping cleanup", "error", err)
		return
	}

	for _, u := range orphans {
		r.log.Infow("Deleting orphaned managed user (no project memberships)",
			"user_id", u.ID, "name", u.Name, "dry_run", r.cfg.DryRun)
		if r.cfg.DryRun {
			res.OrphanedUsersRemoved++
			continue
		}
		if err := r.osClient.DeleteUser(u.ID); err != nil {
			r.log.Warnw("Failed to delete orphaned managed user",
				"user_id", u.ID, "name", u.Name, "error", err)
			continue
		}
		res.OrphanedUsersRemoved++
	}
}

// buildDesiredMembers extracts the intended OpenStack role assignments from a leaf.
// Only user: tokens are processed — group: tokens have no direct Keystone equivalent.
// The owner receives osclient.OwnerKeystoneRole; AuthorizedUsers the Keystone role of their role in the tree (osclient.KeystoneRole).
func buildDesiredMembers(leaf model.Node) []osclient.DesiredMember {
	desired := make([]osclient.DesiredMember, 0, 1+len(leaf.AuthorizedUsers))
	if email := leaf.OwnerEmail(); email != "" {
		desired = append(desired, osclient.DesiredMember{
			Email: email,
			// Was hardcoded "admin", which is cloud-wide in OpenStack's default
			// policy — see the note on OwnerKeystoneRole.
			RoleName: osclient.OwnerKeystoneRole,
			// This is the owner's own project, so it is the sensible landing
			// place for their dashboard session (only applied when they have no
			// default project yet).
			PrimaryProject: true,
		})
	}
	for _, au := range leaf.AuthorizedUsers {
		if email, ok := strings.CutPrefix(au.Token, "user:"); ok {
			desired = append(desired, osclient.DesiredMember{
				Email:    email,
				RoleName: osclient.KeystoneRole(au.Role),
			})
		}
	}
	return desired
}

// syncMembers reconciles the OpenStack project's user role assignments to match the
// leaf's owner and AuthorizedUsers. Non-fatal: errors are logged
// but do not interrupt the reconciliation run.
func (r *Reconciler) syncMembers(leaf model.Node, osProjectID string) {
	if r.cfg.DryRun {
		r.log.Debugw("Dry run: skipping member sync",
			"node_id", leaf.ID, "os_project_id", osProjectID)
		return
	}
	desired := buildDesiredMembers(leaf)
	var conflicts []osclient.PreseedConflict
	var memberSyncErr error
	conflicts, memberSyncErr = r.osClient.SyncProjectMembers(osProjectID, desired)
	if memberSyncErr != nil {
		r.log.Warnw("Member sync failed",
			"node_id", leaf.ID, "os_project_id", osProjectID, "error", memberSyncErr)
	}
	r.recordPreseedConflicts(conflicts)
}

// relationSeparator stands in for "#" in Keystone group names:
// group:wwi23seb#dozent becomes "<prefix>wwi23seb--dozent". A group ID that
// itself ends in "--<relation>" would read back as a relation; relation names
// are lowercase words, so that takes a deliberately odd group name.
const relationSeparator = "--"

// keystoneGroupName is the Keystone group a group token is provisioned as.
// Plain groups keep the name they always had, so no existing group is renamed.
func keystoneGroupName(prefix, token string) string {
	group, relation := roles.SplitGroupToken(token)
	name := prefix + strings.TrimPrefix(group, common.GroupPrefix)
	if relation != roles.RelationMember {
		name += relationSeparator + relation
	}
	return name
}

// groupTokenForKeystoneName maps a Keystone group found on an imported project
// back to a token: one of ours (carrying the prefix) to the token it was
// provisioned for, a foreign one to "group:<name>" as before.
func groupTokenForKeystoneName(prefix, name string) string {
	base, ours := strings.CutPrefix(name, prefix)
	if !ours || prefix == "" {
		return common.GroupPrefix + name
	}
	if i := strings.LastIndex(base, relationSeparator); i > 0 {
		relation := base[i+len(relationSeparator):]
		if isRelationName(relation) {
			return roles.JoinGroupToken(common.GroupPrefix+base[:i], relation)
		}
	}
	return common.GroupPrefix + base
}

// isRelationName matches the role-provider's rule for relation names.
func isRelationName(s string) bool {
	if s == "" || s[0] < 'a' || s[0] > 'z' {
		return false
	}
	for _, c := range s {
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
			return false
		}
	}
	return true
}

// managedGroupDescription is the description every Keystone group this service creates carries, and what tells it apart from a foreign group of the same name.
const managedGroupDescription = osclient.ManagedGroupDescription

// isManagedGroup reports whether a Keystone group is one this service created and may therefore manage.
func isManagedGroup(g *groups.Group) bool {
	return g != nil && g.Description == managedGroupDescription
}

// ValidateGroupPrefix refuses an empty RECONCILER_GROUP_PREFIX at startup. The prefix is what keeps the groups this service creates apart from everyone else's; without it "group:admins" would be the Keystone group "admins".
func ValidateGroupPrefix(prefix string) error {
	if strings.TrimSpace(prefix) == "" {
		return fmt.Errorf("RECONCILER_GROUP_PREFIX must not be empty: it keeps the Keystone groups of this service apart from all others")
	}
	return nil
}

// collectGroupTokens returns the set of unique group: tokens referenced by any
// AuthorizedUsers entry across the given leaves.
func collectGroupTokens(leaves []model.Node) map[string]struct{} {
	tokens := make(map[string]struct{})
	for _, leaf := range leaves {
		for _, au := range leaf.AuthorizedUsers {
			if strings.HasPrefix(au.Token, "group:") {
				tokens[au.Token] = struct{}{}
			}
		}
	}
	return tokens
}

// syncGroups ensures a Keystone group exists for every group: token referenced
// in active leaves, populates each group's membership from the role provider,
// and returns a map of groupToken → Keystone group ID for use in project assignment.
// Non-fatal: errors for individual groups are logged but do not abort the run.
//
// A third result lists the group tokens whose Keystone side was not resolved completely in this pass (a member lookup failed other than by a pre-seeding conflict, or the group's users could not be listed): the group is then missing people who belong in it, which membershipCertain treats as uncertain so that no application credential is pruned on it. That answer is separate from the one for the sweep.
//
// It also returns the role provider's answer per group token, the emails in lower case, from the very query that fills the Keystone group: what sweepS3Keys decides by. A token is missing when that answer is unknown: the role provider failed for it or there is none, it answered with an empty member list (a bad sync-source import can empty a group, and a deleted key cannot be restored), or the Keystone group could not be looked up or created, is not ours, or was not created in a dry run.
func (r *Reconciler) syncGroups(ctx context.Context, activeLeaves []model.Node, res *Counters) (map[string]string, map[string]map[string]struct{}, map[string]struct{}) {
	if r.osClient == nil {
		return nil, nil, nil
	}

	groupTokens := collectGroupTokens(activeLeaves)
	groupTokenToOSID := make(map[string]string, len(groupTokens))
	groupMembers := make(map[string]map[string]struct{}, len(groupTokens))
	unresolved := make(map[string]struct{})

	for token := range groupTokens {
		// Groups have no scope parent and carry no tags, so the prefix is what
		// marks them as ours and keeps them out of the way of foreign groups.
		osGroupName := keystoneGroupName(r.cfg.GroupPrefix, token)

		// Find or create the Keystone group.
		existing, err := r.osClient.FindGroupByName(osGroupName)
		if err != nil {
			r.log.Warnw("Could not look up OS group, skipping", "group", osGroupName, "error", err)
			continue
		}

		var groupID string
		if existing != nil {
			// A group of that name that this service did not create is somebody else's: syncing it would replace its members with those of the role-provider group and grant it roles on our projects. The prefix alone does not make it ours — an operator may have used the same name.
			if !isManagedGroup(existing) {
				r.log.Warnw("Keystone group of that name is not managed by this service, leaving it alone", "group", osGroupName, "group_id", existing.ID, "description", existing.Description)
				continue
			}
			groupID = existing.ID
		} else {
			r.log.Infow("Creating OS group", "group", osGroupName, "dry_run", r.cfg.DryRun)
			if r.cfg.DryRun {
				res.GroupsCreated++
				continue
			}
			created, err := r.osClient.CreateGroup(osGroupName, managedGroupDescription)
			if err != nil {
				r.log.Warnw("Failed to create OS group", "group", osGroupName, "error", err)
				continue
			}
			groupID = created.ID
			res.GroupsCreated++
		}

		groupTokenToOSID[token] = groupID

		// Sync group memberships when a role provider is available.
		if r.roleProvider != nil {
			members, ok, resolved := r.syncGroupMembers(ctx, token, osGroupName, groupID, res)
			if ok {
				groupMembers[token] = members
			}
			if !resolved {
				unresolved[token] = struct{}{}
			}
		}
	}

	return groupTokenToOSID, groupMembers, unresolved
}

// syncGroupMembers reconciles the Keystone group's user list against the users
// returned by the role provider for that group token.
// Non-fatal: errors for individual users are logged and skipped.
//
// It returns the role provider's answer as a set of emails in lower case, and false when that answer is unknown for the sweep: the role provider did not answer, or answered with an empty member list, which is logged once as a warning. The Keystone group is synced to an empty answer all the same (that heals itself with the next import). A known answer counts even when the Keystone side of the sync fails afterwards: it is who is in the group.
func (r *Reconciler) syncGroupMembers(ctx context.Context, groupToken, groupName, groupID string, res *Counters) (map[string]struct{}, bool, bool) {
	desiredEmails, err := r.roleProvider.GetGroupUsers(ctx, groupToken)
	if err != nil {
		r.log.Warnw("Could not fetch group users from role provider",
			"group", groupName, "error", err)
		return nil, false, false
	}
	known := len(desiredEmails) > 0
	if !known {
		r.log.Warnw("Role provider answered with an empty member list, keeping the S3 keys of the group",
			"group", groupName)
	}
	members := make(map[string]struct{}, len(desiredEmails))
	for _, email := range desiredEmails {
		members[normalizeEmail(email)] = struct{}{}
	}

	// Resolve desired emails to Keystone user IDs, creating accounts as needed.
	desiredUserIDs := make(map[string]struct{}, len(desiredEmails))
	resolved := true
	for _, email := range desiredEmails {
		if r.cfg.DryRun {
			r.log.Debugw("Dry run: would ensure group member", "group", groupName, "email", email)
			continue
		}
		user, err := r.members.FindOrCreateUser(email)
		if err != nil {
			var conflict *osclient.PreseedConflict
			if errors.As(err, &conflict) {
				r.log.Warnw("Pre-seeding conflict — group membership NOT set",
					"group", groupName, "email", email, "reason", conflict.Reason)
				r.recordPreseedConflicts([]osclient.PreseedConflict{*conflict})
			} else {
				resolved = false
				r.log.Warnw("Could not find/create user for group membership",
					"group", groupName, "email", email, "error", err)
			}
			continue
		}
		desiredUserIDs[user.ID] = struct{}{}
	}

	if r.cfg.DryRun {
		res.GroupsSynced++
		return members, known, resolved
	}

	// Fetch current group members.
	currentUserIDs, err := r.members.ListGroupUsers(groupID)
	if err != nil {
		r.log.Warnw("Could not list current group members, skipping sync",
			"group", groupName, "group_id", groupID, "error", err)
		return members, known, false
	}
	currentSet := make(map[string]struct{}, len(currentUserIDs))
	for _, id := range currentUserIDs {
		currentSet[id] = struct{}{}
	}

	// Add missing members.
	for id := range desiredUserIDs {
		if _, ok := currentSet[id]; ok {
			continue
		}
		if err := r.members.AddUserToGroup(groupID, id); err != nil {
			// A member who should be in the group and is not holds no role through it this pass; their twin would follow and lose its credentials for good, so the pass must not prune.
			resolved = false
			r.log.Warnw("Failed to add user to group",
				"group", groupName, "user_id", id, "error", err)
		} else {
			r.log.Infow("Added user to group", "group", groupName, "user_id", id)
		}
	}

	r.removeStaleGroupMembers(r.members, groupID, groupName, currentSet, desiredUserIDs)

	res.GroupsSynced++
	return members, known, resolved
}

// syncGroupAssignments reconciles the Keystone group role assignments for a
// single project based on the group: tokens in the leaf's AuthorizedUsers.
// Non-fatal: errors are logged and skipped.
func (r *Reconciler) syncGroupAssignments(leaf model.Node, osProjectID string, groupTokenToOSID map[string]string) {
	if r.osClient == nil || r.cfg.DryRun {
		if r.cfg.DryRun {
			r.log.Debugw("Dry run: skipping group assignment sync",
				"node_id", leaf.ID, "os_project_id", osProjectID)
		}
		return
	}

	// Build desired group assignments for this leaf. A group of the leaf whose
	// Keystone group this pass could not look up leaves the desired set
	// incomplete; the cleanup below would then remove that group's access, so
	// the leaf waits for the next pass instead.
	type desired struct{ groupID, roleName string }
	var desiredList []desired
	for _, au := range leaf.AuthorizedUsers {
		if !strings.HasPrefix(au.Token, common.GroupPrefix) {
			continue
		}
		id, ok := groupTokenToOSID[au.Token]
		if !ok {
			r.log.Warnw("Group not resolved in this pass, skipping group assignment sync",
				"node_id", leaf.ID, "group", au.Token)
			return
		}
		desiredList = append(desiredList, desired{groupID: id, roleName: osclient.KeystoneRole(au.Role)})
	}
	// External groups have no delegation token — add them by their OS group ID directly
	// so they are always preserved and never removed by the cleanup pass below.
	for _, eg := range leaf.Binding(osclient.Provider).ExternalGroupAssignments {
		desiredList = append(desiredList, desired{groupID: eg.GroupID, roleName: eg.Role})
	}

	// Build desired set: groupID → roleName.
	desiredSet := make(map[string]string, len(desiredList))
	for _, d := range desiredList {
		desiredSet[d.groupID] = d.roleName
	}

	// Fetch current group assignments for the project.
	current, err := r.osClient.ListProjectGroupRoles(osProjectID)
	if err != nil {
		r.log.Warnw("Could not list current group project roles, skipping group assignment sync",
			"node_id", leaf.ID, "os_project_id", osProjectID, "error", err)
		return
	}
	currentSet := make(map[string]string, len(current))     // groupID → roleName
	currentRoleIDs := make(map[string]string, len(current)) // groupID → roleID
	for _, c := range current {
		currentSet[c.GroupID] = c.RoleName
		currentRoleIDs[c.GroupID] = c.RoleID
	}

	// Add or update missing assignments.
	for groupID, roleName := range desiredSet {
		if cur, ok := currentSet[groupID]; ok && strings.EqualFold(cur, roleName) {
			continue // already correct
		}
		// Remove stale role if the group is assigned with a different role.
		if _, ok := currentSet[groupID]; ok {
			if err := r.osClient.UnassignGroupFromProject(osProjectID, groupID, currentRoleIDs[groupID]); err != nil {
				r.log.Warnw("Failed to remove stale group role from project",
					"group_id", groupID, "os_project_id", osProjectID, "error", err)
			}
		}
		role, err := r.osClient.FindRoleByName(roleName)
		if err != nil {
			r.log.Warnw("Role not found in OpenStack, skipping group assignment",
				"group_id", groupID, "role", roleName, "error", err)
			continue
		}
		if err := r.osClient.AssignGroupToProject(osProjectID, groupID, role.ID); err != nil {
			r.log.Warnw("Failed to assign group to project",
				"group_id", groupID, "role", roleName, "os_project_id", osProjectID, "error", err)
		} else {
			r.log.Infow("Assigned group to project",
				"group_id", groupID, "role", roleName, "os_project_id", osProjectID)
		}
	}

	// Remove group assignments no longer desired.
	for groupID, roleID := range currentRoleIDs {
		if _, keep := desiredSet[groupID]; keep {
			continue
		}
		if err := r.osClient.UnassignGroupFromProject(osProjectID, groupID, roleID); err != nil {
			r.log.Warnw("Failed to remove group from project",
				"group_id", groupID, "os_project_id", osProjectID, "error", err)
		} else {
			r.log.Infow("Removed group from project",
				"group_id", groupID, "os_project_id", osProjectID)
		}
	}
}

// groupMemberRemover is the part of the OpenStack client that removeStaleGroupMembers needs.
type groupMemberRemover interface {
	RemoveUserFromGroup(groupID, userID string) error
}

// memberClient is the part of the OpenStack client that syncGroupMembers needs. Tests substitute a fake.
type memberClient interface {
	groupMemberRemover
	FindOrCreateUser(email string) (*users.User, error)
	ListGroupUsers(groupID string) ([]string, error)
	AddUserToGroup(groupID, userID string) error
}

// removeStaleGroupMembers removes the users from a group that are no longer wanted in it. Robot twins are not in the wanted set by design: mirrorTwins owns their membership, so they are skipped. If the twins could not be listed this pass, nobody is removed, because a twin cannot be told from a stranger.
func (r *Reconciler) removeStaleGroupMembers(c groupMemberRemover, groupID, groupName string, current, desired map[string]struct{}) {
	for id := range current {
		if _, ok := desired[id]; ok {
			continue
		}
		if _, twin := r.twinIDs[id]; twin {
			continue
		}
		if r.twinsUnknown {
			r.log.Warnw("Twins unknown, not removing user from group", "group", groupName, "user_id", id)
			continue
		}
		if err := c.RemoveUserFromGroup(groupID, id); err != nil {
			r.log.Warnw("Failed to remove user from group",
				"group", groupName, "user_id", id, "error", err)
		} else {
			r.log.Infow("Removed user from group", "group", groupName, "user_id", id)
		}
	}
}
