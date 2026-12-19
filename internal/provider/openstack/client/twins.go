package osclient

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"

	"github.com/gophercloud/gophercloud"
	"github.com/gophercloud/gophercloud/openstack/identity/v3/groups"
	"github.com/gophercloud/gophercloud/openstack/identity/v3/roles"
	"github.com/gophercloud/gophercloud/openstack/identity/v3/users"
	"github.com/gophercloud/gophercloud/pagination"
)

// TwinNameSuffix ends the name of every robot twin. The twin of "a@b.de" is "a@b.de:robot", so it sorts directly behind its person in every user list.
const TwinNameSuffix = ":robot"

// TwinDescription is the description of every robot twin.
const TwinDescription = "Robot-Zwilling für OpenStack-Zugangsdaten aus dem Self-Service; Rechte gespiegelt, nicht von Hand ändern."

// twinOfKey is the extra attribute on a twin that names the person it belongs to (the lower-case e-mail address).
const twinOfKey = "twin_of"

// twinRoles are the only roles a twin ever holds, and only on managed projects: a twin must never be more than a member of what its person is a member of.
var twinRoles = []string{"member", "reader"}

// Twin is the robot twin of one person: a local Keystone user in the person's domain whose group memberships and member/reader roles mirror the person's.
type Twin struct {
	UserID, Email, DomainID string
	Enabled                 bool
}

// MirrorResult counts what MirrorTwin changed.
type MirrorResult struct {
	GroupsAdded, GroupsRemoved, RolesAdded, RolesRemoved int
	EnabledChanged                                       bool
}

// TwinName is the Keystone name of the twin of the person with this e-mail address.
func TwinName(email string) string {
	return strings.ToLower(strings.TrimSpace(email)) + TwinNameSuffix
}

// TwinPassword derives the twin's password from a server-side key, so it is never stored and always the same for one person: the hex HMAC-SHA256 of "twin:" and the lower-case e-mail address.
func TwinPassword(key []byte, email string) string {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte("twin:" + strings.ToLower(strings.TrimSpace(email))))
	return hex.EncodeToString(mac.Sum(nil))
}

// IsTwin reports whether the user is a robot twin: its name ends in TwinNameSuffix and it carries the twin_of attribute. Both are required, so a person whose name merely ends in ":robot" is none.
func IsTwin(u *users.User) bool {
	if u == nil || !strings.HasSuffix(u.Name, TwinNameSuffix) {
		return false
	}
	of, _ := u.Extra[twinOfKey].(string)
	return of != ""
}

func newTwin(u *users.User) Twin {
	of, _ := u.Extra[twinOfKey].(string)
	return Twin{UserID: u.ID, Email: strings.ToLower(of), DomainID: u.DomainID, Enabled: u.Enabled}
}

// ListTwins returns all robot twins by the lower-case e-mail address of their person. It lists through foreignUserSvc, the project-scoped identity client: twins live in their person's domain, and a domain-scoped token would list only the service's own.
func (c *OpenStackClient) ListTwins() (map[string]Twin, error) {
	svc, err := c.foreignUserSvc()
	if err != nil {
		return nil, err
	}
	all, err := CollectIterator(NewPagerIterator(
		func() pagination.Pager { return users.List(svc, nil) },
		users.ExtractUsers,
	))
	if err != nil {
		return nil, fmt.Errorf("list users: %w", err)
	}
	out := map[string]Twin{}
	for i := range all {
		if IsTwin(&all[i]) {
			t := newTwin(&all[i])
			out[t.Email] = t
		}
	}
	return out, nil
}

