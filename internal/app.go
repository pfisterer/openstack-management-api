package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/pfisterer/cloud-self-service-golib/notify"
	"github.com/pfisterer/openstack-management-api/internal/core/model"
	"github.com/pfisterer/openstack-management-api/internal/core/nodestore"
	"github.com/pfisterer/openstack-management-api/internal/core/roles"
	"github.com/pfisterer/openstack-management-api/internal/identity"
	"github.com/pfisterer/openstack-management-api/internal/webhook"
	"gorm.io/gorm"

	"github.com/gin-gonic/gin"
	"github.com/pfisterer/cloud-self-service-golib/ginweb"
	"github.com/pfisterer/cloud-self-service-golib/logging"
	"github.com/pfisterer/cloud-self-service-golib/loop"
	"github.com/pfisterer/cloud-self-service-golib/oidcauth"
	"github.com/pfisterer/cloud-self-service-golib/retry"
	"github.com/pfisterer/cloud-self-service-golib/token"
	"github.com/pfisterer/cloud-self-service-golib/tokengorm"
	"github.com/pfisterer/openstack-management-api/internal/assistant"
	"github.com/pfisterer/openstack-management-api/internal/common"
	"github.com/pfisterer/openstack-management-api/internal/core/tree"
	"github.com/pfisterer/openstack-management-api/internal/core/usage"
	"github.com/pfisterer/openstack-management-api/internal/dev"
	"github.com/pfisterer/openstack-management-api/internal/estimate"
	"github.com/pfisterer/openstack-management-api/internal/metrics"
	"github.com/pfisterer/openstack-management-api/internal/provider/aiaas"
	"github.com/pfisterer/openstack-management-api/internal/provider/latex"
	"github.com/pfisterer/openstack-management-api/internal/provider/openstack/catalog"
	osclient "github.com/pfisterer/openstack-management-api/internal/provider/openstack/client"
	"github.com/pfisterer/openstack-management-api/internal/provider/openstack/credentials"
	"github.com/pfisterer/openstack-management-api/internal/provider/openstack/reconciler"
	"github.com/pfisterer/openstack-management-api/internal/provider/openstack/rgw"
	"github.com/pfisterer/openstack-management-api/internal/roleprovider"
	"github.com/pfisterer/openstack-management-api/internal/webserver"
	"go.uber.org/zap"
)

// startupWait is how long the service tries to reach the OIDC provider's discovery at startup before it gives up.
const startupWait = 60 * time.Second

// followMaxInterval is how often the hook "always the maximum" runs without a budget change: who is eligible for a budget comes from the role provider, which tells nobody when it changes.
const followMaxInterval = 15 * time.Minute

// apiTokenPrefix is what tells this service's tokens apart from an OIDC bearer
// token, and from another service's tokens. It matches the prefix the auth
// middleware routes on.
const apiTokenPrefix = "os_mgt_"

func configureStores(cfg *StorageConfiguration, log *zap.SugaredLogger) (nodestore.Store, *token.Service, usage.Store, catalog.Store, aiaas.ClassStore, error) {
	storageType := strings.ToLower(strings.TrimSpace(cfg.Type))

	switch storageType {

	case "memory":
		// Memory mode is intended for local development and tests. Tokens do
		// not survive a restart here, which is fine for the one and unusable
		// for the other.
		return nodestore.NewInMemoryStore(log), token.NewService(apiTokenPrefix, token.NewMemoryStore()), usage.NewMemoryStore(), &catalog.MemoryStore{}, &aiaas.MemoryClassStore{}, nil

	case "postgres":
		store, err := nodestore.NewPostgresStore(cfg.ConnectionString, log)
		if err != nil {
			return nil, nil, nil, nil, nil, fmt.Errorf("postgres storage: %w", err)
		}
		// Same connection pool: this Postgres is shared with PowerDNS and its
		// connection budget is the reason NewPostgresStore caps it at all.
		tokens, err := tokengorm.NewService(apiTokenPrefix, store.DB())
		if err != nil {
			return nil, nil, nil, nil, nil, fmt.Errorf("token storage: %w", err)
		}
		used, err := usage.NewPostgresStore(store.DB())
		if err != nil {
			return nil, nil, nil, nil, nil, fmt.Errorf("usage storage: %w", err)
		}
		availabilities, err := catalog.NewPostgresStore(store.DB())
		if err != nil {
			return nil, nil, nil, nil, nil, fmt.Errorf("catalog storage: %w", err)
		}
		gpuClasses, err := aiaas.NewPostgresClassStore(store.DB())
		if err != nil {
			return nil, nil, nil, nil, nil, err
		}
		return store, tokens, used, availabilities, gpuClasses, nil

	default:
		return nil, nil, nil, nil, nil, fmt.Errorf("unsupported storage type %q", cfg.Type)
	}
}

// tokenLookupFor adapts the token service to what the auth middleware wants.
func tokenLookupFor(tokens *token.Service) identity.TokenLookupFunc {
	return func(ctx context.Context, secret string) (identity.TokenLookupResult, error) {
		rec, err := tokens.Lookup(ctx, secret)
		if errors.Is(err, token.ErrNotFound) {
			return identity.TokenLookupResult{Found: false}, nil
		}
		if err != nil {
			return identity.TokenLookupResult{}, err
		}
		return identity.TokenLookupResult{
			Found:    true,
			Subject:  rec.Subject,
			ReadOnly: rec.ReadOnly,
		}, nil
	}
}

