package app

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/url"
	"os"
	"slices"
	"strings"

	"github.com/pfisterer/openstack-management-api/internal/features"

	"github.com/pfisterer/openstack-management-api/internal/provider/openstack/reconciler"
	"github.com/pfisterer/openstack-management-api/internal/webserver"

	"github.com/go-playground/validator/v10"
	"github.com/joho/godotenv"
	"github.com/pfisterer/cloud-self-service-golib/envconf"
	"github.com/pfisterer/cloud-self-service-golib/redact"
	"github.com/pfisterer/openstack-management-api/internal/common"
	"github.com/pfisterer/openstack-management-api/internal/core/usage"
	"github.com/pfisterer/openstack-management-api/internal/provider/aiaas"
	osclient "github.com/pfisterer/openstack-management-api/internal/provider/openstack/client"
	"go.uber.org/zap"
)

// StorageConfiguration holds configuration for the storage backend.
type StorageConfiguration struct {
	Type             string // e.g., "memory" or "postgres"
	ConnectionString string // e.g., Postgres DSN or empty for memory
	AddMockData      bool   // Whether to add mock data on startup
}

// ReconcilerConfiguration controls the two-way sync with OpenStack.
type ReconcilerConfiguration struct {
	// Enabled activates the reconciler. When false the reconciler goroutine is not started.
	Enabled bool `json:"enabled"`
	// IntervalSeconds is the time between automatic reconciliation runs.
	IntervalSeconds int `json:"interval_seconds"`
	// GroupPrefix is prepended to the group token when naming Keystone groups.
	// Projects are not prefixed — they are named after their node (name + node ID).
	GroupPrefix string `json:"group_prefix"`
	// ScopeParentID, when set, scopes the OS-only import to children of this parent project.
	// Projects outside this scope are ignored during the reverse-sync phase.
	ScopeParentID string `json:"scope_parent_id"`
	// ScopeParentName is the name-based alternative to ScopeParentID: the reconciler
	// resolves the project by name and creates it if it does not exist yet.
	// Ignored when ScopeParentID is set.
	ScopeParentName string `json:"scope_parent_name"`
	// DryRun runs reconciliation logic without making any writes. Useful for testing.
	DryRun bool `json:"dry_run"`
	// ManagedProjectTag is the OpenStack project tag used to identify projects created by
	// this system. Default: "dhbw-managed".
	ManagedProjectTag string `json:"managed_project_tag"`
	// ResourceIDTagPrefix is the prefix for the tag that encodes the linked request ID.
	// Full tag format: "<prefix><requestID>". Default: "dhbw-resource-id:".
	ResourceIDTagPrefix string `json:"resource_id_tag_prefix"`

	// ReleasedArchive archives the OpenStack project of a released leaf: disabled,
	// servers shelved, floating IPs released, quotas for new servers zero.
	ReleasedArchive bool `json:"released_archive"`
	// ReleasedDelete is when that project is deleted: "never", "after-grace" or
	// "immediately" (only "never" is supported yet).
	ReleasedDelete string `json:"released_delete"`
	// ReleasedDeleteGraceDays is added to the release day to compute the
	// deletion day in the pending-deletion tag. Default: 30.
	ReleasedDeleteGraceDays int `json:"released_delete_grace_days"`
	// ArchivedTagPrefix marks an archived project. Default: "archived:".
	ArchivedTagPrefix string `json:"archived_tag_prefix"`
	// PurgeDNSAndObjectStorage lets deleting a project delete its DNS zones
	// and object storage; off, they keep the project from being deleted.
	PurgeDNSAndObjectStorage bool `json:"purge_dns_and_object_storage"`
	// PurgeSkipStages names stages of emptying a project that are passed
	// over; what is in them stays behind (reconciler.PurgeStages).
	PurgeSkipStages []string `json:"purge_skip_stages"`
	// DeleteOrphanedUsers deletes accounts this service created once they
	// hold no project role; off by default, see reconciler.pruneOrphanedUsers.
	DeleteOrphanedUsers bool `json:"delete_orphaned_users"`
	// PendingDeletionTagPrefix is the tag prefix written to released projects when
	// DeleteReleasedProjects is false. The full tag is "<prefix><YYYY-MM-DD>".
	// Default: "pending-deletion:".
	PendingDeletionTagPrefix string `json:"pending_deletion_tag_prefix"`
	// TerminationTagPrefix is the tag prefix carrying a leaf's termination date,
	// so the intended end of life can be read off an OpenStack project without
	// going through this API. The value is the stored timestamp verbatim
	// (RFC3339), and the tag is absent while no date is set.
	// Default: "termination:".
	TerminationTagPrefix string `json:"termination_tag_prefix"`
	// StatusTagPrefix is the tag prefix carrying a leaf's lifecycle status, so an
	// outside workflow can select OpenStack projects by state — above all the
	// released ones it is supposed to clean up — without querying this API.
	// Full tag format: "<prefix><status>", e.g. "status:released".
	// Default: "status:". Empty switches the tag off.
	StatusTagPrefix string `json:"status_tag_prefix"`
	// ContactTagPrefix is the prefix for tags that record requester contact addresses.
	// One tag per requester email is written alongside the pending-deletion tag.
	// Default: "contact:".
	ContactTagPrefix string `json:"contact_tag_prefix"`

	// UsageEnabled records, once per finished day, what every project used
	// according to Nova's accounting (see package usage). Read-only towards
	// OpenStack. Default: true.
	UsageEnabled bool `json:"usage_enabled"`
	// UsageBackfillDays is how far back the first collection reaches into
	// Nova's records. Default: 365.
	UsageBackfillDays int `json:"usage_backfill_days"`
	// UsagePublicNetworks are the networks whose addresses count as public
	// IPv4 in the usage history besides floating IPs — networks VMs attach to
	// directly.
	UsagePublicNetworks []string `json:"usage_public_networks"`
}

