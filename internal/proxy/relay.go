package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/386jp/mcp-profiles/internal/config"
	"github.com/386jp/mcp-profiles/internal/toolset"
	"github.com/386jp/mcp-profiles/internal/upstream"
)

// relayTool returns the definition of the relay tool. It is a write tool, so it has no annotations.
func (p *Proxy) relayTool() *mcp.Tool {
	rules := slices.Sorted(maps.Keys(p.cfg.RelayRules))
	entries := make([]string, 0, len(rules))
	for _, name := range rules {
		r := p.cfg.RelayRules[name]
		entries = append(entries, fmt.Sprintf("%s: %s -> %s", name, r.SourceTool, r.TargetTool))
	}
	props := map[string]any{
		"rule":        map[string]any{"type": "string", "enum": rules, "description": "Relay rule to run."},
		"source":      map[string]any{"type": "string", "enum": p.callable, "description": "Profile the source tool is called on."},
		"source_args": map[string]any{"type": "object", "description": "Arguments of the source tool."},
		"target":      map[string]any{"type": "string", "enum": p.callable, "description": "Profile the target tool is called on."},
		"target_args": map[string]any{"type": "object", "description": "Arguments of the target tool besides the ones the rule fills from the source result."},
	}
	if p.confirmName != "" {
		props[p.confirmName] = map[string]any{"type": "string", "description": toolset.ConfirmDescription}
	}
	description := "Call a read-only source tool on the source profile and pass fields of its result to a target tool on the target profile, " +
		"without the result passing through the client. The text of the source result must be a JSON object. " +
		"For each field of the rule, the value of that source result field is set as the target argument. " +
		"The source result is never returned; the result of the target tool is. Rules: " + strings.Join(entries, "; ") + "."
	if p.resourcesNamespaced() {
		description += " " + relayURIDescription
	}
	return &mcp.Tool{
		Name:        p.cfg.RelayTool,
		Description: description,
		InputSchema: map[string]any{
			"type":       "object",
			"properties": props,
			"required":   []string{"rule", "source", "target"},
		},
	}
}

// relayRefusal returns the error result of a refused relay. It names the rule and the check, never a value.
func relayRefusal(rule, format string, args ...any) *mcp.CallToolResult {
	return errorResult(fmt.Sprintf("relay rule %q refused: %s", rule, fmt.Sprintf(format, args...)))
}

// relayString reads a required string argument.
func relayString(args map[string]json.RawMessage, name string) (string, bool) {
	var s string
	if err := json.Unmarshal(args[name], &s); err != nil {
		return "", false
	}
	return s, true
}

// relayObject reads an optional object argument. A missing or null argument is an empty object.
func relayObject(args map[string]json.RawMessage, name string) (map[string]json.RawMessage, bool) {
	raw, ok := args[name]
	if !ok || string(raw) == "null" {
		return map[string]json.RawMessage{}, true
	}
	obj := map[string]json.RawMessage{}
	if err := json.Unmarshal(raw, &obj); err != nil || obj == nil {
		return nil, false
	}
	return obj, true
}

