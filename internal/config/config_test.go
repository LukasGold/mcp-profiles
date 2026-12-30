package config

import (
	"strings"
	"testing"
	"time"
)

func env(m map[string]string) func(string) (string, bool) {
	return func(k string) (string, bool) {
		v, ok := m[k]
		return v, ok
	}
}

func TestParseDefaults(t *testing.T) {
	c, err := Parse([]byte(`{"profiles": {"dev": {"type": "http", "url": "http://localhost/mcp"}}}`), env(nil))
	if err != nil {
		t.Fatal(err)
	}
	if c.Listen.Type != TypeStdio || c.ProfileArg != "profile" || c.Log.Level != "info" || c.Log.Format != "text" {
		t.Errorf("unexpected defaults: %+v", c)
	}
	if c.StartupTimeout() != 30*time.Second || c.CallTimeout() != 0 || c.ShutdownTimeout() != 10*time.Second {
		t.Errorf("unexpected timeouts: %v %v %v", c.StartupTimeout(), c.CallTimeout(), c.ShutdownTimeout())
	}
}

func TestParseHTTPListenDefaults(t *testing.T) {
	c, err := Parse([]byte(`{
		"listen": {"type": "http"},
		"timeouts": {"call": "2m"},
		"profiles": {"dev": {"type": "stdio", "command": "x"}}
	}`), env(nil))
	if err != nil {
		t.Fatal(err)
	}
	if c.Listen.Addr != "127.0.0.1:8000" || c.Listen.Path != "/mcp" {
		t.Errorf("unexpected listen: %+v", c.Listen)
	}
	if c.CallTimeout() != 2*time.Minute {
		t.Errorf("call timeout = %v", c.CallTimeout())
	}
}

func TestParseExpandsEnv(t *testing.T) {
	c, err := Parse([]byte(`{
		"listen": {"type": "http", "headers": {"Authorization": "Bearer ${TOKEN}"}},
		"profiles": {
			"dev": {"type": "http", "url": "${HOST:-http://localhost}/mcp", "headers": {"X-Key": "${KEY}"}},
			"prod": {"type": "stdio", "command": "${CMD}", "args": ["--dir", "${DIR}"], "env": {"A": "${KEY}"}}
		}
	}`), env(map[string]string{"TOKEN": "t", "KEY": "k", "CMD": "run", "DIR": "/d"}))
	if err != nil {
		t.Fatal(err)
	}
	if got := c.Listen.Headers["Authorization"]; got != "Bearer t" {
		t.Errorf("listen header = %q", got)
	}
	dev, prod := c.Profiles["dev"], c.Profiles["prod"]
	if dev.URL != "http://localhost/mcp" || dev.Headers["X-Key"] != "k" {
		t.Errorf("dev = %+v", dev)
	}
	if prod.Command != "run" || prod.Args[1] != "/d" || prod.Env["A"] != "k" {
		t.Errorf("prod = %+v", prod)
	}
}

func TestParseErrors(t *testing.T) {
	tests := []struct {
		name string
		json string
		want string
	}{
		{"unknown field", `{"profiles": {"dev": {"type": "http", "url": "u", "oauth": {}}}}`, "unknown field"},
		{"no profiles", `{}`, "profiles must not be empty"},
		{"sse type", `{"profiles": {"dev": {"type": "sse", "url": "u"}}}`, `profiles.dev.type must be`},
		{"stdio without command", `{"profiles": {"dev": {"type": "stdio"}}}`, "command is required"},
		{"http without url", `{"profiles": {"dev": {"type": "http"}}}`, "url is required"},
		{"http with command", `{"profiles": {"dev": {"type": "http", "url": "u", "command": "c"}}}`, "only allowed for type \"stdio\""},
		{"unknown default", `{"defaultProfile": "x", "profiles": {"dev": {"type": "http", "url": "u"}}}`, `defaultProfile "x"`},
		{"description without list tool", `{"profiles": {"dev": {"type": "http", "url": "u", "description": "d"}}}`, "listProfilesTool is not"},
		{"same builtin names", `{"listProfilesTool": "t", "reconnectTool": "t", "profiles": {"dev": {"type": "http", "url": "u"}}}`, "must differ"},
		{"stdio listen with addr", `{"listen": {"type": "stdio", "addr": ":1"}, "profiles": {"dev": {"type": "http", "url": "u"}}}`, "only allowed for type \"http\""},
		{"bad path", `{"listen": {"type": "http", "path": "mcp"}, "profiles": {"dev": {"type": "http", "url": "u"}}}`, "must start with"},
		{"bad level", `{"log": {"level": "trace"}, "profiles": {"dev": {"type": "http", "url": "u"}}}`, "log.level"},
		{"negative duration", `{"timeouts": {"call": "-1s"}, "profiles": {"dev": {"type": "http", "url": "u"}}}`, "negative"},
		{"unset env", `{"profiles": {"dev": {"type": "http", "url": "${NOPE}"}}}`, "NOPE is not set"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Parse([]byte(tt.json), env(nil))
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("err = %v, want containing %q", err, tt.want)
			}
		})
	}
}

