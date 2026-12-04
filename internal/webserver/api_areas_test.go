package webserver_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"

	"github.com/pfisterer/openstack-management-api/internal/common"
	"github.com/pfisterer/openstack-management-api/internal/core/model"
	"github.com/pfisterer/openstack-management-api/internal/features"
	"github.com/pfisterer/openstack-management-api/internal/provider/latex"
	"github.com/pfisterer/openstack-management-api/internal/webserver"
)

func areasRouter(projects func(context.Context) ([]model.Node, error)) http.Handler {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	webserver.RegisterAreaRoutes(r, webserver.AreasConfig{
		ServiceReadTokens: map[string]string{"overleaf-sync": strings.Repeat("s", 32)},
		LaTeXProjects:     projects,
	}, zap.NewNop().Sugar())
	return r
}

func TestLaTeXProjects(t *testing.T) {
	h := areasRouter(func(context.Context) ([]model.Node, error) {
		return []model.Node{{ID: "p_1", Name: "Thesis", Status: model.StatusApproved, Owner: "user:o@example.org",
			AuthorizedUsers: []common.AuthorizedUser{{Token: "group:course", Role: "reader"}},
			Limit:           common.ProjectQuota{"latex-compile-seconds": 600, "latex-ai": 1}}}, nil
	})

	for name, auth := range map[string]string{"no token": "", "wrong token": "Bearer " + strings.Repeat("x", 32), "no bearer": strings.Repeat("s", 32)} {
		req := httptest.NewRequest(http.MethodGet, "/v1/areas/latex/projects", nil)
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)
		if rr.Code != http.StatusUnauthorized || strings.Contains(rr.Body.String(), "p_1") {
			t.Errorf("%s: %d %s, want 401 without data", name, rr.Code, rr.Body)
		}
	}

	req := httptest.NewRequest(http.MethodGet, "/v1/areas/latex/projects", nil)
	req.Header.Set("Authorization", "Bearer "+strings.Repeat("s", 32))
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rr.Code, rr.Body)
	}
	var body struct {
		Projects []map[string]any `json:"projects"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if len(body.Projects) != 1 {
		t.Fatalf("projects = %v", body.Projects)
	}
	p := body.Projects[0]
	if p["id"] != "p_1" || p["compile_seconds"] != 600.0 || p["ai"] != 1.0 || p["status"] != "approved" {
		t.Errorf("project = %v", p)
	}
	if users, _ := p["authorized_users"].([]any); len(users) != 2 || users[0] != "user:o@example.org" || users[1] != "group:course" {
		t.Errorf("authorized_users = %v", p["authorized_users"])
	}
	if _, ok := p["termination_date"]; !ok {
		t.Error("termination_date missing (null without an end)")
	}

	// Read only: nothing but GET.
	req = httptest.NewRequest(http.MethodPost, "/v1/areas/latex/projects", nil)
	req.Header.Set("Authorization", "Bearer "+strings.Repeat("s", 32))
	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code == http.StatusOK {
		t.Errorf("POST answered %d", rr.Code)
	}
}

// Without tokens configured nobody gets in.
func TestLaTeXProjectsWithoutTokens(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	webserver.RegisterAreaRoutes(r, webserver.AreasConfig{}, zap.NewNop().Sugar())
	req := httptest.NewRequest(http.MethodGet, "/v1/areas/latex/projects", nil)
	req.Header.Set("Authorization", "Bearer ")
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req)
	if rr.Code != http.StatusUnauthorized {
		t.Errorf("status %d, want 401", rr.Code)
	}
}

// GET /v1/areas/latex/access: a service token, the person's tokens, the gate first, then the budgets.
func TestLaTeXAccess(t *testing.T) {
	gin.SetMode(gin.TestMode)
	var asked []common.TokenList
	r := gin.New()
	webserver.RegisterAreaRoutes(r, webserver.AreasConfig{
		ServiceReadTokens: map[string]string{"overleaf-sync": strings.Repeat("s", 32)},
		Features:          features.Gates{"latex": common.TokenList{"group:root-admin"}},
		LaTeXAccess: func(tokens common.TokenList) (latex.Access, error) {
			asked = append(asked, tokens)
			return latex.Access{Access: true, CompileSeconds: 600, AI: true}, nil
		},
	}, zap.NewNop().Sugar())
	get := func(query, auth string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/v1/areas/latex/access"+query, nil)
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, req)
		return rr
	}
	good := "Bearer " + strings.Repeat("s", 32)

	for name, auth := range map[string]string{"no token": "", "wrong token": "Bearer " + strings.Repeat("x", 32)} {
		if rr := get("?token=group:root-admin", auth); rr.Code != http.StatusUnauthorized {
			t.Errorf("%s: %d, want 401", name, rr.Code)
		}
	}
	if rr := get("", good); rr.Code != http.StatusBadRequest {
		t.Errorf("no person tokens: %d, want 400", rr.Code)
	}
	if rr := get("?token=%20", good); rr.Code != http.StatusBadRequest {
		t.Errorf("blank token: %d, want 400", rr.Code)
	}

	// The gate is closed to the person: no access, the budgets are not even asked.
	rr := get("?token=user:p@x&token=group:course", good)
	if rr.Code != http.StatusOK || strings.TrimSpace(rr.Body.String()) != `{"access":false,"compile_seconds":0,"ai":false}` || len(asked) != 0 {
		t.Errorf("gate closed: %d %s (asked %d), want no access without asking", rr.Code, rr.Body, len(asked))
	}

	// Open to the person (canonical spelling): the budgets answer, asked with every token.
	rr = get("?token=user:Admin@X&token=GROUP:root-admin", good)
	if rr.Code != http.StatusOK || strings.TrimSpace(rr.Body.String()) != `{"access":true,"compile_seconds":600,"ai":true}` {
		t.Errorf("gate open: %d %s", rr.Code, rr.Body)
	}
	if len(asked) != 1 || strings.Join(asked[0], ",") != "user:admin@x,group:root-admin" {
		t.Errorf("asked with %v", asked)
	}

	// Not configured: 503, never a no.
	r2 := gin.New()
	webserver.RegisterAreaRoutes(r2, webserver.AreasConfig{ServiceReadTokens: map[string]string{"overleaf-sync": strings.Repeat("s", 32)}}, zap.NewNop().Sugar())
	req := httptest.NewRequest(http.MethodGet, "/v1/areas/latex/access?token=user:p@x", nil)
	req.Header.Set("Authorization", good)
	rr = httptest.NewRecorder()
	r2.ServeHTTP(rr, req)
	if rr.Code != http.StatusServiceUnavailable {
		t.Errorf("not configured: %d, want 503", rr.Code)
	}
}