type WebServerConfig struct {
	// Use dummy authentication middleware that allows all requests and sets a default user (for development/testing).
	// If false, the real authentication middleware with OIDC and API token support will be used.
	DummyAuth bool `json:"dummy_auth"`
	// DevAuthUser is who the dummy authentication signs in (API_DEV_AUTH_USER); the seed's root admin when empty. Other people are reached with X-Act-As.
	DevAuthUser string `json:"dev_auth_user"`
	// The OIDC issuer URL for authentication
	OIDCIssuerURL string `json:"oidc_issuer_url" validate:"required,url"`
	// The OIDC client ID for authentication
	OIDCClientID string `json:"oidc_client_id" validate:"required"`
	// OIDCJWKSURL is the provider's key set, e.g.
	// https://sso.example/realms/x/protocol/openid-connect/certs.
	//
	// Set it and this service starts without asking the provider anything: the
	// keys are fetched when the first token needs checking and cached after
	// that. Empty means the address is discovered from the issuer at startup,
	// which requires the provider to be up in that second — on 2026-09-25 a
	// Keycloak outage during a power cut therefore kept every restarting pod
	// down long after our own cluster was healthy.
	OIDCJWKSURL string `json:"oidc_jwks_url"`
	// The bind string for the Gin web server (e.g., ":8082")
	GinBindString string `json:"gin_bind_string" validate:"required"`
	// MetricsBind is the listener of GET /metrics (METRICS_BIND, default ":8084"); empty = no metrics. Its own port, so the ingress, which points at the API's port, never reaches it.
	MetricsBind string `json:"metrics_bind"`
	// CORSAllowedOrigins lists the exact browser origins allowed to call this
	// API cross-origin, e.g. "https://selfservice.dhbw.cloud". Empty (the
	// default) allows none: in BFF mode the SPA reaches the API same-origin
	// through its own host, so nothing cross-origin is needed at all. Every
	// entry is a full origin — scheme and host, no path, no wildcard.
	CORSAllowedOrigins []string `json:"cors_allowed_origins"`
	// LLMAutoProjectIDTokenClients (LLM_AUTO_PROJECT_ID_TOKEN_CLIENTS) are the clients of the same OIDC provider whose ID tokens POST /v1/areas/llm/auto-project takes besides this service's own sign-in and API tokens: the sign-ins the LLM service holds of a person (e.g. dhbw-sharelatex for the Overleaf key, the chat's client once it passes the person's ID token on). Verified here like this service's own (signature, issuer, expiry, verified e-mail, the client as audience); the route acts only for the person the token names. Empty: only this service's own credentials.
	LLMAutoProjectIDTokenClients []string `json:"llm_auto_project_id_token_clients"`
	// APITokenTTLHours is how long an issued API token stays valid when the
	// request does not say. It matches dynamic-zones' API_TOKEN_TTL_HOURS so
	// that the two services do not answer the same question differently.
	APITokenTTLHours int `json:"api_token_ttl_hours"`
	// APITokenAllowNeverExpires permits tokens with no expiry.
	//
	// The code default is off, deliberately more conservative than the chart:
	// a service started without configuration should not mint permanent
	// credentials. Saying yes is a deployment's decision, and this one does —
	// see the chart, and note that what carries it is visibility rather than
	// expiry (every token lists its description and last use, and revoking is
	// one request).
	APITokenAllowNeverExpires bool `json:"api_token_allow_never_expires"`
	// APITokenMaxTTLHours is the longest lifetime a caller may ask for (a year by default); 0 or less is no bound. "Never" is governed by APITokenAllowNeverExpires alone.
	APITokenMaxTTLHours int `json:"api_token_max_ttl_hours"`
	// OpenstackDashboardURL is the public address of the OpenStack dashboard
	// (Horizon), e.g. "https://newstack.dhbw.cloud". Set, the UI links every
	// project that exists in OpenStack straight to it; empty, it links nothing.
	// Configured rather than derived from the Keystone URL: the dashboard is a
	// different service on a different address, and a guess that is wrong
	// sends people to a page that does not exist.
	OpenstackDashboardURL string `json:"openstack_dashboard_url" validate:"omitempty,url"`
}

// RoleProviderConfig selects which RoleProvider implementation to use.
type RoleProviderConfig struct {
	// Type is "http" (role-provider-service) or "mock" (built-in demo identities, development only). It has no default: a service that silently ran on the demo identities would hand out their group memberships in production.
	Type string `json:"type"`
	// URL is the base URL of the group-auth-service, required when Type is "http".
	URL string `json:"url"`
	// APIToken is the Bearer token sent to group-auth-service, required when Type is "http".
	APIToken string `json:"api_token"`
}

// AppConfiguration is the top-level application configuration.
type AppConfiguration struct {
	Storage      StorageConfiguration    `json:"storage" validate:"required"`
	Openstack    osclient.Config         `json:"openstack" validate:"required"`
	Reconciler   ReconcilerConfiguration `json:"reconciler"`
	WebServer    WebServerConfig         `json:"web_server" validate:"required"`
	RoleProvider RoleProviderConfig      `json:"role_provider"`
	DevMode      bool                    `json:"dev_mode"`
	// RootAdminTokens (from ROOT_ADMIN_TOKENS) are the system-wide admin tokens.
	// They gate three surfaces: the service's root-admin checks, the reconciler
	// admin endpoints, and who may act on behalf of another person (X-Act-As).
	RootAdminTokens    common.TokenList           `json:"root_admin_tokens"`
	ProjectDefinitions []osclient.ManagedResource `json:"resource_definitions" validate:"required,min=1,dive"`
	// ProviderResources are the resources of the providers besides OpenStack
	// (from PROVIDER_RESOURCES), each carrying its provider's name.
	ProviderResources []common.Resource `json:"provider_resources,omitempty"`
	// ServiceReadTokens (from SERVICE_READ_TOKENS, "name=secret,name=secret") are the tokens other services read the routes for services with (GET /v1/areas/latex/access, the deprecated GET /v1/areas/latex/projects), by name — today overleaf-sync, the Overleaf side of the area LaTeX. Never logged.
	ServiceReadTokens map[string]string `json:"-"`
	// AIaaS is where the AI service (aiaas-management-api) is and the token of the tree there; no URL = the provider is off.
	AIaaS AIaaSConfig `json:"aiaas"`
	// RGW is the object storage (Ceph RGW): the admin access for quotas and measurement, and the public S3 endpoint shown to people.
	RGW RGWConfig `json:"rgw"`
	// Twins is the robot twin per person and the OpenStack credentials made from it (package credentials); off by default.
	Twins                 TwinsConfig `json:"twins"`
	ServiceTimeoutSeconds int         `json:"service_timeout_seconds"`
	// MaxAuthorizedUsers caps the members of a project of OpenStack (osclient.Rules): each entry costs the reconciler Keystone work on every run (a group plus an account per member), so the ceiling bounds what a single request can trigger. A course or department belongs in as ONE group token, not as N entries.
	MaxAuthorizedUsers int `json:"max_authorized_users"`
	// MaxAuthorizedUsersOther caps the members of a project of the AI service (aiaas.Rules) and of one no provider concerns yet (the tree's own ceiling): no Keystone work, so it may be far higher.
	MaxAuthorizedUsersOther int `json:"max_authorized_users_other"`
	// MaxProjectsPerOwner caps the live projects one person may request under one budget (tree.Service.SetMaxProjectsPerOwner); 0 or less is no cap.
	MaxProjectsPerOwner int `json:"max_projects_per_owner"`
	// ChargeOSInUse bills a project the LARGER of its declared limit and what
	// OpenStack reports it actually consumes, in both the auto-approve check
	// and the budget rollup. Default on: with it off, shrinking a limit after
	// filling the project frees budget on paper while the servers keep running
	// (see tree.chargedQuota). The switch exists to turn the stricter
	// accounting off if a reconciler bug ever reports inflated usage — that
	// would otherwise lock budgets that are genuinely within their limits, and
	// waiting for a release to undo it is the worse failure mode.
	ChargeOSInUse bool `json:"charge_os_in_use"`
	// ChargeReleased keeps a released project booked against its budget until
	// OpenStack has actually deleted it. Default on: releasing only tags the
	// project for deletion, so the servers keep running and the capacity stays
	// occupied — freeing the budget at that moment lets the same hardware be
	// booked twice. See tree.Accounting.ChargeReleased.
	//
	// Turning it off restores the pre-2026-08 behaviour, which is a deliberate
	// trade: budgets free up immediately, at the price of over-booking for as
	// long as the deletion takes.
	ChargeReleased bool `json:"charge_released"`
	// ChargeArchived keeps the storage an archived project still holds booked
	// against its budget. See tree.Accounting.ChargeArchived.
	ChargeArchived bool `json:"charge_archived"`
	// UsagePrices are public-cloud list prices in euro that the root admins'
	// usage evaluation puts on what was used. Unset, it shows no value.
	UsagePrices *usage.Prices `json:"usage_prices,omitempty"`
	// Notify is where events go (the notification service, pdns-bwcloud/notifications); no URL = none are sent, and expired allocations are only marked, never cut.
	Notify NotifyConfig `json:"notify"`
	// LLMProjectWebhook tells the LLM service that a project with resources of the area llm changed (package webhook).
	LLMProjectWebhook LLMProjectWebhookConfig `json:"llm_project_webhook"`
	// Expiry is how the ends of projects are followed up (tree.Expiry).
	Expiry ExpiryConfig `json:"expiry"`
	// Estimate is the resource estimator (package estimate): its profiles and the model that reads descriptions.
	Estimate EstimateConfig `json:"estimate"`
	// Assistant is the portal assistant (package assistant): the model it asks and its limits.
	Assistant AssistantConfig `json:"assistant"`
	// FeatureGates (FEATURE_GATES, JSON) show a new feature of the portal to a small group first (package features); unset, every feature is open to everyone.
	FeatureGates features.Gates `json:"feature_gates,omitempty"`
	// MigrateDryRun (MIGRATE_DRY_RUN) runs the migration to allocation leaves on the database without committing, prints its report and exits — for a trial run against a copy of a database.
	MigrateDryRun bool `json:"migrate_dry_run"`
}

