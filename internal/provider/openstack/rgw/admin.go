// Package rgw is the client of the Ceph RGW admin API: the per-project user quota and the measured usage of the object storage. A project's RGW user is the bare Keystone project ID, or with rgw_keystone_implicit_tenants=true the project ID as tenant and user (<id>$<id>, ProjectUIDs).
package rgw

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
)

// ErrNoSuchUser is the answer for a project whose RGW user does not exist yet: RGW would create it, without a quota, at the first access of the project, so the reconciler creates it first (CreateUser).
var ErrNoSuchUser = errors.New("rgw: no such user")

// errUserExists is RGW's 409 UserAlreadyExists, which CreateUser takes as success.
var errUserExists = errors.New("rgw: user already exists")

// Usage is what a user stores: bytes as RGW accounts them (size_actual) and the number of objects.
type Usage struct {
	Bytes   int64
	Objects int64
}

// Bucket is the usage of one bucket.
type Bucket struct {
	Name    string
	Bytes   int64
	Objects int64
}

// Admin is the part of the RGW admin API the portal uses. maxBytes < 0 of SetUserQuota switches the quota off.
type Admin interface {
	SetUserQuota(ctx context.Context, uid string, maxBytes int64) error
	// CreateUser creates the user uid with displayName and without keys (the project's people use their Keystone EC2 keys); a user that exists already is no error.
	CreateUser(ctx context.Context, uid, displayName string) error
	UserStats(ctx context.Context, uid string) (Usage, error)
	UserBuckets(ctx context.Context, uid string) ([]Bucket, error)
	// DeleteUser deletes the user uid, never its data: RGW refuses a user that owns buckets. A user that does not exist is no error.
	DeleteUser(ctx context.Context, uid string) error
}

// TenantUID is a project's user under rgw_keystone_implicit_tenants=true: the Keystone project ID as tenant and as user, written tenant$user.
func TenantUID(projectID string) string { return projectID + "$" + projectID }

// ProjectUIDs are the users that may be a project's, in the order RGW looks for them at a Keystone login: without tenants only the bare project ID; with rgw_keystone_implicit_tenants=true first the tenant's user (TenantUID), then the one without a tenant, which a project used before the switch keeps (tested on the HA test cluster 18.12.2026, Ceph 20.2.2). Never true with the setting s3: it does not fall back, so the projects of before lose their buckets.
func ProjectUIDs(projectID string, tenants bool) []string {
	if tenants {
		return []string{TenantUID(projectID), projectID}
	}
	return []string{projectID}
}

// emptyPayloadHash is the SHA-256 of an empty body, which every admin call here has: the parameters are in the query.
const emptyPayloadHash = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"

// defaultTimeout bounds a request when the caller passes no client.
const defaultTimeout = 30 * time.Second

// maxResponseBytes bounds what is read of an answer.
const maxResponseBytes = 8 << 20

type client struct {
	endpoint string
	creds    aws.Credentials
	region   string
	http     *http.Client
	signer   *v4.Signer
}

// New is the admin client of the RGW at endpoint (scheme and host, e.g. https://s3.example:6780), signing with the admin user's keys (AWS SigV4, service s3) in region. A nil httpClient gets a client with a 30 s timeout.
func New(endpoint, accessKey, secretKey, region string, httpClient *http.Client) Admin {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: defaultTimeout}
	}
	return &client{
		endpoint: strings.TrimRight(endpoint, "/"),
		creds:    aws.Credentials{AccessKeyID: accessKey, SecretAccessKey: secretKey},
		region:   region,
		http:     httpClient,
		signer:   v4.NewSigner(),
	}
}

