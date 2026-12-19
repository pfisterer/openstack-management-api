package webserver

import (
	"cmp"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"github.com/pfisterer/cloud-self-service-golib/apierr"
	"github.com/pfisterer/cloud-self-service-golib/ginweb"
	"github.com/pfisterer/cloud-self-service-golib/msg"
	"github.com/pfisterer/openstack-management-api/internal/core/tree"
	"github.com/pfisterer/openstack-management-api/internal/provider/openstack/catalog"
	osclient "github.com/pfisterer/openstack-management-api/internal/provider/openstack/client"
	"github.com/pfisterer/openstack-management-api/internal/provider/openstack/credentials"
)

// OpenStackCredentialsAPI is what the routes need of the credentials service (credentials.Service): application credentials of the caller's robot twin. Implemented in app.go over the reconciler's OpenStack connection, which answers catalog.ErrUnavailable while it connects.
type OpenStackCredentialsAPI interface {
	Issue(email string, projects []credentials.Project, name string, ttl *time.Duration, ephemeral bool) ([]credentials.Issued, string, error)
	List(email string) ([]osclient.AppCredential, error)
	Delete(email, id string) error
}

// OpenStackCredentialsConfig is the OpenStack credentials as the API offers them. Set only with OPENSTACK_TWINS_ENABLED; without it the routes do not exist (404) and /v1/config does not name them.
type OpenStackCredentialsConfig struct {
	Service OpenStackCredentialsAPI
	// MaxTTLHours is the longest lifetime of a credential in hours; 0 allows credentials that never expire.
	MaxTTLHours int
	// AuthURL and Region are what clouds.yaml names, shown in /v1/config for the portal's hints.
	AuthURL, Region string
}

// OpenStackCredentialsInfo is the OpenStack credentials in /v1/config.
type OpenStackCredentialsInfo struct {
	// MaxTTLHours is the longest lifetime of a credential in hours; 0 means a lifetime is optional and unlimited ones are allowed.
	MaxTTLHours int    `json:"maxTtlHours"`
	AuthURL     string `json:"authUrl"`
	Region      string `json:"region"`
}

// CreateOpenStackCredentialsRequest asks for one credential per project, all with the same name and lifetime.
type CreateOpenStackCredentialsRequest struct {
	// NodeIDs are the projects (1 to 20, no duplicates).
	NodeIDs []string `json:"node_ids"`
	// Name is what the credential is called (1 to 64 characters, no control characters).
	Name string `json:"name"`
	// ExpiresInHours is the lifetime in hours (at least 1); null or missing means it never expires, where the deployment allows that.
	ExpiresInHours *int `json:"expires_in_hours"`
	// Ephemeral marks short-lived credentials of a tool run (OpenTofu): they are not recorded in the project history, neither their creation nor their deletion, and are marked in their Keystone description. Default false.
	Ephemeral bool `json:"ephemeral,omitempty"`
}

// OpenStackCredential is a credential without its secret.
type OpenStackCredential struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	// NodeID and ProjectName are the project it belongs to; empty where the project is not known (any more).
	NodeID            string `json:"node_id"`
	ProjectName       string `json:"project_name"`
	KeystoneProjectID string `json:"keystone_project_id"`
	// ExpiresAt is when it ends (RFC3339), null when it does not.
	ExpiresAt *string `json:"expires_at"`
	// Ephemeral is true for a short-lived credential of a tool run (OpenTofu), which the project history does not record.
	Ephemeral bool `json:"ephemeral"`
}

// OpenStackCredentialListItem is one of the caller's credentials in the list.
type OpenStackCredentialListItem struct {
	OpenStackCredential
	// Roles are the roles the credential carries in its project.
	Roles []string `json:"roles"`
}