// EstimateConfig is the resource estimator: ESTIMATE_PROFILES_FILE replaces the built-in profiles (internal/estimate/profiles.json) with a file of the same form; ESTIMATE_LLM_URL (an OpenAI-compatible base URL, e.g. the platform's LiteLLM …/v1), ESTIMATE_LLM_API_KEY and ESTIMATE_LLM_MODEL (default chat-large) are the model that reads free-text descriptions — without URL and key the description is off and the rest of the estimator works.
type EstimateConfig struct {
	ProfilesFile      string `json:"profiles_file"`
	LLMURL            string `json:"llm_url"`
	LLMAPIKey         string `json:"llm_api_key"`
	LLMModel          string `json:"llm_model"`
	LLMTimeoutSeconds int    `json:"llm_timeout_seconds"`
}

// AssistantConfig is the portal assistant (POST /v1/assistant/ask, stage 1: read only): ASSISTANT_LLM_URL (an OpenAI-compatible base URL, the platform's LiteLLM …/v1), ASSISTANT_LLM_API_KEY and ASSISTANT_LLM_MODEL (default assistant: the platform's alias for the assistant, members from GPU sites incl. partner sites and the Strata Macs as overflow, never the ordinary Ollama Macs of the fleet; decided 25.11.2026) — without URL and key the assistant is off. ASSISTANT_LLM_TIMEOUT_SECONDS bounds one call of the model, ASSISTANT_TIMEOUT_SECONDS a whole question; ASSISTANT_MAX_STEPS, ASSISTANT_MAX_TOOL_CALLS and ASSISTANT_MAX_TOKENS bound the loop (0 = the defaults of assistant.DefaultLimits); ASSISTANT_QUESTIONS_PER_HOUR per person and ASSISTANT_CONCURRENT at once over everyone bound the load on the GPUs (per replica).
type AssistantConfig struct {
	LLMURL            string `json:"llm_url"`
	LLMAPIKey         string `json:"llm_api_key"`
	LLMModel          string `json:"llm_model"`
	LLMTimeoutSeconds int    `json:"llm_timeout_seconds"`
	TimeoutSeconds    int    `json:"timeout_seconds"`
	MaxSteps          int    `json:"max_steps"`
	MaxToolCalls      int    `json:"max_tool_calls"`
	MaxTokens         int    `json:"max_tokens"`
	QuestionsPerHour  int    `json:"questions_per_hour"`
	Concurrent        int    `json:"concurrent"`
}

// NotifyConfig is the notification service: NOTIFY_URL (its base URL) and NOTIFY_TOKEN (the bearer token of this service there).
type NotifyConfig struct {
	URL   string `json:"url"`
	Token string `json:"-"`
}

// LLMProjectWebhookConfig: LLM_PROJECT_WEBHOOK_URLS (comma-separated, each called as it is) and LLM_PROJECT_WEBHOOK_SECRET (sent as bearer token). No URL: nothing is called; a URL without a secret stops startup.
type LLMProjectWebhookConfig struct {
	URLs   []string `json:"urls"`
	Secret string   `json:"-"`
}

// ExpiryConfig: EXPIRY_ENDING_NOTICE_DAYS (14) before a project's end its people are told, EXPIRY_INTERVAL_MINUTES (60) between sweeps, PORTAL_URL for links in notifications.
type ExpiryConfig struct {
	EndingNoticeDays int    `json:"ending_notice_days"`
	IntervalMinutes  int    `json:"interval_minutes"`
	PortalURL        string `json:"portal_url"`
}

