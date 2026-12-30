// Package proxy builds the MCP server exposed to clients and routes tool calls to profiles.
package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/386jp/mcp-profiles/internal/config"
	"github.com/386jp/mcp-profiles/internal/toolset"
	"github.com/386jp/mcp-profiles/internal/upstream"
)

// reservedMetaPrefix marks _meta keys owned by the protocol, which the SDK sets per connection.
const reservedMetaPrefix = "io.modelcontextprotocol/"

// Options configures a Proxy.
type Options struct {
	Logger *slog.Logger
	// SDKLogger receives the go-sdk's own logs. Defaults to Logger.
	SDKLogger *slog.Logger
	Version   string
	// Transports overrides upstream transports by profile name. Used in tests.
	Transports map[string]func() mcp.Transport
}

// Proxy bundles the upstreams of all profiles behind one MCP server.
type Proxy struct {
	cfg       *config.Config
	opts      Options
	logger    *slog.Logger
	names     []string // sorted profile names
	visible   []string // names of the profiles that are not hidden
	callable  []string // names of the profiles that are neither hidden nor disabled
	upstreams map[string]*upstream.Upstream
	progress  progressRelay

	recentMu sync.Mutex
	recent   []string // profile names, most recently used first (lazy mode)
	server   *mcp.Server
	// confirmName is the confirmation argument, empty if no callable profile is protected.
	confirmName string
	// baseTools are the definitions of the base profile by tool name, which the relay tool checks.
	// They are set when the server is built and replaced by a refresh.
	baseTools atomic.Pointer[map[string]*mcp.Tool]

	inflight inflight

	// refreshMu serializes refreshes and guards exposed.
	refreshMu sync.Mutex
	exposed   []*mcp.Tool // the tools registered from the upstreams, with the added arguments
}

// New creates the upstreams. Nothing is connected until Start.
func New(cfg *config.Config, opts Options) *Proxy {
	logger := opts.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	if opts.SDKLogger == nil {
		opts.SDKLogger = logger
	}
	p := &Proxy{
		cfg:       cfg,
		opts:      opts,
		logger:    logger,
		upstreams: make(map[string]*upstream.Upstream, len(cfg.Profiles)),
	}
	p.progress.targets = map[string]progressTarget{}
	for name, profile := range cfg.Profiles {
		p.names = append(p.names, name)
		p.upstreams[name] = upstream.New(name, profile, upstream.Options{
			Logger:           logger,
			SDKLogger:        opts.SDKLogger,
			Version:          opts.Version,
			ConnectTimeout:   cfg.StartupTimeout(),
			CallTimeout:      cfg.CallTimeout(),
			OnProgress:       p.progress.forward,
			Transport:        opts.Transports[name],
			Lazy:             cfg.Lazy.Enabled,
			IdleTimeout:      cfg.Lazy.IdleTimeout,
			TolerateMismatch: cfg.ToleratesMismatch(),
			ReportMismatch:   cfg.SchemaMismatch == config.SchemaMismatchWarn,
			Disabled:         profile.Disabled,
		})
	}
	slices.Sort(p.names)
	for _, name := range p.names {
		profile := cfg.Profiles[name]
		if !profile.Hidden {
			p.visible = append(p.visible, name)
		}
		if profile.Callable() {
			p.callable = append(p.callable, name)
		}
	}
	return p
}

// Start connects to every upstream, verifies that their tools match and builds the server.
// In lazy mode, only the base profile is connected, to read the tools.
// On error, all upstreams are closed.
func (p *Proxy) Start(ctx context.Context) error {
	connect := p.connectAll
	if p.cfg.Lazy.Enabled {
		connect = p.connectBase
	}
	tools, err := connect(ctx)
	if err == nil {
		err = p.buildServer(tools)
	}
	if err != nil {
		p.Close()
		return err
	}
	return nil
}

// Server returns the MCP server to expose to clients. Valid after Start.
func (p *Proxy) Server() *mcp.Server { return p.server }

// Shutdown rejects new calls and waits for in-flight calls until ctx is done.
func (p *Proxy) Shutdown(ctx context.Context) error {
	select {
	case <-p.inflight.drain():
		return nil
	case <-ctx.Done():
		return fmt.Errorf("in-flight calls did not finish: %w", ctx.Err())
	}
}

// Close closes all upstreams.
func (p *Proxy) Close() {
	var wg sync.WaitGroup
	for _, u := range p.upstreams {
		wg.Go(func() {
			if err := u.Close(); err != nil {
				p.logger.Warn("failed to close upstream", "profile", u.Name(), "error", err)
			}
		})
	}
	wg.Wait()
}

