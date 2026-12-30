package proxy

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/386jp/mcp-profiles/internal/config"
)

// relayUpstream serves the tools "export_page" (read-only), "export_write" (no annotations) and
// "import_page" (no annotations). It counts every tools/call request per tool name, also for a
// tool it does not have, and keeps the arguments of the last call per tool.
type relayUpstream struct {
	*mcp.Server
	exportText atomic.Value // string, the text returned by the export tools
	exportErr  atomic.Bool
	// rpcErr makes the export tools fail with a JSON-RPC error instead of a result.
	rpcErr atomic.Bool
	// importErr makes import_page return an error result, importRPCErr a JSON-RPC error.
	importErr    atomic.Bool
	importRPCErr atomic.Bool
	// importLink makes import_page return a resource_link.
	importLink atomic.Bool

	mu    sync.Mutex
	calls map[string]int
	last  map[string]map[string]any
}

// newRelayUpstream returns the fake. With importTool false, it has no "import_page", as a read-only backend.
func newRelayUpstream(importTool bool) *relayUpstream {
	u := &relayUpstream{
		Server: mcp.NewServer(&mcp.Implementation{Name: "relay"}, nil),
		calls:  map[string]int{},
		last:   map[string]map[string]any{},
	}
	u.exportText.Store(`{"package": "PKG", "sha256": "abc", "extra": "SECRET"}`)
	u.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			if params, ok := req.GetParams().(*mcp.CallToolParamsRaw); ok && method == "tools/call" {
				u.mu.Lock()
				u.calls[params.Name]++
				u.mu.Unlock()
				if params.Name == "import_page" && u.importRPCErr.Load() {
					return nil, &jsonrpc.Error{Code: jsonrpc.CodeInternalError, Message: "import rejected"}
				}
				if strings.HasPrefix(params.Name, "export") && u.rpcErr.Load() {
					return nil, &jsonrpc.Error{Code: jsonrpc.CodeInternalError, Message: "SECRET rpc failure"}
				}
			}
			return next(ctx, method, req)
		}
	})
	schema := map[string]any{"type": "object"}
	handler := func(_ context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		var args map[string]any
		_ = json.Unmarshal(req.Params.Arguments, &args)
		u.mu.Lock()
		u.last[req.Params.Name] = args
		u.mu.Unlock()
		if strings.HasPrefix(req.Params.Name, "export") {
			res := &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: u.exportText.Load().(string)}}}
			res.IsError = u.exportErr.Load()
			return res, nil
		}
		if u.importErr.Load() {
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "import failed"}}, IsError: true}, nil
		}
		if u.importLink.Load() {
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.ResourceLink{URI: "wiki://page/1", Name: "page"}}}, nil
		}
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "imported"}}}, nil
	}
	u.AddTool(&mcp.Tool{Name: "export_page", InputSchema: schema, Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true}}, handler)
	u.AddTool(&mcp.Tool{Name: "export_write", InputSchema: schema}, handler)
	if importTool {
		u.AddTool(&mcp.Tool{Name: "import_page", InputSchema: schema}, handler)
	}
	return u
}

func (u *relayUpstream) callCount(tool string) int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.calls[tool]
}

func (u *relayUpstream) lastArgs(tool string) map[string]any {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.last[tool]
}

// relayConfig returns a config with the profiles "src" and "dst" and a relay tool "relay"
// with the rules "copy" (export_page to import_page) and "unsafe" (export_write to import_page).
func relayConfig(t *testing.T, src, dst *relayUpstream, protectedDst bool) *config.Config {
	t.Helper()
	dstProfile := httpProfile(startUpstream(t, dst.Server, nil), nil)
	dstProfile.Protected = protectedDst
	return &config.Config{
		ProfileArg:     "profile",
		ConfirmArg:     "confirm_profile",
		BaseProfile:    "src",
		DefaultProfile: "src",
		SchemaMismatch: config.SchemaMismatchFail,
		RelayTool:      "relay",
		RelayRules: map[string]config.RelayRule{
			"copy":   {SourceTool: "export_page", TargetTool: "import_page", Fields: map[string]string{"package": "package", "sha256": "digest"}},
			"unsafe": {SourceTool: "export_write", TargetTool: "import_page", Fields: map[string]string{"package": "package"}},
		},
		Profiles: map[string]config.Profile{
			"src": httpProfile(startUpstream(t, src.Server, nil), nil),
			"dst": dstProfile,
		},
	}
}