// loadAppConfiguration loads configuration from an optional .env file and environment variables.
// Priority order (low to high): environment variables < .env (godotenv.Overload, see below).
func loadAppConfiguration() (AppConfiguration, error) {
	// Load .env if present. Overload (not Load) is used so .env values take precedence over
	// any OS-level environment variables with the same name. This prevents the shell's
	// OpenStack credentials (e.g. OS_AUTH_URL sourced from openrc) from silently shadowing
	// the values configured for this application instance.
	if _, err := os.Stat(".env"); err == nil {
		if err := godotenv.Overload(".env"); err != nil {
			return AppConfiguration{}, fmt.Errorf("failed to load .env configuration: %w", err)
		}
	}

	// Generate the application configuration struct from environment variables.
	// Loaded before the struct so a bad catalogue stops the process here, with a
	// message naming the offending resource, rather than surfacing later as a
	// resource that exists in the portal and governs nothing.
	resourceCatalogue, err := loadResourceCatalogue()
	if err != nil {
		return AppConfiguration{}, err
	}
	providerResources, err := loadProviderResources(osclient.CoreResources(resourceCatalogue))
	if err != nil {
		return AppConfiguration{}, err
	}
	serviceReadTokens, err := loadServiceReadTokens()
	if err != nil {
		return AppConfiguration{}, err
	}

	rgwConfig, err := loadRGWConfig()
	if err != nil {
		return AppConfiguration{}, err
	}

	twinsConfig, err := loadTwinsConfig()
	if err != nil {
		return AppConfiguration{}, err
	}

	cfg := AppConfiguration{
		RGW:   rgwConfig,
		Twins: twinsConfig,
		Storage: StorageConfiguration{
			Type:             strings.ToLower(strings.TrimSpace(envconf.String("DB_TYPE", "memory"))),
			ConnectionString: envconf.String("DB_CONNECTION_STRING", "host=localhost user=postgres password=postgres dbname=openstack_management_api port=5432 sslmode=disable TimeZone=UTC"),
			AddMockData:      envconf.Bool("DB_ADD_MOCK_DATA", false),
		},
		Openstack: osclient.Config{
			AuthURL:                     envconf.String("OPENSTACK_AUTH_URL", envconf.String("OS_AUTH_URL", "")),
			ApplicationCredentialID:     envconf.String("OPENSTACK_APPLICATION_CREDENTIAL_ID", envconf.String("OS_APPLICATION_CREDENTIAL_ID", "")),
			ApplicationCredentialSecret: envconf.String("OPENSTACK_APPLICATION_CREDENTIAL_SECRET", envconf.String("OS_APPLICATION_CREDENTIAL_SECRET", "")),
			Username:                    envconf.String("OPENSTACK_USERNAME", envconf.String("OS_USERNAME", "")),
			Password:                    envconf.String("OPENSTACK_PASSWORD", envconf.String("OS_PASSWORD", "")),
			UserDomainName:              envconf.String("OPENSTACK_USER_DOMAIN_NAME", envconf.String("OS_USER_DOMAIN_NAME", "Default")),
			// openrc spells the system scope OS_SYSTEM_SCOPE=all.
			SystemScope:           strings.EqualFold(envconf.String("OPENSTACK_SYSTEM_SCOPE", envconf.String("OS_SYSTEM_SCOPE", "")), "all"),
			DomainName:            envconf.String("OPENSTACK_DOMAIN_NAME", envconf.String("OS_DOMAIN_NAME", "")),
			ProjectName:           envconf.String("OPENSTACK_PROJECT_NAME", envconf.String("OS_PROJECT_NAME", "")),
			ProjectDomainName:     envconf.String("OPENSTACK_PROJECT_DOMAIN_NAME", envconf.String("OS_PROJECT_DOMAIN_NAME", "")),
			ProjectID:             envconf.String("OPENSTACK_PROJECT_ID", envconf.String("OS_PROJECT_ID", "")),
			Region:                envconf.String("OPENSTACK_REGION", envconf.String("OS_REGION_NAME", "microstack")),
			Insecure:              envconf.Bool("OPENSTACK_INSECURE", envconf.Bool("OS_INSECURE", false)),
			FederatedProvisioning: envconf.Bool("OPENSTACK_FEDERATED_PROVISIONING", false),
			FederatedIdPID:        envconf.String("OPENSTACK_FEDERATED_IDP_ID", "keycloak"),
			FederatedProtocolID:   envconf.String("OPENSTACK_FEDERATED_PROTOCOL_ID", "openid"),
			FederatedDomainID:     envconf.String("OPENSTACK_FEDERATED_DOMAIN_ID", "default"),
		},
		WebServer: WebServerConfig{
			DummyAuth:                    envconf.Bool("API_DUMMY_AUTH", false),
			DevAuthUser:                  os.Getenv("API_DEV_AUTH_USER"),
			OIDCIssuerURL:                envconf.String("OIDC_ISSUER_URL", ""),
			OIDCClientID:                 envconf.String("OIDC_CLIENT_ID", ""),
			OIDCJWKSURL:                  envconf.String("OIDC_JWKS_URL", ""),
			GinBindString:                envconf.String("API_BIND", ":8083"),
			MetricsBind:                  metricsBind(),
			CORSAllowedOrigins:           envconf.StringSlice("CORS_ALLOWED_ORIGINS", []string{}),
			LLMAutoProjectIDTokenClients: envconf.StringSlice("LLM_AUTO_PROJECT_ID_TOKEN_CLIENTS", []string{}),
			APITokenTTLHours:             envconf.Int("API_TOKEN_TTL_HOURS", 24),
			APITokenAllowNeverExpires:    envconf.Bool("API_TOKEN_ALLOW_NEVER_EXPIRES", false),
			APITokenMaxTTLHours:          envconf.Int("API_TOKEN_MAX_TTL_HOURS", 365*24),
			OpenstackDashboardURL:        strings.TrimRight(envconf.String("OPENSTACK_DASHBOARD_URL", ""), "/"),
		},

		Reconciler: ReconcilerConfiguration{
			Enabled:                  envconf.Bool("RECONCILER_ENABLED", false),
			IntervalSeconds:          envconf.Int("RECONCILER_INTERVAL_SECONDS", 300),
			GroupPrefix:              envconf.String("RECONCILER_GROUP_PREFIX", "managed-"),
			ScopeParentID:            envconf.String("RECONCILER_SCOPE_PARENT_ID", ""),
			ScopeParentName:          envconf.String("RECONCILER_SCOPE_PARENT_NAME", ""),
			DryRun:                   envconf.Bool("RECONCILER_DRY_RUN", false),
			ManagedProjectTag:        envconf.String("RECONCILER_MANAGED_PROJECT_TAG", "managed"),
			ResourceIDTagPrefix:      envconf.String("RECONCILER_RESOURCE_ID_TAG_PREFIX", "managed-resource-id:"),
			ReleasedArchive:          envconf.Bool("RECONCILER_RELEASED_ARCHIVE", false),
			ReleasedDelete:           envconf.String("RECONCILER_RELEASED_DELETE", "never"),
			ReleasedDeleteGraceDays:  envconf.Int("RECONCILER_RELEASED_DELETE_GRACE_DAYS", 30),
			ArchivedTagPrefix:        envconf.String("RECONCILER_ARCHIVED_TAG_PREFIX", "archived:"),
			PurgeDNSAndObjectStorage: envconf.Bool("RECONCILER_PURGE_DNS_AND_OBJECT_STORAGE", false),
			PurgeSkipStages:          envconf.StringSlice("RECONCILER_PURGE_SKIP_STAGES", nil, strings.ToLower),
			DeleteOrphanedUsers:      envconf.Bool("RECONCILER_DELETE_ORPHANED_USERS", false),
			PendingDeletionTagPrefix: envconf.String("RECONCILER_PENDING_DELETION_TAG_PREFIX", "pending-deletion:"),
			ContactTagPrefix:         envconf.String("RECONCILER_CONTACT_TAG_PREFIX", "contact:"),
			TerminationTagPrefix:     envconf.String("RECONCILER_TERMINATION_TAG_PREFIX", "termination:"),
			StatusTagPrefix:          envconf.String("RECONCILER_STATUS_TAG_PREFIX", "status:"),
			UsageEnabled:             envconf.Bool("RECONCILER_USAGE_ENABLED", true),
			UsageBackfillDays:        envconf.Int("RECONCILER_USAGE_BACKFILL_DAYS", 365),
			UsagePublicNetworks:      envconf.StringSlice("RECONCILER_USAGE_PUBLIC_NETWORKS", nil),
		},
		RoleProvider: RoleProviderConfig{
			Type:     envconf.String("ROLE_PROVIDER", ""),
			URL:      envconf.String("ROLE_PROVIDER_URL", ""),
			APIToken: envconf.String("ROLE_PROVIDER_API_TOKEN", ""),
		},
		DevMode:            envconf.String("API_MODE", "production") == "development",
		RootAdminTokens:    envconf.StringSlice("ROOT_ADMIN_TOKENS", []string{}),
		ProjectDefinitions: resourceCatalogue,
		ProviderResources:  providerResources,
		ServiceReadTokens:  serviceReadTokens,
		AIaaS: AIaaSConfig{
			URL:                  envconf.String("AIAAS_URL", ""),
			Token:                envconf.String("AIAAS_TREE_TOKEN", ""),
			IntervalSeconds:      envconf.Int("AIAAS_INTERVAL_SECONDS", 300),
			ClassIntervalSeconds: envconf.Int("AIAAS_CLASS_INTERVAL_SECONDS", 30),
			DeleteGraceDays:      envconf.Int("AIAAS_DELETE_GRACE_DAYS", 14),
		},
		ServiceTimeoutSeconds:   envconf.Int("SERVICE_TIMEOUT_SECONDS", 30),
		MaxAuthorizedUsers:      envconf.Int("API_MAX_AUTHORIZED_USERS", osclient.DefaultMaxMembers),
		MaxAuthorizedUsersOther: envconf.Int("API_MAX_AUTHORIZED_USERS_OTHER", common.DefaultMaxAuthorizedUsers),
		MaxProjectsPerOwner:     envconf.Int("API_MAX_PROJECTS_PER_OWNER", common.DefaultMaxProjectsPerOwner),
		ChargeOSInUse:           envconf.Bool("API_CHARGE_OS_IN_USE", true),
		ChargeReleased:          envconf.Bool("API_CHARGE_RELEASED", true),
		ChargeArchived:          envconf.Bool("API_CHARGE_ARCHIVED", false),
		Notify: NotifyConfig{
			URL:   envconf.String("NOTIFY_URL", ""),
			Token: envconf.String("NOTIFY_TOKEN", ""),
		},
		LLMProjectWebhook: LLMProjectWebhookConfig{
			URLs:   envconf.StringSlice("LLM_PROJECT_WEBHOOK_URLS", []string{}),
			Secret: envconf.String("LLM_PROJECT_WEBHOOK_SECRET", ""),
		},
		Expiry: ExpiryConfig{
			EndingNoticeDays: envconf.Int("EXPIRY_ENDING_NOTICE_DAYS", 14),
			IntervalMinutes:  envconf.Int("EXPIRY_INTERVAL_MINUTES", 60),
			PortalURL:        envconf.String("PORTAL_URL", ""),
		},
		MigrateDryRun: envconf.Bool("MIGRATE_DRY_RUN", false),
		Estimate: EstimateConfig{
			ProfilesFile:      envconf.String("ESTIMATE_PROFILES_FILE", ""),
			LLMURL:            envconf.String("ESTIMATE_LLM_URL", ""),
			LLMAPIKey:         envconf.String("ESTIMATE_LLM_API_KEY", ""),
			LLMModel:          envconf.String("ESTIMATE_LLM_MODEL", "chat-large"),
			LLMTimeoutSeconds: envconf.Int("ESTIMATE_LLM_TIMEOUT_SECONDS", 60),
		},
		Assistant: AssistantConfig{
			LLMURL:            envconf.String("ASSISTANT_LLM_URL", ""),
			LLMAPIKey:         envconf.String("ASSISTANT_LLM_API_KEY", ""),
			LLMModel:          envconf.String("ASSISTANT_LLM_MODEL", "assistant"),
			LLMTimeoutSeconds: envconf.Int("ASSISTANT_LLM_TIMEOUT_SECONDS", 60),
			TimeoutSeconds:    envconf.Int("ASSISTANT_TIMEOUT_SECONDS", 120),
			MaxSteps:          envconf.Int("ASSISTANT_MAX_STEPS", 0),
			MaxToolCalls:      envconf.Int("ASSISTANT_MAX_TOOL_CALLS", 0),
			MaxTokens:         envconf.Int("ASSISTANT_MAX_TOKENS", 0),
			QuestionsPerHour:  envconf.Int("ASSISTANT_QUESTIONS_PER_HOUR", 30),
			Concurrent:        envconf.Int("ASSISTANT_CONCURRENT", 4),
		},
	}
	// A JSON object rather than three numbers: envconf reads no floats, and the
	// prices belong together.
	if raw := strings.TrimSpace(envconf.String("API_USAGE_PRICES", "")); raw != "" {
		var prices usage.Prices
		if err := json.Unmarshal([]byte(raw), &prices); err != nil {
			return AppConfiguration{}, fmt.Errorf("API_USAGE_PRICES: %w", err)
		}
		cfg.UsagePrices = &prices
	}

	gates, err := features.Parse(envconf.String("FEATURE_GATES", ""))
	if err != nil {
		return AppConfiguration{}, err
	}
	cfg.FeatureGates = gates

	if err := validateConfig(cfg); err != nil {
		return AppConfiguration{}, err
	}

	return cfg, nil
}