// EnsureTwin returns the twin of the person, creating it in the person's domain when there is none. An existing twin keeps its password: SetTwinPassword is the way to change it. When two requests create the twin at once, Keystone refuses the second with 409 and that one takes the twin the first made.
func (c *OpenStackClient) EnsureTwin(person *users.User, email, password string) (Twin, error) {
	name := TwinName(email)
	existing, err := c.FindUserInDomain(name, person.DomainID)
	if err != nil {
		return Twin{}, fmt.Errorf("look up twin %q: %w", name, err)
	}
	if existing != nil {
		return verifiedTwin(existing, email)
	}
	created, err := users.Create(c.Identity, users.CreateOpts{
		Name:        name,
		DomainID:    person.DomainID,
		Enabled:     gophercloud.Enabled,
		Description: TwinDescription,
		Password:    password,
		Extra:       map[string]any{twinOfKey: strings.ToLower(strings.TrimSpace(email))},
		Options: map[users.Option]any{
			users.IgnoreChangePasswordUponFirstUse: true,
			users.IgnorePasswordExpiry:             true,
			users.IgnoreLockoutFailureAttempts:     true,
		},
	}).Extract()
	if isConflict(err) {
		existing, findErr := c.FindUserInDomain(name, person.DomainID)
		if findErr != nil || existing == nil {
			return Twin{}, fmt.Errorf("create twin %q: conflict, but not found afterwards: %v", name, findErr)
		}
		return verifiedTwin(existing, email)
	}
	if err != nil {
		return Twin{}, fmt.Errorf("create twin %q: %w", name, err)
	}
	c.log.Infow("Created robot twin", "name", name, "id", created.ID)
	return newTwin(created), nil
}

// verifiedTwin accepts a user found under the twin's name only if it really is the twin of this e-mail address: a squatter of that name (no twin_of, or one of another person) must never receive the person's groups, roles or a password.
func verifiedTwin(u *users.User, email string) (Twin, error) {
	if !IsTwin(u) || newTwin(u).Email != strings.ToLower(strings.TrimSpace(email)) {
		return Twin{}, fmt.Errorf("user %q (%s) has the name of a robot twin but is none for %q: refusing to use it", u.Name, u.ID, email)
	}
	return newTwin(u), nil
}

// SetTwinPassword sets the password of a twin.
func (c *OpenStackClient) SetTwinPassword(userID, password string) error {
	if _, err := users.Update(c.Identity, userID, users.UpdateOpts{Password: password}).Extract(); err != nil {
		return fmt.Errorf("set twin password %s: %w", userID, err)
	}
	return nil
}

// DeleteTwin removes a twin. A twin that is gone already is fine.
func (c *OpenStackClient) DeleteTwin(twin Twin) error {
	if err := ignoreNotFound(users.Delete(c.Identity, twin.UserID).ExtractErr()); err != nil {
		return fmt.Errorf("delete twin %s: %w", twin.UserID, err)
	}
	return nil
}

// MirrorTwin makes the twin hold what its person holds, within the twin's limits: it is in the same managed groups, and has the same member and reader roles directly on the same managed projects. Anything else the person has (groups of others, other roles, projects this service does not manage) is not copied, and anything of that kind the twin has is left alone. Roles the person holds through a group reach the twin through the group. The twin is also enabled exactly when its person is, so a disabled person's credentials stop working. A failing enabled update does not stop the group and role sync, so that a person who lost a project loses the twin's role there all the same: the error is recorded, the rest is done and the error is returned at the end with the result filled as far as it got. It refuses a missing person and empty ids before touching anything, because a listing by an empty user id would return the assignments of the whole cloud.
func (c *OpenStackClient) MirrorTwin(person *users.User, twin Twin) (MirrorResult, error) {
	var res MirrorResult
	if person == nil || person.ID == "" || twin.UserID == "" {
		return res, errors.New("mirror twin: the person and the twin need an id")
	}
	personUserID := person.ID

	var enabledErr error
	if twin.Enabled != person.Enabled {
		enabled := person.Enabled
		if _, err := users.Update(c.Identity, twin.UserID, users.UpdateOpts{Enabled: &enabled}).Extract(); err != nil {
			enabledErr = fmt.Errorf("set enabled=%t on twin %s: %w", enabled, twin.UserID, err)
		} else {
			res.EnabledChanged = true
		}
	}

	want, err := c.managedGroupIDs(personUserID)
	if err != nil {
		return res, err
	}
	have, err := c.managedGroupIDs(twin.UserID)
	if err != nil {
		return res, err
	}
	for id := range want {
		if !have[id] {
			if err := c.AddUserToGroup(id, twin.UserID); err != nil {
				return res, err
			}
			res.GroupsAdded++
		}
	}
	for id := range have {
		if !want[id] {
			if err := c.RemoveUserFromGroup(id, twin.UserID); err != nil {
				return res, err
			}
			res.GroupsRemoved++
		}
	}

	projects, err := CollectIterator(c.ListManagedProjects())
	if err != nil {
		return res, fmt.Errorf("list managed projects: %w", err)
	}
	managed := make(map[string]bool, len(projects))
	for _, p := range projects {
		managed[p.ID] = true
	}
	roleIDs := map[string]bool{}
	for _, name := range twinRoles {
		role, err := c.FindRoleByName(name)
		if err != nil {
			return res, err
		}
		roleIDs[role.ID] = true
	}
	wantRoles, err := c.directTwinRoles(personUserID, managed, roleIDs)
	if err != nil {
		return res, err
	}
	haveRoles, err := c.directTwinRoles(twin.UserID, managed, roleIDs)
	if err != nil {
		return res, err
	}
	for pr := range wantRoles {
		if !haveRoles[pr] {
			if err := c.AddProjectMember(pr[0], twin.UserID, pr[1]); err != nil {
				return res, err
			}
			res.RolesAdded++
		}
	}
	for pr := range haveRoles {
		if !wantRoles[pr] {
			if err := c.RemoveProjectMember(pr[0], twin.UserID, pr[1]); err != nil {
				return res, err
			}
			res.RolesRemoved++
		}
	}
	return res, enabledErr
}

