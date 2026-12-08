package tree

import (
	"context"
	"fmt"
	"strings"

	"github.com/pfisterer/openstack-management-api/internal/common"
	"github.com/pfisterer/openstack-management-api/internal/core/model"
	"github.com/pfisterer/openstack-management-api/internal/core/nodestore"
)

// The personal LLM project (decided 08.12.2026): a person who may use the language models through budgets with a per-person limit, granted by auto-approve, gets a project of their own for it on request (POST /v1/areas/llm/auto-project, asked by the LLM service with the person's own sign-in), without filling in a form. It holds only what those budgets give at once, carries the hook "always the maximum" and is marked as created by the service (model.AutoCreatedLLM). A person deleting it declines it (nodestore.MarkLLMDeclined); it is not created again until they undo that in the portal.

// llmProjectName is the name of the personal LLM project.
const llmProjectName = "LLM persönlich"

// llmProjectReason is the reason of the personal LLM project and of its allocations.
const llmProjectReason = "Automatisch angelegt für den Zugang zu den Sprachmodellen"

// Answers of EnsureLLMProject (LLMProjectAnswer.Status).
const (
	LLMProjectCreated  = "created"
	LLMProjectExists   = "exists"
	LLMProjectDeclined = "declined"
	LLMProjectNoOffer  = "no_offer"
)

// LLMProjectAnswer is the answer of POST /v1/areas/llm/auto-project.
type LLMProjectAnswer struct {
	// Status: created (the project was created now), exists (the person has one already, created by the service; it is returned as it is), declined (the person deleted theirs and is marked: nothing is created until they undo that, DELETE /v1/areas/llm/auto-project/declined) or no_offer (no budget gives the person language-model tokens at once: no project).
	Status string `json:"status" enums:"created,exists,declined,no_offer"`
	// Project is the personal LLM project, with created and exists.
	Project *model.Node `json:"project,omitempty"`
}

// LLMProjectState is the answer of GET /v1/areas/llm/auto-project: what the portal needs to show about the personal LLM project.
type LLMProjectState struct {
	// Declined: the person deleted the project the service had created for them; it is not created again until they undo that.
	Declined bool `json:"declined"`
	// Offer: budgets give the person language-model tokens at once, so a project would be created now (false while one exists: nothing more to offer).
	Offer bool `json:"offer"`
	// Project is the personal LLM project, where one exists.
	Project *model.Node `json:"project,omitempty"`
}

// EnsureLLMProject creates the personal LLM project of the person email (with their tokens, as the role provider resolves them), unless they have one or declined it; idempotent. Nothing is ever requested: every allocation is one auto-approve grants at once, from a budget with a per-person limit that gives language-model tokens (resources accounted by consumption in the area llm), with the language-model availabilities and rates the budget gives as well (each availability from one allocation only, each rate only from the allocation offering the highest).
func (s *Service) EnsureLLMProject(email string, tokens common.TokenList, actor model.Actor) (LLMProjectAnswer, error) {
	owner, err := normalizeOwnerToken(email)
	if err != nil {
		return LLMProjectAnswer{}, err
	}
	// One at a time, so two calls for the same person do not create two projects; createProject takes approvalMu itself.
	s.llmProjectMu.Lock()
	defer s.llmProjectMu.Unlock()
	ctx, cancel := s.newCtx()
	defer cancel()

	declined, err := s.store.HasPersonMark(ctx, owner, nodestore.MarkLLMDeclined)
	if err != nil {
		return LLMProjectAnswer{}, err
	}
	if declined {
		return LLMProjectAnswer{Status: LLMProjectDeclined}, nil
	}
	if existing, err := s.llmProject(ctx, owner, tokens); err != nil || existing != nil {
		return LLMProjectAnswer{Status: LLMProjectExists, Project: existing}, err
	}
	specs, err := s.llmOffer(ctx, owner, tokens)
	if err != nil {
		return LLMProjectAnswer{}, err
	}
	if len(specs) == 0 {
		return LLMProjectAnswer{Status: LLMProjectNoOffer}, nil
	}
	created, err := s.createProject(CreateNodeRequest{Kind: model.KindProject, Name: llmProjectName, Reason: llmProjectReason, Allocations: specs, FollowAutoApproveMax: true}, actor, strings.TrimPrefix(owner, "user:"), tokens)
	if err != nil {
		return LLMProjectAnswer{}, err
	}
	if _, err := s.store.UpdateNode(ctx, created.ID, func(n *model.Node) error {
		n.AutoCreated = model.AutoCreatedLLM
		return nil
	}); err != nil {
		return LLMProjectAnswer{}, err
	}
	project, err := s.llmProject(ctx, owner, tokens)
	if err != nil || project == nil {
		return LLMProjectAnswer{}, fmt.Errorf("reload the personal LLM project: %w", err)
	}
	return LLMProjectAnswer{Status: LLMProjectCreated, Project: project}, nil
}

// LLMProjectStateOf is what the portal shows about the personal LLM project of the person email.
func (s *Service) LLMProjectStateOf(email string, tokens common.TokenList) (LLMProjectState, error) {
	owner, err := normalizeOwnerToken(email)
	if err != nil {
		return LLMProjectState{}, err
	}
	ctx, cancel := s.newCtx()
	defer cancel()
	var out LLMProjectState
	if out.Declined, err = s.store.HasPersonMark(ctx, owner, nodestore.MarkLLMDeclined); err != nil {
		return out, err
	}
	if out.Project, err = s.llmProject(ctx, owner, tokens); err != nil || out.Project != nil {
		return out, err
	}
	specs, err := s.llmOffer(ctx, owner, tokens)
	out.Offer = len(specs) > 0
	return out, err
}

