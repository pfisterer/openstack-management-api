package webserver

import (
	"cmp"
	"net/http"

	"github.com/pfisterer/openstack-management-api/internal/features"

	"github.com/pfisterer/openstack-management-api/internal/core/model"
	"github.com/pfisterer/openstack-management-api/internal/core/roles"
	"github.com/pfisterer/openstack-management-api/internal/identity"

	"github.com/gin-contrib/cors"
	ginzap "github.com/gin-contrib/zap"
	"github.com/gin-gonic/gin"
	"github.com/pfisterer/cloud-self-service-golib/authn"
	"github.com/pfisterer/cloud-self-service-golib/ginweb"
	"github.com/pfisterer/cloud-self-service-golib/logging"
	"github.com/pfisterer/cloud-self-service-golib/msg"
	"github.com/pfisterer/openstack-management-api/internal/common"
	"github.com/pfisterer/openstack-management-api/internal/core/tree"
	"github.com/pfisterer/openstack-management-api/internal/core/usage"
	"github.com/pfisterer/openstack-management-api/internal/provider/openstack/catalog"
	"github.com/pfisterer/openstack-management-api/internal/provider/openstack/reconciler"
	"go.uber.org/zap"
)

// ReconcilerAPI is the minimal interface the admin endpoint needs from the reconciler.
type ReconcilerAPI interface {
	Trigger()
	GetStatus() reconciler.Status
	// Ready reports whether the reconciler has a live OpenStack connection.
	// It is false while the connection is still being retried, which is a
	// different thing from the reconciler being switched off — the API says so
	// rather than presenting a configured-but-unreachable cloud as "disabled".
	Ready() bool
}

// SetupConfig defines required dependencies for constructing the HTTP router.
type SetupConfig struct {
	DevMode bool
	Log     *zap.SugaredLogger
	// Probes serve /healthz and /readyz; nil = both without checks.
	Probes       *ginweb.Health
	StaticConfig StaticConfig
	API          APIConfig
	// Reconciler is optional; when nil the /v1/admin/reconcile endpoints are omitted.
	Reconciler ReconcilerAPI
	// RootAdminTokens is the set of tokens whose holders may access the reconciler admin endpoints.
	// Requests that carry none of these tokens receive 403 Forbidden.
	RootAdminTokens common.TokenList
	AuthMiddleware  gin.HandlerFunc
	// Tokens configures /v1/tokens. A nil Service omits the endpoints.
	Tokens TokenConfig
	// CORSAllowedOrigins are the browser origins allowed to call /v1
	// cross-origin. Empty means none — see ginweb.EnableCORS.
	CORSAllowedOrigins []string
	// Areas are the routes other services read an area's projects with (api_areas.go).
	Areas AreasConfig
	// LLMProjects is the personal LLM project (api_llm_project.go); nil answers its routes with 503.
	LLMProjects LLMProjectAPI
	// LLMProjectAuth authenticates /v1/areas/llm/auto-project: AuthMiddleware's credentials plus the ID tokens of LLM_AUTO_PROJECT_ID_TOKEN_CLIENTS; nil uses AuthMiddleware.
	LLMProjectAuth gin.HandlerFunc
}

