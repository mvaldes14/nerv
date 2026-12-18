package investigation

import (
	"context"
	"slices"
	"testing"
)

func TestCachedProviderSnapshotPreservesBindingsAndNativeOrder(t *testing.T) {
	native := testCatalog{defs: []ToolDefinition{providerTestDefinition("z_native"), providerTestDefinition("a_native")}}
	var calls int
	def := providerTestDefinition("lookup")
	fake := testCatalog{defs: []ToolDefinition{def}, run: func(_ context.Context, call ToolCall) ToolResult {
		calls++
		return providerTestSuccess(call, `{"value":42}`)
	}}

	base := testRegistry(t, native, 1024)
	current := testRegistry(t, nil, 1024, ToolProvider{Namespace: "obs", Revision: "same-route", Executor: fake})
	reads := 0
	registry := base.WithProviderSource(func() []*ToolRegistry {
		reads++
		if current == nil {
			return nil
		}
		return []*ToolRegistry{current}
	})
	defs, bindings := toolCatalogSnapshot(registry)
	var names []string
	for _, def := range defs {
		names = append(names, def.Function.Name)
		if bindings[def.Function.Name].Digest == "" {
			t.Fatalf("definition without binding: %q", def.Function.Name)
		}
	}
	if reads != 1 || !slices.Equal(names, []string{"z_native", "a_native", "ext_obs_lookup"}) {
		t.Fatalf("snapshot mixed catalogs or changed order: %d reads, %v", reads, names)
	}
	call := providerTestCall("call", "ext_obs_lookup", "{}")
	if got := executeCheckpointedTool(t.Context(), registry, bindings, call); got.Outcome != EvidenceSuccess {
		t.Fatalf("same binding did not execute: %+v", got)
	}

	def.Function.Parameters = map[string]any{"type": "object", "additionalProperties": false, "properties": map[string]any{
		"new_optional": map[string]any{"type": "boolean"},
	}}
	fake.defs = []ToolDefinition{def}
	current = testRegistry(t, nil, 1024, ToolProvider{Namespace: "obs", Revision: "same-route", Executor: fake})
	if got := executeCheckpointedTool(t.Context(), registry, bindings, call); got.ErrorClass != "tool_binding_unavailable" || calls != 1 {
		t.Fatalf("pending call ran after schema drift: %+v, %d calls", got, calls)
	}
	_, newBindings := toolCatalogSnapshot(registry)
	if got := executeCheckpointedTool(t.Context(), registry, newBindings, call); got.Outcome != EvidenceSuccess || calls != 2 {
		t.Fatalf("fresh workflow could not use refreshed schema: %+v, %d calls", got, calls)
	}
	current = nil
	if got := executeCheckpointedTool(t.Context(), registry, newBindings, call); got.ErrorClass != "tool_binding_unavailable" || calls != 2 {
		t.Fatalf("pending call ran after catalog removal: %+v, %d calls", got, calls)
	}
	if defs, _ := toolCatalogSnapshot(registry); len(defs) != 2 {
		t.Fatalf("removed catalog still exposed: %+v", defs)
	}
}
