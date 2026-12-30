// Package config loads and validates the mcp-profiles configuration file.
package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"
)

// EnvConfigPath is the environment variable that points to the configuration file.
const EnvConfigPath = "MCP_PROFILES_CONFIG"

// DefaultConfigPath is used when EnvConfigPath is not set.
const DefaultConfigPath = "mcp-profiles.json"

// Values of schemaMismatch.
const (
	// SchemaMismatchFail fails the startup, or disables the profile once running.
	SchemaMismatchFail = "fail"
	// SchemaMismatchWarn keeps the profile, rejects calls to the tools that differ and
	// reports them in the profile listing tool.
	SchemaMismatchWarn = "warn"
	// SchemaMismatchSilent is SchemaMismatchWarn without the report, for intended differences
	// such as a read-only profile.
	SchemaMismatchSilent = "silent"
)

// Values of unreachableProfiles.
const (
	// UnreachableFail fails the startup when an upstream cannot be connected.
	UnreachableFail = "fail"
	// UnreachableDisable disables a profile whose upstream cannot be connected at startup, except the base profile.
	UnreachableDisable = "disable"
)

// Values of resources.
const (
	// ResourcesNamespaced exposes the resources of all profiles, with the profile name in the URI scheme.
	// It is the default.
	ResourcesNamespaced = "namespaced"
	// ResourcesNone exposes no resources and leaves tool results unchanged.
	ResourcesNone = "none"
)

// Transport types shared by listen and profile entries.
const (
	TypeStdio = "stdio"
	TypeHTTP  = "http"
)

const (
	defaultProfileArg = "profile"
	defaultConfirmArg = "confirm_profile"
	defaultAddr       = "127.0.0.1:8000"
	defaultPath       = "/mcp"
	defaultLogLevel   = "info"
	defaultLogFormat  = "text"
	defaultStartup    = 30 * time.Second
	defaultShutdown   = 10 * time.Second

	defaultMaxConnected = 1

	defaultRelayMaxBytes = 20_000_000
	// minRelayMaxBytes is the smallest accepted relayMaxBytes.
	minRelayMaxBytes = 64 << 10
)

// namespacedProfileName matches the profile names allowed with resources "namespaced": they become
// part of a URI scheme. "+" is not allowed although a scheme may contain it, because the proxy splits
// the scheme at the last "+" to find the profile again, so a name containing "+" could not be routed.
// Uppercase letters are not allowed because URI schemes are case-insensitive (RFC 3986): a client or
// gateway that lowercases the scheme would otherwise route to no profile.
var namespacedProfileName = regexp.MustCompile(`^[a-z0-9.-]+$`)

// RelayArgs are the argument names of the relay tool. confirmArg must not be one of them.
var RelayArgs = []string{"rule", "source", "source_args", "target", "target_args"}

// Config is the root of the configuration file.
type Config struct {
	Listen                      Listen               `json:"listen"`
	Log                         Log                  `json:"log"`
	Timeouts                    Timeouts             `json:"timeouts"`
	Lazy                        Lazy                 `json:"lazy"`
	ProfileArg                  string               `json:"profileArg"`
	ConfirmArg                  string               `json:"confirmArg"`
	ProfileArgDescription       string               `json:"profileArgDescription"`
	DescriptionPrefix           string               `json:"descriptionPrefix"`
	BaseProfile                 string               `json:"baseProfile"`
	DefaultProfile              string               `json:"defaultProfile"`
	SchemaMismatch              string               `json:"schemaMismatch"`
	UnreachableProfiles         string               `json:"unreachableProfiles"`
	ListProfilesTool            string               `json:"listProfilesTool"`
	ListProfilesToolDescription string               `json:"listProfilesToolDescription"`
	ReconnectTool               string               `json:"reconnectTool"`
	RefreshToolsTool            string               `json:"refreshToolsTool"`
	Resources                   string               `json:"resources"`
	RelayTool                   string               `json:"relayTool"`
	RelayRules                  map[string]RelayRule `json:"relayRules"`
	// RelayMaxBytes is a pointer so that an explicit 0 is refused instead of replaced by the default.
	RelayMaxBytes *int               `json:"relayMaxBytes"`
	Profiles      map[string]Profile `json:"profiles"`
}

// RelayRule describes one copy the relay tool can run: SourceTool is called on the source
// profile, and each Fields entry passes a top-level field of its result object (key) to
// the argument of TargetTool (value).
type RelayRule struct {
	SourceTool string            `json:"sourceTool"`
	TargetTool string            `json:"targetTool"`
	Fields     map[string]string `json:"fields"`
}

// RelayLimit returns the largest source result text, in bytes, that the relay tool passes on.
func (c *Config) RelayLimit() int {
	if c.RelayMaxBytes == nil {
		return defaultRelayMaxBytes
	}
	return *c.RelayMaxBytes
}

