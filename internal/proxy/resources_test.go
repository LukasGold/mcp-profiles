package proxy

import (
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/386jp/mcp-profiles/internal/config"
)

// resourceUpstream is a fake upstream with a resource, a resource template and a tool that
// returns links to its resource. The content differs per label. reads counts resources/read requests.
type resourceUpstream struct {
	*mcp.Server
	mu    sync.Mutex
	reads []string // URIs of the resources/read requests, as received
}

func newResourceUpstream(label string) *resourceUpstream {
	u := &resourceUpstream{Server: mcp.NewServer(&mcp.Implementation{Name: label}, nil)}
	u.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			if r, ok := req.(*mcp.ReadResourceRequest); ok {
				u.mu.Lock()
				u.reads = append(u.reads, r.Params.URI)
				u.mu.Unlock()
			}
			return next(ctx, method, req)
		}
	})
	read := func(_ context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
		return &mcp.ReadResourceResult{Contents: []*mcp.ResourceContents{{URI: req.Params.URI, MIMEType: "text/plain", Text: label + ":" + req.Params.URI}}}, nil
	}
	u.AddResource(&mcp.Resource{URI: "test://x", Name: "x", MIMEType: "text/plain"}, read)
	u.AddResourceTemplate(&mcp.ResourceTemplate{URITemplate: "test://item/{id}", Name: "item"}, read)
	mcp.AddTool(u.Server, &mcp.Tool{Name: "link"},
		func(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, any, error) {
			return &mcp.CallToolResult{Content: []mcp.Content{
				&mcp.ResourceLink{URI: "test://x", Name: "x"},
				&mcp.EmbeddedResource{Resource: &mcp.ResourceContents{URI: "test://x", Text: label}},
				&mcp.TextContent{Text: "test://x"},
			}}, nil, nil
		})
	return u
}

func (u *resourceUpstream) readCount() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return len(u.reads)
}

func resourceConfig(t *testing.T, resources string) (*config.Config, map[string]*resourceUpstream) {
	t.Helper()
	ups := map[string]*resourceUpstream{"test-a": newResourceUpstream("test-a"), "test-b": newResourceUpstream("test-b")}
	profiles := map[string]config.Profile{}
	for name, u := range ups {
		profiles[name] = httpProfile(startUpstream(t, u.Server, nil), nil)
	}
	return &config.Config{ProfileArg: "profile", Resources: resources, Profiles: profiles}, ups
}

func readResource(t *testing.T, d *downstream, uri string) (*mcp.ReadResourceResult, error) {
	t.Helper()
	return d.session.ReadResource(context.Background(), &mcp.ReadResourceParams{URI: uri})
}

func TestResourcesNamespaced(t *testing.T) {
	cfg, ups := resourceConfig(t, config.ResourcesNamespaced)
	_, d := startProxy(t, cfg)

	//nolint:staticcheck // the default logging capability must stay
	if caps := d.session.InitializeResult().Capabilities; caps.Resources == nil || caps.Logging == nil {
		t.Errorf("capabilities = %+v, want resources and logging", caps)
	}
	if got := toolDescription(t, d, "link"); got != namespacedDescription {
		t.Errorf("link description = %q, want %q", got, namespacedDescription)
	}
	if got := d.session.InitializeResult().Instructions; got != namespacedInstructions || !strings.Contains(got, `"<scheme>+P:<rest>"`) {
		t.Errorf("instructions = %q", got)
	}

	t.Run("resources/list", func(t *testing.T) {
		var got []string
		for r, err := range d.session.Resources(context.Background(), nil) {
			if err != nil {
				t.Fatal(err)
			}
			got = append(got, r.URI)
		}
		if want := "test+test-a://x,test+test-b://x"; strings.Join(got, ",") != want {
			t.Errorf("resources = %v, want %s", got, want)
		}
	})
	t.Run("resources/templates/list", func(t *testing.T) {
		var got []string
		for r, err := range d.session.ResourceTemplates(context.Background(), nil) {
			if err != nil {
				t.Fatal(err)
			}
			got = append(got, r.URITemplate)
		}
		if want := "test+test-a://item/{id},test+test-b://item/{id}"; strings.Join(got, ",") != want {
			t.Errorf("templates = %v, want %s", got, want)
		}
	})
	t.Run("resources/read", func(t *testing.T) {
		for _, tc := range []struct{ profile, uri, wantText string }{
			{"test-a", "test+test-a://x", "test-a:test://x"},
			{"test-b", "test+test-b://x", "test-b:test://x"},
			{"test-a", "test+test-a://item/7", "test-a:test://item/7"},
			{"test-b", "test+test-b://item/7", "test-b:test://item/7"},
		} {
			res, err := readResource(t, d, tc.uri)
			if err != nil {
				t.Fatalf("read %s: %v", tc.uri, err)
			}
			if len(res.Contents) != 1 || res.Contents[0].Text != tc.wantText || res.Contents[0].URI != tc.uri {
				t.Errorf("read %s = %+v, want text %q and uri %q", tc.uri, res.Contents, tc.wantText, tc.uri)
			}
		}
		// The upstream sees the original URI, and only the profile that was named is called.
		if got := strings.Join(ups["test-a"].reads, ","); got != "test://x,test://item/7" {
			t.Errorf("test-a reads = %s", got)
		}
		if got := strings.Join(ups["test-b"].reads, ","); got != "test://x,test://item/7" {
			t.Errorf("test-b reads = %s", got)
		}
	})
}