// configureAuthMiddleware returns the middleware and, where one exists, the
// verifier behind it — the webserver reports its state to the UI, so a login
// that cannot work says why instead of just failing.
func configureAuthMiddleware(cfg *WebServerConfig, tokenLookup identity.TokenLookupFunc, userTokenResolver identity.UserTokenResolverFunc, log *zap.SugaredLogger) (gin.HandlerFunc, *oidcauth.Verifier, error) {

	// Setup Web server
	var authMiddleware gin.HandlerFunc
	var verifier *oidcauth.Verifier

	if cfg.DummyAuth {
		log.Warnw("DummyAuth enabled: every request is signed in as the dev user (no SSO); other people via X-Act-As", "dev_user", cfg.DevAuthUser)
		authMiddleware = dev.DummyAuthMiddleware(cfg.DevAuthUser)
	} else {

		// Create OIDC Auth Verifier. With OIDC_JWKS_URL configured this makes no
		// network call, so a provider that is down cannot stop this service
		// from starting (see the oidcauth package). Without it the issuer is
		// asked at once, and that is tried again for up to a minute: right
		// after a pod starts the NetworkPolicies may not let it through yet.
		oidcAuthVerifier, err := oidcauth.NewWithRetry(context.Background(), identity.OIDCVerifierConfig{
			IssuerURL: cfg.OIDCIssuerURL,
			ClientID:  cfg.OIDCClientID,
			JWKSURL:   cfg.OIDCJWKSURL,
		}, log, retry.Policy{Total: startupWait})

		if err != nil {
			log.Fatalf("Failed to initialize OIDCAuthVerifier: %v", err)
		}

		verifier = oidcAuthVerifier
		authMiddleware = identity.CombinedAuthMiddleware(oidcAuthVerifier, tokenLookup, userTokenResolver, log)
	}
	return authMiddleware, verifier, nil
}

// llmProjectAuthMiddleware is the authentication of POST /v1/areas/llm/auto-project: the one of /v1 (nil, used as it is, where no further client is configured or the dummy authentication runs), plus the ID tokens of the clients of LLM_AUTO_PROJECT_ID_TOKEN_CLIENTS, each verified against the same issuer and keys with its own client as audience (identity.AnyVerifier). No service token: the route creates only the caller's own project from what the caller could take themself, so it needs no right of a service to act for anybody.
func llmProjectAuthMiddleware(cfg *WebServerConfig, own *oidcauth.Verifier, tokenLookup identity.TokenLookupFunc, userTokenResolver identity.UserTokenResolverFunc, log *zap.SugaredLogger) gin.HandlerFunc {
	if cfg.DummyAuth || own == nil || len(cfg.LLMAutoProjectIDTokenClients) == 0 {
		return nil
	}
	verifiers := identity.AnyVerifier{own}
	for _, client := range cfg.LLMAutoProjectIDTokenClients {
		client = strings.TrimSpace(client)
		if client == "" || client == cfg.OIDCClientID {
			continue
		}
		v, err := oidcauth.NewWithRetry(context.Background(), identity.OIDCVerifierConfig{IssuerURL: cfg.OIDCIssuerURL, ClientID: client, JWKSURL: cfg.OIDCJWKSURL}, log, retry.Policy{Total: startupWait})
		if err != nil {
			log.Fatalf("Failed to initialize the verifier for ID tokens of %q: %v", client, err)
		}
		verifiers = append(verifiers, v)
	}
	log.Infow("Personal LLM project: ID tokens of further clients", "clients", cfg.LLMAutoProjectIDTokenClients)
	return identity.CombinedAuthMiddlewareWith(verifiers, tokenLookup, userTokenResolver, log)
}

