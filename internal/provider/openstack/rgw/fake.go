package rgw

import (
	"context"
	"errors"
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

// CreateCall is one call of CreateUser on the Fake.
type CreateCall struct {
	UID         string
	DisplayName string
}

// Fake is an in-memory Admin for tests of other packages: a user exists once it is in Users (CreateUser adds it), any other is ErrNoSuchUser. Err, if set, is returned by every call instead; CreateErr only by CreateUser.
type Fake struct {
	mu          sync.Mutex
	Users       map[string]*FakeUser
	QuotaCalls  []QuotaCall
	CreateCalls []CreateCall
	DeleteCalls []string
	Err         error
	CreateErr   error
}

// errFakeHasBuckets is the Fake's refusal to delete a user owning buckets, as RGW refuses it.
var errFakeHasBuckets = errors.New("rgw fake: user owns buckets")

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

func (f *Fake) CreateUser(_ context.Context, uid, displayName string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.CreateCalls = append(f.CreateCalls, CreateCall{UID: uid, DisplayName: displayName})
	if f.Err != nil {
		return f.Err
	}
	if f.CreateErr != nil {
		return f.CreateErr
	}
	if _, ok := f.Users[uid]; !ok {
		f.Users[uid] = &FakeUser{QuotaBytes: -1}
	}
	return nil
}

func (f *Fake) DeleteUser(_ context.Context, uid string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.DeleteCalls = append(f.DeleteCalls, uid)
	if f.Err != nil {
		return f.Err
	}
	if u, ok := f.Users[uid]; ok && len(u.Buckets) > 0 {
		return errFakeHasBuckets
	}
	delete(f.Users, uid)
	return nil
}
