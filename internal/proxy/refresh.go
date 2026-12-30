package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/386jp/mcp-profiles/internal/config"
	"github.com/386jp/mcp-profiles/internal/toolset"
	"github.com/386jp/mcp-profiles/internal/upstream"
)

// refreshResult lists the exposed tools that a refresh added, removed or changed, sorted by name.
type refreshResult struct {
	Added   []string `json:"added"`
	Removed []string `json:"removed"`
	Changed []string `json:"changed"`
}

func (p *Proxy) refreshTool() *mcp.Tool {
	destructive := false
	return &mcp.Tool{
		Name:        p.cfg.RefreshToolsTool,
		Description: "Read the tool definitions from the base profile again and update the tool list. Returns the names of the tools that were added, removed or changed.",
		InputSchema: map[string]any{"type": "object"},
		Annotations: &mcp.ToolAnnotations{DestructiveHint: &destructive, IdempotentHint: true},
	}
}

// handleRefresh reads the base profile's tools again and replaces the exposed tools.
// If any check fails, nothing is changed.
func (p *Proxy) handleRefresh(ctx context.Context, _ *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	p.refreshMu.Lock()
	defer p.refreshMu.Unlock()

	base := p.baseProfile()
	baseTools, err := p.upstreams[base].ReadTools(ctx)
	if err != nil {
		return errorResult(fmt.Sprintf("profile %q: %v", base, err)), nil
	}

	// Read the profiles that are connected. Idle and disabled ones are checked when they connect.
	read := map[string][]*mcp.Tool{}
	down := map[string]error{}
	for _, name := range p.callable {
		u := p.upstreams[name]
		if u.State().Status != upstream.StatusActive {
			continue
		}
		if name == base {
			read[name] = baseTools
			continue
		}
		tools, err := u.ReadTools(ctx)
		if err != nil {
			if p.cfg.UnreachableProfiles == config.UnreachableDisable {
				down[name] = err
				continue
			}
			return errorResult(fmt.Sprintf("profile %q: %v", name, err)), nil
		}
		read[name] = tools
	}

	if !p.cfg.ToleratesMismatch() {
		var errs []error
		for _, name := range p.callable {
			tools, ok := read[name]
			if !ok || name == base {
				continue
			}
			diffs, err := toolset.Diff(baseTools, tools)
			if err != nil {
				return errorResult(fmt.Sprintf("profile %q: %v", name, err)), nil
			}
			if diffs != nil {
				errs = append(errs, fmt.Errorf("profile %q: tools differ from base profile %q: %s", name, base, toolset.FormatDiff(diffs)))
			}
		}
		if len(errs) > 0 {
			return errorResult("tools were not refreshed: " + errors.Join(errs...).Error()), nil
		}
	}

	exposed, err := p.exposedTools(baseTools)
	if err != nil {
		return errorResult(err.Error()), nil
	}
	res, err := diffExposed(p.exposed, exposed)
	if err != nil {
		return errorResult(err.Error()), nil
	}

	// All checks passed. From here on, the refresh is applied.
	for name, err := range down {
		p.logger.Warn("disabled profile", "profile", name, "reason", "refresh failed", "error", err)
		p.upstreams[name].MarkUnreachable(err)
	}
	// This sets the new snapshot and checks every connected profile against it under the
	// upstream's connect lock, so a profile that connected since the reads above is checked too.
	// With schemaMismatch "warn" or "silent", differences are recorded instead of failing.
	for _, name := range p.names {
		if err := p.upstreams[name].ApplyExpected(ctx, baseTools); err != nil {
			p.logger.Warn("failed to check tools after a refresh", "profile", name, "error", err)
		}
	}
	// The relay tool checks readOnlyHint and the existence of its tools in these definitions.
	p.setBaseTools(baseTools)
	p.server.RemoveTools(res.Removed...)
	byName := map[string]*mcp.Tool{}
	for _, t := range exposed {
		byName[t.Name] = t
	}
	for _, name := range slices.Concat(res.Added, res.Changed) {
		t := byName[name]
		p.server.AddTool(t, p.forwardTool(t.Name, !toolset.ReadOnly(t)))
	}
	p.exposed = exposed
	return structuredResult(res)
}

// diffExposed compares two sets of exposed tools by name. A tool is changed if its definition differs.
func diffExposed(old, updated []*mcp.Tool) (refreshResult, error) {
	res := refreshResult{Added: []string{}, Removed: []string{}, Changed: []string{}}
	oldByName := make(map[string][]byte, len(old))
	for _, t := range old {
		b, err := json.Marshal(t)
		if err != nil {
			return res, fmt.Errorf("tool %q: %w", t.Name, err)
		}
		oldByName[t.Name] = b
	}
	seen := make(map[string]bool, len(updated))
	for _, t := range updated {
		seen[t.Name] = true
		b, err := json.Marshal(t)
		if err != nil {
			return res, fmt.Errorf("tool %q: %w", t.Name, err)
		}
		prev, ok := oldByName[t.Name]
		switch {
		case !ok:
			res.Added = append(res.Added, t.Name)
		case !bytes.Equal(prev, b):
			res.Changed = append(res.Changed, t.Name)
		}
	}
	for _, t := range old {
		if !seen[t.Name] {
			res.Removed = append(res.Removed, t.Name)
		}
	}
	slices.Sort(res.Added)
	slices.Sort(res.Removed)
	slices.Sort(res.Changed)
	return res, nil
}
