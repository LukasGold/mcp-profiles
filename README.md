# mcp-profiles

An MCP proxy that bundles several MCP servers exposing the same tools, and routes each tool call to one of them by a `profile` argument.

Define environments (dev / stg / prod), Slack workspaces, or different credentials as profiles, and keep using your existing MCP servers as they are.

```
Claude Code ──(stdio | streamable HTTP)──> mcp-profiles ─┬──> upstream "dev"
                                                         ├──> upstream "stg"
                                                         └──> upstream "prod"
```

## Usage

Write a [configuration file](#configuration), then register mcp-profiles as an MCP server.

### Install

Download the archive for your platform (macOS or Linux, amd64 or arm64) from [Releases](https://github.com/386jp/mcp-profiles/releases), and put `mcp-profiles` on your `PATH`. `checksums.txt` holds the SHA-256 of each archive.

```sh
gh release download --repo 386jp/mcp-profiles --pattern mcp-profiles_darwin_arm64.tar.gz
tar -xzf mcp-profiles_darwin_arm64.tar.gz
```

Archive names do not include the version, so the latest release is always at `releases/latest/download/mcp-profiles_<os>_<arch>.tar.gz`.

The macOS binaries are not notarized. If macOS blocks a binary downloaded with a browser, remove the quarantine attribute with `xattr -d com.apple.quarantine mcp-profiles`.

### Claude Code

Started over stdio:

```json
{
  "mcpServers": {
    "example": {
      "type": "stdio",
      "command": "/path/to/mcp-profiles",
      "env": { "MCP_PROFILES_CONFIG": "/path/to/mcp-profiles.json" }
    }
  }
}
```

Listening over HTTP:

```json
{
  "mcpServers": {
    "example": {
      "type": "http",
      "url": "http://127.0.0.1:8000/mcp",
      "headers": { "Authorization": "Bearer ${MCP_PROFILES_TOKEN}" }
    }
  }
}
```

### Docker

Images are published to GitHub Container Registry:

```sh
docker pull ghcr.io/386jp/mcp-profiles:latest
```

```sh
docker run --rm -p 8000:8000 \
  -e MCP_PROFILES_TOKEN=... \
  -v ./mcp-profiles.json:/etc/mcp-profiles/config.json:ro \
  ghcr.io/386jp/mcp-profiles:latest
```

Inside a container, set `listen.addr` to `0.0.0.0:8000` and protect it with `listen.headers`.

The distroless image has no shell and no runtimes such as Node.js, so stdio upstreams (for example ones started with `npx`) do not work in it. If you need them, copy the binary into an image that has the runtime, and run it with `docker run --init`.

## Configuration

mcp-profiles is configured entirely by a JSON file. Its path is read from the `MCP_PROFILES_CONFIG` environment variable, or `mcp-profiles.json` in the current directory if it is not set.

```json
{
  "defaultProfile": "dev",
  "listProfilesTool": "list_profiles",
  "reconnectTool": "reconnect_profile",
  "profiles": {
    "dev": {
      "description": "Development. Writes are fine.",
      "type": "http",
      "url": "https://dev.example.com/mcp",
      "headers": { "Authorization": "Bearer ${DEV_TOKEN}" }
    },
    "prod": {
      "description": "Production. Be careful with writes.",
      "type": "stdio",
      "command": "example-mcp-server",
      "args": ["--env", "prod"],
      "env": { "API_TOKEN": "${PROD_TOKEN}" }
    }
  }
}
```

### Top level

| Key | Default | Description |
|---|---|---|
| `listen` | `{"type": "stdio"}` | How clients connect (see below) |
| `profiles` | (required) | Map from profile name to upstream definition |
| `profileArg` | `"profile"` | Name of the argument added to every tool. Startup fails if it collides with an upstream argument |
| `descriptionPrefix` | none | Text prepended verbatim to the description of every tool from the upstreams. The builtin tools are not changed. With [namespaced resources](#resources), a sentence about resource URIs is also appended |
| `profileArgDescription` | none | Replaces the generated description of the `profile` argument. The `enum` is unchanged |
| `confirmArg` | `"confirm_profile"` | Name of the confirmation argument added to the write tools when a callable profile is `protected` (see [Protected profiles](#protected-profiles)). Must differ from `profileArg`. Startup fails if it collides with an upstream argument |
| `defaultProfile` | none | Profile used when `profile` is omitted. Without it, `profile` is required. Must be neither hidden nor disabled |
| `baseProfile` | `defaultProfile`, or the first profile name in sorted order that is not disabled | Profile whose tool definitions are exposed, and that the other profiles are compared against. May be hidden, but not disabled |
| `unreachableProfiles` | `"fail"` | `fail` or `disable`: what to do when the upstream of a profile cannot be connected at startup (see [Upstream failures and changes](#upstream-failures-and-changes)) |
| `schemaMismatch` | `"fail"` | `fail`, `warn` or `silent`: what to do when a profile's tools differ from the base profile's (see [Schema mismatches](#schema-mismatches)) |
| `listProfilesTool` | none | Name of the profile listing tool. Not exposed if omitted |
| `listProfilesToolDescription` | none | Replaces the description of the profile listing tool. `{profiles}` is replaced by `<name> (<description>); <name>; ...` for every profile that is not hidden, in the order of the `profile` enum. A profile without `description` shows its name only. Built once at startup and never shows the status. Setting it without `listProfilesTool` is an error |
| `reconnectTool` | none | Name of the reconnect tool. Not exposed if omitted |
| `relayTool` | none | Name of the relay tool (see [Relay tool](#relay-tool)). Not exposed if omitted |
| `relayRules` | none | Map from rule name to `{"sourceTool", "targetTool", "fields"}`. `fields` maps a top-level field of the source result (key) to an argument of the target tool (value). Required with `relayTool`, an error without it |
| `relayMaxBytes` | `20000000` | Largest source result text the relay tool passes on, in bytes. At least `65536`. Setting it without `relayTool` is an error |
| `refreshToolsTool` | none | Name of the refresh tool (see [Refreshing tools](#refreshing-tools)). Not exposed if omitted. Must differ from `listProfilesTool`, `reconnectTool` and `relayTool`. Startup fails if it collides with an upstream tool |
| `resources` | `"namespaced"` | `namespaced` exposes the resources of all profiles, with the profile name in the URI scheme (see [Resources](#resources)). Profile names are then limited to lowercase letters, digits, `.` and `-`. `none` exposes no resources and leaves tool results and descriptions unchanged |
| `log` | `{"level": "info", "format": "text"}` | `level` is `debug` / `info` / `warn` / `error`; `format` is `text` / `json`. Logs always go to stderr |
| `timeouts` | see below | Go duration strings (`30s`, `2m`). `0s` means no timeout |
| `lazy` | `false` | Connect upstreams on first use (see [Lazy mode](#lazy-mode)) |

| `timeouts` key | Default | Applies to |
|---|---|---|
| `startup` | `30s` | Connecting to one upstream and listing its tools. Also used by the reconnect tool |
| `call` | `0s` | One `tools/call` to an upstream |
| `shutdown` | `10s` | Waiting for in-flight calls after SIGTERM / SIGINT |

### profiles

Each entry has the same shape as an `.mcp.json` server entry.

| Key | Type | Description |
|---|---|---|
| `type` | all | `stdio` or `http` (streamable HTTP) |
| `description` | all | Description returned by the profile listing tool. Setting it without `listProfilesTool` is an error |
| `hidden` | all | Hide the profile from clients: it is left out of the `profile` argument and the profile listing, and calls to it fail as an unknown profile. Use it for a `baseProfile` that only provides the tool definitions; it is disconnected once they are read |
| `disabled` | all | Never connect the profile. It stays in the profile listing as `disabled` with the reason `disabled in config`, but is left out of the `profile` argument, and calls and reconnects fail. With `hidden` too, clients do not see it at all |
| `protected` | all | Require the confirmation argument for write tools called on the profile (see [Protected profiles](#protected-profiles)). The profile listing shows `protected: true` |
| `url` / `headers` | `http` | Endpoint, and headers added to every request |
| `command` / `args` / `env` | `stdio` | Command to start. `env` is added to the proxy's environment |

`${VAR}` and `${VAR:-default}` in `url`, `headers`, `command`, `args` and `env` are expanded from environment variables. An unset variable without a default is an error.

### listen

```json
{ "type": "stdio" }
{ "type": "http", "addr": "127.0.0.1:8000", "path": "/mcp", "headers": { "Authorization": "Bearer ${MCP_PROFILES_TOKEN}" } }
```

- For `type: "http"`, `addr` defaults to `127.0.0.1:8000` and `path` to `/mcp`.
- With `headers`, only requests carrying all of them with matching values are accepted; others get `401`.
- Binding to a non-loopback address without `headers` logs a warning at startup.

### Lazy mode

By default, every upstream is connected at startup and stays connected. With many profiles, especially stdio upstreams that each start a process, set `lazy` to connect them only when needed:

```json
"lazy": true
"lazy": { "maxConnected": 2, "keepBase": true, "idleTimeout": "10m" }
```

- At startup, only the base profile (`baseProfile`) is connected, to read the tools. It is disconnected right after, unless `keepBase` is `true`.
- A profile is connected on its first call, and its tools are checked against the base profile's then. With `schemaMismatch: "fail"`, a mismatch disables the profile instead of failing the startup.
- Only the `maxConnected` most recently used profiles stay connected (default `1`). When another profile is called, the least recently used connected one is disconnected once its running calls finish.
- With `idleTimeout`, the connected profile is also disconnected after that long without calls. Defaults to `0s` (never).
- Disconnected profiles show up as `idle`. Profiles disabled by a failure still need the reconnect tool.

`"lazy": true` is the same as `"lazy": {}`: `maxConnected` defaults to `1` and `keepBase` to `false`.

### Schema mismatches

The tools exposed to clients are the base profile's. `schemaMismatch` decides what happens when another profile lacks one of them, or defines it with a different `inputSchema`:

- `"fail"` (default): the startup fails. A mismatch found later (in [lazy mode](#lazy-mode), on reconnect or after a tool list change) disables the profile.
- `"warn"`: the profile stays available. Calls to the tools that differ are rejected with an error without reaching the upstream, while the other tools work as usual. The profile listing tool shows a warning for that profile, and lists those tools with the reason (missing, or a different `inputSchema`):

```json
{
  "name": "stg",
  "status": "active",
  "warning": "some tools differ from the definitions in your tool list and cannot be called on this profile",
  "mismatchedTools": [{ "tool": "greet", "reason": "inputSchema differs on this profile" }]
}
```

- `"silent"`: the same as `"warn"`, without the warning in the profile listing tool. Use it when the differences are intended, for example a profile backed by a read-only server, so that the listing does not spend tokens on them. Calls to the tools that differ are still rejected with an error.

Tools that only a non-base profile has are not exposed, so they never count as a mismatch with `"warn"` or `"silent"`.

### Protected profiles

With `protected: true` on a profile, a call to a write tool on it must repeat the profile name in the `confirmArg` argument (default `confirm_profile`). Otherwise the call returns an error and does not reach the upstream.

- A tool is read-only only when its annotation `readOnlyHint` is `true`. Every other tool, including one without annotations, is a write tool, so unmarked read tools need the confirmation on protected profiles too.
- If at least one callable profile is protected, every write tool gets an optional string property `confirmArg`. Read-only tools do not get it. Without protected profiles, the argument does not exist and is not removed from calls.
- The argument is removed before the call is forwarded, so the upstream never receives it.
- Limit: the model can fill in the argument itself. It prevents an accidental mix-up of profiles, not a deliberate write. For real protection, use a read-only upstream.

### Relay tool

With `relayTool`, mcp-profiles can pass data from one profile to another without the data passing through the client. This is meant for large results, such as a package that one profile exports and another imports.

```json
"relayTool": "relay",
"relayRules": {
  "copy_page": {"sourceTool": "export_page", "targetTool": "import_page",
                "fields": {"package": "package", "sha256": "digest"}}
},
"relayMaxBytes": 20000000
```

The tool has the arguments `rule` (enum of the rule names), `source` and `target` (enum of the callable profiles), `source_args` and `target_args` (objects), and the `confirmArg` argument when a callable profile is protected. A call does the following:

1. It refuses unless `rule` exists, `source` and `target` are callable profiles, `sourceTool` has `readOnlyHint: true` and `targetTool` exists in the base profile's tool definitions.
2. If the target profile is `protected` and `targetTool` is not read-only, it refuses unless `confirmArg` equals the target profile name. This is the rule of [Protected profiles](#protected-profiles), including for a dry run. `confirmArg` is a top-level argument of the relay tool and is never forwarded; a key of that name inside `target_args` is passed on unchanged. `confirmArg` must not be one of the argument names of the relay tool.
3. It refuses if `target_args` already has a key that `fields` sets.
4. It refuses if `targetTool` is already known to differ on the target (see [Schema mismatches](#schema-mismatches)), before it calls the source. With [lazy mode](#lazy-mode), this is known only after the target has connected. Then the source is called once, and the target still receives no request.
5. It calls `sourceTool` on `source` with `source_args`. It refuses if the call fails or returns an error, if the result has no text content, if the first text content is longer than `relayMaxBytes`, is not a JSON object, or lacks a field named in `fields`.
6. It sets `target_args[<value>]` to the value of the source result field `<key>` for each `fields` entry, and calls `targetTool` on `target`. A field with the value `null` is passed as `null`. The direction of `fields` is source result field to target argument. The target result is returned unchanged, except that with [namespaced resources](#resources) its `resource_link` and embedded resource URIs carry the target profile.

- Every refusal is an error result that names the rule, the profiles or tools and the failed check. The source result and its error text are never returned. This includes a JSON-RPC error of the source server. Such an error text is only logged at the `debug` level. An error about the state of the source profile, such as `disabled` or a tool that differs, comes from mcp-profiles and is returned.
- Other target arguments, such as `dry_run`, are passed in `target_args`.
- Because the relay is a write tool, it has no annotations, and `descriptionPrefix` is not applied.
- `relayTool` must differ from `listProfilesTool`, `reconnectTool` and `refreshToolsTool`, and from the name of every upstream tool. `relayMaxBytes` below `65536` is refused at startup.
- Limit: `relayMaxBytes` is checked after the source result was read in full, so it does not bound the memory used for the read.

### Refreshing tools

The tools exposed to clients are read from the base profile at startup. With `refreshToolsTool`, a client can read them again without restarting the proxy, for example after an upstream was updated:

```json
"refreshToolsTool": "refresh_tools"
```

- The tool takes no arguments. It reads the tools of the base profile again, builds the exposed tools in the same way as at startup (`profileArg`, `confirmArg`, `descriptionPrefix`, `profileArgDescription`) and replaces them. It returns the names of the tools that were added, removed or changed (any difference in the exposed tool definition counts, for example the description, `inputSchema` or annotations), sorted:

```json
{ "added": ["export_page"], "removed": [], "changed": ["echo"] }
```

- A hidden base profile, and an idle one in [lazy mode](#lazy-mode), is read over a temporary connection. Its state does not change.
- Every other profile that is connected is read too, and compared with the new tools as at startup. With `schemaMismatch: "fail"`, any difference makes the refresh fail with an error that names the profiles and the differences, and nothing changes. With `"warn"` or `"silent"`, the differences are recorded as at startup. If a profile cannot be read, the refresh fails, or with `unreachableProfiles: "disable"` the profile becomes `disabled` and the refresh continues. Profiles that are idle or disabled are compared when they connect or reconnect.
- If any check fails, the exposed tools stay as they were.
- With [`relayTool`](#relay-tool), a refresh also replaces the base tool definitions that the relay tool checks: `readOnlyHint` of `sourceTool` and the existence of `targetTool`. A new upstream tool with the name of a builtin tool, including the relay tool, makes the refresh fail. The relay tool itself does not depend on the base tools and does not change.
- Limit: the front side is stateless HTTP, so no `notifications/tools/list_changed` reaches a client. A client sees the new list on its next `tools/list`. A client that keeps its own copy of the list must request it again.

### Resources

By default (`resources: "namespaced"`), mcp-profiles lists and reads the resources of the callable profiles, as a client could with the MCP server itself. With `resources: "none"`, the server declares no resources capability, `resources/list` returns an error, and tool results and descriptions are not changed.

The default changed from no resources to `"namespaced"`. A config with a profile name that has uppercase letters or characters other than letters, digits, `.` and `-` now fails at startup. Rename the profile, or set `resources: "none"`.

- The profile name is added to the URI scheme with `+`: the resource `file:///docs/a.md` of the profile `dev` is listed as `file+dev:///docs/a.md`. The same applies to the `uriTemplate` of resource templates.
- `resources/list` and `resources/templates/list` query every callable profile and return all entries in one page, without `nextCursor`. A profile that is disabled in config or hidden is not queried. A callable profile that cannot be queried, for example one disabled after a failure or one whose upstream returns an error, is skipped and a warning is logged. A profile whose upstream does not support resources adds nothing. A resource whose URI has no valid scheme is left out.
- `resources/read` takes the profile from the part of the scheme after the last `+`, removes it and forwards the read with the original URI. The `uri` of every content item in the result is rewritten the same way. A URI without a `+<profile>` part, or with an unknown or not callable profile, returns an error that names the URI and the reason, and nothing is sent to an upstream.
- In tool results, the `uri` of `resource_link` content and of embedded resources is rewritten with the profile that was called, so a client can read it back. Text content is not changed.
- Profile names may contain only lowercase letters, digits, `.` and `-` when this option is set. Other names are refused at startup. A URI scheme can contain `+`, but the profile is found by splitting the scheme at the last `+`, so a profile name that contains `+` could not be routed. URI schemes are case-insensitive (RFC 3986), so a client or gateway may lowercase the scheme, and a profile name with uppercase letters could then not be routed.
- In [lazy mode](#lazy-mode), each list request connects every callable profile in turn. With a small `maxConnected`, this disconnects the profiles that were connected before.
- The server instructions in the `initialize` result state this rule. They also say that a URI without `+<profile>` in the text or JSON of a tool result belongs to the profile that the call targeted. mcp-profiles does not rewrite URIs inside text or `structuredContent`. With [`relayTool`](#relay-tool), the instructions also say that URIs in the relay result belong to the target profile. Whether a client or a gateway such as ToolHive vMCP passes the instructions on to the model is not verified, so the description of every tool from the upstreams also ends with this sentence: `A resource URI without "+<profile>" in its scheme belongs to the called profile; read it as "<scheme>+<profile>:<rest>".` The relay tool description ends with `A resource URI without "+<profile>" in its scheme belongs to the target profile.` The other builtin tools do not get a sentence.
- Limits: resource subscriptions and `notifications/resources/list_changed` are not supported. Hidden profiles are not listed.

## Builtin tools

| Tool | Description |
|---|---|
| Profile listing (`listProfilesTool`) | Description is configurable with `listProfilesToolDescription`. Returns each profile's name, `description`, status (`active` / `idle` / `reconnecting` / `disabled`), the reason it was disabled, `protected: true` for a protected profile, and with `schemaMismatch: "warn"`, a warning and the tools that differ |
| Relay (`relayTool`) | Calls a read-only source tool on one profile and passes fields of its result to a target tool on another profile, as set in `relayRules`. Returns the target result only (see [Relay tool](#relay-tool)) |
| Reconnect (`reconnectTool`) | Reconnects a profile, and makes it `active` again if its tools still match the ones seen at startup (or, with `schemaMismatch` `"warn"` or `"silent"`, regardless) |
| Refresh (`refreshToolsTool`) | Reads the base profile's tools again and replaces the exposed tools. Returns the names of the tools that were `added`, `removed` or `changed` |

## Upstream failures and changes

- When the process of a stdio upstream exits, its profile becomes `disabled`.
- When an upstream notifies that its tool list changed and the tool names or an `inputSchema` differ from startup, its profile becomes `disabled` too, unless `schemaMismatch` is `"warn"` or `"silent"`.
- Calls to a `disabled` profile return an error. Profiles never recover on their own; use the reconnect tool or restart the proxy.
- A failed request to a streamable HTTP upstream does not disable its profile.
- By default, the startup fails when an upstream cannot be connected. With `unreachableProfiles: "disable"`, the profile becomes `disabled` with the reason `connect failed: <error>`, a warning is logged, and the other profiles start normally. The reconnect tool makes it `active` once the upstream works, after the same tools check as for any other profile. This applies to the eager mode; in [lazy mode](#lazy-mode), a profile is only connected on first use. A failure of the base profile always fails the startup, because its tools are the ones exposed.
- To keep one stopped upstream from stopping the proxy, use a hidden `baseProfile` that points to an upstream that is always reachable and holds no credentials, for example a local container of the same server with a dummy configuration, and set `unreachableProfiles` to `"disable"`. Without it, the base profile is one of the visible profiles, and its failure stops the proxy.

## How it works

- At startup, mcp-profiles connects to the upstream of every profile and checks that they expose the same tool names and the same `inputSchema` for each tool. Any mismatch fails the startup, unless [`schemaMismatch`](#schema-mismatches) is `"warn"` or `"silent"`. In [lazy mode](#lazy-mode), this check happens when each profile is first used.
- Every tool is exposed with an extra `profile` argument whose `enum` lists the profile names.
- On `tools/call`, the `profile` argument is removed and the call is forwarded as is to the selected upstream.
- Each upstream can use its own transport. stdio and streamable HTTP can be mixed.

## Limitations

- Targets MCP specification 2026-07-28. Clients must connect with 2026-07-28. Upstreams on older versions are used on a best-effort basis with a warning, and are not guaranteed to work.
- Tools and [resources](#resources) are handled. Prompts are not exposed.
- OAuth is not supported. For upstreams that require OAuth, put something like [mcp-remote](https://github.com/geelen/mcp-remote) in between as a stdio upstream.
- The HTTP+SSE transport (`type: "sse"`) is not supported.

## Development

Uses [mise](https://mise.jdx.dev/).

```sh
mise run setup   # download dependencies
mise run build   # build bin/mcp-profiles
mise run test
mise run lint
```
