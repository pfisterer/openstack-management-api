package credentials

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/gophercloud/gophercloud"
	"github.com/gophercloud/gophercloud/openstack/identity/v3/users"

	osclient "github.com/pfisterer/openstack-management-api/internal/provider/openstack/client"
)

type fakeKS struct {
	person        *users.User
	twin          osclient.Twin
	twins         map[string]osclient.Twin
	creds         map[string][]osclient.AppCredential
	authFails     int
	failProject   string
	ensured       int
	mirrored      int
	pwSet         []string
	ensuredPw     string
	opened        []string
	deleted       []string
	deleteErr     error
	created       []osclient.AppCredential
	createdNames  []string
	createdDescs  []string
	createdExpiry []*time.Time
	lookedUp      []string
}

func (f *fakeKS) EnsureTwin(p *users.User, email, pw string) (osclient.Twin, error) {
	f.ensured++
	f.ensuredPw = pw
	return f.twin, nil
}
func (f *fakeKS) SetTwinPassword(id, pw string) error {
	f.pwSet = append(f.pwSet, id+":"+pw)
	return nil
}
func (f *fakeKS) FindPerson(email string) (*users.User, error) {
	f.lookedUp = append(f.lookedUp, email)
	return f.person, nil
}
func (f *fakeKS) MirrorTwin(*users.User, osclient.Twin) (osclient.MirrorResult, error) {
	f.mirrored++
	return osclient.MirrorResult{}, nil
}
func (f *fakeKS) OpenTwinSession(t osclient.Twin, pw, proj string) (osclient.TwinSession, error) {
	f.opened = append(f.opened, proj)
	if f.authFails > 0 {
		f.authFails--
		return nil, fmt.Errorf("open: %w", osclient.ErrTwinAuth)
	}
	return &fakeSession{f: f, project: proj}, nil
}
func (f *fakeKS) ListTwins() (map[string]osclient.Twin, error) { return f.twins, nil }
func (f *fakeKS) ListAppCredentials(u string) ([]osclient.AppCredential, error) {
	return f.creds[u], nil
}
func (f *fakeKS) DeleteAppCredential(u, id string) error {
	if f.deleteErr != nil {
		return f.deleteErr
	}
	f.deleted = append(f.deleted, u+":"+id)
	return nil
}

type fakeSession struct {
	f       *fakeKS
	project string
}

func (s *fakeSession) CreateAppCredential(name, desc string, exp *time.Time) (osclient.AppCredential, error) {
	if s.project == s.f.failProject {
		return osclient.AppCredential{}, errors.New("boom")
	}
	c := osclient.AppCredential{ID: "cred-" + s.project, Secret: "sec-" + s.project, ProjectID: s.project, ExpiresAt: exp}
	s.f.created = append(s.f.created, c)
	s.f.createdNames = append(s.f.createdNames, name)
	s.f.createdDescs = append(s.f.createdDescs, desc)
	s.f.createdExpiry = append(s.f.createdExpiry, exp)
	return c, nil
}

const mail = "a@dhbw.de"

func newSvc(f *fakeKS, max time.Duration) *Service {
	f.person = &users.User{ID: "p1", DomainID: "d1"}
	f.twin = osclient.Twin{UserID: "t1", Email: mail, DomainID: "d1"}
	return &Service{KS: f, PasswordKey: []byte("k"), AuthURL: "https://ks/v3", Region: "R", MaxTTL: max}
}

func projects(n ...string) []Project {
	var out []Project
	for _, x := range n {
		out = append(out, Project{NodeID: "node-" + x, Name: "Proj " + x, KeystoneProjectID: x})
	}
	return out
}

