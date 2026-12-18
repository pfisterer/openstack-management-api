package webserver

import (
	"cmp"
	"context"
	"errors"
	"math"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/pfisterer/cloud-self-service-golib/apierr"
	"github.com/pfisterer/cloud-self-service-golib/ginweb"
	"github.com/pfisterer/cloud-self-service-golib/msg"
	"github.com/pfisterer/openstack-management-api/internal/common"
	"github.com/pfisterer/openstack-management-api/internal/core/model"
	"github.com/pfisterer/openstack-management-api/internal/core/tree"
	"github.com/pfisterer/openstack-management-api/internal/identity"
	osclient "github.com/pfisterer/openstack-management-api/internal/provider/openstack/client"
	"github.com/pfisterer/openstack-management-api/internal/provider/openstack/rgw"
)

// S3KeysAPI is Keystone's side of S3 keys: the Keystone user of a person and their EC2 credentials. Implemented in app.go over the reconciler's OpenStack connection, which answers catalog.ErrUnavailable while it connects.
type S3KeysAPI interface {
	// KeystoneUserID is the Keystone user of the person with this email.
	KeystoneUserID(email string) (string, error)
	ListEC2Credentials(userID, projectID string) ([]osclient.EC2Credential, error)
	CreateEC2Credential(userID, projectID string) (osclient.EC2Credential, error)
	DeleteEC2Credential(userID, access string) error
}

// ObjectStorageConfig is the object storage (Ceph RGW) as the API offers it. Set only when S3_PUBLIC_ENDPOINT is; without it the routes answer 503 and /v1/config does not name it.
type ObjectStorageConfig struct {
	// Endpoint is the public S3 URL, Region the S3 region.
	Endpoint string
	Region   string
	// Admin reads what a project stores; nil without RGW admin access, then nothing is measured and /v1/config reports quotas false.
	Admin rgw.Admin
	// Tenants: the RGW runs with rgw_keystone_implicit_tenants=true, so a project's user is <id>$<id> or, for a project of before the switch, the bare ID (rgw.ProjectUIDs).
	Tenants bool
	// Keys is Keystone's side of the keys; nil (no OpenStack connection configured) answers the key routes with 503.
	Keys S3KeysAPI
}

// ObjectStorageInfo is the object storage in /v1/config.
type ObjectStorageInfo struct {
	Endpoint string `json:"endpoint"`
	Region   string `json:"region"`
	// Quotas says that the object storage is limited and measured per project (the RGW admin access is configured).
	Quotas bool `json:"quotas"`
}

// S3Credential is one of the caller's S3 keys of a project, without its secret.
type S3Credential struct {
	Access string `json:"access"`
	// CreatedAt is when it was created in the portal (RFC3339), null when the project's history does not know it (created elsewhere, or the entry is gone from the capped history).
	CreatedAt *string `json:"created_at"`
}

// S3CredentialCreated is a key just created, with its secret: the only time the secret is shown.
type S3CredentialCreated struct {
	Access    string `json:"access"`
	Secret    string `json:"secret"`
	CreatedAt string `json:"created_at"`
}

// ObjectStorageOverview is a project's object storage.
type ObjectStorageOverview struct {
	Endpoint string `json:"endpoint"`
	Region   string `json:"region"`
	// LimitGB is the project's limit of the catalogue's object storage resources, null when the catalogue has none.
	LimitGB *int `json:"limit_gb"`
	// UsedGB is what the project stores in GB (1024³ bytes, rounded to 0.01), null when not measured.
	UsedGB *float64 `json:"used_gb"`
	// Measured says that UsedGB and Buckets were read from the RGW just now. False without RGW admin access, for a project without a Keystone project or not active, and when the RGW did not answer.
	Measured bool                  `json:"measured"`
	Buckets  []ObjectStorageBucket `json:"buckets"`
}

// ObjectStorageBucket is one bucket of a project.
type ObjectStorageBucket struct {
	Name    string `json:"name"`
	Bytes   int64  `json:"bytes"`
	Objects int64  `json:"objects"`
}

// rgwReadTimeout bounds the reads of the overview from the RGW, so that an RGW that hangs costs the page seconds and not the client's 30.
const rgwReadTimeout = 5 * time.Second

var (
	errObjectStorageOff = apierr.New(http.StatusServiceUnavailable, "object_storage_unavailable", msg.T("Objektspeicher ist hier nicht eingerichtet.", "Object storage is not set up here."))
	errS3KeysOff        = apierr.New(http.StatusServiceUnavailable, "openstack_unavailable", msg.T("OpenStack ist nicht verbunden.", "OpenStack is not connected."))
	errS3KeyNotFound    = apierr.New(http.StatusNotFound, "not_found", msg.T("Der Schlüssel wurde nicht gefunden.", "The key was not found."))
)

