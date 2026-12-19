package tree_test

import (
	"context"
	"errors"
	"testing"

	"github.com/pfisterer/openstack-management-api/internal/common"
	"github.com/pfisterer/openstack-management-api/internal/core/model"
	"github.com/pfisterer/openstack-management-api/internal/core/tree"
)

// OpenStack credentials are for the owner and the members with role member or reader, directly or through a group, of an active project with a Keystone project: the role comes back; not for the managers of the budget or strangers.
func TestOpenStackCredentialScope_Who(t *testing.T) {
	f := objectStorageFixture(t)
	for email, role := range map[string]string{"stud@x": "member", "mem@x": "member", "read@x": "reader"} {
		got, err := f.svc.OpenStackCredentialScope(f.project.ID, "openstack", email, userTokens(email))
		if err != nil {
			t.Errorf("%s: %v", email, err)
			continue
		}
		if got.KeystoneProjectID != "ks1" || got.ID != f.project.ID || got.Role != role || got.Name == "" {
			t.Errorf("%s: %+v", email, got)
		}
	}
	if got, err := f.svc.OpenStackCredentialScope(f.project.ID, "openstack", "grp@x", common.TokenList{"user:grp@x", "group:readers"}); err != nil || got.Role != "reader" {
		t.Errorf("reader through a group: %+v %v", got, err)
	}
	for _, email := range []string{"mgr@x", "other@x", ""} {
		if _, err := f.svc.OpenStackCredentialScope(f.project.ID, "openstack", email, userTokens(email)); !errors.Is(err, common.ErrForbidden) {
			t.Errorf("%q: want forbidden, got %v", email, err)
		}
	}
	if _, err := f.svc.OpenStackCredentialScope(f.stud.ID, "openstack", "stud@x", userTokens("stud@x")); err == nil {
		t.Error("a budget has no OpenStack credentials")
	}
	if _, err := f.svc.OpenStackCredentialScope("nope", "openstack", "stud@x", userTokens("stud@x")); !errors.Is(err, common.ErrNotFound) {
		t.Errorf("missing node: %v", err)
	}
}

// A project that is not active, or has no Keystone project yet, is a conflict for a person who may hold credentials and a refusal for anyone else.
func TestOpenStackCredentialScope_NotActive(t *testing.T) {
	f := objectStorageFixture(t)
	if _, err := f.svc.OpenStackCredentialScope(f.project.ID, "workspaces", "stud@x", userTokens("stud@x")); !errors.Is(err, common.ErrConflict) {
		t.Errorf("no binding of the provider: want conflict, got %v", err)
	}
	n := mustGet(t, f.svc, f.project.ID)
	n.Status = model.StatusPending
	if err := f.store.UpsertNode(context.Background(), n); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.OpenStackCredentialScope(f.project.ID, "openstack", "read@x", userTokens("read@x")); !errors.Is(err, common.ErrConflict) {
		t.Errorf("pending: want conflict, got %v", err)
	}
	if _, err := f.svc.OpenStackCredentialScope(f.project.ID, "openstack", "other@x", userTokens("other@x")); !errors.Is(err, common.ErrForbidden) {
		t.Errorf("stranger of a pending project: want forbidden, got %v", err)
	}
}

// Creating and deleting a credential is in the project's history with its id and name, nothing else, and the entry does not touch the project's bindings.
func TestRecordOpenStackCredential(t *testing.T) {
	f := objectStorageFixture(t)
	before := mustGet(t, f.svc, f.project.ID)
	if err := f.svc.RecordOpenStackCredential(f.project.ID, tree.EventOpenStackCredentialCreated, "cred-1", "laptop", model.UIActor("mem@x")); err != nil {
		t.Fatal(err)
	}
	if err := f.svc.RecordOpenStackCredential(f.project.ID, tree.EventOpenStackCredentialDeleted, "cred-1", "laptop", model.UIActor("mem@x")); err != nil {
		t.Fatal(err)
	}
	if err := f.svc.RecordOpenStackCredential(f.project.ID, "other", "cred-1", "laptop", model.UIActor("mem@x")); err == nil {
		t.Error("an unknown event is refused")
	}
	n := mustGet(t, f.svc, f.project.ID)
	h := n.History[len(before.History):]
	if len(h) != 2 || h[0].Event != "openstack_credential_created" || h[1].Event != "openstack_credential_deleted" {
		t.Fatalf("history %+v", h)
	}
	for _, e := range h {
		if e.Reason == nil || *e.Reason != "cred-1 laptop" {
			t.Errorf("reason %v", e.Reason)
		}
	}
	if n.Binding("openstack").ExternalID != "ks1" {
		t.Errorf("bindings %+v", n.Bindings)
	}
	if err := f.svc.RecordOpenStackCredential("nope", tree.EventOpenStackCredentialCreated, "c", "n", model.UIActor("mem@x")); !errors.Is(err, common.ErrNotFound) {
		t.Errorf("missing node: %v", err)
	}
}

// The projects behind a Keystone project id name the credentials of the caller's twin.
func TestOpenStackCredentialProjects(t *testing.T) {
	f := objectStorageFixture(t)
	got, err := f.svc.OpenStackCredentialProjects("openstack")
	if err != nil {
		t.Fatal(err)
	}
	p, ok := got["ks1"]
	if !ok || p.ID != f.project.ID || p.Name != f.project.Name || p.KeystoneProjectID != "ks1" {
		t.Errorf("%+v", got)
	}
}
