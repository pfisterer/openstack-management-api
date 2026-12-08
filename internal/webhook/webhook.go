// Package webhook tells other services that a project changed, so they need not wait for their next pass: today the LLM service (llm-management-api), for projects with resources of the area llm. The contract is POST to each configured URL as it is, with the bearer token of LLM_PROJECT_WEBHOOK_SECRET and {"project_id", "kind", "source"}; any 2xx is taken. The call says only that something changed — the receiver reads the project's state where it reads it anyway (for the LLM service, the AI service's pools) — so it carries nothing about people or resources, and a lost call costs only time until the receiver's next pass. Sending never holds up or fails the change that caused it: calls go out in the background, are tried a few times, and failures are only logged. Calls for the same project that wait together are folded into one.
package webhook

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/pfisterer/cloud-self-service-golib/httpx"
	"go.uber.org/zap"
)

// Source names this service in every call.
const Source = "openstack-management-api"

// Kinds of change.
const (
	// KindCreated: the project started (it was approved), holding resources of the area.
	KindCreated = "created"
	// KindChanged: something of a running project changed: what it holds, its members, its name, its end.
	KindChanged = "changed"
	// KindDeleted: the project was deleted (released); its side at the receiver goes.
	KindDeleted = "deleted"
)

// Payload is the body of a call.
type Payload struct {
	ProjectID string `json:"project_id"`
	Kind      string `json:"kind" enums:"created,changed,deleted"`
	Source    string `json:"source"`
}

// Notifier is what the tree service calls.
type Notifier interface {
	// ProjectChanged queues a call for the project; it never blocks and never fails.
	ProjectChanged(projectID, kind string)
}

// Nop is the notifier without receivers.
type Nop struct{}

func (Nop) ProjectChanged(string, string) {}

// Client calls every URL for each change.
type Client struct {
	urls     []string
	secret   string
	http     *http.Client
	log      *zap.SugaredLogger
	attempts int
	backoff  time.Duration

	mu      sync.Mutex
	pending map[string]string
	order   []string
	wake    chan struct{}
	wg      sync.WaitGroup
}

// maxPending bounds the projects waiting to be announced; beyond it a change is dropped with a warning (the receiver's next pass covers it) rather than piling up while a receiver is down.
const maxPending = 4096

// New returns a client calling urls (empty entries ignored) with secret, or Nop without any URL. The sender runs until ctx ends.
func New(ctx context.Context, urls []string, secret string, log *zap.SugaredLogger) Notifier {
	var clean []string
	for _, u := range urls {
		if u = strings.TrimSpace(u); u != "" {
			clean = append(clean, u)
		}
	}
	if len(clean) == 0 {
		return Nop{}
	}
	c := &Client{urls: clean, secret: secret, http: httpx.NewClient(10 * time.Second), log: log, attempts: 5, backoff: 2 * time.Second, pending: map[string]string{}, wake: make(chan struct{}, 1)}
	c.wg.Add(1)
	go c.run(ctx)
	return c
}

// merge is what a project waiting with kind a becomes when b follows: deleted is the last word, a project created and changed before anybody heard of it was created.
func merge(a, b string) string {
	switch {
	case a == "":
		return b
	case b == KindDeleted || a == KindDeleted:
		return KindDeleted
	case a == KindCreated || b == KindCreated:
		return KindCreated
	}
	return KindChanged
}

func (c *Client) ProjectChanged(projectID, kind string) {
	c.mu.Lock()
	if _, waiting := c.pending[projectID]; !waiting {
		if len(c.pending) >= maxPending {
			c.mu.Unlock()
			c.log.Warnw("project webhook dropped: too many waiting", "project", projectID, "kind", kind)
			return
		}
		c.order = append(c.order, projectID)
	}
	c.pending[projectID] = merge(c.pending[projectID], kind)
	c.mu.Unlock()
	select {
	case c.wake <- struct{}{}:
	default:
	}
}

// Wait blocks until the sender has stopped (after its context ended), for tests.
func (c *Client) Wait() { c.wg.Wait() }

func (c *Client) run(ctx context.Context) {
	defer c.wg.Done()
	for {
		select {
		case <-ctx.Done():
			return
		case <-c.wake:
		}
		for {
			c.mu.Lock()
			if len(c.order) == 0 {
				c.mu.Unlock()
				break
			}
			id := c.order[0]
			c.order = c.order[1:]
			kind := c.pending[id]
			delete(c.pending, id)
			c.mu.Unlock()
			for _, u := range c.urls {
				c.send(ctx, u, Payload{ProjectID: id, Kind: kind, Source: Source})
			}
		}
	}
}

// send posts one call, trying again after an error or an answer outside 2xx (but not after one the receiver refuses as wrong, 4xx except 408/429), with a growing pause.
func (c *Client) send(ctx context.Context, url string, p Payload) {
	wait := c.backoff
	for attempt := 1; ; attempt++ {
		status, err := httpx.Do(ctx, c.http, httpx.Request{
			Method:  http.MethodPost,
			URL:     url,
			Header:  http.Header{"Authorization": {"Bearer " + c.secret}},
			Body:    p,
			EmptyOK: true,
		}, nil)
		if err == nil {
			c.log.Debugw("project webhook sent", "url", url, "project", p.ProjectID, "kind", p.Kind, "status", status)
			return
		}
		final := attempt >= c.attempts || (status >= 400 && status < 500 && status != http.StatusRequestTimeout && status != http.StatusTooManyRequests)
		if final {
			c.log.Warnw("project webhook not delivered", "url", url, "project", p.ProjectID, "kind", p.Kind, "status", status, "attempts", attempt, "error", err)
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		wait *= 2
	}
}
