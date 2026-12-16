package tree_test

import (
	"context"
	"errors"
	"testing"

	"github.com/pfisterer/openstack-management-api/internal/common"
	"github.com/pfisterer/openstack-management-api/internal/core/model"
	"github.com/pfisterer/openstack-management-api/internal/core/tree"
)

// objectStorageFixture is the allocation fixture's project with a Keystone project, a member, a reader and a group as member.
func objectStorageFixture(t *testing.T) allocationFixture {
	t.Helper()
	f := newAllocationFixture(t)
	n := mustGet(t, f.svc, f.project.ID)
	n.AuthorizedUsers = []common.AuthorizedUser{
		{Token: "user:mem@x", Role: "member"},
		{Token: "user:read@x", Role: "reader"},
		{Token: "group:students", Role: "member"},
		{Token: "group:x#dozent", Role: "member"},
		{Token: "group:readers", Role: "reader"},
	}
	n.Bindings = map[string]model.Binding{"openstack": {ExternalID: "ks1"}}
	if err := f.store.UpsertNode(context.Background(), n); err != nil {
		t.Fatal(err)
	}
	return f
}

// userTokens are the tokens of the person with email when they are in no group.
func userTokens(email string) common.TokenList {
	if email == "" {
		return nil
	}
	return common.TokenList{"user:" + email}
}

// S3 keys are for the owner and the direct members with role member of an active project with a Keystone project: not for readers or the managers of the budget (members through a group: TestObjectStorageScope_Group).
func TestObjectStorageScope_Who(t *testing.T) {
	f := objectStorageFixture(t)
	for _, email := range []string{"stud@x", "STUD@x", "mem@x"} {
		got, err := f.svc.ObjectStorageScope(f.project.ID, "openstack", email, userTokens(email))
		if err != nil {
			t.Errorf("%s: %v", email, err)
			continue
		}
		if got.KeystoneProjectID != "ks1" || got.ID != f.project.ID {
			t.Errorf("%s: %+v", email, got)
		}
	}
	for _, email := range []string{"read@x", "mgr@x", "other@x", ""} {
		if _, err := f.svc.ObjectStorageScope(f.project.ID, "openstack", email, userTokens(email)); !errors.Is(err, common.ErrForbidden) {
			t.Errorf("%q: want forbidden, got %v", email, err)
		}
	}
	// Asked with the id of the project's allocation, it is the project's.
	allocs := mustGet(t, f.svc, f.project.ID).Allocations
	if len(allocs) == 0 {
		t.Fatal("setup: no allocation")
	}
	if got, err := f.svc.ObjectStorageScope(allocs[0].ID, "openstack", "stud@x", userTokens("stud@x")); err != nil || got.ID != f.project.ID {
		t.Errorf("by allocation: %+v %v", got, err)
	}
	if _, err := f.svc.ObjectStorageScope(f.stud.ID, "openstack", "stud@x", userTokens("stud@x")); err == nil {
		t.Error("a budget has object storage")
	}
	if _, err := f.svc.ObjectStorageScope("nope", "openstack", "stud@x", userTokens("stud@x")); !errors.Is(err, common.ErrNotFound) {
		t.Errorf("missing node: %v", err)
	}
}

// A member through a group with role member may hold keys: the group token among the caller's tokens, matched exactly as membership is (group:x is not group:x#dozent). A group with role reader gives none.
func TestObjectStorageScope_Group(t *testing.T) {
	f := objectStorageFixture(t)
	for _, tokens := range []common.TokenList{{"user:grp@x", "group:x#dozent"}, {"user:grp@x", "group:students"}} {
		if got, err := f.svc.ObjectStorageScope(f.project.ID, "openstack", "grp@x", tokens); err != nil || got.KeystoneProjectID != "ks1" {
			t.Errorf("%v: %+v %v", tokens, got, err)
		}
	}
	for _, tokens := range []common.TokenList{{"user:grp@x", "group:x"}, {"user:grp@x", "group:x#studierende"}, {"user:grp@x", "group:readers"}, {"user:grp@x", "group:STUDENTS"}} {
		if _, err := f.svc.ObjectStorageScope(f.project.ID, "openstack", "grp@x", tokens); !errors.Is(err, common.ErrForbidden) {
			t.Errorf("%v: want forbidden, got %v", tokens, err)
		}
	}
	// Not active: still a conflict for a group member, as for the owner.
	n := mustGet(t, f.svc, f.project.ID)
	n.Status = model.StatusPending
	if err := f.store.UpsertNode(context.Background(), n); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.ObjectStorageScope(f.project.ID, "openstack", "grp@x", common.TokenList{"user:grp@x", "group:x#dozent"}); !errors.Is(err, common.ErrConflict) {
		t.Errorf("pending: want conflict, got %v", err)
	}
}