// registerObjectStorageRoutes mounts the S3 keys and the object storage overview of a project.
func registerObjectStorageRoutes(nodes *gin.RouterGroup, cfg APIConfig) {
	nodes.GET("/:id/s3-credentials", listS3Credentials(cfg))
	nodes.POST("/:id/s3-credentials", createS3Credential(cfg))
	nodes.DELETE("/:id/s3-credentials/:access", deleteS3Credential(cfg))
	nodes.GET("/:id/object-storage", getObjectStorage(cfg))
}

// objectStorageInfo is /v1/config's objectStorage; nil when it is not configured.
func (cfg APIConfig) objectStorageInfo() *ObjectStorageInfo {
	if cfg.ObjectStorage == nil {
		return nil
	}
	return &ObjectStorageInfo{Endpoint: cfg.ObjectStorage.Endpoint, Region: cfg.ObjectStorage.Region, Quotas: cfg.ObjectStorage.Admin != nil}
}

// s3Scope is what a key route works with: the caller, the project, the caller's Keystone user. Without it the request has been answered and ok is false.
type s3Scope struct {
	auth    identity.AuthContext
	project tree.ObjectStorageProject
	userID  string
}

func (cfg APIConfig) s3Scope(c *gin.Context) (s3Scope, bool) {
	if cfg.ObjectStorage == nil {
		ginweb.AbortError(c, errObjectStorageOff)
		return s3Scope{}, false
	}
	if cfg.ObjectStorage.Keys == nil {
		ginweb.AbortError(c, errS3KeysOff)
		return s3Scope{}, false
	}
	auth, ok := caller(c)
	if !ok {
		return s3Scope{}, false
	}
	project, err := cfg.Service.ObjectStorageScope(c.Param("id"), osclient.Provider, auth.UserEmail, auth.EffectiveTokens)
	if err != nil {
		cfg.respondError(c, err)
		return s3Scope{}, false
	}
	userID, err := cfg.ObjectStorage.Keys.KeystoneUserID(auth.UserEmail)
	if err != nil {
		cfg.respond(c, catalogErrors.Classify(err))
		return s3Scope{}, false
	}
	return s3Scope{auth: auth, project: project, userID: userID}, true
}

// listS3Credentials lists the caller's S3 keys of a project.
//
//	@Summary		List my S3 keys of a project
//	@Description	The caller's own S3 keys (Keystone EC2 credentials) for the project's object storage: the access key and when it was created in the portal, never the secret. For the project's owner and its members with role member, directly or through a group the caller is in, of an active project that has its OpenStack project; a reader (also through a group) or a manager of the paying budget is refused. 409 when the project is not active or not set up in OpenStack yet, 503 when object storage or OpenStack is not available here.
//	@Tags			object-storage
//	@Produce		json
//	@Security		Bearer
//	@Param			id	path		string			true	"Project ID"
//	@Success		200	{array}		S3Credential	"The caller's keys."
//	@Failure		401	{object}	map[string]any	"Unauthorized."
//	@Failure		403	{object}	map[string]any	"Forbidden."
//	@Failure		404	{object}	map[string]any	"Not found."
//	@Failure		409	{object}	map[string]any	"Project not active or not set up in OpenStack."
//	@Failure		503	{object}	map[string]any	"Object storage or OpenStack not available."
//	@ID				listS3Credentials
//	@Router			/v1/nodes/{id}/s3-credentials [get]
func listS3Credentials(cfg APIConfig) gin.HandlerFunc {
	return func(c *gin.Context) {
		s, ok := cfg.s3Scope(c)
		if !ok {
			return
		}
		creds, err := cfg.ObjectStorage.Keys.ListEC2Credentials(s.userID, s.project.KeystoneProjectID)
		if err != nil {
			cfg.respond(c, catalogErrors.Classify(err))
			return
		}
		out := make([]S3Credential, 0, len(creds))
		for _, cr := range creds {
			item := S3Credential{Access: cr.Access}
			if at, ok := s.project.KeyCreated[cr.Access]; ok {
				item.CreatedAt = &at
			}
			out = append(out, item)
		}
		// Newest first, those without a time last.
		slices.SortStableFunc(out, func(a, b S3Credential) int {
			switch {
			case a.CreatedAt == nil && b.CreatedAt == nil:
				return cmp.Compare(a.Access, b.Access)
			case a.CreatedAt == nil:
				return 1
			case b.CreatedAt == nil:
				return -1
			}
			return cmp.Or(cmp.Compare(*b.CreatedAt, *a.CreatedAt), cmp.Compare(a.Access, b.Access))
		})
		c.JSON(http.StatusOK, out)
	}
}

