package tree

import (
	"context"
	"fmt"
	"slices"

	"github.com/pfisterer/openstack-management-api/internal/common"
	"github.com/pfisterer/openstack-management-api/internal/core/model"
)

// The history events of S3 keys: a person created or deleted one of their keys of the project, or the reconciler took one back from a person who may no longer hold it (ProviderSync.RemoveS3Key). The entry's Reason holds the access key, never the secret.
const (
	EventS3CredentialCreated = "s3_credential_created"
	EventS3CredentialDeleted = "s3_credential_deleted"
	EventS3CredentialRevoked = "s3_credential_revoked"
)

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
	// KeyCreated maps an access key to the time it was created in the portal (RFC3339): as the project's binding remembers the key, else from its s3_credential_created entry in the history. A key created outside the portal, or one the binding does not remember and whose entry has been dropped from the capped history, is missing. Only ObjectStorageScope fills it.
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

// ObjectStorageScope is the project in which the person with userEmail and userTokens (their effective tokens) may create, list and delete their own S3 keys: its owner or a member with role member, directly or through a group among userTokens (model.S3KeyHolder; a group token is matched exactly, as membership is), of a project that is active and has a project at provider. Anyone else is refused (ErrForbidden), whatever else they may do with the project: a reader only looks, and the managers of a paying budget do not work in the project. An inactive project, or one without a project at provider yet, is ErrConflict. The person is matched by email for the owner and direct members because a key belongs to one Keystone user, the person's own.
func (s *Service) ObjectStorageScope(id, provider, userEmail string, userTokens common.TokenList) (ObjectStorageProject, error) {
	ctx, cancel := s.newCtx()
	defer cancel()
	n, err := s.objectStorageProject(ctx, id)
	if err != nil {
		return ObjectStorageProject{}, err
	}
	tokens := common.NewTokenSet(userTokens)
	if holds, _ := model.S3KeyHolder(*n, userEmail, func(group string) (bool, bool) { return tokens.Contains(group), true }); !holds {
		return ObjectStorageProject{}, errNoPermission
	}
	out := objectStorageOf(n, provider)
	if !out.Active {
		return ObjectStorageProject{}, refuse(common.ErrConflict, "S3-Schlüssel gibt es nur für aktive Projekte.", "S3 keys are only available for active projects.")
	}
	if out.KeystoneProjectID == "" {
		return ObjectStorageProject{}, refuse(common.ErrConflict, "Das Projekt ist in der Cloud noch nicht eingerichtet.", "The project is not set up in the cloud yet.")
	}
	out.KeyCreated = map[string]string{}
	for _, k := range n.Binding(provider).S3Keys {
		out.KeyCreated[k.Access] = k.CreatedAt
	}
	// Keys created before the binding remembered them have their time in the history only.
	for _, h := range n.History {
		if h.Event == EventS3CredentialCreated && h.Reason != nil {
			if _, ok := out.KeyCreated[*h.Reason]; !ok {
				out.KeyCreated[*h.Reason] = h.Timestamp
			}
		}
	}
	return out, nil
}

// RecordS3Credential writes that actor created or deleted (event: EventS3CredentialCreated or EventS3CredentialDeleted) the S3 key into the history of the project id, with its access key, and keeps the keys remembered on the project's binding of provider in step: a created key is added, a deleted one (only key.Access counts) removed. Both in one write of the node. It checks nothing else: the caller has done the step with the rights of ObjectStorageScope. key never has a secret.
func (s *Service) RecordS3Credential(id, provider, event string, key model.S3Key, actor model.Actor) error {
	if event != EventS3CredentialCreated && event != EventS3CredentialDeleted {
		return fmt.Errorf("record S3 credential: unknown event %q", event)
	}
	ctx, cancel := s.newCtx()
	defer cancel()
	found, err := s.store.UpdateNode(ctx, id, func(n *model.Node) error {
		entry := model.NewHistoryEntry(event, actor, n.Status)
		entry.Reason = new(key.Access)
		n.History = append(slices.Clone(n.History), entry)
		if event == EventS3CredentialDeleted && !slices.ContainsFunc(n.Binding(provider).S3Keys, func(k model.S3Key) bool { return k.Access == key.Access }) {
			// Nothing remembered to forget: EditBinding would only create an empty binding where there is none.
			return nil
		}
		n.EditBinding(provider, func(b *model.Binding) {
			keys := slices.DeleteFunc(slices.Clone(b.S3Keys), func(k model.S3Key) bool { return k.Access == key.Access })
			if event == EventS3CredentialCreated {
				keys = append(keys, key)
			}
			if len(keys) == 0 {
				keys = nil
			}
			b.S3Keys = keys
		})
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
