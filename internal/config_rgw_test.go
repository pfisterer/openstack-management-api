package app

import (
	"errors"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/pfisterer/openstack-management-api/internal/provider/openstack/catalog"
	osclient "github.com/pfisterer/openstack-management-api/internal/provider/openstack/client"
)

func setRGWEnv(t *testing.T, endpoint, access, secret string) {
	t.Helper()
	t.Setenv("RGW_ADMIN_ENDPOINT", endpoint)
	t.Setenv("RGW_ADMIN_ACCESS_KEY", access)
	t.Setenv("RGW_ADMIN_SECRET_KEY", secret)
}

func TestLoadRGWConfig(t *testing.T) {
	t.Setenv("RGW_REGION", "")
	t.Setenv("S3_PUBLIC_ENDPOINT", "")

	setRGWEnv(t, "", "", "")
	c, err := loadRGWConfig()
	if err != nil || c.AdminEnabled() || c.Region != "DHBW-MA" || c.PublicEndpoint != "" {
		t.Fatalf("empty: %+v %v", c, err)
	}

	setRGWEnv(t, "https://rgw.example:6780", "ak", "sk")
	t.Setenv("RGW_REGION", "R1")
	t.Setenv("S3_PUBLIC_ENDPOINT", "https://s3.example")
	c, err = loadRGWConfig()
	if err != nil || !c.AdminEnabled() || c.AdminEndpoint != "https://rgw.example:6780" || c.AccessKey != "ak" || c.SecretKey != "sk" || c.Region != "R1" || c.PublicEndpoint != "https://s3.example" {
		t.Fatalf("complete: %+v %v", c, err)
	}

	for name, parts := range map[string][3]string{
		"endpoint only": {"https://rgw.example", "", ""},
		"no secret":     {"https://rgw.example", "ak", ""},
		"no endpoint":   {"", "ak", "sk"},
		"keys only":     {"", "ak", ""},
	} {
		setRGWEnv(t, parts[0], parts[1], parts[2])
		if _, err := loadRGWConfig(); err == nil || !strings.Contains(err.Error(), "RGW_ADMIN") {
			t.Errorf("%s: err %v, want startup error naming RGW_ADMIN_*", name, err)
		}
	}
}

func TestStartupConfigRGWHasNoSecret(t *testing.T) {
	var c AppConfiguration
	c.RGW = RGWConfig{AdminEndpoint: "https://rgw.example", AccessKey: "rgw-access-key-value", SecretKey: "rgw-secret-key-value", Region: "R1", PublicEndpoint: "https://s3.example"}
	out := startupConfig(c)
	m, ok := out["rgw"].(map[string]any)
	if !ok {
		t.Fatalf("no rgw entry: %v", out)
	}
	if m["admin_endpoint"] != "https://rgw.example" || m["region"] != "R1" || m["public_endpoint"] != "https://s3.example" {
		t.Fatalf("%v", m)
	}
	for _, v := range m {
		if s, ok := v.(string); ok && (strings.Contains(s, "rgw-access-key-value") || strings.Contains(s, "rgw-secret-key-value")) {
			t.Fatalf("secret in %v", m)
		}
	}
}

// The API offers object storage only with the public endpoint, and S3 keys only with the reconciler's OpenStack connection; while it connects, the keys are unavailable.
func TestObjectStorageConfig(t *testing.T) {
	var live atomic.Pointer[osclient.OpenStackClient]
	if got := objectStorageConfig(RGWConfig{Region: "DHBW-MA"}, true, nil, &live); got != nil {
		t.Errorf("without S3_PUBLIC_ENDPOINT: %+v", got)
	}
	got := objectStorageConfig(RGWConfig{PublicEndpoint: "https://s3.example", Region: "DHBW-MA"}, false, nil, &live)
	if got == nil || got.Endpoint != "https://s3.example" || got.Region != "DHBW-MA" || got.Keys != nil || got.Admin != nil {
		t.Errorf("without reconciler: %+v", got)
	}
	got = objectStorageConfig(RGWConfig{PublicEndpoint: "https://s3.example"}, true, nil, &live)
	if got == nil || got.Keys == nil {
		t.Fatalf("with reconciler: %+v", got)
	}
	if _, err := got.Keys.KeystoneUserID("a@b"); !errors.Is(err, catalog.ErrUnavailable) {
		t.Errorf("while connecting: %v", err)
	}
}
