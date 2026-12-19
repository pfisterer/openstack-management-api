package webserver_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pfisterer/openstack-management-api/internal/common"
	"github.com/pfisterer/openstack-management-api/internal/core/model"
	"github.com/pfisterer/openstack-management-api/internal/core/tree"
	"github.com/pfisterer/openstack-management-api/internal/dev"
	"github.com/pfisterer/openstack-management-api/internal/identity"
	"github.com/pfisterer/openstack-management-api/internal/provider/openstack/catalog"
	osclient "github.com/pfisterer/openstack-management-api/internal/provider/openstack/client"
	"github.com/pfisterer/openstack-management-api/internal/provider/openstack/credentials"
	"github.com/pfisterer/openstack-management-api/internal/webserver"
)

// fakeCredentials is the credentials service in memory: the credentials of a person are numbered, the secret of the n-th is "os-secret-n" and appears only in the clouds.yaml that Issue returns.
type fakeCredentials struct {
	mu       sync.Mutex
	next     int
	maxTTL   time.Duration
	issueErr error
	creds    map[string][]osclient.AppCredential
}

func (f *fakeCredentials) Issue(email string, projects []credentials.Project, name string, ttl *time.Duration, ephemeral bool) ([]credentials.Issued, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.issueErr != nil {
		return nil, "", f.issueErr
	}
	if (ttl == nil && f.maxTTL > 0) || (ttl != nil && f.maxTTL > 0 && *ttl > f.maxTTL) {
		return nil, "", fmt.Errorf("%w: at most %s", credentials.ErrTTL, f.maxTTL)
	}
	if f.creds == nil {
		f.creds = map[string][]osclient.AppCredential{}
	}
	var out []credentials.Issued
	var yaml strings.Builder
	for _, p := range projects {
		f.next++
		cr := osclient.AppCredential{ID: fmt.Sprintf("cred-%d", f.next), Name: fmt.Sprintf("%s #%06d", name, f.next), ProjectID: p.KeystoneProjectID, Roles: []string{"member"}, Description: credentials.DescriptionPrefix + name}
		if ephemeral {
			cr.Description = credentials.EphemeralDescriptionPrefix + name
		}
		if ttl != nil {
			t := time.Now().UTC().Add(*ttl)
			cr.ExpiresAt = &t
		}
		f.creds[email] = append(f.creds[email], cr)
		out = append(out, credentials.Issued{Project: p, Credential: cr})
		fmt.Fprintf(&yaml, "%s: os-secret-%d\n", p.Name, f.next)
	}
	return out, yaml.String(), nil
}

func (f *fakeCredentials) List(email string) ([]osclient.AppCredential, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]osclient.AppCredential(nil), f.creds[email]...), nil
}

func (f *fakeCredentials) Delete(email, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i, c := range f.creds[email] {
		if c.ID == id {
			f.creds[email] = append(f.creds[email][:i:i], f.creds[email][i+1:]...)
			return nil
		}
	}
	return credentials.ErrNotFound
}

func (f *fakeCredentials) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.creds {
		n += len(c)
	}
	return n
}

type credentialsEnv struct {
	tr   testTree
	h    http.Handler
	as   func(user string) http.Handler
	fake *fakeCredentials
}

func newCredentialsEnv(t *testing.T, maxTTLHours int) credentialsEnv {
	t.Helper()
	fake := &fakeCredentials{maxTTL: time.Duration(maxTTLHours) * time.Hour}
	tr := newTestTree(t, objectStorageNodes(), testAccounting)
	configure := func(c *webserver.SetupConfig) {
		c.API.OpenStackCredentials = &webserver.OpenStackCredentialsConfig{Service: fake, MaxTTLHours: maxTTLHours, AuthURL: "https://keystone.example/v3", Region: "RegionOne"}
	}
	return credentialsEnv{tr: tr, h: tr.router(configure), fake: fake, as: func(user string) http.Handler {
		return tr.router(configure, func(c *webserver.SetupConfig) { c.AuthMiddleware = dev.DummyAuthMiddleware(user) })
	}}
}

