package proxy

import (
	"context"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/386jp/mcp-profiles/internal/config"
)

// newRelayVariant returns a server with the tool names of newRelayUpstream and the same input schemas.
// export_page has readOnlyHint only if readOnly is set, and import_page exists only if importTool is set.
// extraTool adds a tool with that name.
func newRelayVariant(readOnly, importTool bool, extraTool string) *mcp.Server {
	s := mcp.NewServer(&mcp.Implementation{Name: "relay-variant"}, nil)
	schema := map[string]any{"type": "object"}
	handler := func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: `{"package": "P", "sha256": "S"}`}}}, nil
	}
	export := &mcp.Tool{Name: "export_page", InputSchema: schema}
	if readOnly {
		export.Annotations = &mcp.ToolAnnotations{ReadOnlyHint: true}
	}
	s.AddTool(export, handler)
	s.AddTool(&mcp.Tool{Name: "export_write", InputSchema: schema}, handler)
	if importTool {
		s.AddTool(&mcp.Tool{Name: "import_page", InputSchema: schema}, handler)
	}
	if extraTool != "" {
		s.AddTool(&mcp.Tool{Name: extraTool, InputSchema: schema}, handler)
	}
	return s
}

// relayRefreshConfig returns profiles "src" (the base, served by srcHTTP so that its tools can change)
// and "dst", with the relay tool "relay" and the refresh tool "refresh".
func relayRefreshConfig(t *testing.T, srcHTTP *upstreamHTTP, dst *relayUpstream) *config.Config {
	t.Helper()
	return &config.Config{
		ProfileArg:       "profile",
		ConfirmArg:       "confirm_profile",
		BaseProfile:      "src",
		DefaultProfile:   "src",
		SchemaMismatch:   config.SchemaMismatchSilent,
		RelayTool:        "relay",
		RefreshToolsTool: "refresh",
		RelayRules: map[string]config.RelayRule{
			"copy": {SourceTool: "export_page", TargetTool: "import_page", Fields: map[string]string{"package": "package", "sha256": "digest"}},
		},
		Profiles: map[string]config.Profile{
			"src": httpProfile(srcHTTP, nil),
			"dst": httpProfile(startUpstream(t, dst.Server, nil), nil),
		},
	}
}

// A refresh replaces the definitions that the relay tool checks: readOnlyHint of the source tool
// and the existence of the target tool.
func TestRelayAfterRefresh(t *testing.T) {
	for _, tc := range []struct {
		name       string
		readOnly   bool
		importTool bool
		want       string
	}{
		{"source tool no longer read-only", false, true, `source tool "export_page" is not a read-only tool`},
		{"target tool removed from the base", true, false, `target tool "import_page" does not exist`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srcHTTP := startUpstream(t, newRelayVariant(true, true, ""), nil)
			dst := newRelayUpstream(true)
			_, d := startProxy(t, relayRefreshConfig(t, srcHTTP, dst))
			args := map[string]any{"rule": "copy", "source": "src", "target": "dst"}

			if res := relayCall(t, d, args); res.IsError || dst.callCount("import_page") != 1 {
				t.Fatalf("before the refresh: got %v %q, target calls %d", res.IsError, text(t, res), dst.callCount("import_page"))
			}

			srcHTTP.server.Store(newRelayVariant(tc.readOnly, tc.importTool, ""))
			if res := call(t, d, "refresh", nil); res.IsError {
				t.Fatalf("refresh: %q", text(t, res))
			}

			res := relayCall(t, d, args)
			if !res.IsError || !strings.Contains(text(t, res), tc.want) {
				t.Errorf("after the refresh: got %v %q, want %q", res.IsError, text(t, res), tc.want)
			}
			if n := dst.callCount("import_page"); n != 1 {
				t.Errorf("target calls = %d, want 1 (none after the refresh)", n)
			}
		})
	}
}

// The refresh applies the builtin name check of startup, including the relay tool.
func TestRefreshRefusesRelayToolNameConflict(t *testing.T) {
	srcHTTP := startUpstream(t, newRelayVariant(true, true, ""), nil)
	dst := newRelayUpstream(true)
	_, d := startProxy(t, relayRefreshConfig(t, srcHTTP, dst))

	srcHTTP.server.Store(newRelayVariant(true, true, "relay"))
	res := call(t, d, "refresh", nil)
	if want := `builtin tool name "relay" conflicts with an upstream tool`; !res.IsError || !strings.Contains(text(t, res), want) {
		t.Errorf("refresh: got %v %q, want %q", res.IsError, text(t, res), want)
	}
	// The relay tool is still the builtin one.
	if res := relayCall(t, d, map[string]any{"rule": "copy", "source": "src", "target": "dst"}); res.IsError || dst.callCount("import_page") != 1 {
		t.Errorf("relay after the refused refresh: got %v %q, target calls %d", res.IsError, text(t, res), dst.callCount("import_page"))
	}
}

// With resources "namespaced", the server instructions say that relay result URIs belong to the target.
func TestNamespacedInstructionsNameRelay(t *testing.T) {
	srcHTTP := startUpstream(t, newRelayVariant(true, true, ""), nil)
	cfg := relayRefreshConfig(t, srcHTTP, newRelayUpstream(true))
	cfg.Resources = config.ResourcesNamespaced
	_, d := startProxy(t, cfg)
	got := d.session.InitializeResult().Instructions
	want := namespacedInstructions + " For relay, URIs in its result belong to the target profile."
	if got != want {
		t.Errorf("instructions = %q, want %q", got, want)
	}
}

// With resources "namespaced", the relay rewrites resource_link URIs of the target result to the target
// profile, and its description ends with the URI sentence. With "none", both stay unchanged.
func TestRelayNamespacesTargetResult(t *testing.T) {
	for _, tc := range []struct {
		resources, wantURI string
		wantSuffix         bool
	}{
		{config.ResourcesNamespaced, "wiki+dst://page/1", true},
		{config.ResourcesNone, "wiki://page/1", false},
	} {
		t.Run(tc.resources, func(t *testing.T) {
			src, dst := newRelayUpstream(true), newRelayUpstream(true)
			dst.importLink.Store(true)
			cfg := relayConfig(t, src, dst, false)
			cfg.Resources = tc.resources
			_, d := startProxy(t, cfg)
			res := relayCall(t, d, map[string]any{"rule": "copy", "source": "src", "target": "dst"})
			if res.IsError || len(res.Content) != 1 {
				t.Fatalf("got %v %+v", res.IsError, res.Content)
			}
			link, ok := res.Content[0].(*mcp.ResourceLink)
			if !ok || link.URI != tc.wantURI {
				t.Errorf("content = %+v, want resource_link %q", res.Content[0], tc.wantURI)
			}
			if got := strings.HasSuffix(toolDescription(t, d, "relay"), " "+relayURIDescription); got != tc.wantSuffix {
				t.Errorf("relay description ends with the URI sentence = %v, want %v", got, tc.wantSuffix)
			}
		})
	}
}