func TestParseLazy(t *testing.T) {
	const profiles = `"profiles": {"dev": {"type": "http", "url": "u"}}`
	tests := []struct {
		name string
		lazy string
		want Lazy
	}{
		{"omitted", ``, Lazy{}},
		{"false", `"lazy": false,`, Lazy{}},
		{"true", `"lazy": true,`, Lazy{Enabled: true, MaxConnected: 1}},
		{"empty object", `"lazy": {},`, Lazy{Enabled: true, MaxConnected: 1}},
		{"options", `"lazy": {"maxConnected": 2, "keepBase": true, "idleTimeout": "10m"},`, Lazy{Enabled: true, MaxConnected: 2, KeepBase: true, IdleTimeout: 10 * time.Minute}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, err := Parse([]byte(`{`+tt.lazy+profiles+`}`), env(nil))
			if err != nil {
				t.Fatal(err)
			}
			if c.Lazy != tt.want {
				t.Errorf("lazy = %+v, want %+v", c.Lazy, tt.want)
			}
		})
	}

	for _, bad := range []string{`"lazy": {"keepAlive": 2},`, `"lazy": {"maxConnected": 0},`, `"lazy": {"idleTimeout": "-1s"},`, `"lazy": "yes",`} {
		if _, err := Parse([]byte(`{`+bad+profiles+`}`), env(nil)); err == nil || !strings.Contains(err.Error(), "lazy") {
			t.Errorf("Parse(%s) err = %v, want a lazy error", bad, err)
		}
	}
}

func TestParseSchemaOptions(t *testing.T) {
	const profiles = `"profiles": {"dev": {"type": "http", "url": "u"}, "prod": {"type": "http", "url": "u"}}`
	c, err := Parse([]byte(`{`+profiles+`}`), env(nil))
	if err != nil {
		t.Fatal(err)
	}
	if c.SchemaMismatch != SchemaMismatchFail || c.BaseProfile != "" {
		t.Errorf("defaults: schemaMismatch = %q, baseProfile = %q", c.SchemaMismatch, c.BaseProfile)
	}

	c, err = Parse([]byte(`{"baseProfile": "prod", "schemaMismatch": "warn", `+profiles+`}`), env(nil))
	if err != nil {
		t.Fatal(err)
	}
	if c.SchemaMismatch != SchemaMismatchWarn || c.BaseProfile != "prod" {
		t.Errorf("schemaMismatch = %q, baseProfile = %q", c.SchemaMismatch, c.BaseProfile)
	}

	for bad, want := range map[string]string{
		`"baseProfile": "stg",`:       `baseProfile "stg"`,
		`"schemaMismatch": "ignore",`: "schemaMismatch must be",
		`"schemaMismatch": "warn ",`:  "schemaMismatch must be",
	} {
		if _, err := Parse([]byte(`{`+bad+profiles+`}`), env(nil)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("Parse(%s) err = %v, want containing %q", bad, err, want)
		}
	}
}