func (p *Proxy) handleRelay(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	args, err := parseArgs(req.Params.Arguments)
	if err != nil {
		return errorResult(err.Error()), nil
	}
	confirm := p.takeConfirm(args)

	ruleName, _ := relayString(args, "rule")
	rule, ok := p.cfg.RelayRules[ruleName]
	if !ok {
		return errorResult(fmt.Sprintf("unknown relay rule %q; choose one of %s", ruleName, strings.Join(slices.Sorted(maps.Keys(p.cfg.RelayRules)), ", "))), nil
	}
	source, _ := relayString(args, "source")
	target, _ := relayString(args, "target")
	for _, profile := range []struct{ arg, name string }{{"source", source}, {"target", target}} {
		if !slices.Contains(p.callable, profile.name) {
			return relayRefusal(ruleName, "argument %q must be one of %s", profile.arg, strings.Join(p.callable, ", ")), nil
		}
	}
	sourceArgs, ok := relayObject(args, "source_args")
	if !ok {
		return relayRefusal(ruleName, "argument %q must be an object", "source_args"), nil
	}
	targetArgs, ok := relayObject(args, "target_args")
	if !ok {
		return relayRefusal(ruleName, "argument %q must be an object", "target_args"), nil
	}

	sourceDef, ok := p.baseTool(rule.SourceTool)
	if !ok || !toolset.ReadOnly(sourceDef) {
		return relayRefusal(ruleName, "source tool %q is not a read-only tool", rule.SourceTool), nil
	}
	targetDef, ok := p.baseTool(rule.TargetTool)
	if !ok {
		return relayRefusal(ruleName, "target tool %q does not exist", rule.TargetTool), nil
	}

	// Only a callable profile is protected, and only if the confirmation argument exists.
	if profile := p.cfg.Profiles[target]; !toolset.ReadOnly(targetDef) && p.confirmName != "" && profile.Protected && profile.Callable() && confirm != target {
		return errorResult(fmt.Sprintf("profile %q is protected; repeat its name in argument %q to call %q", target, p.confirmName, rule.TargetTool)), nil
	}

	for _, arg := range slices.Sorted(maps.Values(rule.Fields)) {
		if _, set := targetArgs[arg]; set {
			return relayRefusal(ruleName, "target_args sets %q, which the rule fills from the source result", arg), nil
		}
	}

	// Refuse before the source call when the target tool is already known to differ.
	if err := p.upstreams[target].CheckCallable(rule.TargetTool); err != nil {
		return relayRefusal(ruleName, "profile %q: %v", target, err), nil
	}

	fields, refusal := p.relaySource(ctx, ruleName, rule, source, sourceArgs)
	if refusal != nil {
		return refusal, nil
	}
	for field, arg := range rule.Fields {
		targetArgs[arg] = fields[field]
	}

	p.markUsed(target)
	res, err := p.upstreams[target].CallTool(ctx, &mcp.CallToolParams{Name: rule.TargetTool, Arguments: targetArgs})
	if err != nil {
		return errorResult(fmt.Sprintf("profile %q: %v", target, err)), nil
	}
	// Protocol-owned keys such as the upstream's serverInfo must not reach the client.
	for k := range res.Meta {
		if strings.HasPrefix(k, reservedMetaPrefix) {
			delete(res.Meta, k)
		}
	}
	if p.resourcesNamespaced() {
		namespaceToolResult(res, target)
	}
	return res, nil
}

// relaySource calls the source tool and returns the values of the fields of the rule from its
// result. A refusal never contains a part of the source result.
func (p *Proxy) relaySource(ctx context.Context, ruleName string, rule config.RelayRule, source string, sourceArgs map[string]json.RawMessage) (map[string]json.RawMessage, *mcp.CallToolResult) {
	p.markUsed(source)
	res, err := p.upstreams[source].CallTool(ctx, &mcp.CallToolParams{Name: rule.SourceTool, Arguments: sourceArgs})
	if err != nil {
		// The state of the profile comes from mcp-profiles and is returned. Any other error, such as
		// a JSON-RPC error of the source server, is only logged, because it could hold source data.
		var unavailable *upstream.UnavailableError
		var mismatch *upstream.MismatchError
		if errors.As(err, &unavailable) || errors.As(err, &mismatch) {
			return nil, relayRefusal(ruleName, "calling %q on profile %q failed: %v", rule.SourceTool, source, err)
		}
		p.logger.Debug("relay source call failed", "rule", ruleName, "profile", source, "error", err)
		return nil, relayRefusal(ruleName, "calling %q on profile %q failed", rule.SourceTool, source)
	}
	var content string
	var found bool
	for _, c := range res.Content {
		if t, ok := c.(*mcp.TextContent); ok {
			content, found = t.Text, true
			break
		}
	}
	if res.IsError {
		// The error text is only logged, because it could hold a part of the source data.
		p.logger.Debug("relay source returned an error", "rule", ruleName, "profile", source, "text", content)
		return nil, relayRefusal(ruleName, "source tool %q on profile %q returned an error", rule.SourceTool, source)
	}
	if !found {
		return nil, relayRefusal(ruleName, "source tool %q on profile %q returned no text content", rule.SourceTool, source)
	}
	if limit := p.cfg.RelayLimit(); len(content) > limit {
		return nil, relayRefusal(ruleName, "source result of %d bytes exceeds relayMaxBytes %d", len(content), limit)
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal([]byte(content), &obj); err != nil || obj == nil {
		return nil, relayRefusal(ruleName, "source result of tool %q is not a JSON object", rule.SourceTool)
	}
	for _, field := range slices.Sorted(maps.Keys(rule.Fields)) {
		if _, ok := obj[field]; !ok {
			return nil, relayRefusal(ruleName, "source result has no field %q", field)
		}
	}
	return obj, nil
}
