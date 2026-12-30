package proxy

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/386jp/mcp-profiles/internal/config"
)

// Methods of the resource requests that the proxy answers itself with resources "namespaced".
const (
	methodListResources         = "resources/list"
	methodListResourceTemplates = "resources/templates/list"
	methodReadResource          = "resources/read"
)

// uriScheme matches a URI scheme, as in RFC 3986.
var uriScheme = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9+.-]*$`)

// namespaceURI inserts the profile name into the scheme of uri: "file:///a" becomes "file+dev:///a".
// It returns false if uri has no valid scheme.
func namespaceURI(uri, profile string) (string, bool) {
	scheme, rest, ok := strings.Cut(uri, ":")
	if !ok || !uriScheme.MatchString(scheme) {
		return "", false
	}
	return scheme + "+" + profile + ":" + rest, true
}

// splitURI reverses namespaceURI. The profile is the part of the scheme after the last "+", so
// profile names must not contain "+" (the configuration enforces that).
func splitURI(uri string) (profile, original string, err error) {
	scheme, rest, ok := strings.Cut(uri, ":")
	if !ok || !uriScheme.MatchString(scheme) {
		return "", "", errors.New("the URI has no valid scheme")
	}
	i := strings.LastIndex(scheme, "+")
	if i < 1 || i == len(scheme)-1 {
		return "", "", errors.New(`the URI scheme has no "+<profile>" part`)
	}
	return scheme[i+1:], scheme[:i] + ":" + rest, nil
}

// resourceError returns a JSON-RPC invalid params error that names the URI and the reason.
func resourceError(uri, format string, args ...any) error {
	return &jsonrpc.Error{
		Code:    jsonrpc.CodeInvalidParams,
		Message: fmt.Sprintf("resource %q: %s", uri, fmt.Sprintf(format, args...)),
	}
}

// namespacedResources is the receiving middleware that answers the resource requests from the
// upstreams. It is installed only with resources "namespaced". The SDK calls it before it checks
// whether the server has resources registered, so the server needs none.
func (p *Proxy) namespacedResources(next mcp.MethodHandler) mcp.MethodHandler {
	return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
		switch method {
		case methodListResources, methodListResourceTemplates, methodReadResource:
		default:
			return next(ctx, method, req)
		}
		if !p.inflight.enter() {
			return nil, errors.New("mcp-profiles is shutting down")
		}
		defer p.inflight.leave()
		switch r := req.(type) {
		case *mcp.ListResourcesRequest:
			return p.listResources(ctx), nil
		case *mcp.ListResourceTemplatesRequest:
			return p.listResourceTemplates(ctx), nil
		case *mcp.ReadResourceRequest:
			return p.readResource(ctx, r.Params)
		}
		return next(ctx, method, req)
	}
}

// listResources lists the resources of every callable profile, with namespaced URIs. A profile
// that cannot be listed is skipped, so the others stay usable. There is one page and no cursor.
func (p *Proxy) listResources(ctx context.Context) *mcp.ListResourcesResult {
	res := &mcp.ListResourcesResult{Resources: []*mcp.Resource{}}
	for _, name := range p.callable {
		p.markUsed(name)
		resources, err := p.upstreams[name].ListResources(ctx)
		if err != nil {
			p.logger.Warn("skipped the resources of a profile", "profile", name, "error", err)
			continue
		}
		for _, r := range resources {
			uri, ok := namespaceURI(r.URI, name)
			if !ok {
				p.logger.Debug("left out a resource without a valid URI scheme", "profile", name, "uri", r.URI)
				continue
			}
			c := *r
			c.URI = uri
			res.Resources = append(res.Resources, &c)
		}
	}
	return res
}

// listResourceTemplates is listResources for resource templates.
func (p *Proxy) listResourceTemplates(ctx context.Context) *mcp.ListResourceTemplatesResult {
	res := &mcp.ListResourceTemplatesResult{ResourceTemplates: []*mcp.ResourceTemplate{}}
	for _, name := range p.callable {
		p.markUsed(name)
		templates, err := p.upstreams[name].ListResourceTemplates(ctx)
		if err != nil {
			p.logger.Warn("skipped the resource templates of a profile", "profile", name, "error", err)
			continue
		}
		for _, t := range templates {
			uri, ok := namespaceURI(t.URITemplate, name)
			if !ok {
				p.logger.Debug("left out a resource template without a valid URI scheme", "profile", name, "uriTemplate", t.URITemplate)
				continue
			}
			c := *t
			c.URITemplate = uri
			res.ResourceTemplates = append(res.ResourceTemplates, &c)
		}
	}
	return res
}

// readResource routes a read to the profile named in the URI scheme, with the original URI.
// A URI without a profile, or with one that is unknown or not callable, fails without an upstream call.
func (p *Proxy) readResource(ctx context.Context, params *mcp.ReadResourceParams) (*mcp.ReadResourceResult, error) {
	uri := params.URI
	profile, original, err := splitURI(uri)
	if err != nil {
		return nil, resourceError(uri, "%v", err)
	}
	if !p.isCallable(profile) {
		return nil, resourceError(uri, "unknown profile %q; choose one of %s", profile, strings.Join(p.callable, ", "))
	}
	p.markUsed(profile)
	res, err := p.upstreams[profile].ReadResource(ctx, &mcp.ReadResourceParams{URI: original})
	if err != nil {
		var rpcErr *jsonrpc.Error
		if errors.As(err, &rpcErr) {
			return nil, &jsonrpc.Error{Code: rpcErr.Code, Message: fmt.Sprintf("resource %q: profile %q: %s", uri, profile, rpcErr.Message), Data: rpcErr.Data}
		}
		return nil, resourceError(uri, "profile %q: %v", profile, err)
	}
	// Build a new result: the upstream's cache hints and _meta describe the upstream's URIs.
	out := &mcp.ReadResourceResult{Contents: make([]*mcp.ResourceContents, 0, len(res.Contents))}
	for _, c := range res.Contents {
		out.Contents = append(out.Contents, namespaceContents(c, profile))
	}
	return out, nil
}

// isCallable reports whether name is a profile that clients can call.
func (p *Proxy) isCallable(name string) bool {
	profile, ok := p.cfg.Profiles[name]
	return ok && profile.Callable()
}

// namespaceContents returns a copy of c with a namespaced URI. A URI without a valid scheme stays unchanged.
func namespaceContents(c *mcp.ResourceContents, profile string) *mcp.ResourceContents {
	if c == nil {
		return nil
	}
	out := *c
	if uri, ok := namespaceURI(c.URI, profile); ok {
		out.URI = uri
	}
	return &out
}

// namespacedInstructions are the server instructions with resources "namespaced". They tell a client
// how to read a resource URI that a tool returned as plain text or JSON, which is not rewritten.
const namespacedInstructions = "Resource URIs carry the profile after \"+\" in the URI scheme: the resource " +
	"\"<scheme>:<rest>\" of profile P is listed and read as \"<scheme>+P:<rest>\". " +
	"resource_link and embedded resource URIs in tool results already have this form. " +
	"A URI without \"+<profile>\" in the text or JSON of a tool result belongs to the profile that the call targeted; " +
	"read it as \"<scheme>+P:<rest>\" with that profile P."

// namespacedInstructions returns the server instructions with resources "namespaced". The relay
// call targets two profiles, so the instructions name the one its result belongs to.
func (p *Proxy) namespacedInstructions() string {
	if p.cfg.RelayTool == "" {
		return namespacedInstructions
	}
	return namespacedInstructions + fmt.Sprintf(" For %s, URIs in its result belong to the target profile.", p.cfg.RelayTool)
}

// namespaceToolResult rewrites the resource URIs in the content of a tool result, in place.
func namespaceToolResult(res *mcp.CallToolResult, profile string) {
	for _, c := range res.Content {
		switch c := c.(type) {
		case *mcp.ResourceLink:
			if uri, ok := namespaceURI(c.URI, profile); ok {
				c.URI = uri
			}
		case *mcp.EmbeddedResource:
			c.Resource = namespaceContents(c.Resource, profile)
		}
	}
}

// namespacedDescription is appended to the description of every tool with resources "namespaced",
// because a client or a gateway may not pass the server instructions on to the model.
const namespacedDescription = `A resource URI without "+<profile>" in its scheme belongs to the called profile; read it as "<scheme>+<profile>:<rest>".`

// relayURIDescription is appended to the relay tool description with resources "namespaced".
const relayURIDescription = `A resource URI without "+<profile>" in its scheme belongs to the target profile.`

// uriDescription returns the sentence appended to every tool description, empty without namespacing.
func (p *Proxy) uriDescription() string {
	if !p.resourcesNamespaced() {
		return ""
	}
	return namespacedDescription
}

// resourcesNamespaced reports whether the resources option is "namespaced". Parse sets it by default;
// a Config built in code without it has no resources.
func (p *Proxy) resourcesNamespaced() bool { return p.cfg.Resources == config.ResourcesNamespaced }
