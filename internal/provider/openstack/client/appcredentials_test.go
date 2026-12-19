package osclient

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gophercloud/gophercloud"
	"go.uber.org/zap"
)

// appCredStub is a Keystone with password login and the application credentials of the twin.
type appCredStub struct {
	mu         sync.Mutex
	authBodies []map[string]any
	created    []map[string]any
	createdTok string
	deleted    []string
	denyLogin  bool
	server     *httptest.Server
}

func newAppCredStub(t *testing.T) *appCredStub {
	t.Helper()
	s := &appCredStub{}
	mux := http.NewServeMux()
	mux.HandleFunc("/v3/auth/tokens", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		s.authBodies = append(s.authBodies, body)
		if s.denyLogin {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("X-Subject-Token", "twin-token")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"token":{"expires_at":"2099-01-01T00:00:00.000000Z","user":{"id":"tw1"},"project":{"id":"p1"},"catalog":[]}}`))
	})
	mux.HandleFunc("/v3/users/", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v3/users/tw1/application_credentials":
			raw, _ := io.ReadAll(r.Body)
			var body map[string]any
			_ = json.Unmarshal(raw, &body)
			s.created = append(s.created, body)
			s.createdTok = r.Header.Get("X-Auth-Token")
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"application_credential":{"id":"ac1","name":"cli","description":"d","project_id":"p1","secret":"s3cret","expires_at":"2030-05-06T07:08:09.000000","roles":[{"id":"r1","name":"member"}]}}`))
		case r.Method == http.MethodGet && r.URL.Path == "/v3/users/tw1/application_credentials":
			_, _ = w.Write([]byte(`{"application_credentials":[{"id":"ac1","name":"cli","description":"d","project_id":"p1","expires_at":"2030-05-06T07:08:09.000000","roles":[{"id":"r1","name":"member"},{"id":"r2","name":"reader"}]},{"id":"ac2","name":"forever","project_id":"p2","expires_at":null,"roles":[]}]}`))
		case r.Method == http.MethodDelete && r.URL.Path == "/v3/users/tw1/application_credentials/ac1":
			s.deleted = append(s.deleted, "ac1")
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	s.server = httptest.NewServer(mux)
	t.Cleanup(s.server.Close)
	return s
}

func (s *appCredStub) client() *OpenStackClient {
	log := zap.NewNop()
	return &OpenStackClient{
		Identity: &gophercloud.ServiceClient{Endpoint: s.server.URL + "/v3/", ProviderClient: &gophercloud.ProviderClient{}},
		logger:   log,
		log:      log.Sugar(),
		authURL:  s.server.URL + "/v3",
		region:   "r",
	}
}

var testTwin = Twin{UserID: "tw1", Email: "Dennis.P@dhbw.de", DomainID: "dom1"}

func TestOpenTwinSession_SendsNameDomainAndProjectScope(t *testing.T) {
	s := newAppCredStub(t)
	if _, err := s.client().OpenTwinSession(testTwin, "pw", "p1"); err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(s.authBodies[0])
	for _, want := range []string{`"name":"dennis.p@dhbw.de:robot"`, `"domain":{"id":"dom1"}`, `"password":"pw"`, `"scope":{"project":{"id":"p1"}}`} {
		if !strings.Contains(string(b), want) {
			t.Errorf("auth body %s lacks %s", b, want)
		}
	}
}

func TestOpenTwinSession_Unauthorized(t *testing.T) {
	s := newAppCredStub(t)
	s.denyLogin = true
	_, err := s.client().OpenTwinSession(testTwin, "bad", "p1")
	if !errors.Is(err, ErrTwinAuth) {
		t.Fatalf("err = %v, want ErrTwinAuth", err)
	}
	if strings.Contains(err.Error(), "bad") {
		t.Errorf("error leaks the password: %v", err)
	}
}

func TestCreateAppCredential(t *testing.T) {
	s := newAppCredStub(t)
	sess, err := s.client().OpenTwinSession(testTwin, "pw", "p1")
	if err != nil {
		t.Fatal(err)
	}
	exp := time.Date(2030, 5, 6, 7, 8, 9, 0, time.UTC)
	got, err := sess.CreateAppCredential("cli", "d", &exp)
	if err != nil {
		t.Fatal(err)
	}
	if s.createdTok != "twin-token" {
		t.Errorf("created with token %q, want the twin's", s.createdTok)
	}
	body := s.created[0]["application_credential"].(map[string]any)
	if body["unrestricted"] != false {
		t.Errorf("unrestricted = %v, want false", body["unrestricted"])
	}
	if _, ok := body["roles"]; ok {
		t.Error("roles must not be sent")
	}
	if body["expires_at"] != "2030-05-06T07:08:09" {
		t.Errorf("expires_at = %v", body["expires_at"])
	}
	if got.ID != "ac1" || got.Secret != "s3cret" || got.ProjectID != "p1" || got.Name != "cli" || got.Description != "d" ||
		got.ExpiresAt == nil || !got.ExpiresAt.Equal(exp) || len(got.Roles) != 1 || got.Roles[0] != "member" {
		t.Errorf("mapped = %+v", got)
	}
}

