package reconciler

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/gophercloud/gophercloud"
	"github.com/gophercloud/gophercloud/openstack/identity/v3/users"
	"github.com/pfisterer/openstack-management-api/internal/common"
	"github.com/pfisterer/openstack-management-api/internal/core/model"
	osclient "github.com/pfisterer/openstack-management-api/internal/provider/openstack/client"
)

// fakeTwins is a twinClient: persons are the Keystone users by name, domainOf the domain of a person (unset: the domain of every twin), calls records what was asked.
type fakeTwins struct {
	twins     map[string]osclient.Twin
	listErr   error
	persons   map[string]string
	domainOf  map[string]string
	lookupErr map[string]error
	mirrorErr map[string]error
	calls     []string
	mirrorRes osclient.MirrorResult
	creds     map[string][]osclient.AppCredential // twin user id -> credentials
	projects  map[string]map[string]bool          // twin user id -> projects with a role
	credsErr  map[string]error                    // twin user id
	projErr   map[string]error                    // twin user id
	delErr    map[string]error                    // credential id
}

func (f *fakeTwins) ListTwins() (map[string]osclient.Twin, error) {
	f.calls = append(f.calls, "list")
	return f.twins, f.listErr
}

func (f *fakeTwins) findByName(name string) (*users.User, error) {
	if err := f.lookupErr[name]; err != nil {
		return nil, err
	}
	id, ok := f.persons[name]
	if !ok {
		return nil, nil
	}
	return &users.User{ID: id, Name: name}, nil
}

func (f *fakeTwins) FindUserInDomain(name, domainID string) (*users.User, error) {
	if d, ok := f.domainOf[name]; ok && d != domainID {
		if err := f.lookupErr[name]; err != nil {
			return nil, err
		}
		return nil, nil
	}
	return f.findByName(name)
}

func (f *fakeTwins) ListAppCredentials(userID string) ([]osclient.AppCredential, error) {
	f.calls = append(f.calls, "listcreds:"+userID)
	return f.creds[userID], f.credsErr[userID]
}

func (f *fakeTwins) DeleteAppCredential(userID, id string) error {
	f.calls = append(f.calls, "delcred:"+userID+":"+id)
	return f.delErr[id]
}

func (f *fakeTwins) TwinProjectIDs(userID string) (map[string]bool, error) {
	f.calls = append(f.calls, "projects:"+userID)
	return f.projects[userID], f.projErr[userID]
}

func (f *fakeTwins) MirrorTwin(person *users.User, t osclient.Twin) (osclient.MirrorResult, error) {
	f.calls = append(f.calls, "mirror:"+person.ID+"->"+t.UserID)
	if err := f.mirrorErr[t.Email]; err != nil {
		return osclient.MirrorResult{}, err
	}
	return f.mirrorRes, nil
}

func (f *fakeTwins) DeleteTwin(t osclient.Twin) error {
	f.calls = append(f.calls, "delete:"+t.UserID)
	return nil
}

func twinReconciler(cfg Config, f *fakeTwins) *Reconciler {
	r := testReconciler(nil, cfg)
	r.twins = f
	return r
}

func twoTwins() *fakeTwins {
	return &fakeTwins{
		twins: map[string]osclient.Twin{
			"a@x.de": {UserID: "ta", Email: "a@x.de"},
			"b@x.de": {UserID: "tb", Email: "b@x.de"},
		},
		persons: map[string]string{"a@x.de": "pa", "b@x.de": "pb"},
	}
}

func TestTwinsAreMirroredOncePerPerson(t *testing.T) {
	f := twoTwins()
	r := twinReconciler(Config{Twins: true}, f)
	var res Counters
	r.loadTwins()
	r.mirrorTwins(&res, true)
	slices.Sort(f.calls)
	want := []string{"list", "listcreds:ta", "listcreds:tb", "mirror:pa->ta", "mirror:pb->tb"}
	if !slices.Equal(f.calls, want) {
		t.Errorf("calls %v, want %v", f.calls, want)
	}
	if res.TwinsMirrored != 2 || res.TwinsDeleted != 0 {
		t.Errorf("counters %+v", res)
	}
}

