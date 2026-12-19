package reconciler

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/gophercloud/gophercloud"
	"github.com/pfisterer/openstack-management-api/internal/common"
	"github.com/pfisterer/openstack-management-api/internal/core/model"
	"github.com/pfisterer/openstack-management-api/internal/core/roles"
	osclient "github.com/pfisterer/openstack-management-api/internal/provider/openstack/client"
)

// The sweep takes S3 keys back from people who may no longer hold them. Taking a key from someone who still may breaks their scripts, so most tests here are about keys it must leave alone.

// s3KeyStore records which remembered keys the sweep dropped from the tree ("leaf/access").
type s3KeyStore struct {
	TreeSync
	removed []string
}

func (s *s3KeyStore) RemoveS3Key(_ context.Context, leafID, access string) error {
	s.removed = append(s.removed, leafID+"/"+access)
	return nil
}

// fakeEC2 records which keys were deleted in Keystone ("user/access"); fail answers an access key with an error.
type fakeEC2 struct {
	osclient.EC2Credentials
	deleted []string
	fail    map[string]error
}

func (f *fakeEC2) DeleteEC2Credential(userID, access string) error {
	if err := f.fail[access]; err != nil {
		return err
	}
	f.deleted = append(f.deleted, userID+"/"+access)
	return nil
}

func s3Reconciler(cfg Config) (*Reconciler, *s3KeyStore, *fakeEC2) {
	store := &s3KeyStore{}
	ec2 := &fakeEC2{fail: map[string]error{}}
	r := testReconciler(store, cfg)
	r.ec2 = ec2
	return r, store, ec2
}

func s3Leaf(status string, users []common.AuthorizedUser, keys ...model.S3Key) model.Node {
	return model.Node{ID: "p_1", Kind: model.KindProject, Status: status, Owner: "user:owner@x.de", AuthorizedUsers: users,
		Bindings: map[string]model.Binding{osclient.Provider: {ExternalID: "os-1", S3Keys: keys}}}
}

func s3Key(access, user, email string) model.S3Key {
	return model.S3Key{Access: access, UserID: user, Email: email, CreatedAt: "2026-12-01T00:00:00Z"}
}

func members(emails ...string) map[string]struct{} {
	m := map[string]struct{}{}
	for _, e := range emails {
		m[e] = struct{}{}
	}
	return m
}

func member(token string) common.AuthorizedUser {
	return common.AuthorizedUser{Token: token, Role: model.S3KeyRole}
}

// Someone taken out of the project's only group loses their key; the owner keeps theirs.
func TestSweepS3Keys_RemovedFromTheGroup(t *testing.T) {
	r, store, ec2 := s3Reconciler(Config{})
	leaf := s3Leaf(model.StatusApproved, []common.AuthorizedUser{member("group:g1")},
		s3Key("acc-a", "u-a", "a@x.de"), s3Key("acc-o", "u-o", "owner@x.de"))
	var res Counters

	r.sweepS3Keys(context.Background(), leaf, map[string]map[string]struct{}{"group:g1": members("b@x.de")}, &res)

	if !slices.Equal(ec2.deleted, []string{"u-a/acc-a"}) || !slices.Equal(store.removed, []string{"p_1/acc-a"}) {
		t.Fatalf("deleted %v, removed %v, want only acc-a", ec2.deleted, store.removed)
	}
	if res.S3KeysRevoked != 1 {
		t.Errorf("counted %d, want 1", res.S3KeysRevoked)
	}
}

// Out of one group but still in another that is a member: the key stays. Emails are compared without case and surrounding space.
func TestSweepS3Keys_StillInASecondGroup(t *testing.T) {
	r, store, ec2 := s3Reconciler(Config{})
	leaf := s3Leaf(model.StatusChangePending, []common.AuthorizedUser{member("group:g1"), member("group:g2")}, s3Key("acc-a", "u-a", " A@X.de"))
	var res Counters

	r.sweepS3Keys(context.Background(), leaf, map[string]map[string]struct{}{"group:g1": members(), "group:g2": members("a@x.de")}, &res)

	if len(ec2.deleted) != 0 || len(store.removed) != 0 || res.S3KeysRevoked != 0 {
		t.Fatalf("deleted %v, removed %v, counted %d, want nothing", ec2.deleted, store.removed, res.S3KeysRevoked)
	}
}

