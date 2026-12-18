package webserver_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/pfisterer/openstack-management-api/internal/common"
	"github.com/pfisterer/openstack-management-api/internal/core/model"
	"github.com/pfisterer/openstack-management-api/internal/dev"
	"github.com/pfisterer/openstack-management-api/internal/identity"
	osclient "github.com/pfisterer/openstack-management-api/internal/provider/openstack/client"
	"github.com/pfisterer/openstack-management-api/internal/provider/openstack/rgw"
	"github.com/pfisterer/openstack-management-api/internal/webserver"
)

// userMember is a direct member with role member of p_001 in the object storage tests.
const userMember = "member@cs.example"

// fakeS3Keys is Keystone's side of S3 keys in memory: a person's Keystone user is "ks-<email>", the keys are numbered.
type fakeS3Keys struct {
	mu    sync.Mutex
	next  int
	creds []osclient.EC2Credential
}

func (f *fakeS3Keys) KeystoneUserID(email string) (string, error) { return "ks-" + email, nil }

func (f *fakeS3Keys) ListEC2Credentials(userID, projectID string) ([]osclient.EC2Credential, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []osclient.EC2Credential
	for _, c := range f.creds {
		if c.UserID == userID && c.ProjectID == projectID {
			c.Secret = ""
			out = append(out, c)
		}
	}
	return out, nil
}

func (f *fakeS3Keys) CreateEC2Credential(userID, projectID string) (osclient.EC2Credential, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.next++
	c := osclient.EC2Credential{Access: fmt.Sprintf("AK%d", f.next), Secret: fmt.Sprintf("very-secret-%d", f.next), UserID: userID, ProjectID: projectID}
	f.creds = append(f.creds, c)
	return c, nil
}

func (f *fakeS3Keys) DeleteEC2Credential(userID, access string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i, c := range f.creds {
		if c.UserID == userID && c.Access == access {
			f.creds = append(f.creds[:i], f.creds[i+1:]...)
			return nil
		}
	}
	return errors.New("not found")
}

func (f *fakeS3Keys) has(access string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, c := range f.creds {
		if c.Access == access {
			return true
		}
	}
	return false
}

// objectGB is an object storage resource of the catalogue.
var objectGB = osclient.ManagedResource{ID: "object-gb", Name: "Object storage", Unit: "GB", RGWQuota: true}

// objectStorageNodes is the mock tree with Keystone projects for p_001 (approved, owner faculty, reader student, now also a direct member) and p_003 (change pending, owner faculty, the student a member through the group of their course), and 50 GB of object storage for p_001. p_002 is pending and has none.
func objectStorageNodes() []model.Node {
	nodes := mockNodes()
	for i := range nodes {
		switch nodes[i].ID {
		case "p_001":
			nodes[i].Bindings = map[string]model.Binding{osclient.Provider: {ExternalID: "ks-p001"}}
			nodes[i].AuthorizedUsers = append(nodes[i].AuthorizedUsers, common.AuthorizedUser{Token: "user:" + userMember, Role: "member"})
			nodes[i].Limit["object-gb"] = 50
		case "p_003":
			nodes[i].Bindings = map[string]model.Binding{osclient.Provider: {ExternalID: "ks-p003"}}
			nodes[i].AuthorizedUsers = append(nodes[i].AuthorizedUsers, common.AuthorizedUser{Token: dev.CourseStudierendeGroup, Role: "member"})
		}
	}
	return nodes
}

// objectStorageEnv is the routers over one tree of objectStorageNodes with object storage configured: keys, the given RGW admin (nil: none) and a catalogue with object-gb when withResource. h has the root admin signed in (others are reached by X-Act-As); as(user) has user signed in, which creating a key needs, since it is refused under X-Act-As.
type objectStorageEnv struct {
	tr testTree
	h  http.Handler
	as func(user string) http.Handler
}

func newObjectStorageEnv(t *testing.T, keys *fakeS3Keys, admin rgw.Admin, withResource bool) objectStorageEnv {
	t.Helper()
	tr := newTestTree(t, objectStorageNodes(), testAccounting)
	configure := func(c *webserver.SetupConfig) {
		c.API.ObjectStorage = &webserver.ObjectStorageConfig{Endpoint: "https://s3.example:6780", Region: "DHBW-MA", Admin: admin, Keys: keys}
		if withResource {
			c.API.Catalog = common.StaticCatalog(osclient.CoreResources(append(append([]osclient.ManagedResource{}, managedResources...), objectGB)))
		}
	}
	return objectStorageEnv{
		tr: tr,
		h:  tr.router(configure),
		as: func(user string) http.Handler {
			return tr.router(configure, func(c *webserver.SetupConfig) { c.AuthMiddleware = dev.DummyAuthMiddleware(user) })
		},
	}
}

