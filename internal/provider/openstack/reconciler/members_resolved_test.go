package reconciler

import (
	"context"
	"errors"
	"testing"

	"github.com/gophercloud/gophercloud/openstack/identity/v3/users"
	"github.com/pfisterer/openstack-management-api/internal/common"
	"github.com/pfisterer/openstack-management-api/internal/core/model"
	osclient "github.com/pfisterer/openstack-management-api/internal/provider/openstack/client"
)

// fakeMembers is the Keystone side of syncGroupMembers: lookups fail for the emails in lookupErr, the group listing fails with listErr.
type fakeMembers struct {
	lookupErr map[string]error
	listErr   error
	addErr    error
	current   []string
	added     []string
	removed   []string
}

func (f *fakeMembers) FindOrCreateUser(email string) (*users.User, error) {
	if err := f.lookupErr[email]; err != nil {
		return nil, err
	}
	return &users.User{ID: "id-" + email}, nil
}
func (f *fakeMembers) ListGroupUsers(string) ([]string, error) { return f.current, f.listErr }
func (f *fakeMembers) AddUserToGroup(_, userID string) error {
	if f.addErr != nil {
		return f.addErr
	}
	f.added = append(f.added, userID)
	return nil
}
func (f *fakeMembers) RemoveUserFromGroup(_, userID string) error {
	f.removed = append(f.removed, userID)
	return nil
}

func leafWithGroups(groups ...string) []model.Node {
	var list []common.AuthorizedUser
	for _, g := range groups {
		list = append(list, common.AuthorizedUser{Token: g})
	}
	return []model.Node{{AuthorizedUsers: list}}
}

func memberReconciler(f *fakeMembers) *Reconciler {
	r := testReconciler(nil, Config{})
	r.members = f
	r.roleProvider = groupUsers{users: map[string][]string{"group:g": {"a@x.de", "b@x.de"}}}
	return r
}

func TestSyncGroupMembers_AllResolved(t *testing.T) {
	r := memberReconciler(&fakeMembers{})
	_, known, resolved := r.syncGroupMembers(context.Background(), "group:g", "managed-g", "gid", &Counters{})
	if !known || !resolved {
		t.Errorf("known %v, resolved %v, want both", known, resolved)
	}
}

// A failed lookup leaves the person out of the Keystone group for this pass, which must not count as "the person left the group".
func TestSyncGroupMembers_LookupErrorIsUnresolved(t *testing.T) {
	r := memberReconciler(&fakeMembers{lookupErr: map[string]error{"b@x.de": errors.New("timeout")}})
	got, known, resolved := r.syncGroupMembers(context.Background(), "group:g", "managed-g", "gid", &Counters{})
	if !known || len(got) != 2 {
		t.Errorf("the role provider's answer must stay as it is: %v (%v)", got, known)
	}
	if resolved {
		t.Error("lookup error: want unresolved")
	}
}

// A pre-seeding conflict is a deliberate skip, not a transient failure.
func TestSyncGroupMembers_PreseedConflictIsStillResolved(t *testing.T) {
	r := memberReconciler(&fakeMembers{lookupErr: map[string]error{"b@x.de": &osclient.PreseedConflict{Reason: "x"}}})
	_, _, resolved := r.syncGroupMembers(context.Background(), "group:g", "managed-g", "gid", &Counters{})
	if !resolved {
		t.Error("preseed conflict: want resolved")
	}
}

func TestSyncGroupMembers_ListErrorIsUnresolved(t *testing.T) {
	r := memberReconciler(&fakeMembers{listErr: errors.New("keystone down")})
	got, known, resolved := r.syncGroupMembers(context.Background(), "group:g", "managed-g", "gid", &Counters{})
	if !known || len(got) != 2 || resolved {
		t.Errorf("members %v, known %v, resolved %v", got, known, resolved)
	}
}

func TestMembershipCertain_UnresolvedGroupBlocksPruning(t *testing.T) {
	r := twinReconciler(Config{Twins: true}, twoTwins())
	r.roleProvider = groupUsers{}
	leaf := leafWithGroups("group:a")
	known := map[string]map[string]struct{}{"group:a": {}}
	if !r.membershipCertain(leaf, known, nil) {
		t.Error("nothing unresolved: certain")
	}
	if r.membershipCertain(leaf, known, map[string]struct{}{"group:a": {}}) {
		t.Error("unresolved group: uncertain")
	}
}

func TestSyncGroupMembers_AddErrorIsUnresolved(t *testing.T) {
	r := memberReconciler(&fakeMembers{addErr: errors.New("keystone down")})
	_, known, resolved := r.syncGroupMembers(context.Background(), "group:g", "managed-g", "gid", &Counters{})
	if !known || resolved {
		t.Errorf("known %v, resolved %v, want known and unresolved", known, resolved)
	}
}
