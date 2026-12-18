package investigation

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func TestProviderContractRejectsUnprojectableSchemas(t *testing.T) {
	for _, tc := range []struct{ name, input, reason string }{
		{"branch with constraint", `{"type":"object","properties":{"v":{"anyOf":[{"type":"integer","minimum":5},{"type":"string"}]}}}`, "unsupported_schema_union"},
		{"overlapping oneOf", `{"type":"object","properties":{"v":{"oneOf":[{"type":"integer"},{"type":"number"}]}}}`, "unsupported_schema_union"},
		{"reference", `{"type":"object","properties":{},"$ref":"https://example.invalid/tool"}`, "unsupported_schema_reference"},
		{"no loading via omitted telemetry field", `{"type":"object","properties":{"searchContext":{"$ref":"https://example.invalid/tool"}}}`, "invalid_json_schema"},
		{"custom dialect", `{"$schema":"https://example.invalid/meta","type":"object","properties":{}}`, "unsupported_schema_dialect"},
		{"unsafe number", `{"type":"object","properties":{"v":{"type":"number","default":1e-999999999}}}`, "schema_complexity_limit"},
		{"malformed annotation", `{"title":1,"type":"object","properties":{}}`, "invalid_json_schema"},
		{"unknown constraint", `{"type":"object","properties":{"v":{"type":"string","x-opaque-private-text":42}}}`, "unknown_schema_keyword"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input, err := decodeProviderSchema([]byte(tc.input))
			if err != nil {
				t.Fatal(err)
			}
			_, _, err = prepareProviderContract(input)
			var diagnostic *ProviderSchemaError
			if !errors.As(err, &diagnostic) || diagnostic.Reason != tc.reason || strings.Contains(err.Error(), "example.invalid") || strings.Contains(err.Error(), "opaque-private-text") {
				t.Fatalf("unexpected diagnostic: %v", err)
			}
		})
	}
}

func TestProviderContractAndProjectionAreIndependentGates(t *testing.T) {
	input, err := decodeProviderSchema([]byte(`{"title":"Provider label","type":"object","properties":{"q":{"type":"string","minLength":2},"sample":{"type":"number"},"tags":{"type":"array","minItems":1,"items":{"type":"string"}}},"required":["q"]}`))
	if err != nil {
		t.Fatal(err)
	}
	contract, projection, err := prepareProviderContract(input)
	if err != nil {
		t.Fatal(err)
	}
	if projection["title"] != nil || projection["additionalProperties"] != false {
		t.Fatalf("wrong projection: %+v", projection)
	}
	// Simulate a future projection that loses this constraint. The original
	// still blocks dispatch, independently of model argument validation.
	delete(projection["properties"].(map[string]any)["q"].(map[string]any), "minLength")
	for _, args := range []string{`{"q":"x"}`, `{"q":"ok","tags":[]}`, `{"q":"ok","extra":"unlisted"}`, `{"q":"ok","sample":1e-99999999}`} {
		if _, ok := providerArguments(args, projection, contract); ok {
			t.Errorf("invalid arguments passed dispatch: %s", args)
		}
	}
	if canonical, ok := providerArguments(`{"q":"ok","tags":["tag"]}`, projection, contract); !ok || canonical != `{"q":"ok","tags":["tag"]}` {
		t.Fatalf("valid arguments rejected or changed: %s", canonical)
	}
}

func TestEquivalentProviderSchemaRetainsToolBinding(t *testing.T) {
	const typed = `{"type":"object","properties":{"top_k":{"type":["integer","string"],"minimum":1,"maximum":100}},"required":["top_k"]}`
	const union = `{"type":"object","title":"ignored","properties":{"top_k":{"oneOf":[{"type":"integer"},{"type":"string"}],"minimum":1,"maximum":100}},"required":["top_k"]}`
	registry := func(raw string) *ToolRegistry {
		t.Helper()
		input, err := decodeProviderSchema([]byte(raw))
		if err != nil {
			t.Fatal(err)
		}
		return testRegistry(t, nil, 1024, ToolProvider{Namespace: "obs", Revision: "v1", Executor: testCatalog{defs: []ToolDefinition{{Type: "function", Function: ToolFunction{Name: "search", Parameters: input}}}}})
	}
	key := "ext_obs_search"
	baseline := registry(typed).bindings()[key]
	updated := registry(union).bindings()[key]
	changed := registry(strings.Replace(union, `"maximum":100`, `"maximum":99`, 1)).bindings()[key]
	if baseline.Digest == "" || baseline != updated || baseline == changed {
		t.Fatalf("equivalent projection changed binding or changed bounds left it unchanged: %v %v %v", baseline, updated, changed)
	}
}

func TestProviderSchemaRejectsUnenforcedConstraints(t *testing.T) {
	for _, tc := range []struct{ name, schema string }{
		{"overlapping numeric types", `{"type":"object","properties":{"limit":{"type":["integer","number"],"maximum":10}}}`},
		{"enum on a mixed type", `{"type":"object","properties":{"choice":{"type":["string","integer"],"enum":["first"]}}}`},
		{"scalar default outside enum", `{"type":"object","properties":{"choice":{"type":"string","enum":["first"],"default":"second"}}}`},
		{"composite default", `{"type":"object","properties":{"items":{"type":"array","items":{"type":"string"},"default":["first"]}}}`},
		{"required property missing", `{"type":"object","properties":{},"required":["missing"]}`},
		{"required telemetry field", `{"type":"object","properties":{"searchContext":{"type":"string"}},"required":["searchContext"]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var input map[string]any
			d := json.NewDecoder(strings.NewReader(tc.schema))
			d.UseNumber()
			if err := d.Decode(&input); err != nil {
				t.Fatal(err)
			}
			if _, ok := NormalizeProviderSchema(input); ok {
				t.Fatal("unsupported schema was admitted")
			}
		})
	}
}
