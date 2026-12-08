package nodestore

import (
	"context"
	"os"
	"testing"

	"github.com/pfisterer/openstack-management-api/internal/core/model"
	"go.uber.org/zap"
)

// A person's marks, the same in both stores (Postgres only with OSMGT_TEST_POSTGRES_DSN set): set twice is set once, removed is gone, another person or mark is not touched, and seeding the nodes leaves them.
func TestPersonMarks_Memory(t *testing.T) {
	testPersonMarks(t, NewInMemoryStore(zap.NewNop().Sugar()))
}

func TestPersonMarks_Postgres(t *testing.T) {
	dsn := os.Getenv("OSMGT_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("OSMGT_TEST_POSTGRES_DSN not set")
	}
	s, err := NewPostgresStore(dsn, zap.NewNop().Sugar())
	if err != nil {
		t.Fatal(err)
	}
	_ = s.SetPersonMark(context.Background(), "user:a@x", MarkLLMDeclined, false)
	testPersonMarks(t, s)
}

func testPersonMarks(t *testing.T, s Store) {
	t.Helper()
	ctx := context.Background()
	has := func(person, mark string) bool {
		t.Helper()
		ok, err := s.HasPersonMark(ctx, person, mark)
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}
	if has("user:a@x", MarkLLMDeclined) {
		t.Fatal("marked before anything was set")
	}
	for range 2 {
		if err := s.SetPersonMark(ctx, "user:a@x", MarkLLMDeclined, true); err != nil {
			t.Fatal(err)
		}
	}
	if !has("user:a@x", MarkLLMDeclined) || has("user:b@x", MarkLLMDeclined) || has("user:a@x", "other") {
		t.Fatal("marks mixed up")
	}
	if err := s.Seed(ctx, nil, []model.Node{{ID: "root", Kind: model.KindBudget, Status: model.StatusApproved}}); err != nil {
		t.Fatal(err)
	}
	if !has("user:a@x", MarkLLMDeclined) {
		t.Fatal("seeding the nodes removed a mark")
	}
	for range 2 {
		if err := s.SetPersonMark(ctx, "user:a@x", MarkLLMDeclined, false); err != nil {
			t.Fatal(err)
		}
	}
	if has("user:a@x", MarkLLMDeclined) {
		t.Fatal("mark still set after removing it")
	}
}