func RunApplication() {
	// Load application configuration
	config, err := loadAppConfiguration()
	if err != nil {
		fmt.Fprintf(os.Stderr, "Failed to load application configuration: %v\n", err)
		os.Exit(1)
	}

	// Initialize logger
	log, logger := logging.Init(config.DevMode)
	defer log.Sync()
	logger.Info("Starting OpenStack Management Application")
	logAppConfig(config, logger)

	// Fail closed: the dummy-auth bypass (every request signed in as the dev user,
	// a root admin, without any verification) must never run outside development.
	if config.WebServer.DummyAuth && !config.DevMode {
		logger.Fatal("API_DUMMY_AUTH=true is not allowed when API_MODE=production — refusing to start with an authentication bypass")
	}

	// A trial run of the migration to allocation leaves: report and leave, nothing written.
	if config.MigrateDryRun {
		if config.Storage.Type != "postgres" {
			logger.Fatal("MIGRATE_DRY_RUN needs DB_TYPE=postgres")
		}
		rep, err := nodestore.DryRunAllocationMigration(config.Storage.ConnectionString, logger)
		out, _ := json.MarshalIndent(rep, "", "  ")
		fmt.Println(string(out))
		if err != nil {
			logger.Fatalw("Migration to allocation leaves would fail", "error", err)
		}
		logger.Info("Migration to allocation leaves: dry run passed, nothing written")
		return
	}

	// Configure resource storage and token lookup
	nodeStore, apiTokens, usageStore, catalogStore, gpuClassStore, err := configureStores(&config.Storage, logger)
	if err != nil {
		logger.Fatal("Failed to initialize storage", zap.Error(err))
	}
	// The configured quantities plus the availabilities root admins manage in
	// the portal; everything below reads it live.
	resourceCatalog, err := catalog.Load(context.Background(), config.ProjectDefinitions, catalogStore, logger)
	if err != nil {
		logger.Fatal("Failed to load the resource catalogue", zap.Error(err))
	}
	logger.Infof("Using storage backend: %s", config.Storage.Type)

	// Create role provider based on ROLE_PROVIDER env var ("http" or "mock").
	roleProviderType, err := resolveRoleProviderType(config.RoleProvider.Type, config.DevMode)
	if err != nil {
		logger.Fatalw("Refusing to start", "error", err)
	}
	var roleProvider roles.Provider
	switch roleProviderType {
	case roleProviderHTTP:
		logger.Infow("Using HttpRoleProvider", "url", config.RoleProvider.URL)
		rp, err := roleprovider.NewHttpRoleProvider(
			config.RoleProvider.URL,
			config.RoleProvider.APIToken,
			config.ServiceTimeoutSeconds,
			logger,
		)
		if err != nil {
			logger.Fatalw("Failed to create HttpRoleProvider", zap.Error(err))
		}
		roleProvider = rp
	case roleProviderMock:
		// Built-in demo identities — for local/offline dev (pairs with dummy-auth); resolveRoleProviderType refuses it in production.
		logger.Warn("Using MockRoleProvider (built-in demo identities) — development only")
		roleProvider = dev.NewMockRoleProvider()
	}

	requestTimeout := time.Duration(config.ServiceTimeoutSeconds) * time.Second
	// Who a caller is and acts as (acting on behalf via X-Act-As, principal search).
	identitySvc := identity.NewService(nodeStore, roleProvider, requestTimeout, logger)
	// The tree sees every provider's resources as one catalogue: OpenStack's,
	// which root admins extend at runtime, the configured ones of the others,
	// and the GPU classes of the AI service, which its GPU administration adds
	// at runtime (two resources each; the classes seen are kept, so the tree
	// knows them even when the AI service does not answer at a start).
	var aiaasClient *aiaas.Client
	if config.AIaaS.URL != "" {
		aiaasClient = aiaas.NewClient(config.AIaaS.URL, config.AIaaS.Token, 30*time.Second)
	}
	gpuCatalog := aiaas.NewGPUCatalog(config.ProviderResources, gpuClassStore, aiaasClient, logger)
	if err := gpuCatalog.Load(context.Background()); err != nil {
		logger.Fatalw("Failed to load the GPU classes of the AI service", "error", err)
	}
	if aiaasClient != nil {
		refreshCtx, cancelRefresh := context.WithTimeout(context.Background(), 15*time.Second)
		if _, err := gpuCatalog.Refresh(refreshCtx); err != nil {
			logger.Warnw("GPU classes of the AI service not refreshed at the start; the ones seen before apply", "error", err)
		}
		cancelRefresh()
	}
	allResources := common.CombinedCatalog{resourceCatalog, gpuCatalog}
	treeSvc := tree.NewService(nodeStore, roleProvider, allResources.Resources(), config.RootAdminTokens, requestTimeout, config.MaxAuthorizedUsersOther, tree.Accounting{
		ChargeInUse:    config.ChargeOSInUse,
		ChargeReleased: config.ChargeReleased,
		ChargeArchived: config.ChargeArchived,
	}, logger)
	// A deletion request is only accepted where a reconciler will act on it.
	treeSvc.UseCatalog(allResources)
	var deleting []string
	if config.Reconciler.Enabled && reconciler.DeletesOnRequest(config.Reconciler.ReleasedDelete) {
		deleting = append(deleting, osclient.Provider)
	}
	if config.AIaaS.URL != "" {
		deleting = append(deleting, aiaas.Provider)
	}
	if latex.Configured(allResources.Resources()) {
		deleting = append(deleting, latex.Provider)
	}
	treeSvc.SetDeletingProviders(deleting...)
	treeSvc.SetMaxProjectsPerOwner(config.MaxProjectsPerOwner)
	// What the providers tell the tree beyond their resources: the caps a budget sets for the projects below it, and how many members a project of theirs may list.
	if err := treeSvc.SetCaps(aiaas.Caps); err != nil {
		logger.Fatalw("Invalid caps of the providers", "error", err)
	}
	treeSvc.SetProviderRules(osclient.Rules{Members: config.MaxAuthorizedUsers}, aiaas.Rules{Members: config.MaxAuthorizedUsersOther})
	treeSvc.SetExpiry(tree.Expiry{EndingNoticeDays: config.Expiry.EndingNoticeDays, PortalURL: config.Expiry.PortalURL})

	// Bootstrap: optional mock seed into an empty store, then ensure the
	// structural root/unassigned nodes (root admin scope is synced from config).
	var mockIdentities []common.Identity
	var mockNodes []model.Node
	if config.Storage.AddMockData {
		mockIdentities, mockNodes = dev.DefaultMockTreeState()
		mockNodes = dev.WithProviderBudget(mockNodes, config.ProviderResources)
	}
	if err := treeSvc.Bootstrap(context.Background(), mockIdentities, mockNodes); err != nil {
		logger.Fatal("Failed to bootstrap resource tree", zap.Error(err))
	}

	//Create authentication middleware based on configuration.
	authMiddleware, oidcVerifier, err := configureAuthMiddleware(&config.WebServer, tokenLookupFor(apiTokens), roleProvider.GetUserTokens, logger)
	if err != nil {
		logger.Fatal("Failed to initialize authentication middleware", zap.Error(err))
	}

	llmProjectAuth := llmProjectAuthMiddleware(&config.WebServer, oidcVerifier, tokenLookupFor(apiTokens), roleProvider.GetUserTokens, logger)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Events for the notification service; without NOTIFY_URL none.
	if config.Notify.URL != "" && config.Notify.Token == "" {
		logger.Fatal("NOTIFY_URL is set but NOTIFY_TOKEN is not")
	}
	treeSvc.SetNotifier(notify.New(ctx, tree.NotifySource, config.Notify.URL, config.Notify.Token, logger))
	// "Project changed" for the LLM service; without LLM_PROJECT_WEBHOOK_URLS none.
	if len(config.LLMProjectWebhook.URLs) > 0 && config.LLMProjectWebhook.Secret == "" {
		logger.Fatal("LLM_PROJECT_WEBHOOK_URLS is set but LLM_PROJECT_WEBHOOK_SECRET is not")
	}
	treeSvc.SetProjectWebhook(webhook.New(ctx, config.LLMProjectWebhook.URLs, config.LLMProjectWebhook.Secret, logger))
	logger.Infow("Project webhook", "urls", config.LLMProjectWebhook.URLs)
	logger.Infow("Ends of projects", "notifications", config.Notify.URL != "", "ending_notice_days", config.Expiry.EndingNoticeDays)
	go treeSvc.RunExpiryLoop(ctx, time.Duration(config.Expiry.IntervalMinutes)*time.Minute)
	// The hook "always the maximum" follows every budget change at once; the interval catches what changes in the role provider (who is eligible).
	go treeSvc.RunFollowMaxLoop(ctx, followMaxInterval)

	// Setup Gin web server with configured dependencies.

	// Without a reconciler nothing is checked in OpenStack, and nothing is
	// granted there either.
	catalogAdmin := &catalog.Admin{Catalog: resourceCatalog, Tree: treeSvc}

	// The AI service as the second provider: it carries out the projects that
	// hold its resources, like the reconciler does for OpenStack.
	if config.AIaaS.URL != "" {
		if config.AIaaS.Token == "" {
			logger.Fatal("AIAAS_URL is set but AIAAS_TREE_TOKEN is not")
		}
		syncer := &aiaas.Syncer{
			Tree:      treeSvc.ProviderSync(aiaas.Provider),
			Service:   aiaasClient,
			Resources: allResources.Resources,
			Interval:  time.Duration(config.AIaaS.IntervalSeconds) * time.Second,
			GraceDays: config.AIaaS.DeleteGraceDays,
			Log:       logger,
		}
		logger.Infow("Starting the AI service provider", "url", config.AIaaS.URL, "interval_seconds", config.AIaaS.IntervalSeconds)
		go syncer.Run(ctx)
		// New GPU classes reach the tree within AIAAS_CLASS_INTERVAL_SECONDS (30 s); the root gets them unlimited, to be granted down like any quantity.
		gpuCatalog.OnNew = treeSvc.AdoptNewResources
		gpuCatalog.OnRename = treeSvc.RenameResources
		go gpuCatalog.Run(ctx, time.Duration(max(config.AIaaS.ClassIntervalSeconds, 5))*time.Second)
	}

	// LaTeX (Overleaf) as a provider that creates nothing: it marks its projects as carried out and removes released ones when due; the Overleaf side asks per person (GET /v1/areas/latex/access, from the budgets) and may still read the old projects (GET /v1/areas/latex/projects, deprecated).
	// One view for the loop and the read route: every ProviderSync is one more channel the service signals on.
	var latexView *tree.ProviderSync
	if latex.Configured(allResources.Resources()) {
		latexView = treeSvc.ProviderSync(latex.Provider)
		syncer := &latex.Syncer{
			Tree:      latexView,
			GraceDays: config.Reconciler.ReleasedDeleteGraceDays,
			Interval:  time.Duration(config.AIaaS.IntervalSeconds) * time.Second,
			Log:       logger,
		}
		logger.Infow("Starting the LaTeX provider", "service_read_tokens", len(config.ServiceReadTokens))
		go syncer.Run(ctx)
	}

	// The admin client of the object storage, shared by the reconciler (quota, measurement) and the API (overview); nil (not a typed nil) when it is not configured, which switches quota and measurement off.
	var rgwAdmin rgw.Admin
	if config.RGW.AdminEnabled() {
		rgwAdmin = rgw.New(config.RGW.AdminEndpoint, config.RGW.AccessKey, config.RGW.SecretKey, config.RGW.Region, nil)
	}
	// The reconciler's OpenStack connection once it is up, for the S3 keys of the API (s3Keys).
	var liveOpenStack atomic.Pointer[osclient.OpenStackClient]

	// A local ReconcilerAPI variable avoids passing a typed nil as the interface,
	// which would make cfg.Reconciler != nil even when no reconciler exists.
	var reconcilerAPI webserver.ReconcilerAPI
	if config.Reconciler.Enabled {
		if err := reconciler.ValidateGroupPrefix(config.Reconciler.GroupPrefix); err != nil {
			logger.Fatalw("Invalid reconciler configuration", "error", err)
		}
		if err := reconciler.ValidateReleasedDelete(config.Reconciler.ReleasedDelete); err != nil {
			logger.Fatalw("Invalid reconciler configuration", "error", err)
		}
		if err := reconciler.ValidatePurgeSkipStages(config.Reconciler.PurgeSkipStages); err != nil {
			logger.Fatalw("Invalid reconciler configuration", "error", err)
		}
		logger.Infow("Starting reconciler", "interval_seconds", config.Reconciler.IntervalSeconds, "dry_run", config.Reconciler.DryRun)

		// Connecting to OpenStack is retried in the background rather than done
		// once here: a cloud that is away for a minute must not disable
		// provisioning until somebody restarts the pod. See reconciler.Supervisor.
		supervisor := &reconciler.Supervisor{}
		supervisor.ConnectAndStart(ctx, func() (*reconciler.Reconciler, error) {
			osClient, osErr := osclient.NewFromConfig(config.Openstack, log, logger)
			if osErr != nil {
				return nil, osErr
			}
			osClient.SetTagConfig(config.Reconciler.ManagedProjectTag, config.Reconciler.ResourceIDTagPrefix)
			osClient.SetManagedGroupPrefix(config.Reconciler.GroupPrefix)
			osClient.SetFederationConfig(config.Openstack.FederatedProvisioning, config.Openstack.FederatedIdPID, config.Openstack.FederatedProtocolID, config.Openstack.FederatedDomainID)

			reconcilerCfg := reconciler.Config{
				Interval:                 time.Duration(config.Reconciler.IntervalSeconds) * time.Second,
				GroupPrefix:              config.Reconciler.GroupPrefix,
				ScopeParentID:            config.Reconciler.ScopeParentID,
				ScopeParentName:          config.Reconciler.ScopeParentName,
				DryRun:                   config.Reconciler.DryRun,
				ReleasedArchive:          config.Reconciler.ReleasedArchive,
				ReleasedDelete:           config.Reconciler.ReleasedDelete,
				ReleasedDeleteGraceDays:  config.Reconciler.ReleasedDeleteGraceDays,
				ArchivedTagPrefix:        config.Reconciler.ArchivedTagPrefix,
				PurgeDNSAndObjectStorage: config.Reconciler.PurgeDNSAndObjectStorage,
				PurgeSkipStages:          config.Reconciler.PurgeSkipStages,
				DeleteOrphanedUsers:      config.Reconciler.DeleteOrphanedUsers,
				PendingDeletionTagPrefix: config.Reconciler.PendingDeletionTagPrefix,
				ContactTagPrefix:         config.Reconciler.ContactTagPrefix,
				TerminationTagPrefix:     config.Reconciler.TerminationTagPrefix,
				ManagedProjectTag:        config.Reconciler.ManagedProjectTag,
				StatusTagPrefix:          config.Reconciler.StatusTagPrefix,
				Twins:                    config.Twins.Enabled,
			}
			reconcilerCfg.RGW = rgwAdmin
			reconcilerCfg.RGWTenants = config.RGW.ImplicitTenants
			rec := reconciler.New(treeSvc.ProviderSync(osclient.Provider), osClient, reconcilerCfg, config.ProjectDefinitions, roleProvider, logger)
			rec.UseCatalog(resourceCatalog)
			if config.Reconciler.UsageEnabled {
				books := usage.NewBooks(usageStore, nodeStore, osclient.CoreResources(config.ProjectDefinitions), osclient.Provider, logger)
				books.BackfillDays = config.Reconciler.UsageBackfillDays
				rec.SetUsage(books, reconciler.NewUsageSource(osClient, config.Reconciler.UsagePublicNetworks))
			}
			liveOpenStack.Store(osClient)
			return rec, nil
		}, logger)
		var _ webserver.ReconcilerAPI = supervisor
		reconcilerAPI = supervisor
		catalogAdmin.OpenStack = supervisor
	} else {
		logger.Info("Reconciler disabled (set RECONCILER_ENABLED=true to enable)")
	}

	// The resource estimator: its profiles (built in, or ESTIMATE_PROFILES_FILE), OpenStack's flavours through the reconciler's connection (cached; the configured fallback while it connects), and the model for free-text descriptions when one is configured.
	estimateCfg, err := estimate.LoadConfig(config.Estimate.ProfilesFile)
	if err != nil {
		logger.Fatalw("Invalid estimator profiles", "error", err)
	}
	estimateAPI := &webserver.EstimateConfig{
		Estimator:    estimate.New(estimateCfg, nil),
		Flavors:      &estimate.CachedFlavors{Source: flavorSource{reconcilerAPI}, Fallback: estimateCfg.Cloud.FallbackFlavors, TTL: 10 * time.Minute},
		FlavorGrants: func() map[string]string { return flavorGrants(resourceCatalog) },
	}
	// The measured usage profiles of the AI service (its GET /v1/usage-profiles, computed there nightly from LiteLLM's spend logs): fetched at the start and then once a day, retried every hour while none could be fetched; without them, or for a figure not measured enough, the configured profiles apply.
	if aiaasClient != nil {
		go loop.Run(context.Background(), loop.Schedule{Interval: time.Hour}, func(ctx context.Context) error {
			if m := estimateAPI.Estimator.Measured(); m != nil && time.Since(m.FetchedAt) < 23*time.Hour {
				return nil
			}
			rep, err := aiaasClient.UsageProfiles(ctx)
			if err != nil {
				return fmt.Errorf("usage profiles of the AI service: %w", err)
			}
			estimateAPI.Estimator.SetMeasured(measuredFrom(rep))
			logger.Infow("Estimator: measured usage profiles", "from", rep.From, "to", rep.To, "aliases", len(rep.Models))
			return nil
		}, loop.Options{Name: "estimate_profiles", Log: logger})
	}
	llmClient := estimate.ClientConfig{URL: config.Estimate.LLMURL, APIKey: config.Estimate.LLMAPIKey, Model: config.Estimate.LLMModel, TimeoutSeconds: config.Estimate.LLMTimeoutSeconds}
	if llmClient.Enabled() {
		estimateAPI.Describer = estimate.NewDescriber(estimateCfg, estimate.NewOpenAIClient(llmClient))
		logger.Infow("Estimator: free-text descriptions on", "model", config.Estimate.LLMModel, "profiles", estimateCfg.Version)
	} else {
		logger.Infow("Estimator: free-text descriptions off (ESTIMATE_LLM_URL and ESTIMATE_LLM_API_KEY unset)", "profiles", estimateCfg.Version)
	}

	// The portal assistant (stage 1, read only): on only with a model configured.
	var assistantAPI *webserver.AssistantConfig
	assistantClient := assistant.ClientConfig{URL: config.Assistant.LLMURL, APIKey: config.Assistant.LLMAPIKey, Model: config.Assistant.LLMModel, TimeoutSeconds: config.Assistant.LLMTimeoutSeconds}
	if assistantClient.Enabled() {
		assistantAPI = &webserver.AssistantConfig{
			Agent: &assistant.Agent{
				// An answer is a few sentences: 600 tokens bound what one question can cost and keep the assistant from writing essays.
				Model:     assistant.NewOpenAIClient(assistantClient, 600),
				ModelName: config.Assistant.LLMModel,
				// The scope check for answers without any tool call needs one word; 64 tokens leave room for a model that thinks first.
				Classifier: assistant.NewOpenAIClient(assistantClient, 64),
				Limits: assistant.Limits{
					MaxSteps:     config.Assistant.MaxSteps,
					MaxToolCalls: config.Assistant.MaxToolCalls,
					MaxTokens:    config.Assistant.MaxTokens,
					Timeout:      time.Duration(config.Assistant.TimeoutSeconds) * time.Second,
				},
			},
			Limiter: assistant.NewLimiter(config.Assistant.QuestionsPerHour, config.Assistant.Concurrent),
		}
		logger.Infow("Assistant: on (read only)", "model", config.Assistant.LLMModel, "questions_per_hour", config.Assistant.QuestionsPerHour, "concurrent", config.Assistant.Concurrent)
	} else {
		logger.Infow("Assistant: off (ASSISTANT_LLM_URL and ASSISTANT_LLM_API_KEY unset)")
	}

	// The probes: /healthz (alive) and /readyz (the database answers; the identity provider's keys are reported but do not take the pod out, since API tokens work without it).
	probes := &ginweb.Health{}
	if db, ok := nodeStore.(interface{ DB() *gorm.DB }); ok {
		probes.AddCheck("database", func(ctx context.Context) error {
			sqlDB, err := db.DB().DB()
			if err != nil {
				return err
			}
			return sqlDB.PingContext(ctx)
		})
	}
	if oidcVerifier != nil {
		probes.AddDegraded("oidc_keys", func(context.Context) error {
			if oidcVerifier.KeysUnavailable() {
				return errors.New(oidcVerifier.LastKeyFetchError())
			}
			return nil
		})
	}

	// Prometheus metrics (the reconciler's last run and counts, the loops' panics): a listener of its own, no ingress points at it.
	if bind := config.WebServer.MetricsBind; bind != "" {
		metricsServer := &http.Server{Addr: bind, Handler: webserver.MetricsRouter(reconcilerAPI, config.Reconciler.Enabled, budgetFigures(treeSvc, logger)), ReadHeaderTimeout: 10 * time.Second}
		logger.Infow("Metrics listening", "address", bind)
		go func() {
			if err := metricsServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				logger.Errorw("metrics listener failed", "address", bind, "error", err)
			}
		}()
	}

	router := webserver.SetupGinWebserver(webserver.SetupConfig{
		DevMode: config.DevMode,
		Log:     logger,
		Probes:  probes,
		StaticConfig: webserver.StaticConfig{
			OIDCIssuerURL: config.WebServer.OIDCIssuerURL,
			OIDCClientID:  config.WebServer.OIDCClientID,
			// Asked per request: whether the identity provider answers is a
			// state that changes while a pod runs.
			SignInAvailable: func() bool { return oidcVerifier == nil || !oidcVerifier.KeysUnavailable() },
		},
		API: webserver.APIConfig{
			ActAsTokens:  config.RootAdminTokens,
			Catalog:      allResources,
			CatalogAdmin: catalogAdmin,
			Service:      treeSvc,
			Identity:     identitySvc,
			// Asked per request: the reconciler may still be connecting.
			ProvisioningEnabled:   func() bool { return reconcilerAPI != nil && reconcilerAPI.Ready() },
			Providers:             activeProviders(config, allResources.Resources()),
			Caps:                  treeSvc.Caps(),
			OpenstackDashboardURL: config.WebServer.OpenstackDashboardURL,
			Retirement:            retirementConfig(config),
			Usage:                 usageStore,
			UsagePrices:           config.UsagePrices,
			Estimate:              estimateAPI,
			Assistant:             assistantAPI,
			Features:              config.FeatureGates,
			ObjectStorage:         objectStorageConfig(config.RGW, config.Reconciler.Enabled, rgwAdmin, &liveOpenStack),
			OpenStackCredentials:  openStackCredentialsConfig(config, &liveOpenStack, logger),
		},
		Tokens: webserver.TokenConfig{
			Service: apiTokens,
			TTL: token.TTLPolicy{
				Default:    time.Duration(config.WebServer.APITokenTTLHours) * time.Hour,
				Max:        time.Duration(config.WebServer.APITokenMaxTTLHours) * time.Hour,
				AllowNever: config.WebServer.APITokenAllowNeverExpires,
			},
		},
		Reconciler:      reconcilerAPI,
		RootAdminTokens: config.RootAdminTokens,
		Areas: webserver.AreasConfig{
			ServiceReadTokens: config.ServiceReadTokens,
			LaTeXProjects:     latexProjects(latexView),
			LaTeXAccess:       latexAccess(latexView != nil, treeSvc, allResources),
		},
		AuthMiddleware:     authMiddleware,
		CORSAllowedOrigins: config.WebServer.CORSAllowedOrigins,
		LLMProjects:        treeSvc,
		LLMProjectAuth:     llmProjectAuth,
	})

	// Start the Web server. An http.Server of its own rather than router.Run, which sets no timeouts: a client that sends its headers or body one byte a minute would hold a connection for ever.
	server := ginweb.NewServer(config.WebServer.GinBindString, router)
	logger.Infow("Listening", "address", server.Addr)
	stop, stopSignals := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stopSignals()
	if err := ginweb.ServeUntil(stop, server, ginweb.ShutdownGrace); err != nil {
		logger.Fatal("Server failed or did not stop in time", zap.Error(err))
	}
	// The background work (expiry loop, syncers) ends with the process; what it was writing is in a transaction or retried on the next pass.
	cancel()
	logger.Info("Application completed successfully")
}

