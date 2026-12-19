package credentials

import (
	"testing"

	"github.com/goccy/go-yaml"

	osclient "github.com/pfisterer/openstack-management-api/internal/provider/openstack/client"
)

func TestCloudName(t *testing.T) {
	taken := map[string]bool{}
	if got := CloudName("CAS - Big Data WS26-27", taken); got != "cas-big-data-ws26-27" {
		t.Fatalf("got %q", got)
	}
	if got := CloudName("CAS - Big Data WS26-27", taken); got != "cas-big-data-ws26-27-2" {
		t.Fatalf("got %q", got)
	}
	if got := CloudName("CAS - Big Data WS26-27", taken); got != "cas-big-data-ws26-27-3" {
		t.Fatalf("got %q", got)
	}
}

func TestCloudsYAML(t *testing.T) {
	secret := "s3cr: et #not-a-comment 'q' \"d\""
	issued := []Issued{
		{CloudName: "b", Credential: osclient.AppCredential{ID: "id-b", Secret: secret}},
		{CloudName: "a", Credential: osclient.AppCredential{ID: "id-a", Secret: "x"}},
	}
	out, err := CloudsYAML("https://keystone/v3", "RegionOne", issued)
	if err != nil {
		t.Fatal(err)
	}
	var back struct {
		Clouds yaml.MapSlice `yaml:"clouds"`
	}
	if err := yaml.Unmarshal([]byte(out), &back); err != nil {
		t.Fatalf("invalid yaml: %v\n%s", err, out)
	}
	if len(back.Clouds) != 2 || back.Clouds[0].Key != "b" || back.Clouds[1].Key != "a" {
		t.Fatalf("order not kept: %v", back.Clouds)
	}
	var m map[string]map[string]any
	if err := yaml.Unmarshal([]byte(out), &m); err != nil {
		t.Fatal(err)
	}
	b := m["clouds"]["b"].(map[string]any)
	auth := b["auth"].(map[string]any)
	if auth["auth_url"] != "https://keystone/v3" || auth["application_credential_id"] != "id-b" || auth["application_credential_secret"] != secret {
		t.Fatalf("auth wrong: %v", auth)
	}
	if b["auth_type"] != "v3applicationcredential" || b["region_name"] != "RegionOne" || b["interface"] != "public" || b["identity_api_version"] != uint64(3) {
		t.Fatalf("entry wrong: %v", b)
	}
}
