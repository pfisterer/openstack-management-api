package osclient

import (
	"cmp"
	"crypto/tls"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"

	"github.com/gophercloud/gophercloud"
	"github.com/gophercloud/gophercloud/openstack"
	"go.uber.org/zap"
)

// newBlockStorageV3 resolves the volume service under either name it can carry
// in the catalog: gophercloud v1 only looks for the legacy type "volumev3",
// while newer clouds (DevStack since Xena) advertise it as "block-storage" and
// would otherwise fail the whole client with "No suitable endpoint could be
// found in the service catalog".
func newBlockStorageV3(provider *gophercloud.ProviderClient, eo gophercloud.EndpointOpts) (*gophercloud.ServiceClient, error) {
	sc, err := openstack.NewBlockStorageV3(provider, eo)
	if err == nil {
		return sc, nil
	}

	const altType = "block-storage"
	altOpts := eo
	altOpts.ApplyDefaults(altType)
	url, altErr := provider.EndpointLocator(altOpts)
	if altErr != nil {
		return nil, err // report the lookup under the well-known name
	}
	return &gophercloud.ServiceClient{ProviderClient: provider, Endpoint: url, Type: altType}, nil
}

// OpenStackClient is the main OpenStack administrative client
// holding service clients for identity, compute, network, and block storage.
type OpenStackClient struct {
	Identity *gophercloud.ServiceClient
	Compute  *gophercloud.ServiceClient
	Network  *gophercloud.ServiceClient
	Block    *gophercloud.ServiceClient
	Image    *gophercloud.ServiceClient
	logger   *zap.Logger
	log      *zap.SugaredLogger
	region   string

	managedProjectTag   string
	resourceIDTagPrefix string
	// managedGroupPrefix is the name prefix of the Keystone groups this service creates (RECONCILER_GROUP_PREFIX); MirrorTwin copies only those.
	managedGroupPrefix string

	federatedProvisioning bool
	federatedIdPID        string
	federatedProtocolID   string
	federatedDomainID     string

	// Clouds enforcing the modern RBAC defaults split the world in two: Keystone
	// wants the DOMAIN scope for creating projects (which also makes children
	// inherit the domain), while Nova/Neutron/Cinder accept quota and grant
	// calls only from a PROJECT-scoped admin token — the project does not have
	// to be the target, but the scope TYPE must be project. So a domain-scoped
	// client carries the recipe for a second, project-scoped provider here and
	// builds it lazily via EnsureProjectScope once a stable project (the scope
	// parent) exists. Nil for every other auth method: then the primary clients
	// serve everything, as before.
	projectScopeAuth *PasswordAuthOpts
	// passwordAuth is the service user's password login, kept so it can sign
	// in to one particular project (OpenProjectSession). Nil for application
	// credentials, which are bound to their own project.
	passwordAuth  *PasswordAuthOpts
	authURL       string
	insecure      bool
	projectScoped atomic.Pointer[projectScopedServices]
	// scopeMu serialises building the project-scoped provider, so that the reconciler and the first requests that need it sign in once.
	scopeMu sync.Mutex
	// scopeResolver names the project to scope to (the scope parent) when a twin or application-credential call needs the project-scoped identity client before the reconciler has built it. Set once at construction (SetProjectScopeResolver).
	scopeResolver func() (string, error)
}

// projectScopedServices are the service clients backed by the project-scoped
// token. Keystone stays on the primary scope.
type projectScopedServices struct {
	// identity is for reading users across domains: a domain-scoped token
	// lists the users of its own domain only, whatever domain is asked for.
	identity *gophercloud.ServiceClient
	compute  *gophercloud.ServiceClient
	network  *gophercloud.ServiceClient
	block    *gophercloud.ServiceClient
	image    *gophercloud.ServiceClient
}

// computeSvc/networkSvc/blockSvc return the project-scoped client once
// EnsureProjectScope has built it, and the primary one before that (or forever,
// for auth methods that never need the split).
func (c *OpenStackClient) computeSvc() *gophercloud.ServiceClient {
	if s := c.projectScoped.Load(); s != nil {
		return s.compute
	}
	return c.Compute
}

func (c *OpenStackClient) networkSvc() *gophercloud.ServiceClient {
	if s := c.projectScoped.Load(); s != nil {
		return s.network
	}
	return c.Network
}

func (c *OpenStackClient) blockSvc() *gophercloud.ServiceClient {
	if s := c.projectScoped.Load(); s != nil {
		return s.block
	}
	return c.Block
}