// resourceCatalogueEnv holds the catalogue as a JSON array of ManagedProject.
// Empty falls back to the built-in defaults below.
const resourceCatalogueEnv = "RESOURCE_DEFINITIONS"

// loadResourceCatalogue reads the managed resources for this deployment.
//
// It used to be a function called loadProjectDefinitionsOrDefaults that had no
// load path at all — the name promised a fallback to defaults, and defaults were
// the only thing it ever returned. The catalogue is deployment configuration
// now: staging and production carry different GPU flavours and different
// networks, and adding one should be an Ansible run, not a release.
//
// A malformed or invalid catalogue is a startup failure. The alternative — log
// and fall back to the defaults — would replace the operator's catalogue with a
// different one while reporting success, and the difference would only show when
// somebody's resource had quietly stopped existing.
func loadResourceCatalogue() ([]osclient.ManagedResource, error) {
	raw := strings.TrimSpace(envconf.String(resourceCatalogueEnv, ""))
	if raw == "" {
		// Validated too, and not as ceremony: the defaults are edited by hand,
		// and the same mistakes are available there.
		defs := osclient.DefaultCatalogue()
		if err := osclient.ValidateManagedResources(defs); err != nil {
			return nil, fmt.Errorf("built-in resource catalogue is invalid: %w", err)
		}
		return defs, nil
	}

	var defs []osclient.ManagedResource
	if err := json.Unmarshal([]byte(raw), &defs); err != nil {
		return nil, fmt.Errorf("%s is not a valid JSON array of resource definitions: %w", resourceCatalogueEnv, err)
	}
	if err := osclient.ValidateManagedResources(defs); err != nil {
		return nil, fmt.Errorf("%s: %w", resourceCatalogueEnv, err)
	}

	return defs, nil
}

// AIaaSConfig is the AI service as a provider of the tree.
type AIaaSConfig struct {
	URL             string `json:"url"`
	Token           string `json:"token"`
	IntervalSeconds int    `json:"interval_seconds"`
	// ClassIntervalSeconds is how often the GPU classes are asked for: one cheap request that writes only on a change, so an admin's new class shows up in the tree within seconds.
	ClassIntervalSeconds int `json:"class_interval_seconds"`
	// DeleteGraceDays is how long a Lab/AI project's workspaces and their files outlive its end (termination date) or its release before they are deleted — a released project's leaf goes with them, unless OpenStack still carries it out; 0 = never. Meant to equal Reconciler.ReleasedDeleteGraceDays, so a released project goes everywhere on the same day.
	DeleteGraceDays int `json:"delete_grace_days"`
}

