package app

import (
	"errors"
	"strings"
	"sync/atomic"
	"testing"

	"go.uber.org/zap"

	"github.com/pfisterer/openstack-management-api/internal/provider/openstack/catalog"
	osclient "github.com/pfisterer/openstack-management-api/internal/provider/openstack/client"
)

func setTwinsEnv(t *testing.T, enabled, key, ttl string) {
	t.Helper()
	t.Setenv("OPENSTACK_TWINS_ENABLED", enabled)
	t.Setenv("OPENSTACK_TWIN_PASSWORD_KEY", key)
	t.Setenv("OPENSTACK_CREDENTIAL_MAX_TTL_HOURS", ttl)
}

func TestLoadTwinsConfig(t *testing.T) {
	key := strings.Repeat("k", 32)

	setTwinsEnv(t, "", "", "")
	c, err := loadTwinsConfig()
	if err != nil || c.Enabled || len(c.PasswordKey) != 0 || c.CredentialMaxTTLHours != 0 {
		t.Fatalf("off: %+v %v", c, err)
	}

	// Off, the rest is not looked at: a key too short or a lifetime left over does not stop the start.
	setTwinsEnv(t, "false", "short", "-4")
	if c, err = loadTwinsConfig(); err != nil || c.Enabled {
		t.Fatalf("off with leftovers: %+v %v", c, err)
	}

	setTwinsEnv(t, "true", key, "720")
	c, err = loadTwinsConfig()
	if err != nil || !c.Enabled || string(c.PasswordKey) != key || c.CredentialMaxTTLHours != 720 {
		t.Fatalf("on: %+v %v", c, err)
	}

	for name, parts := range map[string][3]string{
		"no key":            {"true", "", ""},
		"short key":         {"true", strings.Repeat("k", 31), ""},
		"negative lifetime": {"true", key, "-1"},
	} {
		setTwinsEnv(t, parts[0], parts[1], parts[2])
		if _, err := loadTwinsConfig(); err == nil || !strings.Contains(err.Error(), "OPENSTACK_") {
			t.Errorf("%s: err %v, want startup error naming OPENSTACK_*", name, err)
		}
	}
}

func TestStartupConfigTwinsHasNoKey(t *testing.T) {
	var c AppConfiguration
	c.Twins = TwinsConfig{Enabled: true, PasswordKey: []byte("twin-key-0123456789-0123456789-abc"), CredentialMaxTTLHours: 24}
	out := startupConfig(c)
	m, ok := out["twins"].(map[string]any)
	if !ok {
		t.Fatalf("no twins entry: %v", out)
	}
	if m["enabled"] != true || m["password_key"] != "set" || m["credential_max_ttl_hours"] != 24 {
		t.Errorf("%v", m)
	}
	var off AppConfiguration
	if got := startupConfig(off)["twins"].(map[string]any)["password_key"]; got != "" {
		t.Errorf("unset key reads %q", got)
	}
}

// The credentials of the API exist only with the switch and the reconciler, whose connection they use; until it is up, they answer that OpenStack is not connected.
func TestOpenStackCredentialsConfig(t *testing.T) {
	var live atomic.Pointer[osclient.OpenStackClient]
	log := zap.NewNop().Sugar()
	var c AppConfiguration
	c.Openstack.AuthURL, c.Openstack.Region = "https://keystone.example/v3", "R1"
	if openStackCredentialsConfig(c, &live, log) != nil {
		t.Error("switch off")
	}
	c.Twins = TwinsConfig{Enabled: true, PasswordKey: []byte(strings.Repeat("k", 32)), CredentialMaxTTLHours: 24}
	if openStackCredentialsConfig(c, &live, log) != nil {
		t.Error("without the reconciler")
	}
	c.Reconciler.Enabled = true
	got := openStackCredentialsConfig(c, &live, log)
	if got == nil || got.AuthURL != "https://keystone.example/v3" || got.Region != "R1" || got.MaxTTLHours != 24 {
		t.Fatalf("%+v", got)
	}
	if _, err := got.Service.List("a@b.c"); !errors.Is(err, catalog.ErrUnavailable) {
		t.Errorf("not connected yet: %v", err)
	}
}