// The role provider did not answer for the project's only group: whether the person is still in it is unknown, so the key stays.
func TestSweepS3Keys_UnknownGroupKeepsTheKey(t *testing.T) {
	r, store, ec2 := s3Reconciler(Config{})
	leaf := s3Leaf(model.StatusApproved, []common.AuthorizedUser{member("group:g1")}, s3Key("acc-a", "u-a", "a@x.de"))
	var res Counters

	r.sweepS3Keys(context.Background(), leaf, map[string]map[string]struct{}{}, &res)
	r.sweepS3Keys(context.Background(), leaf, nil, &res)

	if len(ec2.deleted) != 0 || len(store.removed) != 0 || res.S3KeysRevoked != 0 {
		t.Fatalf("deleted %v, removed %v, counted %d, want nothing", ec2.deleted, store.removed, res.S3KeysRevoked)
	}
}

// A direct member taken out of a project without groups, and one demoted to reader, lose their keys; a direct member keeps theirs.
func TestSweepS3Keys_DirectMemberRemoved(t *testing.T) {
	r, store, ec2 := s3Reconciler(Config{})
	leaf := s3Leaf(model.StatusApproved,
		[]common.AuthorizedUser{member("user:kept@x.de"), {Token: "user:reader@x.de", Role: "reader"}},
		s3Key("acc-gone", "u-gone", "gone@x.de"), s3Key("acc-reader", "u-reader", "reader@x.de"), s3Key("acc-kept", "u-kept", "kept@x.de"))
	var res Counters

	r.sweepS3Keys(context.Background(), leaf, nil, &res)

	if !slices.Equal(ec2.deleted, []string{"u-gone/acc-gone", "u-reader/acc-reader"}) || !slices.Equal(store.removed, []string{"p_1/acc-gone", "p_1/acc-reader"}) {
		t.Fatalf("deleted %v, removed %v", ec2.deleted, store.removed)
	}
	if res.S3KeysRevoked != 2 {
		t.Errorf("counted %d, want 2", res.S3KeysRevoked)
	}
}

// Keystone refuses the delete: the binding keeps the key, so the next pass tries again and then takes it.
func TestSweepS3Keys_FailedDeleteIsRetriedNextPass(t *testing.T) {
	r, store, ec2 := s3Reconciler(Config{})
	leaf := s3Leaf(model.StatusApproved, nil, s3Key("acc-a", "u-a", "a@x.de"))
	ec2.fail["acc-a"] = errors.New("503 service unavailable")
	var res Counters

	r.sweepS3Keys(context.Background(), leaf, nil, &res)
	if len(store.removed) != 0 || res.S3KeysRevoked != 0 {
		t.Fatalf("after a failed delete: removed %v, counted %d, want nothing", store.removed, res.S3KeysRevoked)
	}

	delete(ec2.fail, "acc-a")
	r.sweepS3Keys(context.Background(), leaf, nil, &res)
	if !slices.Equal(ec2.deleted, []string{"u-a/acc-a"}) || !slices.Equal(store.removed, []string{"p_1/acc-a"}) || res.S3KeysRevoked != 1 {
		t.Fatalf("next pass: deleted %v, removed %v, counted %d", ec2.deleted, store.removed, res.S3KeysRevoked)
	}
}

// A key Keystone no longer has (deleted by hand, or by the immediate revocation) is gone: the binding forgets it.
func TestSweepS3Keys_AlreadyGoneInKeystone(t *testing.T) {
	r, store, ec2 := s3Reconciler(Config{})
	leaf := s3Leaf(model.StatusApproved, nil, s3Key("acc-a", "u-a", "a@x.de"))
	ec2.fail["acc-a"] = fmt.Errorf("delete EC2 credential of user u-a: %w", gophercloud.ErrDefault404{})
	var res Counters

	r.sweepS3Keys(context.Background(), leaf, nil, &res)

	if !slices.Equal(store.removed, []string{"p_1/acc-a"}) || res.S3KeysRevoked != 1 {
		t.Fatalf("removed %v, counted %d, want acc-a and 1", store.removed, res.S3KeysRevoked)
	}
}

// A released or archived project: nobody holds keys of it any more, not the owner and not a member of a group whose answer is unknown.
func TestSweepS3Keys_RetiredProjectLosesAllKeys(t *testing.T) {
	for _, status := range model.RetiredStatuses {
		t.Run(status, func(t *testing.T) {
			r, store, ec2 := s3Reconciler(Config{})
			leaf := s3Leaf(status, []common.AuthorizedUser{member("group:g1"), member("user:m@x.de")},
				s3Key("acc-o", "u-o", "owner@x.de"), s3Key("acc-m", "u-m", "m@x.de"), s3Key("acc-g", "u-g", "g@x.de"))
			var res Counters

			r.sweepS3Keys(context.Background(), leaf, nil, &res)

			if len(ec2.deleted) != 3 || len(store.removed) != 3 || res.S3KeysRevoked != 3 {
				t.Fatalf("deleted %v, removed %v, counted %d, want all three", ec2.deleted, store.removed, res.S3KeysRevoked)
			}
		})
	}
}