// ConfigResponse contains system-wide resource configuration for the frontend.
type ConfigResponse struct {
	Resources []uiResource `json:"resources"`
	// Roles are the roles a member of a project can hold (common.Roles), the list the API validates authorized_users against.
	Roles []string `json:"roles"`
	// Caps are the caps a budget can set for the projects below it (common.Cap), declared by the providers, their name and message in the caller's language (Accept-Language).
	Caps []common.CapView `json:"caps"`
	// ProvisioningEnabled reports whether the reconciler is running. Only then
	// does an approved project eventually get an OpenStack project — without it
	// the UI would show every project as "waiting for OpenStack" forever.
	ProvisioningEnabled bool `json:"provisioningEnabled"`
	// Providers are the providers besides OpenStack that carry projects out
	// here (e.g. aiaas): a project holding their resources gets its side there
	// on their next pass, and until then it is being set up.
	Providers []string `json:"providers"`
	// OpenstackDashboardURL is where a project can be opened in OpenStack;
	// empty when none is configured.
	OpenstackDashboardURL string `json:"openstackDashboardUrl,omitempty"`
	// Retirement says what releasing a project leads to in this deployment.
	Retirement RetirementConfig `json:"retirement"`
	// Assistant says whether the portal assistant answers here (POST /v1/assistant/ask) and at which stage: "" when it is not set up, read_only for stage 1.
	Assistant string `json:"assistant,omitempty" enums:"read_only"`
	// Features says which feature gates (package features) are open to the caller: every gate this version knows and every configured one, true when the caller may see it. The UI hides a feature whose gate is false; the API behind it does not check gates.
	Features map[string]bool `json:"features"`
	// ObjectStorage is the S3 object storage: endpoint, region and whether it is limited and measured per project. Absent when it is not offered here.
	ObjectStorage *ObjectStorageInfo `json:"objectStorage,omitempty"`
	// OpenStackCredentials says that people can create OpenStack credentials (application credentials of their robot twin) and how: the longest lifetime and what clouds.yaml names. Absent when they are not offered here.
	OpenStackCredentials *OpenStackCredentialsInfo `json:"openstackCredentials,omitempty"`
}

// RetirementConfig is what happens to a released project here: whether it is
// archived, when it is deleted, and what it still costs its budget meanwhile.
type RetirementConfig struct {
	// Archive: the project is archived once released.
	Archive bool `json:"archive"`
	// Delete: never, on-request, after-grace or immediately. Everything but
	// never lets a released or archived project be deleted on request.
	Delete string `json:"delete" enums:"never,on-request,after-grace,immediately"`
	// DeleteGraceDays: days from release to deletion under after-grace.
	DeleteGraceDays int `json:"deleteGraceDays"`
	// ChargeReleased: a released project still costs its budget in full.
	ChargeReleased bool `json:"chargeReleased"`
	// ChargeArchived: an archived project still costs the storage it holds.
	ChargeArchived bool `json:"chargeArchived"`
	// AIaaSDeleteGraceDays: days after a project's end (or its release, if earlier) when its Lab/AI part — workspaces and their files — is deleted; 0 = never.
	AIaaSDeleteGraceDays int `json:"aiaasDeleteGraceDays"`
}

// IdentityAPI is who a caller is and acts as: the tokens of a person acted for, and the principal search for token fields. Implemented by identity.Service.
type IdentityAPI interface {
	identity.Effective
	SearchPrincipals(query string, limit int) ([]roles.GroupSummary, []string, error)
}