func TestTwinOfVanishedPersonIsDeleted(t *testing.T) {
	f := twoTwins()
	delete(f.persons, "b@x.de")
	r := twinReconciler(Config{Twins: true}, f)
	var res Counters
	r.loadTwins()
	r.mirrorTwins(&res, true)
	if !slices.Contains(f.calls, "delete:tb") || slices.Contains(f.calls, "mirror:pb->tb") {
		t.Errorf("calls %v", f.calls)
	}
	if res.TwinsDeleted != 1 || res.TwinsMirrored != 1 {
		t.Errorf("counters %+v", res)
	}
}

// A lookup that fails says nothing about the person: deleting then would take the credentials of somebody who is merely unreachable.
func TestFailingLookupNeverDeletesTheTwin(t *testing.T) {
	f := twoTwins()
	f.lookupErr = map[string]error{"b@x.de": errors.New("keystone down")}
	r := twinReconciler(Config{Twins: true}, f)
	var res Counters
	r.loadTwins()
	r.mirrorTwins(&res, true)
	for _, c := range f.calls {
		if c == "delete:tb" || c == "mirror:pb->tb" {
			t.Errorf("unexpected call %q", c)
		}
	}
	if res.TwinsDeleted != 0 || res.TwinsMirrored != 1 {
		t.Errorf("counters %+v", res)
	}
}

// The person is looked up in the twin's own domain: a namesake in another domain is somebody else, so the twin of a person gone from its domain is deleted, and a person still there keeps its twin.
func TestTwinPersonIsLookedUpInTheTwinsDomain(t *testing.T) {
	f := &fakeTwins{
		twins: map[string]osclient.Twin{
			"a@x.de": {UserID: "ta", Email: "a@x.de", DomainID: "default"},
			"b@x.de": {UserID: "tb", Email: "b@x.de", DomainID: "default"},
		},
		persons:  map[string]string{"a@x.de": "pa", "b@x.de": "pb"},
		domainOf: map[string]string{"a@x.de": "default", "b@x.de": "other"},
	}
	r := twinReconciler(Config{Twins: true}, f)
	var res Counters
	r.loadTwins()
	r.mirrorTwins(&res, true)
	if !slices.Contains(f.calls, "mirror:pa->ta") || slices.Contains(f.calls, "delete:ta") {
		t.Errorf("person in the twin's domain must keep its twin: calls %v", f.calls)
	}
	if !slices.Contains(f.calls, "delete:tb") || slices.Contains(f.calls, "mirror:pb->tb") {
		t.Errorf("namesake in another domain must not keep the twin: calls %v", f.calls)
	}
	if res.TwinsDeleted != 1 || res.TwinsMirrored != 1 {
		t.Errorf("counters %+v", res)
	}
}

func TestFailingMirrorDoesNotStopTheOthers(t *testing.T) {
	f := twoTwins()
	f.mirrorErr = map[string]error{"a@x.de": errors.New("boom")}
	r := twinReconciler(Config{Twins: true}, f)
	var res Counters
	r.loadTwins()
	r.mirrorTwins(&res, true)
	if !slices.Contains(f.calls, "mirror:pb->tb") || res.TwinsMirrored != 1 {
		t.Errorf("calls %v, counters %+v", f.calls, res)
	}
}

func TestNoTwinCallsWhenOffOrDryRun(t *testing.T) {
	for name, cfg := range map[string]Config{"off": {}, "dry run": {Twins: true, DryRun: true}} {
		f := twoTwins()
		r := twinReconciler(cfg, f)
		var res Counters
		r.loadTwins()
		r.mirrorTwins(&res, true)
		if len(f.calls) != 0 || res != (Counters{}) {
			t.Errorf("%s: calls %v, counters %+v", name, f.calls, res)
		}
	}
}

// Two passes without a change: the second reports nothing to do and neither deletes nor re-adds anything.
func TestTwinPhaseIsStableOverTwoPasses(t *testing.T) {
	f := twoTwins()
	r := twinReconciler(Config{Twins: true}, f)
	for range 2 {
		var res Counters
		r.loadTwins()
		r.mirrorTwins(&res, true)
		if res.TwinsMirrored != 2 || res.TwinsDeleted != 0 {
			t.Errorf("counters %+v", res)
		}
	}
	for _, c := range f.calls {
		if c[:4] == "dele" {
			t.Errorf("unexpected %q", c)
		}
	}
}

type fakeRemover struct{ removed []string }

func (f *fakeRemover) RemoveUserFromGroup(_, userID string) error {
	f.removed = append(f.removed, userID)
	return nil
}

