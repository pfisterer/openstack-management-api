package osclient

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/gophercloud/gophercloud"
	"go.uber.org/zap"
)

// lazyScopeStub is a Keystone behind a domain-scoped service client (which sees no users of other domains and may not touch their application credentials) and a password login that hands out a project-scoped token, through which the twin in "default" is visible.
type lazyScopeStub struct {
	logins       atomic.Int32
	scopedTo     atomic.Value // project id of the last login
	domainAsked  atomic.Int32
	server       *httptest.Server
	domainServer *httptest.Server
}

func newLazyScopeStub(t *testing.T) *lazyScopeStub {
	t.Helper()
	s := &lazyScopeStub{}
	mux := http.NewServeMux()
	mux.HandleFunc("/v3/auth/tokens", func(w http.ResponseWriter, r *http.Request) {
		s.logins.Add(1)
		var body struct {
			Auth struct {
				Scope struct {
					Project struct {
						ID string `json:"id"`
					} `json:"project"`
				} `json:"scope"`
			} `json:"auth"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		s.scopedTo.Store(body.Auth.Scope.Project.ID)
		ep := func(typ string) map[string]any {
			return map[string]any{"type": typ, "endpoints": []map[string]any{{"interface": "public", "region": "r", "region_id": "r", "url": s.server.URL + "/" + typ + "/"}}}
		}
		w.Header().Set("X-Subject-Token", "project-token")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{"token": map[string]any{
			"expires_at": "2099-01-01T00:00:00.000000Z",
			"project":    map[string]any{"id": body.Auth.Scope.Project.ID},
			"catalog":    []map[string]any{ep("compute"), ep("network"), ep("volumev3"), ep("image")},
		}})
	})
	mux.HandleFunc("/v3/users", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"users":[{"id":"u-t","name":"a@b.de:robot","domain_id":"default","twin_of":"a@b.de"},{"id":"u-p","name":"a@b.de","domain_id":"default"}]}`))
	})
	mux.HandleFunc("/v3/users/u-t/application_credentials", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"application_credentials":[]}`))
	})
	s.server = httptest.NewServer(mux)
	t.Cleanup(s.server.Close)
	s.domainServer = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.domainAsked.Add(1)
		if r.Method == http.MethodGet && r.URL.Path == "/v3/users" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"users":[]}`))
			return
		}
		w.WriteHeader(http.StatusForbidden)
	}))
	t.Cleanup(s.domainServer.Close)
	return s
}

// client is the service's client right after a start: domain-scoped, with the recipe for the project-scoped one, but no reconciler pass has built it yet.
func (s *lazyScopeStub) client(resolve func() (string, error)) *OpenStackClient {
	log := zap.NewNop()
	c := &OpenStackClient{
		Identity:         &gophercloud.ServiceClient{Endpoint: s.domainServer.URL + "/v3/", ProviderClient: &gophercloud.ProviderClient{}},
		logger:           log,
		log:              log.Sugar(),
		region:           "r",
		authURL:          s.server.URL + "/v3",
		projectScopeAuth: &PasswordAuthOpts{Username: "svc", Password: "pw", UserDomainName: "dhbw-managed", DomainName: "dhbw-managed"},
	}
	c.SetProjectScopeResolver(resolve)
	return c
}

// Right after a deploy, before the first reconciler pass: the twin calls sign in to the scope parent themselves instead of asking the domain-scoped client, which would answer nothing (409 no_account) or 403.
func TestTwinCalls_EstablishTheProjectScopeOnFirstNeed(t *testing.T) {
	s := newLazyScopeStub(t)
	c := s.client(func() (string, error) { return "p-parent", nil })
	twins, err := c.ListTwins()
	if err != nil || twins["a@b.de"].UserID != "u-t" {
		t.Fatalf("ListTwins = %v, %v", twins, err)
	}
	if p, err := c.FindPerson("a@b.de"); err != nil || p == nil {
		t.Fatalf("FindPerson = %v, %v", p, err)
	}
	if _, err := c.ListAppCredentials("u-t"); err != nil {
		t.Fatalf("ListAppCredentials: %v", err)
	}
	if got := s.scopedTo.Load(); got != "p-parent" {
		t.Errorf("signed in to %v, want the scope parent", got)
	}
	if n := s.logins.Load(); n != 1 {
		t.Errorf("logins = %d, want 1", n)
	}
	if n := s.domainAsked.Load(); n != 0 {
		t.Errorf("domain-scoped client asked %d times", n)
	}
}

// Many first requests at once sign in once.
func TestTwinCalls_EstablishTheProjectScopeOnce(t *testing.T) {
	s := newLazyScopeStub(t)
	var resolved atomic.Int32
	c := s.client(func() (string, error) { resolved.Add(1); return "p-parent", nil })
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := c.ListTwins(); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if n := s.logins.Load(); n != 1 {
		t.Errorf("logins = %d, want 1", n)
	}
	if n := resolved.Load(); n != 1 {
		t.Errorf("scope parent resolved %d times, want 1", n)
	}
}

// When the project-scoped client cannot be had, the request fails; it does not quietly ask the domain-scoped client, whose empty answer would read as "no account" or "no twin".
func TestTwinCalls_FailWithoutTheProjectScope(t *testing.T) {
	cases := map[string]func() (string, error){
		"resolver error":  func() (string, error) { return "", errors.New("keystone away") },
		"no scope parent": func() (string, error) { return "", nil },
		"no resolver":     nil,
	}
	for name, resolve := range cases {
		s := newLazyScopeStub(t)
		c := s.client(resolve)
		if _, err := c.ListTwins(); err == nil {
			t.Errorf("%s: ListTwins without error", name)
		}
		if _, err := c.FindPerson("a@b.de"); err == nil {
			t.Errorf("%s: FindPerson without error", name)
		}
		if _, err := c.ListAppCredentials("u-t"); err == nil {
			t.Errorf("%s: ListAppCredentials without error", name)
		}
		if err := c.DeleteAppCredential("u-t", "x"); err == nil || IsNotFound(err) {
			t.Errorf("%s: DeleteAppCredential = %v, want a failure that is not a 404", name, err)
		}
		if n := s.domainAsked.Load(); n != 0 {
			t.Errorf("%s: domain-scoped client asked %d times", name, n)
		}
	}
	// A failure is not remembered: once the scope parent can be resolved, the next request works.
	s := newLazyScopeStub(t)
	fail := true
	c := s.client(func() (string, error) {
		if fail {
			return "", errors.New("keystone away")
		}
		return "p-parent", nil
	})
	if _, err := c.ListTwins(); err == nil {
		t.Fatal("want an error first")
	}
	fail = false
	if _, err := c.ListTwins(); err != nil {
		t.Fatalf("second try: %v", err)
	}
}

// Without the split (application credentials, system or project scope) the primary identity client serves the twin calls, as before, and nothing signs in.
func TestTwinCalls_WithoutSplitUseThePrimaryClient(t *testing.T) {
	s := newLazyScopeStub(t)
	c := s.client(nil)
	c.projectScopeAuth = nil
	c.Identity = &gophercloud.ServiceClient{Endpoint: s.server.URL + "/v3/", ProviderClient: &gophercloud.ProviderClient{}}
	if twins, err := c.ListTwins(); err != nil || len(twins) != 1 {
		t.Fatalf("ListTwins = %v, %v", twins, err)
	}
	if n := s.logins.Load(); n != 0 {
		t.Errorf("logins = %d, want 0", n)
	}
}