// A dry run says what it would take back and takes nothing.
func TestSweepS3Keys_DryRun(t *testing.T) {
	r, store, ec2 := s3Reconciler(Config{DryRun: true})
	var res Counters

	r.sweepS3Keys(context.Background(), s3Leaf(model.StatusApproved, nil, s3Key("acc-a", "u-a", "a@x.de")), nil, &res)
	r.sweepS3Keys(context.Background(), s3Leaf(model.StatusReleased, nil, s3Key("acc-b", "u-b", "b@x.de")), nil, &res)

	if len(ec2.deleted) != 0 || len(store.removed) != 0 {
		t.Fatalf("dry run: deleted %v, removed %v", ec2.deleted, store.removed)
	}
	if res.S3KeysRevoked != 2 {
		t.Errorf("counted %d, want 2", res.S3KeysRevoked)
	}
}

// groupUsers is a role provider that knows the members of some groups and fails for the others.
type groupUsers struct {
	roles.Provider
	users map[string][]string
}

func (g groupUsers) GetGroupUsers(_ context.Context, token string) ([]string, error) {
	users, ok := g.users[token]
	if !ok {
		return nil, errors.New("role provider unavailable")
	}
	return users, nil
}

// The members the sweep decides by are the role provider's answer of the group sync itself, in lower case; a group it did not answer for has none.
func TestSyncGroupMembers_ReportsTheRoleProvidersAnswer(t *testing.T) {
	r := testReconciler(nil, Config{DryRun: true})
	r.roleProvider = groupUsers{users: map[string][]string{"group:g1": {"A@X.de", " b@x.de "}}}
	var res Counters

	got, ok, _ := r.syncGroupMembers(context.Background(), "group:g1", "managed-g1", "gid-1", &res)
	if !ok || len(got) != 2 {
		t.Fatalf("members %v (%v), want a@x.de and b@x.de", got, ok)
	}
	for _, e := range []string{"a@x.de", "b@x.de"} {
		if _, in := got[e]; !in {
			t.Errorf("%s missing from %v", e, got)
		}
	}
	if got, ok, _ := r.syncGroupMembers(context.Background(), "group:g2", "managed-g2", "gid-2", &res); ok || got != nil {
		t.Errorf("failed role provider: members %v (%v), want unknown", got, ok)
	}
}

// An empty answer (HTTP 200, no members) is unknown for the sweep, because a bad sync-source import can empty a group and a deleted key cannot be restored; the Keystone group is still synced, and a non-empty answer is reported as before. A sweep over the resulting map keeps a key held only through that group.
func TestSyncGroupMembers_EmptyAnswerIsUnknownForTheSweep(t *testing.T) {
	r := testReconciler(nil, Config{DryRun: true})
	r.roleProvider = groupUsers{users: map[string][]string{"group:g1": {}, "group:g2": {"a@x.de"}}}
	var res Counters

	groupMembers := map[string]map[string]struct{}{}
	for _, token := range []string{"group:g1", "group:g2"} {
		if got, ok, _ := r.syncGroupMembers(context.Background(), token, "managed-"+token, "gid", &res); ok {
			groupMembers[token] = got
		}
	}
	if _, in := groupMembers["group:g1"]; in {
		t.Errorf("empty answer reported as known: %v", groupMembers)
	}
	if len(groupMembers["group:g2"]) != 1 {
		t.Errorf("non-empty answer: %v", groupMembers)
	}
	if res.GroupsSynced != 2 {
		t.Errorf("the Keystone group sync was skipped: %d synced, want 2", res.GroupsSynced)
	}

	sw, store, ec2 := s3Reconciler(Config{})
	leaf := s3Leaf(model.StatusApproved, []common.AuthorizedUser{member("group:g1")}, s3Key("acc-a", "u-a", "a@x.de"))
	sw.sweepS3Keys(context.Background(), leaf, groupMembers, &res)
	if len(ec2.deleted) != 0 || len(store.removed) != 0 {
		t.Fatalf("deleted %v, removed %v, want the key kept", ec2.deleted, store.removed)
	}
}