func postCredentials(t *testing.T, h http.Handler, body any) *httptest.ResponseRecorder {
	t.Helper()
	return do(t, h, http.MethodPost, "/v1/openstack-credentials", "", body)
}

func nodeOf(t *testing.T, env credentialsEnv, id string) model.Node {
	t.Helper()
	n, err := env.tr.store.GetNode(context.Background(), id)
	if err != nil || n == nil {
		t.Fatalf("read %s: %v", id, err)
	}
	return *n
}

// The owner creates a credential: the answer has the clouds.yaml with the secret; the list has none, names the project; the history has id and name, never the secret; delete takes it back and says so in the history.
func TestOpenStackCredentials_CreateListDelete(t *testing.T) {
	env := newCredentialsEnv(t, 0)
	rr := postCredentials(t, env.as(userFaculty), map[string]any{"node_ids": []string{"p_001"}, "name": "laptop", "expires_in_hours": 24})
	assertStatus(t, rr, http.StatusCreated)
	var created webserver.OpenStackCredentialsCreated
	mustDecode(t, rr, &created)
	if len(created.Credentials) != 1 || !strings.Contains(created.CloudsYAML, "os-secret-1") {
		t.Fatalf("created %+v", created)
	}
	c := created.Credentials[0]
	if c.NodeID != "p_001" || c.KeystoneProjectID != "ks-p001" || c.ProjectName == "" || c.ExpiresAt == nil || !strings.HasPrefix(c.Name, "laptop #") {
		t.Errorf("credential %+v", c)
	}
	if strings.Contains(rr.Body.String(), "applicationCredentialSecret") || strings.Count(rr.Body.String(), "os-secret-1") != 1 {
		t.Errorf("the secret is somewhere but in clouds_yaml: %s", rr.Body.String())
	}

	rr = do(t, env.as(userFaculty), http.MethodGet, "/v1/openstack-credentials", "", nil)
	assertStatus(t, rr, http.StatusOK)
	if strings.Contains(rr.Body.String(), "os-secret") || strings.Contains(rr.Body.String(), "clouds_yaml") {
		t.Errorf("the list carries a secret: %s", rr.Body.String())
	}
	var list []webserver.OpenStackCredentialListItem
	mustDecode(t, rr, &list)
	if len(list) != 1 || list[0].ID != c.ID || list[0].NodeID != "p_001" || list[0].ProjectName != c.ProjectName || len(list[0].Roles) != 1 || list[0].Roles[0] != "member" {
		t.Errorf("list %+v", list)
	}
	// Somebody else's list does not have it.
	rr = do(t, env.as(userMember), http.MethodGet, "/v1/openstack-credentials", "", nil)
	if strings.TrimSpace(rr.Body.String()) != "[]" {
		t.Errorf("the member's list: %s", rr.Body.String())
	}

	n := nodeOf(t, env, "p_001")
	last := n.History[len(n.History)-1]
	if last.Event != "openstack_credential_created" || last.Reason == nil || *last.Reason != c.ID+" "+c.Name || last.Actor != userFaculty {
		t.Errorf("history %+v", last)
	}

	assertStatus(t, do(t, env.as(userFaculty), http.MethodDelete, "/v1/openstack-credentials/"+c.ID, "", nil), http.StatusNoContent)
	n = nodeOf(t, env, "p_001")
	last = n.History[len(n.History)-1]
	if last.Event != "openstack_credential_deleted" || last.Reason == nil || *last.Reason != c.ID+" "+c.Name {
		t.Errorf("history %+v", last)
	}
	if env.fake.count() != 0 {
		t.Error("the credential is still there")
	}
	for _, e := range n.History {
		if e.Reason != nil && strings.Contains(*e.Reason, "os-secret") {
			t.Errorf("the secret is in the history: %+v", e)
		}
	}
	if raw := fmt.Sprintf("%+v", n); strings.Contains(raw, "os-secret") {
		t.Error("the secret is stored with the project")
	}
}