// OpenStackCredentialsCreated is the answer to a creation: the credentials and the clouds.yaml with their secrets, shown only here.
type OpenStackCredentialsCreated struct {
	Credentials []OpenStackCredential `json:"credentials"`
	// CloudsYAML is the file for ~/.config/openstack/clouds.yaml, with one entry per project; it holds the secrets.
	CloudsYAML string `json:"clouds_yaml"`
}

const (
	maxOpenStackCredentialProjects = 20
	maxOpenStackCredentialName     = 64
	// maxOpenStackCredentialHours is a hundred years: far beyond anything meant, and short of overflowing a time.Duration.
	maxOpenStackCredentialHours = 100 * 365 * 24
)

// credentialErrors is how the credentials answer: what the service knows apart from the tree's refusals (serviceErrors); anything else is the service's own failure and a 500 without its detail.
var credentialErrors = apierr.Classifier{
	Rules: append([]apierr.Rule{
		apierr.Is(catalog.ErrUnavailable, http.StatusServiceUnavailable, "openstack_unavailable", msg.T("OpenStack ist noch nicht verbunden.", "OpenStack is not connected yet.")),
		apierr.Is(credentials.ErrNoAccount, http.StatusConflict, "no_account", msg.T("Das Konto in OpenStack ist noch nicht eingerichtet. Es entsteht, sobald die Person Mitglied eines Projekts ist.", "The OpenStack account is not set up yet. It is created once the person is a member of a project.")),
		apierr.Is(credentials.ErrTTL, http.StatusBadRequest, "invalid", msg.T("Die Laufzeit ist nicht zulässig.", "The lifetime is not allowed.")),
		apierr.Is(credentials.ErrNotFound, http.StatusNotFound, "not_found", msg.T("Die Zugangsdaten wurden nicht gefunden.", "The credential was not found.")),
	}, serviceErrors.Rules...),
	Fallback: func(err error) *apierr.Error { return errInternal.WithCause(err) },
}

// registerOpenStackCredentialRoutes mounts the routes; without the configuration they do not exist.
func registerOpenStackCredentialRoutes(v1 *gin.RouterGroup, cfg APIConfig) {
	if cfg.OpenStackCredentials == nil {
		return
	}
	v1.POST("/openstack-credentials", createOpenStackCredentials(cfg))
	v1.GET("/openstack-credentials", listOpenStackCredentials(cfg))
	v1.DELETE("/openstack-credentials/:id", deleteOpenStackCredential(cfg))
}

// openStackCredentialsInfo is /v1/config's openstackCredentials; nil when they are not offered.
func (cfg APIConfig) openStackCredentialsInfo() *OpenStackCredentialsInfo {
	if cfg.OpenStackCredentials == nil {
		return nil
	}
	return &OpenStackCredentialsInfo{MaxTTLHours: cfg.OpenStackCredentials.MaxTTLHours, AuthURL: cfg.OpenStackCredentials.AuthURL, Region: cfg.OpenStackCredentials.Region}
}

func expiryOf(c osclient.AppCredential) *string {
	if c.ExpiresAt == nil {
		return nil
	}
	return new(c.ExpiresAt.UTC().Format(time.RFC3339))
}

// validate checks the request and returns the lifetime it asks for (nil: none).
func (r CreateOpenStackCredentialsRequest) validate() (*time.Duration, *msg.Text) {
	bad := func(t msg.Text) (*time.Duration, *msg.Text) { return nil, &t }
	if n := len(r.NodeIDs); n < 1 || n > maxOpenStackCredentialProjects {
		return bad(msg.T("Es müssen 1 bis 20 Projekte angegeben werden.", "Between 1 and 20 projects have to be given."))
	}
	seen := map[string]bool{}
	for _, id := range r.NodeIDs {
		if strings.TrimSpace(id) == "" {
			return bad(msg.T("Eine Projekt-ID ist leer.", "A project ID is empty."))
		}
		if seen[id] {
			return bad(msg.T("Ein Projekt ist mehrfach angegeben.", "A project is given more than once."))
		}
		seen[id] = true
	}
	if strings.TrimSpace(r.Name) == "" || utf8.RuneCountInString(r.Name) > maxOpenStackCredentialName || strings.ContainsFunc(r.Name, unicode.IsControl) {
		return bad(msg.T("Der Name muss 1 bis 64 Zeichen lang sein und darf keine Steuerzeichen enthalten.", "The name must be 1 to 64 characters and contain no control characters."))
	}
	if r.ExpiresInHours == nil {
		return nil, nil
	}
	if h := *r.ExpiresInHours; h < 1 || h > maxOpenStackCredentialHours {
		return bad(msg.T("Die Laufzeit muss mindestens 1 Stunde betragen.", "The lifetime must be at least 1 hour."))
	}
	return new(time.Duration(*r.ExpiresInHours) * time.Hour), nil
}

