package osclient

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/gophercloud/gophercloud"
	"github.com/gophercloud/gophercloud/openstack/identity/v3/users"
	"go.uber.org/zap"
)

func TestTwinName(t *testing.T) {
	if got := TwinName(" Dennis.P@DHBW.de "); got != "dennis.p@dhbw.de:robot" {
		t.Errorf("TwinName = %q", got)
	}
}

func TestTwinName_SortsDirectlyBehindThePerson(t *testing.T) {
	names := []string{"dennis.p@dhbw.de", "dennis.p2@dhbw.de", TwinName("dennis.p@dhbw.de"), "dennis.pa@dhbw.de"}
	sort.Strings(names)
	i := sort.SearchStrings(names, "dennis.p@dhbw.de")
	if names[i] != "dennis.p@dhbw.de" || names[i+1] != "dennis.p@dhbw.de:robot" {
		t.Errorf("sorted = %v, want the twin right behind the person", names)
	}
}

func TestIsTwin(t *testing.T) {
	cases := []struct {
		name string
		u    users.User
		want bool
	}{
		{"twin", users.User{Name: "a@b:robot", Extra: map[string]any{"twin_of": "a@b"}}, true},
		{"no twin_of", users.User{Name: "x:robot"}, false},
		{"empty twin_of", users.User{Name: "x:robot", Extra: map[string]any{"twin_of": ""}}, false},
		{"person with twin_of", users.User{Name: "x@y", Extra: map[string]any{"twin_of": "x@y"}}, false},
	}
	for _, c := range cases {
		if got := IsTwin(&c.u); got != c.want {
			t.Errorf("%s: IsTwin = %v, want %v", c.name, got, c.want)
		}
	}
}

func TestTwinPassword(t *testing.T) {
	a := TwinPassword([]byte("k1"), "A@b.de")
	if len(a) != 64 {
		t.Fatalf("length = %d, want 64", len(a))
	}
	if a != TwinPassword([]byte("k1"), " a@B.de ") {
		t.Error("not deterministic over case and spaces")
	}
	if a == TwinPassword([]byte("k2"), "a@b.de") {
		t.Error("another key must give another password")
	}
	if a == TwinPassword([]byte("k1"), "c@b.de") {
		t.Error("another person must give another password")
	}
}

// twinStub is a small in-memory Keystone: users, groups per user, direct project roles per user, managed projects.
type twinStub struct {
	mu          sync.Mutex
	users       []map[string]any
	groupsOf    map[string][]map[string]any // user id -> groups
	assigns     map[string][][2]string      // user id -> {project, role}
	managedProj map[string]bool
	roles       map[string]string // name -> id
	posts       []map[string]any
	patches     []map[string]any
	assignQuery []string // raw query of every role assignment listing
	conflict    bool     // the first POST /users answers 409 after creating the user behind the scenes
	patchFail   bool     // PATCH /users/{id} answers 403
	ops         []string
	server      *httptest.Server
}

