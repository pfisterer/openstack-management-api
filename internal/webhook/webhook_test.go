package webhook

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"go.uber.org/zap"
)

// The contract: POST to each URL as configured, with the bearer secret and {"project_id", "kind", "source"}; a failure is tried again, a refusal as wrong is not.
func TestClient_Contract(t *testing.T) {
	var mu sync.Mutex
	got := map[string][]Payload{}
	fails := 1
	handler := func(name string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			if r.Method != http.MethodPost || r.URL.Path != "/hooks/project" || r.Header.Get("Authorization") != "Bearer s3cret" {
				t.Errorf("%s: request %s %s auth %q", name, r.Method, r.URL.Path, r.Header.Get("Authorization"))
			}
			if name == "a" && fails > 0 {
				fails--
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			var p Payload
			_ = json.NewDecoder(r.Body).Decode(&p)
			got[name] = append(got[name], p)
			w.WriteHeader(http.StatusNoContent)
		}
	}
	a := httptest.NewServer(handler("a"))
	defer a.Close()
	b := httptest.NewServer(handler("b"))
	defer b.Close()

	ctx, cancel := context.WithCancel(context.Background())
	n := New(ctx, []string{a.URL + "/hooks/project", " ", b.URL + "/hooks/project"}, "s3cret", zap.NewNop().Sugar())
	c := n.(*Client)
	c.backoff = time.Millisecond
	n.ProjectChanged("p_1", KindCreated)

	deadline := time.Now().Add(5 * time.Second)
	for {
		mu.Lock()
		done := len(got["a"]) == 1 && len(got["b"]) == 1
		mu.Unlock()
		if done {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("not delivered: %+v", got)
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	c.Wait()
	want := Payload{ProjectID: "p_1", Kind: KindCreated, Source: Source}
	if got["a"][0] != want || got["b"][0] != want {
		t.Fatalf("payloads %+v", got)
	}
}

// Calls for the same project that wait together are folded: deleted is the last word, created stays created.
func TestMerge(t *testing.T) {
	for _, c := range []struct{ a, b, want string }{
		{"", KindChanged, KindChanged},
		{KindCreated, KindChanged, KindCreated},
		{KindChanged, KindCreated, KindCreated},
		{KindCreated, KindDeleted, KindDeleted},
		{KindDeleted, KindChanged, KindDeleted},
		{KindChanged, KindChanged, KindChanged},
	} {
		if got := merge(c.a, c.b); got != c.want {
			t.Errorf("merge(%q, %q) = %q, want %q", c.a, c.b, got, c.want)
		}
	}
}

// Without a URL nothing is sent.
func TestNew_NoURL(t *testing.T) {
	if _, nop := New(context.Background(), []string{"", " "}, "x", zap.NewNop().Sugar()).(Nop); !nop {
		t.Fatal("a client without a URL")
	}
}
