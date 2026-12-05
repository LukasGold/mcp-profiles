package proxy

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/386jp/mcp-profiles/internal/upstream"
)

type listProfilesResult struct {
	DefaultProfile string           `json:"defaultProfile,omitempty"`
	Profiles       []upstream.State `json:"profiles"`
}

// profilesPlaceholder is replaced by the profile names and descriptions in listProfilesToolDescription.
const profilesPlaceholder = "{profiles}"

// listProfilesDescription returns the description of the profile listing tool. With
// listProfilesToolDescription, it lists every visible profile with its configured description.
func (p *Proxy) listProfilesDescription() string {
	if p.cfg.ListProfilesToolDescription == "" {
		return "List the profiles that tools can target, with their descriptions and whether each is available."
	}
	entries := make([]string, 0, len(p.visible))
	for _, name := range p.visible {
		if desc := p.cfg.Profiles[name].Description; desc != "" {
			name += " (" + desc + ")"
		}
		entries = append(entries, name)
	}
	return strings.ReplaceAll(p.cfg.ListProfilesToolDescription, profilesPlaceholder, strings.Join(entries, "; "))
}

func (p *Proxy) listProfilesTool() *mcp.Tool {
	return &mcp.Tool{
		Name:        p.cfg.ListProfilesTool,
		Description: p.listProfilesDescription(),
		InputSchema: map[string]any{"type": "object"},
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}
}

func (p *Proxy) handleListProfiles(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	res := listProfilesResult{DefaultProfile: p.cfg.DefaultProfile}
	for _, name := range p.visible {
		res.Profiles = append(res.Profiles, p.upstreams[name].State())
	}
	return structuredResult(res)
}

func (p *Proxy) reconnectTool() *mcp.Tool {
	destructive := false
	return &mcp.Tool{
		Name:        p.cfg.ReconnectTool,
		Description: "Reconnect to the MCP server behind a profile. Use this to recover a disabled profile.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				p.cfg.ProfileArg: map[string]any{
					"type":        "string",
					"enum":        p.callable,
					"description": "Profile to reconnect.",
				},
			},
			"required": []string{p.cfg.ProfileArg},
		},
		Annotations: &mcp.ToolAnnotations{DestructiveHint: &destructive, IdempotentHint: true},
	}
}

func (p *Proxy) handleReconnect(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	args, err := parseArgs(req.Params.Arguments)
	if err != nil {
		return errorResult(err.Error()), nil
	}
	var profile string
	if err := json.Unmarshal(args[p.cfg.ProfileArg], &profile); err != nil {
		return errorResult(fmt.Sprintf("argument %q is required and must be a string", p.cfg.ProfileArg)), nil
	}
	if !p.isVisible(profile) {
		return errorResult(fmt.Sprintf("unknown profile %q", profile)), nil
	}
	if p.cfg.Profiles[profile].Disabled {
		return errorResult(fmt.Sprintf("profile %q is disabled in config and cannot be reconnected", profile)), nil
	}
	state := p.upstreams[profile].Reconnect(ctx)
	if state.Status == upstream.StatusActive {
		p.markUsed(profile)
	}
	return structuredResult(state)
}

// structuredResult returns v as structured content and as JSON text.
func structuredResult(v any) (*mcp.CallToolResult, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	return &mcp.CallToolResult{
		Content:           []mcp.Content{&mcp.TextContent{Text: string(b)}},
		StructuredContent: v,
	}, nil
}
