package osclient

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/gophercloud/gophercloud"
	"go.uber.org/zap"
)

// ec2Stub is a Keystone with the EC2 credentials, the role assignments and the users that the member sync reads. It records what was deleted and what was created.
type ec2Stub struct {
	mu          sync.Mutex
	creds       map[string][]map[string]string // user id -> credentials
	assignments []map[string]any               // GET /role_assignments
	roles       map[string]string              // role id -> name
	users       map[string]string              // user id -> name (an e-mail)
	twins       map[string]string              // user id -> twin_of, for the users that are robot twins
	deleted     []string                       // "user/access"
	unassigned  []string                       // "role/user"
	created     []map[string]string
	failDelete  bool
	goneDelete  bool // the credential is gone already: DELETE answers 404
	server      *httptest.Server
}

func newEC2Stub(t *testing.T) *ec2Stub {
	t.Helper()
	s := &ec2Stub{creds: map[string][]map[string]string{}, roles: map[string]string{}, users: map[string]string{}}
	mux := http.NewServeMux()
	write := func(w http.ResponseWriter, code int, v any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(v)
	}
	mux.HandleFunc("/users/", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/users/"), "/")
		user := parts[0]
		if len(parts) == 1 {
			name, ok := s.users[user]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			u := map[string]any{"id": user, "name": name, "enabled": true}
			if of, ok := s.twins[user]; ok {
				u["twin_of"] = of
			}
			write(w, 200, map[string]any{"user": u})
			return
		}
		// /users/{id}/credentials/OS-EC2[/{access}]
		switch {
		case len(parts) == 3 && r.Method == http.MethodGet:
			write(w, 200, map[string]any{"credentials": s.creds[user]})
		case len(parts) == 3 && r.Method == http.MethodPost:
			var body map[string]string
			_ = json.NewDecoder(r.Body).Decode(&body)
			s.created = append(s.created, body)
			write(w, 201, map[string]any{"credential": map[string]string{
				"user_id": user, "tenant_id": body["tenant_id"], "access": "new-access", "secret": "new-secret"}})
		case len(parts) == 4 && r.Method == http.MethodDelete:
			if s.failDelete {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			if s.goneDelete {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			s.deleted = append(s.deleted, user+"/"+parts[3])
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	})
	mux.HandleFunc("/role_assignments", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		write(w, 200, map[string]any{"role_assignments": s.assignments})
	})
	mux.HandleFunc("/roles/", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		id := strings.TrimPrefix(r.URL.Path, "/roles/")
		write(w, 200, map[string]any{"role": map[string]any{"id": id, "name": s.roles[id]}})
	})
	mux.HandleFunc("/roles", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		var list []map[string]any
		for id, name := range s.roles {
			if name == r.URL.Query().Get("name") {
				list = append(list, map[string]any{"id": id, "name": name})
			}
		}
		write(w, 200, map[string]any{"roles": list})
	})
	mux.HandleFunc("/projects/", func(w http.ResponseWriter, r *http.Request) {
		// PUT /projects/{p}/users/{u}/roles/{r} and the matching DELETE.
		s.mu.Lock()
		defer s.mu.Unlock()
		parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/projects/"), "/")
		if r.Method == http.MethodDelete && len(parts) == 5 {
			s.unassigned = append(s.unassigned, parts[4]+"/"+parts[2])
		}
		w.WriteHeader(http.StatusNoContent)
	})
	s.server = httptest.NewServer(mux)
	t.Cleanup(s.server.Close)
	return s
}

func (s *ec2Stub) client() *OpenStackClient {
	log := zap.NewNop()
	return &OpenStackClient{
		Identity: &gophercloud.ServiceClient{Endpoint: s.server.URL + "/", ProviderClient: &gophercloud.ProviderClient{}},
		logger:   log,
		log:      log.Sugar(),
	}
}

func (s *ec2Stub) assign(user, role string) {
	s.assignments = append(s.assignments, map[string]any{
		"role": map[string]any{"id": role}, "user": map[string]any{"id": user},
		"scope": map[string]any{"project": map[string]any{"id": "p1"}},
	})
}

func credential(access, project string) map[string]string {
	return map[string]string{"access": access, "secret": "s-" + access, "tenant_id": project, "user_id": "u1"}
}

func TestListEC2Credentials_OnlyTheProjectsOwnAndWithoutSecret(t *testing.T) {
	stub := newEC2Stub(t)
	stub.creds["u1"] = []map[string]string{credential("a1", "p1"), credential("a2", "p2"), credential("a3", "p1")}
	got, err := stub.client().ListEC2Credentials("u1", "p1")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Access != "a1" || got[1].Access != "a3" {
		t.Fatalf("got %+v, want a1 and a3", got)
	}
	for _, cr := range got {
		if cr.Secret != "" || cr.ProjectID != "p1" || cr.UserID != "u1" {
			t.Errorf("credential %+v: want no secret, project p1, user u1", cr)
		}
	}
}