// objectStorageRouter is newObjectStorageEnv's router with the root admin signed in.
func objectStorageRouter(t *testing.T, keys *fakeS3Keys, admin rgw.Admin, withResource bool) http.Handler {
	t.Helper()
	return newObjectStorageEnv(t, keys, admin, withResource).h
}

// The owner and a direct member create keys and see them; the secret is in the answer of the creation and nowhere else.
func TestS3Credentials_CreateAndList(t *testing.T) {
	keys := &fakeS3Keys{}
	env := newObjectStorageEnv(t, keys, nil, false)
	h := env.h

	rr := do(t, env.as(userFaculty), http.MethodPost, "/v1/nodes/p_001/s3-credentials", "", nil)
	assertStatus(t, rr, http.StatusCreated)
	var created webserver.S3CredentialCreated
	mustDecode(t, rr, &created)
	if created.Access != "AK1" || created.Secret != "very-secret-1" || created.CreatedAt == "" {
		t.Fatalf("created %+v", created)
	}
	if !strings.Contains(keys.creds[0].UserID, userFaculty) || keys.creds[0].ProjectID != "ks-p001" {
		t.Errorf("key for %+v", keys.creds[0])
	}
	assertStatus(t, do(t, env.as(userMember), http.MethodPost, "/v1/nodes/p_001/s3-credentials", "", nil), http.StatusCreated)

	rr = do(t, h, http.MethodGet, "/v1/nodes/p_001/s3-credentials", userFaculty, nil)
	assertStatus(t, rr, http.StatusOK)
	if strings.Contains(rr.Body.String(), "very-secret") || strings.Contains(rr.Body.String(), "secret") {
		t.Errorf("the listing carries a secret: %s", rr.Body.String())
	}
	var list []webserver.S3Credential
	mustDecode(t, rr, &list)
	if len(list) != 1 || list[0].Access != "AK1" || list[0].CreatedAt == nil || *list[0].CreatedAt != created.CreatedAt {
		t.Errorf("owner's list %+v, want only AK1 with its time", list)
	}

	// The history has who and which key, never the secret.
	rr = do(t, h, http.MethodGet, "/v1/nodes/p_001", "", nil)
	if strings.Contains(rr.Body.String(), "very-secret") {
		t.Error("the secret is in the project")
	}
	var n model.Node
	mustDecode(t, rr, &n)
	found := false
	for _, e := range n.History {
		if e.Event == "s3_credential_created" && e.Reason != nil && *e.Reason == "AK1" && e.Actor == userFaculty {
			found = true
		}
	}
	if !found {
		t.Errorf("no history entry for AK1: %+v", n.History)
	}
}

// A reader, a manager of the budget, a stranger: no keys. A project that is not active or has no Keystone project: a conflict.
func TestS3Credentials_Refused(t *testing.T) {
	keys := &fakeS3Keys{}
	env := newObjectStorageEnv(t, keys, nil, false)
	h := env.h
	for _, user := range []string{userStudent, userCSAdmin, userRoot, userBio} {
		assertStatus(t, do(t, env.as(user), http.MethodPost, "/v1/nodes/p_001/s3-credentials", "", nil), http.StatusForbidden)
		assertStatus(t, do(t, h, http.MethodGet, "/v1/nodes/p_001/s3-credentials", user, nil), http.StatusForbidden)
	}
	assertStatus(t, do(t, env.as(userStudent), http.MethodPost, "/v1/nodes/p_002/s3-credentials", "", nil), http.StatusConflict)
	assertStatus(t, do(t, h, http.MethodGet, "/v1/nodes/p_002/s3-credentials", userStudent, nil), http.StatusConflict)
	assertStatus(t, do(t, env.as(userFaculty), http.MethodPost, "/v1/nodes/missing/s3-credentials", "", nil), http.StatusNotFound)
	if len(keys.creds) != 0 {
		t.Errorf("keys were created: %+v", keys.creds)
	}
}

