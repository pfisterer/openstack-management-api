package model

import (
	"testing"

	"github.com/pfisterer/openstack-management-api/internal/common"
)

// groups answers inGroup from a fixed table: a group in member is one the person is in, a group in unknown one whose members could not be read; every question is counted.
type groups struct {
	member  map[string]bool
	unknown map[string]bool
	asked   []string
}

func (g *groups) inGroup(token string) (bool, bool) {
	g.asked = append(g.asked, token)
	if g.unknown[token] {
		return false, false
	}
	return g.member[token], true
}

func s3Project(users ...common.AuthorizedUser) Node {
	return Node{ID: "p", Kind: KindProject, Owner: "user:owner@x", AuthorizedUsers: users}
}

func TestS3KeyHolder(t *testing.T) {
	for _, tc := range []struct {
		name        string
		users       []common.AuthorizedUser
		email       string
		member      map[string]bool
		unknown     map[string]bool
		holds       bool
		known       bool
		noQuestions bool
	}{
		{name: "owner", email: "owner@x", holds: true, known: true},
		{name: "owner in another spelling", email: " Owner@X ", holds: true, known: true},
		{name: "direct member", users: []common.AuthorizedUser{{Token: "user:mem@x", Role: "member"}}, email: "mem@x", holds: true, known: true},
		{name: "direct member in another spelling", users: []common.AuthorizedUser{{Token: "user:Mem@x", Role: "member"}}, email: "MEM@X", holds: true, known: true},
		{name: "direct reader", users: []common.AuthorizedUser{{Token: "user:read@x", Role: "reader"}}, email: "read@x", holds: false, known: true},
		{name: "group member", users: []common.AuthorizedUser{{Token: "group:g", Role: "member"}}, email: "stud@x", member: map[string]bool{"group:g": true}, holds: true, known: true},
		{name: "not in the group", users: []common.AuthorizedUser{{Token: "group:g", Role: "member"}}, email: "stud@x", holds: false, known: true},
		{name: "group reader is not asked", users: []common.AuthorizedUser{{Token: "group:g", Role: "reader"}}, email: "stud@x", member: map[string]bool{"group:g": true}, holds: false, known: true, noQuestions: true},
		{name: "only an unknown group", users: []common.AuthorizedUser{{Token: "group:g", Role: "member"}}, email: "stud@x", unknown: map[string]bool{"group:g": true}, holds: false, known: false},
		{name: "unknown group and a direct member", users: []common.AuthorizedUser{{Token: "group:g", Role: "member"}, {Token: "user:stud@x", Role: "member"}}, email: "stud@x", unknown: map[string]bool{"group:g": true}, holds: true, known: true},
		{name: "no email", users: []common.AuthorizedUser{{Token: "group:g", Role: "member"}}, email: "", member: map[string]bool{"group:g": true}, holds: false, known: true, noQuestions: true},
		{name: "stranger", users: []common.AuthorizedUser{{Token: "user:mem@x", Role: "member"}}, email: "other@x", holds: false, known: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := &groups{member: tc.member, unknown: tc.unknown}
			holds, known := S3KeyHolder(s3Project(tc.users...), tc.email, g.inGroup)
			if holds != tc.holds || known != tc.known {
				t.Errorf("got (%v, %v), want (%v, %v)", holds, known, tc.holds, tc.known)
			}
			if tc.noQuestions && len(g.asked) > 0 {
				t.Errorf("asked about %v", g.asked)
			}
		})
	}
}

// HideS3Keys takes the keys off the node and the project it carries, and leaves the maps it shares with the stored node alone.
func TestHideS3Keys(t *testing.T) {
	keys := []S3Key{{Access: "AK1", UserID: "u", Email: "e@x", CreatedAt: "t"}}
	project := Node{ID: "p", Bindings: map[string]Binding{"openstack": {ExternalID: "ks", S3Keys: keys}}}
	alloc := Node{ID: "a", Kind: KindAllocation, Project: &project}
	view := project
	view.HideS3Keys()
	if b := view.Binding("openstack"); b.S3Keys != nil || b.ExternalID != "ks" {
		t.Errorf("view %+v", b)
	}
	if len(project.Binding("openstack").S3Keys) != 1 {
		t.Error("the shared map was written")
	}
	alloc.HideS3Keys()
	if alloc.Project.Binding("openstack").S3Keys != nil || len(project.Binding("openstack").S3Keys) != 1 {
		t.Error("the allocation's project")
	}
}

// CloudAccessHolder is S3KeyHolder with the role reader added, and says which role the person works with: the owner and a member work as member, a reader only reads, and member wins where both hold.
func TestCloudAccessHolder(t *testing.T) {
	for _, tc := range []struct {
		name   string
		users  []common.AuthorizedUser
		email  string
		member map[string]bool
		holds  bool
		role   string
	}{
		{name: "owner", email: "Owner@x", holds: true, role: "member"},
		{name: "direct member", users: []common.AuthorizedUser{{Token: "user:mem@x", Role: "member"}}, email: "mem@x", holds: true, role: "member"},
		{name: "direct reader", users: []common.AuthorizedUser{{Token: "user:read@x", Role: "reader"}}, email: "read@x", holds: true, role: "reader"},
		{name: "reader through a group", users: []common.AuthorizedUser{{Token: "group:g", Role: "reader"}}, email: "stud@x", member: map[string]bool{"group:g": true}, holds: true, role: "reader"},
		{name: "reader and member through a group", users: []common.AuthorizedUser{{Token: "user:x@x", Role: "reader"}, {Token: "group:g", Role: "member"}}, email: "x@x", member: map[string]bool{"group:g": true}, holds: true, role: "member"},
		{name: "not in the group", users: []common.AuthorizedUser{{Token: "group:g", Role: "reader"}}, email: "stud@x"},
		{name: "admin role holds nothing", users: []common.AuthorizedUser{{Token: "user:adm@x", Role: "admin"}}, email: "adm@x"},
		{name: "no email", email: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := &groups{member: tc.member}
			holds, role := CloudAccessHolder(s3Project(tc.users...), tc.email, g.inGroup)
			if holds != tc.holds || role != tc.role {
				t.Errorf("got (%v, %q), want (%v, %q)", holds, role, tc.holds, tc.role)
			}
		})
	}
}