// APIService provides the business operations consumed by the HTTP handlers.
// It is implemented by tree.Service.
type APIService interface {
	// Node reads / views
	GetNode(id string, userTokens common.TokenList) (*model.Node, error)
	ListChildren(parentID string, filter tree.ChildFilter, userTokens common.TokenList, limit, offset int) (tree.NodePage, error)
	ListMine(userEmail string, userTokens common.TokenList, limit, offset int) (tree.NodePage, error)
	ListMyBudgets(userTokens common.TokenList, limit, offset int) (tree.NodePage, error)
	ListEligibleForMe(userTokens common.TokenList, limit, offset int) (tree.NodePage, error)
	ListEligibleForOwner(callerTokens common.TokenList, ownerTokens common.TokenList, limit, offset int) (tree.NodePage, error)
	ListToManage(userTokens common.TokenList, includeSubtree bool, limit, offset int) (tree.NodePage, error)
	SearchNodes(userTokens common.TokenList, query string, limit, offset int) (tree.NodePage, error)

	// Node lifecycle
	CreateNode(req tree.CreateNodeRequest, actor model.Actor, userEmail string, userTokens common.TokenList) (model.Node, error)
	UpdateNode(id string, req tree.UpdateNodeRequest, actor model.Actor, userTokens common.TokenList) (model.Node, error)
	RequestChange(id string, req tree.ChangeNodeRequest, actor model.Actor, userTokens common.TokenList) (model.Node, error)
	ApproveNode(id string, req tree.ApproveNodeRequest, actor model.Actor, userTokens common.TokenList) (model.Node, error)
	RejectNode(id string, req tree.RejectNodeRequest, actor model.Actor, userTokens common.TokenList) (model.Node, error)
	ReleaseNode(id string, req tree.ReleaseNodeRequest, actor model.Actor, userTokens common.TokenList) (model.Node, error)
	RequestDeletion(id string, actor model.Actor, userTokens common.TokenList) (model.Node, error)
	ReparentNode(id string, req tree.ReparentNodeRequest, actor model.Actor, userTokens common.TokenList) (model.Node, error)
	TransferOwner(id string, req tree.TransferOwnerRequest, actor model.Actor, userTokens common.TokenList) (model.Node, error)
	PlanSplit(req tree.SplitRequest, userEmail string, userTokens common.TokenList) (tree.SplitPlan, error)
	SetAttributes(id string, req tree.SetAttributesRequest, actor model.Actor, userTokens common.TokenList) (model.Node, error)
	RemoveExternalGroup(id, groupID string, actor model.Actor, userTokens common.TokenList) (model.Node, error)
	UsageScope(id string, userTokens common.TokenList) (*model.Node, error)
	AttributesVisible(n *model.Node, userTokens common.TokenList) (bool, error)
	PromoteNode(id string, req tree.PromoteNodeRequest, actor model.Actor, userTokens common.TokenList) (model.Node, error)
	DeleteNode(id string, actor model.Actor, userTokens common.TokenList) error

	// Object storage (api_object_storage.go)
	ObjectStorageView(id, provider string, userTokens common.TokenList) (tree.ObjectStorageProject, error)
	ObjectStorageScope(id, provider, userEmail string, userTokens common.TokenList) (tree.ObjectStorageProject, error)
	RecordS3Credential(id, provider, event string, key model.S3Key, actor model.Actor) error

	// OpenStack credentials (api_openstack_credentials.go)
	OpenStackCredentialScope(id, provider, userEmail string, userTokens common.TokenList) (tree.OpenStackCredentialProject, error)
	OpenStackCredentialProjects(provider string) (map[string]tree.OpenStackCredentialProject, error)
	RecordOpenStackCredential(id, event, credentialID, name string, actor model.Actor) error
}

// APIConfig configures API route registration.
type APIConfig struct {
	// ActAsTokens may act on behalf of another person (X-Act-As): the root admins.
	ActAsTokens common.TokenList
	// Catalog is the resource catalogue, read per request: root admins change
	// its availabilities at runtime.
	Catalog common.ResourceCatalog
	// Caps are the caps budgets can set (common.Cap), for /v1/config.
	Caps []common.Cap
	// CatalogAdmin runs the root admins' catalogue steps; nil leaves the
	// routes answering 503.
	CatalogAdmin *catalog.Admin
	Service      APIService
	// Identity is who a caller is and acts as.
	Identity IdentityAPI
	// ProvisioningEnabled mirrors "the reconciler is configured and running".
	// A function, not a bool: the reconciler may still be connecting when the
	// server starts, and a value frozen at startup would tell every client for
	// the rest of the pod's life that provisioning does not exist.
	ProvisioningEnabled func() bool
	// Providers besides OpenStack that carry projects out (see ConfigResponse).
	Providers []string
	// OpenstackDashboardURL is passed through to the UI (see ConfigResponse).
	OpenstackDashboardURL string
	// Retirement is passed through to the UI (see ConfigResponse).
	Retirement RetirementConfig
	// Usage holds the daily consumption rows; nil omits the usage endpoints'
	// data (they answer with empty reports).
	Usage UsageReader
	// UsagePrices put a euro value on the root admins' evaluation; nil for none.
	UsagePrices *usage.Prices
	// Estimate is the resource estimator (api_estimate.go); nil answers its routes with 503.
	Estimate *EstimateConfig
	// Assistant is the portal assistant (api_assistant.go); nil answers its route with 503.
	Assistant *AssistantConfig
	// Features are the feature gates (package features): /v1/config says per caller which are open, and the UI hides what is closed. UI-only, the API behind a feature stays open.
	Features features.Gates
	// ObjectStorage is the object storage (api_object_storage.go); nil when S3_PUBLIC_ENDPOINT is not set, which answers its routes with 503 and leaves it out of /v1/config.
	ObjectStorage *ObjectStorageConfig
	// OpenStackCredentials is the OpenStack credentials (api_openstack_credentials.go); nil without OPENSTACK_TWINS_ENABLED, which leaves their routes out (404) and them out of /v1/config.
	OpenStackCredentials *OpenStackCredentialsConfig
	// Log receives the detail of internal errors, which callers only see as "Interner Fehler." (code internal). SetupGinWebserver fills it in.
	Log *zap.SugaredLogger
}