// baseProfile is the profile whose tool definitions are exposed and compared against.
func (p *Proxy) baseProfile() string { return p.cfg.Base() }

// closeHiddenBase disconnects the base profile once its tools are read, if clients cannot call it.
func (p *Proxy) closeHiddenBase() {
	base := p.baseProfile()
	if p.cfg.Profiles[base].Hidden {
		if err := p.upstreams[base].Close(); err != nil {
			p.logger.Warn("failed to close upstream", "profile", base, "error", err)
		}
	}
}

// connectAll connects in parallel and returns the base profile's tools once all of them match.
// Only the base profile and the callable profiles are connected.
// With unreachableProfiles "disable", a profile other than the base profile that cannot be
// connected is disabled instead of failing the startup, and is not compared.
func (p *Proxy) connectAll(ctx context.Context) ([]*mcp.Tool, error) {
	var (
		wg    sync.WaitGroup
		mu    sync.Mutex
		tools = map[string][]*mcp.Tool{}
		errs  []error
		down  = map[string]bool{}
	)
	base := p.baseProfile()
	connected := p.callable
	if !slices.Contains(connected, base) {
		connected = append(slices.Clone(connected), base)
	}
	for _, name := range connected {
		wg.Go(func() {
			t, err := p.upstreams[name].Connect(ctx)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				if name != base && p.cfg.UnreachableProfiles == config.UnreachableDisable {
					p.logger.Warn("disabled profile", "profile", name, "reason", "connect failed", "error", err)
					p.upstreams[name].MarkUnreachable(err)
					down[name] = true
					return
				}
				errs = append(errs, fmt.Errorf("profile %q: %w", name, err))
				return
			}
			tools[name] = t
		})
	}
	wg.Wait()
	if len(errs) > 0 {
		return nil, errors.Join(errs...)
	}

	if !p.cfg.ToleratesMismatch() {
		for _, name := range connected {
			if name == base || down[name] {
				continue
			}
			diffs, err := toolset.Diff(tools[base], tools[name])
			if err != nil {
				return nil, fmt.Errorf("profile %q: %w", name, err)
			}
			if diffs != nil {
				errs = append(errs, fmt.Errorf("profile %q: tools differ from base profile %q: %s", name, base, toolset.FormatDiff(diffs)))
			}
		}
		if len(errs) > 0 {
			return nil, errors.Join(errs...)
		}
	}
	for _, u := range p.upstreams {
		u.SetExpected(tools[base])
	}
	for _, name := range connected {
		if down[name] {
			continue
		}
		// With schemaMismatch "warn" or "silent", this records the tools that differ instead of failing.
		if err := p.upstreams[name].CheckTools(tools[name]); err != nil {
			return nil, fmt.Errorf("profile %q: %w", name, err)
		}
	}
	p.closeHiddenBase()
	return tools[base], nil
}

// connectBase reads the tools from the base profile only. The other profiles are checked
// against them when they are first used.
func (p *Proxy) connectBase(ctx context.Context) ([]*mcp.Tool, error) {
	base := p.baseProfile()
	tools, err := p.upstreams[base].Connect(ctx)
	if err != nil {
		return nil, fmt.Errorf("profile %q: %w", base, err)
	}
	for _, u := range p.upstreams {
		u.SetExpected(tools)
	}
	if p.cfg.Profiles[base].Hidden {
		p.closeHiddenBase()
	} else if p.cfg.Lazy.KeepBase {
		p.markUsed(base)
	} else {
		p.upstreams[base].Release()
	}
	return tools, nil
}

// markUsed makes name the most recently used profile. In lazy mode, connected profiles
// beyond lazy.maxConnected, oldest first, are disconnected once their running calls finish.
func (p *Proxy) markUsed(name string) {
	if !p.cfg.Lazy.Enabled {
		return
	}
	p.recentMu.Lock()
	defer p.recentMu.Unlock()
	p.recent = slices.DeleteFunc(p.recent, func(n string) bool { return n == name })
	p.recent = slices.Insert(p.recent, 0, name)

	// Count only connected profiles, so that ones already idle do not take a slot.
	connected := 1 // name itself, which is connected or about to be
	for _, other := range p.recent[1:] {
		u := p.upstreams[other]
		if u.State().Status != upstream.StatusActive {
			continue
		}
		if connected < p.cfg.Lazy.MaxConnected {
			connected++
			continue
		}
		// Closing a stdio upstream waits for the process to exit, so do not block the call.
		go u.Release()
	}
}