func TestParseHiddenAndDisabled(t *testing.T) {
	c, err := Parse([]byte(`{"profiles": {
		"a": {"type": "http", "url": "u", "disabled": true},
		"b": {"type": "http", "url": "u", "hidden": true},
		"c": {"type": "http", "url": "u"}
	}}`), env(nil))
	if err != nil {
		t.Fatal(err)
	}
	// The implicit base skips disabled profiles but may be hidden.
	if got := c.Base(); got != "b" {
		t.Errorf("Base() = %q, want b", got)
	}

	tests := []struct {
		name string
		json string
		want string
	}{
		{"hidden default", `{"defaultProfile": "a", "profiles": {"a": {"type": "http", "url": "u", "hidden": true}, "b": {"type": "http", "url": "u"}}}`, `defaultProfile "a" must be neither hidden nor disabled`},
		{"disabled default", `{"defaultProfile": "a", "profiles": {"a": {"type": "http", "url": "u", "disabled": true}, "b": {"type": "http", "url": "u"}}}`, `defaultProfile "a" must be neither hidden nor disabled`},
		{"disabled base", `{"baseProfile": "a", "profiles": {"a": {"type": "http", "url": "u", "disabled": true}, "b": {"type": "http", "url": "u"}}}`, `baseProfile "a" must not be disabled`},
		{"nothing callable", `{"profiles": {"a": {"type": "http", "url": "u", "hidden": true}, "b": {"type": "http", "url": "u", "disabled": true}}}`, "at least one profile must be neither hidden nor disabled"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Parse([]byte(tt.json), env(nil))
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("err = %v, want containing %q", err, tt.want)
			}
		})
	}
}

func TestParseDescriptionPrefix(t *testing.T) {
	const profiles = `"profiles": {"dev": {"type": "http", "url": "u"}}`
	c, err := Parse([]byte(`{`+profiles+`}`), env(nil))
	if err != nil || c.DescriptionPrefix != "" {
		t.Errorf("default: %q, %v", c.DescriptionPrefix, err)
	}
	c, err = Parse([]byte(`{"descriptionPrefix": "X: ", `+profiles+`}`), env(nil))
	if err != nil || c.DescriptionPrefix != "X: " {
		t.Errorf("descriptionPrefix = %q, %v", c.DescriptionPrefix, err)
	}
}

func TestParseListProfilesToolDescription(t *testing.T) {
	const profiles = `"profiles": {"dev": {"type": "http", "url": "u"}}`
	c, err := Parse([]byte(`{"listProfilesTool": "list", "listProfilesToolDescription": "All: {profiles}", `+profiles+`}`), env(nil))
	if err != nil || c.ListProfilesToolDescription != "All: {profiles}" {
		t.Errorf("listProfilesToolDescription = %q, %v", c.ListProfilesToolDescription, err)
	}
	_, err = Parse([]byte(`{"listProfilesToolDescription": "All: {profiles}", `+profiles+`}`), env(nil))
	if err == nil || !strings.Contains(err.Error(), "listProfilesToolDescription is set but listProfilesTool is not") {
		t.Errorf("err = %v", err)
	}
}

func TestParseProfileArgDescription(t *testing.T) {
	const profiles = `"profiles": {"dev": {"type": "http", "url": "u"}}`
	c, err := Parse([]byte(`{`+profiles+`}`), env(nil))
	if err != nil || c.ProfileArgDescription != "" {
		t.Errorf("default: %q, %v", c.ProfileArgDescription, err)
	}
	c, err = Parse([]byte(`{"profileArgDescription": "Pick the instance.", `+profiles+`}`), env(nil))
	if err != nil || c.ProfileArgDescription != "Pick the instance." {
		t.Errorf("profileArgDescription = %q, %v", c.ProfileArgDescription, err)
	}
}

func TestParseUnreachableProfiles(t *testing.T) {
	const profiles = `"profiles": {"dev": {"type": "http", "url": "u"}}`
	c, err := Parse([]byte(`{`+profiles+`}`), env(nil))
	if err != nil || c.UnreachableProfiles != UnreachableFail {
		t.Errorf("default: %q, %v", c.UnreachableProfiles, err)
	}
	c, err = Parse([]byte(`{"unreachableProfiles": "disable", `+profiles+`}`), env(nil))
	if err != nil || c.UnreachableProfiles != UnreachableDisable {
		t.Errorf("disable: %q, %v", c.UnreachableProfiles, err)
	}
	_, err = Parse([]byte(`{"unreachableProfiles": "ignore", `+profiles+`}`), env(nil))
	if err == nil || !strings.Contains(err.Error(), "unreachableProfiles must be") {
		t.Errorf("err = %v", err)
	}
}