// createOpenStackCredentials creates application credentials of the caller's twin.
//
//	@Summary		Create OpenStack credentials
//	@Description	Creates one application credential of the caller's robot twin per project, all with the same name and lifetime, and returns them with a clouds.yaml (one entry per project) that holds their secrets. The secrets are shown only here, once; they are neither stored nor logged by this service, and the project's history records the credential's id and name only (not for ephemeral ones). With ephemeral true (short-lived credentials of a tool run such as OpenTofu) the credential is marked in its Keystone description and neither its creation nor its deletion is recorded in the project history. The credential is restricted (not unrestricted) and carries the roles the twin has in the project: member for the owner and members, reader for readers. Who may, per project: its owner and its members with role member or reader, directly or through a group, of an active project that has its OpenStack project; the managers of the paying budget may not. One project the caller may not use refuses the whole request (403) and nothing is created; a credential that cannot be created takes the ones already created back. 409 when a project is not active or not set up in OpenStack, or the person has no OpenStack account yet; 400 for an invalid body or lifetime, also where the deployment limits lifetimes and none is given. Refused (403, code act_as_forbidden) on behalf of another person (X-Act-As); the person's own writing API token may create credentials, a read-only token may not.
//	@Tags			openstack-credentials
//	@Accept			json
//	@Produce		json
//	@Security		Bearer
//	@Param			body	body		CreateOpenStackCredentialsRequest	true	"Projects, name, lifetime"
//	@Success		201		{object}	OpenStackCredentialsCreated			"The new credentials with the clouds.yaml."
//	@Failure		400		{object}	map[string]any						"Invalid body or lifetime."
//	@Failure		401		{object}	map[string]any						"Unauthorized."
//	@Failure		403		{object}	map[string]any						"Forbidden, acting on behalf of someone else, or authenticated with a read-only token."
//	@Failure		404		{object}	map[string]any						"A project was not found."
//	@Failure		409		{object}	map[string]any						"A project is not active or not set up in OpenStack, or the person has no OpenStack account yet."
//	@Failure		503		{object}	map[string]any						"OpenStack not available."
//	@ID				createOpenStackCredentials
//	@Router			/v1/openstack-credentials [post]
func createOpenStackCredentials(cfg APIConfig) gin.HandlerFunc {
	return func(c *gin.Context) {
		var req CreateOpenStackCredentialsRequest
		if !jsonBody[CreateOpenStackCredentialsRequest](msg.Text{})(c, &req) {
			return
		}
		auth, ok := caller(c)
		if !ok {
			return
		}
		// A credential is a long-lived secret that is the person, so it is not handed to an admin acting on their behalf (as createToken and createS3Credential).
		if auth.OnBehalf() {
			ginweb.AbortError(c, apierr.New(http.StatusForbidden, "act_as_forbidden", msg.T("Im Auftrag einer anderen Person lassen sich keine OpenStack-Zugangsdaten erstellen; die Person muss sie selbst erstellen.", "OpenStack credentials cannot be created on behalf of another person; the person has to create them themselves.")))
			return
		}
		ttl, problem := req.validate()
		if problem != nil {
			respondBadRequest(c, *problem)
			return
		}
		if ttl == nil && cfg.OpenStackCredentials.MaxTTLHours > 0 {
			respondBadRequest(c, msg.F("Eine Laufzeit ist erforderlich (höchstens %d Stunden).", "A lifetime is required (at most %d hours).", cfg.OpenStackCredentials.MaxTTLHours))
			return
		}
		// Every project is checked before anything is created, so a project the caller may not use refuses the whole request.
		projects := make([]credentials.Project, 0, len(req.NodeIDs))
		seen := map[string]bool{}
		for _, id := range req.NodeIDs {
			p, err := cfg.Service.OpenStackCredentialScope(id, osclient.Provider, auth.UserEmail, auth.EffectiveTokens)
			if err != nil {
				cfg.respond(c, credentialErrors.Classify(err))
				return
			}
			if seen[p.ID] {
				respondBadRequest(c, msg.T("Ein Projekt ist mehrfach angegeben.", "A project is given more than once."))
				return
			}
			seen[p.ID] = true
			projects = append(projects, credentials.Project{NodeID: p.ID, Name: p.Name, KeystoneProjectID: p.KeystoneProjectID})
		}
		issued, cloudsYAML, err := cfg.OpenStackCredentials.Service.Issue(auth.UserEmail, projects, strings.TrimSpace(req.Name), ttl, req.Ephemeral)
		if err != nil {
			cfg.respond(c, credentialErrors.Classify(err))
			return
		}
		out := OpenStackCredentialsCreated{Credentials: make([]OpenStackCredential, 0, len(issued)), CloudsYAML: cloudsYAML}
		for _, i := range issued {
			cr := i.Credential
			// The credentials exist now; a history that could not be written is logged rather than answered, or the secrets would be lost with credentials nobody knows of.
			if !req.Ephemeral {
				if err := cfg.Service.RecordOpenStackCredential(i.Project.NodeID, tree.EventOpenStackCredentialCreated, cr.ID, cr.Name, uiActor(auth)); err != nil {
					cfg.Log.Warnw("Could not record the OpenStack credential in the project", "node_id", i.Project.NodeID, "credential_id", cr.ID, "error", err)
				}
			}
			out.Credentials = append(out.Credentials, OpenStackCredential{ID: cr.ID, Name: cr.Name, NodeID: i.Project.NodeID, ProjectName: i.Project.Name, KeystoneProjectID: i.Project.KeystoneProjectID, ExpiresAt: expiryOf(cr), Ephemeral: req.Ephemeral})
		}
		c.JSON(http.StatusCreated, out)
	}
}

