package tree_test

import (
	"sync"
	"testing"

	"github.com/pfisterer/openstack-management-api/internal/common"
	"github.com/pfisterer/openstack-management-api/internal/core/model"
	"github.com/pfisterer/openstack-management-api/internal/core/tree"
	"github.com/pfisterer/openstack-management-api/internal/webhook"
)

// hookRecorder records the webhook calls by project.
type hookRecorder struct {
	mu    sync.Mutex
	calls map[string][]string
}

func (r *hookRecorder) ProjectChanged(id, kind string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.calls == nil {
		r.calls = map[string][]string{}
	}
	r.calls[id] = append(r.calls[id], kind)
}

func (r *hookRecorder) take(id string) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := r.calls[id]
	delete(r.calls, id)
	return out
}

func has(kinds []string, kind string) bool {
	for _, k := range kinds {
		if k == kind {
			return true
		}
	}
	return false
}

// A project with LLM resources is announced when it starts, when it changes (members, name, what it holds) and when it is deleted; one without them never.
func TestProjectWebhook(t *testing.T) {
	svc, students, _, _ := llmTree(t)
	rec := &hookRecorder{}
	svc.SetProjectWebhook(rec)
	a := model.UIActor("a@x")
	tokens := common.TokenList{"user:a@x"}

	p := mustApproved(t, svc, "a@x", students.ID, common.ProjectQuota{"mtok": 5})
	if got := rec.take(p.ID); !has(got, webhook.KindCreated) || has(got, webhook.KindDeleted) {
		t.Fatalf("started: %v", got)
	}
	if _, err := svc.UpdateNode(p.ID, tree.UpdateNodeRequest{Name: new("renamed")}, a, tokens); err != nil {
		t.Fatal(err)
	}
	if got := rec.take(p.ID); len(got) == 0 || got[0] != webhook.KindChanged {
		t.Fatalf("renamed: %v", got)
	}
	if _, err := svc.RequestChange(p.ID, tree.ChangeNodeRequest{Limit: new(common.ProjectQuota{"mtok": 8})}, a, tokens); err != nil {
		t.Fatal(err)
	}
	if got := rec.take(p.ID); !has(got, webhook.KindChanged) {
		t.Fatalf("more tokens: %v", got)
	}
	if _, err := svc.ReleaseNode(p.ID, tree.ReleaseNodeRequest{}, a, tokens); err != nil {
		t.Fatal(err)
	}
	if got := rec.take(p.ID); !has(got, webhook.KindDeleted) || has(got, webhook.KindCreated) {
		t.Fatalf("deleted: %v", got)
	}

	cores := mustApproved(t, svc, "a@x", students.ID, common.ProjectQuota{"cores": 1})
	if _, err := svc.UpdateNode(cores.ID, tree.UpdateNodeRequest{Name: new("still no llm")}, a, tokens); err != nil {
		t.Fatal(err)
	}
	if got := rec.take(cores.ID); len(got) != 0 {
		t.Fatalf("a project without LLM resources: %v", got)
	}

	// The personal LLM project starts announced as well.
	llm := ensureLLM(t, svc, "b@x")
	if got := rec.take(llm.Project.ID); !has(got, webhook.KindCreated) {
		t.Fatalf("personal LLM project: %v", got)
	}
}
