package tree

import (
	"fmt"
	"slices"

	"github.com/pfisterer/openstack-management-api/internal/common"
	"github.com/pfisterer/openstack-management-api/internal/core/model"
)

// The history events of OpenStack credentials (application credentials of a person's robot twin): a person created or deleted one for the project. The entry's Reason holds the credential's id and name, never the secret.
const (
	EventOpenStackCredentialCreated = "openstack_credential_created"
	EventOpenStackCredentialDeleted = "openstack_credential_deleted"
)

// OpenStackCredentialProject is a project as OpenStack credentials see it.
type OpenStackCredentialProject struct {
	// ID is the project's node id (also when it was asked for by the id of one of its allocations), Name its name.
	ID, Name string
	// KeystoneProjectID is the project's ID at the provider.
	KeystoneProjectID string
	// Role is the role the person works with in the project: model.S3KeyRole (member) or model.CloudAccessRoleReader. Only OpenStackCredentialScope fills it.
	Role string
}

// OpenStackCredentialScope is the project for which the person with userEmail and userTokens (their effective tokens) may create OpenStack credentials: its owner or a member with role member or reader, directly or through a group among userTokens (model.CloudAccessHolder; a group token is matched exactly, as membership is), of a project that is active and has a project at provider. Anyone else is refused (ErrForbidden), whatever else they may do with the project: the managers of a paying budget do not work in the project. An inactive project, or one without a project at provider yet, is ErrConflict.
func (s *Service) OpenStackCredentialScope(id, provider, userEmail string, userTokens common.TokenList) (OpenStackCredentialProject, error) {
	ctx, cancel := s.newCtx()
	defer cancel()
	n, err := s.objectStorageProject(ctx, id)
	if err != nil {
		return OpenStackCredentialProject{}, err
	}
	tokens := common.NewTokenSet(userTokens)
	holds, role := model.CloudAccessHolder(*n, userEmail, func(group string) (bool, bool) { return tokens.Contains(group), true })
	if !holds {
		return OpenStackCredentialProject{}, errNoPermission
	}
	if !slices.Contains(model.ActiveStatuses, n.Status) {
		return OpenStackCredentialProject{}, refuse(common.ErrConflict, "OpenStack-Zugangsdaten gibt es nur für aktive Projekte.", "OpenStack credentials are only available for active projects.")
	}
	ks := n.Binding(provider).ExternalID
	if ks == "" {
		return OpenStackCredentialProject{}, refuse(common.ErrConflict, "Das Projekt ist in der Cloud noch nicht eingerichtet.", "The project is not set up in the cloud yet.")
	}
	return OpenStackCredentialProject{ID: n.ID, Name: nodeLabel(*n), KeystoneProjectID: ks, Role: role}, nil
}

// OpenStackCredentialProjects maps the ID at provider of every project that has one to the project, to name the credentials of a person's twin. It checks no permission: a credential names only the project it was made for.
func (s *Service) OpenStackCredentialProjects(provider string) (map[string]OpenStackCredentialProject, error) {
	ctx, cancel := s.newCtx()
	defer cancel()
	held, err := s.ProjectsByExternalID(ctx, provider)
	if err != nil {
		return nil, err
	}
	out := make(map[string]OpenStackCredentialProject, len(held))
	for ks, h := range held {
		out[ks] = OpenStackCredentialProject{ID: h.NodeID, Name: h.Name, KeystoneProjectID: ks}
	}
	return out, nil
}

// RecordOpenStackCredential writes that actor created or deleted (event: EventOpenStackCredentialCreated or EventOpenStackCredentialDeleted) the credential with credentialID and name into the history of the project id. It checks nothing else: the caller has done the step with the rights of OpenStackCredentialScope. Nothing of the secret ever gets here.
func (s *Service) RecordOpenStackCredential(id, event, credentialID, name string, actor model.Actor) error {
	if event != EventOpenStackCredentialCreated && event != EventOpenStackCredentialDeleted {
		return fmt.Errorf("record OpenStack credential: unknown event %q", event)
	}
	ctx, cancel := s.newCtx()
	defer cancel()
	found, err := s.store.UpdateNode(ctx, id, func(n *model.Node) error {
		entry := model.NewHistoryEntry(event, actor, n.Status)
		entry.Reason = new(credentialID + " " + name)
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
