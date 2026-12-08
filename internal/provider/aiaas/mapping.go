package aiaas

import (
	"slices"
	"strings"
	"time"

	"github.com/pfisterer/openstack-management-api/internal/common"
	"github.com/pfisterer/openstack-management-api/internal/core/model"
)

// The resource ids this provider understands. The catalogue names them (PROVIDER_RESOURCES); the GPU class is the rest of the id.
const (
	idVCPUHours    = "ws-vcpu-hours"
	idRAMGBHours   = "ws-ram-gb-hours"
	idServerHours  = "ws-server-hours"
	idLLMMTokens   = "llm-mtokens"
	idLLMRPM       = "llm-rpm"
	idLLMTPM       = "llm-tpm"
	idStorageGB    = "ws-storage-gb"
	prefixLLMModel = "llm-model-"
	prefixProfile  = "ws-profile-"
	prefixGPUHours = "ws-gpu-hours-"
	prefixGPUs     = "ws-gpus-"
)

// unlimitedLLM is what an unlimited LLM share becomes: the AI service books tokens in whole millions and has no "no limit" for them.
const unlimitedLLM = 1_000_000

// unlimitedStorage is what unlimited workspace storage becomes, in GB: a volume always has a size.
const unlimitedStorage = 10_000

// unlimitedRate is what an unlimited rate becomes: 0 would mean "not set" there, which is the AI service's default, not no limit.
const unlimitedRate = 1_000_000_000

// budgetFor is the AI service's budget a window resource maps to; false for every other id.
func budgetFor(r common.Resource) (Budget, bool) {
	if !r.IsWindow() {
		return Budget{}, false
	}
	switch {
	case r.ID == idVCPUHours:
		return Budget{Unit: "vcpu_hours", Window: r.Window}, true
	case r.ID == idRAMGBHours:
		return Budget{Unit: "ram_gb_hours", Window: r.Window}, true
	case r.ID == idServerHours:
		return Budget{Unit: "server_hours", Window: r.Window}, true
	case strings.HasPrefix(r.ID, prefixGPUHours) && len(r.ID) > len(prefixGPUHours):
		return Budget{Unit: "gpu_hours", GPUClass: strings.TrimPrefix(r.ID, prefixGPUHours), Window: r.Window}, true
	}
	return Budget{}, false
}

// ProjectFor is what the AI service is told about a leaf: its name and people, its end, and its amounts of this provider's resources. An unlimited budget is sent with amount 0, which the AI service reads as no cap.
func ProjectFor(n model.Node, resources []common.Resource) Project {
	p := Project{Name: strings.TrimSpace(n.Name), GPUsByClass: map[string]int{}, Budgets: []Budget{}, LLMModels: []string{}}
	// Server types only as granted: a project without any availability ws-profile-<slug> has none. Sent only when the catalogue has server types at all; without them the AI service keeps the project's own.
	for _, r := range resources {
		if r.BelongsTo(Provider) && r.IsBool() && strings.HasPrefix(r.ID, prefixProfile) {
			p.Profiles = &[]string{}
			break
		}
	}
	if p.Name == "" {
		p.Name = strings.TrimSpace(n.Reason)
	}
	p.Members = membersOf(n)
	if n.TerminationDate != nil {
		if end, ok := parseDay(*n.TerminationDate); ok {
			p.EndsAt = &end
		}
	}
	limit := n.EffectiveLimit()
	for _, r := range resources {
		if !r.BelongsTo(Provider) || r.Provider == "" {
			continue
		}
		v := limit[r.ID]
		if v == 0 {
			continue
		}
		if r.InArea() == common.AreaWorkspaces {
			p.Workspaces = true
		}
		if b, ok := budgetFor(r); ok {
			if v != common.UnlimitedQuota {
				b.Amount = float64(v)
			}
			p.Budgets = append(p.Budgets, b)
			continue
		}
		switch {
		case r.IsBool() && strings.HasPrefix(r.ID, prefixLLMModel) && len(r.ID) > len(prefixLLMModel):
			if v == 1 {
				p.LLMModels = append(p.LLMModels, modelNames(r)...)
			}
		case r.IsBool() && strings.HasPrefix(r.ID, prefixProfile) && len(r.ID) > len(prefixProfile):
			if v == 1 && p.Profiles != nil {
				*p.Profiles = append(*p.Profiles, strings.TrimPrefix(r.ID, prefixProfile))
			}
		case r.ID == idLLMRPM || r.ID == idLLMTPM:
			rate := v
			if v == common.UnlimitedQuota {
				rate = unlimitedRate
			}
			if r.ID == idLLMRPM {
				p.LLMRPM = rate
			} else {
				p.LLMTPM = rate
			}
		case r.ID == idStorageGB:
			p.StorageGB = v
			if v == common.UnlimitedQuota {
				p.StorageGB = unlimitedStorage
			}
		case r.ID == idLLMMTokens:
			p.LLMMTokens = v
			if v == common.UnlimitedQuota {
				p.LLMMTokens = unlimitedLLM
			}
		case strings.HasPrefix(r.ID, prefixGPUs) && len(r.ID) > len(prefixGPUs) && v > 0:
			p.GPUsByClass[strings.TrimPrefix(r.ID, prefixGPUs)] = v
		}
	}
	// Two availabilities may name the same model (the long-context one also brings the Mac variant): the AI service gets each name once, in the order first granted.
	p.LLMModels = dedupe(p.LLMModels)
	return p
}

// modelNames are the model names an availability llm-model-<id> grants: its models when the catalogue names them, otherwise the id's suffix, which is what every availability meant before real model names (dots, underscores) needed a field of their own.
func modelNames(r common.Resource) []string {
	if len(r.Models) > 0 {
		return r.Models
	}
	return []string{strings.TrimPrefix(r.ID, prefixLLMModel)}
}