// budgetFigures reads the budgets' figures for the metrics; a failure is logged here, the page shows it as osmgt_budget_figures_failed.
func budgetFigures(svc *tree.Service, log *zap.SugaredLogger) webserver.BudgetFigures {
	return func(ctx context.Context) ([]metrics.Budget, error) {
		figures, err := svc.BudgetFigures(ctx)
		if err != nil {
			log.Warnw("metrics: budget figures not read", "error", err)
			return nil, err
		}
		out := make([]metrics.Budget, 0, len(figures))
		for _, f := range figures {
			out = append(out, metrics.Budget{BudgetID: f.BudgetID, Resource: f.Resource, Consumption: f.Consumption, Value: f.Value, Limit: f.Limit})
		}
		return out, nil
	}
}

// latexProjects lists the active LaTeX projects through view; nil (LaTeX not configured) answers the route with 503.
func latexProjects(view *tree.ProviderSync) func(context.Context) ([]model.Node, error) {
	if view == nil {
		return nil
	}
	return func(ctx context.Context) ([]model.Node, error) { return view.Leaves(ctx, latex.Active) }
}

// latexAccess answers a person's Overleaf access: root admins always, others by the auto-approve budgets they may request under; nil (LaTeX not configured) answers the route with 503.
func latexAccess(configured bool, svc *tree.Service, catalog common.ResourceCatalog) func(common.TokenList) (latex.Access, error) {
	if !configured {
		return nil
	}
	return func(tokens common.TokenList) (latex.Access, error) {
		budgets, err := svc.AutoApproveBudgetsFor(tokens)
		if err != nil {
			return latex.Access{}, err
		}
		return latex.AccessOf(budgets, catalog.Resources(), svc.IsRootAdmin(tokens)), nil
	}
}

