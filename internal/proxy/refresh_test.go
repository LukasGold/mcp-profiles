package proxy

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/386jp/mcp-profiles/internal/config"
)

// newRefreshServer returns a server with the tool "echo" and "extra". With updated, it has
// instead "echo" with another description and "added".
func newRefreshServer(label string, updated bool) *mcp.Server {
	s := mcp.NewServer(&mcp.Implementation{Name: label}, nil)
	desc := "echo on " + label
	if updated {
		desc = "updated echo on " + label
	}
	mcp.AddTool(s, &mcp.Tool{Name: "echo", Description: desc},
		func(_ context.Context, _ *mcp.CallToolRequest, args echoArgs) (*mcp.CallToolResult, any, error) {
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: label + ":" + args.Text}}}, nil, nil
		})
	name := "extra"
	if updated {
		name = "added"
	}
	mcp.AddTool(s, &mcp.Tool{Name: name}, func(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, any, error) {
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: name + " on " + label}}}, nil, nil
	})
	return s
}

// toolNames returns the sorted tool names and the descriptions of the tools of a downstream.
func toolNames(t *testing.T, d *downstream) ([]string, map[string]string) {
	t.Helper()
	res, err := d.session.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	descs := map[string]string{}
	for _, tool := range res.Tools {
		names = append(names, tool.Name)
		descs[tool.Name] = tool.Description
	}
	slices.Sort(names)
	return names, descs
}

// refreshDiff calls the refresh tool and returns the decoded result.
func refreshDiff(t *testing.T, d *downstream) refreshResult {
	t.Helper()
	res := call(t, d, "refresh_tools", nil)
	if res.IsError {
		t.Fatalf("refresh failed: %s", text(t, res))
	}
	raw := text(t, res)
	var got refreshResult
	if err := json.Unmarshal([]byte(raw), &got); err != nil {
		t.Fatalf("result %q: %v", raw, err)
	}
	// Empty lists must be arrays, not null.
	if strings.Contains(raw, "null") {
		t.Errorf("result contains null: %s", raw)
	}
	return got
}

// R4: the refresh tool returns what changed, and the next tools/list shows the new tools.
func TestRefreshTools(t *testing.T) {
	up := startUpstream(t, newRefreshServer("dev", false), nil)
	cfg := &config.Config{
		ProfileArg:       "profile",
		DefaultProfile:   "dev",
		RefreshToolsTool: "refresh_tools",
		Profiles:         map[string]config.Profile{"dev": httpProfile(up, nil)},
	}
	_, d := startProxy(t, cfg)

	names, descs := toolNames(t, d)
	if want := []string{"echo", "extra", "refresh_tools"}; !reflect.DeepEqual(names, want) {
		t.Fatalf("tools before = %v, want %v", names, want)
	}
	if got := descs["echo"]; got != "echo on dev" {
		t.Fatalf("description before = %q", got)
	}

	// Nothing changed yet.
	if got, want := refreshDiff(t, d), (refreshResult{Added: []string{}, Removed: []string{}, Changed: []string{}}); !reflect.DeepEqual(got, want) {
		t.Errorf("refresh without change = %+v, want %+v", got, want)
	}

	up.server.Store(newRefreshServer("dev", true))

	got := refreshDiff(t, d)
	want := refreshResult{Added: []string{"added"}, Removed: []string{"extra"}, Changed: []string{"echo"}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("refresh = %+v, want %+v", got, want)
	}

	names, descs = toolNames(t, d)
	if want := []string{"added", "echo", "refresh_tools"}; !reflect.DeepEqual(names, want) {
		t.Errorf("tools after = %v, want %v", names, want)
	}
	if got := descs["echo"]; got != "updated echo on dev" {
		t.Errorf("description after = %q", got)
	}
	if got := text(t, call(t, d, "added", nil)); got != "added on dev" {
		t.Errorf("added = %q", got)
	}
	if got := text(t, call(t, d, "echo", map[string]any{"text": "hi"})); got != "dev:hi" {
		t.Errorf("echo = %q", got)
	}
	if res, err := d.session.CallTool(context.Background(), &mcp.CallToolParams{Name: "extra"}); err == nil && !res.IsError {
		t.Errorf("a removed tool can be called: %v", res)
	}

	// A second refresh finds nothing new.
	if got, want := refreshDiff(t, d), (refreshResult{Added: []string{}, Removed: []string{}, Changed: []string{}}); !reflect.DeepEqual(got, want) {
		t.Errorf("second refresh = %+v, want %+v", got, want)
	}
}