func relayCall(t *testing.T, d *downstream, args map[string]any) *mcp.CallToolResult {
	t.Helper()
	return call(t, d, "relay", args)
}

// R1: the target receives exactly the mapped fields and the caller's target_args.
func TestRelayPassesOnlyMappedFields(t *testing.T) {
	src, dst := newRelayUpstream(true), newRelayUpstream(true)
	_, d := startProxy(t, relayConfig(t, src, dst, false))

	res := relayCall(t, d, map[string]any{
		"rule": "copy", "source": "src", "target": "dst",
		"source_args": map[string]any{"title": "Page"},
		"target_args": map[string]any{"dry_run": true},
	})
	if res.IsError || text(t, res) != "imported" {
		t.Fatalf("got %v %q", res.IsError, text(t, res))
	}
	want := map[string]any{"package": "PKG", "digest": "abc", "dry_run": true}
	if got := dst.lastArgs("import_page"); !reflect.DeepEqual(got, want) {
		t.Errorf("target arguments = %v, want %v", got, want)
	}
	if n := dst.callCount("import_page"); n != 1 {
		t.Errorf("target calls = %d, want 1", n)
	}
	if got, want := src.lastArgs("export_page"), map[string]any{"title": "Page"}; !reflect.DeepEqual(got, want) {
		t.Errorf("source arguments = %v, want %v", got, want)
	}
	// The whole result, including structuredContent and _meta, must hold no source value.
	b, err := json.Marshal(res)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"PKG", "abc", "SECRET"} {
		if strings.Contains(string(b), secret) {
			t.Errorf("result contains source value %q: %s", secret, b)
		}
	}

	t.Run("a source field that is null is passed as null", func(t *testing.T) {
		src.exportText.Store(`{"package": null, "sha256": "abc"}`)
		res := relayCall(t, d, map[string]any{"rule": "copy", "source": "src", "target": "dst"})
		if res.IsError {
			t.Fatalf("got %q", text(t, res))
		}
		want := map[string]any{"package": nil, "digest": "abc"}
		if got := dst.lastArgs("import_page"); !reflect.DeepEqual(got, want) {
			t.Errorf("target arguments = %v, want %v", got, want)
		}
	})

	t.Run("a target_args key that the rule sets is refused", func(t *testing.T) {
		srcBefore, dstBefore := src.callCount("export_page"), dst.callCount("import_page")
		res := relayCall(t, d, map[string]any{
			"rule": "copy", "source": "src", "target": "dst",
			"target_args": map[string]any{"digest": "forged"},
		})
		if !res.IsError || !strings.Contains(text(t, res), `"digest"`) {
			t.Errorf("got %v %q", res.IsError, text(t, res))
		}
		if src.callCount("export_page") != srcBefore || dst.callCount("import_page") != dstBefore {
			t.Errorf("calls: source %d, target %d", src.callCount("export_page")-srcBefore, dst.callCount("import_page")-dstBefore)
		}
	})
}