// createS3Credential creates an S3 key for the caller in a project.
//
//	@Summary		Create an S3 key
//	@Description	Creates an S3 key (Keystone EC2 credential) of the caller for the project's object storage and returns it with its secret. The secret is shown only here, once; it is neither stored nor logged by this service. The project's history records who created which access key, and the project remembers the key without its secret (access key, Keystone user, email, time), for no answer of the API: no node view shows it. Who may: see listS3Credentials. Refused (403, code act_as_forbidden) on behalf of another person (X-Act-As); the person's own writing API token may create keys, a read-only token may not.
//	@Tags			object-storage
//	@Produce		json
//	@Security		Bearer
//	@Param			id	path		string				true	"Project ID"
//	@Success		201	{object}	S3CredentialCreated	"The new key with its secret."
//	@Failure		401	{object}	map[string]any		"Unauthorized."
//	@Failure		403	{object}	map[string]any		"Forbidden, acting on behalf of someone else, or authenticated with an API token."
//	@Failure		404	{object}	map[string]any		"Not found."
//	@Failure		409	{object}	map[string]any		"Project not active or not set up in OpenStack."
//	@Failure		503	{object}	map[string]any		"Object storage or OpenStack not available."
//	@ID				createS3Credential
//	@Router			/v1/nodes/{id}/s3-credentials [post]
func createS3Credential(cfg APIConfig) gin.HandlerFunc {
	return func(c *gin.Context) {
		if cfg.ObjectStorage == nil {
			ginweb.AbortError(c, errObjectStorageOff)
			return
		}
		auth, ok := caller(c)
		if !ok {
			return
		}
		// An S3 secret is a long-lived credential of the person, so it is not handed to an admin acting on their behalf, who would hold a key that is the person and that the person never made (as createToken). The person's own writing API token may create one, so scripts (and later the Lakehouse) can get keys; read-only tokens are refused for every write already.
		if auth.OnBehalf() {
			ginweb.AbortError(c, apierr.New(http.StatusForbidden, "act_as_forbidden", msg.T("Im Auftrag einer anderen Person lassen sich keine S3-Schlüssel erstellen; die Person muss ihren Schlüssel selbst erstellen.", "S3 keys cannot be created on behalf of another person; the person has to create their key themselves.")))
			return
		}
		s, ok := cfg.s3Scope(c)
		if !ok {
			return
		}
		cr, err := cfg.ObjectStorage.Keys.CreateEC2Credential(s.userID, s.project.KeystoneProjectID)
		if err != nil {
			cfg.respond(c, catalogErrors.Classify(err))
			return
		}
		createdAt := time.Now().UTC().Format(time.RFC3339)
		// The key exists now; a history that could not be written is logged rather than answered, or the secret would be lost with a key nobody knows of. The project remembers the key without its secret, so it can be taken back from someone who may no longer hold it.
		key := model.S3Key{Access: cr.Access, UserID: s.userID, Email: strings.ToLower(strings.TrimSpace(s.auth.UserEmail)), CreatedAt: createdAt}
		if err := cfg.Service.RecordS3Credential(s.project.ID, osclient.Provider, tree.EventS3CredentialCreated, key, uiActor(s.auth)); err != nil {
			cfg.Log.Warnw("Could not record the S3 key in the project", "node_id", s.project.ID, "access", cr.Access, "error", err)
		}
		c.JSON(http.StatusCreated, S3CredentialCreated{Access: cr.Access, Secret: cr.Secret, CreatedAt: createdAt})
	}
}

// deleteS3Credential deletes one of the caller's S3 keys of a project.
//
//	@Summary		Delete an S3 key
//	@Description	Deletes one of the caller's own S3 keys of the project. A key of somebody else or of another project is not found (404) and nothing is deleted. The project's history records who deleted which access key, and the project forgets the key. Who may: see listS3Credentials. Not with a read-only token.
//	@Tags			object-storage
//	@Security		Bearer
//	@Param			id		path	string	true	"Project ID"
//	@Param			access	path	string	true	"Access key"
//	@Success		204		"Deleted."
//	@Failure		401		{object}	map[string]any	"Unauthorized."
//	@Failure		403		{object}	map[string]any	"Forbidden."
//	@Failure		404		{object}	map[string]any	"Not found."
//	@Failure		409		{object}	map[string]any	"Project not active or not set up in OpenStack."
//	@Failure		503		{object}	map[string]any	"Object storage or OpenStack not available."
//	@ID				deleteS3Credential
//	@Router			/v1/nodes/{id}/s3-credentials/{access} [delete]
func deleteS3Credential(cfg APIConfig) gin.HandlerFunc {
	return func(c *gin.Context) {
		s, ok := cfg.s3Scope(c)
		if !ok {
			return
		}
		access := c.Param("access")
		// Only a key the listing of the caller and this project returns: Keystone deletes by user and access key alone, which would reach the caller's keys of other projects too.
		creds, err := cfg.ObjectStorage.Keys.ListEC2Credentials(s.userID, s.project.KeystoneProjectID)
		if err != nil {
			cfg.respond(c, catalogErrors.Classify(err))
			return
		}
		if !slices.ContainsFunc(creds, func(cr osclient.EC2Credential) bool { return cr.Access == access }) {
			ginweb.AbortError(c, errS3KeyNotFound)
			return
		}
		if err := cfg.ObjectStorage.Keys.DeleteEC2Credential(s.userID, access); err != nil {
			cfg.respond(c, catalogErrors.Classify(err))
			return
		}
		if err := cfg.Service.RecordS3Credential(s.project.ID, osclient.Provider, tree.EventS3CredentialDeleted, model.S3Key{Access: access}, uiActor(s.auth)); err != nil {
			cfg.Log.Warnw("Could not record the deleted S3 key in the project", "node_id", s.project.ID, "access", access, "error", err)
		}
		c.Status(http.StatusNoContent)
	}
}

