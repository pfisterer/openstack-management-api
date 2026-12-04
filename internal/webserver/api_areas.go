package webserver

import (
	"context"
	"crypto/subtle"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/pfisterer/cloud-self-service-golib/ginweb"
	"go.uber.org/zap"

	"github.com/pfisterer/openstack-management-api/internal/core/model"
	"github.com/pfisterer/openstack-management-api/internal/identity"
	"github.com/pfisterer/openstack-management-api/internal/provider/latex"
)

// AreasConfig configures the routes other services read an area's projects with.
type AreasConfig struct {
	// ServiceReadTokens are the services' tokens by name (SERVICE_READ_TOKENS); none closes the routes (401 for everyone).
	ServiceReadTokens map[string]string
	// LaTeXProjects are the active projects of the area LaTeX (approved or with a change waiting); nil answers 503.
	LaTeXProjects func(ctx context.Context) ([]model.Node, error)
}

// LaTeXProjectsResponse is the answer of GET /v1/areas/latex/projects.
type LaTeXProjectsResponse struct {
	Projects []latex.Project `json:"projects"`
}

// RegisterAreaRoutes mounts GET /v1/areas/latex/projects behind a service read token. Read-only: nothing else is registered here, and the person routes stay closed to these tokens (they are no API tokens).
func RegisterAreaRoutes(router *gin.Engine, cfg AreasConfig, log *zap.SugaredLogger) {
	areas := router.Group("/v1/areas")
	areas.Use(requireServiceToken(cfg.ServiceReadTokens, log))
	areas.GET("/latex/projects", listLaTeXProjects(cfg, log))
}

// serviceNameKey is where requireServiceToken leaves the name of the calling service.
const serviceNameKey = "service_name"

// requireServiceToken lets a request through whose bearer token is one of tokens, compared in constant time; 401 otherwise.
func requireServiceToken(tokens map[string]string, log *zap.SugaredLogger) gin.HandlerFunc {
	return func(c *gin.Context) {
		bearer, ok := strings.CutPrefix(c.GetHeader("Authorization"), "Bearer ")
		bearer = strings.TrimSpace(bearer)
		if ok && bearer != "" {
			for name, secret := range tokens {
				if subtle.ConstantTimeCompare([]byte(bearer), []byte(secret)) == 1 {
					c.Set(serviceNameKey, name)
					c.Next()
					return
				}
			}
		}
		log.Warnw("Service route: no valid service token", "path", c.FullPath())
		ginweb.AbortError(c, identity.ErrUnauthenticated)
	}
}

// listLaTeXProjects returns every active LaTeX project with its members and its level.
//
//	@Summary		Active LaTeX projects (for the Overleaf side)
//	@Description	Every project of the area LaTeX that is approved or has a change waiting, with its members as tokens (owner first, every role) and its level: compile_seconds (180 where the project names none) and ai (1 on, 0 off; 1 where the project names nothing). Only with a service read token (SERVICE_READ_TOKENS).
//	@Tags			areas
//	@Produce		json
//	@Success		200	{object}	LaTeXProjectsResponse
//	@Failure		401	{object}	map[string]any	"No valid service read token."
//	@Router			/v1/areas/latex/projects [get]
func listLaTeXProjects(cfg AreasConfig, log *zap.SugaredLogger) gin.HandlerFunc {
	return func(c *gin.Context) {
		if cfg.LaTeXProjects == nil {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "LaTeX is not configured", "code": "unavailable"})
			return
		}
		leaves, err := cfg.LaTeXProjects(c.Request.Context())
		if err != nil {
			log.Errorw("LaTeX projects: listing failed", "error", err)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "internal error", "code": "internal"})
			return
		}
		out := LaTeXProjectsResponse{Projects: make([]latex.Project, 0, len(leaves))}
		for _, n := range leaves {
			out.Projects = append(out.Projects, latex.ProjectOf(n))
		}
		log.Debugw("LaTeX projects read", "service", c.GetString(serviceNameKey), "projects", len(out.Projects))
		c.JSON(http.StatusOK, out)
	}
}