func newTwinStub(t *testing.T) *twinStub {
	t.Helper()
	s := &twinStub{groupsOf: map[string][]map[string]any{}, assigns: map[string][][2]string{}, managedProj: map[string]bool{}, roles: map[string]string{"member": "r-member", "reader": "r-reader", "admin": "r-admin"}}
	mux := http.NewServeMux()
	write := func(w http.ResponseWriter, code int, v any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(v)
	}
	mux.HandleFunc("/users", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		if r.Method == http.MethodPost {
			var body struct {
				User map[string]any `json:"user"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			s.posts = append(s.posts, body.User)
			body.User["id"] = "u-new"
			s.users = append(s.users, body.User)
			if s.conflict {
				s.conflict = false
				w.WriteHeader(http.StatusConflict)
				return
			}
			write(w, 201, map[string]any{"user": body.User})
			return
		}
		var out []map[string]any
		for _, u := range s.users {
			if n := r.URL.Query().Get("name"); n != "" && u["name"] != n {
				continue
			}
			if d := r.URL.Query().Get("domain_id"); d != "" && u["domain_id"] != d {
				continue
			}
			out = append(out, u)
		}
		write(w, 200, map[string]any{"users": out})
	})
	mux.HandleFunc("/users/", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/users/"), "/")
		if len(parts) == 2 && parts[1] == "groups" {
			write(w, 200, map[string]any{"groups": s.groupsOf[parts[0]]})
			return
		}
		for _, u := range s.users {
			if u["id"] == parts[0] {
				if r.Method == http.MethodDelete {
					s.ops = append(s.ops, "deleteuser "+parts[0])
					w.WriteHeader(http.StatusNoContent)
					return
				}
				if r.Method == http.MethodPatch {
					if s.patchFail {
						w.WriteHeader(http.StatusForbidden)
						return
					}
					var body struct {
						User map[string]any `json:"user"`
					}
					_ = json.NewDecoder(r.Body).Decode(&body)
					s.patches = append(s.patches, body.User)
				}
				write(w, 200, map[string]any{"user": u})
				return
			}
		}
		w.WriteHeader(http.StatusNotFound)
	})
	mux.HandleFunc("/groups/", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/groups/"), "/")
		verb := map[string]string{http.MethodPut: "addgroup", http.MethodDelete: "delgroup"}[r.Method]
		s.ops = append(s.ops, verb+" "+parts[0]+" "+parts[2])
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("/projects", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		var out []map[string]any
		for id := range s.managedProj {
			out = append(out, map[string]any{"id": id, "name": id, "tags": []string{"managed"}})
		}
		write(w, 200, map[string]any{"projects": out})
	})
	mux.HandleFunc("/projects/", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/projects/"), "/")
		verb := map[string]string{http.MethodPut: "addrole", http.MethodDelete: "delrole"}[r.Method]
		s.ops = append(s.ops, verb+" "+parts[0]+" "+parts[2]+" "+parts[4])
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("/roles", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		name := r.URL.Query().Get("name")
		write(w, 200, map[string]any{"roles": []map[string]any{{"id": s.roles[name], "name": name}}})
	})
	mux.HandleFunc("/role_assignments", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.assignQuery = append(s.assignQuery, r.URL.RawQuery)
		uid := r.URL.Query().Get("user.id")
		var out []map[string]any
		for _, a := range s.assigns[uid] {
			if a[0] == "domain:D" {
				out = append(out, map[string]any{"role": map[string]any{"id": a[1]}, "user": map[string]any{"id": uid}, "scope": map[string]any{"domain": map[string]any{"id": "D"}}})
				continue
			}
			out = append(out, map[string]any{"role": map[string]any{"id": a[1]}, "user": map[string]any{"id": uid}, "scope": map[string]any{"project": map[string]any{"id": a[0]}}})
		}
		write(w, 200, map[string]any{"role_assignments": out})
	})
	s.server = httptest.NewServer(mux)
	t.Cleanup(s.server.Close)
	return s
}

func (s *twinStub) client() *OpenStackClient {
	log := zap.NewNop()
	c := &OpenStackClient{
		Identity:          &gophercloud.ServiceClient{Endpoint: s.server.URL + "/", ProviderClient: &gophercloud.ProviderClient{}},
		logger:            log,
		log:               log.Sugar(),
		managedProjectTag: "managed",
	}
	c.SetManagedGroupPrefix("managed-")
	return c
}

func group(id, name string) map[string]any {
	return map[string]any{"id": id, "name": name, "description": ManagedGroupDescription}
}

func TestEnsureTwin_CreatesInThePersonsDomain(t *testing.T) {
	s := newTwinStub(t)
	person := &users.User{ID: "u-p", Name: "dennis.p@dhbw.de", DomainID: "dom-1"}
	tw, err := s.client().EnsureTwin(person, "Dennis.P@dhbw.de", "pw")
	if err != nil {
		t.Fatal(err)
	}
	if len(s.posts) != 1 {
		t.Fatalf("posts = %d, want 1", len(s.posts))
	}
	p := s.posts[0]
	if p["name"] != "dennis.p@dhbw.de:robot" || p["domain_id"] != "dom-1" || p["description"] != TwinDescription || p["twin_of"] != "dennis.p@dhbw.de" || p["enabled"] != true || p["password"] != "pw" {
		t.Errorf("body = %v", p)
	}
	opts, _ := p["options"].(map[string]any)
	for _, k := range []string{"ignore_change_password_upon_first_use", "ignore_password_expiry", "ignore_lockout_failure_attempts"} {
		if opts[k] != true {
			t.Errorf("option %s = %v, want true", k, opts[k])
		}
	}
	if tw.UserID != "u-new" || tw.Email != "dennis.p@dhbw.de" || tw.DomainID != "dom-1" {
		t.Errorf("twin = %+v", tw)
	}
}

func TestEnsureTwin_ExistingTwinNoPost(t *testing.T) {
	s := newTwinStub(t)
	s.users = []map[string]any{{"id": "u-t", "name": "a@b.de:robot", "domain_id": "dom-1", "twin_of": "a@b.de"}}
	tw, err := s.client().EnsureTwin(&users.User{ID: "u-p", DomainID: "dom-1"}, "a@b.de", "pw")
	if err != nil || len(s.posts) != 0 || tw.UserID != "u-t" {
		t.Fatalf("twin = %+v, posts = %d, err = %v", tw, len(s.posts), err)
	}
}

func TestEnsureTwin_ConflictFindsTheOtherOne(t *testing.T) {
	s := newTwinStub(t)
	s.conflict = true
	tw, err := s.client().EnsureTwin(&users.User{ID: "u-p", DomainID: "dom-1"}, "a@b.de", "pw")
	if err != nil || tw.UserID != "u-new" {
		t.Fatalf("twin = %+v, err = %v", tw, err)
	}
}

func TestEnsureTwin_RefusesASquatterOfTheName(t *testing.T) {
	for _, conflict := range []bool{false, true} {
		s := newTwinStub(t)
		s.users = []map[string]any{{"id": "u-sq", "name": "a@b.de:robot", "domain_id": "dom-1", "description": "foreign"}}
		s.conflict = conflict
		if _, err := s.client().EnsureTwin(&users.User{ID: "u-p", DomainID: "dom-1"}, "a@b.de", "pw"); err == nil {
			t.Errorf("conflict=%v: want an error for a user without twin_of", conflict)
		}
	}
	s := newTwinStub(t)
	s.users = []map[string]any{{"id": "u-o", "name": "a@b.de:robot", "domain_id": "dom-1", "twin_of": "other@b.de"}}
	if _, err := s.client().EnsureTwin(&users.User{ID: "u-p", DomainID: "dom-1"}, "a@b.de", "pw"); err == nil {
		t.Error("want an error for a twin of another person")
	}
}

func TestListTwins(t *testing.T) {
	s := newTwinStub(t)
	s.users = []map[string]any{
		{"id": "u1", "name": "a@b.de", "domain_id": "d"},
		{"id": "u2", "name": "a@b.de:robot", "domain_id": "d", "twin_of": "A@b.de"},
		{"id": "u3", "name": "x:robot", "domain_id": "d"},
	}
	got, err := s.client().ListTwins()
	if err != nil || len(got) != 1 || got["a@b.de"].UserID != "u2" || got["a@b.de"].DomainID != "d" {
		t.Fatalf("got %+v, err %v", got, err)
	}
}

func sortedOps(s *twinStub) []string {
	out := append([]string(nil), s.ops...)
	sort.Strings(out)
	return out
}

func TestMirrorTwin_GroupsOnlyManagedOnes(t *testing.T) {
	s := newTwinStub(t)
	s.groupsOf["u-p"] = []map[string]any{group("g-a", "managed-a"), {"id": "g-x", "name": "other-x", "description": "foreign"}}
	s.groupsOf["u-t"] = []map[string]any{group("g-b", "managed-b"), {"id": "g-y", "name": "other-y", "description": "foreign"}}
	res, err := s.client().MirrorTwin(&users.User{ID: "u-p", Enabled: true}, Twin{UserID: "u-t", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"addgroup g-a u-t", "delgroup g-b u-t"}
	if got := sortedOps(s); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("ops = %v, want %v", got, want)
	}
	if res.GroupsAdded != 1 || res.GroupsRemoved != 1 {
		t.Errorf("res = %+v", res)
	}
}

func TestMirrorTwin_RolesOnlyMemberReaderOnManagedProjects(t *testing.T) {
	s := newTwinStub(t)
	s.managedProj["P"] = true
	s.assigns["u-p"] = [][2]string{{"P", "r-member"}, {"Q", "r-admin"}, {"P", "r-admin"}}
	res, err := s.client().MirrorTwin(&users.User{ID: "u-p", Enabled: true}, Twin{UserID: "u-t", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	if got := sortedOps(s); len(got) != 1 || got[0] != "addrole P u-t r-member" {
		t.Errorf("ops = %v", got)
	}
	if res.RolesAdded != 1 || res.RolesRemoved != 0 {
		t.Errorf("res = %+v", res)
	}
}

func TestMirrorTwin_DemotionSwapsTheRole(t *testing.T) {
	s := newTwinStub(t)
	s.managedProj["P"] = true
	s.assigns["u-p"] = [][2]string{{"P", "r-reader"}}
	s.assigns["u-t"] = [][2]string{{"P", "r-member"}, {"Q", "r-admin"}}
	res, err := s.client().MirrorTwin(&users.User{ID: "u-p", Enabled: true}, Twin{UserID: "u-t", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"addrole P u-t r-reader", "delrole P u-t r-member"}
	if got := sortedOps(s); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("ops = %v, want %v", got, want)
	}
	if res.RolesAdded != 1 || res.RolesRemoved != 1 {
		t.Errorf("res = %+v", res)
	}
}

func TestMirrorTwin_StableWhenInSync(t *testing.T) {
	s := newTwinStub(t)
	s.managedProj["P"] = true
	s.groupsOf["u-p"] = []map[string]any{group("g-a", "managed-a")}
	s.groupsOf["u-t"] = []map[string]any{group("g-a", "managed-a")}
	s.assigns["u-p"] = [][2]string{{"P", "r-member"}}
	s.assigns["u-t"] = [][2]string{{"P", "r-member"}}
	res, err := s.client().MirrorTwin(&users.User{ID: "u-p", Enabled: true}, Twin{UserID: "u-t", Enabled: true})
	if err != nil || len(s.ops) != 0 || res != (MirrorResult{}) {
		t.Fatalf("ops = %v, res = %+v, err = %v", s.ops, res, err)
	}
}

func TestDeleteTwin(t *testing.T) {
	s := newTwinStub(t)
	s.users = []map[string]any{{"id": "u-t", "name": "a:robot"}}
	if err := s.client().DeleteTwin(Twin{UserID: "u-t"}); err != nil || len(s.ops) != 1 || s.ops[0] != "deleteuser u-t" {
		t.Fatalf("ops = %v, err = %v", s.ops, err)
	}
}

func TestResolveUserEmail_TwinIsEmpty(t *testing.T) {
	u := &users.User{Name: "a@b.de:robot", Extra: map[string]any{"twin_of": "a@b.de", "email": "a@b.de"}}
	if got := resolveUserEmail(u); got != "" {
		t.Errorf("resolveUserEmail = %q, want empty", got)
	}
}

func TestMemberSync_LeavesTwinsAlone(t *testing.T) {
	stub := newEC2Stub(t)
	stub.roles = map[string]string{"r-member": "member"}
	stub.users = map[string]string{"u-twin": "a@b.de:robot", "u-kept": "kept@example.edu"}
	stub.twins = map[string]string{"u-twin": "a@b.de"}
	stub.assign("u-twin", "r-member")
	stub.assign("u-kept", "r-member")
	if _, err := stub.client().SyncProjectMembers("p1", []DesiredMember{{Email: "kept@example.edu", RoleName: "member"}}); err != nil {
		t.Fatal(err)
	}
	if len(stub.unassigned) != 0 {
		t.Errorf("unassigned = %v, want none", stub.unassigned)
	}
	info, err := stub.client().ListProjectMemberInfo("p1")
	if err != nil || len(info) != 1 || info[0].Email != "kept@example.edu" {
		t.Errorf("info = %+v, err = %v", info, err)
	}
}

func TestCollectOrphanedManagedUsers_NoTwin(t *testing.T) {
	s := newTwinStub(t)
	s.users = []map[string]any{{"id": "u-t", "name": "a@b.de:robot", "description": TwinDescription, "twin_of": "a@b.de"}}
	got, err := s.client().CollectOrphanedManagedUsers()
	if err != nil || len(got) != 0 {
		t.Fatalf("got %v, err %v", got, err)
	}
}

// narrowed returns a client like svc-os-mgt on staging: its own identity client carries a domain-scoped token, which Keystone answers with the users of that domain only (none of the stub's, here), and the stub is reachable only through the project-scoped identity client, which sees every domain. Any other call on the domain-scoped client is recorded.
func (s *twinStub) narrowed(t *testing.T) (*OpenStackClient, *[]string) {
	t.Helper()
	var asked []string
	var mu sync.Mutex
	domain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		asked = append(asked, r.Method+" "+r.URL.Path)
		mu.Unlock()
		if r.Method == http.MethodGet && r.URL.Path == "/users" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"users":[]}`))
			return
		}
		w.WriteHeader(http.StatusForbidden)
	}))
	t.Cleanup(domain.Close)
	c := s.client()
	c.projectScoped.Store(&projectScopedServices{identity: c.Identity})
	c.Identity = &gophercloud.ServiceClient{Endpoint: domain.URL + "/", ProviderClient: &gophercloud.ProviderClient{}}
	return c, &asked
}