// activeProviders are the providers besides OpenStack configured here.
func activeProviders(config AppConfiguration, resources []common.Resource) []string {
	var out []string
	if config.AIaaS.URL != "" {
		out = append(out, aiaas.Provider)
	}
	if latex.Configured(resources) {
		out = append(out, latex.Provider)
	}
	return out
}

// flavorSource lists OpenStack's flavours through the reconciler's connection; none without a reconciler, and catalog.ErrUnavailable while it connects (the cache then serves the configured fallback).
type flavorSource struct{ rec webserver.ReconcilerAPI }

func (f flavorSource) Flavors(context.Context) ([]estimate.Flavor, error) {
	lister, ok := f.rec.(interface {
		Flavors() ([]osclient.FlavorInfo, error)
	})
	if f.rec == nil || !ok {
		return nil, catalog.ErrUnavailable
	}
	infos, err := lister.Flavors()
	if err != nil {
		return nil, err
	}
	out := make([]estimate.Flavor, 0, len(infos))
	for _, i := range infos {
		out = append(out, estimate.Flavor{ID: i.ID, Name: i.Name, VCPUs: i.VCPUs, RAMMB: i.RAMMB, DiskGB: i.DiskGB, GPUs: i.GPUs, Public: i.IsPublic})
	}
	return out, nil
}