// Listen describes how mcp-profiles accepts connections from clients.
type Listen struct {
	Type    string            `json:"type"`
	Addr    string            `json:"addr"`
	Path    string            `json:"path"`
	Headers map[string]string `json:"headers"`
}

// Log configures the logger. Logs are always written to stderr.
type Log struct {
	Level  string `json:"level"`
	Format string `json:"format"`
}

// Timeouts holds the timeouts. Zero means no timeout.
type Timeouts struct {
	Startup  *Duration `json:"startup"`
	Call     *Duration `json:"call"`
	Shutdown *Duration `json:"shutdown"`
}

// Base returns the profile whose tool definitions are exposed and compared against:
// baseProfile, defaultProfile, or the first profile name in sorted order that is not disabled.
func (c *Config) Base() string {
	if c.BaseProfile != "" {
		return c.BaseProfile
	}
	if c.DefaultProfile != "" {
		return c.DefaultProfile
	}
	names := make([]string, 0, len(c.Profiles))
	for name, p := range c.Profiles {
		if !p.Disabled {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	if len(names) == 0 {
		return ""
	}
	return names[0]
}

// Callable reports whether clients can call the profile: it is neither hidden nor disabled.
func (p Profile) Callable() bool { return !p.Hidden && !p.Disabled }

// HasProtected reports whether clients can call a protected profile.
func (c *Config) HasProtected() bool {
	return slices.ContainsFunc(slices.Collect(maps.Values(c.Profiles)), func(p Profile) bool { return p.Protected && p.Callable() })
}

// ToleratesMismatch reports whether profiles whose tools differ stay available.
func (c *Config) ToleratesMismatch() bool {
	return c.SchemaMismatch == SchemaMismatchWarn || c.SchemaMismatch == SchemaMismatchSilent
}

// Lazy enables lazy mode, where upstreams are connected on first use and only the
// most recently used ones stay connected. It accepts true, false or an object.
type Lazy struct {
	Enabled bool
	// MaxConnected is how many of the most recently used upstreams stay connected.
	MaxConnected int
	// KeepBase keeps the base profile connected after its tools are read at startup.
	KeepBase bool
	// IdleTimeout disconnects the connected upstream after this long without calls. Zero means never.
	IdleTimeout time.Duration
}

func (l *Lazy) UnmarshalJSON(b []byte) error {
	var enabled bool
	if err := json.Unmarshal(b, &enabled); err == nil {
		*l = Lazy{Enabled: enabled}
		if enabled {
			l.MaxConnected = defaultMaxConnected
		}
		return nil
	}
	var obj struct {
		MaxConnected *int      `json:"maxConnected"`
		KeepBase     bool      `json:"keepBase"`
		IdleTimeout  *Duration `json:"idleTimeout"`
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&obj); err != nil {
		return fmt.Errorf("lazy must be a boolean or an object with maxConnected, keepBase and idleTimeout: %w", err)
	}
	maxConnected := defaultMaxConnected
	if obj.MaxConnected != nil {
		maxConnected = *obj.MaxConnected
	}
	if maxConnected < 1 {
		return fmt.Errorf("lazy.maxConnected must be at least 1: %d", maxConnected)
	}
	*l = Lazy{Enabled: true, MaxConnected: maxConnected, KeepBase: obj.KeepBase, IdleTimeout: durationOr(obj.IdleTimeout, 0)}
	return nil
}

// Profile is one upstream MCP server, in the same shape as an .mcp.json entry.
type Profile struct {
	Description string `json:"description"`
	// Hidden keeps the profile out of the tool definitions and the profile listing,
	// so that it can serve only as baseProfile.
	Hidden bool `json:"hidden"`
	// Disabled keeps the profile from being connected or called.
	Disabled bool `json:"disabled"`
	// Protected makes calls to write tools on the profile require the confirmation argument.
	Protected bool              `json:"protected"`
	Type      string            `json:"type"`
	URL       string            `json:"url"`
	Headers   map[string]string `json:"headers"`
	Command   string            `json:"command"`
	Args      []string          `json:"args"`
	Env       map[string]string `json:"env"`
}

// Duration is a time.Duration encoded as a Go duration string such as "30s".
type Duration time.Duration

func (d *Duration) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return fmt.Errorf("duration must be a string such as \"30s\": %w", err)
	}
	v, err := time.ParseDuration(s)
	if err != nil {
		return err
	}
	if v < 0 {
		return fmt.Errorf("duration must not be negative: %s", s)
	}
	*d = Duration(v)
	return nil
}

// StartupTimeout returns the per-upstream timeout for connecting and listing tools.
func (c *Config) StartupTimeout() time.Duration {
	return durationOr(c.Timeouts.Startup, defaultStartup)
}