func set(ids ...string) map[string]struct{} {
	m := map[string]struct{}{}
	for _, id := range ids {
		m[id] = struct{}{}
	}
	return m
}

func TestGroupSyncLeavesTwinsAlone(t *testing.T) {
	r := twinReconciler(Config{Twins: true}, twoTwins())
	r.loadTwins()
	rm := &fakeRemover{}
	r.removeStaleGroupMembers(rm, "g1", "managed-x", set("pa", "ta", "stranger"), set("pa"))
	if !slices.Equal(rm.removed, []string{"stranger"}) {
		t.Errorf("removed %v, want only the stranger", rm.removed)
	}
}

// Without the twin list a twin cannot be told from a stranger, so nobody is removed this pass.
func TestGroupSyncRemovesNobodyWhenTwinsCouldNotBeListed(t *testing.T) {
	f := twoTwins()
	f.listErr = errors.New("keystone down")
	r := twinReconciler(Config{Twins: true}, f)
	r.loadTwins()
	var res Counters
	r.mirrorTwins(&res, true)
	rm := &fakeRemover{}
	r.removeStaleGroupMembers(rm, "g1", "managed-x", set("pa", "ta", "stranger"), set("pa"))
	if len(rm.removed) != 0 {
		t.Errorf("removed %v, want nobody", rm.removed)
	}
	if len(f.calls) != 1 || res != (Counters{}) {
		t.Errorf("twin phase should be skipped: calls %v, counters %+v", f.calls, res)
	}
}

// With twins off the group sync behaves as before.
func TestGroupSyncRemovesStrangersWithTwinsOff(t *testing.T) {
	r := twinReconciler(Config{}, twoTwins())
	r.loadTwins()
	rm := &fakeRemover{}
	r.removeStaleGroupMembers(rm, "g1", "managed-x", set("pa", "stranger"), set("pa"))
	if !slices.Equal(rm.removed, []string{"stranger"}) {
		t.Errorf("removed %v", rm.removed)
	}
}

func credsFor(ids ...string) []osclient.AppCredential {
	var out []osclient.AppCredential
	for _, id := range ids {
		out = append(out, osclient.AppCredential{ID: "c-" + id, ProjectID: id})
	}
	return out
}

func deletedCreds(f *fakeTwins) []string {
	var out []string
	for _, c := range f.calls {
		if strings.HasPrefix(c, "delcred:") {
			out = append(out, c)
		}
	}
	return out
}

func runTwinPhase(f *fakeTwins) Counters {
	r := twinReconciler(Config{Twins: true}, f)
	var res Counters
	r.loadTwins()
	r.mirrorTwins(&res, true)
	return res
}

func TestCredentialOfAProjectWithoutRolePruned(t *testing.T) {
	f := twoTwins()
	delete(f.twins, "b@x.de")
	f.creds = map[string][]osclient.AppCredential{"ta": append(credsFor("A", "B"), osclient.AppCredential{ID: "c-none"})}
	f.projects = map[string]map[string]bool{"ta": {"A": true}}
	res := runTwinPhase(f)
	if got := deletedCreds(f); !slices.Equal(got, []string{"delcred:ta:c-B"}) {
		t.Errorf("deleted %v", got)
	}
	if res.TwinCredentialsPruned != 1 {
		t.Errorf("counters %+v", res)
	}
}

func TestNoPruneWhenAssignmentListingFails(t *testing.T) {
	f := twoTwins()
	f.creds = map[string][]osclient.AppCredential{"ta": credsFor("B")}
	f.projErr = map[string]error{"ta": errors.New("boom")}
	res := runTwinPhase(f)
	if got := deletedCreds(f); len(got) != 0 || res.TwinCredentialsPruned != 0 || res.TwinsMirrored != 2 {
		t.Errorf("deleted %v, counters %+v", got, res)
	}
}

func TestNoPruneWhenCredentialListingFailsOthersStillProcessed(t *testing.T) {
	f := twoTwins()
	f.credsErr = map[string]error{"ta": errors.New("boom")}
	f.creds = map[string][]osclient.AppCredential{"tb": credsFor("B")}
	f.projects = map[string]map[string]bool{"ta": {}, "tb": {}}
	res := runTwinPhase(f)
	if got := deletedCreds(f); !slices.Equal(got, []string{"delcred:tb:c-B"}) {
		t.Errorf("deleted %v", got)
	}
	if res.TwinCredentialsPruned != 1 || res.TwinsMirrored != 2 {
		t.Errorf("counters %+v", res)
	}
}