// SetupGinWebserver configures and returns the application router.
func SetupGinWebserver(cfg SetupConfig) *gin.Engine {
	// Determine which Gin mode to run in based on the DevMode flag.
	ginMode := gin.ReleaseMode
	if cfg.DevMode {
		ginMode = gin.TestMode
	}
	gin.SetMode(ginMode)
	cfg.Log.Debugf("Running Gin web server in '%s' mode.", ginMode)

	// Setup Gin router and middleware.
	router := gin.New()

	if cfg.DevMode {
		cfg.Log.Debugf("Disabling caching in development mode.")
		router.Use(ginweb.DisableCaching())
	}

	// Pipe Gin internals through Zap logger outputs.
	ginLogWriter := &logging.Writer{Logger: cfg.Log, Level: cfg.Log.Level()}
	gin.DefaultWriter = ginLogWriter
	gin.DefaultErrorWriter = ginLogWriter
	router.Use(ginzap.RecoveryWithZap(cfg.Log.Desugar(), true))
	// The language of the answers' texts for people (Accept-Language: de or en, German by default), for REST and MCP alike, before anything can answer.
	router.Use(ginweb.Language())
	router.Use(ginweb.LimitRequestBody(MaxRequestBodyBytes))

	// The probes, without authentication: /healthz (alive) and /readyz (the checks of Probes).
	probes := cfg.Probes
	if probes == nil {
		probes = &ginweb.Health{}
	}
	probes.Mount(router)

	// Setup static file serving routes
	staticGroup := router.Group("/")
	staticGroup.Use(cors.Default())
	// These routes serve the landing page, swagger.json and config.json — all of
	// which embed the running version. Served uncached so a deploy is visible on
	// the next reload instead of whenever a browser cache expires. (The generated
	// TypeScript client used to be served here too and had the same problem
	// harder — a stale cached SDK once masked the identity
	// picker; it is an npm package consumed at build time now.) In DevMode the
	// whole router already gets this middleware.
	if !cfg.DevMode {
		staticGroup.Use(ginweb.DisableCaching())
	}
	RegisterStaticRoutes(staticGroup, cfg.StaticConfig)

	cfg.API.Log = cfg.Log

	// Setup API v1 routes
	apiV1Group := router.Group("/v1")

	// Cross-origin access for the API is restricted to configured origins.
	ginweb.EnableCORS(apiV1Group, ginweb.CORSOptions{
		AllowedOrigins: cfg.CORSAllowedOrigins,
		DevMode:        cfg.DevMode,
		AllowHeaders:   []string{"Origin", "Content-Type", "Authorization", "X-DNS-Key-Name", "X-DNS-Key-Algorithm", "X-DNS-Key", authn.ActAsHeader},
		Log:            cfg.Log,
	})

	// Apply authentication middleware to API routes if provided
	if cfg.AuthMiddleware != nil {
		apiV1Group.Use(withLLMProjectAuth(cfg.AuthMiddleware, cfg.LLMProjectAuth))
	}

	// The read-only rule for REST, mounted here rather than inside the auth
	// middleware: "anything but GET is a write" is true of these routes and of
	// nothing else, so it belongs to the group it describes. The exceptions are the POSTs that read (readOnlyPOSTs), which a read-only token may use.
	apiV1Group.Use(rejectWritesExceptReads(ginweb.RejectWritesForReadOnlyTokens(cfg.Log)))

	// Register API routes with the provided tree service and the act-as allowlist
	RegisterApiRoutes(apiV1Group, cfg.API, cfg.Log)

	// After RegisterApiRoutes: the token handlers read the AuthContext that
	// EffectiveAuthMiddleware sets there.
	RegisterTokenRoutes(apiV1Group, cfg.Tokens, cfg.Log)
	// After RegisterApiRoutes too, for the same reason (api_llm_project.go).
	registerLLMProjectRoutes(apiV1Group, cfg.API, cfg.LLMProjects)

	// Always register reconciler admin endpoints so CORS headers are present even
	// when the reconciler is disabled. Handlers return 503 when Reconciler is nil.
	RegisterReconcilerRoutes(apiV1Group, cfg.Reconciler, cfg.RootAdminTokens, cfg.Log)
	RegisterUsageAdminRoutes(apiV1Group, cfg.API, cfg.RootAdminTokens, cfg.Log)
	RegisterCatalogAdminRoutes(apiV1Group, cfg.API, cfg.RootAdminTokens, cfg.Log)

	// The routes for services (GET /v1/areas/latex/access, the deprecated GET /v1/areas/latex/projects): a group of their own, with a service read token instead of a person's sign-in, outside the CORS group (no browser calls them).
	RegisterAreaRoutes(router, cfg.Areas, cfg.Log)

	// The MCP endpoint: same authentication as /v1, deliberately WITHOUT
	// RejectWritesForReadOnlyTokens. Every MCP call is a POST, so the method
	// cannot say whether an operation writes — the tool does, and mcp.go checks
	// it there. No CORS: this is for a local MCP client, not a browser.
	mcpGroup := router.Group("/mcp")
	// /mcp has no CORS group of its own, so the cross-origin guard EnableCORS brings to /v1 is mounted here.
	mcpGroup.Use(ginweb.RejectCrossOriginWrites(ginweb.CrossOriginOptions{DevMode: cfg.DevMode, Log: cfg.Log}))
	if cfg.AuthMiddleware != nil {
		mcpGroup.Use(cfg.AuthMiddleware)
	}
	RegisterMCPRoutes(mcpGroup, cfg.API, cfg.Log)

	return router
}

