package model

import "strings"

// S3Key is an S3 key the portal handed out in a project, as the project's binding of the provider remembers it: the access key, the Keystone user it belongs to, that person's email and when it was created (RFC3339). Never the secret. It is the portal's own record, for taking keys back from people who no longer may hold them, and appears in no node the API answers with.
type S3Key struct {
	Access    string `json:"access"`
	UserID    string `json:"user_id"`
	Email     string `json:"email"`
	CreatedAt string `json:"created_at"`
}

// S3KeyRole is the role of a member who may hold S3 keys of a project: the one that works in it. A reader only looks and gets none.
const S3KeyRole = "member"

// S3KeyHolder says whether the person with email may hold S3 keys of the project n: its owner, or a member with role S3KeyRole, directly (user:<email>) or through a group token, for which inGroup says whether the person is in it and whether that is known at all. Emails are compared without regard to case. The first hit holds (true, true); without one known is false when inGroup did not know for at least one group, so a caller that takes keys back leaves them where it cannot tell. An empty email holds nothing (false, true). The project's status does not count here: the callers check it.
func S3KeyHolder(n Node, email string, inGroup func(groupToken string) (member, known bool)) (holds, known bool) {
	email = strings.TrimSpace(email)
	if email == "" {
		return false, true
	}
	if strings.EqualFold(n.OwnerEmail(), email) {
		return true, true
	}
	user := "user:" + email
	known = true
	for _, au := range n.AuthorizedUsers {
		if au.Role != S3KeyRole {
			continue
		}
		if strings.EqualFold(au.Token, user) {
			return true, true
		}
		if strings.HasPrefix(au.Token, "group:") {
			member, ok := inGroup(au.Token)
			if member {
				return true, true
			}
			if !ok {
				known = false
			}
		}
	}
	return false, known
}

// HideS3Keys takes the remembered S3 keys (Binding.S3Keys) off n and the project it carries, for an answer of the API: they are the portal's own record and nobody's to read, not the owner's, not a member's, not a root admin's. Works on copies: nothing n shares with the store is changed.
func (n *Node) HideS3Keys() {
	for provider, b := range n.Bindings {
		if len(b.S3Keys) > 0 {
			n.EditBinding(provider, func(b *Binding) { b.S3Keys = nil })
		}
	}
	if n.Project != nil {
		p := *n.Project
		p.HideS3Keys()
		n.Project = &p
	}
}

// CloudAccessRoleReader is the role of a member who may hold OpenStack credentials but only reads.
const CloudAccessRoleReader = "reader"

// CloudAccessHolder says whether the person with email may hold OpenStack credentials of the project n and with which role: S3KeyHolder's owner and members with role S3KeyRole, who work as S3KeyRole, and members with role CloudAccessRoleReader, directly (user:<email>) or through a group token for which inGroup says whether the person is in it (what inGroup does not know counts as not a member). Where the person holds both roles, S3KeyRole wins. Emails are compared without regard to case. An empty email holds nothing. The project's status does not count here: the callers check it.
func CloudAccessHolder(n Node, email string, inGroup func(groupToken string) (member, known bool)) (holds bool, role string) {
	email = strings.TrimSpace(email)
	if email == "" {
		return false, ""
	}
	if strings.EqualFold(n.OwnerEmail(), email) {
		return true, S3KeyRole
	}
	user := "user:" + email
	reader := false
	for _, au := range n.AuthorizedUsers {
		if au.Role != S3KeyRole && au.Role != CloudAccessRoleReader {
			continue
		}
		in := strings.EqualFold(au.Token, user)
		if !in && strings.HasPrefix(au.Token, "group:") {
			in, _ = inGroup(au.Token)
		}
		switch {
		case in && au.Role == S3KeyRole:
			return true, S3KeyRole
		case in:
			reader = true
		}
	}
	if reader {
		return true, CloudAccessRoleReader
	}
	return false, ""
}