// A project that is not active, or has no Keystone project yet, is a conflict, not a refusal.
func TestObjectStorageScope_NotActive(t *testing.T) {
	f := objectStorageFixture(t)
	if _, err := f.svc.ObjectStorageScope(f.project.ID, "workspaces", "stud@x", userTokens("stud@x")); !errors.Is(err, common.ErrConflict) {
		t.Errorf("no binding of the provider: want conflict, got %v", err)
	}
	n := mustGet(t, f.svc, f.project.ID)
	n.Status = model.StatusPending
	if err := f.store.UpsertNode(context.Background(), n); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.ObjectStorageScope(f.project.ID, "openstack", "stud@x", userTokens("stud@x")); !errors.Is(err, common.ErrConflict) {
		t.Errorf("pending: want conflict, got %v", err)
	}
	// A reader still learns nothing about the state: refused first.
	if _, err := f.svc.ObjectStorageScope(f.project.ID, "openstack", "read@x", userTokens("read@x")); !errors.Is(err, common.ErrForbidden) {
		t.Errorf("reader of a pending project: want forbidden, got %v", err)
	}
}

// Deleting a key the project does not remember writes the history entry but creates no binding of the provider where there is none.
func TestRecordS3Credential_DeleteOfAForgottenKeyMakesNoBinding(t *testing.T) {
	f := objectStorageFixture(t)
	n := mustGet(t, f.svc, f.project.ID)
	n.Bindings = nil
	if err := f.store.UpsertNode(context.Background(), n); err != nil {
		t.Fatal(err)
	}
	if err := f.svc.RecordS3Credential(f.project.ID, "openstack", tree.EventS3CredentialDeleted, model.S3Key{Access: "AKX"}, model.UIActor("mem@x")); err != nil {
		t.Fatal(err)
	}
	n = mustGet(t, f.svc, f.project.ID)
	if _, ok := n.Bindings["openstack"]; ok {
		t.Errorf("an empty binding was created: %+v", n.Bindings)
	}
	h := n.History
	if len(h) == 0 || h[len(h)-1].Event != "s3_credential_deleted" || h[len(h)-1].Reason == nil || *h[len(h)-1].Reason != "AKX" {
		t.Errorf("history %+v", h)
	}
}

