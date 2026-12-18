package investigation

import (
	"encoding/json"
	"strings"
	"testing"
)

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
