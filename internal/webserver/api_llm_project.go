package webserver

import (
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/pfisterer/openstack-management-api/internal/common"
	"github.com/pfisterer/openstack-management-api/internal/core/model"
	"github.com/pfisterer/openstack-management-api/internal/core/tree"
)

// LLMProjectAPI is the personal LLM project (tree.Service): created on request, what the portal shows of it, and undoing having declined it.
type LLMProjectAPI interface {
	EnsureLLMProject(email string, tokens common.TokenList, actor model.Actor) (tree.LLMProjectAnswer, error)
	LLMProjectStateOf(email string, tokens common.TokenList) (tree.LLMProjectState, error)
	ResetLLMDeclined(email string) error
}

// llmProjectPath is where the personal LLM project's routes hang below /v1.
const llmProjectPath = "/v1/areas/llm/auto-project"

// registerLLMProjectRoutes mounts /v1/areas/llm/auto-project in the /v1 group, after RegisterApiRoutes (so EffectiveAuthMiddleware runs for them): CORS, the read-only rule and acting on behalf as everywhere in /v1. Only the authentication differs (withLLMProjectAuth). Whatever the credential, it names the person, and the routes act only for that person: none takes a person from a parameter or the body.
func registerLLMProjectRoutes(v1 *gin.RouterGroup, cfg APIConfig, svc LLMProjectAPI) {
	v1.POST("/areas/llm/auto-project", ensureLLMProject(cfg, svc))
	v1.GET("/areas/llm/auto-project", getLLMProjectState(cfg, svc))
	v1.DELETE("/areas/llm/auto-project/declined", resetLLMDeclined(cfg, svc))
}

// withLLMProjectAuth is the authentication of /v1: auth, but llm (where set) for the routes of the personal LLM project, which take besides auth's credentials the ID tokens of the clients of LLM_AUTO_PROJECT_ID_TOKEN_CLIENTS (app.go). Chosen by the route matched, so no other route of /v1 ever sees such a token accepted.
func withLLMProjectAuth(auth, llm gin.HandlerFunc) gin.HandlerFunc {
	if llm == nil {
		return auth
	}
	return func(c *gin.Context) {
		if strings.HasPrefix(c.FullPath(), llmProjectPath) {
			llm(c)
			return
		}
		auth(c)
	}
}

// ensureLLMProject creates the caller's personal LLM project unless they have one or declined it.
//
//	@Summary		Create the caller's personal LLM project (idempotent)
//	@Description	For the LLM service, called with the person's own sign-in when the person has no LLM key yet: creates "LLM persönlich" for the caller — only for the caller, whose identity comes from the credential alone (a sign-in for this service, an API token that is not read-only, or an ID token of a client in LLM_AUTO_PROJECT_ID_TOKEN_CLIENTS, all verified here: signature, issuer, expiry, verified e-mail, audience) — unless they have one already or declined it. It takes one allocation from each budget with a per-person auto-approve limit that names the caller as eligible and gives language-model tokens (llm-mtokens) at once, at the person's limit (less what they hold there in other projects), with the language-model availabilities the budget grants and its language-model rates where auto-approve grants them at once as well; nothing that would wait for a manager, nothing from a pool, nothing outside the area llm. The project carries follow_auto_approve_max (it follows the budgets from then on) and auto_created "llm". Answers 201 with status created, else 200: exists (the project created before, as it is), declined (the caller deleted theirs; nothing is created until they undo that, DELETE /v1/areas/llm/auto-project/declined) or no_offer (no budget gives the caller tokens at once). With a body-less POST.
//	@Tags			areas
//	@Produce		json
//	@Security		Bearer
//	@Success		201	{object}	tree.LLMProjectAnswer	"Created."
//	@Success		200	{object}	tree.LLMProjectAnswer	"Exists, declined or no offer."
//	@Failure		401	{object}	map[string]any	"No valid credential."
//	@Failure		403	{object}	map[string]any	"Read-only token, or a limit of the budgets (projects per person)."
//	@Failure		503	{object}	map[string]any	"Not available here."
//	@ID				ensureLLMProject
//	@Router			/v1/areas/llm/auto-project [post]
func ensureLLMProject(cfg APIConfig, svc LLMProjectAPI) gin.HandlerFunc {
	return func(c *gin.Context) {
		if svc == nil {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "not available", "code": "unavailable"})
			return
		}
		auth, ok := caller(c)
		if !ok {
			return
		}
		out, err := svc.EnsureLLMProject(auth.UserEmail, auth.EffectiveTokens, model.ActorFor(auth.UserEmail, auth.ActorEmail, model.ChannelLLMAutoProject))
		if err != nil {
			cfg.respondError(c, err)
			return
		}
		status := http.StatusOK
		if out.Status == tree.LLMProjectCreated {
			status = http.StatusCreated
		}
		c.JSON(status, withoutS3Keys(out))
	}
}

// getLLMProjectState says what the portal shows about the caller's personal LLM project.
//
//	@Summary		The caller's personal LLM project
//	@Description	For the portal: whether the caller declined the personal LLM project (deleted the one the service created), whether budgets would give one now (offer; false while one exists) and the project, where one exists.
//	@Tags			areas
//	@Produce		json
//	@Security		Bearer
//	@Success		200	{object}	tree.LLMProjectState
//	@Failure		401	{object}	map[string]any	"No valid credential."
//	@Failure		503	{object}	map[string]any	"Not available here."
//	@ID				getLLMProjectState
//	@Router			/v1/areas/llm/auto-project [get]
func getLLMProjectState(cfg APIConfig, svc LLMProjectAPI) gin.HandlerFunc {
	return func(c *gin.Context) {
		if svc == nil {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "not available", "code": "unavailable"})
			return
		}
		auth, ok := caller(c)
		if !ok {
			return
		}
		out, err := svc.LLMProjectStateOf(auth.UserEmail, auth.EffectiveTokens)
		if err != nil {
			cfg.respondError(c, err)
			return
		}
		c.JSON(http.StatusOK, withoutS3Keys(out))
	}
}

// resetLLMDeclined undoes the caller having declined the personal LLM project.
//
//	@Summary		Undo declining the personal LLM project
//	@Description	For the portal: the caller deleted the personal LLM project the service had created for them, which marks them so it is not created again. This removes the mark; the next POST /v1/areas/llm/auto-project (by the LLM service, or the portal) creates it again. Without a mark nothing happens.
//	@Tags			areas
//	@Security		Bearer
//	@Success		204	"Mark removed."
//	@Failure		401	{object}	map[string]any	"No valid credential."
//	@Failure		403	{object}	map[string]any	"Read-only token."
//	@Failure		503	{object}	map[string]any	"Not available here."
//	@ID				resetLLMDeclined
//	@Router			/v1/areas/llm/auto-project/declined [delete]
func resetLLMDeclined(cfg APIConfig, svc LLMProjectAPI) gin.HandlerFunc {
	return func(c *gin.Context) {
		if svc == nil {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "not available", "code": "unavailable"})
			return
		}
		auth, ok := caller(c)
		if !ok {
			return
		}
		if err := svc.ResetLLMDeclined(auth.UserEmail); err != nil {
			cfg.respondError(c, err)
			return
		}
		c.Status(http.StatusNoContent)
	}
}
