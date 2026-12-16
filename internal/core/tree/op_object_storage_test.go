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
	}
	n.Bindings = map[string]model.Binding{"openstack": {ExternalID: "ks1"}}
	if err := f.store.UpsertNode(context.Background(), n); err != nil {
		t.Fatal(err)
	}
	return f
}

// S3 keys are for the owner and the direct members with role member of an active project with a Keystone project: not for readers, members through a group or the managers of the budget.
func TestObjectStorageScope_Who(t *testing.T) {
	f := objectStorageFixture(t)
	for _, email := range []string{"stud@x", "STUD@x", "mem@x"} {
		got, err := f.svc.ObjectStorageScope(f.project.ID, "openstack", email)
		if err != nil {
			t.Errorf("%s: %v", email, err)
			continue
		}
		if got.KeystoneProjectID != "ks1" || got.ID != f.project.ID {
			t.Errorf("%s: %+v", email, got)
		}
	}
	for _, email := range []string{"read@x", "mgr@x", "other@x", ""} {
		if _, err := f.svc.ObjectStorageScope(f.project.ID, "openstack", email); !errors.Is(err, common.ErrForbidden) {
			t.Errorf("%q: want forbidden, got %v", email, err)
		}
	}
	// Asked with the id of the project's allocation, it is the project's.
	allocs := mustGet(t, f.svc, f.project.ID).Allocations
	if len(allocs) == 0 {
		t.Fatal("setup: no allocation")
	}
	if got, err := f.svc.ObjectStorageScope(allocs[0].ID, "openstack", "stud@x"); err != nil || got.ID != f.project.ID {
		t.Errorf("by allocation: %+v %v", got, err)
	}
	if _, err := f.svc.ObjectStorageScope(f.stud.ID, "openstack", "stud@x"); err == nil {
		t.Error("a budget has object storage")
	}
	if _, err := f.svc.ObjectStorageScope("nope", "openstack", "stud@x"); !errors.Is(err, common.ErrNotFound) {
		t.Errorf("missing node: %v", err)
	}
}

// A project that is not active, or has no Keystone project yet, is a conflict, not a refusal.
func TestObjectStorageScope_NotActive(t *testing.T) {
	f := objectStorageFixture(t)
	if _, err := f.svc.ObjectStorageScope(f.project.ID, "workspaces", "stud@x"); !errors.Is(err, common.ErrConflict) {
		t.Errorf("no binding of the provider: want conflict, got %v", err)
	}
	n := mustGet(t, f.svc, f.project.ID)
	n.Status = model.StatusPending
	if err := f.store.UpsertNode(context.Background(), n); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.ObjectStorageScope(f.project.ID, "openstack", "stud@x"); !errors.Is(err, common.ErrConflict) {
		t.Errorf("pending: want conflict, got %v", err)
	}
	// A reader still learns nothing about the state: refused first.
	if _, err := f.svc.ObjectStorageScope(f.project.ID, "openstack", "read@x"); !errors.Is(err, common.ErrForbidden) {
		t.Errorf("reader of a pending project: want forbidden, got %v", err)
	}
}

// Creating and deleting a key is in the project's history with the access key, and the time of creation comes back with the scope.
func TestRecordS3Credential(t *testing.T) {
	f := objectStorageFixture(t)
	if err := f.svc.RecordS3Credential(f.project.ID, tree.EventS3CredentialCreated, "AK1", model.UIActor("mem@x")); err != nil {
		t.Fatal(err)
	}
	if err := f.svc.RecordS3Credential(f.project.ID, tree.EventS3CredentialDeleted, "AK1", model.UIActor("mem@x")); err != nil {
		t.Fatal(err)
	}
	if err := f.svc.RecordS3Credential(f.project.ID, "something_else", "AK1", model.UIActor("mem@x")); err == nil {
		t.Error("an unknown event was recorded")
	}
	h := mustGet(t, f.svc, f.project.ID).History
	if len(h) < 2 {
		t.Fatalf("history %+v", h)
	}
	created, deleted := h[len(h)-2], h[len(h)-1]
	if created.Event != "s3_credential_created" || created.Actor != "mem@x" || created.Reason == nil || *created.Reason != "AK1" || created.Via != model.ChannelUI {
		t.Errorf("created %+v", created)
	}
	if deleted.Event != "s3_credential_deleted" || deleted.Reason == nil || *deleted.Reason != "AK1" {
		t.Errorf("deleted %+v", deleted)
	}
	got, err := f.svc.ObjectStorageScope(f.project.ID, "openstack", "mem@x")
	if err != nil {
		t.Fatal(err)
	}
	if got.KeyCreated["AK1"] != created.Timestamp {
		t.Errorf("key created %v, want %s", got.KeyCreated, created.Timestamp)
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