func TestRefreshToolsFailMode(t *testing.T) {
	a := startUpstream(t, newRefreshServer("a", false), nil)
	b := startUpstream(t, newRefreshServer("b", false), nil)
	cfg := &config.Config{
		ProfileArg:       "profile",
		BaseProfile:      "a",
		DefaultProfile:   "a",
		SchemaMismatch:   config.SchemaMismatchFail,
		RefreshToolsTool: "refresh_tools",
		ListProfilesTool: "list_profiles",
		ReconnectTool:    "reconnect_profile",
		Profiles:         map[string]config.Profile{"a": httpProfile(a, nil), "b": httpProfile(b, nil)},
	}
	_, d := startProxy(t, cfg)
	before, descs := toolNames(t, d)

	// Only the base profile changes its tools, so the profiles would differ.
	a.server.Store(newRefreshServer("a", true))
	res := call(t, d, "refresh_tools", nil)
	if !res.IsError || !strings.Contains(text(t, res), `profile "b": tools differ from base profile "a"`) {
		t.Fatalf("refresh = %v %q", res.IsError, text(t, res))
	}
	after, afterDescs := toolNames(t, d)
	if !reflect.DeepEqual(after, before) || !reflect.DeepEqual(afterDescs, descs) {
		t.Errorf("tools changed after a refused refresh: %v %v", after, afterDescs)
	}
	if got := text(t, call(t, d, "extra", map[string]any{"profile": "b"})); got != "extra on b" {
		t.Errorf("extra = %q", got)
	}

	// The refused refresh must not have changed the snapshot of b: with the new snapshot,
	// the reconnect would find b different and disable it.
	call(t, d, "reconnect_profile", map[string]any{"profile": "b"})
	if got := statuses(t, d)["b"]; got != "active" {
		t.Errorf("profile b is %s after a refused refresh and a reconnect", got)
	}

	// Once the other profile has the same tools, the refresh works.
	b.server.Store(newRefreshServer("b", true))
	want := refreshResult{Added: []string{"added"}, Removed: []string{"extra"}, Changed: []string{"echo"}}
	if got := refreshDiff(t, d); !reflect.DeepEqual(got, want) {
		t.Errorf("refresh = %+v, want %+v", got, want)
	}
	if got := text(t, call(t, d, "added", map[string]any{"profile": "b"})); got != "added on b" {
		t.Errorf("added = %q", got)
	}
}

func TestRefreshToolsHiddenBase(t *testing.T) {
	for _, lazy := range []config.Lazy{{}, {Enabled: true, MaxConnected: 1}} {
		t.Run(fmt.Sprintf("lazy=%v", lazy.Enabled), func(t *testing.T) {
			ref := startUpstream(t, newRefreshServer("reference", false), nil)
			dev := startUpstream(t, newRefreshServer("dev", false), nil)
			cfg := &config.Config{
				ProfileArg:       "profile",
				BaseProfile:      "reference",
				DefaultProfile:   "dev",
				RefreshToolsTool: "refresh_tools",
				Lazy:             lazy,
				Profiles: map[string]config.Profile{
					"reference": {Type: config.TypeHTTP, URL: ref.url, Hidden: true},
					"dev":       httpProfile(dev, nil),
				},
			}
			p, d := startProxy(t, cfg)
			if got := p.upstreams["reference"].State().Status; got == "active" {
				t.Fatalf("hidden base is %s before the refresh", got)
			}

			ref.server.Store(newRefreshServer("reference", true))
			dev.server.Store(newRefreshServer("dev", true))
			want := refreshResult{Added: []string{"added"}, Removed: []string{"extra"}, Changed: []string{"echo"}}
			if got := refreshDiff(t, d); !reflect.DeepEqual(got, want) {
				t.Errorf("refresh = %+v, want %+v", got, want)
			}
			if got := p.upstreams["reference"].State().Status; got == "active" {
				t.Errorf("the refresh changed the state of the hidden base to %s", got)
			}
			if got := text(t, call(t, d, "added", nil)); got != "added on dev" {
				t.Errorf("added = %q", got)
			}
		})
	}
}

func TestRefreshToolsInertWithoutKey(t *testing.T) {
	up := startUpstream(t, newRefreshServer("dev", false), nil)
	cfg := &config.Config{
		ProfileArg:     "profile",
		DefaultProfile: "dev",
		Profiles:       map[string]config.Profile{"dev": httpProfile(up, nil)},
	}
	_, d := startProxy(t, cfg)
	names, _ := toolNames(t, d)
	if want := []string{"echo", "extra"}; !reflect.DeepEqual(names, want) {
		t.Errorf("tools = %v, want %v", names, want)
	}
}

