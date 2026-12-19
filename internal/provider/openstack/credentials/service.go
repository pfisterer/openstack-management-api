// Package credentials issues Keystone application credentials of a person's robot twin for one or more projects and renders them as clouds.yaml.
package credentials

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/gophercloud/gophercloud/openstack/identity/v3/users"
	"github.com/pfisterer/cloud-self-service-golib/msg"
	"go.uber.org/zap"

	osclient "github.com/pfisterer/openstack-management-api/internal/provider/openstack/client"
)

var (
	// ErrTTL means the requested lifetime is missing although one is required, not positive, or longer than MaxTTL.
	ErrTTL = errors.New("invalid credential lifetime")
	// ErrNotFound means the credential does not exist or does not belong to the person's twin.
	ErrNotFound = errors.New("credential not found")
	// ErrNoAccount means the person has no Keystone account yet, so there is no twin to issue for; it is not what the person can fix, but it goes away once they are a member of a project and the reconciler has run.
	ErrNoAccount = errors.New("no OpenStack account yet")
)

// Keystone is the part of the Keystone client the service needs.
type Keystone interface {
	EnsureTwin(person *users.User, email, password string) (osclient.Twin, error)
	SetTwinPassword(userID, password string) error
	FindPerson(email string) (*users.User, error)
	MirrorTwin(person *users.User, twin osclient.Twin) (osclient.MirrorResult, error)
	OpenTwinSession(twin osclient.Twin, password, projectID string) (osclient.TwinSession, error)
	ListTwins() (map[string]osclient.Twin, error)
	ListAppCredentials(userID string) ([]osclient.AppCredential, error)
	DeleteAppCredential(userID, id string) error
}

var _ Keystone = (*osclient.OpenStackClient)(nil)

const (
	// DescriptionPrefix starts the Keystone description of a credential made in the portal or by API.
	DescriptionPrefix = "Self-Service: "
	// EphemeralDescriptionPrefix starts the Keystone description of a short-lived credential of a tool run (OpenTofu): it marks the credential as ephemeral, so that it is not recorded in the project history, neither its creation nor its deletion.
	EphemeralDescriptionPrefix = "Self-Service (OpenTofu): "
)

// IsEphemeral tells whether a credential with this Keystone description was created as ephemeral (see EphemeralDescriptionPrefix).
func IsEphemeral(description string) bool {
	return strings.HasPrefix(description, EphemeralDescriptionPrefix)
}

// Project is a project a credential is issued for: the node id in the self-service, its name and the Keystone project id.
type Project struct {
	NodeID, Name, KeystoneProjectID string
}

// Issued is one created credential with the project it belongs to and its key in clouds.yaml.
type Issued struct {
	Project    Project
	Credential osclient.AppCredential
	CloudName  string
}

// Service issues, lists and deletes application credentials of robot twins. MaxTTL 0 allows credentials that never expire.
type Service struct {
	KS          Keystone
	PasswordKey []byte
	AuthURL     string
	Region      string
	MaxTTL      time.Duration
	Log         *zap.SugaredLogger
}

func (s *Service) warn(msg string, kv ...any) {
	if s.Log != nil {
		s.Log.Warnw(msg, kv...)
	}
}

func (s *Service) expiry(ttl *time.Duration) (*time.Time, error) {
	if ttl == nil {
		if s.MaxTTL > 0 {
			return nil, fmt.Errorf("%w: a lifetime is required (at most %s)", ErrTTL, s.MaxTTL)
		}
		return nil, nil
	}
	if *ttl <= 0 {
		return nil, fmt.Errorf("%w: must be positive", ErrTTL)
	}
	if s.MaxTTL > 0 && *ttl > s.MaxTTL {
		return nil, fmt.Errorf("%w: at most %s", ErrTTL, s.MaxTTL)
	}
	t := time.Now().UTC().Add(*ttl)
	return &t, nil
}