func TestCreateEC2Credential_SendsTheProjectAndReturnsTheSecret(t *testing.T) {
	stub := newEC2Stub(t)
	got, err := stub.client().CreateEC2Credential("u1", "p1")
	if err != nil {
		t.Fatal(err)
	}
	if len(stub.created) != 1 || stub.created[0]["tenant_id"] != "p1" {
		t.Fatalf("request body = %v, want tenant_id p1", stub.created)
	}
	if got.Access != "new-access" || got.Secret != "new-secret" || got.ProjectID != "p1" || got.UserID != "u1" {
		t.Errorf("got %+v", got)
	}
}

func TestRevokeEC2Credentials_OnlyThisProject(t *testing.T) {
	stub := newEC2Stub(t)
	stub.creds["u1"] = []map[string]string{credential("a1", "p1"), credential("a2", "p2")}
	n, err := stub.client().RevokeEC2Credentials("u1", "p1")
	if err != nil || n != 1 {
		t.Fatalf("n = %d, err = %v, want 1 and nil", n, err)
	}
	if len(stub.deleted) != 1 || stub.deleted[0] != "u1/a1" {
		t.Errorf("deleted = %v, want only u1/a1", stub.deleted)
	}
}

func TestSyncProjectMembers_RevokesWhenRemovedOrDemoted(t *testing.T) {
	stub := newEC2Stub(t)
	stub.roles = map[string]string{"r-member": "member", "r-reader": "reader"}
	stub.users = map[string]string{"u-removed": "gone@example.edu", "u-demoted": "demoted@example.edu", "u-promoted": "promoted@example.edu", "u-kept": "kept@example.edu"}
	stub.assign("u-removed", "r-member")
	stub.assign("u-demoted", "r-member")
	stub.assign("u-promoted", "r-reader")
	stub.assign("u-kept", "r-member")
	for u := range stub.users {
		stub.creds[u] = []map[string]string{credential("k-"+u, "p1"), credential("other-"+u, "p2")}
	}
	desired := []DesiredMember{
		{Email: "demoted@example.edu", RoleName: "reader"},
		{Email: "promoted@example.edu", RoleName: "member"},
		{Email: "kept@example.edu", RoleName: "member"},
	}
	if _, err := stub.client().SyncProjectMembers("p1", desired); err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{"u-removed/k-u-removed": true, "u-demoted/k-u-demoted": true}
	if len(stub.deleted) != len(want) {
		t.Fatalf("deleted = %v, want %v", stub.deleted, want)
	}
	for _, d := range stub.deleted {
		if !want[d] {
			t.Errorf("unexpected delete %s", d)
		}
	}
}

func TestSyncProjectMembers_RevokeFailureDoesNotStopTheSync(t *testing.T) {
	stub := newEC2Stub(t)
	stub.failDelete = true
	stub.roles = map[string]string{"r-member": "member"}
	stub.users = map[string]string{"u-removed": "gone@example.edu", "u-second": "second@example.edu"}
	stub.assign("u-removed", "r-member")
	stub.assign("u-second", "r-member")
	stub.creds["u-removed"] = []map[string]string{credential("k1", "p1")}
	stub.creds["u-second"] = []map[string]string{credential("k2", "p1")}
	if _, err := stub.client().SyncProjectMembers("p1", nil); err != nil {
		t.Fatalf("sync failed: %v", err)
	}
	if len(stub.unassigned) != 2 {
		t.Errorf("unassigned = %v, want both users removed despite the failing revoke", stub.unassigned)
	}
}

// A key Keystone no longer has counts as gone for whoever takes it back; any other failure does not.
func TestDeleteEC2Credential_404IsNotFound(t *testing.T) {
	stub := newEC2Stub(t)
	stub.goneDelete = true
	err := stub.client().DeleteEC2Credential("u1", "a1")
	if err == nil || !IsNotFound(err) {
		t.Fatalf("err = %v, want one IsNotFound recognises", err)
	}
	stub.goneDelete, stub.failDelete = false, true
	if err := stub.client().DeleteEC2Credential("u1", "a1"); err == nil || IsNotFound(err) {
		t.Fatalf("err = %v, want a failure that is not a 404", err)
	}
	if IsNotFound(nil) {
		t.Error("nil is not a 404")
	}
}

// Keystone takes the EC2 calls only from a token scoped to a project or the system, not to a domain (scope types of identity:ec2_*): with a project-scoped client, they go there, and the domain-scoped one is never asked.
func TestEC2Credentials_UseTheProjectScopedIdentity(t *testing.T) {
	stub := newEC2Stub(t)
	stub.creds["u1"] = []map[string]string{credential("a1", "p1")}
	domain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("domain-scoped client asked: %s %s", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusForbidden)
	}))
	t.Cleanup(domain.Close)
	c := stub.client()
	c.projectScoped.Store(&projectScopedServices{identity: c.Identity})
	c.Identity = &gophercloud.ServiceClient{Endpoint: domain.URL + "/", ProviderClient: &gophercloud.ProviderClient{}}
	if got, err := c.ListEC2Credentials("u1", "p1"); err != nil || len(got) != 1 {
		t.Fatalf("list: %v %v", got, err)
	}
	if _, err := c.CreateEC2Credential("u1", "p1"); err != nil {
		t.Fatalf("create: %v", err)
	}
	if err := c.DeleteEC2Credential("u1", "a1"); err != nil {
		t.Fatalf("delete: %v", err)
	}
}