// Only a key of one's own in this project can be deleted; anything else is 404 and nothing is deleted.
func TestS3Credentials_Delete(t *testing.T) {
	keys := &fakeS3Keys{}
	env := newObjectStorageEnv(t, keys, nil, false)
	h := env.h
	assertStatus(t, do(t, env.as(userMember), http.MethodPost, "/v1/nodes/p_001/s3-credentials", "", nil), http.StatusCreated)  // AK1, the member's
	assertStatus(t, do(t, env.as(userFaculty), http.MethodPost, "/v1/nodes/p_003/s3-credentials", "", nil), http.StatusCreated) // AK2, faculty's in p_003
	assertStatus(t, do(t, env.as(userFaculty), http.MethodPost, "/v1/nodes/p_001/s3-credentials", "", nil), http.StatusCreated) // AK3, faculty's in p_001

	assertStatus(t, do(t, h, http.MethodDelete, "/v1/nodes/p_001/s3-credentials/AK1", userFaculty, nil), http.StatusNotFound)
	assertStatus(t, do(t, h, http.MethodDelete, "/v1/nodes/p_001/s3-credentials/AK2", userFaculty, nil), http.StatusNotFound)
	assertStatus(t, do(t, h, http.MethodDelete, "/v1/nodes/p_001/s3-credentials/AK3", userStudent, nil), http.StatusForbidden)
	if !keys.has("AK1") || !keys.has("AK2") || !keys.has("AK3") {
		t.Fatalf("a key was deleted: %+v", keys.creds)
	}
	assertStatus(t, do(t, h, http.MethodDelete, "/v1/nodes/p_001/s3-credentials/AK3", userFaculty, nil), http.StatusNoContent)
	if keys.has("AK3") {
		t.Error("AK3 is still there")
	}
	var n model.Node
	mustDecode(t, do(t, h, http.MethodGet, "/v1/nodes/p_001", "", nil), &n)
	if last := n.History[len(n.History)-1]; last.Event != "s3_credential_deleted" || last.Reason == nil || *last.Reason != "AK3" || last.Actor != userFaculty {
		t.Errorf("history %+v", last)
	}
}

// storedS3Keys are the keys the project id remembers on its OpenStack binding, read from the store as persisted.
func storedS3Keys(t *testing.T, env objectStorageEnv, id string) []model.S3Key {
	t.Helper()
	n, err := env.tr.store.GetNode(context.Background(), id)
	if err != nil || n == nil {
		t.Fatalf("read %s: %v", id, err)
	}
	return n.Binding(osclient.Provider).S3Keys
}

// A member through a group with role member creates a key (the student is in group:wwi23seb#studierende, a member of p_003); the project's binding remembers it without its secret, and deleting the key forgets it.
func TestS3Credentials_GroupMember(t *testing.T) {
	keys := &fakeS3Keys{}
	env := newObjectStorageEnv(t, keys, nil, false)
	rr := do(t, env.as(userStudent), http.MethodPost, "/v1/nodes/p_003/s3-credentials", "", nil)
	assertStatus(t, rr, http.StatusCreated)
	var created webserver.S3CredentialCreated
	mustDecode(t, rr, &created)
	want := model.S3Key{Access: created.Access, UserID: "ks-" + userStudent, Email: userStudent, CreatedAt: created.CreatedAt}
	if got := storedS3Keys(t, env, "p_003"); len(got) != 1 || got[0] != want {
		t.Errorf("remembered %+v, want %+v", got, want)
	}
	n, err := env.tr.store.GetNode(context.Background(), "p_003")
	if err != nil {
		t.Fatal(err)
	}
	if raw, _ := json.Marshal(n); strings.Contains(string(raw), created.Secret) {
		t.Error("the secret is stored with the project")
	}

	rr = do(t, env.h, http.MethodGet, "/v1/nodes/p_003/s3-credentials", userStudent, nil)
	assertStatus(t, rr, http.StatusOK)
	var list []webserver.S3Credential
	mustDecode(t, rr, &list)
	if len(list) != 1 || list[0].Access != created.Access || list[0].CreatedAt == nil || *list[0].CreatedAt != created.CreatedAt {
		t.Errorf("list %+v", list)
	}
	// Still no key in p_001, where the student is a reader only.
	assertStatus(t, do(t, env.as(userStudent), http.MethodPost, "/v1/nodes/p_001/s3-credentials", "", nil), http.StatusForbidden)

	assertStatus(t, do(t, env.h, http.MethodDelete, "/v1/nodes/p_003/s3-credentials/"+created.Access, userStudent, nil), http.StatusNoContent)
	if got := storedS3Keys(t, env, "p_003"); len(got) != 0 {
		t.Errorf("still remembered after deleting: %+v", got)
	}
}