// flavorGrants maps the OpenStack id of every private flavour the catalogue offers (an active availability of grant type flavor) to the availability's id.
func flavorGrants(c *catalog.Catalog) map[string]string {
	out := map[string]string{}
	for _, e := range c.Entries() {
		if e.State == catalog.StateActive && e.Grant.Type == osclient.GrantFlavor {
			out[e.Grant.Target] = e.ID
		}
	}
	return out
}

// measuredFrom is the AI service's report as the estimator reads it.
func measuredFrom(rep aiaas.UsageProfiles) *estimate.Measured {
	stat := func(s *aiaas.ProfileStat) *estimate.MeasuredStat {
		if s == nil {
			return nil
		}
		return &estimate.MeasuredStat{Median: s.Median, P90: s.P90, Samples: s.Samples, Keys: s.Keys}
	}
	m := &estimate.Measured{From: rep.From, To: rep.To, ComputedAt: rep.ComputedAt, MinKeys: rep.MinKeys, FetchedAt: time.Now(), Models: map[string]estimate.MeasuredModel{}}
	for _, p := range rep.Models {
		m.Models[p.Alias] = estimate.MeasuredModel{
			Requests: p.Requests, Keys: p.Keys,
			InputTokensPerRequest: stat(p.InputTokensPerRequest), OutputTokensPerRequest: stat(p.OutputTokensPerRequest),
			RequestsPerKeyHour: stat(p.RequestsPerKeyHour), TokensPerKeyHour: stat(p.TokensPerKeyHour),
			PeakTPMPerKey: stat(p.PeakTPMPerKey), ConcurrencyPerKey: stat(p.ConcurrencyPerKey), TokensPerKeyWindow: stat(p.TokensPerKeyWindow),
			UserAgents: p.UserAgents,
		}
	}
	return m
}