// RGWConfig is the object storage (Ceph RGW). The admin access (endpoint and both keys) switches quota and measurement on; PublicEndpoint is the S3 URL people use and is independent of it.
type RGWConfig struct {
	AdminEndpoint  string `json:"admin_endpoint"`
	AccessKey      string `json:"-"`
	SecretKey      string `json:"-"`
	Region         string `json:"region"`
	PublicEndpoint string `json:"public_endpoint"`
	// ImplicitTenants says that the RGW runs with rgw_keystone_implicit_tenants=true (RGW_IMPLICIT_TENANTS): a project's user is <id>$<id>, one of before the switch that owns buckets keeps the bare ID. Never with the setting s3, which drops the users of before.
	ImplicitTenants bool `json:"implicit_tenants"`
}

// AdminEnabled is whether the admin client is built: endpoint and both keys are set.
func (c RGWConfig) AdminEnabled() bool {
	return c.AdminEndpoint != "" && c.AccessKey != "" && c.SecretKey != ""
}

// TwinsConfig is the robot twin per person (OPENSTACK_TWINS_ENABLED): the reconciler keeps a twin <email>:robot with the person's member and reader roles on the managed projects, and the API issues OpenStack credentials (application credentials) of it. Off: no twins, no routes, nothing in /v1/config.
type TwinsConfig struct {
	Enabled bool `json:"enabled"`
	// PasswordKey (OPENSTACK_TWIN_PASSWORD_KEY, at least 32 bytes) derives the twins' passwords (osclient.TwinPassword); it is never logged and never in /v1/config. Changing it makes the twins' sessions fail once, and the next credential request resets the password.
	PasswordKey []byte `json:"-"`
	// CredentialMaxTTLHours (OPENSTACK_CREDENTIAL_MAX_TTL_HOURS) is the longest lifetime of a credential and makes one required; 0 allows ones that never expire.
	CredentialMaxTTLHours int `json:"credential_max_ttl_hours"`
}

// twinPasswordKeyMinBytes is the shortest OPENSTACK_TWIN_PASSWORD_KEY.
const twinPasswordKeyMinBytes = 32

// loadTwinsConfig reads OPENSTACK_TWINS_ENABLED (default false), OPENSTACK_TWIN_PASSWORD_KEY and OPENSTACK_CREDENTIAL_MAX_TTL_HOURS (default 0). Switched on without a key of at least 32 bytes, or with a negative lifetime, is a startup error: a weak key would make every twin's password guessable. Switched off, the other two are not looked at.
func loadTwinsConfig() (TwinsConfig, error) {
	if !envconf.Bool("OPENSTACK_TWINS_ENABLED", false) {
		return TwinsConfig{}, nil
	}
	c := TwinsConfig{
		Enabled:               true,
		PasswordKey:           []byte(envconf.String("OPENSTACK_TWIN_PASSWORD_KEY", "")),
		CredentialMaxTTLHours: envconf.Int("OPENSTACK_CREDENTIAL_MAX_TTL_HOURS", 0),
	}
	if len(c.PasswordKey) < twinPasswordKeyMinBytes {
		return TwinsConfig{}, fmt.Errorf("OPENSTACK_TWINS_ENABLED needs OPENSTACK_TWIN_PASSWORD_KEY of at least %d bytes", twinPasswordKeyMinBytes)
	}
	if c.CredentialMaxTTLHours < 0 {
		return TwinsConfig{}, fmt.Errorf("OPENSTACK_CREDENTIAL_MAX_TTL_HOURS must not be negative")
	}
	return c, nil
}

// loadRGWConfig reads RGW_ADMIN_ENDPOINT, RGW_ADMIN_ACCESS_KEY, RGW_ADMIN_SECRET_KEY, RGW_REGION (default DHBW-MA), RGW_IMPLICIT_TENANTS (default false) and S3_PUBLIC_ENDPOINT. All three admin settings or none: a half-set admin access is a startup error, since it would otherwise silently leave the quota unenforced.
func loadRGWConfig() (RGWConfig, error) {
	c := RGWConfig{
		AdminEndpoint:   strings.TrimRight(envconf.String("RGW_ADMIN_ENDPOINT", ""), "/"),
		AccessKey:       envconf.String("RGW_ADMIN_ACCESS_KEY", ""),
		SecretKey:       envconf.String("RGW_ADMIN_SECRET_KEY", ""),
		Region:          envconf.String("RGW_REGION", "DHBW-MA"),
		PublicEndpoint:  strings.TrimRight(envconf.String("S3_PUBLIC_ENDPOINT", ""), "/"),
		ImplicitTenants: envconf.Bool("RGW_IMPLICIT_TENANTS", false),
	}
	set := 0
	for _, v := range []string{c.AdminEndpoint, c.AccessKey, c.SecretKey} {
		if v != "" {
			set++
		}
	}
	if set != 0 && set != 3 {
		return RGWConfig{}, fmt.Errorf("RGW_ADMIN_ENDPOINT, RGW_ADMIN_ACCESS_KEY and RGW_ADMIN_SECRET_KEY must be set all together or not at all")
	}
	return c, nil
}

// providerResourcesEnv holds the resources of the providers besides OpenStack
// as a JSON object from provider name to an array of resources, e.g.
// {"aiaas": [{"id": "ws-vcpu-hours", "name": "Workspace CPU", "kind": "window", "window": "30d", "area": "workspaces"}]}; every resource names its area.
const providerResourcesEnv = "PROVIDER_RESOURCES"

// loadProviderResources reads them and checks them together with OpenStack's,
// because ids must be unique across all providers: a project's limit is one
// map. Only quantities and windows: availabilities of another provider are
// added at runtime, like OpenStack's, once that provider can be asked for them.
func loadProviderResources(openstack []common.Resource) ([]common.Resource, error) {
	raw := strings.TrimSpace(envconf.String(providerResourcesEnv, ""))
	if raw == "" {
		return nil, nil
	}
	var byProvider map[string][]common.Resource
	if err := json.Unmarshal([]byte(raw), &byProvider); err != nil {
		return nil, fmt.Errorf("%s is not a JSON object of provider name to resources: %w", providerResourcesEnv, err)
	}
	var out []common.Resource
	for _, provider := range slices.Sorted(maps.Keys(byProvider)) {
		if provider == "" || provider == osclient.Provider {
			return nil, fmt.Errorf("%s: provider %q — OpenStack's resources are in %s", providerResourcesEnv, provider, resourceCatalogueEnv)
		}
		// Availabilities are allowed here too: for another provider they are a switch the provider interprets (the AI service: which extra models a project gets), not an object in OpenStack, so they come from this list rather than from the portal's catalogue.
		for _, r := range byProvider[provider] {
			r.Provider = provider
			if !slices.Contains(common.Areas, r.Area) {
				return nil, fmt.Errorf("%s: resource %q of %s has no area (%s)", providerResourcesEnv, r.ID, provider, strings.Join(common.Areas, ", "))
			}
			out = append(out, r)
		}
	}
	out = aiaas.WithAccounting(out)
	if err := common.ValidateResources(slices.Concat(openstack, out)); err != nil {
		return nil, fmt.Errorf("%s: %w", providerResourcesEnv, err)
	}
	// Consumption only where the provider measures it: a limit on consumption that nobody reports would never be reached, and the budget would bound nothing.
	for _, r := range out {
		if r.IsConsumption() && !aiaas.Measures(r) {
			return nil, fmt.Errorf("%s: resource %q of %s: accounting %q needs a window whose consumption the provider measures", providerResourcesEnv, r.ID, r.Provider, common.AccountingConsumption)
		}
	}
	return out, nil
}