// getObjectStorage reports a project's object storage.
//
//	@Summary		Get a project's object storage
//	@Description	The S3 endpoint and region, the project's limit of object storage in GB (null when the catalogue has no such resource), and — with the RGW admin access configured — what the project stores and its buckets, read just now (measured true). measured is false without the admin access, for a project that is not active or has no OpenStack project, and when the RGW does not answer; the request does not fail for it. For whoever may read the project.
//	@Tags			object-storage
//	@Produce		json
//	@Security		Bearer
//	@Param			id	path		string					true	"Project ID"
//	@Success		200	{object}	ObjectStorageOverview	"The project's object storage."
//	@Failure		400	{object}	map[string]any			"Not a project."
//	@Failure		401	{object}	map[string]any			"Unauthorized."
//	@Failure		403	{object}	map[string]any			"Forbidden."
//	@Failure		404	{object}	map[string]any			"Not found."
//	@Failure		503	{object}	map[string]any			"Object storage not available."
//	@ID				getObjectStorage
//	@Router			/v1/nodes/{id}/object-storage [get]
func getObjectStorage(cfg APIConfig) gin.HandlerFunc {
	return func(c *gin.Context) {
		if cfg.ObjectStorage == nil {
			ginweb.AbortError(c, errObjectStorageOff)
			return
		}
		auth, ok := caller(c)
		if !ok {
			return
		}
		project, err := cfg.Service.ObjectStorageView(c.Param("id"), osclient.Provider, auth.EffectiveTokens)
		if err != nil {
			cfg.respondError(c, err)
			return
		}
		out := ObjectStorageOverview{Endpoint: cfg.ObjectStorage.Endpoint, Region: cfg.ObjectStorage.Region, Buckets: []ObjectStorageBucket{}}
		for _, r := range cfg.resources() {
			if r.Accounts == common.AccountsObjectStorage {
				sum := project.Limit[r.ID]
				if out.LimitGB != nil {
					sum += *out.LimitGB
				}
				out.LimitGB = &sum
			}
		}
		if cfg.ObjectStorage.Admin != nil && project.Active && project.KeystoneProjectID != "" {
			cfg.measureObjectStorage(c.Request.Context(), project.KeystoneProjectID, &out)
		}
		c.JSON(http.StatusOK, out)
	}
}

// measureObjectStorage reads what the RGW user of the Keystone project projectID stores and its buckets into out: the first of rgw.ProjectUIDs the RGW knows, as RGW picks it at a login. A project whose user the RGW does not know yet stores nothing; any other failure leaves out unmeasured and is logged.
func (cfg APIConfig) measureObjectStorage(ctx context.Context, projectID string, out *ObjectStorageOverview) {
	ctx, cancel := context.WithTimeout(ctx, rgwReadTimeout)
	defer cancel()
	var usage rgw.Usage
	var buckets []rgw.Bucket
	var err error
	for _, uid := range rgw.ProjectUIDs(projectID, cfg.ObjectStorage.Tenants) {
		usage, err = cfg.ObjectStorage.Admin.UserStats(ctx, uid)
		if err == nil {
			buckets, err = cfg.ObjectStorage.Admin.UserBuckets(ctx, uid)
		}
		if !errors.Is(err, rgw.ErrNoSuchUser) {
			break
		}
	}
	switch {
	case errors.Is(err, rgw.ErrNoSuchUser):
		usage, buckets = rgw.Usage{}, nil
	case err != nil:
		cfg.Log.Warnw("Could not read the object storage of a project", "os_project_id", projectID, "error", err)
		return
	}
	used := math.Round(float64(usage.Bytes)/float64(1<<30)*100) / 100
	out.UsedGB = &used
	out.Measured = true
	for _, b := range buckets {
		out.Buckets = append(out.Buckets, ObjectStorageBucket{Name: b.Name, Bytes: b.Bytes, Objects: b.Objects})
	}
}