// A member with role reader may create one (the student reads p_001), and a member through a group (p_003); the credential of two projects comes in one answer.
func TestOpenStackCredentials_ReaderAndGroup(t *testing.T) {
	env := newCredentialsEnv(t, 0)
	assertStatus(t, postCredentials(t, env.as(userStudent), map[string]any{"node_ids": []string{"p_001"}, "name": "ro"}), http.StatusCreated)
	rr := postCredentials(t, env.as(userStudent), map[string]any{"node_ids": []string{"p_001", "p_003"}, "name": "both"})
	assertStatus(t, rr, http.StatusCreated)
	var created webserver.OpenStackCredentialsCreated
	mustDecode(t, rr, &created)
	if len(created.Credentials) != 2 {
		t.Errorf("%+v", created)
	}
}

// Without membership (the manager of the budget, the root admin), none; a pending project is a conflict; a missing one is not found; one project of two that is not allowed refuses all and creates nothing.
func TestOpenStackCredentials_Refused(t *testing.T) {
	env := newCredentialsEnv(t, 0)
	for _, user := range []string{userCSAdmin, userRoot, userBio} {
		assertStatus(t, postCredentials(t, env.as(user), map[string]any{"node_ids": []string{"p_001"}, "name": "x"}), http.StatusForbidden)
	}
	assertStatus(t, postCredentials(t, env.as(userStudent), map[string]any{"node_ids": []string{"p_002"}, "name": "x"}), http.StatusConflict)
	assertStatus(t, postCredentials(t, env.as(userFaculty), map[string]any{"node_ids": []string{"missing"}, "name": "x"}), http.StatusNotFound)
	// The faculty owns p_001 but is no member of p_003 by that name; the student is a member of p_003 and not allowed in p_002 (pending, 409 first), so use the manager's budget node as the second: a budget has none.
	rr := postCredentials(t, env.as(userFaculty), map[string]any{"node_ids": []string{"p_001", "b_cs_faculty"}, "name": "x"})
	if rr.Code < 400 {
		t.Errorf("a budget among the projects: %d", rr.Code)
	}
	assertStatus(t, postCredentials(t, env.as(userMember), map[string]any{"node_ids": []string{"p_001", "p_003"}, "name": "x"}), http.StatusForbidden)
	if env.fake.count() != 0 {
		t.Errorf("credentials were created: %+v", env.fake.creds)
	}
}

// Acting on behalf of somebody else does not hand the secret to the admin.
func TestOpenStackCredentials_ActAs(t *testing.T) {
	env := newCredentialsEnv(t, 0)
	rr := do(t, env.h, http.MethodPost, "/v1/openstack-credentials", userFaculty, map[string]any{"node_ids": []string{"p_001"}, "name": "x"})
	assertStatus(t, rr, http.StatusForbidden)
	if !strings.Contains(rr.Body.String(), "act_as_forbidden") || env.fake.count() != 0 {
		t.Errorf("%s", rr.Body.String())
	}
}

