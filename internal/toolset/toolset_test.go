package toolset

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func tool(t *testing.T, name, schema string) *mcp.Tool {
	t.Helper()
	var s map[string]any
	if err := json.Unmarshal([]byte(schema), &s); err != nil {
		t.Fatal(err)
	}
	return &mcp.Tool{Name: name, Description: "desc of " + name, InputSchema: s}
}

func TestDiff(t *testing.T) {
	base := []*mcp.Tool{
		tool(t, "a", `{"type": "object", "properties": {"x": {"type": "string"}}}`),
		tool(t, "b", `{"type": "object"}`),
	}

	t.Run("same with different key order and description", func(t *testing.T) {
		other := []*mcp.Tool{
			tool(t, "b", `{"type": "object"}`),
			tool(t, "a", `{"properties": {"x": {"type": "string"}}, "type": "object"}`),
		}
		other[0].Description = "changed"
		diffs, err := Diff(base, other)
		if err != nil || diffs != nil {
			t.Errorf("Diff = %v, %v; want no diff", diffs, err)
		}
	})

	t.Run("mismatch", func(t *testing.T) {
		other := []*mcp.Tool{
			tool(t, "a", `{"type": "object", "properties": {"x": {"type": "number"}}}`),
			tool(t, "c", `{"type": "object"}`),
		}
		diffs, err := Diff(base, other)
		if err != nil {
			t.Fatal(err)
		}
		want := []string{
			`tool "a" has a different inputSchema`,
			`tool "b" is missing`,
			`tool "c" is unexpected`,
		}
		if !reflect.DeepEqual(diffs, want) {
			t.Errorf("Diff = %v, want %v", diffs, want)
		}
	})
}

func TestWithProfileArg(t *testing.T) {
	base := []*mcp.Tool{
		tool(t, "a", `{"type": "object", "properties": {"x": {"type": "string"}}, "required": ["x"]}`),
		tool(t, "b", `{"type": "object"}`),
	}

	t.Run("required without default", func(t *testing.T) {
		got, err := WithProfileArg(base, ProfileArg{Name: "profile", Profiles: []string{"dev", "prod"}})
		if err != nil {
			t.Fatal(err)
		}
		a := got[0].InputSchema.(map[string]any)
		if !reflect.DeepEqual(a["required"], []any{"x", "profile"}) {
			t.Errorf("required = %v", a["required"])
		}
		prop := a["properties"].(map[string]any)["profile"].(map[string]any)
		if !reflect.DeepEqual(prop["enum"], []string{"dev", "prod"}) {
			t.Errorf("enum = %v", prop["enum"])
		}
		b := got[1].InputSchema.(map[string]any)
		if _, ok := b["properties"].(map[string]any)["profile"]; !ok {
			t.Errorf("properties not created: %v", b)
		}
		// The input must not be modified.
		if _, ok := base[0].InputSchema.(map[string]any)["properties"].(map[string]any)["profile"]; ok {
			t.Error("base tool was modified")
		}
	})

	t.Run("optional with default", func(t *testing.T) {
		got, err := WithProfileArg(base, ProfileArg{Name: "profile", Profiles: []string{"dev"}, Default: "dev", ListToolName: "list_profiles"})
		if err != nil {
			t.Fatal(err)
		}
		b := got[1].InputSchema.(map[string]any)
		if _, ok := b["required"]; ok {
			t.Errorf("required should not be set: %v", b["required"])
		}
		desc := b["properties"].(map[string]any)["profile"].(map[string]any)["description"].(string)
		if !strings.Contains(desc, `Defaults to "dev"`) || !strings.Contains(desc, "list_profiles") {
			t.Errorf("description = %q", desc)
		}
	})

	t.Run("custom description", func(t *testing.T) {
		got, err := WithProfileArg(base, ProfileArg{Name: "profile", Profiles: []string{"dev", "prod"}, Default: "dev", ListToolName: "list_profiles", Description: "Pick the instance."})
		if err != nil {
			t.Fatal(err)
		}
		prop := got[1].InputSchema.(map[string]any)["properties"].(map[string]any)["profile"].(map[string]any)
		if prop["description"] != "Pick the instance." {
			t.Errorf("description = %q", prop["description"])
		}
		if !reflect.DeepEqual(prop["enum"], []string{"dev", "prod"}) {
			t.Errorf("enum = %v", prop["enum"])
		}
	})

	t.Run("confirm argument", func(t *testing.T) {
		tools := []*mcp.Tool{base[0], base[1], tool(t, "r", `{"type": "object"}`)}
		tools[2].Annotations = &mcp.ToolAnnotations{ReadOnlyHint: true}
		got, err := WithProfileArg(tools, ProfileArg{Name: "profile", Profiles: []string{"dev"}, Default: "dev", ConfirmName: "confirm_profile"})
		if err != nil {
			t.Fatal(err)
		}
		for i, wantProp := range []bool{true, true, false} {
			props := got[i].InputSchema.(map[string]any)["properties"].(map[string]any)
			prop, has := props["confirm_profile"].(map[string]any)
			if has != wantProp || (has && (prop["type"] != "string" || prop["description"] != ConfirmDescription)) {
				t.Errorf("tool %s: confirm property = %v", got[i].Name, props["confirm_profile"])
			}
		}
		if ReadOnly(base[1]) || !ReadOnly(tools[2]) {
			t.Error("ReadOnly: a tool counts as read-only only with readOnlyHint")
		}
	})

	t.Run("confirm conflict", func(t *testing.T) {
		_, err := WithProfileArg(base, ProfileArg{Name: "profile", Profiles: []string{"dev"}, ConfirmName: "x"})
		if err == nil || !strings.Contains(err.Error(), `already has an argument named "x"`) {
			t.Errorf("err = %v", err)
		}
	})

	t.Run("conflict", func(t *testing.T) {
		_, err := WithProfileArg(base, ProfileArg{Name: "x", Profiles: []string{"dev"}})
		if err == nil || !strings.Contains(err.Error(), `already has an argument named "x"`) {
			t.Errorf("err = %v", err)
		}
	})
}

func TestMismatched(t *testing.T) {
	base := []*mcp.Tool{
		tool(t, "same", `{"type": "object"}`),
		tool(t, "changed", `{"type": "object", "properties": {"x": {"type": "string"}}}`),
		tool(t, "missing", `{"type": "object"}`),
	}
	other := []*mcp.Tool{
		tool(t, "same", `{"type": "object"}`),
		tool(t, "changed", `{"type": "object", "properties": {"x": {"type": "number"}}}`),
		tool(t, "extra", `{"type": "object"}`),
	}
	got, err := Mismatched(base, other)
	if err != nil {
		t.Fatal(err)
	}
	want := []Mismatch{{Tool: "changed", Reason: ReasonInputSchema}, {Tool: "missing", Reason: ReasonMissing}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("Mismatched = %v, want %v", got, want)
	}
}

func TestWithProfileArgDescriptionAffixes(t *testing.T) {
	tools := []*mcp.Tool{{Name: "a", Description: "Does a."}, {Name: "b"}}
	out, err := WithProfileArg(tools, ProfileArg{Name: "profile", Profiles: []string{"dev"}, DescriptionPrefix: "[x] ", DescriptionSuffix: "Read URIs."})
	if err != nil {
		t.Fatal(err)
	}
	if got := out[0].Description; got != "[x] Does a. Read URIs." {
		t.Errorf("a: %q", got)
	}
	if got := out[1].Description; got != "[x] Read URIs." {
		t.Errorf("b: %q", got)
	}
	if tools[0].Description != "Does a." {
		t.Errorf("input changed: %q", tools[0].Description)
	}
}
