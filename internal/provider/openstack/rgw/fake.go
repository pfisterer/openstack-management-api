package rgw

import (
	"context"
	"sync"
)

// FakeUser is one user of the Fake: what it stores, its buckets, and the quota last set (QuotaBytes < 0 = off).
type FakeUser struct {
	Usage      Usage
	Buckets    []Bucket
	QuotaBytes int64
}

// QuotaCall is one call of SetUserQuota on the Fake.
type QuotaCall struct {
	UID      string
	MaxBytes int64
}

// Fake is an in-memory Admin for tests of other packages: a user exists once it is in Users, any other is ErrNoSuchUser. Err, if set, is returned by every call instead.
type Fake struct {
	mu         sync.Mutex
	Users      map[string]*FakeUser
	QuotaCalls []QuotaCall
	Err        error
}

// NewFake is an empty Fake.
func NewFake() *Fake { return &Fake{Users: map[string]*FakeUser{}} }

func (f *Fake) user(uid string) (*FakeUser, error) {
	if f.Err != nil {
		return nil, f.Err
	}
	u, ok := f.Users[uid]
	if !ok {
		return nil, ErrNoSuchUser
	}
	return u, nil
}

func (f *Fake) SetUserQuota(_ context.Context, uid string, maxBytes int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.QuotaCalls = append(f.QuotaCalls, QuotaCall{UID: uid, MaxBytes: maxBytes})
	u, err := f.user(uid)
	if err != nil {
		return err
	}
	u.QuotaBytes = maxBytes
	return nil
}

func (f *Fake) UserStats(_ context.Context, uid string) (Usage, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	u, err := f.user(uid)
	if err != nil {
		return Usage{}, err
	}
	return u.Usage, nil
}

func (f *Fake) UserBuckets(_ context.Context, uid string) ([]Bucket, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	u, err := f.user(uid)
	if err != nil {
		return nil, err
	}
	return append([]Bucket(nil), u.Buckets...), nil
}