// The body: 1 to 20 projects without duplicates, a name of 1 to 64 characters without control characters, a lifetime of at least one hour; with a maximum lifetime one is required and may not exceed it.
func TestOpenStackCredentials_Validation(t *testing.T) {
	env := newCredentialsEnv(t, 0)
	hours := func(n int) *int { return &n }
	many := make([]string, 21)
	for i := range many {
		many[i] = fmt.Sprintf("p_%03d", i)
	}
	for name, body := range map[string]any{
		"no projects":   map[string]any{"node_ids": []string{}, "name": "x"},
		"null projects": map[string]any{"name": "x"},
		"21 projects":   map[string]any{"node_ids": many, "name": "x"},
		"duplicates":    map[string]any{"node_ids": []string{"p_001", "p_001"}, "name": "x"},
		"empty name":    map[string]any{"node_ids": []string{"p_001"}, "name": ""},
		"blank name":    map[string]any{"node_ids": []string{"p_001"}, "name": "   "},
		"long name":     map[string]any{"node_ids": []string{"p_001"}, "name": strings.Repeat("a", 65)},
		"control":       map[string]any{"node_ids": []string{"p_001"}, "name": "a\nb"},
		"zero hours":    map[string]any{"node_ids": []string{"p_001"}, "name": "x", "expires_in_hours": hours(0)},
		"negative":      map[string]any{"node_ids": []string{"p_001"}, "name": "x", "expires_in_hours": hours(-5)},
		"absurd":        map[string]any{"node_ids": []string{"p_001"}, "name": "x", "expires_in_hours": hours(1 << 40)},
		"not json":      "nope",
	} {
		if rr := postCredentials(t, env.as(userFaculty), body); rr.Code != http.StatusBadRequest {
			t.Errorf("%s: %d %s", name, rr.Code, rr.Body.String())
		}
	}
	if env.fake.count() != 0 {
		t.Error("credentials were created")
	}
	assertStatus(t, postCredentials(t, env.as(userFaculty), map[string]any{"node_ids": []string{"p_001"}, "name": strings.Repeat("ä", 64)}), http.StatusCreated)

	limited := newCredentialsEnv(t, 48)
	assertStatus(t, postCredentials(t, limited.as(userFaculty), map[string]any{"node_ids": []string{"p_001"}, "name": "x"}), http.StatusBadRequest)
	assertStatus(t, postCredentials(t, limited.as(userFaculty), map[string]any{"node_ids": []string{"p_001"}, "name": "x", "expires_in_hours": hours(49)}), http.StatusBadRequest)
	assertStatus(t, postCredentials(t, limited.as(userFaculty), map[string]any{"node_ids": []string{"p_001"}, "name": "x", "expires_in_hours": hours(48)}), http.StatusCreated)
}

// What the service answers with becomes the status: no account yet 409, OpenStack not connected 503, anything else 500 without its text.
func TestOpenStackCredentials_ServiceErrors(t *testing.T) {
	env := newCredentialsEnv(t, 0)
	body := map[string]any{"node_ids": []string{"p_001"}, "name": "x"}
	for _, tc := range []struct {
		err  error
		want int
	}{
		{msgNoAccount(), http.StatusConflict},
		{catalog.ErrUnavailable, http.StatusServiceUnavailable},
		{errors.New("keystone at 10.0.0.7 timed out for password hunter2"), http.StatusInternalServerError},
	} {
		env.fake.issueErr = tc.err
		rr := postCredentials(t, env.as(userFaculty), body)
		assertStatus(t, rr, tc.want)
		if strings.Contains(rr.Body.String(), "10.0.0.7") || strings.Contains(rr.Body.String(), "hunter2") {
			t.Errorf("the answer leaks: %s", rr.Body.String())
		}
	}
}

func msgNoAccount() error { return fmt.Errorf("issue: %w", credentials.ErrNoAccount) }

