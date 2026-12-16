package reconciler

import (
	"context"
	"strings"

	"github.com/pfisterer/openstack-management-api/internal/core/model"
	osclient "github.com/pfisterer/openstack-management-api/internal/provider/openstack/client"
)

// normalizeEmail is how emails are compared when deciding who holds an S3 key: without case and surrounding space.
func normalizeEmail(email string) string { return strings.ToLower(strings.TrimSpace(email)) }

// sweepS3Keys takes back the S3 keys the leaf's binding remembers (Binding.S3Keys) from people who may no longer hold them, on every pass: so a key goes also when the person left through a group, which the member sync never sees, and when the immediate revocation on removal (revokeAfterRemoval) failed. Only remembered keys are touched, never a key in Keystone the binding does not list.
//
// Of an active project a key stays with whoever model.S3KeyHolder says holds it, and also where that is unknown: groupMembers is the role provider's answer per group token from this pass's group sync (syncGroups), and a group missing from it is unknown, so nothing that depends on it is taken. Of a released or archived project nobody holds a key, and every one is taken without asking.
//
// A key is deleted in Keystone and then dropped from the binding, with an entry in the history (TreeSync.RemoveS3Key). A 404 means it is gone already and is dropped all the same; any other failure is logged with node, user and access key, and the binding keeps the key for the next pass. A dry run only logs and counts.
func (r *Reconciler) sweepS3Keys(ctx context.Context, leaf model.Node, groupMembers map[string]map[string]struct{}, res *Counters) {
	keys := leaf.Binding(osclient.Provider).S3Keys
	if len(keys) == 0 {
		return
	}
	retired := model.IsRetiredStatus(leaf.Status)
	for _, key := range keys {
		if !retired {
			email := normalizeEmail(key.Email)
			holds, known := model.S3KeyHolder(leaf, email, func(group string) (bool, bool) {
				members, ok := groupMembers[group]
				if !ok {
					return false, false
				}
				_, in := members[email]
				return in, true
			})
			if holds || !known {
				continue
			}
		}
		log := r.log.With("node_id", leaf.ID, "user_id", key.UserID, "access", key.Access, "retired", retired)
		if r.cfg.DryRun {
			log.Infow("Dry run: would take back an S3 key its holder may no longer hold")
			res.S3KeysRevoked++
			continue
		}
		if r.ec2 == nil {
			return
		}
		if err := r.ec2.DeleteEC2Credential(key.UserID, key.Access); err != nil && !osclient.IsNotFound(err) {
			log.Warnw("Could not take back an S3 key its holder may no longer hold, trying again next pass", "error", err)
			continue
		}
		if err := r.nodes.RemoveS3Key(ctx, leaf.ID, key.Access); err != nil {
			log.Warnw("S3 key taken back, but the project still remembers it", "error", err)
			continue
		}
		res.S3KeysRevoked++
		log.Infow("Took back an S3 key its holder may no longer hold")
	}
}