func TestRefreshToolsWarnMode(t *testing.T) {
	a := startUpstream(t, newRefreshServer("a", false), nil)
	b := startUpstream(t, newRefreshServer("b", false), nil)
	cfg := &config.Config{
		ProfileArg:       "profile",
		BaseProfile:      "a",
		DefaultProfile:   "a",
		SchemaMismatch:   config.SchemaMismatchWarn,
		RefreshToolsTool: "refresh_tools",
		ListProfilesTool: "list_profiles",
		Profiles:         map[string]config.Profile{"a": httpProfile(a, nil), "b": httpProfile(b, nil)},
	}
	_, d := startProxy(t, cfg)
	if got := listProfiles(t, d)["b"].MismatchedTools; len(got) != 0 {
		t.Fatalf("mismatchedTools before = %+v", got)
	}

	// Only the base changes, so profile b lacks the new tool.
	a.server.Store(newRefreshServer("a", true))
	want := refreshResult{Added: []string{"added"}, Removed: []string{"extra"}, Changed: []string{"echo"}}
	if got := refreshDiff(t, d); !reflect.DeepEqual(got, want) {
		t.Fatalf("refresh = %+v, want %+v", got, want)
	}
	states := listProfiles(t, d)
	if got := states["b"].MismatchedTools; len(got) != 1 || got[0].Tool != "added" {
		t.Errorf("mismatchedTools of b = %+v", got)
	}
	if got := states["a"].MismatchedTools; len(got) != 0 {
		t.Errorf("mismatchedTools of a = %+v", got)
	}
	res := call(t, d, "added", map[string]any{"profile": "b"})
	if !res.IsError || !strings.Contains(text(t, res), "differs from its definition") {
		t.Errorf("call to the tool that differs on b = %v %q", res.IsError, text(t, res))
	}
	if got := text(t, call(t, d, "added", map[string]any{"profile": "a"})); got != "added on a" {
		t.Errorf("added on a = %q", got)
	}
}

func TestRefreshToolsUnreachableDisable(t *testing.T) {
	a := startUpstream(t, newRefreshServer("a", false), nil)
	c := startUpstream(t, newRefreshServer("c", false), nil)
	b, setDown := startTogglableUpstream(t, newRefreshServer("b", false))
	cfg := &config.Config{
		ProfileArg:          "profile",
		BaseProfile:         "a",
		DefaultProfile:      "a",
		SchemaMismatch:      config.SchemaMismatchFail,
		UnreachableProfiles: config.UnreachableDisable,
		RefreshToolsTool:    "refresh_tools",
		ListProfilesTool:    "list_profiles",
		Profiles:            map[string]config.Profile{"a": httpProfile(a, nil), "b": httpProfile(b, nil), "c": httpProfile(c, nil)},
	}
	_, d := startProxy(t, cfg)
	setDown(true)

	// c differs from the new base, so the refresh is refused and b is not disabled.
	a.server.Store(newRefreshServer("a", true))
	res := call(t, d, "refresh_tools", nil)
	if !res.IsError || !strings.Contains(text(t, res), `profile "c": tools differ`) {
		t.Fatalf("refresh = %v %q", res.IsError, text(t, res))
	}
	if got := statuses(t, d); got["b"] != "active" {
		t.Errorf("statuses after a refused refresh = %v", got)
	}
	if names, _ := toolNames(t, d); !reflect.DeepEqual(names, []string{"echo", "extra", "list_profiles", "refresh_tools"}) {
		t.Errorf("tools after a refused refresh = %v", names)
	}

	// With c updated too, the refresh succeeds and b, which cannot be read, is disabled.
	c.server.Store(newRefreshServer("c", true))
	want := refreshResult{Added: []string{"added"}, Removed: []string{"extra"}, Changed: []string{"echo"}}
	if got := refreshDiff(t, d); !reflect.DeepEqual(got, want) {
		t.Errorf("refresh = %+v, want %+v", got, want)
	}
	if got := statuses(t, d); got["a"] != "active" || got["b"] != "disabled" || got["c"] != "active" {
		t.Errorf("statuses after the refresh = %v", got)
	}
}

// startTogglableUpstream serves an upstream that answers 503 while down is set.
func startTogglableUpstream(t *testing.T, s *mcp.Server) (*upstreamHTTP, func(down bool)) {
	t.Helper()
	u := &upstreamHTTP{}
	u.server.Store(s)
	var down atomic.Bool
	h := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return u.server.Load() },
		&mcp.StreamableHTTPOptions{Stateless: true})
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if down.Load() {
			http.Error(w, "down", http.StatusServiceUnavailable)
			return
		}
		h.ServeHTTP(w, r)
	}))
	t.Cleanup(ts.Close)
	u.url = ts.URL
	return u, down.Store
}