// R2: a refused relay makes no call to the target, and none to the source either.
func TestRelayRefusesWithoutTargetCall(t *testing.T) {
	t.Run("protected target without confirm", func(t *testing.T) {
		src, dst := newRelayUpstream(true), newRelayUpstream(true)
		_, d := startProxy(t, relayConfig(t, src, dst, true))
		for _, confirm := range []any{nil, "src", "", 1} {
			args := map[string]any{"rule": "copy", "source": "src", "target": "dst"}
			if confirm != nil {
				args["confirm_profile"] = confirm
			}
			res := relayCall(t, d, args)
			want := `profile "dst" is protected; repeat its name in argument "confirm_profile" to call "import_page"`
			if !res.IsError || text(t, res) != want {
				t.Errorf("confirm %v: got %v %q", confirm, res.IsError, text(t, res))
			}
		}
		if src.callCount("export_page") != 0 || dst.callCount("import_page") != 0 {
			t.Errorf("calls: source %d, target %d, want 0", src.callCount("export_page"), dst.callCount("import_page"))
		}

		// With the confirmation, the relay runs and the argument is not forwarded.
		res := relayCall(t, d, map[string]any{"rule": "copy", "source": "src", "target": "dst", "confirm_profile": "dst"})
		if res.IsError || dst.callCount("import_page") != 1 {
			t.Fatalf("got %v %q, target calls %d", res.IsError, text(t, res), dst.callCount("import_page"))
		}
		if got, want := dst.lastArgs("import_page"), map[string]any{"package": "PKG", "digest": "abc"}; !reflect.DeepEqual(got, want) {
			t.Errorf("target arguments = %v, want %v", got, want)
		}
	})

	t.Run("source tool that is not read-only", func(t *testing.T) {
		src, dst := newRelayUpstream(true), newRelayUpstream(true)
		_, d := startProxy(t, relayConfig(t, src, dst, false))
		res := relayCall(t, d, map[string]any{"rule": "unsafe", "source": "src", "target": "dst"})
		if !res.IsError || !strings.Contains(text(t, res), `"unsafe"`) || !strings.Contains(text(t, res), "not a read-only tool") {
			t.Errorf("got %v %q", res.IsError, text(t, res))
		}
		if src.callCount("export_write") != 0 || dst.callCount("import_page") != 0 {
			t.Errorf("calls: source %d, target %d, want 0", src.callCount("export_write"), dst.callCount("import_page"))
		}
	})

	t.Run("target without the target tool", func(t *testing.T) {
		src, dst := newRelayUpstream(true), newRelayUpstream(false)
		cfg := relayConfig(t, src, dst, false)
		cfg.SchemaMismatch = config.SchemaMismatchSilent
		_, d := startProxy(t, cfg)
		res := relayCall(t, d, map[string]any{"rule": "copy", "source": "src", "target": "dst"})
		if !res.IsError || !strings.Contains(text(t, res), "differs from its definition") {
			t.Errorf("got %v %q", res.IsError, text(t, res))
		}
		if n := dst.callCount("import_page"); n != 0 {
			t.Errorf("target tools/call requests for import_page = %d, want 0", n)
		}
		if n := src.callCount("export_page"); n != 0 {
			t.Errorf("source calls = %d, want 0", n)
		}
	})

	t.Run("target without the target tool in lazy mode", func(t *testing.T) {
		src, dst := newRelayUpstream(true), newRelayUpstream(false)
		cfg := relayConfig(t, src, dst, false)
		cfg.SchemaMismatch = config.SchemaMismatchSilent
		cfg.Lazy = config.Lazy{Enabled: true, MaxConnected: 2}
		_, d := startProxy(t, cfg)
		// The mismatch is known only after the target connects, so the source is called once.
		res := relayCall(t, d, map[string]any{"rule": "copy", "source": "src", "target": "dst"})
		if !res.IsError || !strings.Contains(text(t, res), "differs from its definition") {
			t.Errorf("got %v %q", res.IsError, text(t, res))
		}
		if n := dst.callCount("import_page"); n != 0 {
			t.Errorf("target tools/call requests for import_page = %d, want 0", n)
		}
	})
}

// R3: a source result over relayMaxBytes is not passed on.
func TestRelayMaxBytes(t *testing.T) {
	src, dst := newRelayUpstream(true), newRelayUpstream(true)
	cfg := relayConfig(t, src, dst, false)
	limit := 65536
	cfg.RelayMaxBytes = &limit
	_, d := startProxy(t, cfg)

	big := fmt.Sprintf(`{"package": "%s", "sha256": "abc"}`, strings.Repeat("A", 70_000))
	src.exportText.Store(big)
	res := relayCall(t, d, map[string]any{"rule": "copy", "source": "src", "target": "dst"})
	if !res.IsError || !strings.Contains(text(t, res), "exceeds relayMaxBytes 65536") {
		t.Errorf("got %v %q", res.IsError, text(t, res))
	}
	if strings.Contains(text(t, res), "AAAA") {
		t.Errorf("error contains source data")
	}
	if n := dst.callCount("import_page"); n != 0 {
		t.Errorf("target calls = %d, want 0", n)
	}

	// Exactly at the limit, the relay runs.
	pad := limit - len(`{"package": "", "sha256": "abc"}`)
	src.exportText.Store(fmt.Sprintf(`{"package": "%s", "sha256": "abc"}`, strings.Repeat("A", pad)))
	res = relayCall(t, d, map[string]any{"rule": "copy", "source": "src", "target": "dst"})
	if res.IsError || dst.callCount("import_page") != 1 {
		t.Errorf("at the limit: got %v %q, target calls %d", res.IsError, text(t, res), dst.callCount("import_page"))
	}
}

