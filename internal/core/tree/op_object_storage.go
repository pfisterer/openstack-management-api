package tree

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/pfisterer/openstack-management-api/internal/common"
	"github.com/pfisterer/openstack-management-api/internal/core/model"
)

// The history events of S3 keys: a person created or deleted one of their keys of the project. The entry's Reason holds the access key, never the secret.
const (
	EventS3CredentialCreated = "s3_credential_created"
	EventS3CredentialDeleted = "s3_credential_deleted"
)

// s3KeyRole is the role of a member who may hold S3 keys of the project: the one that works in it. A reader only looks and gets none.
const s3KeyRole = "member"

// ObjectStorageProject is a project as its object storage sees it.
type ObjectStorageProject struct {
	// ID is the project's node id (also when it was asked for by the id of one of its allocations).
	ID string
	// KeystoneProjectID is the project's ID at the provider, which is also its RGW user; empty while it has none.
	KeystoneProjectID string
	// Active says that the project is approved or has a change pending.
	Active bool
	// Limit is the project's limit, the sum of its allocations.
	Limit common.ProjectQuota
	// KeyCreated maps an access key to the time of its s3_credential_created entry in the project's history (RFC3339). A key created outside the portal, or whose entry has been dropped from the capped history, is missing. Only ObjectStorageScope fills it.
	KeyCreated map[string]string
}

// objectStorageProject loads the project an object storage request is about: the node itself, or the project of an allocation. A budget has no object storage.
func (s *Service) objectStorageProject(ctx context.Context, id string) (*model.Node, error) {
	n, err := s.loadNode(ctx, id)
	if err != nil {
		return nil, err
	}
	if n.Kind == model.KindAllocation {
		if n, err = s.projectOf(ctx, n); err != nil {
			return nil, err
		}
	}
	if !n.IsProject() {
		return nil, invalid("Objektspeicher gibt es nur an Projekten.", "Only projects have object storage.")
	}
	return n, nil
}

func objectStorageOf(n *model.Node, provider string) ObjectStorageProject {
	return ObjectStorageProject{
		ID:                n.ID,
		KeystoneProjectID: n.Binding(provider).ExternalID,
		Active:            slices.Contains(model.ActiveStatuses, n.Status),
		Limit:             n.EffectiveLimit(),
	}
}

// ObjectStorageView is the object storage of a project for whoever may read the project (mayRead), with its ID at provider. It does not require the project to be active or to have a Keystone project: the caller reads that from the answer.
func (s *Service) ObjectStorageView(id, provider string, userTokens common.TokenList) (ObjectStorageProject, error) {
	if len(userTokens) == 0 {
		return ObjectStorageProject{}, errNoPermission
	}
	ctx, cancel := s.newCtx()
	defer cancel()
	n, err := s.objectStorageProject(ctx, id)
	if err != nil {
		return ObjectStorageProject{}, err
	}
	allowed, err := s.mayRead(ctx, n, userTokens)
	if err != nil {
		return ObjectStorageProject{}, err
	}
	if !allowed {
		return ObjectStorageProject{}, errNoPermission
	}
	return objectStorageOf(n, provider), nil
}

// ObjectStorageScope is the project in which the person with userEmail may create, list and delete their own S3 keys: its owner or a direct member (a user: token, not a group) with role member, of a project that is active and has a project at provider. Anyone else is refused (ErrForbidden), whatever else they may do with the project: a reader only looks, and the managers of a paying budget do not work in the project. An inactive project, or one without a project at provider yet, is ErrConflict. The person is matched by email and not by tokens because a key belongs to one Keystone user, the person's own.
func (s *Service) ObjectStorageScope(id, provider, userEmail string) (ObjectStorageProject, error) {
	ctx, cancel := s.newCtx()
	defer cancel()
	n, err := s.objectStorageProject(ctx, id)
	if err != nil {
		return ObjectStorageProject{}, err
	}
	if !mayHoldS3Keys(n, userEmail) {
		return ObjectStorageProject{}, errNoPermission
	}
	out := objectStorageOf(n, provider)
	if !out.Active {
		return ObjectStorageProject{}, refuse(common.ErrConflict, "S3-Schlüssel gibt es nur für aktive Projekte.", "S3 keys are only available for active projects.")
	}
	if out.KeystoneProjectID == "" {
		return ObjectStorageProject{}, refuse(common.ErrConflict, "Das Projekt ist in der Cloud noch nicht eingerichtet.", "The project is not set up in the cloud yet.")
	}
	for _, h := range n.History {
		if h.Event == EventS3CredentialCreated && h.Reason != nil {
			if out.KeyCreated == nil {
				out.KeyCreated = map[string]string{}
			}
			out.KeyCreated[*h.Reason] = h.Timestamp
		}
	}
	return out, nil
}

// mayHoldS3Keys says whether the person is the project's owner or a direct member with role member.
func mayHoldS3Keys(n *model.Node, userEmail string) bool {
	email := strings.ToLower(strings.TrimSpace(userEmail))
	if email == "" {
		return false
	}
	token := "user:" + email
	if strings.EqualFold(n.Owner, token) {
		return true
	}
	for _, au := range n.AuthorizedUsers {
		if strings.EqualFold(au.Token, token) && au.Role == s3KeyRole {
			return true
		}
	}
	return false
}

// RecordS3Credential writes that actor created or deleted (event: EventS3CredentialCreated or EventS3CredentialDeleted) the S3 key with the access key into the history of the project id. It checks nothing else: the caller has done the step with the rights of ObjectStorageScope. Never pass a secret here.
func (s *Service) RecordS3Credential(id, event, access string, actor model.Actor) error {
	if event != EventS3CredentialCreated && event != EventS3CredentialDeleted {
		return fmt.Errorf("record S3 credential: unknown event %q", event)
	}
	ctx, cancel := s.newCtx()
	defer cancel()
	found, err := s.store.UpdateNode(ctx, id, func(n *model.Node) error {
		entry := model.NewHistoryEntry(event, actor, n.Status)
		entry.Reason = new(access)
		n.History = append(slices.Clone(n.History), entry)
		return nil
	})
	if err != nil {
		return fmt.Errorf("persist node: %w", err)
	}
	if !found {
		return errNodeNotFound
	}
	return nil
}