// CallTimeout returns the timeout for a single tools/call. Zero means no timeout.
func (c *Config) CallTimeout() time.Duration { return durationOr(c.Timeouts.Call, 0) }

// ShutdownTimeout returns how long to wait for in-flight calls on shutdown.
func (c *Config) ShutdownTimeout() time.Duration {
	return durationOr(c.Timeouts.Shutdown, defaultShutdown)
}

func durationOr(d *Duration, def time.Duration) time.Duration {
	if d == nil {
		return def
	}
	return time.Duration(*d)
}

// Path returns the configuration file path from the environment.
func Path() string {
	if p := os.Getenv(EnvConfigPath); p != "" {
		return p
	}
	return DefaultConfigPath
}

// Load reads, expands, defaults and validates the configuration file at path.
func Load(path string) (*Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config: %w", err)
	}
	return Parse(b, os.LookupEnv)
}

// Parse decodes a configuration from b. lookupEnv resolves ${VAR} references.
func Parse(b []byte, lookupEnv func(string) (string, bool)) (*Config, error) {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	var c Config
	if err := dec.Decode(&c); err != nil {
		return nil, fmt.Errorf("parse config: %w", err)
	}
	if err := c.expand(lookupEnv); err != nil {
		return nil, err
	}
	c.applyDefaults()
	if err := c.validate(); err != nil {
		return nil, err
	}
	return &c, nil
}

func (c *Config) applyDefaults() {
	if c.Resources == "" {
		c.Resources = ResourcesNamespaced
	}
	if c.Listen.Type == "" {
		c.Listen.Type = TypeStdio
	}
	if c.Listen.Type == TypeHTTP {
		if c.Listen.Addr == "" {
			c.Listen.Addr = defaultAddr
		}
		if c.Listen.Path == "" {
			c.Listen.Path = defaultPath
		}
	}
	if c.Log.Level == "" {
		c.Log.Level = defaultLogLevel
	}
	if c.Log.Format == "" {
		c.Log.Format = defaultLogFormat
	}
	if c.ProfileArg == "" {
		c.ProfileArg = defaultProfileArg
	}
	if c.ConfirmArg == "" {
		c.ConfirmArg = defaultConfirmArg
	}
	if c.SchemaMismatch == "" {
		c.SchemaMismatch = SchemaMismatchFail
	}
	if c.UnreachableProfiles == "" {
		c.UnreachableProfiles = UnreachableFail
	}
}