// The keys the portal remembers are in no node the API answers with, for nobody: not for the owner, a member, a manager of the budget or the root admin, not in a listing and not in the answer to a change.
func TestS3Keys_NotInNodeViews(t *testing.T) {
	keys := &fakeS3Keys{}
	env := newObjectStorageEnv(t, keys, nil, false)
	assertStatus(t, do(t, env.as(userFaculty), http.MethodPost, "/v1/nodes/p_001/s3-credentials", "", nil), http.StatusCreated)
	assertStatus(t, do(t, env.as(userMember), http.MethodPost, "/v1/nodes/p_001/s3-credentials", "", nil), http.StatusCreated)
	if len(storedS3Keys(t, env, "p_001")) != 2 {
		t.Fatal("setup: the keys are not remembered")
	}
	check := func(what string, rr *httptest.ResponseRecorder) {
		t.Helper()
		if rr.Code >= 300 {
			t.Errorf("%s: %d %s", what, rr.Code, rr.Body.String())
			return
		}
		if body := rr.Body.String(); strings.Contains(body, "s3_keys") || strings.Contains(body, "ks-"+userMember) {
			t.Errorf("%s carries the remembered keys: %s", what, body)
		}
	}
	for who, user := range map[string]string{"root admin": "", "owner": userFaculty, "member": userMember, "reader": userStudent, "manager": userCSAdmin} {
		check(who+": GET node", do(t, env.h, http.MethodGet, "/v1/nodes/p_001", user, nil))
		check(who+": mine", do(t, env.h, http.MethodGet, "/v1/nodes/mine", user, nil))
		check(who+": search", do(t, env.h, http.MethodGet, "/v1/nodes/search?q=Faculty", user, nil))
	}
	check("root admin: children", do(t, env.h, http.MethodGet, "/v1/nodes/b_cs_faculty/children", "", nil))
	check("root admin: to manage", do(t, env.h, http.MethodGet, "/v1/nodes/to-manage", "", nil))
	check("owner: rename", do(t, env.h, http.MethodPut, "/v1/nodes/p_001", userFaculty, map[string]any{"name": "Renamed sandbox"}))
	check("root admin: transfer", do(t, env.h, http.MethodPost, "/v1/nodes/p_001/transfer-owner", "", map[string]any{"new_owner": "user:" + userMember}))
	if len(storedS3Keys(t, env, "p_001")) != 2 {
		t.Error("the remembered keys were lost by hiding them")
	}
}

// A read-only token neither creates nor deletes keys (the global rule for REST).
func TestS3Credentials_ReadOnlyToken(t *testing.T) {
	keys := &fakeS3Keys{}
	tr := newTestTree(t, objectStorageNodes(), testAccounting)
	lookup := func(_ context.Context, secret string) (identity.TokenLookupResult, error) {
		return identity.TokenLookupResult{Found: secret == readOnlySecret, Subject: userFaculty, ReadOnly: true}, nil
	}
	resolve := func(_ context.Context, _ *common.UserClaims) (common.TokenList, error) {
		return common.TokenList{"user:" + userFaculty}, nil
	}
	h := tr.router(func(c *webserver.SetupConfig) {
		c.AuthMiddleware = identity.CombinedAuthMiddleware(nil, lookup, resolve, tr.log)
		c.API.ObjectStorage = &webserver.ObjectStorageConfig{Endpoint: "https://s3.example", Region: "r", Keys: keys}
	})
	send := func(method, path string) int {
		req := httptest.NewRequest(method, path, nil)
		req.Header.Set("Authorization", "Bearer "+readOnlySecret)
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)
		return rr.Code
	}
	if got := send(http.MethodPost, "/v1/nodes/p_001/s3-credentials"); got != http.StatusForbidden {
		t.Errorf("POST: %d", got)
	}
	if got := send(http.MethodDelete, "/v1/nodes/p_001/s3-credentials/AK1"); got != http.StatusForbidden {
		t.Errorf("DELETE: %d", got)
	}
	if got := send(http.MethodGet, "/v1/nodes/p_001/s3-credentials"); got != http.StatusOK {
		t.Errorf("GET: %d", got)
	}
	if len(keys.creds) != 0 {
		t.Error("a key was created")
	}
}

