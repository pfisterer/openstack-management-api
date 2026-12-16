package webserver

import (
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/pfisterer/cloud-self-service-golib/ginweb"
	"github.com/pfisterer/cloud-self-service-golib/msg"
	"github.com/pfisterer/openstack-management-api/internal/core/model"
	"github.com/pfisterer/openstack-management-api/internal/core/tree"
	"github.com/pfisterer/openstack-management-api/internal/identity"
)

// The shapes the REST handlers share: who the request is from, how its body and its page bounds are read, and how the service's answer becomes the response. A handler is the named function that carries the swagger annotations and says which service call it makes; everything around that call is here, once.

// caller is who the request is from, as identity.EffectiveAuthMiddleware resolved it. Without one the request is answered with 401 and ok is false.
func caller(c *gin.Context) (auth identity.AuthContext, ok bool) {
	auth, err := identity.FromContext(c)
	if err != nil {
		ginweb.AbortError(c, identity.ErrUnauthenticated)
		return identity.AuthContext{}, false
	}
	return auth, true
}

// uiActor is the caller of a change through the REST API: the person acted as, and the admin who acted for them when that was somebody else.
func uiActor(auth identity.AuthContext) model.Actor {
	return model.ActorFor(auth.UserEmail, auth.ActorEmail, "")
}

// pagination is the page a listing asks for (golib page: ?limit, default common.DefaultPageLimit, cut at common.MaxPageLimit, and ?offset). Bounds that do not parse answer 400 and ok is false.
func pagination(c *gin.Context) (limit, offset int, ok bool) {
	r, ok := ginweb.PageRequest(c)
	return r.Limit, r.Offset, ok
}

// bodyReader reads the request body into req, or answers the request and reports false.
type bodyReader[Req any] func(c *gin.Context, req *Req) bool

// noBody reads nothing: the handler takes no body.
func noBody[Req any](*gin.Context, *Req) bool { return true }

// jsonBody binds the body to req; one that does not bind is a 400 with the decoder's message, or with message where the handler has a better one (zero: none).
func jsonBody[Req any](message msg.Text) bodyReader[Req] {
	return func(c *gin.Context, req *Req) bool {
		err := c.ShouldBindJSON(req)
		if err == nil {
			return true
		}
		if message.IsZero() {
			respondBadRequest(c, msg.F("Der Inhalt der Anfrage lässt sich nicht lesen: %s", "The body of the request cannot be read: %s", err.Error()))
		} else {
			respondBadRequest(c, message)
		}
		return false
	}
}

// optionalJSONBody is jsonBody where the body may be left out: none is the zero Req.
func optionalJSONBody[Req any](c *gin.Context, req *Req) bool {
	return c.Request.ContentLength == 0 || jsonBody[Req](msg.Text{})(c, req)
}

// lenientJSONBody binds what binds; a body that does not is the zero Req. For an action whose body is a reason it can do without.
func lenientJSONBody[Req any](c *gin.Context, req *Req) bool {
	_ = c.ShouldBindJSON(req)
	return true
}

// handle is the shape of a handler: the body as read says (400 where it refuses it), the caller (401 without one), the service call — its error through respondError — and what it returns as JSON with status, or no body for 204.
func handle[Req, Out any](cfg APIConfig, status int, read bodyReader[Req], call func(c *gin.Context, req Req, auth identity.AuthContext) (Out, error)) gin.HandlerFunc {
	return func(c *gin.Context) {
		var req Req
		if !read(c, &req) {
			return
		}
		auth, ok := caller(c)
		if !ok {
			return
		}
		out, err := call(c, req, auth)
		if err != nil {
			cfg.respondError(c, err)
			return
		}
		if status == http.StatusNoContent {
			c.Status(status)
			return
		}
		c.JSON(status, withoutS3Keys(out))
	}
}

// withoutS3Keys is out with the S3 keys the portal remembers (model.Binding.S3Keys) taken off every node it carries, for whoever asks (model.Node.HideS3Keys): a node, a page of them, the personal LLM project. Every answer of handle, listPage and the LLM project goes through it, so no endpoint can forget it; anything else passes unchanged.
func withoutS3Keys(out any) any {
	switch v := out.(type) {
	case model.Node:
		v.HideS3Keys()
		return v
	case *model.Node:
		if v == nil {
			return v
		}
		n := *v
		n.HideS3Keys()
		return &n
	case tree.NodePage:
		v.Items = hideS3KeysAll(v.Items)
		return v
	case []model.Node:
		return hideS3KeysAll(v)
	case tree.LLMProjectAnswer:
		v.Project, _ = withoutS3Keys(v.Project).(*model.Node)
		return v
	case tree.LLMProjectState:
		v.Project, _ = withoutS3Keys(v.Project).(*model.Node)
		return v
	}
	return out
}

// hideS3KeysAll is nodes without their remembered S3 keys, in a copy.
func hideS3KeysAll(nodes []model.Node) []model.Node {
	if nodes == nil {
		return nil
	}
	out := make([]model.Node, len(nodes))
	for i, n := range nodes {
		n.HideS3Keys()
		out[i] = n
	}
	return out
}

// respond is handle for a handler without a body: the caller, the call, what it returns.
func respond[Out any](cfg APIConfig, status int, call func(c *gin.Context, auth identity.AuthContext) (Out, error)) gin.HandlerFunc {
	return handle(cfg, status, noBody[struct{}], func(c *gin.Context, _ struct{}, auth identity.AuthContext) (Out, error) { return call(c, auth) })
}

// writeNode is handle for a handler that writes a node from a JSON body and answers with the node.
func writeNode[Req any](cfg APIConfig, status int, call func(c *gin.Context, req Req, auth identity.AuthContext) (model.Node, error)) gin.HandlerFunc {
	return handle(cfg, status, jsonBody[Req](msg.Text{}), call)
}

// listPage is the shape of a listing handler: the page bounds (400 where they do not parse), the caller (401 without one), the service call — an error of the request's own, say a filter that does not validate, is a 400 with its message, as respondError answers it — and the page as JSON.
func listPage(cfg APIConfig, call func(c *gin.Context, auth identity.AuthContext, limit, offset int) (tree.NodePage, error)) gin.HandlerFunc {
	return func(c *gin.Context) {
		limit, offset, ok := pagination(c)
		if !ok {
			return
		}
		auth, ok := caller(c)
		if !ok {
			return
		}
		page, err := call(c, auth, limit, offset)
		if err != nil {
			cfg.respondError(c, err)
			return
		}
		c.JSON(http.StatusOK, withoutS3Keys(page))
	}
}