func (c *Config) validate() error {
	var errs []error
	add := func(format string, args ...any) { errs = append(errs, fmt.Errorf(format, args...)) }

	switch c.Listen.Type {
	case TypeStdio:
		if c.Listen.Addr != "" || c.Listen.Path != "" || len(c.Listen.Headers) > 0 {
			add("listen: addr, path and headers are only allowed for type %q", TypeHTTP)
		}
	case TypeHTTP:
		if !strings.HasPrefix(c.Listen.Path, "/") {
			add("listen.path must start with \"/\": %q", c.Listen.Path)
		}
	default:
		add("listen.type must be %q or %q: %q", TypeStdio, TypeHTTP, c.Listen.Type)
	}

	switch c.Log.Level {
	case "debug", "info", "warn", "error":
	default:
		add("log.level must be one of debug, info, warn, error: %q", c.Log.Level)
	}
	switch c.Log.Format {
	case "text", "json":
	default:
		add("log.format must be text or json: %q", c.Log.Format)
	}

	if len(c.Profiles) == 0 {
		add("profiles must not be empty")
	}
	if c.DefaultProfile != "" {
		if p, ok := c.Profiles[c.DefaultProfile]; !ok {
			add("defaultProfile %q is not defined in profiles", c.DefaultProfile)
		} else if !p.Callable() {
			add("defaultProfile %q must be neither hidden nor disabled", c.DefaultProfile)
		}
	}
	if c.BaseProfile != "" {
		if p, ok := c.Profiles[c.BaseProfile]; !ok {
			add("baseProfile %q is not defined in profiles", c.BaseProfile)
		} else if p.Disabled {
			add("baseProfile %q must not be disabled", c.BaseProfile)
		}
	}
	if len(c.Profiles) > 0 && !slices.ContainsFunc(slices.Collect(maps.Values(c.Profiles)), Profile.Callable) {
		add("at least one profile must be neither hidden nor disabled")
	}
	switch c.SchemaMismatch {
	case SchemaMismatchFail, SchemaMismatchWarn, SchemaMismatchSilent:
	default:
		add("schemaMismatch must be %q, %q or %q: %q", SchemaMismatchFail, SchemaMismatchWarn, SchemaMismatchSilent, c.SchemaMismatch)
	}
	switch c.UnreachableProfiles {
	case UnreachableFail, UnreachableDisable:
	default:
		add("unreachableProfiles must be %q or %q: %q", UnreachableFail, UnreachableDisable, c.UnreachableProfiles)
	}
	if c.ConfirmArg == c.ProfileArg {
		add("confirmArg and profileArg must differ: %q", c.ConfirmArg)
	}
	if c.ListProfilesTool != "" && c.ListProfilesTool == c.ReconnectTool {
		add("listProfilesTool and reconnectTool must differ: %q", c.ListProfilesTool)
	}
	if c.RefreshToolsTool != "" && c.RefreshToolsTool == c.ListProfilesTool {
		add("refreshToolsTool and listProfilesTool must differ: %q", c.RefreshToolsTool)
	}
	if c.RefreshToolsTool != "" && c.RefreshToolsTool == c.ReconnectTool {
		add("refreshToolsTool and reconnectTool must differ: %q", c.RefreshToolsTool)
	}
	if c.RefreshToolsTool != "" && c.RefreshToolsTool == c.RelayTool {
		add("refreshToolsTool and relayTool must differ: %q", c.RefreshToolsTool)
	}
	if c.ListProfilesToolDescription != "" && c.ListProfilesTool == "" {
		add("listProfilesToolDescription is set but listProfilesTool is not, so it would never reach the client")
	}
	c.validateRelay(add)
	switch c.Resources {
	case ResourcesNamespaced, ResourcesNone:
	default:
		add("resources must be %q or %q: %q", ResourcesNamespaced, ResourcesNone, c.Resources)
	}
	for name, p := range c.Profiles {
		if name == "" {
			add("profiles: profile name must not be empty")
		}
		if c.Resources == ResourcesNamespaced && name != "" && !namespacedProfileName.MatchString(name) {
			add("profiles: name %q is not allowed with resources %q; use only lowercase letters, digits, \".\" and \"-\"", name, ResourcesNamespaced)
		}
		if p.Description != "" && c.ListProfilesTool == "" {
			add("profiles.%s.description is set but listProfilesTool is not, so it would never reach the client", name)
		}
		switch p.Type {
		case TypeStdio:
			if p.Command == "" {
				add("profiles.%s.command is required for type %q", name, TypeStdio)
			}
			if p.URL != "" || len(p.Headers) > 0 {
				add("profiles.%s: url and headers are only allowed for type %q", name, TypeHTTP)
			}
		case TypeHTTP:
			if p.URL == "" {
				add("profiles.%s.url is required for type %q", name, TypeHTTP)
			}
			if p.Command != "" || len(p.Args) > 0 || len(p.Env) > 0 {
				add("profiles.%s: command, args and env are only allowed for type %q", name, TypeStdio)
			}
		default:
			add("profiles.%s.type must be %q or %q: %q", name, TypeStdio, TypeHTTP, p.Type)
		}
	}
	return errors.Join(errs...)
}

// validateRelay checks relayTool, relayRules and relayMaxBytes.
func (c *Config) validateRelay(add func(format string, args ...any)) {
	if c.RelayTool == "" {
		if len(c.RelayRules) > 0 {
			add("relayRules is set but relayTool is not, so it would never reach the client")
		}
		if c.RelayMaxBytes != nil {
			add("relayMaxBytes is set but relayTool is not, so it would have no effect")
		}
		return
	}
	if c.RelayTool == c.ListProfilesTool || c.RelayTool == c.ReconnectTool {
		add("relayTool must differ from listProfilesTool and reconnectTool: %q", c.RelayTool)
	}
	if slices.Contains(RelayArgs, c.ConfirmArg) {
		add("confirmArg must not be an argument of the relay tool (%s): %q", strings.Join(RelayArgs, ", "), c.ConfirmArg)
	}
	if c.RelayMaxBytes != nil && *c.RelayMaxBytes < minRelayMaxBytes {
		add("relayMaxBytes must be at least %d: %d", minRelayMaxBytes, *c.RelayMaxBytes)
	}
	if len(c.RelayRules) == 0 {
		add("relayRules must not be empty when relayTool is set")
	}
	for _, name := range slices.Sorted(maps.Keys(c.RelayRules)) {
		r := c.RelayRules[name]
		if name == "" {
			add("relayRules: rule name must not be empty")
		}
		if r.SourceTool == "" || r.TargetTool == "" {
			add("relayRules.%s: sourceTool and targetTool are required", name)
		}
		if len(r.Fields) == 0 {
			add("relayRules.%s.fields must not be empty", name)
		}
		targets := map[string]string{}
		for _, field := range slices.Sorted(maps.Keys(r.Fields)) {
			arg := r.Fields[field]
			if field == "" || arg == "" {
				add("relayRules.%s.fields: field and argument names must not be empty", name)
				continue
			}
			if other, dup := targets[arg]; dup {
				add("relayRules.%s.fields: fields %q and %q both set argument %q", name, other, field, arg)
			}
			targets[arg] = field
		}
	}
}