// openStackCredentialOf is cr with the project it belongs to, as far as the tree knows it.
func (cfg APIConfig) openStackCredentialOf(cr osclient.AppCredential, projects map[string]tree.OpenStackCredentialProject) OpenStackCredential {
	p := projects[cr.ProjectID]
	return OpenStackCredential{ID: cr.ID, Name: cr.Name, NodeID: p.ID, ProjectName: p.Name, KeystoneProjectID: cr.ProjectID, ExpiresAt: expiryOf(cr), Ephemeral: credentials.IsEphemeral(cr.Description)}
}

// projectsOfCredentials names the projects behind Keystone project ids; a tree that cannot say leaves the credentials without a project, which is logged.
func (cfg APIConfig) projectsOfCredentials() map[string]tree.OpenStackCredentialProject {
	projects, err := cfg.Service.OpenStackCredentialProjects(osclient.Provider)
	if err != nil {
		cfg.Log.Warnw("Could not name the projects of OpenStack credentials", "error", err)
		return nil
	}
	return projects
}

// listOpenStackCredentials lists the caller's credentials.
//
//	@Summary		List my OpenStack credentials
//	@Description	The credentials of the caller's robot twin: id, name, the project (node_id and project_name where the project is known, always keystone_project_id), when it ends (null: never) and its roles, never the secret. Empty where the caller has no twin yet.
//	@Tags			openstack-credentials
//	@Produce		json
//	@Security		Bearer
//	@Success		200	{array}		OpenStackCredentialListItem	"The caller's credentials."
//	@Failure		401	{object}	map[string]any				"Unauthorized."
//	@Failure		503	{object}	map[string]any				"OpenStack not available."
//	@ID				listOpenStackCredentials
//	@Router			/v1/openstack-credentials [get]
func listOpenStackCredentials(cfg APIConfig) gin.HandlerFunc {
	return func(c *gin.Context) {
		auth, ok := caller(c)
		if !ok {
			return
		}
		creds, err := cfg.OpenStackCredentials.Service.List(auth.UserEmail)
		if err != nil {
			cfg.respond(c, credentialErrors.Classify(err))
			return
		}
		projects := cfg.projectsOfCredentials()
		out := make([]OpenStackCredentialListItem, 0, len(creds))
		for _, cr := range creds {
			out = append(out, OpenStackCredentialListItem{OpenStackCredential: cfg.openStackCredentialOf(cr, projects), Roles: append([]string{}, cr.Roles...)})
		}
		slices.SortStableFunc(out, func(a, b OpenStackCredentialListItem) int {
			return cmp.Or(cmp.Compare(a.ProjectName, b.ProjectName), cmp.Compare(a.Name, b.Name), cmp.Compare(a.ID, b.ID))
		})
		c.JSON(http.StatusOK, out)
	}
}

