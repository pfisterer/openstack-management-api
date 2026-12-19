package app

import (
	"strings"
	"testing"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/pfisterer/openstack-management-api/internal/common"
	"github.com/pfisterer/openstack-management-api/internal/features"
)

// ROLE_PROVIDER has no default any more, and the mock is refused in production: running on the demo identities would hand out their group memberships.
func TestResolveRoleProviderType(t *testing.T) {
	cases := []struct {
		raw     string
		devMode bool
		want    string
		wantErr bool
	}{
		{"http", false, "http", false},
		{" HTTP ", false, "http", false},
		{"mock", true, "mock", false},
		{"mock", false, "", true},
		{"", true, "", true},
		{"", false, "", true},
		{"htpp", true, "", true},
	}
	for _, c := range cases {
		got, err := resolveRoleProviderType(c.raw, c.devMode)
		if (err != nil) != c.wantErr || got != c.want {
			t.Errorf("resolveRoleProviderType(%q, dev=%v) = %q, %v", c.raw, c.devMode, got, err)
		}
	}
}

// The startup log of the configuration is an allowlist: no secret, no part of one, and the database only as user@host:port/db. It used to show the first four characters and the length of the database password, later a redacted copy of the whole configuration.
func TestStartupConfigLogHasNoSecret(t *testing.T) {
	secrets := []string{"dbpa55-secret-value", "hunter2-very-secret", "appcred-secret-value", "rp-token-value", "aiaas-token-value", "notify-token-value", "estimate-llm-key-value", "assistant-llm-key-value", "llm-webhook-secret-value", "overleaf-read-token-0123456789abcdef", "twin-key-value-0123456789-0123456789", "root-admin@example.org", "gated-person@example.org"}
	var c AppConfiguration
	c.Storage.Type = "postgres"
	c.Storage.ConnectionString = "host=db.example port=5432 user=osmgt password='dbpa55-secret-value' dbname=osmgt sslmode=require"
	c.Openstack.Password = "hunter2-very-secret"
	c.Openstack.ApplicationCredentialSecret = "appcred-secret-value"
	c.RoleProvider.APIToken = "rp-token-value"
	c.AIaaS.Token = "aiaas-token-value"
	c.Notify.Token = "notify-token-value"
	c.Estimate.LLMAPIKey = "estimate-llm-key-value"
	c.Assistant.LLMAPIKey = "assistant-llm-key-value"
	c.LLMProjectWebhook = LLMProjectWebhookConfig{URLs: []string{"https://llm.example/hooks/project"}, Secret: "llm-webhook-secret-value"}
	c.Twins = TwinsConfig{Enabled: true, PasswordKey: []byte("twin-key-value-0123456789-0123456789")}
	c.ServiceReadTokens = map[string]string{"overleaf-sync": "overleaf-read-token-0123456789abcdef"}
	c.RootAdminTokens = common.TokenList{"user:root-admin@example.org"}
	c.FeatureGates = features.Gates{"latex": common.TokenList{"user:gated-person@example.org"}}

	core, logs := observer.New(zap.InfoLevel)
	logAppConfig(c, zap.New(core).Sugar())
	if logs.Len() != 1 {
		t.Fatalf("%d log lines, want 1", logs.Len())
	}
	var buf strings.Builder
	enc := zapcore.NewJSONEncoder(zap.NewProductionEncoderConfig())
	for _, e := range logs.All() {
		out, err := enc.EncodeEntry(e.Entry, e.Context)
		if err != nil {
			t.Fatal(err)
		}
		buf.WriteString(out.String())
	}
	line := buf.String()
	for _, secret := range secrets {
		if strings.Contains(line, secret) {
			t.Errorf("the startup log contains %q: %s", secret, line)
		}
	}
	for _, s := range []string{"dbpa55", "hunter2", "password='", "password=set"} {
		if strings.Contains(line, s) {
			t.Errorf("the startup log contains %q", s)
		}
	}
	for _, want := range []string{`"database":"osmgt@db.example:5432/osmgt"`, `"password":"set"`, `"api_token":"set"`, `"token":"set"`, `"llm_api_key":"set"`, `"service_read_tokens":["overleaf-sync"]`, `"root_admin_tokens":1`, `"feature_gates":["latex"]`, `"secret":"set"`} {
		if !strings.Contains(line, want) {
			t.Errorf("the startup log lacks %s: %s", want, line)
		}
	}
	if got := startupConfig(AppConfiguration{})["openstack"].(map[string]any)["password"]; got != "" {
		t.Errorf("an unset secret must read as unset, got %q", got)
	}
}

func TestDSNSummary(t *testing.T) {
	cases := map[string]string{
		"host=db user=osmgt password='pa ss word' dbname=osmgt sslmode=require": "osmgt@db/osmgt",
		"host=db PASSWORD = 'pa55 word' port=5433 user=u dbname=d":              "u@db:5433/d",
		"postgres://osmgt:pa55word@db:5432/osmgt?sslmode=require":               "osmgt@db:5432/osmgt",
		"postgres://osmgt@db/osmgt?password=pa55word":                           "osmgt@db/osmgt",
		"": "",
	}
	for dsn, want := range cases {
		if got := dsnSummary(dsn); got != want {
			t.Errorf("dsnSummary(%q) = %q, want %q", dsn, got, want)
		}
		if strings.Contains(dsnSummary(dsn), "pa") && !strings.Contains(want, "pa") {
			t.Errorf("dsnSummary(%q) shows part of the password", dsn)
		}
	}
}