func TestIssueHappyPath(t *testing.T) {
	f := &fakeKS{}
	s := newSvc(f, 0)
	issued, out, err := s.Issue(mail, projects("p1", "p2"), "tofu", nil, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(issued) != 2 || f.ensured != 1 || f.mirrored != 1 || len(f.opened) != 2 {
		t.Fatalf("issued=%d ensured=%d mirrored=%d opened=%v", len(issued), f.ensured, f.mirrored, f.opened)
	}
	if f.ensuredPw != osclient.TwinPassword([]byte("k"), mail) {
		t.Fatal("wrong twin password")
	}
	for i, n := range f.createdNames {
		if len(n) != len("tofu #")+6 || !strings.HasPrefix(n, "tofu #") {
			t.Fatalf("name %q", n)
		}
		_ = i
	}
	if f.createdDescs[0] != "Self-Service: tofu (a@dhbw.de, Projekt node-p1)" {
		t.Fatalf("desc %q", f.createdDescs[0])
	}
	if f.createdExpiry[0] != nil {
		t.Fatal("expiry should be nil")
	}
	if issued[0].CloudName != "proj-p1" || !strings.Contains(out, "sec-p2") {
		t.Fatalf("out %s", out)
	}
}

// The person is looked up with FindPerson, which sees the person's domain; a plain lookup by name through the service's domain-scoped token found nobody on staging.
func TestIssueLooksThePersonUpWithFindPerson(t *testing.T) {
	f := &fakeKS{}
	s := newSvc(f, 0)
	if _, _, err := s.Issue(mail, projects("p1"), "tofu", nil, false); err != nil {
		t.Fatal(err)
	}
	if len(f.lookedUp) != 1 || f.lookedUp[0] != mail {
		t.Fatalf("looked up %v, want [%s]", f.lookedUp, mail)
	}
}

func TestIssuePersonMissing(t *testing.T) {
	f := &fakeKS{}
	s := newSvc(f, 0)
	f.person = nil
	_, out, err := s.Issue(mail, projects("p1"), "x", nil, false)
	if !errors.Is(err, ErrNoAccount) || !strings.Contains(err.Error(), "Konto in OpenStack noch nicht eingerichtet") || out != "" {
		t.Fatalf("err=%v", err)
	}
	if f.ensured != 0 || f.mirrored != 0 || len(f.opened) != 0 {
		t.Fatal("something was created")
	}
}

func TestIssueRetriesOnceAfterTwinAuth(t *testing.T) {
	f := &fakeKS{authFails: 1}
	s := newSvc(f, 0)
	if _, _, err := s.Issue(mail, projects("p1"), "x", nil, false); err != nil {
		t.Fatal(err)
	}
	if len(f.pwSet) != 1 || f.pwSet[0] != "t1:"+osclient.TwinPassword([]byte("k"), mail) || len(f.opened) != 2 {
		t.Fatalf("pwSet=%v opened=%v", f.pwSet, f.opened)
	}
}

func TestIssueTwinAuthTwiceFails(t *testing.T) {
	f := &fakeKS{authFails: 5}
	s := newSvc(f, 0)
	_, out, err := s.Issue(mail, projects("p1"), "x", nil, false)
	if !errors.Is(err, osclient.ErrTwinAuth) || out != "" || len(f.opened) != 2 || len(f.pwSet) != 1 {
		t.Fatalf("err=%v opened=%v pwSet=%v", err, f.opened, f.pwSet)
	}
}

func TestIssueRollsBack(t *testing.T) {
	f := &fakeKS{failProject: "p2"}
	s := newSvc(f, 0)
	issued, out, err := s.Issue(mail, projects("p1", "p2", "p3"), "x", nil, false)
	if err == nil || issued != nil || out != "" {
		t.Fatalf("err=%v", err)
	}
	if len(f.deleted) != 1 || f.deleted[0] != "t1:cred-p1" {
		t.Fatalf("deleted=%v", f.deleted)
	}
	if len(f.opened) != 2 {
		t.Fatalf("opened=%v", f.opened)
	}
}

func TestIssueTTL(t *testing.T) {
	d := func(h int) *time.Duration { x := time.Duration(h) * time.Hour; return &x }
	for name, tc := range map[string]struct {
		max time.Duration
		ttl *time.Duration
		ok  bool
	}{
		"nil unlimited":   {0, nil, true},
		"nil but max":     {720 * time.Hour, nil, false},
		"too long":        {720 * time.Hour, d(800), false},
		"zero":            {0, d(0), false},
		"negative":        {0, d(-1), false},
		"within":          {720 * time.Hour, d(24), true},
		"ttl when no max": {0, d(24), true},
	} {
		f := &fakeKS{}
		s := newSvc(f, tc.max)
		_, _, err := s.Issue(mail, projects("p1"), "x", tc.ttl, false)
		if tc.ok != (err == nil) || (!tc.ok && !errors.Is(err, ErrTTL)) {
			t.Fatalf("%s: err=%v", name, err)
		}
		if !tc.ok && f.ensured != 0 {
			t.Fatalf("%s: twin created", name)
		}
		if tc.ok && tc.ttl != nil && (f.createdExpiry[0] == nil || f.createdExpiry[0].Location() != time.UTC) {
			t.Fatalf("%s: expiry %v", name, f.createdExpiry[0])
		}
	}
}

func TestListWithoutTwinIsEmpty(t *testing.T) {
	f := &fakeKS{twins: map[string]osclient.Twin{}}
	s := newSvc(f, 0)
	got, err := s.List(mail)
	if err != nil || len(got) != 0 || f.ensured != 0 {
		t.Fatalf("got=%v err=%v", got, err)
	}
}

func TestListAndDelete(t *testing.T) {
	f := &fakeKS{
		twins: map[string]osclient.Twin{mail: {UserID: "t1", Email: mail}},
		creds: map[string][]osclient.AppCredential{"t1": {{ID: "mine"}}, "other": {{ID: "foreign"}}},
	}
	s := newSvc(f, 0)
	got, err := s.List("A@dhbw.de")
	if err != nil || len(got) != 1 || got[0].ID != "mine" {
		t.Fatalf("got=%v err=%v", got, err)
	}
	if err := s.Delete(mail, "foreign"); !errors.Is(err, ErrNotFound) || len(f.deleted) != 0 {
		t.Fatalf("err=%v deleted=%v", err, f.deleted)
	}
	if err := s.Delete(mail, "mine"); err != nil || len(f.deleted) != 1 || f.deleted[0] != "t1:mine" {
		t.Fatalf("err=%v deleted=%v", err, f.deleted)
	}
	if err := s.Delete("nobody@dhbw.de", "mine"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("err=%v", err)
	}
}

func TestDeleteKeystone404IsNotFound(t *testing.T) {
	f := &fakeKS{
		twins:     map[string]osclient.Twin{mail: {UserID: "t1", Email: mail}},
		creds:     map[string][]osclient.AppCredential{"t1": {{ID: "mine"}}},
		deleteErr: fmt.Errorf("delete: %w", gophercloud.ErrDefault404{}),
	}
	s := newSvc(f, 0)
	if err := s.Delete(mail, "mine"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("err=%v", err)
	}
}

func TestIssueEphemeralMarksDescription(t *testing.T) {
	f := &fakeKS{}
	s := newSvc(f, 0)
	if _, _, err := s.Issue(mail, projects("p1"), "tofu", nil, true); err != nil {
		t.Fatal(err)
	}
	if f.createdDescs[0] != "Self-Service (OpenTofu): tofu (a@dhbw.de, Projekt node-p1)" || !IsEphemeral(f.createdDescs[0]) {
		t.Fatalf("desc %q", f.createdDescs[0])
	}
	if IsEphemeral("Self-Service: tofu (a@dhbw.de, Projekt node-p1)") || IsEphemeral("") {
		t.Fatal("ordinary description counted as ephemeral")
	}
}