// serviceReadTokensEnv holds the service read tokens, "name=secret" separated by commas.
const serviceReadTokensEnv = "SERVICE_READ_TOKENS"

// minServiceTokenLength refuses a secret short enough to guess.
const minServiceTokenLength = 32

// loadServiceReadTokens reads SERVICE_READ_TOKENS. A malformed entry, a short secret or a name or secret given twice stops the start rather than leaving a service locked out or two services indistinguishable.
func loadServiceReadTokens() (map[string]string, error) {
	out := map[string]string{}
	secrets := map[string]bool{}
	for _, part := range strings.Split(envconf.String(serviceReadTokensEnv, ""), ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		name, secret, ok := strings.Cut(part, "=")
		name, secret = strings.TrimSpace(name), strings.TrimSpace(secret)
		if !ok || name == "" || secret == "" {
			return nil, fmt.Errorf("%s: an entry is not name=secret", serviceReadTokensEnv)
		}
		if len(secret) < minServiceTokenLength {
			return nil, fmt.Errorf("%s: the secret of %q is shorter than %d characters", serviceReadTokensEnv, name, minServiceTokenLength)
		}
		if _, dup := out[name]; dup || secrets[secret] {
			return nil, fmt.Errorf("%s: %q or its secret is given twice", serviceReadTokensEnv, name)
		}
		out[name], secrets[secret] = secret, true
	}
	return out, nil
}

// startupConfig is the configuration as the startup log shows it: an allowlist. Only the fields named here go out, so a secret added to AppConfiguration later stays out of the log until somebody deliberately adds it here. Secrets appear as whether they are set (redact.Secret: "set" or ""), never with any part of their value; the database as user@host:port/db (dsnSummary), without the password; lists of tokens (root admins, feature gates, service read tokens) and catalogues as counts or names only, since tokens name people. Logs end up in Loki, readable far beyond the people who may know a secret.
func startupConfig(c AppConfiguration) map[string]any {
	gates := slices.Sorted(maps.Keys(c.FeatureGates))
	services := slices.Sorted(maps.Keys(c.ServiceReadTokens))
	providerResources := make([]string, 0, len(c.ProviderResources))
	for _, r := range c.ProviderResources {
		providerResources = append(providerResources, r.ID)
	}
	return map[string]any{
		"dev_mode":        c.DevMode,
		"migrate_dry_run": c.MigrateDryRun,
		"storage": map[string]any{
			"type":          c.Storage.Type,
			"database":      dsnSummary(c.Storage.ConnectionString),
			"add_mock_data": c.Storage.AddMockData,
		},
		"openstack": map[string]any{
			"auth_url":                      c.Openstack.AuthURL,
			"application_credential_id":     c.Openstack.ApplicationCredentialID,
			"application_credential_secret": redact.Secret(c.Openstack.ApplicationCredentialSecret),
			"username":                      c.Openstack.Username,
			"password":                      redact.Secret(c.Openstack.Password),
			"user_domain_name":              c.Openstack.UserDomainName,
			"system_scope":                  c.Openstack.SystemScope,
			"domain_name":                   c.Openstack.DomainName,
			"project_name":                  c.Openstack.ProjectName,
			"project_domain_name":           c.Openstack.ProjectDomainName,
			"project_id":                    c.Openstack.ProjectID,
			"region":                        c.Openstack.Region,
			"insecure":                      c.Openstack.Insecure,
			"federated_provisioning":        c.Openstack.FederatedProvisioning,
			"federated_idp_id":              c.Openstack.FederatedIdPID,
			"federated_protocol_id":         c.Openstack.FederatedProtocolID,
			"federated_domain_id":           c.Openstack.FederatedDomainID,
		},
		"reconciler": map[string]any{
			"enabled":                      c.Reconciler.Enabled,
			"interval_seconds":             c.Reconciler.IntervalSeconds,
			"dry_run":                      c.Reconciler.DryRun,
			"scope_parent_id":              c.Reconciler.ScopeParentID,
			"scope_parent_name":            c.Reconciler.ScopeParentName,
			"group_prefix":                 c.Reconciler.GroupPrefix,
			"released_archive":             c.Reconciler.ReleasedArchive,
			"released_delete":              c.Reconciler.ReleasedDelete,
			"released_delete_grace_days":   c.Reconciler.ReleasedDeleteGraceDays,
			"purge_dns_and_object_storage": c.Reconciler.PurgeDNSAndObjectStorage,
			"purge_skip_stages":            c.Reconciler.PurgeSkipStages,
			"delete_orphaned_users":        c.Reconciler.DeleteOrphanedUsers,
			"usage_enabled":                c.Reconciler.UsageEnabled,
			"usage_backfill_days":          c.Reconciler.UsageBackfillDays,
			"usage_public_networks":        c.Reconciler.UsagePublicNetworks,
		},
		"web_server": map[string]any{
			"dummy_auth":                        c.WebServer.DummyAuth,
			"oidc_issuer_url":                   c.WebServer.OIDCIssuerURL,
			"oidc_client_id":                    c.WebServer.OIDCClientID,
			"oidc_jwks_url":                     c.WebServer.OIDCJWKSURL,
			"gin_bind_string":                   c.WebServer.GinBindString,
			"metrics_bind":                      c.WebServer.MetricsBind,
			"cors_allowed_origins":              c.WebServer.CORSAllowedOrigins,
			"llm_auto_project_id_token_clients": c.WebServer.LLMAutoProjectIDTokenClients,
			"api_token_ttl_hours":               c.WebServer.APITokenTTLHours,
			"api_token_allow_never_expires":     c.WebServer.APITokenAllowNeverExpires,
			"api_token_max_ttl_hours":           c.WebServer.APITokenMaxTTLHours,
			"openstack_dashboard_url":           c.WebServer.OpenstackDashboardURL,
		},
		"role_provider": map[string]any{
			"type":      c.RoleProvider.Type,
			"url":       c.RoleProvider.URL,
			"api_token": redact.Secret(c.RoleProvider.APIToken),
		},
		"root_admin_tokens":    len(c.RootAdminTokens),
		"service_read_tokens":  services,
		"feature_gates":        gates,
		"resource_definitions": len(c.ProjectDefinitions),
		"provider_resources":   providerResources,
		"aiaas": map[string]any{
			"url":                    c.AIaaS.URL,
			"token":                  redact.Secret(c.AIaaS.Token),
			"interval_seconds":       c.AIaaS.IntervalSeconds,
			"class_interval_seconds": c.AIaaS.ClassIntervalSeconds,
			"delete_grace_days":      c.AIaaS.DeleteGraceDays,
		},
		"rgw": map[string]any{
			"admin_endpoint":  c.RGW.AdminEndpoint,
			"access_key":      redact.Secret(c.RGW.AccessKey),
			"secret_key":      redact.Secret(c.RGW.SecretKey),
			"region":          c.RGW.Region,
			"public_endpoint": c.RGW.PublicEndpoint,
		},
		"twins": map[string]any{
			"enabled":                  c.Twins.Enabled,
			"password_key":             redact.Secret(string(c.Twins.PasswordKey)),
			"credential_max_ttl_hours": c.Twins.CredentialMaxTTLHours,
		},
		"service_timeout_seconds":    c.ServiceTimeoutSeconds,
		"max_authorized_users":       c.MaxAuthorizedUsers,
		"max_authorized_users_other": c.MaxAuthorizedUsersOther,
		"max_projects_per_owner":     c.MaxProjectsPerOwner,
		"charge_os_in_use":           c.ChargeOSInUse,
		"charge_released":            c.ChargeReleased,
		"charge_archived":            c.ChargeArchived,
		"usage_prices":               c.UsagePrices.Valid(),
		"notify": map[string]any{
			"url":   c.Notify.URL,
			"token": redact.Secret(c.Notify.Token),
		},
		"llm_project_webhook": map[string]any{
			"urls":   c.LLMProjectWebhook.URLs,
			"secret": redact.Secret(c.LLMProjectWebhook.Secret),
		},
		"expiry": map[string]any{
			"ending_notice_days": c.Expiry.EndingNoticeDays,
			"interval_minutes":   c.Expiry.IntervalMinutes,
			"portal_url":         c.Expiry.PortalURL,
		},
		"estimate": map[string]any{
			"profiles_file":       c.Estimate.ProfilesFile,
			"llm_url":             c.Estimate.LLMURL,
			"llm_api_key":         redact.Secret(c.Estimate.LLMAPIKey),
			"llm_model":           c.Estimate.LLMModel,
			"llm_timeout_seconds": c.Estimate.LLMTimeoutSeconds,
		},
		"assistant": map[string]any{
			"llm_url":             c.Assistant.LLMURL,
			"llm_api_key":         redact.Secret(c.Assistant.LLMAPIKey),
			"llm_model":           c.Assistant.LLMModel,
			"llm_timeout_seconds": c.Assistant.LLMTimeoutSeconds,
			"timeout_seconds":     c.Assistant.TimeoutSeconds,
			"max_steps":           c.Assistant.MaxSteps,
			"max_tool_calls":      c.Assistant.MaxToolCalls,
			"max_tokens":          c.Assistant.MaxTokens,
			"questions_per_hour":  c.Assistant.QuestionsPerHour,
			"concurrent":          c.Assistant.Concurrent,
		},
	}
}

