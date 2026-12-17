package osclient

import (
	"errors"
	"fmt"

	"github.com/gophercloud/gophercloud"
	"github.com/gophercloud/gophercloud/openstack/identity/v3/extensions/ec2credentials"
	"github.com/gophercloud/gophercloud/pagination"
)

// EC2Credential is a Keystone EC2 credential, the S3 key pair of the object storage. Secret is only filled by CreateEC2Credential; a listing returns it from Keystone too, but ListEC2Credentials drops it so that it cannot travel further by accident.
type EC2Credential struct {
	Access    string
	Secret    string
	ProjectID string
	UserID    string
}

// EC2Credentials is the part of the client that handles S3 keys, so that the REST layer and the reconciler can be tested with a fake.
type EC2Credentials interface {
	ListEC2Credentials(userID, projectID string) ([]EC2Credential, error)
	CreateEC2Credential(userID, projectID string) (EC2Credential, error)
	DeleteEC2Credential(userID, access string) error
	RevokeEC2Credentials(userID, projectID string) (int, error)
}

var _ EC2Credentials = (*OpenStackClient)(nil)

// ec2Svc is the identity client for the EC2 calls: the project-scoped one where there is one. Keystone allows identity:ec2_* only to tokens scoped to a project or the system (their scope types; a policy file cannot widen them), so the domain-scoped token of the service user gets 403 even with the role admin, while its token for the scope parent, where admin is inherited, may manage the keys of anyone.
func (c *OpenStackClient) ec2Svc() *gophercloud.ServiceClient {
	if s := c.projectScoped.Load(); s != nil && s.identity != nil {
		return s.identity
	}
	return c.Identity
}

// ListEC2Credentials returns the user's EC2 credentials of one project, without their secrets. Credentials of the user's other projects are not returned.
func (c *OpenStackClient) ListEC2Credentials(userID, projectID string) ([]EC2Credential, error) {
	var out []EC2Credential
	err := ec2credentials.List(c.ec2Svc(), userID).EachPage(func(page pagination.Page) (bool, error) {
		list, err := ec2credentials.ExtractCredentials(page)
		if err != nil {
			return false, err
		}
		for _, cr := range list {
			if cr.TenantID == projectID {
				out = append(out, EC2Credential{Access: cr.Access, ProjectID: cr.TenantID, UserID: userID})
			}
		}
		return true, nil
	})
	if err != nil {
		return nil, fmt.Errorf("list EC2 credentials of user %s: %w", userID, err)
	}
	return out, nil
}

// CreateEC2Credential creates an EC2 credential for the user in the project and returns it with its secret, the only time the secret is available to the portal's caller.
func (c *OpenStackClient) CreateEC2Credential(userID, projectID string) (EC2Credential, error) {
	cr, err := ec2credentials.Create(c.ec2Svc(), userID, ec2credentials.CreateOpts{TenantID: projectID}).Extract()
	if err != nil {
		return EC2Credential{}, fmt.Errorf("create EC2 credential for user %s: %w", userID, err)
	}
	return EC2Credential{Access: cr.Access, Secret: cr.Secret, ProjectID: cr.TenantID, UserID: cr.UserID}, nil
}

// DeleteEC2Credential deletes the user's EC2 credential with the given access key. A credential Keystone does not have (any more) is an error that IsNotFound recognises.
func (c *OpenStackClient) DeleteEC2Credential(userID, access string) error {
	if err := ec2credentials.Delete(c.ec2Svc(), userID, access).ExtractErr(); err != nil {
		return fmt.Errorf("delete EC2 credential of user %s: %w", userID, err)
	}
	return nil
}

// IsNotFound reports whether err, also wrapped, is Keystone's 404: what was to be deleted is not there (any more). For whoever takes a key back, that is as good as deleted.
func IsNotFound(err error) bool {
	var notFound gophercloud.ErrDefault404
	return errors.As(err, &notFound)
}

// RevokeEC2Credentials deletes all EC2 credentials of the user in the project and returns how many it deleted. It goes on after a failed delete and returns the first error, so that one failure does not keep the other keys alive; nothing retries it later. Only the project's credentials are touched; those of other projects stay.
func (c *OpenStackClient) RevokeEC2Credentials(userID, projectID string) (int, error) {
	list, err := c.ListEC2Credentials(userID, projectID)
	if err != nil {
		return 0, err
	}
	deleted := 0
	var first error
	for _, cr := range list {
		if err := c.DeleteEC2Credential(userID, cr.Access); err != nil {
			if first == nil {
				first = err
			}
			continue
		}
		deleted++
	}
	return deleted, first
}

// revokeAfterRemoval revokes a person's S3 keys of the project right after they lost their right to hold them, so that they go at once and not only at the next pass. A failure is logged and not retried here: once the role is gone the member sync no longer sees the person in this project, and Keystone cannot list credentials per project. Keys created in the portal are remembered on the project's binding, and the reconciler's sweep (sweepS3Keys) takes those back on a later pass; one created elsewhere and left behind stays, the RGW rejects it without the role, and it only works again if the person is taken into the project again, which is accepted on purpose. The sync of the members does not stop for it, and the log names the user and the project and never a secret.
func (c *OpenStackClient) revokeAfterRemoval(userID, projectID string) {
	n, err := c.RevokeEC2Credentials(userID, projectID)
	if err != nil {
		c.log.Warnw("Could not revoke EC2 credentials", "user_id", userID, "project_id", projectID, "revoked", n, "error", err)
		return
	}
	if n > 0 {
		c.log.Infow("Revoked EC2 credentials", "user_id", userID, "project_id", projectID, "revoked", n)
	}
}
