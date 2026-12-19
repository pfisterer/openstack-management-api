package osmgt_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	osmgt "github.com/pfisterer/openstack-management-api/client-go"
)

// bearer returns the request editor the provider uses to authenticate every call with an API token.
func bearer(token string) osmgt.ClientOption {
	return osmgt.WithRequestEditorFn(func(_ context.Context, req *http.Request) error {
		req.Header.Set("Authorization", "Bearer "+token)
		return nil
	})
}

func TestGetNodeDecodesProject(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/v1/nodes/p1" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer os_mgt_x" {
			t.Errorf("Authorization = %q", got)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"p1","name":"demo","kind":"project","status":"pending"}`))
	}))
	defer srv.Close()

	c, err := osmgt.NewClientWithResponses(srv.URL, bearer("os_mgt_x"))
	if err != nil {
		t.Fatal(err)
	}
	resp, err := c.GetNodeWithResponse(context.Background(), "p1")
	if err != nil {
		t.Fatal(err)
	}
	if resp.JSON200 == nil {
		t.Fatalf("no decoded body, status %d", resp.StatusCode())
	}
	if resp.JSON200.Id == nil || *resp.JSON200.Id != "p1" || resp.JSON200.Name == nil || *resp.JSON200.Name != "demo" {
		t.Errorf("decoded node = %+v", resp.JSON200)
	}
}

func TestCreateOpenStackCredentialsSendsNodeIDs(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/openstack-credentials" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer os_mgt_x" {
			t.Errorf("Authorization = %q", got)
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("body: %v", err)
		}
		ids, _ := body["node_ids"].([]any)
		if len(ids) != 1 || ids[0] != "p1" {
			t.Errorf("node_ids = %v", body["node_ids"])
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()

	c, err := osmgt.NewClientWithResponses(srv.URL, bearer("os_mgt_x"))
	if err != nil {
		t.Fatal(err)
	}
	resp, err := c.CreateOpenStackCredentialsWithResponse(context.Background(), osmgt.CreateOpenStackCredentialsJSONRequestBody{NodeIds: &[]string{"p1"}})
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode() != http.StatusCreated {
		t.Errorf("status = %d", resp.StatusCode())
	}
}