func TestNoPruneWhenMirrorFails(t *testing.T) {
	f := twoTwins()
	f.mirrorErr = map[string]error{"a@x.de": errors.New("boom")}
	f.creds = map[string][]osclient.AppCredential{"ta": credsFor("B")}
	f.projects = map[string]map[string]bool{"ta": {}}
	runTwinPhase(f)
	for _, c := range f.calls {
		if strings.HasSuffix(c, ":ta") || strings.Contains(c, ":ta:") {
			if strings.HasPrefix(c, "listcreds") || strings.HasPrefix(c, "projects") || strings.HasPrefix(c, "delcred") {
				t.Errorf("unexpected call %q", c)
			}
		}
	}
}

func TestFailingCredentialDeleteDoesNotStopTheOthers(t *testing.T) {
	f := twoTwins()
	delete(f.twins, "b@x.de")
	f.creds = map[string][]osclient.AppCredential{"ta": credsFor("B", "C")}
	f.projects = map[string]map[string]bool{"ta": {}}
	f.delErr = map[string]error{"c-B": errors.New("boom")}
	res := runTwinPhase(f)
	if got := deletedCreds(f); len(got) != 2 {
		t.Errorf("deleted %v", got)
	}
	if res.TwinCredentialsPruned != 1 {
		t.Errorf("counters %+v", res)
	}
}

func TestNoPruneCallsForVanishedPerson(t *testing.T) {
	f := twoTwins()
	delete(f.persons, "b@x.de")
	f.creds = map[string][]osclient.AppCredential{"tb": credsFor("B")}
	runTwinPhase(f)
	for _, c := range f.calls {
		if c == "listcreds:tb" || c == "projects:tb" || strings.HasPrefix(c, "delcred:tb") {
			t.Errorf("unexpected call %q", c)
		}
	}
}

// A pass in which a group answer is unknown (a bad import emptied a group) must not delete credentials irreversibly: the twin is mirrored all the same.
func TestNoPruneInAPassWithUncertainMembership(t *testing.T) {
	f := twoTwins()
	f.creds = map[string][]osclient.AppCredential{"ta": credsFor("B")}
	f.projects = map[string]map[string]bool{"ta": {}}
	r := twinReconciler(Config{Twins: true}, f)
	var res Counters
	r.loadTwins()
	r.mirrorTwins(&res, false)
	if got := deletedCreds(f); len(got) != 0 || res.TwinCredentialsPruned != 0 || res.TwinsMirrored != 2 {
		t.Errorf("deleted %v, counters %+v", got, res)
	}
	for _, c := range f.calls {
		if strings.HasPrefix(c, "listcreds") || strings.HasPrefix(c, "projects") {
			t.Errorf("unexpected call %q", c)
		}
	}
}

func TestMembershipCertain(t *testing.T) {
	leaf := func(groups ...string) model.Node {
		var list []common.AuthorizedUser
		for _, g := range groups {
			list = append(list, common.AuthorizedUser{Token: g})
		}
		return model.Node{AuthorizedUsers: list}
	}
	known := map[string]map[string]struct{}{"group:a": {}}
	r := twinReconciler(Config{Twins: true}, twoTwins())
	if !r.membershipCertain([]model.Node{leaf("x@y.de")}, nil, nil) {
		t.Error("no group tokens: certain")
	}
	if r.membershipCertain([]model.Node{leaf("group:a")}, known, nil) {
		t.Error("group tokens without a role provider: uncertain")
	}
	r.roleProvider = groupUsers{}
	if !r.membershipCertain([]model.Node{leaf("group:a")}, known, nil) {
		t.Error("all answers known: certain")
	}
	if r.membershipCertain([]model.Node{leaf("group:a", "group:b")}, known, nil) {
		t.Error("answer for group:b missing: uncertain")
	}
}

func TestPruneCountsNotFoundDeleteAsSuccess(t *testing.T) {
	f := twoTwins()
	delete(f.twins, "b@x.de")
	f.creds = map[string][]osclient.AppCredential{"ta": credsFor("B")}
	f.projects = map[string]map[string]bool{"ta": {}}
	f.delErr = map[string]error{"c-B": fmt.Errorf("delete: %w", gophercloud.ErrDefault404{})}
	if res := runTwinPhase(f); res.TwinCredentialsPruned != 1 {
		t.Errorf("counters %+v", res)
	}
}