// objectStorageConfig is the object storage of the API: only with S3_PUBLIC_ENDPOINT set; the S3 keys only with the reconciler, whose OpenStack connection they use.
func objectStorageConfig(c RGWConfig, reconcilerEnabled bool, admin rgw.Admin, live *atomic.Pointer[osclient.OpenStackClient]) *webserver.ObjectStorageConfig {
	if c.PublicEndpoint == "" {
		return nil
	}
	out := &webserver.ObjectStorageConfig{Endpoint: c.PublicEndpoint, Region: c.Region, Admin: admin, Tenants: c.ImplicitTenants}
	if reconcilerEnabled {
		out.Keys = s3Keys{live: live}
	}
	return out
}

// openStackCredentialsConfig is the OpenStack credentials of the API: only with OPENSTACK_TWINS_ENABLED and the reconciler, whose OpenStack connection they use; otherwise nil, which leaves the routes out. AuthURL and Region are the OpenStack connection's.
func openStackCredentialsConfig(config AppConfiguration, live *atomic.Pointer[osclient.OpenStackClient], logger *zap.SugaredLogger) *webserver.OpenStackCredentialsConfig {
	if !config.Twins.Enabled {
		return nil
	}
	if !config.Reconciler.Enabled {
		logger.Warnw("OPENSTACK_TWINS_ENABLED needs the reconciler (RECONCILER_ENABLED): no OpenStack credentials are offered")
		return nil
	}
	return &webserver.OpenStackCredentialsConfig{
		Service: liveCredentials{live: live, svc: credentials.Service{
			PasswordKey: config.Twins.PasswordKey,
			AuthURL:     config.Openstack.AuthURL,
			Region:      config.Openstack.Region,
			MaxTTL:      time.Duration(config.Twins.CredentialMaxTTLHours) * time.Hour,
			Log:         logger,
		}},
		MaxTTLHours: config.Twins.CredentialMaxTTLHours,
		AuthURL:     config.Openstack.AuthURL,
		Region:      config.Openstack.Region,
	}
}