func TestParseProtected(t *testing.T) {
	const profiles = `"profiles": {"dev": {"type": "http", "url": "u"}, "prod": {"type": "http", "url": "u", "protected": true}}`
	c, err := Parse([]byte(`{`+profiles+`}`), env(nil))
	if err != nil {
		t.Fatal(err)
	}
	if c.ConfirmArg != "confirm_profile" || c.Profiles["dev"].Protected || !c.Profiles["prod"].Protected || !c.HasProtected() {
		t.Errorf("unexpected config: %+v", c)
	}
	c, err = Parse([]byte(`{"confirmArg": "confirm", `+profiles+`}`), env(nil))
	if err != nil || c.ConfirmArg != "confirm" {
		t.Errorf("confirmArg = %q, %v", c.ConfirmArg, err)
	}
	_, err = Parse([]byte(`{"profileArg": "p", "confirmArg": "p", `+profiles+`}`), env(nil))
	if err == nil || !strings.Contains(err.Error(), `confirmArg and profileArg must differ: "p"`) {
		t.Errorf("err = %v", err)
	}
	// The default confirmArg collides with a profileArg of the same name.
	_, err = Parse([]byte(`{"profileArg": "confirm_profile", `+profiles+`}`), env(nil))
	if err == nil || !strings.Contains(err.Error(), "confirmArg and profileArg must differ") {
		t.Errorf("err = %v", err)
	}
}