// Creating and deleting a key is in the project's history with the access key, and the key is remembered on the project's binding (without a secret) until it is deleted; the time of creation comes back with the scope.
func TestRecordS3Credential(t *testing.T) {
	f := objectStorageFixture(t)
	k1 := model.S3Key{Access: "AK1", UserID: "ks-mem", Email: "mem@x", CreatedAt: "2026-12-16T10:00:00Z"}
	k2 := model.S3Key{Access: "AK2", UserID: "ks-stud", Email: "stud@x", CreatedAt: "2026-12-16T11:00:00Z"}
	for _, k := range []model.S3Key{k1, k2} {
		if err := f.svc.RecordS3Credential(f.project.ID, "openstack", tree.EventS3CredentialCreated, k, model.UIActor(k.Email)); err != nil {
			t.Fatal(err)
		}
	}
	n := mustGet(t, f.svc, f.project.ID)
	if keys := n.Binding("openstack").S3Keys; len(keys) != 2 || keys[0] != k1 || keys[1] != k2 {
		t.Errorf("remembered %+v", keys)
	}
	if n.Binding("openstack").ExternalID != "ks1" {
		t.Errorf("binding lost its project: %+v", n.Binding("openstack"))
	}
	got, err := f.svc.ObjectStorageScope(f.project.ID, "openstack", "mem@x", userTokens("mem@x"))
	if err != nil {
		t.Fatal(err)
	}
	if got.KeyCreated["AK1"] != k1.CreatedAt || got.KeyCreated["AK2"] != k2.CreatedAt {
		t.Errorf("key created %v", got.KeyCreated)
	}

	if err := f.svc.RecordS3Credential(f.project.ID, "openstack", tree.EventS3CredentialDeleted, model.S3Key{Access: "AK1"}, model.UIActor("mem@x")); err != nil {
		t.Fatal(err)
	}
	if err := f.svc.RecordS3Credential(f.project.ID, "openstack", "something_else", k1, model.UIActor("mem@x")); err == nil {
		t.Error("an unknown event was recorded")
	}
	n = mustGet(t, f.svc, f.project.ID)
	if keys := n.Binding("openstack").S3Keys; len(keys) != 1 || keys[0] != k2 {
		t.Errorf("after deleting AK1: %+v", keys)
	}
	h := n.History
	if len(h) < 3 {
		t.Fatalf("history %+v", h)
	}
	created, deleted := h[len(h)-3], h[len(h)-1]
	if created.Event != "s3_credential_created" || created.Actor != "mem@x" || created.Reason == nil || *created.Reason != "AK1" || created.Via != model.ChannelUI {
		t.Errorf("created %+v", created)
	}
	if deleted.Event != "s3_credential_deleted" || deleted.Reason == nil || *deleted.Reason != "AK1" {
		t.Errorf("deleted %+v", deleted)
	}
}

// A key the binding does not remember (created before it remembered keys) still gets its time from the history; one it remembers takes the binding's.
func TestObjectStorageScope_KeyCreatedFromHistory(t *testing.T) {
	f := objectStorageFixture(t)
	n := mustGet(t, f.svc, f.project.ID)
	old := model.NewHistoryEntry(tree.EventS3CredentialCreated, model.UIActor("mem@x"), n.Status)
	old.Timestamp = "2026-01-01T00:00:00Z"
	old.Reason = new("OLD")
	both := model.NewHistoryEntry(tree.EventS3CredentialCreated, model.UIActor("mem@x"), n.Status)
	both.Timestamp = "2026-02-01T00:00:00Z"
	both.Reason = new("AK1")
	n.History = append(n.History, old, both)
	n.EditBinding("openstack", func(b *model.Binding) {
		b.S3Keys = []model.S3Key{{Access: "AK1", UserID: "ks-mem", Email: "mem@x", CreatedAt: "2026-02-01T00:00:05Z"}}
	})
	if err := f.store.UpsertNode(context.Background(), n); err != nil {
		t.Fatal(err)
	}
	got, err := f.svc.ObjectStorageScope(f.project.ID, "openstack", "mem@x", userTokens("mem@x"))
	if err != nil {
		t.Fatal(err)
	}
	if got.KeyCreated["OLD"] != "2026-01-01T00:00:00Z" || got.KeyCreated["AK1"] != "2026-02-01T00:00:05Z" {
		t.Errorf("key created %v", got.KeyCreated)
	}
}

// The overview is for whoever may read the project, the managers of its budget included; it carries the limit and whether the project is active.
func TestObjectStorageView(t *testing.T) {
	f := objectStorageFixture(t)
	for _, tokens := range []common.TokenList{ownerToken, studMgr, {"user:read@x"}} {
		got, err := f.svc.ObjectStorageView(f.project.ID, "openstack", tokens)
		if err != nil {
			t.Errorf("%v: %v", tokens, err)
			continue
		}
		if got.KeystoneProjectID != "ks1" || !got.Active || got.Limit["cores"] != 4 {
			t.Errorf("%v: %+v", tokens, got)
		}
	}
	if _, err := f.svc.ObjectStorageView(f.project.ID, "openstack", common.TokenList{"user:other@x"}); !errors.Is(err, common.ErrForbidden) {
		t.Errorf("stranger: %v", err)
	}
}
