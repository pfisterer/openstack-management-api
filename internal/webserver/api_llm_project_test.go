package webserver_test

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/pfisterer/cloud-self-service-golib/oidcauth"
	"github.com/pfisterer/openstack-management-api/internal/common"
	"github.com/pfisterer/openstack-management-api/internal/core/model"
	"github.com/pfisterer/openstack-management-api/internal/core/tree"
	"github.com/pfisterer/openstack-management-api/internal/identity"
	"github.com/pfisterer/openstack-management-api/internal/webserver"
)

const (
	llmIssuer      = "https://sso.example/realms/llm"
	ownClient      = "selfservice"
	overleafClient = "dhbw-sharelatex"
	llmPerson      = "llm.user@uni.example"
)

// idp is a provider whose key set the verifiers fetch, and which signs ID tokens.
type idp struct {
	key *rsa.PrivateKey
	url string
}

func newIDP(t *testing.T) idp {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	b64 := base64.RawURLEncoding.EncodeToString
	jwks, _ := json.Marshal(map[string]any{"keys": []map[string]string{{
		"kty": "RSA", "kid": "k1", "use": "sig", "alg": "RS256",
		"n": b64(key.N.Bytes()), "e": b64(big.NewInt(int64(key.E)).Bytes()),
	}}})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(jwks)
	}))
	t.Cleanup(srv.Close)
	return idp{key: key, url: srv.URL}
}

// token is an ID token of the provider for audience, naming email (verified as given).
func (p idp) token(t *testing.T, audience, email string, verified bool) string {
	t.Helper()
	part := func(v any) string {
		raw, _ := json.Marshal(v)
		return base64.RawURLEncoding.EncodeToString(raw)
	}
	signing := part(map[string]string{"alg": "RS256", "kid": "k1", "typ": "JWT"}) + "." + part(map[string]any{
		"iss": llmIssuer, "aud": audience, "sub": "sub-" + email, "email": email, "email_verified": verified,
		"iat": time.Now().Unix(), "exp": time.Now().Add(time.Hour).Unix(),
	})
	sum := sha256.Sum256([]byte(signing))
	sig, err := rsa.SignPKCS1v15(rand.Reader, p.key, crypto.SHA256, sum[:])
	if err != nil {
		t.Fatal(err)
	}
	return signing + "." + base64.RawURLEncoding.EncodeToString(sig)
}

func (p idp) verifier(t *testing.T, client string, tr testTree) *oidcauth.Verifier {
	t.Helper()
	v, err := identity.NewOIDCAuthVerifier(identity.OIDCVerifierConfig{IssuerURL: llmIssuer, ClientID: client, JWKSURL: p.url}, tr.log)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// llmRouter is a router with real verification of ID tokens: /v1 takes the service's own client, the personal LLM project also the Overleaf client's (as app.go wires LLM_AUTO_PROJECT_ID_TOKEN_CLIENTS). The person may request from a budget whose per-person limit gives 20 million tokens, accounted by consumption.
func llmRouter(t *testing.T) (http.Handler, idp, testTree) {
	t.Helper()
	mtok := common.Resource{ID: "llm-mtokens", Name: "LLM tokens", Kind: common.KindWindow, Window: "30d", Provider: "aiaas", Area: common.AreaLLM, Accounting: common.AccountingConsumption}
	tr := newTestTree(t, nil, testAccounting, func(s *tree.Service) {
		s.UseCatalog(common.StaticCatalog(append(append([]common.Resource{}, quotaResources...), mtok)))
	})
	root := model.UIActor(userRoot)
	site, err := tr.svc.CreateNode(tree.CreateNodeRequest{ParentID: model.RootNodeID, Kind: model.KindBudget, Name: "Site", Reason: "r", Limit: common.ProjectQuota{"llm-mtokens": 100}, AdminScope: rootAdminTokens}, root, userRoot, rootAdminTokens)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tr.svc.CreateNode(tree.CreateNodeRequest{ParentID: site.ID, Kind: model.KindBudget, Name: "Students", Reason: "r", Limit: common.ProjectQuota{"llm-mtokens": 100}, AdminScope: rootAdminTokens,
		EligibleRequesters: common.TokenList{"user:" + llmPerson}, AllowSubBudgetRequests: new(false), AutoApprove: &model.AutoApprove{PerRequesterLimit: common.ProjectQuota{"llm-mtokens": 20}}}, root, userRoot, rootAdminTokens); err != nil {
		t.Fatal(err)
	}
	p := newIDP(t)
	own := p.verifier(t, ownClient, tr)
	resolve := func(_ context.Context, claims *common.UserClaims) (common.TokenList, error) {
		return common.TokenList{"user:" + claims.Identity()}, nil
	}
	lookup := func(_ context.Context, secret string) (identity.TokenLookupResult, error) {
		if secret == "os_mgt_readonly" {
			return identity.TokenLookupResult{Found: true, Subject: llmPerson, ReadOnly: true}, nil
		}
		return identity.TokenLookupResult{}, nil
	}
	h := tr.router(func(c *webserver.SetupConfig) {
		c.AuthMiddleware = identity.CombinedAuthMiddleware(own, lookup, resolve, tr.log)
		c.LLMProjectAuth = identity.CombinedAuthMiddlewareWith(identity.AnyVerifier{own, p.verifier(t, overleafClient, tr)}, lookup, resolve, tr.log)
		c.LLMProjects = tr.svc
	})
	return h, p, tr
}

func withBearer(t *testing.T, h http.Handler, method, path, bearer, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+bearer)
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	return rr
}