func TestResourceLinkRewritten(t *testing.T) {
	cfg, _ := resourceConfig(t, config.ResourcesNamespaced)
	_, d := startProxy(t, cfg)

	res := call(t, d, "link", map[string]any{"profile": "test-b"})
	if len(res.Content) != 3 {
		t.Fatalf("content = %v", res.Content)
	}
	if link, ok := res.Content[0].(*mcp.ResourceLink); !ok || link.URI != "test+test-b://x" {
		t.Errorf("resource_link = %+v, want URI test+test-b://x", res.Content[0])
	}
	if emb, ok := res.Content[1].(*mcp.EmbeddedResource); !ok || emb.Resource.URI != "test+test-b://x" || emb.Resource.Text != "test-b" {
		t.Errorf("embedded resource = %+v", res.Content[1])
	}
	if txt, ok := res.Content[2].(*mcp.TextContent); !ok || txt.Text != "test://x" {
		t.Errorf("text content = %+v, want it unchanged", res.Content[2])
	}
	// The rewritten URI can be read back.
	read, err := readResource(t, d, res.Content[0].(*mcp.ResourceLink).URI)
	if err != nil || read.Contents[0].Text != "test-b:test://x" {
		t.Errorf("read = %+v, %v", read, err)
	}
}

func TestResourceReadErrors(t *testing.T) {
	cfg, ups := resourceConfig(t, config.ResourcesNamespaced)
	_, d := startProxy(t, cfg)

	for _, tc := range []struct{ uri, want string }{
		{"test://x", `no "+<profile>" part`},
		{"test+nope://x", `unknown profile "nope"`},
		{"test+://x", `no "+<profile>" part`},
		{"+test-a://x", "no valid scheme"},
		{"no-scheme", "no valid scheme"},
	} {
		_, err := readResource(t, d, tc.uri)
		if err == nil || !strings.Contains(err.Error(), tc.uri) || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("read %q: err = %v, want it to name the URI and %q", tc.uri, err, tc.want)
		}
	}
	for name, u := range ups {
		if n := u.readCount(); n != 0 {
			t.Errorf("%s received %d resources/read requests, want 0", name, n)
		}
	}

	// An error of the upstream names the URI and the profile.
	_, err := readResource(t, d, "test+test-a://missing")
	if err == nil || !strings.Contains(err.Error(), "test+test-a://missing") || !strings.Contains(err.Error(), `profile "test-a"`) {
		t.Errorf("unregistered resource: err = %v", err)
	}
}

func TestResourcesSkipDisabledProfile(t *testing.T) {
	cfg, _ := resourceConfig(t, config.ResourcesNamespaced)
	// A disabled profile is not listed and cannot be read; the others are still listed.
	b := cfg.Profiles["test-b"]
	b.Disabled = true
	cfg.Profiles["test-b"] = b
	_, d := startProxy(t, cfg)

	var got []string
	for r, err := range d.session.Resources(context.Background(), nil) {
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, r.URI)
	}
	if strings.Join(got, ",") != "test+test-a://x" {
		t.Errorf("resources = %v", got)
	}
	if _, err := readResource(t, d, "test+test-b://x"); err == nil || !strings.Contains(err.Error(), `unknown profile "test-b"`) {
		t.Errorf("read of a disabled profile: err = %v", err)
	}
}

func TestResourcesInertWithoutOption(t *testing.T) {
	cfg, ups := resourceConfig(t, config.ResourcesNone)
	_, d := startProxy(t, cfg)

	if caps := d.session.InitializeResult().Capabilities; caps.Resources != nil {
		t.Errorf("resources capability = %+v, want none", caps.Resources)
	}
	if got := d.session.InitializeResult().Instructions; got != "" {
		t.Errorf("instructions = %q, want none", got)
	}
	if got := toolDescription(t, d, "link"); got != "" {
		t.Errorf("link description = %q, want none", got)
	}
	for _, err := range d.session.Resources(context.Background(), nil) {
		if err == nil {
			t.Error("resources/list succeeded, want an error")
		}
		break
	}
	if _, err := readResource(t, d, "test+test-a://x"); err == nil {
		t.Error("resources/read succeeded, want an error")
	}
	res := call(t, d, "link", map[string]any{"profile": "test-b"})
	if link, ok := res.Content[0].(*mcp.ResourceLink); !ok || link.URI != "test://x" {
		t.Errorf("resource_link = %+v, want the URI unchanged", res.Content[0])
	}
	for name, u := range ups {
		if n := u.readCount(); n != 0 {
			t.Errorf("%s reads = %d", name, n)
		}
	}
}

// toolDescription returns the description of the exposed tool name.
func toolDescription(t *testing.T, d *downstream, name string) string {
	t.Helper()
	res, err := d.session.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range res.Tools {
		if tool.Name == name {
			return tool.Description
		}
	}
	t.Fatalf("tool %q not listed", name)
	return ""
}
