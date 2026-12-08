package tree

import (
	"slices"

	"github.com/pfisterer/openstack-management-api/internal/common"
	"github.com/pfisterer/openstack-management-api/internal/core/model"
	"github.com/pfisterer/openstack-management-api/internal/webhook"
)

// SetProjectWebhook sets who hears that a project with resources of the area llm changed (decided 08.12.2026: the LLM service, which then syncs the person's team at once instead of at its next pass).
func (s *Service) SetProjectWebhook(n webhook.Notifier) {
	if n == nil {
		n = webhook.Nop{}
	}
	s.projectHook = n
}

// projectWritten is called by the store after every write of a project the service made (not the providers' reports, which go to the plain store), with its status and limit before where the write read them (known). It calls the webhook where the project holds or held resources of the area llm: created when it starts, deleted when it stops running (released, or ended otherwise), changed for any other write while it runs (what it holds, its members, its name, its end). Over-telling is harmless — the receiver only syncs — so every write counts; one that only waits for a decision does not, the receiver has nothing of it yet.
func (s *Service) projectWritten(beforeStatus string, beforeLimit common.ProjectQuota, known bool, after model.Node) {
	if !s.holdsArea(after.Limit, common.AreaLLM) && !s.holdsArea(beforeLimit, common.AreaLLM) {
		return
	}
	running := func(status string) bool { return slices.Contains(model.ActiveStatuses, status) }
	switch {
	case running(after.Status) && known && !running(beforeStatus):
		s.projectHook.ProjectChanged(after.ID, webhook.KindCreated)
	case running(after.Status):
		s.projectHook.ProjectChanged(after.ID, webhook.KindChanged)
	case known && running(beforeStatus):
		s.projectHook.ProjectChanged(after.ID, webhook.KindDeleted)
	}
}

// holdsArea reports whether q holds anything of a resource of area.
func (s *Service) holdsArea(q common.ProjectQuota, area string) bool {
	for id, v := range q {
		if v == 0 {
			continue
		}
		if r, ok := s.resource(id); ok && r.InArea() == area {
			return true
		}
	}
	return false
}