// The LLM service passes on the Overleaf sign-in it holds of the person: the project is created for that person, whatever the request names, and asked again it comes back as it is.
func TestLLMProjectRoute_ForTheCallerOnly(t *testing.T) {
	h, p, _ := llmRouter(t)
	tok := p.token(t, overleafClient, llmPerson, true)
	rr := withBearer(t, h, http.MethodPost, "/v1/areas/llm/auto-project?email=faculty@cs.example&owner=faculty@cs.example", tok, `{"owner":"faculty@cs.example","email":"faculty@cs.example"}`)
	assertStatus(t, rr, http.StatusCreated)
	var created tree.LLMProjectAnswer
	mustDecode(t, rr, &created)
	if created.Status != tree.LLMProjectCreated || created.Project == nil || created.Project.Owner != "user:"+llmPerson || created.Project.Limit["llm-mtokens"] != 20 || !created.Project.FollowAutoApproveMax {
		t.Fatalf("created %+v", created)
	}
	rr = withBearer(t, h, http.MethodPost, "/v1/areas/llm/auto-project", p.token(t, ownClient, llmPerson, true), "")
	assertStatus(t, rr, http.StatusOK)
	var again tree.LLMProjectAnswer
	mustDecode(t, rr, &again)
	if again.Status != tree.LLMProjectExists || again.Project == nil || again.Project.ID != created.Project.ID {
		t.Fatalf("again %+v", again)
	}
}

// A token of a client not configured, one without a verified address, a read-only API token: refused. The Overleaf sign-in opens this route only, not the rest of /v1.
func TestLLMProjectRoute_Refusals(t *testing.T) {
	h, p, _ := llmRouter(t)
	for name, c := range map[string]struct {
		bearer string
		want   int
	}{
		"foreign client":     {p.token(t, "some-other-client", llmPerson, true), http.StatusUnauthorized},
		"unverified address": {p.token(t, overleafClient, llmPerson, false), http.StatusUnauthorized},
		"read-only token":    {"os_mgt_readonly", http.StatusForbidden},
		"no token at all":    {"x", http.StatusUnauthorized},
	} {
		rr := withBearer(t, h, http.MethodPost, "/v1/areas/llm/auto-project", c.bearer, "")
		if rr.Code != c.want {
			t.Errorf("%s: %d, want %d: %s", name, rr.Code, c.want, rr.Body.String())
		}
	}
	rr := withBearer(t, h, http.MethodGet, "/v1/nodes/mine", p.token(t, overleafClient, llmPerson, true), "")
	assertStatus(t, rr, http.StatusUnauthorized)
	rr = withBearer(t, h, http.MethodGet, "/v1/nodes/mine", p.token(t, ownClient, llmPerson, true), "")
	assertStatus(t, rr, http.StatusOK)
}

// The portal reads the state, the person deletes the project (declined), and undoes that.
func TestLLMProjectRoute_StateAndDeclined(t *testing.T) {
	h, p, _ := llmRouter(t)
	own := p.token(t, ownClient, llmPerson, true)
	var state tree.LLMProjectState
	rr := withBearer(t, h, http.MethodGet, "/v1/areas/llm/auto-project", own, "")
	assertStatus(t, rr, http.StatusOK)
	mustDecode(t, rr, &state)
	if !state.Offer || state.Declined || state.Project != nil {
		t.Fatalf("before: %+v", state)
	}
	rr = withBearer(t, h, http.MethodPost, "/v1/areas/llm/auto-project", own, "")
	var created tree.LLMProjectAnswer
	mustDecode(t, rr, &created)
	rr = withBearer(t, h, http.MethodPost, "/v1/nodes/"+created.Project.ID+"/release", own, "")
	assertStatus(t, rr, http.StatusOK)
	rr = withBearer(t, h, http.MethodPost, "/v1/areas/llm/auto-project", own, "")
	var declined tree.LLMProjectAnswer
	mustDecode(t, rr, &declined)
	if declined.Status != tree.LLMProjectDeclined {
		t.Fatalf("after deleting: %+v", declined)
	}
	rr = withBearer(t, h, http.MethodDelete, "/v1/areas/llm/auto-project/declined", own, "")
	assertStatus(t, rr, http.StatusNoContent)
	rr = withBearer(t, h, http.MethodGet, "/v1/areas/llm/auto-project", own, "")
	mustDecode(t, rr, &state)
	if state.Declined || !state.Offer {
		t.Fatalf("after undoing: %+v", state)
	}
}