// readOnlyPOSTs are the routes under /v1 that are POSTs but change nothing, so a read-only token may use them: the portal assistant, which builds its tools for a read-only caller whatever the token (api_assistant.go). Decided 25.11.2026 (Dennis).
var readOnlyPOSTs = map[string]bool{"/v1/assistant/ask": true}

// rejectWritesExceptReads is the read-only rule for REST with the routes of readOnlyPOSTs let through.
func rejectWritesExceptReads(reject gin.HandlerFunc) gin.HandlerFunc {
	return func(c *gin.Context) {
		if c.Request.Method == http.MethodPost && readOnlyPOSTs[c.FullPath()] {
			c.Next()
			return
		}
		reject(c)
	}
}

// MaxRequestBodyBytes bounds a request body (ginweb.LimitRequestBody: 413 where the request announces more, a failed read where it does not). The largest legitimate one — a project with its full list of members and a long reason — is a few kilobytes; without a bound a single request could make the server read and decode as much as it is sent.
const MaxRequestBodyBytes = 1 << 20

// resources is the current catalogue; none where no catalogue is configured.
func (cfg APIConfig) resources() []common.Resource {
	if cfg.Catalog == nil {
		return nil
	}
	return cfg.Catalog.Resources()
}

// RegisterApiRoutes wires all resource-management API endpoints.
func RegisterApiRoutes(v1 *gin.RouterGroup, cfg APIConfig, log *zap.SugaredLogger) *gin.RouterGroup {
	v1.Use(identity.EffectiveAuthMiddleware(cfg.Identity, cfg.ActAsTokens, log))

	v1.GET("/config", getConfig(cfg))
	v1.GET("/act-as", getActAs(cfg))

	v1.GET("/principals/search", searchPrincipals(cfg))

	nodes := v1.Group("/nodes")
	{
		nodes.GET("/mine", listMyNodes(cfg))
		nodes.GET("/to-manage", listNodesToManage(cfg))
		nodes.GET("/my-budgets", listMyBudgets(cfg))
		nodes.GET("/eligible-for-me", listEligibleBudgets(cfg))
		nodes.GET("/eligible-for-owner", listEligibleBudgetsForOwner(cfg))
		nodes.GET("/search", searchNodes(cfg))
		nodes.GET("/:id", getNode(cfg))
		nodes.GET("/:id/children", listNodeChildren(cfg))
		nodes.POST("", createNode(cfg))
		nodes.POST("/split", planProjectSplit(cfg))
		nodes.PUT("/:id", updateNode(cfg))
		nodes.DELETE("/:id", deleteNode(cfg))
		nodes.POST("/:id/request-change", requestNodeChange(cfg))
		nodes.POST("/:id/approve", approveNode(cfg))
		nodes.POST("/:id/reject", rejectNode(cfg))
		nodes.POST("/:id/release", releaseNode(cfg))
		nodes.POST("/:id/deletion", requestNodeDeletion(cfg))
		nodes.POST("/:id/reparent", reparentNode(cfg))
		nodes.POST("/:id/transfer-owner", transferNodeOwner(cfg))
		nodes.PUT("/:id/attributes", setNodeAttributes(cfg))
		nodes.DELETE("/:id/external-groups/:groupId", removeNodeExternalGroup(cfg))
		nodes.GET("/:id/usage", getNodeUsage(cfg))
		nodes.POST("/:id/promote", promoteNode(cfg))
		registerObjectStorageRoutes(nodes, cfg)
	}

	registerOpenStackCredentialRoutes(v1, cfg)

	est := v1.Group("/estimate")
	{
		est.GET("/options", getEstimateOptions(cfg))
		est.POST("", postEstimate(cfg))
		est.POST("/describe", postEstimateDescribe(cfg))
	}

	v1.POST("/assistant/ask", postAssistantAsk(cfg))

	return v1
}