// exposedTools returns the tools exposed to clients for the base profile's tools.
// It fails if a tool collides with an added argument or with the name of a builtin tool.
func (p *Proxy) exposedTools(tools []*mcp.Tool) ([]*mcp.Tool, error) {
	exposed, err := toolset.WithProfileArg(tools, toolset.ProfileArg{
		Name:              p.cfg.ProfileArg,
		Profiles:          p.callable,
		Default:           p.cfg.DefaultProfile,
		ListToolName:      p.cfg.ListProfilesTool,
		DescriptionPrefix: p.cfg.DescriptionPrefix,
		DescriptionSuffix: p.uriDescription(),
		Description:       p.cfg.ProfileArgDescription,
		ConfirmName:       p.confirmName,
	})
	if err != nil {
		return nil, err
	}
	names := toolset.Names(tools)
	for _, builtin := range []string{p.cfg.ListProfilesTool, p.cfg.ReconnectTool, p.cfg.RelayTool, p.cfg.RefreshToolsTool} {
		if builtin != "" && slices.Contains(names, builtin) {
			return nil, fmt.Errorf("builtin tool name %q conflicts with an upstream tool", builtin)
		}
	}
	return exposed, nil
}

// setBaseTools records the base profile's tool definitions for the relay tool.
func (p *Proxy) setBaseTools(tools []*mcp.Tool) {
	m := make(map[string]*mcp.Tool, len(tools))
	for _, t := range tools {
		m[t.Name] = t
	}
	p.baseTools.Store(&m)
}

// baseTool returns the base profile's definition of the tool.
func (p *Proxy) baseTool(name string) (*mcp.Tool, bool) {
	m := p.baseTools.Load()
	if m == nil {
		return nil, false
	}
	t, ok := (*m)[name]
	return t, ok
}

func (p *Proxy) buildServer(tools []*mcp.Tool) error {
	// The confirmation argument exists only if a client can call a protected profile.
	if p.cfg.HasProtected() {
		p.confirmName = p.cfg.ConfirmArg
	}
	exposed, err := p.exposedTools(tools)
	if err != nil {
		return err
	}
	p.exposed = exposed

	p.setBaseTools(tools)

	serverOpts := &mcp.ServerOptions{
		Logger:                    p.opts.SDKLogger,
		SupportedProtocolVersions: []string{upstream.ModernProtocolVersion},
	}
	if p.resourcesNamespaced() {
		// A non-nil Capabilities replaces the default {"logging":{}}, so keep logging.
		serverOpts.Capabilities = &mcp.ServerCapabilities{
			Logging:   &mcp.LoggingCapabilities{}, //nolint:staticcheck // deprecated, but part of the default that Capabilities replaces
			Resources: &mcp.ResourceCapabilities{},
		}
		serverOpts.Instructions = p.namespacedInstructions()
	}
	server := mcp.NewServer(&mcp.Implementation{Name: "mcp-profiles", Version: p.opts.Version}, serverOpts)
	if p.resourcesNamespaced() {
		server.AddReceivingMiddleware(p.namespacedResources)
	}
	for _, t := range exposed {
		server.AddTool(t, p.forwardTool(t.Name, !toolset.ReadOnly(t)))
	}
	if p.cfg.ListProfilesTool != "" {
		server.AddTool(p.listProfilesTool(), p.track(p.handleListProfiles))
	}
	if p.cfg.ReconnectTool != "" {
		server.AddTool(p.reconnectTool(), p.track(p.handleReconnect))
	}
	if p.cfg.RelayTool != "" {
		server.AddTool(p.relayTool(), p.track(p.handleRelay))
	}
	if p.cfg.RefreshToolsTool != "" {
		server.AddTool(p.refreshTool(), p.track(p.handleRefresh))
	}
	p.server = server
	return nil
}

// track counts in-flight calls and rejects new ones during shutdown.
func (p *Proxy) track(h mcp.ToolHandler) mcp.ToolHandler {
	return func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		if !p.inflight.enter() {
			return errorResult("mcp-profiles is shutting down"), nil
		}
		defer p.inflight.leave()
		return h(ctx, req)
	}
}