func TestCreateAppCredential_WithoutExpiry(t *testing.T) {
	s := newAppCredStub(t)
	sess, _ := s.client().OpenTwinSession(testTwin, "pw", "p1")
	if _, err := sess.CreateAppCredential("cli", "", nil); err != nil {
		t.Fatal(err)
	}
	body := s.created[0]["application_credential"].(map[string]any)
	if _, ok := body["expires_at"]; ok {
		t.Error("expires_at sent although unset")
	}
}

func TestListAppCredentials(t *testing.T) {
	s := newAppCredStub(t)
	list, err := s.client().ListAppCredentials("tw1")
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 2 {
		t.Fatalf("list = %+v", list)
	}
	a, b := list[0], list[1]
	if a.ID != "ac1" || a.ProjectID != "p1" || a.ExpiresAt == nil || !a.ExpiresAt.Equal(time.Date(2030, 5, 6, 7, 8, 9, 0, time.UTC)) ||
		len(a.Roles) != 2 || a.Roles[0] != "member" || a.Roles[1] != "reader" {
		t.Errorf("first = %+v", a)
	}
	if b.ExpiresAt != nil || b.ProjectID != "p2" {
		t.Errorf("second = %+v", b)
	}
	if a.Secret != "" || b.Secret != "" {
		t.Error("a listing must never carry a secret")
	}
}

func TestDeleteAppCredential(t *testing.T) {
	s := newAppCredStub(t)
	c := s.client()
	if err := c.DeleteAppCredential("tw1", "ac1"); err != nil {
		t.Fatal(err)
	}
	if len(s.deleted) != 1 {
		t.Errorf("deleted = %v", s.deleted)
	}
	if err := c.DeleteAppCredential("tw1", "nope"); !IsNotFound(err) {
		t.Errorf("err = %v, want not found", err)
	}
}

func TestCreateAppCredential_ExpiryIsSentAsUTC(t *testing.T) {
	s := newAppCredStub(t)
	sess, _ := s.client().OpenTwinSession(testTwin, "pw", "p1")
	exp := time.Date(2030, 5, 6, 8, 8, 9, 0, time.FixedZone("CET", 3600))
	if _, err := sess.CreateAppCredential("cli", "", &exp); err != nil {
		t.Fatal(err)
	}
	body := s.created[0]["application_credential"].(map[string]any)
	if body["expires_at"] != "2030-05-06T07:08:09" {
		t.Errorf("expires_at = %v, want the UTC wall time 2030-05-06T07:08:09", body["expires_at"])
	}
}

// Keystone refuses a domain-scoped admin token the application credentials of a user in another domain (403 identity:list_application_credentials on staging, the twin in "default", the token in "dhbw-managed"); a project-scoped token may. So list and delete go through the project-scoped identity client, and the domain-scoped one is never asked.
func TestAppCredentials_UseTheProjectScopedIdentity(t *testing.T) {
	s := newAppCredStub(t)
	var asked []string
	var mu sync.Mutex
	domain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		asked = append(asked, r.Method+" "+r.URL.Path)
		mu.Unlock()
		w.WriteHeader(http.StatusForbidden)
	}))
	t.Cleanup(domain.Close)
	c := s.client()
	c.projectScoped.Store(&projectScopedServices{identity: c.Identity})
	c.Identity = &gophercloud.ServiceClient{Endpoint: domain.URL + "/v3/", ProviderClient: &gophercloud.ProviderClient{}}
	if list, err := c.ListAppCredentials("tw1"); err != nil || len(list) != 2 {
		t.Fatalf("list: %v %v", list, err)
	}
	if err := c.DeleteAppCredential("tw1", "ac1"); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if len(asked) != 0 {
		t.Errorf("domain-scoped client asked: %v", asked)
	}
}

func TestNewProviderClientHasATimeout(t *testing.T) {
	p, err := newProviderClient("http://keystone.invalid:5000/v3", false)
	if err != nil {
		t.Fatal(err)
	}
	if p.HTTPClient.Timeout != providerHTTPTimeout || providerHTTPTimeout <= 0 {
		t.Errorf("timeout = %v", p.HTTPClient.Timeout)
	}
}