// uiResource is what a resource looks like to the browser.
//
// A type of its own rather than the catalogue entry with the private parts
// removed. Both produce the same JSON today; the difference is what happens when
// somebody adds a field to ManagedProject. Stripping is a list of things NOT to
// send, so a new field ships by default and the omission is silent — that is how
// the OpenStack grant targets nearly went out. Here a new field reaches the
// browser only when someone writes it down.
type uiResource struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Default  int    `json:"default"`
	Min      int    `json:"min"`
	Max      int    `json:"max"`
	Unit     string `json:"unit,omitempty"`
	Message  string `json:"message,omitempty"`
	Kind     string `json:"kind,omitempty"`
	Group    string `json:"group,omitempty"`
	ShowOnUI bool   `json:"show_on_ui,omitempty"`
	// GrantType is the kind of an availability (network, flavor, image), which
	// tells how its use is counted — devices on a network, servers otherwise.
	// The type only: the target stays private.
	GrantType string `json:"grant_type,omitempty"`
	// Provider is the system that carries the resource out (openstack,
	// workspaces), so the UI can group by it.
	Provider string `json:"provider,omitempty"`
	// Area is the concern it serves (cloud, workspaces, llm, latex): the UI arranges projects and forms by it.
	Area string `json:"area,omitempty"`
	// Window is the time window of an amount per window (kind window): 24h, 7d or 30d.
	Window string `json:"window,omitempty"`
	// Accounting is what a limit of the resource bounds: "allocation" (what is handed out has to fit into a budget) or "consumption" (what is consumed in the window; grants may add up to more than a budget). Always set.
	Accounting string `json:"accounting" enums:"allocation,consumption"`
	// GPUClass is the pool, tier, GPU types and lending of a GPU class's resources, so the UI can arrange them by pool.
	GPUClass *common.GPUClassInfo `json:"gpu_class,omitempty"`
	// ObjectStorage marks the quantity carried out as the project's S3 object storage (rgw_quota): the UI offers a project with only object storage from it.
	ObjectStorage bool `json:"object_storage,omitempty"`
}