// dsnSummary is a database connection string as the log may show it: user@host:port/db, nothing else (no password, no other parameter), both in the key-value form ("host=db user=x password=… dbname=y") and the URL form ("postgres://x:…@db:5432/y"). It reads the redacted form (redact.ConnString), so even a parsing mistake here cannot bring the password back. Empty stays empty; what does not parse is "(unparsable)".
func dsnSummary(dsn string) string {
	if strings.TrimSpace(dsn) == "" {
		return ""
	}
	safe := redact.ConnString(dsn)
	var user, host, port, db string
	if strings.Contains(safe, "://") {
		u, err := url.Parse(safe)
		if err != nil {
			return "(unparsable)"
		}
		user, host, port, db = u.User.Username(), u.Hostname(), u.Port(), strings.TrimPrefix(u.Path, "/")
	} else {
		for _, pair := range strings.Fields(safe) {
			k, v, ok := strings.Cut(pair, "=")
			if !ok {
				continue
			}
			v = strings.Trim(v, "'")
			switch strings.ToLower(k) {
			case "user":
				user = v
			case "host":
				host = v
			case "port":
				port = v
			case "dbname":
				db = v
			}
		}
	}
	out := host
	if user != "" {
		out = user + "@" + out
	}
	if port != "" {
		out += ":" + port
	}
	return out + "/" + db
}

// logAppConfig writes the startup line of the configuration: the allowlist of startupConfig, nothing else.
func logAppConfig(appConfig AppConfiguration, log *zap.SugaredLogger) {
	log.Infow("Application configuration", "config", startupConfig(appConfig))
}

func validateConfig(config AppConfiguration) error {
	v := validator.New(validator.WithRequiredStructEnabled())
	if err := v.Struct(config); err != nil {
		if validationErrors, ok := err.(validator.ValidationErrors); ok {
			return fmt.Errorf("configuration validation failed: %s", formatValidationErrors(validationErrors))
		}
		return err
	}
	return nil
}

func formatValidationErrors(errs validator.ValidationErrors) string {
	var message strings.Builder
	for _, e := range errs {
		fmt.Fprintf(&message, "\n - field '%s' failed on '%s' (value: '%v')", e.Namespace(), e.Tag(), e.Value())
	}
	return message.String()
}

// Role provider types (ROLE_PROVIDER).
const (
	roleProviderHTTP = "http"
	roleProviderMock = "mock"
)

// resolveRoleProviderType checks ROLE_PROVIDER: it must be set, to "http" or "mock", and "mock" — built-in demo identities with made-up group memberships, the root admins' among them — only in development. Refusing to start is the point: falling back to the mock, as an unset value once did, would run production on fake authorization data without anybody noticing.
func resolveRoleProviderType(raw string, devMode bool) (string, error) {
	switch t := strings.ToLower(strings.TrimSpace(raw)); t {
	case roleProviderHTTP:
		return t, nil
	case roleProviderMock:
		if !devMode {
			return "", fmt.Errorf("ROLE_PROVIDER=mock is not allowed when API_MODE=production — it grants the demo identities' group memberships")
		}
		return t, nil
	case "":
		return "", fmt.Errorf("ROLE_PROVIDER is not set: use 'http' (role-provider-service), or 'mock' in development")
	default:
		return "", fmt.Errorf("invalid ROLE_PROVIDER %q: must be 'http' or 'mock'", raw)
	}
}

// retirementConfig tells the UI what releasing a project leads to here.
func retirementConfig(config AppConfiguration) webserver.RetirementConfig {
	out := webserver.RetirementConfig{
		ChargeReleased: config.ChargeReleased,
		ChargeArchived: config.ChargeArchived,
		Delete:         reconciler.ReleasedDeleteNever,
	}
	if config.Reconciler.Enabled {
		out.Archive = config.Reconciler.ReleasedArchive
		if config.Reconciler.ReleasedDelete != "" {
			out.Delete = config.Reconciler.ReleasedDelete
		}
		out.DeleteGraceDays = config.Reconciler.ReleasedDeleteGraceDays
	}
	if config.AIaaS.URL != "" {
		out.AIaaSDeleteGraceDays = config.AIaaS.DeleteGraceDays
	}
	return out
}

// metricsBind is METRICS_BIND: ":8084" when unset, and empty (no metrics listener) when set to "off" or "none".
func metricsBind() string {
	v := envconf.String("METRICS_BIND", ":8084")
	if v == "off" || v == "none" {
		return ""
	}
	return v
}
