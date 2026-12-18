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
	// Simulate a future projection that loses this constraint. Prove the
	// projection actually permits the call before testing the other gate.
	delete(projection["properties"].(map[string]any)["q"].(map[string]any), "minLength")
	const tooShort = `{"q":"x"}`
	if !matchesToolArguments(map[string]any{"q": "x"}, projection, true) {
		t.Fatal("test requires a projection that accepts the short query")
	}
	if _, ok := providerArguments(tooShort, projection, contract); ok {
		t.Fatal("compiled source failed to reject the short query")
	}

	// Conversely, the source schema defaults to open objects. The registry
	// must still reject arguments outside the approved closed projection.
	const undeclared = `{"q":"ok","extra":"unlisted"}`
	if err := contract.original.Validate(map[string]any{"q": "ok", "extra": "unlisted"}); err != nil {
		t.Fatalf("test requires an open source schema: %v", err)
	}
	for _, args := range []string{`{"q":"ok","tags":[]}`, undeclared, `{"q":"ok","sample":1e-99999999}`} {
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

func TestProviderMinimumBounds(t *testing.T) {
	// A minimum without a maximum is a valid constraint, not an omitted
	// check. The normalized model schema must retain and enforce both minima.
	input, err := decodeProviderSchema([]byte(`{"type":"object","properties":{"q":{"type":"string","minLength":2},"tags":{"type":"array","minItems":1,"items":{"type":"string"}}}}`))
	if err != nil {
		t.Fatal(err)
	}
	schema, ok := NormalizeProviderSchema(input)
	if !ok {
		t.Fatal("minimum-only bounds should be accepted")
	}
	for _, args := range []map[string]any{{"q": "é"}, {"tags": []any{}}} {
		if matchesToolArguments(args, schema, true) {
			t.Errorf("provider minimum was ignored: %v", args)
		}
		if !matchesToolArguments(args, schema, false) {
			t.Errorf("native argument filtering changed: %v", args)
		}
	}
	if !matchesToolArguments(map[string]any{"q": "éa", "tags": []any{"tag"}}, schema, true) {
		t.Fatal("provider argument at minimum was rejected")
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
		{"negative minimum length", `{"type":"object","properties":{"q":{"type":"string","minLength":-1}}}`},
		{"non-integer minimum item count", `{"type":"object","properties":{"tags":{"type":"array","minItems":0.5,"items":{"type":"string"}}}}`},
		{"inverted length bounds", `{"type":"object","properties":{"q":{"type":"string","minLength":5,"maxLength":4}}}`},
		{"inverted item count bounds", `{"type":"object","properties":{"tags":{"type":"array","minItems":5,"maxItems":4,"items":{"type":"string"}}}}`},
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