func uiResourceFrom(r common.Resource) uiResource {
	return uiResource{
		ID:            r.ID,
		Name:          r.Name,
		Default:       r.Default,
		Min:           r.Min,
		Max:           r.Max,
		Unit:          r.Unit,
		Message:       r.Message,
		Kind:          r.Kind,
		Group:         r.Group,
		ShowOnUI:      r.ShowOnUI,
		GrantType:     r.GrantType,
		Provider:      r.Provider,
		Area:          r.InArea(),
		Window:        r.Window,
		GPUClass:      r.GPUClass,
		Accounting:    cmp.Or(r.Accounting, common.AccountingAllocation),
		ObjectStorage: r.Accounts == common.AccountsObjectStorage,
	}
}

// capsIn are caps as /v1/config hands them out, in l.
func capsIn(caps []common.Cap, l msg.Lang) []common.CapView {
	out := make([]common.CapView, 0, len(caps))
	for _, d := range caps {
		out = append(out, d.In(l))
	}
	return out
}

// getConfig returns the system-wide resource configuration.
//
//	@Summary		Get resource configuration
//	@Description	Retrieves system-wide configuration including resource types and OpenStack roles, and which feature gates are open to the caller (features; UI-only, the API behind a gated feature stays open).
//	@Tags			config
//	@Produce		json
//	@Security		Bearer
//	@Success		200	{object}	ConfigResponse	"Resource configuration."
//	@ID				getConfig
//	@Router			/v1/config [get]
func getConfig(cfg APIConfig) gin.HandlerFunc {
	return func(c *gin.Context) {
		auth, ok := caller(c)
		if !ok {
			return
		}
		all := cfg.resources()
		resources := make([]uiResource, 0, len(all))
		for _, r := range all {
			// A withdrawn availability is still known but offered to nobody.
			if !r.ShowOnUI || r.Withdrawn {
				continue
			}
			resources = append(resources, uiResourceFrom(r))
		}

		config := ConfigResponse{
			Resources:             resources,
			Roles:                 common.Roles,
			Caps:                  capsIn(cfg.Caps, ginweb.Lang(c)),
			ProvisioningEnabled:   cfg.ProvisioningEnabled != nil && cfg.ProvisioningEnabled(),
			Providers:             append([]string{}, cfg.Providers...),
			OpenstackDashboardURL: cfg.OpenstackDashboardURL,
			Retirement:            cfg.Retirement,
			Features:              cfg.Features.For(auth.EffectiveTokens),
			ObjectStorage:         cfg.objectStorageInfo(),
			OpenStackCredentials:  cfg.openStackCredentialsInfo(),
		}
		if cfg.Assistant != nil && cfg.Assistant.Agent != nil {
			config.Assistant = "read_only"
		}
		c.JSON(http.StatusOK, config)
	}
}