// userLookupSvc is the client for finding users by name in another domain — the project-scoped one where there is one, since Keystone narrows a domain-scoped token's user listing to that domain. Before the project-scoped one exists it falls back to the primary client; the twin and application-credential calls use foreignUserSvc instead, which does not.
func (c *OpenStackClient) userLookupSvc() *gophercloud.ServiceClient {
	if s := c.projectScoped.Load(); s != nil && s.identity != nil {
		return s.identity
	}
	return c.Identity
}

// SetProjectScopeResolver sets how foreignUserSvc finds the project to sign in to when it needs the project-scoped identity client before the reconciler has built it: the reconciler's scope parent. Call it before the client is shared.
func (c *OpenStackClient) SetProjectScopeResolver(resolve func() (string, error)) {
	c.scopeResolver = resolve
}

// foreignUserSvc is the identity client for the twin and application-credential calls on users outside the service's own domain: listing and finding them, and their application credentials. Keystone narrows a domain-scoped token's user listing to its domain and refuses it the application credentials of other domains' users (403), so with the domain/project split it is the project-scoped client, built here on first need (once, however many requests ask at the same time) instead of waiting for the reconciler's first pass. If it cannot be built, that is the caller's error: the domain-scoped client would answer with an empty list, which reads as "no account" or "no twin". Without the split the primary client serves, as everywhere.
func (c *OpenStackClient) foreignUserSvc() (*gophercloud.ServiceClient, error) {
	if s := c.projectScoped.Load(); s != nil && s.identity != nil {
		return s.identity, nil
	}
	if c.projectScopeAuth == nil {
		return c.Identity, nil
	}
	c.scopeMu.Lock()
	defer c.scopeMu.Unlock()
	if s := c.projectScoped.Load(); s == nil {
		if c.scopeResolver == nil {
			return nil, errors.New("project-scoped identity client not available: no scope parent to sign in to")
		}
		projectID, err := c.scopeResolver()
		if err != nil {
			return nil, fmt.Errorf("project-scoped identity client: resolve scope parent: %w", err)
		}
		if projectID == "" {
			return nil, errors.New("project-scoped identity client not available: no scope parent configured")
		}
		if err := c.ensureProjectScopeLocked(projectID); err != nil {
			return nil, err
		}
	}
	if s := c.projectScoped.Load(); s != nil && s.identity != nil {
		return s.identity, nil
	}
	return nil, errors.New("project-scoped identity client not available")
}

// imageSvc is the project-scoped image client where there is one — deleting
// another project's image is an admin call like the quota ones, and adding a
// member is the image owner's: Glance hides a shared image from a token that is
// not scoped to its owner (404), and a domain-scoped token is scoped to no
// project at all. An image an availability grants therefore belongs to the
// project the client is scoped to, the scope parent.
func (c *OpenStackClient) imageSvc() *gophercloud.ServiceClient {
	if s := c.projectScoped.Load(); s != nil && s.image != nil {
		return s.image
	}
	return c.Image
}

// EnsureProjectScope authenticates the second, PROJECT-scoped provider (see the
// struct comment) against the given project and swaps the compute/network/block
// clients over to it. A no-op when the client does not need the split or has
// already built it. The project should be one that outlives every managed
// project — the scope parent — because the token re-authenticates against it
// for as long as the process runs.
func (c *OpenStackClient) EnsureProjectScope(projectID string) error {
	c.scopeMu.Lock()
	defer c.scopeMu.Unlock()
	return c.ensureProjectScopeLocked(projectID)
}