// dedupe keeps the first occurrence of each name.
func dedupe(names []string) []string {
	seen := make(map[string]bool, len(names))
	out := make([]string, 0, len(names))
	for _, n := range names {
		if !seen[n] {
			seen[n] = true
			out = append(out, n)
		}
	}
	return out
}

// membersOf: the owner and the leaf's admins manage the project at the AI service, everybody the leaf authorizes uses it with the token's role: reader only reads the project's shared folder, member writes it too (the same role as in OpenStack).
func membersOf(n model.Node) []Member {
	var out []Member
	seen := map[string]bool{}
	add := func(token, role string) {
		token = strings.TrimSpace(token)
		if token == "" || seen[strings.ToLower(token)] {
			return
		}
		seen[strings.ToLower(token)] = true
		out = append(out, Member{Token: token, Role: role})
	}
	add(n.Owner, "manager")
	for _, t := range n.AdminScope {
		add(t, "manager")
	}
	for _, u := range n.AuthorizedUsers {
		role := "member"
		if u.Role == "reader" {
			role = "reader"
		}
		add(u.Token, role)
	}
	return out
}

// parseDay is an end date as midnight UTC of its day (model.EndDay: a timestamp counts as its day in Berlin), the form the AI service and EndOf count days in.
func parseDay(s string) (time.Time, bool) {
	d, err := model.EndDay(s)
	if err != nil {
		return time.Time{}, false
	}
	t, err := time.Parse(time.DateOnly, d.String())
	return t, err == nil
}

// unitLLMMTokens is how the AI service reports what a project's members used of its LLM pool, in millions of tokens in the current window.
const unitLLMMTokens = "llm_mtokens"

// unitStorageGB is how the AI service reports the space a project's workspace volume holds, in GiB, without a window.
const unitStorageGB = "storage_gb"

// minBlockedLLM is the least amount of LLM tokens a blocked project is sent, in millions: 0 there means a project without tokens (its pool disappears from its members' keys, and a project the tree still holds would look gone), never "nothing more".
const minBlockedLLM = 1

// minBlockedHours is the least amount of a window budget a blocked project is sent: 0 there means no cap.
const minBlockedHours = 0.01

// BlockConsumption is p for a project that may consume no more of the resources ids in the current window (tree.Service.BlockedConsumption): each of them is sent as what the project consumed already (its in_use), never as more than its limit, and never as 0, which the AI service reads as no tokens at all (LLM tokens) or as no cap (window budgets) — at least minBlockedLLM or minBlockedHours. What it consumed is in whole millions of tokens, rounded as InUseFrom rounds it, so a blocked pool may have up to half a million tokens left. A resource it does not measure (no in_use yet) is sent at the least amount.
func BlockConsumption(p Project, leaf model.Node, ids []string, resources []common.Resource) Project {
	used := leaf.InUse()
	for _, r := range resources {
		if !slices.Contains(ids, r.ID) || !r.BelongsTo(Provider) {
			continue
		}
		consumed := used[r.ID]
		if r.ID == idLLMMTokens {
			if p.LLMMTokens > 0 {
				p.LLMMTokens = min(p.LLMMTokens, max(consumed, minBlockedLLM))
			}
			continue
		}
		want, ok := budgetFor(r)
		if !ok {
			continue
		}
		for i, b := range p.Budgets {
			if b.Unit != want.Unit || b.GPUClass != want.GPUClass || b.Window != want.Window {
				continue
			}
			amount := max(float64(consumed), minBlockedHours)
			if b.Amount == 0 || amount < b.Amount {
				p.Budgets[i].Amount = amount
			}
		}
	}
	return p
}

// Measures reports whether the AI service reports what a project consumed of r in r's window (InUseFrom): the LLM tokens of its pool and every window it books (budgetFor). Only such a resource can be accounted by consumption (common.AccountingConsumption): a limit on consumption that nobody measures would never be reached.
func Measures(r common.Resource) bool {
	if r.Provider != Provider || !r.IsWindow() {
		return false
	}
	if r.ID == idLLMMTokens {
		return true
	}
	_, ok := budgetFor(r)
	return ok
}

// WithAccounting gives the AI service's resources the accounting it decides on where the catalogue names none: llm-mtokens is consumption (decided 08.12.2026), every other one allocation, the default. A catalogue that names one keeps it.
func WithAccounting(resources []common.Resource) []common.Resource {
	out := slices.Clone(resources)
	for i := range out {
		if out[i].Provider == Provider && out[i].ID == idLLMMTokens && out[i].Accounting == "" {
			out[i].Accounting = common.AccountingConsumption
		}
	}
	return out
}

// InUseFrom is what the AI service reports as used, by resource id: for each tree budget the use in its current window, what the project's LLM pool used and what its workspace storage holds. Budgets the catalogue does not know are left out.
func InUseFrom(st Status, resources []common.Resource) common.ProjectQuota {
	out := common.ProjectQuota{}
	for _, r := range resources {
		want, ok := budgetFor(r)
		if r.ID == idLLMMTokens && r.IsWindow() {
			want, ok = Budget{Unit: unitLLMMTokens, Window: r.Window}, true
		}
		if r.ID == idStorageGB && !r.IsWindow() {
			want, ok = Budget{Unit: unitStorageGB}, true
		}
		if !ok || r.Provider != Provider {
			continue
		}
		for _, u := range st.Used {
			if u.Unit == want.Unit && u.GPUClass == want.GPUClass && u.Window == want.Window {
				out[r.ID] = int(u.Used + 0.5)
			}
		}
	}
	return out
}