// The finding on staging: the person lives in "default", the service's token is scoped to its own domain, so a lookup through that token finds nobody and the request answered 409 no_account.
func TestFindPerson_SeesOtherDomainsThroughTheProjectScopedClient(t *testing.T) {
	s := newTwinStub(t)
	s.users = []map[string]any{{"id": "u-p", "name": "s1@example.edu", "domain_id": "default"}}
	c, asked := s.narrowed(t)
	p, err := c.FindPerson("s1@example.edu")
	if err != nil || p == nil || p.ID != "u-p" {
		t.Fatalf("person = %+v, err = %v, want u-p", p, err)
	}
	if len(*asked) != 0 {
		t.Errorf("domain-scoped client asked: %v", *asked)
	}
}

// With federated provisioning the person is the account in the IdP's domain, not a namesake elsewhere.
func TestFindPerson_FederatedTakesTheIdPsDomain(t *testing.T) {
	s := newTwinStub(t)
	s.users = []map[string]any{
		{"id": "u-other", "name": "s1@example.edu", "domain_id": "dhbw-managed"},
		{"id": "u-p", "name": "s1@example.edu", "domain_id": "default"},
	}
	c, _ := s.narrowed(t)
	c.SetFederationConfig(true, "idp", "openid", "default")
	p, err := c.FindPerson("s1@example.edu")
	if err != nil || p == nil || p.ID != "u-p" {
		t.Fatalf("person = %+v, err = %v, want u-p from the IdP's domain", p, err)
	}
}