// do signs and sends one request and returns the body of a 2xx answer; a 404 with NoSuchUser is ErrNoSuchUser, any other status an error carrying the status and the RGW's code but never a key.
func (c *client) do(ctx context.Context, method, path string, query url.Values) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, c.endpoint+path+"?"+query.Encode(), nil)
	if err != nil {
		return nil, fmt.Errorf("rgw: %s %s: %w", method, path, err)
	}
	// S3 (and so RGW) wants the payload hash as a signed header too; without it RGW does not take the request as signed with this key and answers 403 InvalidAccessKeyId.
	req.Header.Set("X-Amz-Content-Sha256", emptyPayloadHash)
	if err := c.signer.SignHTTP(ctx, c.creds, req, emptyPayloadHash, "s3", c.region, time.Now()); err != nil {
		return nil, fmt.Errorf("rgw: sign %s %s: %w", method, path, err)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("rgw: %s %s: %w", method, path, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return nil, fmt.Errorf("rgw: %s %s: reading the answer: %w", method, path, err)
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return body, nil
	}
	var e struct {
		Code string `json:"Code"`
	}
	_ = json.Unmarshal(body, &e)
	if resp.StatusCode == http.StatusNotFound && e.Code == "NoSuchUser" {
		return nil, ErrNoSuchUser
	}
	if resp.StatusCode == http.StatusConflict && e.Code == "UserAlreadyExists" {
		return nil, errUserExists
	}
	return nil, fmt.Errorf("rgw: %s %s: status %d %s", method, path, resp.StatusCode, e.Code)
}

func (c *client) SetUserQuota(ctx context.Context, uid string, maxBytes int64) error {
	q := url.Values{}
	q.Set("quota", "")
	q.Set("uid", uid)
	q.Set("quota-type", "user")
	if maxBytes < 0 {
		q.Set("enabled", "false")
	} else {
		q.Set("max-size", strconv.FormatInt(maxBytes, 10))
		q.Set("enabled", "true")
	}
	_, err := c.do(ctx, http.MethodPut, "/admin/user", q)
	return err
}

// CreateUser is PUT /admin/user without generating a key (caps users=write). RGW takes a Keystone login for an existing user whatever its type (Ceph 20.2: RemoteApplier::load_acct_info looks the user up by the project ID and uses it), so a user created here serves the project as if RGW had created it at the first access, but with its quota from the start.
func (c *client) CreateUser(ctx context.Context, uid, displayName string) error {
	q := url.Values{}
	q.Set("uid", uid)
	q.Set("display-name", displayName)
	q.Set("generate-key", "false")
	_, err := c.do(ctx, http.MethodPut, "/admin/user", q)
	if errors.Is(err, errUserExists) {
		return nil
	}
	return err
}

// DeleteUser is DELETE /admin/user with purge-data=false (caps users=write): a user owning buckets stays (RGW answers 409).
func (c *client) DeleteUser(ctx context.Context, uid string) error {
	_, err := c.do(ctx, http.MethodDelete, "/admin/user", url.Values{"uid": {uid}, "purge-data": {"false"}})
	if errors.Is(err, ErrNoSuchUser) {
		return nil
	}
	return err
}

func (c *client) UserStats(ctx context.Context, uid string) (Usage, error) {
	body, err := c.do(ctx, http.MethodGet, "/admin/user", url.Values{"uid": {uid}, "stats": {"true"}})
	if err != nil {
		return Usage{}, err
	}
	var r struct {
		Stats struct {
			SizeActual int64 `json:"size_actual"`
			NumObjects int64 `json:"num_objects"`
		} `json:"stats"`
	}
	if err := json.Unmarshal(body, &r); err != nil {
		return Usage{}, fmt.Errorf("rgw: user stats: %w", err)
	}
	return Usage{Bytes: r.Stats.SizeActual, Objects: r.Stats.NumObjects}, nil
}

func (c *client) UserBuckets(ctx context.Context, uid string) ([]Bucket, error) {
	body, err := c.do(ctx, http.MethodGet, "/admin/bucket", url.Values{"uid": {uid}, "stats": {"true"}})
	if err != nil {
		return nil, err
	}
	var r []struct {
		Bucket string `json:"bucket"`
		Usage  map[string]struct {
			SizeActual int64 `json:"size_actual"`
			NumObjects int64 `json:"num_objects"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(body, &r); err != nil {
		return nil, fmt.Errorf("rgw: buckets: %w", err)
	}
	out := make([]Bucket, 0, len(r))
	for _, b := range r {
		m := b.Usage["rgw.main"]
		out = append(out, Bucket{Name: b.Bucket, Bytes: m.SizeActual, Objects: m.NumObjects})
	}
	return out, nil
}
