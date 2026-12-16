// Package rgw is the client of the Ceph RGW admin API: the per-project user quota and the measured usage of the object storage. A project's RGW user is the bare Keystone project ID.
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

// ErrNoSuchUser is the answer for a project whose RGW user does not exist yet: RGW creates it at the first access of the project, so the caller skips it and tries again in the next run.
var ErrNoSuchUser = errors.New("rgw: no such user")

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
	UserStats(ctx context.Context, uid string) (Usage, error)
	UserBuckets(ctx context.Context, uid string) ([]Bucket, error)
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
