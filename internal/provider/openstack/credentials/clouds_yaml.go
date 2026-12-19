package credentials

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/goccy/go-yaml"
)

type cloudsAuth struct {
	AuthURL string `yaml:"auth_url"`
	ID      string `yaml:"application_credential_id"`
	Secret  string `yaml:"application_credential_secret"`
}

type cloudEntry struct {
	Auth               cloudsAuth `yaml:"auth"`
	AuthType           string     `yaml:"auth_type"`
	RegionName         string     `yaml:"region_name"`
	Interface          string     `yaml:"interface"`
	IdentityAPIVersion int        `yaml:"identity_api_version"`
}

type cloudsFile struct {
	Clouds yaml.MapSlice `yaml:"clouds"`
}

var nonCloudChars = regexp.MustCompile(`[^a-z0-9]+`)

// CloudName turns a project name into a clouds.yaml key: lower case, runs of other characters become one hyphen. A name already in taken gets -2, -3, ... and the result is entered into taken.
func CloudName(projectName string, taken map[string]bool) string {
	base := strings.Trim(nonCloudChars.ReplaceAllString(strings.ToLower(projectName), "-"), "-")
	if base == "" {
		base = "cloud"
	}
	name := base
	for i := 2; taken[name]; i++ {
		name = base + "-" + strconv.Itoa(i)
	}
	taken[name] = true
	return name
}

// CloudsYAML renders the clouds.yaml for the issued credentials, one entry per credential in the given order. It marshals Go structs, so secrets with special characters are quoted correctly.
func CloudsYAML(authURL, region string, issued []Issued) (string, error) {
	var clouds yaml.MapSlice
	for _, i := range issued {
		clouds = append(clouds, yaml.MapItem{Key: i.CloudName, Value: cloudEntry{
			Auth:               cloudsAuth{AuthURL: authURL, ID: i.Credential.ID, Secret: i.Credential.Secret},
			AuthType:           "v3applicationcredential",
			RegionName:         region,
			Interface:          "public",
			IdentityAPIVersion: 3,
		}})
	}
	out, err := yaml.Marshal(cloudsFile{Clouds: clouds})
	if err != nil {
		return "", fmt.Errorf("render clouds.yaml: %w", err)
	}
	return string(out), nil
}
