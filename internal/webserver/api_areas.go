package webserver

import (
	"context"
	"crypto/subtle"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/pfisterer/cloud-self-service-golib/ginweb"
	"go.uber.org/zap"

	"github.com/pfisterer/openstack-management-api/internal/common"
	"github.com/pfisterer/openstack-management-api/internal/core/model"
	"github.com/pfisterer/openstack-management-api/internal/identity"
	"github.com/pfisterer/openstack-management-api/internal/provider/latex"
)

// AreasConfig configures the routes other services read an area with.
type AreasConfig struct {
	// ServiceReadTokens are the services' tokens by name (SERVICE_READ_TOKENS); none closes the routes (401 for everyone).
	ServiceReadTokens map[string]string
	// LaTeXProjects are the active projects of the area LaTeX (approved or with a change waiting); nil answers 503. Deprecated with GET /v1/areas/latex/projects.
	LaTeXProjects func(ctx context.Context) ([]model.Node, error)
	// LaTeXAccess is what a person with these tokens (canonical, not empty) may do in Overleaf: root admins always, others by the auto-approve budgets they may request under; nil answers 503.
	LaTeXAccess func(tokens common.TokenList) (latex.Access, error)
}

// maxAccessTokens bounds the tokens one access question may name: a person has their user token and their groups, never thousands.
const maxAccessTokens = 500

// LaTeXProjectsResponse is the answer of GET /v1/areas/latex/projects.
type LaTeXProjectsResponse struct {
	Projects []latex.Project `json:"projects"`
}

// RegisterAreaRoutes mounts GET /v1/areas/latex/access and the deprecated GET /v1/areas/latex/projects behind a service read token. Read-only: nothing else is registered here, and the person routes stay closed to these tokens (they are no API tokens).
func RegisterAreaRoutes(router *gin.Engine, cfg AreasConfig, log *zap.SugaredLogger) {
	areas := router.Group("/v1/areas")
	areas.Use(requireServiceToken(cfg.ServiceReadTokens, log))
	areas.GET("/latex/access", latexAccess(cfg, log))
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

// latexAccess answers whether one person may use Overleaf, and with which settings, from the budgets they may request under. With access storage_mb is never 0: the Overleaf side reads 0 as unlimited, so where no budget grants latex-storage-mb the answer carries the catalogue's default (latex.AccessOf).
//
//	@Summary		Overleaf access of one person (for the Overleaf side)
//	@Description	Whether the person with the given tokens (their user token "user:<email>" and their groups, as the role provider resolves them; repeat token for each) may use Overleaf, and with which settings. A root admin always, with the catalogue's max (compile time and storage) and the AI. Anybody else by the approved budgets with an auto-approve policy that name them as eligible requester, i.e. what a request would get at once, without a decision: each with the limit that applies to it (inherited where the budget inherits its parent's limit; a key a budget's own limit does not name is 0), capped by the policy's per-requester limit where it has one (a missing key there is 0). Access when one of them grants latex-compile-seconds (above 0 or unlimited); compile_seconds is the most generous value, unlimited counting as the catalogue's max; ai when one of them grants latex-ai as well; storage_mb (MB) is the most generous value of latex-storage-mb over them, read the same way (a missing key is 0, unlimited is the catalogue's max), and does not decide access; with access it is never 0, because the Overleaf side reads 0 as unlimited: when none of them grants storage (e.g. a budget that sets latex-compile-seconds but not latex-storage-mb) it is the catalogue's default of latex-storage-mb (1024). Budgets where a request waits for a decision give no access. Without access compile_seconds and storage_mb are 0 and ai false. No LaTeX project is needed; the feature gate latex plays no part (it only hides the area in the portal). Only with a service read token (SERVICE_READ_TOKENS).
//	@Tags			areas
//	@Produce		json
//	@Param			token	query		[]string	true	"The person's tokens (user:<email>, group:<name>); repeat for each"	collectionFormat(multi)
//	@Success		200		{object}	latex.Access
//	@Failure		400		{object}	map[string]any	"No token, or too many."
//	@Failure		401		{object}	map[string]any	"No valid service read token."
//	@Failure		503		{object}	map[string]any	"LaTeX is not configured."
//	@Router			/v1/areas/latex/access [get]
func latexAccess(cfg AreasConfig, log *zap.SugaredLogger) gin.HandlerFunc {
	return func(c *gin.Context) {
		if cfg.LaTeXAccess == nil {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "LaTeX is not configured", "code": "unavailable"})
			return
		}
		tokens := common.CanonicalTokens(common.TokenList(c.QueryArray("token")))
		if len(tokens) == 0 || len(tokens) > maxAccessTokens {
			c.JSON(http.StatusBadRequest, gin.H{"error": "name the person's tokens: token=user:<email>&token=group:<name>…", "code": "invalid_request"})
			return
		}
		out, err := cfg.LaTeXAccess(tokens)
		if err != nil {
			log.Errorw("LaTeX access: budgets unreadable", "error", err)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "internal error", "code": "internal"})
			return
		}
		log.Debugw("LaTeX access read", "service", c.GetString(serviceNameKey), "tokens", len(tokens), "access", out.Access, "compile_seconds", out.CompileSeconds, "ai", out.AI, "storage_mb", out.StorageMB)
		c.JSON(http.StatusOK, out)
	}
}

// listLaTeXProjects returns every active LaTeX project with its members and its level. Deprecated: access comes from the budgets now (GET /v1/areas/latex/access) and no LaTeX projects are created any more; it stays until overleaf-sync no longer reads it, so the order of the rollouts does not matter.
//
//	@Summary		Active LaTeX projects (deprecated, for the Overleaf side)
//	@Description	Deprecated: use GET /v1/areas/latex/access. Every project of the area LaTeX that is approved or has a change waiting, with its members as tokens (owner first, every role) and its level: compile_seconds (180 where the project names none) and ai (1 on, 0 off; 1 where the project names nothing). Only with a service read token (SERVICE_READ_TOKENS).
//	@Tags			areas
//	@Produce		json
//	@Success		200	{object}	LaTeXProjectsResponse
//	@Failure		401	{object}	map[string]any	"No valid service read token."
//	@Deprecated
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