// Creating a key is refused on behalf of somebody (X-Act-As) but allowed with the person's own writing API token. Listing and deleting stay allowed under X-Act-As.
func TestS3Credentials_CreateNotOnBehalf(t *testing.T) {
	keys := &fakeS3Keys{}
	env := newObjectStorageEnv(t, keys, nil, false)
	rr := do(t, env.h, http.MethodPost, "/v1/nodes/p_001/s3-credentials", userFaculty, nil)
	assertStatus(t, rr, http.StatusForbidden)
	if !strings.Contains(rr.Body.String(), "act_as_forbidden") {
		t.Errorf("act-as: %s", rr.Body.String())
	}
	assertStatus(t, do(t, env.as(userFaculty), http.MethodPost, "/v1/nodes/p_001/s3-credentials", "", nil), http.StatusCreated)
	assertStatus(t, do(t, env.h, http.MethodGet, "/v1/nodes/p_001/s3-credentials", userFaculty, nil), http.StatusOK)
	assertStatus(t, do(t, env.h, http.MethodDelete, "/v1/nodes/p_001/s3-credentials/AK1", userFaculty, nil), http.StatusNoContent)

	const writeSecret = "os_mgt_write"
	tr := newTestTree(t, objectStorageNodes(), testAccounting)
	lookup := func(_ context.Context, secret string) (identity.TokenLookupResult, error) {
		return identity.TokenLookupResult{Found: secret == writeSecret, Subject: userFaculty}, nil
	}
	resolve := func(_ context.Context, _ *common.UserClaims) (common.TokenList, error) {
		return common.TokenList{"user:" + userFaculty}, nil
	}
	h := tr.router(func(c *webserver.SetupConfig) {
		c.AuthMiddleware = identity.CombinedAuthMiddleware(nil, lookup, resolve, tr.log)
		c.API.ObjectStorage = &webserver.ObjectStorageConfig{Endpoint: "https://s3.example", Region: "r", Keys: keys}
	})
	send := func(method string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "/v1/nodes/p_001/s3-credentials", nil)
		req.Header.Set("Authorization", "Bearer "+writeSecret)
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)
		return rr
	}
	// The person's own writing API token may create a key (scripts, later the Lakehouse).
	rr = send(http.MethodPost)
	assertStatus(t, rr, http.StatusCreated)
	assertStatus(t, send(http.MethodGet), http.StatusOK)
	if len(keys.creds) != 1 {
		t.Errorf("keys after token create: %+v", keys.creds)
	}
}

// Without object storage configured the routes say so and /v1/config does not name it.
func TestObjectStorage_NotConfigured(t *testing.T) {
	h := newTestTree(t, objectStorageNodes(), testAccounting).router()
	for _, r := range [][2]string{{http.MethodGet, "/v1/nodes/p_001/s3-credentials"}, {http.MethodPost, "/v1/nodes/p_001/s3-credentials"}, {http.MethodDelete, "/v1/nodes/p_001/s3-credentials/AK1"}, {http.MethodGet, "/v1/nodes/p_001/object-storage"}} {
		assertStatus(t, do(t, h, r[0], r[1], userFaculty, nil), http.StatusServiceUnavailable)
	}
	rr := do(t, h, http.MethodGet, "/v1/config", "", nil)
	assertStatus(t, rr, http.StatusOK)
	if strings.Contains(rr.Body.String(), "objectStorage") {
		t.Errorf("config names object storage: %s", rr.Body.String())
	}
}

// /v1/config names the endpoint and region, and whether quotas are on: only with the RGW admin client.
func TestObjectStorage_Config(t *testing.T) {
	for _, tc := range []struct {
		admin  rgw.Admin
		quotas bool
	}{{nil, false}, {rgw.NewFake(), true}} {
		h := objectStorageRouter(t, &fakeS3Keys{}, tc.admin, true)
		var cfg webserver.ConfigResponse
		mustDecode(t, do(t, h, http.MethodGet, "/v1/config", "", nil), &cfg)
		want := webserver.ObjectStorageInfo{Endpoint: "https://s3.example:6780", Region: "DHBW-MA", Quotas: tc.quotas}
		if cfg.ObjectStorage == nil || *cfg.ObjectStorage != want {
			t.Errorf("objectStorage %+v, want %+v", cfg.ObjectStorage, want)
		}
	}
}

func overview(t *testing.T, h http.Handler, path, user string) webserver.ObjectStorageOverview {
	t.Helper()
	rr := do(t, h, http.MethodGet, path, user, nil)
	assertStatus(t, rr, http.StatusOK)
	var o webserver.ObjectStorageOverview
	mustDecode(t, rr, &o)
	return o
}