// deleteOpenStackCredential deletes one of the caller's credentials.
//
//	@Summary		Delete an OpenStack credential
//	@Description	Deletes one of the caller's own credentials. One of somebody else, or one that does not exist, is not found (404) and nothing is deleted. The project's history records who deleted which credential, except for ephemeral ones (short-lived credentials of a tool run such as OpenTofu). Needs no membership: whoever lost access to the project can still take their credential back. Not with a read-only token.
//	@Tags			openstack-credentials
//	@Security		Bearer
//	@Param			id	path	string	true	"Credential ID"
//	@Success		204	"Deleted."
//	@Failure		401	{object}	map[string]any	"Unauthorized."
//	@Failure		403	{object}	map[string]any	"Authenticated with a read-only token."
//	@Failure		404	{object}	map[string]any	"Not found."
//	@Failure		503	{object}	map[string]any	"OpenStack not available."
//	@ID				deleteOpenStackCredential
//	@Router			/v1/openstack-credentials/{id} [delete]
func deleteOpenStackCredential(cfg APIConfig) gin.HandlerFunc {
	return func(c *gin.Context) {
		auth, ok := caller(c)
		if !ok {
			return
		}
		id := c.Param("id")
		// Only a credential the caller's listing returns, which also gives the project and name for the history.
		creds, err := cfg.OpenStackCredentials.Service.List(auth.UserEmail)
		if err != nil {
			cfg.respond(c, credentialErrors.Classify(err))
			return
		}
		i := slices.IndexFunc(creds, func(cr osclient.AppCredential) bool { return cr.ID == id })
		if i < 0 {
			cfg.respond(c, credentialErrors.Classify(credentials.ErrNotFound))
			return
		}
		if err := cfg.OpenStackCredentials.Service.Delete(auth.UserEmail, id); err != nil {
			cfg.respond(c, credentialErrors.Classify(err))
			return
		}
		if p, ok := cfg.projectsOfCredentials()[creds[i].ProjectID]; ok && !credentials.IsEphemeral(creds[i].Description) {
			if err := cfg.Service.RecordOpenStackCredential(p.ID, tree.EventOpenStackCredentialDeleted, id, creds[i].Name, uiActor(auth)); err != nil {
				cfg.Log.Warnw("Could not record the deleted OpenStack credential in the project", "node_id", p.ID, "credential_id", id, "error", err)
			}
		}
		c.Status(http.StatusNoContent)
	}
}