// forwardTool returns the handler of a tool. write is false for a tool that declares readOnlyHint.
func (p *Proxy) forwardTool(name string, write bool) mcp.ToolHandler {
	return p.track(func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		args, err := parseArgs(req.Params.Arguments)
		if err != nil {
			return errorResult(err.Error()), nil
		}
		profile, err := p.takeProfile(args)
		if err != nil {
			return errorResult(err.Error()), nil
		}
		// Only a callable profile is protected, and only if the confirmation argument exists.
		// A profile that is disabled in config is rejected by its upstream with the reason.
		target := p.cfg.Profiles[profile]
		if confirm := p.takeConfirm(args); write && p.confirmName != "" && target.Protected && target.Callable() && confirm != profile {
			return errorResult(fmt.Sprintf("profile %q is protected; repeat its name in argument %q to call %q", profile, p.confirmName, name)), nil
		}

		params := &mcp.CallToolParams{
			Name:           name,
			Arguments:      args,
			InputResponses: req.Params.InputResponses,
			RequestState:   req.Params.RequestState,
		}
		for k, v := range req.Params.Meta {
			if strings.HasPrefix(k, reservedMetaPrefix) || k == "progressToken" {
				continue
			}
			if params.Meta == nil {
				params.Meta = mcp.Meta{}
			}
			params.Meta[k] = v
		}
		if token := req.Params.GetProgressToken(); token != nil {
			proxyToken, release := p.progress.register(ctx, req.Session, token)
			defer release()
			params.SetProgressToken(proxyToken)
		}

		p.markUsed(profile)
		res, err := p.upstreams[profile].CallTool(ctx, params)
		if err != nil {
			return errorResult(fmt.Sprintf("profile %q: %v", profile, err)), nil
		}
		// Protocol-owned keys such as the upstream's serverInfo must not reach the client.
		for k := range res.Meta {
			if strings.HasPrefix(k, reservedMetaPrefix) {
				delete(res.Meta, k)
			}
		}
		if p.resourcesNamespaced() {
			namespaceToolResult(res, profile)
		}
		return res, nil
	})
}

// takeProfile removes the profile argument from args and resolves it.
func (p *Proxy) takeProfile(args map[string]json.RawMessage) (string, error) {
	raw, ok := args[p.cfg.ProfileArg]
	delete(args, p.cfg.ProfileArg)
	if !ok || string(raw) == "null" {
		if p.cfg.DefaultProfile == "" {
			return "", fmt.Errorf("argument %q is required; choose one of %s", p.cfg.ProfileArg, strings.Join(p.callable, ", "))
		}
		return p.cfg.DefaultProfile, nil
	}
	var profile string
	if err := json.Unmarshal(raw, &profile); err != nil {
		return "", fmt.Errorf("argument %q must be a string", p.cfg.ProfileArg)
	}
	if !p.isVisible(profile) {
		return "", fmt.Errorf("unknown profile %q; choose one of %s", profile, strings.Join(p.callable, ", "))
	}
	// A disabled profile is rejected by its upstream, with the reason.
	return profile, nil
}

// takeConfirm removes the confirmation argument from args and returns its value.
// It returns an empty string if the argument is missing or not a string.
func (p *Proxy) takeConfirm(args map[string]json.RawMessage) string {
	if p.confirmName == "" {
		return ""
	}
	raw := args[p.confirmName]
	delete(args, p.confirmName)
	var confirm string
	_ = json.Unmarshal(raw, &confirm)
	return confirm
}

// isVisible reports whether name is a profile that clients can see: defined and not hidden.
func (p *Proxy) isVisible(name string) bool {
	profile, ok := p.cfg.Profiles[name]
	return ok && !profile.Hidden
}

func parseArgs(raw json.RawMessage) (map[string]json.RawMessage, error) {
	args := map[string]json.RawMessage{}
	if len(raw) == 0 || string(raw) == "null" {
		return args, nil
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return nil, errors.New("arguments must be a JSON object")
	}
	return args, nil
}

func errorResult(msg string) *mcp.CallToolResult {
	return &mcp.CallToolResult{
		Content: []mcp.Content{&mcp.TextContent{Text: msg}},
		IsError: true,
	}
}

// inflight counts running calls and stops accepting new ones once drained.
type inflight struct {
	mu       sync.Mutex
	n        int
	draining bool
	idle     chan struct{}
}

func (f *inflight) enter() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.draining {
		return false
	}
	f.n++
	return true
}

func (f *inflight) leave() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.n--
	if f.draining && f.n == 0 {
		close(f.idle)
	}
}

// drain stops accepting calls and returns a channel closed when none are running.
func (f *inflight) drain() <-chan struct{} {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.draining {
		f.draining = true
		f.idle = make(chan struct{})
		if f.n == 0 {
			close(f.idle)
		}
	}
	return f.idle
}
