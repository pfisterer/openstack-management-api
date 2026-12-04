package app

import (
	"strings"
	"testing"
)

func TestLoadServiceReadTokens(t *testing.T) {
	long := strings.Repeat("a", minServiceTokenLength)
	other := strings.Repeat("b", minServiceTokenLength)

	t.Setenv(serviceReadTokensEnv, "")
	if got, err := loadServiceReadTokens(); err != nil || len(got) != 0 {
		t.Fatalf("unset: %v %v, want none", got, err)
	}

	t.Setenv(serviceReadTokensEnv, " overleaf-sync="+long+" , other="+other+",")
	got, err := loadServiceReadTokens()
	if err != nil || len(got) != 2 || got["overleaf-sync"] != long || got["other"] != other {
		t.Fatalf("got %d tokens, %v", len(got), err)
	}

	for name, raw := range map[string]string{
		"no secret":    "overleaf-sync",
		"empty name":   "=" + long,
		"short secret": "overleaf-sync=short",
		"name twice":   "a=" + long + ",a=" + other,
		"secret twice": "a=" + long + ",b=" + long,
	} {
		t.Setenv(serviceReadTokensEnv, raw)
		if _, err := loadServiceReadTokens(); err == nil {
			t.Errorf("%s: accepted", name)
		} else if strings.Contains(err.Error(), long) {
			t.Errorf("%s: the error names the secret", name)
		}
	}
}
