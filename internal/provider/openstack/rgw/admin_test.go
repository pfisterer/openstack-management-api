package rgw

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func newTestAdmin(t *testing.T, h http.HandlerFunc) Admin {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return New(srv.URL, "AKIATEST", "secret-test-key", "DHBW-MA", srv.Client())
}

func TestSetUserQuotaSendsSignedPut(t *testing.T) {
	var got *http.Request
	a := newTestAdmin(t, func(w http.ResponseWriter, r *http.Request) {
		got = r.Clone(context.Background())
		w.WriteHeader(http.StatusOK)
	})
	if err := a.SetUserQuota(context.Background(), "proj1", 5<<30); err != nil {
		t.Fatal(err)
	}
	if got.Method != http.MethodPut || got.URL.Path != "/admin/user" {
		t.Fatalf("%s %s", got.Method, got.URL.Path)
	}
	q := got.URL.Query()
	if _, ok := q["quota"]; !ok || q.Get("uid") != "proj1" || q.Get("quota-type") != "user" || q.Get("max-size") != "5368709120" || q.Get("enabled") != "true" {
		t.Fatalf("query %v", q)
	}
	auth := got.Header.Get("Authorization")
	if !strings.HasPrefix(auth, "AWS4-HMAC-SHA256 ") || !strings.Contains(auth, "/DHBW-MA/s3/aws4_request") || !strings.Contains(auth, "Credential=AKIATEST/") {
		t.Fatalf("Authorization %q", auth)
	}
	// RGW takes a request as signed by the key only with the payload hash as a signed header (without it: 403 InvalidAccessKeyId, seen on newprod 17.12.2026).
	if got.Header.Get("X-Amz-Content-Sha256") != emptyPayloadHash || !strings.Contains(auth, "x-amz-content-sha256") {
		t.Fatalf("payload hash header %q, Authorization %q", got.Header.Get("X-Amz-Content-Sha256"), auth)
	}
	if strings.Contains(auth, "secret-test-key") {
		t.Fatal("secret in header")
	}
}

func TestSetUserQuotaNegativeDisables(t *testing.T) {
	var q map[string][]string
	a := newTestAdmin(t, func(w http.ResponseWriter, r *http.Request) { q = r.URL.Query() })
	if err := a.SetUserQuota(context.Background(), "p", -1); err != nil {
		t.Fatal(err)
	}
	if q["enabled"][0] != "false" {
		t.Fatalf("query %v", q)
	}
}

func TestSetUserQuotaZeroIsZeroBytes(t *testing.T) {
	var q map[string][]string
	a := newTestAdmin(t, func(w http.ResponseWriter, r *http.Request) { q = r.URL.Query() })
	if err := a.SetUserQuota(context.Background(), "p", 0); err != nil {
		t.Fatal(err)
	}
	if q["enabled"][0] != "true" || q["max-size"][0] != "0" {
		t.Fatalf("query %v", q)
	}
}

func TestUserStats(t *testing.T) {
	var got *http.Request
	a := newTestAdmin(t, func(w http.ResponseWriter, r *http.Request) {
		got = r.Clone(context.Background())
		w.Write([]byte(`{"user_id":"p","stats":{"size":10,"size_actual":4096,"num_objects":7}}`))
	})
	u, err := a.UserStats(context.Background(), "p")
	if err != nil {
		t.Fatal(err)
	}
	if u.Bytes != 4096 || u.Objects != 7 {
		t.Fatalf("%+v", u)
	}
	if got.Method != http.MethodGet || got.URL.Path != "/admin/user" || got.URL.Query().Get("uid") != "p" || got.URL.Query().Get("stats") != "true" {
		t.Fatalf("%s %s", got.Method, got.URL.String())
	}
	if !strings.HasPrefix(got.Header.Get("Authorization"), "AWS4-HMAC-SHA256 ") {
		t.Fatal("not signed")
	}
}

func TestUserBuckets(t *testing.T) {
	var got *http.Request
	a := newTestAdmin(t, func(w http.ResponseWriter, r *http.Request) {
		got = r.Clone(context.Background())
		w.Write([]byte(`[{"bucket":"a","usage":{"rgw.main":{"size_actual":8192,"num_objects":3}}},{"bucket":"empty","usage":{}}]`))
	})
	bs, err := a.UserBuckets(context.Background(), "p")
	if err != nil {
		t.Fatal(err)
	}
	if len(bs) != 2 || bs[0] != (Bucket{Name: "a", Bytes: 8192, Objects: 3}) || bs[1] != (Bucket{Name: "empty"}) {
		t.Fatalf("%+v", bs)
	}
	if got.URL.Path != "/admin/bucket" || got.URL.Query().Get("uid") != "p" || got.URL.Query().Get("stats") != "true" {
		t.Fatalf("%s", got.URL.String())
	}
}

func TestNoSuchUser(t *testing.T) {
	a := newTestAdmin(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		w.Write([]byte(`{"Code":"NoSuchUser"}`))
	})
	ctx := context.Background()
	if _, err := a.UserStats(ctx, "p"); !errors.Is(err, ErrNoSuchUser) {
		t.Fatalf("UserStats: %v", err)
	}
	if _, err := a.UserBuckets(ctx, "p"); !errors.Is(err, ErrNoSuchUser) {
		t.Fatalf("UserBuckets: %v", err)
	}
	if err := a.SetUserQuota(ctx, "p", 1); !errors.Is(err, ErrNoSuchUser) {
		t.Fatalf("SetUserQuota: %v", err)
	}
}