// Only a credential of one's own can be deleted: somebody else's, and a missing one, are 404 and nothing is deleted. Deleting needs no membership any more.
func TestOpenStackCredentials_Delete(t *testing.T) {
	env := newCredentialsEnv(t, 0)
	rr := postCredentials(t, env.as(userMember), map[string]any{"node_ids": []string{"p_001"}, "name": "m"})
	assertStatus(t, rr, http.StatusCreated)
	var created webserver.OpenStackCredentialsCreated
	mustDecode(t, rr, &created)
	id := created.Credentials[0].ID
	assertStatus(t, do(t, env.as(userFaculty), http.MethodDelete, "/v1/openstack-credentials/"+id, "", nil), http.StatusNotFound)
	assertStatus(t, do(t, env.as(userFaculty), http.MethodDelete, "/v1/openstack-credentials/missing", "", nil), http.StatusNotFound)
	if env.fake.count() != 1 {
		t.Fatal("a credential was deleted")
	}
	// The member loses the project's membership; the credential can still be taken back.
	n := nodeOf(t, env, "p_001")
	kept := n.AuthorizedUsers[:0]
	for _, au := range n.AuthorizedUsers {
		if au.Token != "user:"+userMember {
			kept = append(kept, au)
		}
	}
	n.AuthorizedUsers = kept
	if err := env.tr.store.UpsertNode(context.Background(), n); err != nil {
		t.Fatal(err)
	}
	assertStatus(t, do(t, env.as(userMember), http.MethodDelete, "/v1/openstack-credentials/"+id, "", nil), http.StatusNoContent)
}

// A read-only token neither creates nor deletes credentials (the global rule for REST), but lists them.
func TestOpenStackCredentials_ReadOnlyToken(t *testing.T) {
	fake := &fakeCredentials{}
	tr := newTestTree(t, objectStorageNodes(), testAccounting)
	lookup := func(_ context.Context, secret string) (identity.TokenLookupResult, error) {
		return identity.TokenLookupResult{Found: secret == readOnlySecret, Subject: userFaculty, ReadOnly: true}, nil
	}
	resolve := func(_ context.Context, _ *common.UserClaims) (common.TokenList, error) {
		return common.TokenList{"user:" + userFaculty}, nil
	}
	h := tr.router(func(c *webserver.SetupConfig) {
		c.AuthMiddleware = identity.CombinedAuthMiddleware(nil, lookup, resolve, tr.log)
		c.API.OpenStackCredentials = &webserver.OpenStackCredentialsConfig{Service: fake}
	})
	send := func(method, path, body string) int {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+readOnlySecret)
		req.Header.Set("Content-Type", "application/json")
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)
		return rr.Code
	}
	if got := send(http.MethodPost, "/v1/openstack-credentials", `{"node_ids":["p_001"],"name":"x"}`); got != http.StatusForbidden {
		t.Errorf("POST: %d", got)
	}
	if got := send(http.MethodDelete, "/v1/openstack-credentials/cred-1", ""); got != http.StatusForbidden {
		t.Errorf("DELETE: %d", got)
	}
	if got := send(http.MethodGet, "/v1/openstack-credentials", ""); got != http.StatusOK {
		t.Errorf("GET: %d", got)
	}
	if fake.count() != 0 {
		t.Error("a credential was created")
	}
}

// Without the configuration the routes do not exist and /v1/config does not name them; with it, /v1/config says the lifetime, the auth URL and the region.
func TestOpenStackCredentials_Config(t *testing.T) {
	off := setupRouter(t)
	assertStatus(t, do(t, off, http.MethodGet, "/v1/openstack-credentials", "", nil), http.StatusNotFound)
	assertStatus(t, do(t, off, http.MethodPost, "/v1/openstack-credentials", "", map[string]any{"node_ids": []string{"p_001"}, "name": "x"}), http.StatusNotFound)
	assertStatus(t, do(t, off, http.MethodDelete, "/v1/openstack-credentials/x", "", nil), http.StatusNotFound)
	rr := do(t, off, http.MethodGet, "/v1/config", "", nil)
	assertStatus(t, rr, http.StatusOK)
	if strings.Contains(rr.Body.String(), "openstackCredentials") {
		t.Errorf("config names them: %s", rr.Body.String())
	}

	env := newCredentialsEnv(t, 720)
	rr = do(t, env.h, http.MethodGet, "/v1/config", "", nil)
	assertStatus(t, rr, http.StatusOK)
	var cfg webserver.ConfigResponse
	mustDecode(t, rr, &cfg)
	if cfg.OpenStackCredentials == nil || *cfg.OpenStackCredentials != (webserver.OpenStackCredentialsInfo{MaxTTLHours: 720, AuthURL: "https://keystone.example/v3", Region: "RegionOne"}) {
		t.Errorf("%+v", cfg.OpenStackCredentials)
	}
	if !strings.Contains(rr.Body.String(), `"maxTtlHours":720`) || !strings.Contains(rr.Body.String(), `"authUrl":"https://keystone.example/v3"`) || !strings.Contains(rr.Body.String(), `"region":"RegionOne"`) {
		t.Errorf("%s", rr.Body.String())
	}
}