func TestFindUserInDomain_OnlyThatDomain(t *testing.T) {
	s := newTwinStub(t)
	s.users = []map[string]any{{"id": "u-p", "name": "a@b.de", "domain_id": "default"}}
	c, _ := s.narrowed(t)
	if p, err := c.FindUserInDomain("a@b.de", "default"); err != nil || p == nil || p.ID != "u-p" {
		t.Fatalf("in default: %+v, %v", p, err)
	}
	if p, err := c.FindUserInDomain("a@b.de", "other"); err != nil || p != nil {
		t.Fatalf("in other: %+v, %v, want nil", p, err)
	}
}

// Twins live in their person's domain; listed through the domain-scoped token they were never seen, so the reconciler never mirrored or deleted them and the list of credentials stayed empty.
func TestListTwins_SeesEveryDomain(t *testing.T) {
	s := newTwinStub(t)
	s.users = []map[string]any{{"id": "u-t", "name": "a@b.de:robot", "domain_id": "default", "twin_of": "a@b.de"}}
	c, asked := s.narrowed(t)
	got, err := c.ListTwins()
	if err != nil || got["a@b.de"].UserID != "u-t" {
		t.Fatalf("got %+v, err %v", got, err)
	}
	if len(*asked) != 0 {
		t.Errorf("domain-scoped client asked: %v", *asked)
	}
}