// liveCredentials is the credentials service (webserver.OpenStackCredentialsAPI) over the reconciler's OpenStack connection; catalog.ErrUnavailable while it connects. svc is a template: its Keystone is set per call, so the service follows a reconnect.
type liveCredentials struct {
	live *atomic.Pointer[osclient.OpenStackClient]
	svc  credentials.Service
}

func (l liveCredentials) service() (*credentials.Service, error) {
	c := l.live.Load()
	if c == nil {
		return nil, catalog.ErrUnavailable
	}
	s := l.svc
	s.KS = c
	return &s, nil
}

func (l liveCredentials) Issue(email string, projects []credentials.Project, name string, ttl *time.Duration, ephemeral bool) ([]credentials.Issued, string, error) {
	s, err := l.service()
	if err != nil {
		return nil, "", err
	}
	return s.Issue(email, projects, name, ttl, ephemeral)
}

func (l liveCredentials) List(email string) ([]osclient.AppCredential, error) {
	s, err := l.service()
	if err != nil {
		return nil, err
	}
	return s.List(email)
}

func (l liveCredentials) Delete(email, id string) error {
	s, err := l.service()
	if err != nil {
		return err
	}
	return s.Delete(email, id)
}

// s3Keys is Keystone's side of S3 keys (webserver.S3KeysAPI) over the reconciler's OpenStack connection; catalog.ErrUnavailable while it connects.
type s3Keys struct {
	live *atomic.Pointer[osclient.OpenStackClient]
}

func (k s3Keys) client() (*osclient.OpenStackClient, error) {
	if c := k.live.Load(); c != nil {
		return c, nil
	}
	return nil, catalog.ErrUnavailable
}

// KeystoneUserID finds the person's Keystone user, or creates it as the member sync would (FindOrCreateUser, federated where so configured): Keystone offers no lookup that honours the federation the same way, and the person is owner or member of a project, so the reconciler creates the user anyway.
func (k s3Keys) KeystoneUserID(email string) (string, error) {
	c, err := k.client()
	if err != nil {
		return "", err
	}
	u, err := c.FindOrCreateUser(email)
	if err != nil {
		return "", err
	}
	return u.ID, nil
}

func (k s3Keys) ListEC2Credentials(userID, projectID string) ([]osclient.EC2Credential, error) {
	c, err := k.client()
	if err != nil {
		return nil, err
	}
	return c.ListEC2Credentials(userID, projectID)
}

func (k s3Keys) CreateEC2Credential(userID, projectID string) (osclient.EC2Credential, error) {
	c, err := k.client()
	if err != nil {
		return osclient.EC2Credential{}, err
	}
	return c.CreateEC2Credential(userID, projectID)
}

func (k s3Keys) DeleteEC2Credential(userID, access string) error {
	c, err := k.client()
	if err != nil {
		return err
	}
	return c.DeleteEC2Credential(userID, access)
}
