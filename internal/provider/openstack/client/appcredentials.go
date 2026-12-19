package osclient

import (
	"crypto/tls"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/gophercloud/gophercloud"
	"github.com/gophercloud/gophercloud/openstack"
	"github.com/gophercloud/gophercloud/openstack/identity/v3/applicationcredentials"
	"github.com/gophercloud/gophercloud/pagination"
)

// ErrTwinAuth means Keystone refused the twin's password login (401).
var ErrTwinAuth = errors.New("twin authentication failed")

// AppCredential is a Keystone application credential. Secret is filled only in the answer to its creation; Keystone never shows it again. Roles are role names. ExpiresAt is nil for a credential that does not expire.
type AppCredential struct {
	ID, Name, Description, ProjectID, Secret string
	ExpiresAt                                *time.Time
	Roles                                    []string
}

// TwinSession is a twin signed in to one project with its password.
type TwinSession interface {
	// CreateAppCredential creates an application credential for the twin in the session's project. It is never unrestricted and carries the roles of the twin's token; expiresAt nil means it does not expire.
	CreateAppCredential(name, description string, expiresAt *time.Time) (AppCredential, error)
}

// twinSession keeps the authenticated provider and the endpoint options, not only the identity client, so that later features can derive further service clients of the twin's project from it.
type twinSession struct {
	twin     Twin
	provider *gophercloud.ProviderClient
	eo       gophercloud.EndpointOpts
	identity *gophercloud.ServiceClient
}

// providerHTTPTimeout bounds every request made through a provider client built by newProviderClient: the sign-ins (twin sessions, the project-scoped sign-in and the first login) and every service client derived from them, all short control-plane REST calls; so that a hanging Keystone cannot block the caller, in particular not while it holds scopeMu.
const providerHTTPTimeout = 30 * time.Second

// newProviderClient builds a provider client for the auth URL with the transport every sign-in of this service uses, optionally without TLS verification, and with providerHTTPTimeout.
func newProviderClient(authURL string, insecure bool) (*gophercloud.ProviderClient, error) {
	provider, err := openstack.NewClient(authURL)
	if err != nil {
		return nil, err
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	if insecure {
		transport.TLSClientConfig = &tls.Config{InsecureSkipVerify: true}
	}
	provider.HTTPClient = http.Client{Transport: transport, Timeout: providerHTTPTimeout}
	return provider, nil
}

// OpenTwinSession signs the twin in with its name, domain and password, scoped to the project. A refused login (401) is ErrTwinAuth; the password never appears in an error.
func (c *OpenStackClient) OpenTwinSession(twin Twin, password, projectID string) (TwinSession, error) {
	provider, err := newProviderClient(c.authURL, c.insecure)
	if err != nil {
		return nil, err
	}
	err = openstack.Authenticate(provider, gophercloud.AuthOptions{
		IdentityEndpoint: c.authURL,
		Username:         TwinName(twin.Email),
		Password:         password,
		DomainID:         twin.DomainID,
		Scope:            &gophercloud.AuthScope{ProjectID: projectID},
	})
	if err != nil {
		var unauthorized gophercloud.ErrDefault401
		if errors.As(err, &unauthorized) {
			err = ErrTwinAuth
		}
		return nil, fmt.Errorf("sign in %s to project %s: %w", TwinName(twin.Email), projectID, err)
	}
	identity, err := openstack.NewIdentityV3(provider, gophercloud.EndpointOpts{})
	if err != nil {
		return nil, err
	}
	return &twinSession{
		twin:     twin,
		provider: provider,
		eo:       gophercloud.EndpointOpts{Region: c.region, Availability: gophercloud.AvailabilityPublic},
		identity: identity,
	}, nil
}

func (s *twinSession) CreateAppCredential(name, description string, expiresAt *time.Time) (AppCredential, error) {
	if expiresAt != nil {
		// gophercloud writes the time without a zone and Keystone reads it as UTC, so convert first.
		utc := expiresAt.UTC()
		expiresAt = &utc
	}
	created, err := applicationcredentials.Create(s.identity, s.twin.UserID, applicationcredentials.CreateOpts{
		Name:         name,
		Description:  description,
		Unrestricted: false,
		ExpiresAt:    expiresAt,
	}).Extract()
	if err != nil {
		return AppCredential{}, fmt.Errorf("create application credential %q: %w", name, err)
	}
	return appCredentialFrom(*created), nil
}

func appCredentialFrom(a applicationcredentials.ApplicationCredential) AppCredential {
	out := AppCredential{ID: a.ID, Name: a.Name, Description: a.Description, ProjectID: a.ProjectID, Secret: a.Secret}
	if !a.ExpiresAt.IsZero() {
		t := a.ExpiresAt
		out.ExpiresAt = &t
	}
	for _, r := range a.Roles {
		out.Roles = append(out.Roles, r.Name)
	}
	return out
}

// ListAppCredentials lists the application credentials of the user, without secrets. Through foreignUserSvc, the project-scoped identity client: Keystone refuses a domain-scoped admin token the application credentials of a user in another domain, and twins live in their person's.
func (c *OpenStackClient) ListAppCredentials(userID string) ([]AppCredential, error) {
	svc, err := c.foreignUserSvc()
	if err != nil {
		return nil, fmt.Errorf("list application credentials of %s: %w", userID, err)
	}
	var out []AppCredential
	err = applicationcredentials.List(svc, userID, nil).EachPage(func(page pagination.Page) (bool, error) {
		list, err := applicationcredentials.ExtractApplicationCredentials(page)
		if err != nil {
			return false, err
		}
		for _, a := range list {
			a.Secret = ""
			out = append(out, appCredentialFrom(a))
		}
		return true, nil
	})
	if err != nil {
		return nil, fmt.Errorf("list application credentials of %s: %w", userID, err)
	}
	return out, nil
}

// DeleteAppCredential deletes one application credential of the user; IsNotFound recognises one that is gone already. Through the project-scoped identity client, like ListAppCredentials.
func (c *OpenStackClient) DeleteAppCredential(userID, id string) error {
	svc, err := c.foreignUserSvc()
	if err != nil {
		return fmt.Errorf("delete application credential %s of %s: %w", id, userID, err)
	}
	if err := applicationcredentials.Delete(svc, userID, id).ExtractErr(); err != nil {
		return fmt.Errorf("delete application credential %s of %s: %w", id, userID, err)
	}
	return nil
}