func historyEvents(n model.Node, event string) int {
	c := 0
	for _, e := range n.History {
		if e.Event == event {
			c++
		}
	}
	return c
}

// Ephemeral credentials (OpenTofu) are marked, listed as ephemeral and leave no history entry, neither on create nor on delete; ordinary ones are recorded as before.
func TestOpenStackCredentials_Ephemeral(t *testing.T) {
	env := newCredentialsEnv(t, 0)
	h := env.as(userFaculty)
	rr := postCredentials(t, h, map[string]any{"node_ids": []string{"p_001"}, "name": "tofu", "expires_in_hours": 1, "ephemeral": true})
	assertStatus(t, rr, http.StatusCreated)
	var created webserver.OpenStackCredentialsCreated
	mustDecode(t, rr, &created)
	eph := created.Credentials[0]
	if !eph.Ephemeral {
		t.Errorf("created credential not ephemeral: %+v", eph)
	}
	for _, d := range env.fake.creds {
		if len(d) != 1 || !credentials.IsEphemeral(d[0].Description) {
			t.Errorf("descriptions %+v", d)
		}
	}
	if got := historyEvents(nodeOf(t, env, "p_001"), tree.EventOpenStackCredentialCreated); got != 0 {
		t.Fatalf("ephemeral create wrote %d history entries", got)
	}

	rr = postCredentials(t, h, map[string]any{"node_ids": []string{"p_001"}, "name": "laptop", "expires_in_hours": 24})
	assertStatus(t, rr, http.StatusCreated)
	var ordinary webserver.OpenStackCredentialsCreated
	mustDecode(t, rr, &ordinary)
	if ordinary.Credentials[0].Ephemeral {
		t.Error("ordinary credential reported ephemeral")
	}
	if got := historyEvents(nodeOf(t, env, "p_001"), tree.EventOpenStackCredentialCreated); got != 1 {
		t.Fatalf("ordinary create: %d history entries, want 1", got)
	}

	rr = do(t, h, http.MethodGet, "/v1/openstack-credentials", "", nil)
	assertStatus(t, rr, http.StatusOK)
	var list []webserver.OpenStackCredentialListItem
	mustDecode(t, rr, &list)
	flags := map[string]bool{}
	for _, it := range list {
		flags[it.ID] = it.Ephemeral
	}
	if len(list) != 2 || !flags[eph.ID] || flags[ordinary.Credentials[0].ID] {
		t.Errorf("list flags %v", flags)
	}

	assertStatus(t, do(t, h, http.MethodDelete, "/v1/openstack-credentials/"+eph.ID, "", nil), http.StatusNoContent)
	if got := historyEvents(nodeOf(t, env, "p_001"), tree.EventOpenStackCredentialDeleted); got != 0 {
		t.Fatalf("ephemeral delete wrote %d history entries", got)
	}
	assertStatus(t, do(t, h, http.MethodDelete, "/v1/openstack-credentials/"+ordinary.Credentials[0].ID, "", nil), http.StatusNoContent)
	if got := historyEvents(nodeOf(t, env, "p_001"), tree.EventOpenStackCredentialDeleted); got != 1 {
		t.Fatalf("ordinary delete: %d history entries, want 1", got)
	}
}