func TestParseRelay(t *testing.T) {
	const profiles = `"profiles": {"dev": {"type": "http", "url": "u"}}`
	const rules = `"relayRules": {"copy": {"sourceTool": "export", "targetTool": "import", "fields": {"package": "package", "sha256": "digest"}}}`
	c, err := Parse([]byte(`{"relayTool": "relay", `+rules+`, `+profiles+`}`), env(nil))
	if err != nil {
		t.Fatal(err)
	}
	r := c.RelayRules["copy"]
	if c.RelayTool != "relay" || r.SourceTool != "export" || r.TargetTool != "import" || r.Fields["sha256"] != "digest" || c.RelayLimit() != 20_000_000 {
		t.Errorf("unexpected config: %+v, limit %d", c, c.RelayLimit())
	}

	for _, tc := range []struct{ name, json, want string }{
		{"rules without tool", `{` + rules + `, ` + profiles + `}`, "relayRules is set but relayTool is not"},
		{"max bytes without tool", `{"relayMaxBytes": 70000, ` + profiles + `}`, "relayMaxBytes is set but relayTool is not"},
		{"no rules", `{"relayTool": "relay", ` + profiles + `}`, "relayRules must not be empty"},
		{"zero max bytes", `{"relayTool": "relay", "relayMaxBytes": 0, ` + rules + `, ` + profiles + `}`, "relayMaxBytes must be at least 65536: 0"},
		{"small max bytes", `{"relayTool": "relay", "relayMaxBytes": 65535, ` + rules + `, ` + profiles + `}`, "relayMaxBytes must be at least 65536: 65535"},
		{"same as list tool", `{"relayTool": "x", "listProfilesTool": "x", ` + rules + `, ` + profiles + `}`, "relayTool must differ"},
		{"same as reconnect tool", `{"relayTool": "x", "reconnectTool": "x", ` + rules + `, ` + profiles + `}`, "relayTool must differ"},
		{"confirmArg collision", `{"relayTool": "relay", "confirmArg": "target", ` + rules + `, ` + profiles + `}`, `confirmArg must not be an argument of the relay tool`},
		{"missing source tool", `{"relayTool": "relay", "relayRules": {"copy": {"targetTool": "import", "fields": {"a": "a"}}}, ` + profiles + `}`, "relayRules.copy: sourceTool and targetTool are required"},
		{"no fields", `{"relayTool": "relay", "relayRules": {"copy": {"sourceTool": "e", "targetTool": "i"}}, ` + profiles + `}`, "relayRules.copy.fields must not be empty"},
		{"empty field name", `{"relayTool": "relay", "relayRules": {"copy": {"sourceTool": "e", "targetTool": "i", "fields": {"a": ""}}}, ` + profiles + `}`, "field and argument names must not be empty"},
		{"duplicate target argument", `{"relayTool": "relay", "relayRules": {"copy": {"sourceTool": "e", "targetTool": "i", "fields": {"a": "x", "b": "x"}}}, ` + profiles + `}`, `both set argument "x"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Parse([]byte(tc.json), env(nil))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err = %v, want %q", err, tc.want)
			}
		})
	}

	c, err = Parse([]byte(`{"relayTool": "relay", "relayMaxBytes": 65536, `+rules+`, `+profiles+`}`), env(nil))
	if err != nil || c.RelayLimit() != 65536 {
		t.Errorf("relayMaxBytes 65536: %v, %v", c.RelayLimit(), err)
	}
}

func TestParseRefreshToolsTool(t *testing.T) {
	const profiles = `"profiles": {"dev": {"type": "http", "url": "u"}}`
	c, err := Parse([]byte(`{`+profiles+`}`), env(nil))
	if err != nil || c.RefreshToolsTool != "" {
		t.Errorf("default: %q, %v", c.RefreshToolsTool, err)
	}
	c, err = Parse([]byte(`{"refreshToolsTool": "refresh", `+profiles+`}`), env(nil))
	if err != nil || c.RefreshToolsTool != "refresh" {
		t.Errorf("refreshToolsTool = %q, %v", c.RefreshToolsTool, err)
	}
	_, err = Parse([]byte(`{"refreshToolsTool": "t", "listProfilesTool": "t", `+profiles+`}`), env(nil))
	if err == nil || !strings.Contains(err.Error(), "refreshToolsTool and listProfilesTool must differ") {
		t.Errorf("err = %v", err)
	}
	_, err = Parse([]byte(`{"refreshToolsTool": "t", "reconnectTool": "t", `+profiles+`}`), env(nil))
	if err == nil || !strings.Contains(err.Error(), "refreshToolsTool and reconnectTool must differ") {
		t.Errorf("err = %v", err)
	}
	rules := `"relayRules": {"copy": {"sourceTool": "e", "targetTool": "i", "fields": {"a": "a"}}}`
	_, err = Parse([]byte(`{"refreshToolsTool": "t", "relayTool": "t", `+rules+`, `+profiles+`}`), env(nil))
	if err == nil || !strings.Contains(err.Error(), "refreshToolsTool and relayTool must differ") {
		t.Errorf("err = %v", err)
	}
}

func TestParseResources(t *testing.T) {
	const profiles = `"profiles": {"test-a": {"type": "http", "url": "u"}}`
	c, err := Parse([]byte(`{`+profiles+`}`), env(nil))
	if err != nil || c.Resources != ResourcesNamespaced {
		t.Errorf("default: %q, %v", c.Resources, err)
	}
	for _, v := range []string{ResourcesNamespaced, ResourcesNone} {
		c, err = Parse([]byte(`{"resources": "`+v+`", `+profiles+`}`), env(nil))
		if err != nil || c.Resources != v {
			t.Errorf("resources %q = %q, %v", v, c.Resources, err)
		}
	}
	_, err = Parse([]byte(`{"resources": "all", `+profiles+`}`), env(nil))
	if err == nil || !strings.Contains(err.Error(), "resources must be") {
		t.Errorf("invalid value: err = %v", err)
	}
}

func TestParseResourcesProfileName(t *testing.T) {
	for _, name := range []string{"a_b", "a+b", "a b", "a:b", "Test-1", "dEv"} {
		profiles := `"profiles": {"` + name + `": {"type": "http", "url": "u"}}`
		if _, err := Parse([]byte(`{"resources": "none", `+profiles+`}`), env(nil)); err != nil {
			t.Errorf("%q with resources none: %v", name, err)
		}
		// The default is "namespaced", so the rule applies without the key too.
		for _, cfg := range []string{`{` + profiles + `}`, `{"resources": "namespaced", ` + profiles + `}`} {
			_, err := Parse([]byte(cfg), env(nil))
			if err == nil || !strings.Contains(err.Error(), "is not allowed with resources") {
				t.Errorf("%q in %s: err = %v", name, cfg, err)
			}
		}
	}
	_, err := Parse([]byte(`{"profiles": {"test-1.b": {"type": "http", "url": "u"}}}`), env(nil))
	if err != nil {
		t.Errorf("valid name: %v", err)
	}
}