func TestOtherErrorsAreErrorsWithoutSecret(t *testing.T) {
	a := newTestAdmin(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		w.Write([]byte(`{"Code":"AccessDenied"}`))
	})
	_, err := a.UserStats(context.Background(), "p")
	if err == nil || errors.Is(err, ErrNoSuchUser) || !strings.Contains(err.Error(), "403") || strings.Contains(err.Error(), "secret-test-key") {
		t.Fatalf("%v", err)
	}
}

func TestFake(t *testing.T) {
	f := NewFake()
	ctx := context.Background()
	if _, err := f.UserStats(ctx, "p"); !errors.Is(err, ErrNoSuchUser) {
		t.Fatalf("%v", err)
	}
	if err := f.SetUserQuota(ctx, "p", 1); !errors.Is(err, ErrNoSuchUser) {
		t.Fatalf("%v", err)
	}
	f.Users["p"] = &FakeUser{Usage: Usage{Bytes: 5, Objects: 1}, Buckets: []Bucket{{Name: "b"}}}
	if err := f.SetUserQuota(ctx, "p", 100); err != nil {
		t.Fatal(err)
	}
	if f.Users["p"].QuotaBytes != 100 || len(f.QuotaCalls) != 2 {
		t.Fatalf("%+v", f.Users["p"])
	}
	if u, _ := f.UserStats(ctx, "p"); u.Bytes != 5 {
		t.Fatal(u)
	}
	if b, _ := f.UserBuckets(ctx, "p"); len(b) != 1 {
		t.Fatal(b)
	}
}

func TestCreateUserSendsPutWithoutKey(t *testing.T) {
	var got *http.Request
	a := newTestAdmin(t, func(w http.ResponseWriter, r *http.Request) {
		got = r.Clone(context.Background())
		w.WriteHeader(http.StatusOK)
	})
	if err := a.CreateUser(context.Background(), "proj1", "ma-cloud-x"); err != nil {
		t.Fatal(err)
	}
	q := got.URL.Query()
	if got.Method != http.MethodPut || got.URL.Path != "/admin/user" || q.Get("uid") != "proj1" || q.Get("display-name") != "ma-cloud-x" || q.Get("generate-key") != "false" {
		t.Fatalf("%s %s %v", got.Method, got.URL.Path, q)
	}
	if _, ok := q["quota"]; ok {
		t.Fatalf("creating must not be a quota call: %v", q)
	}
}

func TestCreateUserThatExistsIsNoError(t *testing.T) {
	a := newTestAdmin(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte(`{"Code":"UserAlreadyExists"}`))
	})
	if err := a.CreateUser(context.Background(), "p", "n"); err != nil {
		t.Fatalf("an existing user (RGW created it at the first access meanwhile) is fine, got %v", err)
	}
}

func TestCreateUserOtherConflictIsAnError(t *testing.T) {
	a := newTestAdmin(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte(`{"Code":"EmailExists"}`))
	})
	if err := a.CreateUser(context.Background(), "p", "n"); err == nil {
		t.Fatal("want an error")
	}
}

func TestDeleteUserSendsDeleteWithoutPurge(t *testing.T) {
	var got *http.Request
	a := newTestAdmin(t, func(w http.ResponseWriter, r *http.Request) {
		got = r.Clone(context.Background())
		w.WriteHeader(http.StatusOK)
	})
	if err := a.DeleteUser(context.Background(), "proj1"); err != nil {
		t.Fatal(err)
	}
	q := got.URL.Query()
	if got.Method != http.MethodDelete || got.URL.Path != "/admin/user" || q.Get("uid") != "proj1" || q.Get("purge-data") != "false" {
		t.Fatalf("%s %s %v", got.Method, got.URL.Path, q)
	}
}

// RGW refuses to delete a user that owns buckets (409 BucketAlreadyExists without purge-data, seen on the HA test cluster 18.12.2026): an error, never a silent purge.
func TestDeleteUserWithBucketsIsAnError(t *testing.T) {
	a := newTestAdmin(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte(`{"Code":"BucketAlreadyExists"}`))
	})
	if err := a.DeleteUser(context.Background(), "p"); err == nil {
		t.Fatal("want an error")
	}
}

func TestDeleteUserThatIsGoneIsNoError(t *testing.T) {
	a := newTestAdmin(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"Code":"NoSuchUser"}`))
	})
	if err := a.DeleteUser(context.Background(), "p"); err != nil {
		t.Fatal(err)
	}
}

func TestProjectUIDs(t *testing.T) {
	if got := ProjectUIDs("abc", false); len(got) != 1 || got[0] != "abc" {
		t.Fatal(got)
	}
	// RGW (implicit tenants) looks for the tenant's user first and falls back to the one without a tenant.
	if got := ProjectUIDs("abc", true); len(got) != 2 || got[0] != "abc$abc" || got[1] != "abc" {
		t.Fatal(got)
	}
}

func TestFakeDeleteUser(t *testing.T) {
	f := NewFake()
	ctx := context.Background()
	f.Users["p"] = &FakeUser{Buckets: []Bucket{{Name: "b"}}}
	if err := f.DeleteUser(ctx, "p"); err == nil {
		t.Fatal("a user with buckets is not deleted")
	}
	f.Users["p"].Buckets = nil
	if err := f.DeleteUser(ctx, "p"); err != nil || f.Users["p"] != nil || len(f.DeleteCalls) != 2 {
		t.Fatalf("%v %v %v", err, f.Users, f.DeleteCalls)
	}
}