// The app always calls SetFederationConfig, so the IdP's domain is "default" even with federation off; then the person may live in any domain.
func TestFindPerson_WithoutFederationAnyDomain(t *testing.T) {
	s := newTwinStub(t)
	s.users = []map[string]any{{"id": "u-p", "name": "a@b.de", "domain_id": "dhbw-managed"}}
	c, _ := s.narrowed(t)
	c.SetFederationConfig(false, "", "", "")
	if p, err := c.FindPerson("a@b.de"); err != nil || p == nil || p.ID != "u-p" {
		t.Fatalf("person = %+v, err = %v, want u-p", p, err)
	}
}

func TestMirrorTwin_DisablesTheTwinOfADisabledPerson(t *testing.T) {
	s := newTwinStub(t)
	s.users = []map[string]any{{"id": "u-t", "name": "a@b.de:robot", "enabled": true}}
	res, err := s.client().MirrorTwin(&users.User{ID: "u-p", Enabled: false}, Twin{UserID: "u-t", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	if !res.EnabledChanged {
		t.Errorf("res = %+v", res)
	}
	if len(s.patches) != 1 || s.patches[0]["enabled"] != false {
		t.Errorf("patches = %v", s.patches)
	}
}

func TestMirrorTwin_EnablesTheTwinOfAnEnabledPerson(t *testing.T) {
	s := newTwinStub(t)
	s.users = []map[string]any{{"id": "u-t", "name": "a@b.de:robot", "enabled": false}}
	res, err := s.client().MirrorTwin(&users.User{ID: "u-p", Enabled: true}, Twin{UserID: "u-t", Enabled: false})
	if err != nil || !res.EnabledChanged || len(s.patches) != 1 || s.patches[0]["enabled"] != true {
		t.Fatalf("res = %+v, err = %v, patches = %v", res, err, s.patches)
	}
}

// A refused enabled PATCH must not leave the twin of a person who lost the project with the role: groups and roles are synced all the same, and the error is returned at the end.
func TestMirrorTwin_FailedEnabledPatchStillRemovesRoles(t *testing.T) {
	s := newTwinStub(t)
	s.patchFail = true
	s.managedProj["P"] = true
	s.groupsOf["u-t"] = []map[string]any{group("g-b", "managed-b")}
	s.assigns["u-t"] = [][2]string{{"P", "r-member"}}
	s.users = []map[string]any{{"id": "u-t", "name": "a@b.de:robot", "enabled": true}}
	res, err := s.client().MirrorTwin(&users.User{ID: "u-p", Enabled: false}, Twin{UserID: "u-t", Enabled: true})
	if err == nil || !strings.Contains(err.Error(), "enabled") {
		t.Fatalf("err = %v, want the PATCH error", err)
	}
	want := []string{"delgroup g-b u-t", "delrole P u-t r-member"}
	if got := sortedOps(s); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("ops = %v, want %v", got, want)
	}
	if res.RolesRemoved != 1 || res.GroupsRemoved != 1 || res.EnabledChanged {
		t.Errorf("res = %+v", res)
	}
}

// Empty ids would list every assignment of the cloud: nothing is touched.
func TestMirrorTwin_RefusesEmptyIds(t *testing.T) {
	for name, c := range map[string]struct {
		person *users.User
		twin   Twin
	}{
		"nil person":    {nil, Twin{UserID: "u-t"}},
		"empty person":  {&users.User{}, Twin{UserID: "u-t"}},
		"empty twin id": {&users.User{ID: "u-p"}, Twin{}},
	} {
		s := newTwinStub(t)
		s.managedProj["P"] = true
		s.assigns[""] = [][2]string{{"P", "r-member"}}
		if _, err := s.client().MirrorTwin(c.person, c.twin); err == nil {
			t.Errorf("%s: want an error", name)
		}
		if len(s.ops) != 0 || len(s.patches) != 0 || len(s.assignQuery) != 0 {
			t.Errorf("%s: touched keystone: ops %v, patches %v, queries %v", name, s.ops, s.patches, s.assignQuery)
		}
	}
	s := newTwinStub(t)
	c := s.client()
	if _, err := c.TwinProjectIDs(""); err == nil {
		t.Error("TwinProjectIDs with an empty id: want an error")
	}
	if _, err := c.managedGroupIDs(""); err == nil {
		t.Error("managedGroupIDs with an empty id: want an error")
	}
	if _, err := c.directTwinRoles("", nil, nil); err == nil {
		t.Error("directTwinRoles with an empty id: want an error")
	}
	if len(s.assignQuery) != 0 {
		t.Errorf("queries %v", s.assignQuery)
	}
}

func TestMirrorTwin_NoPatchWhenEnabledEqual(t *testing.T) {
	for _, en := range []bool{true, false} {
		s := newTwinStub(t)
		res, err := s.client().MirrorTwin(&users.User{ID: "u-p", Enabled: en}, Twin{UserID: "u-t", Enabled: en})
		if err != nil || res.EnabledChanged || len(s.patches) != 0 {
			t.Errorf("enabled=%v: res = %+v, err = %v, patches = %v", en, res, err, s.patches)
		}
	}
}

func TestTwinProjectIDs(t *testing.T) {
	s := newTwinStub(t)
	s.assigns["u-t"] = [][2]string{{"P", "r-member"}, {"P", "r-reader"}, {"Q", "r-admin"}, {"domain:D", "r-admin"}}
	got, err := s.client().TwinProjectIDs("u-t")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || !got["P"] || !got["Q"] {
		t.Errorf("got %v", got)
	}
	if len(s.assignQuery) != 1 || !strings.Contains(s.assignQuery[0], "user.id=u-t") || !strings.Contains(s.assignQuery[0], "effective") {
		t.Errorf("query = %v", s.assignQuery)
	}
}