func randomSuffix() (string, error) {
	b := make([]byte, 3)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// Issue creates one application credential per project for the twin of the person (created and mirrored first) and returns them with the clouds.yaml; ephemeral marks their Keystone description (IsEphemeral). When one project fails, the credentials already created are deleted and no clouds.yaml is returned.
func (s *Service) Issue(email string, projects []Project, name string, ttl *time.Duration, ephemeral bool) ([]Issued, string, error) {
	expires, err := s.expiry(ttl)
	if err != nil {
		return nil, "", err
	}
	person, err := s.KS.FindPerson(email)
	if err != nil {
		return nil, "", fmt.Errorf("look up account: %w", err)
	}
	if person == nil {
		return nil, "", msg.Wrap(ErrNoAccount, msg.T("Konto in OpenStack noch nicht eingerichtet", "OpenStack account not set up yet"))
	}
	password := osclient.TwinPassword(s.PasswordKey, email)
	twin, err := s.KS.EnsureTwin(person, email, password)
	if err != nil {
		return nil, "", fmt.Errorf("ensure twin: %w", err)
	}
	if _, err := s.KS.MirrorTwin(person, twin); err != nil {
		return nil, "", fmt.Errorf("mirror twin: %w", err)
	}
	var issued []Issued
	taken := map[string]bool{}
	for _, p := range projects {
		cred, err := s.issueOne(twin, password, email, p, name, expires, ephemeral)
		if err != nil {
			s.rollback(twin, issued)
			return nil, "", err
		}
		issued = append(issued, Issued{Project: p, Credential: cred, CloudName: CloudName(p.Name, taken)})
	}
	out, err := CloudsYAML(s.AuthURL, s.Region, issued)
	if err != nil {
		s.rollback(twin, issued)
		return nil, "", err
	}
	return issued, out, nil
}

func (s *Service) issueOne(twin osclient.Twin, password, email string, p Project, name string, expires *time.Time, ephemeral bool) (osclient.AppCredential, error) {
	sess, err := s.KS.OpenTwinSession(twin, password, p.KeystoneProjectID)
	if errors.Is(err, osclient.ErrTwinAuth) {
		if err := s.KS.SetTwinPassword(twin.UserID, password); err != nil {
			return osclient.AppCredential{}, fmt.Errorf("reset twin password: %w", err)
		}
		sess, err = s.KS.OpenTwinSession(twin, password, p.KeystoneProjectID)
	}
	if err != nil {
		return osclient.AppCredential{}, fmt.Errorf("open session for project %q: %w", p.Name, err)
	}
	suffix, err := randomSuffix()
	if err != nil {
		return osclient.AppCredential{}, fmt.Errorf("random suffix: %w", err)
	}
	prefix := DescriptionPrefix
	if ephemeral {
		prefix = EphemeralDescriptionPrefix
	}
	cred, err := sess.CreateAppCredential(name+" #"+suffix, fmt.Sprintf("%s%s (%s, Projekt %s)", prefix, name, email, p.NodeID), expires)
	if err != nil {
		return osclient.AppCredential{}, fmt.Errorf("create credential for project %q: %w", p.Name, err)
	}
	return cred, nil
}

func (s *Service) rollback(twin osclient.Twin, issued []Issued) {
	for _, i := range issued {
		if err := s.KS.DeleteAppCredential(twin.UserID, i.Credential.ID); err != nil {
			s.warn("Could not delete credential after failed issue", "credentialId", i.Credential.ID, "error", err)
		}
	}
}

func (s *Service) findTwin(email string) (osclient.Twin, bool, error) {
	twins, err := s.KS.ListTwins()
	if err != nil {
		return osclient.Twin{}, false, fmt.Errorf("list twins: %w", err)
	}
	t, ok := twins[strings.ToLower(strings.TrimSpace(email))]
	return t, ok, nil
}

// List returns the credentials of the person's twin; it is empty when there is no twin, which List never creates.
func (s *Service) List(email string) ([]osclient.AppCredential, error) {
	twin, ok, err := s.findTwin(email)
	if err != nil || !ok {
		return nil, err
	}
	return s.KS.ListAppCredentials(twin.UserID)
}

// Delete removes a credential of the person's twin; any other id yields ErrNotFound.
func (s *Service) Delete(email, id string) error {
	twin, ok, err := s.findTwin(email)
	if err != nil {
		return err
	}
	if !ok {
		return ErrNotFound
	}
	creds, err := s.KS.ListAppCredentials(twin.UserID)
	if err != nil {
		return err
	}
	for _, c := range creds {
		if c.ID == id {
			if err := s.KS.DeleteAppCredential(twin.UserID, id); err != nil {
				if osclient.IsNotFound(err) {
					return ErrNotFound
				}
				return err
			}
			return nil
		}
	}
	return ErrNotFound
}
