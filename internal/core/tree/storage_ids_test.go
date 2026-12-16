package tree

import (
	"slices"
	"testing"

	"github.com/pfisterer/openstack-management-api/internal/common"
)

// Object storage is held by an archived project like block storage, so the archive charge covers it; it is a second entry next to the block storage, not the same one.
func TestStorageIDs_IncludesObjectStorage(t *testing.T) {
	s := &Service{catalog: common.StaticCatalog{
		{ID: "cores", Accounts: common.AccountsCores},
		{ID: "storage", Accounts: common.AccountsStorage},
		{ID: "object-gb", Accounts: common.AccountsObjectStorage},
	}}
	got := s.storageIDs()
	if !slices.Equal(got, []string{"storage", "object-gb"}) {
		t.Fatalf("storageIDs = %v", got)
	}
}