// ensureProjectScopeLocked is EnsureProjectScope with scopeMu held.
func (c *OpenStackClient) ensureProjectScopeLocked(projectID string) error {
	if c.projectScopeAuth == nil || c.projectScoped.Load() != nil || projectID == "" {
		return nil
	}
	opts := c.projectScopeAuth
	authOpts := gophercloud.AuthOptions{
		IdentityEndpoint: c.authURL,
		Username:         opts.Username,
		Password:         opts.Password,
		DomainName:       opts.UserDomainName,
		AllowReauth:      true,
		Scope:            &gophercloud.AuthScope{ProjectID: projectID},
	}
	provider, err := openstack.NewClient(c.authURL)
	if err != nil {
		return fmt.Errorf("project-scoped provider: %w", err)
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	if c.insecure {
		transport.TLSClientConfig = &tls.Config{InsecureSkipVerify: true}
	}
	provider.HTTPClient = http.Client{Transport: transport}
	if err := openstack.Authenticate(provider, authOpts); err != nil {
		return fmt.Errorf("project-scoped authentication: %w", err)
	}
	eo := gophercloud.EndpointOpts{Region: c.region, Availability: gophercloud.AvailabilityPublic}
	compute, err := openstack.NewComputeV2(provider, eo)
	if err != nil {
		return fmt.Errorf("project-scoped compute client: %w", err)
	}
	network, err := openstack.NewNetworkV2(provider, eo)
	if err != nil {
		return fmt.Errorf("project-scoped network client: %w", err)
	}
	block, err := newBlockStorageV3(provider, eo)
	if err != nil {
		return fmt.Errorf("project-scoped block storage client: %w", err)
	}
	image, err := openstack.NewImageServiceV2(provider, eo)
	if err != nil {
		return fmt.Errorf("project-scoped image client: %w", err)
	}
	identity, err := openstack.NewIdentityV3(provider, gophercloud.EndpointOpts{})
	if err != nil {
		return fmt.Errorf("project-scoped identity client: %w", err)
	}
	c.projectScoped.Store(&projectScopedServices{identity: identity, compute: compute, network: network, block: block, image: image})
	c.log.Infow("Project-scoped service clients ready", "scope_project_id", projectID)
	return nil
}

// SetTagConfig sets the managed-project tag and resource-ID tag prefix from config.
// Must be called before any project tag operations.
func (c *OpenStackClient) SetTagConfig(managedProjectTag, resourceIDTagPrefix string) {
	c.managedProjectTag = managedProjectTag
	c.resourceIDTagPrefix = resourceIDTagPrefix
}

// ManagedGroupDescription is the description every Keystone group this service creates carries, and what tells it apart from a foreign group of the same name.
const ManagedGroupDescription = "Managed by openstack-management-api"

// SetManagedGroupPrefix sets the name prefix of the Keystone groups this service manages (RECONCILER_GROUP_PREFIX). MirrorTwin copies only groups with this prefix and ManagedGroupDescription to a robot twin; with an empty prefix it copies none.
func (c *OpenStackClient) SetManagedGroupPrefix(prefix string) {
	c.managedGroupPrefix = prefix
}

// SetFederationConfig enables federated pre-provisioning and sets the IdP/protocol that a
// pre-created user is bound to. See FindOrCreateUser for why this matters on ephemeral OIDC
// mappings. When enabled is false, FindOrCreateUser creates plain local accounts.
func (c *OpenStackClient) SetFederationConfig(enabled bool, idpID, protocolID, domainID string) {
	c.federatedProvisioning = enabled
	c.federatedIdPID = idpID
	c.federatedProtocolID = protocolID
	c.federatedDomainID = cmp.Or(domainID, "default")
}

// buildServiceClients resolves every OpenStack service this package talks to.
//
// One place, because there are two ways in — an application credential and a
// service user's password — and both build the same struct. Adding the image
// client to only one of them would have left password auth with a nil Image and
// a panic on the first image grant, which is precisely the path production uses.
func buildServiceClients(provider *gophercloud.ProviderClient, eo gophercloud.EndpointOpts) (*OpenStackClient, error) {
	// Identity takes no endpoint options, which is what the application-credential
	// path did before this was one function. The password path passed the region
	// instead — the two had drifted apart, and unifying them means picking one.
	// This one, because it is the path every current deployment runs on.
	//
	// The difference only shows on a cloud whose catalogue carries more than one
	// identity endpoint; Keystone is not region-scoped, so on ours both resolve
	// the same entry.
	identity, err := openstack.NewIdentityV3(provider, gophercloud.EndpointOpts{})
	if err != nil {
		return nil, fmt.Errorf("create identity client: %w", err)
	}
	compute, err := openstack.NewComputeV2(provider, eo)
	if err != nil {
		return nil, fmt.Errorf("create compute client: %w", err)
	}
	network, err := openstack.NewNetworkV2(provider, eo)
	if err != nil {
		return nil, fmt.Errorf("create network client: %w", err)
	}
	block, err := newBlockStorageV3(provider, eo)
	if err != nil {
		return nil, fmt.Errorf("create block storage client: %w", err)
	}
	// Glance, for image availabilities: granting one is an image MEMBER, which
	// no other service can express.
	image, err := openstack.NewImageServiceV2(provider, eo)
	if err != nil {
		return nil, fmt.Errorf("create image client: %w", err)
	}

	return &OpenStackClient{
		Identity: identity,
		Compute:  compute,
		Network:  network,
		Block:    block,
		Image:    image,
	}, nil
}

// newWithAppCredential creates a new OpenStack admin client using application credentials.
func newWithAppCredential(
	authURL, appCredID, appCredSecret, projectID, region string,
	insecure bool,
	logger *zap.Logger,
	sugaredLogger *zap.SugaredLogger,
) (*OpenStackClient, error) {
	// Application credentials must not include an explicit project scope — the scope is
	// embedded in the credential by Keystone. Setting authOpts.Scope causes a 401 because
	// Keystone treats it as an attempt to override the credential's own project binding.
	authOpts := gophercloud.AuthOptions{
		IdentityEndpoint:            authURL,
		ApplicationCredentialID:     appCredID,
		ApplicationCredentialSecret: appCredSecret,
		AllowReauth:                 true,
	}
	return newOSAdmin(authURL, authOpts, region, insecure, logger, sugaredLogger)
}

// PasswordAuthOpts describes a service user and the scope its token should have.
// Scope precedence: SystemScope > DomainName > project (ProjectID, or ProjectName
// together with ProjectDomainName). Leaving all of them unset yields an unscoped
// token, which cannot call anything — Keystone grants roles per scope.
type PasswordAuthOpts struct {
	Username       string
	Password       string
	UserDomainName string

	SystemScope       bool
	DomainName        string
	ProjectID         string
	ProjectName       string
	ProjectDomainName string
}

// newWithPassword creates a client authenticating a service user with a
// password. Unlike an application credential this can request system or domain
// scope, which is what clouds enforcing the modern RBAC defaults require for
// project creation and cross-project role assignments.
func newWithPassword(
	authURL string,
	opts PasswordAuthOpts,
	region string,
	insecure bool,
	logger *zap.Logger,
	sugaredLogger *zap.SugaredLogger,
) (*OpenStackClient, error) {
	authOpts := gophercloud.AuthOptions{
		IdentityEndpoint: authURL,
		Username:         opts.Username,
		Password:         opts.Password,
		DomainName:       opts.UserDomainName,
		AllowReauth:      true,
	}

	switch {
	case opts.SystemScope:
		authOpts.Scope = &gophercloud.AuthScope{System: true}
	case opts.DomainName != "":
		authOpts.Scope = &gophercloud.AuthScope{DomainName: opts.DomainName}
	case opts.ProjectID != "":
		authOpts.Scope = &gophercloud.AuthScope{ProjectID: opts.ProjectID}
	case opts.ProjectName != "":
		authOpts.Scope = &gophercloud.AuthScope{
			ProjectName: opts.ProjectName,
			DomainName:  cmp.Or(opts.ProjectDomainName, opts.UserDomainName),
		}
	}

	// Note: AuthOptions.DomainName stays set — it identifies the *user's* domain
	// and is required for username auth; the scope above is independent of it.

	client, err := newOSAdmin(authURL, authOpts, region, insecure, logger, sugaredLogger)
	if err != nil {
		return nil, err
	}
	if !opts.SystemScope && opts.DomainName != "" {
		client.projectScopeAuth = &opts
	}
	client.passwordAuth = &opts
	return client, nil
}

// newOSAdmin authenticates with the given options and builds the service clients.
// Shared by every constructor above — only the AuthOptions differ between them.
func newOSAdmin(
	authURL string,
	authOpts gophercloud.AuthOptions,
	region string,
	insecure bool,
	logger *zap.Logger,
	sugaredLogger *zap.SugaredLogger,
) (*OpenStackClient, error) {
	if region == "" {
		region = "microstack"
	}

	logger, sugaredLogger = normalizeLoggers(logger, sugaredLogger)

	sugaredLogger.Debugw("Creating OpenStack client",
		"auth_url", authURL,
		"region", region,
		"insecure", insecure)

	provider, err := newProviderClient(authURL, insecure)
	if err != nil {
		return nil, err
	}
	if insecure {
		sugaredLogger.Warn("TLS certificate verification disabled")
	}

	if err := openstack.Authenticate(provider, authOpts); err != nil {
		return nil, fmt.Errorf("authentication failed: %w", err)
	}

	sugaredLogger.Info("OpenStack authentication successful")

	eo := gophercloud.EndpointOpts{
		Region:       region,
		Availability: gophercloud.AvailabilityPublic,
	}

	client, err := buildServiceClients(provider, eo)
	if err != nil {
		return nil, err
	}
	client.region = region
	client.logger = logger
	client.log = sugaredLogger
	client.authURL = authURL
	client.insecure = insecure
	return client, nil
}

func normalizeLoggers(logger *zap.Logger, sugaredLogger *zap.SugaredLogger) (*zap.Logger, *zap.SugaredLogger) {
	if logger == nil {
		if sugaredLogger != nil {
			logger = sugaredLogger.Desugar()
		} else {
			logger = zap.NewNop()
		}
	}

	if sugaredLogger == nil {
		sugaredLogger = logger.Sugar()
	}

	return logger, sugaredLogger
}
