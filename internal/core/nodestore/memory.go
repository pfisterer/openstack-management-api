package nodestore

import (
	"context"
	"errors"
	"sort"
	"sync"

	"github.com/pfisterer/openstack-management-api/internal/common"
	"github.com/pfisterer/openstack-management-api/internal/core/model"
	"go.uber.org/zap"
)

// Ensure InMemoryStore implements the Store interface.
var _ Store = (*InMemoryStore)(nil)

// InMemoryStore is a test-friendly Store implementation.
type InMemoryStore struct {
	mu         sync.RWMutex
	identities []common.Identity
	nodes      []model.Node
	marks      map[string]bool
	log        *zap.SugaredLogger
}

func NewInMemoryStore(log *zap.SugaredLogger) *InMemoryStore {
	return &InMemoryStore{
		identities: []common.Identity{},
		nodes:      []model.Node{},
		log:        log,
	}
}

func (s *InMemoryStore) IsEmpty(_ context.Context) (bool, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.identities) == 0 && len(s.nodes) == 0, nil
}

func (s *InMemoryStore) Seed(_ context.Context, identities []common.Identity, nodes []model.Node) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.identities = identities
	s.nodes = nodes
	return nil
}

func (s *InMemoryStore) ListIdentities(_ context.Context) ([]common.Identity, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]common.Identity, len(s.identities))
	copy(out, s.identities)
	return out, nil
}

func (s *InMemoryStore) ListParticipants(_ context.Context) ([]string, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return ParticipantEmails(s.nodes), nil
}

func (s *InMemoryStore) GetNode(_ context.Context, id string) (*model.Node, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	// Return a copy, not a pointer into the live slice, so callers cannot mutate
	// stored state without a lock.
	for i := range s.nodes {
		if s.nodes[i].ID == id {
			n := s.nodes[i]
			return &n, nil
		}
	}
	return nil, nil
}

func (s *InMemoryStore) ListNodes(_ context.Context, q NodeQuery, limit, offset int) ([]model.Node, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	var out []model.Node
	for _, n := range s.nodes {
		if matchesQuery(n, q) {
			out = append(out, n)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return PaginateInMemory(out, limit, offset), nil
}

func (s *InMemoryStore) CountNodes(_ context.Context, q NodeQuery) (int, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	n := 0
	for _, node := range s.nodes {
		if matchesQuery(node, q) {
			n++
		}
	}
	return n, nil
}

func (s *InMemoryStore) UpsertNode(_ context.Context, n model.Node) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	model.CapHistory(&n)
	n.Allocations, n.Project = nil, nil

	for i := range s.nodes {
		if s.nodes[i].ID == n.ID {
			s.nodes[i] = n
			return nil
		}
	}
	s.nodes = append(s.nodes, n)
	return nil
}

func (s *InMemoryStore) UpdateNode(_ context.Context, id string, fn func(n *model.Node) error) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	for i := range s.nodes {
		if s.nodes[i].ID != id {
			continue
		}
		n := s.nodes[i]
		if err := fn(&n); err != nil {
			if errors.Is(err, ErrSkipUpdate) {
				return false, nil
			}
			return false, err
		}
		n.ID = id
		model.CapHistory(&n)
		n.Allocations, n.Project = nil, nil
		s.nodes[i] = n
		return true, nil
	}
	return false, nil
}

func (s *InMemoryStore) DeleteNodeIf(_ context.Context, id string, pred func(n model.Node) bool) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	for i := range s.nodes {
		if s.nodes[i].ID != id {
			continue
		}
		if !pred(s.nodes[i]) {
			return false, nil
		}
		s.nodes = append(s.nodes[:i], s.nodes[i+1:]...)
		return true, nil
	}
	return false, nil
}

// CountChildren counts direct children per parent in a single pass.
func (s *InMemoryStore) CountChildren(_ context.Context, parentIDs []string) (map[string]ChildCounts, error) {
	if len(parentIDs) == 0 {
		return map[string]ChildCounts{}, nil
	}
	wanted := make(map[string]struct{}, len(parentIDs))
	for _, id := range parentIDs {
		wanted[id] = struct{}{}
	}

	s.mu.RLock()
	defer s.mu.RUnlock()

	counts := make(map[string]ChildCounts, len(parentIDs))
	for _, n := range s.nodes {
		if n.ParentID == nil {
			continue
		}
		if _, ok := wanted[*n.ParentID]; ok {
			c := counts[*n.ParentID]
			c.add(n.Kind, 1)
			counts[*n.ParentID] = c
		}
	}
	return counts, nil
}

func (s *InMemoryStore) DeleteNodes(_ context.Context, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	remove := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		remove[id] = struct{}{}
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	filtered := make([]model.Node, 0, len(s.nodes))
	for _, n := range s.nodes {
		if _, ok := remove[n.ID]; !ok {
			filtered = append(filtered, n)
		}
	}
	s.nodes = filtered
	return nil
}

func PaginateInMemory[T any](items []T, limit, offset int) []T {
	if limit <= 0 {
		limit = len(items)
	}
	if offset < 0 {
		offset = 0
	}
	if offset >= len(items) {
		return []T{}
	}
	end := offset + limit
	if end > len(items) {
		end = len(items)
	}
	out := make([]T, end-offset)
	copy(out, items[offset:end])
	return out
}

// markKey is the key of a person's mark in InMemoryStore.marks.
func markKey(person, mark string) string { return person + "\x00" + mark }

func (s *InMemoryStore) HasPersonMark(_ context.Context, person, mark string) (bool, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.marks[markKey(person, mark)], nil
}

func (s *InMemoryStore) SetPersonMark(_ context.Context, person, mark string, on bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.marks == nil {
		s.marks = map[string]bool{}
	}
	if on {
		s.marks[markKey(person, mark)] = true
	} else {
		delete(s.marks, markKey(person, mark))
	}
	return nil
}