// ResetLLMDeclined undoes declining the personal LLM project: the next request creates it again.
func (s *Service) ResetLLMDeclined(email string) error {
	owner, err := normalizeOwnerToken(email)
	if err != nil {
		return err
	}
	ctx, cancel := s.newCtx()
	defer cancel()
	return s.store.SetPersonMark(ctx, owner, nodestore.MarkLLMDeclined, false)
}

// llmProject is the person's personal LLM project still running or waiting, decorated for them; nil when there is none.
func (s *Service) llmProject(ctx context.Context, owner string, tokens common.TokenList) (*model.Node, error) {
	list, err := s.store.ListNodes(ctx, nodestore.NodeQuery{Kinds: []string{model.KindProject}, Owner: owner, Statuses: []string{model.StatusPending, model.StatusApproved}}, 0, 0)
	if err != nil {
		return nil, err
	}
	for _, p := range list {
		if p.AutoCreated != model.AutoCreatedLLM {
			continue
		}
		out, err := s.attachUsage(ctx, []model.Node{p}, tokens)
		if err != nil {
			return &p, nil
		}
		return &out[0], nil
	}
	return nil, nil
}

// llmOffer is what the personal LLM project would ask for now: one allocation per budget the hook takes from (followBudgets) whose per-person limit gives a language-model consumption resource, with that limit (followTarget), the language-model availabilities the budget grants and the policy's language-model rates (each rate only in the allocation that offers the highest: a project's rate is the sum of its allocations', and the person gets what their most generous budget allows, not the sum; decided 08.12.2026), each only where auto-approve grants the whole allocation at once — else without the availabilities and rates, else not at all.
func (s *Service) llmOffer(ctx context.Context, owner string, tokens common.TokenList) ([]AllocationSpec, error) {
	var tokenIDs, rateIDs []string
	for _, id := range s.consumptionIDs() {
		if r, ok := s.resource(id); ok && r.InArea() == common.AreaLLM {
			tokenIDs = append(tokenIDs, id)
		}
	}
	if len(tokenIDs) == 0 {
		return nil, nil
	}
	for _, id := range s.rateIDs() {
		if r, ok := s.resource(id); ok && r.InArea() == common.AreaLLM {
			rateIDs = append(rateIDs, id)
		}
	}
	budgets, err := s.followBudgets(ctx, tokens)
	if err != nil {
		return nil, err
	}
	var specs []AllocationSpec
	granted := map[string]bool{}
	for _, b := range budgets {
		chain, err := s.nodeChain(ctx, b.ID)
		if err != nil {
			return nil, err
		}
		target, err := s.followTarget(ctx, b, chain, owner, nil)
		if err != nil {
			return nil, err
		}
		base := common.ProjectQuota{}
		for _, id := range tokenIDs {
			if target[id] > 0 {
				base[id] = target[id]
			}
		}
		if len(base) == 0 {
			continue
		}
		full := common.ProjectQuota{}
		for k, v := range base {
			full[k] = v
		}
		var avail []string
		if binding := bindingInChain(chain); binding != nil {
			for _, r := range s.resources() {
				if r.IsBool() && !r.Withdrawn && r.InArea() == common.AreaLLM && !granted[r.ID] && grantsAvailability(binding, r.ID) {
					full[r.ID] = 1
					avail = append(avail, r.ID)
				}
			}
		}
		for _, id := range rateIDs {
			if v := b.AutoApprove.PerRequesterLimit[id]; v > 0 {
				full[id] = v
			}
		}
		var limit common.ProjectQuota
		for _, candidate := range []common.ProjectQuota{full, base} {
			if s.checkLeafLimit(ctx, model.Node{}, chain, candidate, nil, false) != nil {
				continue
			}
			ok, err := s.autoApprovable(ctx, &b, owner, candidate, nil)
			if err != nil {
				return nil, err
			}
			if ok {
				limit = candidate
				break
			}
		}
		if limit == nil {
			continue
		}
		// An availability another allocation could not take is not offered twice either: createProject presets the defaults on the first one.
		for _, id := range avail {
			granted[id] = true
		}
		specs = append(specs, AllocationSpec{BudgetID: b.ID, Limit: limit})
	}
	keepHighestRates(specs, rateIDs)
	return specs, nil
}

// keepHighestRates leaves each rate only in the allocation that offers the highest (the first of equals) and takes it out of the others, so the project's rate is the most generous budget's, not the sum. Taking a rate out only lowers an allocation, which keeps it auto-approvable.
func keepHighestRates(specs []AllocationSpec, rateIDs []string) {
	for _, id := range rateIDs {
		best := -1
		for i, spec := range specs {
			if spec.Limit[id] > 0 && (best < 0 || spec.Limit[id] > specs[best].Limit[id]) {
				best = i
			}
		}
		for i := range specs {
			if i != best {
				delete(specs[i].Limit, id)
			}
		}
	}
}

// declineLLMProject marks the owner of a personal LLM project as having declined it when they themself (or somebody acting as them) delete it: the service does not create it again on its own. Deleted by somebody else — a manager of a budget paying for it — it is no decision of the person's and leaves no mark.
func (s *Service) declineLLMProject(ctx context.Context, project model.Node, actor model.Actor) error {
	if project.AutoCreated != model.AutoCreatedLLM || !strings.EqualFold(actor.Email, project.OwnerEmail()) {
		return nil
	}
	return s.store.SetPersonMark(ctx, project.Owner, nodestore.MarkLLMDeclined, true)
}

// resource is the catalogue's resource id.
func (s *Service) resource(id string) (common.Resource, bool) {
	for _, r := range s.resources() {
		if r.ID == id {
			return r, true
		}
	}
	return common.Resource{}, false
}