// The overview: limit from the project, used and buckets from the RGW when it is configured; without it, or when it fails, not measured.
func TestObjectStorage_Overview(t *testing.T) {
	// Without an object storage resource in the catalogue and without RGW admin: nothing but endpoint and region.
	o := overview(t, objectStorageRouter(t, &fakeS3Keys{}, nil, false), "/v1/nodes/p_001/object-storage", userStudent)
	if o.Endpoint != "https://s3.example:6780" || o.Region != "DHBW-MA" || o.LimitGB != nil || o.UsedGB != nil || o.Measured || o.Buckets == nil || len(o.Buckets) != 0 {
		t.Errorf("unmeasured %+v", o)
	}

	fake := rgw.NewFake()
	fake.Users["ks-p001"] = &rgw.FakeUser{Usage: rgw.Usage{Bytes: 3 << 29, Objects: 7}, Buckets: []rgw.Bucket{{Name: "data", Bytes: 3 << 29, Objects: 7}}}
	h := objectStorageRouter(t, &fakeS3Keys{}, fake, true)
	o = overview(t, h, "/v1/nodes/p_001/object-storage", userStudent)
	if o.LimitGB == nil || *o.LimitGB != 50 || o.UsedGB == nil || *o.UsedGB != 1.5 || !o.Measured || len(o.Buckets) != 1 || o.Buckets[0] != (webserver.ObjectStorageBucket{Name: "data", Bytes: 3 << 29, Objects: 7}) {
		t.Errorf("measured %+v", o)
	}
	// A manager of the paying budget may read it too; somebody from elsewhere may not.
	overview(t, h, "/v1/nodes/p_001/object-storage", userCSAdmin)
	assertStatus(t, do(t, h, http.MethodGet, "/v1/nodes/p_001/object-storage", userBio, nil), http.StatusForbidden)

	// p_003 has no RGW user yet: measured, nothing stored, its limit 0.
	o = overview(t, h, "/v1/nodes/p_003/object-storage", userFaculty)
	if !o.Measured || o.UsedGB == nil || *o.UsedGB != 0 || len(o.Buckets) != 0 || o.LimitGB == nil || *o.LimitGB != 0 {
		t.Errorf("no RGW user %+v", o)
	}
	// p_002 is pending without a Keystone project: nothing to measure.
	if o = overview(t, h, "/v1/nodes/p_002/object-storage", userStudent); o.Measured || o.UsedGB != nil {
		t.Errorf("pending %+v", o)
	}
	// The RGW failing does not fail the request.
	fake.Err = errors.New("rgw: GET /admin/user: status 503")
	if o = overview(t, h, "/v1/nodes/p_001/object-storage", userFaculty); o.Measured || o.UsedGB != nil || len(o.Buckets) != 0 || o.LimitGB == nil {
		t.Errorf("RGW failing %+v", o)
	}
}

// With implicit tenants the overview reads the project's user as RGW picks it: <id>$<id> where it exists, else the user without a tenant of a project of before the switch.
func TestObjectStorage_OverviewWithTenants(t *testing.T) {
	fake := rgw.NewFake()
	tr := newTestTree(t, objectStorageNodes(), testAccounting)
	h := tr.router(func(c *webserver.SetupConfig) {
		c.API.ObjectStorage = &webserver.ObjectStorageConfig{Endpoint: "https://s3.example:6780", Region: "DHBW-MA", Admin: fake, Keys: &fakeS3Keys{}, Tenants: true}
		c.API.Catalog = common.StaticCatalog(osclient.CoreResources(append(append([]osclient.ManagedResource{}, managedResources...), objectGB)))
	})

	fake.Users["ks-p001"] = &rgw.FakeUser{Usage: rgw.Usage{Bytes: 1 << 30}, Buckets: []rgw.Bucket{{Name: "alt"}}}
	if o := overview(t, h, "/v1/nodes/p_001/object-storage", userStudent); !o.Measured || len(o.Buckets) != 1 || o.Buckets[0].Name != "alt" {
		t.Errorf("user without a tenant %+v", o)
	}
	fake.Users["ks-p001$ks-p001"] = &rgw.FakeUser{Buckets: []rgw.Bucket{{Name: "neu"}}}
	if o := overview(t, h, "/v1/nodes/p_001/object-storage", userStudent); !o.Measured || len(o.Buckets) != 1 || o.Buckets[0].Name != "neu" {
		t.Errorf("the tenant's user first %+v", o)
	}
}