// managedGroupIDs returns the managed groups the user is a member of.
func (c *OpenStackClient) managedGroupIDs(userID string) (map[string]bool, error) {
	if userID == "" {
		return nil, errors.New("list groups: empty user id")
	}
	all, err := CollectIterator(NewPagerIterator(
		func() pagination.Pager { return users.ListGroups(c.Identity, userID) },
		groups.ExtractGroups,
	))
	if err != nil {
		return nil, fmt.Errorf("list groups of user %s: %w", userID, err)
	}
	out := map[string]bool{}
	for _, g := range all {
		if c.managedGroupPrefix != "" && strings.HasPrefix(g.Name, c.managedGroupPrefix) && g.Description == ManagedGroupDescription {
			out[g.ID] = true
		}
	}
	return out, nil
}

// directTwinRoles returns the member and reader roles the user holds directly on managed projects, as {project id, role id}.
func (c *OpenStackClient) directTwinRoles(userID string, managed, roleIDs map[string]bool) (map[[2]string]bool, error) {
	if userID == "" {
		return nil, errors.New("list role assignments: empty user id")
	}
	iter := NewPagerIterator(
		func() pagination.Pager {
			return roles.ListAssignments(c.Identity, roles.ListAssignmentsOpts{UserID: userID})
		},
		roles.ExtractRoleAssignments,
	)
	out := map[[2]string]bool{}
	for {
		a, err := iter.Next()
		if err != nil {
			return nil, fmt.Errorf("list role assignments of user %s: %w", userID, err)
		}
		if a == nil {
			return out, nil
		}
		if managed[a.Scope.Project.ID] && roleIDs[a.Role.ID] {
			out[[2]string{a.Scope.Project.ID, a.Role.ID}] = true
		}
	}
}

// TwinProjectIDs returns the projects on which the user holds at least one effective role assignment, any role: group memberships and implied roles count, domain-scoped assignments do not. It lists through the domain-scoped client, so Keystone only returns projects of that token's domain, which is where every managed project lives.
func (c *OpenStackClient) TwinProjectIDs(userID string) (map[string]bool, error) {
	if userID == "" {
		return nil, errors.New("list role assignments: empty user id")
	}
	iter := NewPagerIterator(
		func() pagination.Pager {
			return roles.ListAssignments(c.Identity, roles.ListAssignmentsOpts{UserID: userID, Effective: gophercloud.Enabled})
		},
		roles.ExtractRoleAssignments,
	)
	out := map[string]bool{}
	for {
		a, err := iter.Next()
		if err != nil {
			return nil, fmt.Errorf("list effective role assignments of user %s: %w", userID, err)
		}
		if a == nil {
			return out, nil
		}
		if id := a.Scope.Project.ID; id != "" {
			out[id] = true
		}
	}
}