func TestRelayRefusesBadSourceResult(t *testing.T) {
	for _, tc := range []struct {
		name  string
		text  string
		isErr bool
		rpc   bool
		want  string
	}{
		{"error result", "SECRET failure", true, false, "returned an error"},
		{"JSON-RPC error", "", false, true, "failed"},
		{"not JSON", "SECRET text", false, false, "not a JSON object"},
		{"JSON array", `["SECRET"]`, false, false, "not a JSON object"},
		{"JSON null", `null`, false, false, "not a JSON object"},
		{"missing field", `{"package": "SECRET"}`, false, false, `has no field "sha256"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src, dst := newRelayUpstream(true), newRelayUpstream(true)
			_, d := startProxy(t, relayConfig(t, src, dst, false))
			src.exportText.Store(tc.text)
			src.exportErr.Store(tc.isErr)
			src.rpcErr.Store(tc.rpc)
			res := relayCall(t, d, map[string]any{"rule": "copy", "source": "src", "target": "dst"})
			got := text(t, res)
			if !res.IsError || !strings.Contains(got, tc.want) || strings.Contains(got, "SECRET") {
				t.Errorf("got %v %q", res.IsError, got)
			}
			if n := dst.callCount("import_page"); n != 0 {
				t.Errorf("target calls = %d, want 0", n)
			}
		})
	}
}

func TestRelayRefusesBadArguments(t *testing.T) {
	src, dst := newRelayUpstream(true), newRelayUpstream(true)
	_, d := startProxy(t, relayConfig(t, src, dst, false))
	for name, args := range map[string]map[string]any{
		"unknown rule":       {"rule": "nope", "source": "src", "target": "dst"},
		"missing rule":       {"source": "src", "target": "dst"},
		"unknown source":     {"rule": "copy", "source": "other", "target": "dst"},
		"unknown target":     {"rule": "copy", "source": "src", "target": "other"},
		"source_args string": {"rule": "copy", "source": "src", "target": "dst", "source_args": "x"},
		"target_args array":  {"rule": "copy", "source": "src", "target": "dst", "target_args": []any{1}},
	} {
		if res := relayCall(t, d, args); !res.IsError {
			t.Errorf("%s: got %q, want an error", name, text(t, res))
		}
	}
	if src.callCount("export_page") != 0 || dst.callCount("import_page") != 0 {
		t.Errorf("calls: source %d, target %d, want 0", src.callCount("export_page"), dst.callCount("import_page"))
	}
}

func TestRelayTool(t *testing.T) {
	src, dst := newRelayUpstream(true), newRelayUpstream(true)
	t.Run("schema", func(t *testing.T) {
		_, d := startProxy(t, relayConfig(t, src, dst, false))
		tool := findTool(t, d, "relay")
		if tool.Annotations != nil {
			t.Errorf("annotations = %+v, want none", tool.Annotations)
		}
		schema := tool.InputSchema.(map[string]any)
		props := schema["properties"].(map[string]any)
		if len(props) != 5 {
			t.Errorf("properties = %v", props)
		}
		if got, want := props["rule"].(map[string]any)["enum"], []any{"copy", "unsafe"}; !reflect.DeepEqual(got, want) {
			t.Errorf("rule enum = %v, want %v", got, want)
		}
		for _, name := range []string{"source", "target"} {
			if got, want := props[name].(map[string]any)["enum"], []any{"dst", "src"}; !reflect.DeepEqual(got, want) {
				t.Errorf("%s enum = %v, want %v", name, got, want)
			}
		}
		if got, want := schema["required"], []any{"rule", "source", "target"}; !reflect.DeepEqual(got, want) {
			t.Errorf("required = %v, want %v", got, want)
		}
		if !strings.Contains(tool.Description, "copy: export_page -> import_page") {
			t.Errorf("description = %q", tool.Description)
		}
	})
	t.Run("confirm property only with a protected profile", func(t *testing.T) {
		_, d := startProxy(t, relayConfig(t, src, dst, true))
		props := findTool(t, d, "relay").InputSchema.(map[string]any)["properties"].(map[string]any)
		if _, ok := props["confirm_profile"]; !ok || len(props) != 6 {
			t.Errorf("properties = %v", props)
		}
	})
	t.Run("confirm key inside target_args is passed on", func(t *testing.T) {
		_, d := startProxy(t, relayConfig(t, src, dst, true))
		res := relayCall(t, d, map[string]any{
			"rule": "copy", "source": "src", "target": "dst", "confirm_profile": "dst",
			"target_args": map[string]any{"confirm_profile": "mine"},
		})
		if res.IsError {
			t.Fatalf("got %q", text(t, res))
		}
		want := map[string]any{"package": "PKG", "digest": "abc", "confirm_profile": "mine"}
		if got := dst.lastArgs("import_page"); !reflect.DeepEqual(got, want) {
			t.Errorf("target arguments = %v, want %v", got, want)
		}
	})
	t.Run("name conflict with an upstream tool", func(t *testing.T) {
		cfg := relayConfig(t, src, dst, false)
		cfg.RelayTool = "export_page"
		err := New(cfg, Options{}).Start(context.Background())
		if err == nil || !strings.Contains(err.Error(), `builtin tool name "export_page" conflicts`) {
			t.Errorf("Start err = %v", err)
		}
	})
}

func TestRelayInertWithoutRelayTool(t *testing.T) {
	src, dst := newRelayUpstream(true), newRelayUpstream(true)
	cfg := relayConfig(t, src, dst, false)
	cfg.RelayTool, cfg.RelayRules = "", nil
	_, d := startProxy(t, cfg)
	res, err := d.session.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tool := range res.Tools {
		names = append(names, tool.Name)
	}
	if want := []string{"export_page", "export_write", "import_page"}; !reflect.DeepEqual(names, want) {
		t.Errorf("tools = %v, want %v", names, want)
	}
}

// findTool returns the listed tool with the given name.
func findTool(t *testing.T, d *downstream, name string) *mcp.Tool {
	t.Helper()
	res, err := d.session.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range res.Tools {
		if tool.Name == name {
			return tool
		}
	}
	t.Fatalf("tool %q is not listed", name)
	return nil
}

// The target result is returned unchanged (spec 2.1 step 5), also when it is an error. A transport or
// JSON-RPC error of the target is returned with its text. The import_page contract keeps slot content
// and base64 out of its results. A change to this behaviour must change this test.
func TestRelayReturnsTargetErrorsUnchanged(t *testing.T) {
	t.Run("error result", func(t *testing.T) {
		src, dst := newRelayUpstream(true), newRelayUpstream(true)
		_, d := startProxy(t, relayConfig(t, src, dst, false))
		dst.importErr.Store(true)
		res := relayCall(t, d, map[string]any{"rule": "copy", "source": "src", "target": "dst"})
		if !res.IsError || text(t, res) != "import failed" {
			t.Errorf("got %v %q", res.IsError, text(t, res))
		}
		if n := dst.callCount("import_page"); n != 1 {
			t.Errorf("target calls = %d, want 1", n)
		}
	})
	t.Run("JSON-RPC error", func(t *testing.T) {
		src, dst := newRelayUpstream(true), newRelayUpstream(true)
		_, d := startProxy(t, relayConfig(t, src, dst, false))
		dst.importRPCErr.Store(true)
		res := relayCall(t, d, map[string]any{"rule": "copy", "source": "src", "target": "dst"})
		want := `profile "dst": calling "tools/call": import rejected`
		if !res.IsError || text(t, res) != want {
			t.Errorf("got %v %q, want %q", res.IsError, text(t, res), want)
		}
		if n := dst.callCount("import_page"); n != 1 {
			t.Errorf("target calls = %d, want 1", n)
		}
	})
}
