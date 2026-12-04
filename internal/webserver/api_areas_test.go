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
