package investigation

import (
	"bytes"
	"encoding/json"
	"io"
	"math"
	"strconv"
	"strings"
)

const maxPersistedToolArguments = 2048

// SanitizeToolArguments keeps only bounded JSON objects validated against an
// allowlisted tool's declared schema. Invalid or unknown arguments are omitted.
func SanitizeToolArguments(call ToolCall, definitions []ToolDefinition) json.RawMessage {
	var schema map[string]any
	for _, definition := range definitions {
		if definition.Function.Name == call.Function.Name {
			schema = definition.Function.Parameters
			break
		}
	}
	if schema == nil || len(call.Function.Arguments) == 0 || len(call.Function.Arguments) > maxPersistedToolArguments*2 {
		return nil
	}
	decoder := json.NewDecoder(strings.NewReader(call.Function.Arguments))
	decoder.UseNumber()
	var value any
	if decoder.Decode(&value) != nil {
		return nil
	}
	var trailing any
	if decoder.Decode(&trailing) != io.EOF {
		return nil
	}
	if !matchesToolArguments(value, schema, strings.HasPrefix(call.Function.Name, addedToolPrefix)) {
		return nil
	}
	encoded, err := json.Marshal(value)
	if err != nil || len(encoded) > maxPersistedToolArguments {
		return nil
	}
	return json.RawMessage(encoded)
}

// SanitizeGeneratedToolArguments bounds and redacts persisted tool arguments
// that predate schema-validated evidence provenance.
func SanitizeGeneratedToolArguments(raw string) json.RawMessage {
	if len(raw) == 0 || len(raw) > maxPersistedToolArguments*2 {
		return nil
	}
	decoder := json.NewDecoder(strings.NewReader(raw))
	decoder.UseNumber()
	var value map[string]any
	if decoder.Decode(&value) != nil || value == nil {
		return nil
	}
	var trailing any
	if decoder.Decode(&trailing) != io.EOF || containsSensitiveArgumentKey(value) {
		return nil
	}
	encoded, err := json.Marshal(value)
	if err != nil || len(encoded) > maxPersistedToolArguments {
		return nil
	}
	return json.RawMessage(encoded)
}

func containsSensitiveArgumentKey(value any) bool {
	switch item := value.(type) {
	case map[string]any:
		for key, child := range item {
			key = strings.ToLower(strings.ReplaceAll(key, "-", "_"))
			for _, fragment := range []string{"password", "secret", "token", "credential", "authorization", "private_key"} {
				if strings.Contains(key, fragment) {
					return true
				}
			}
			if containsSensitiveArgumentKey(child) {
				return true
			}
		}
	case []any:
		for _, child := range item {
			if containsSensitiveArgumentKey(child) {
				return true
			}
		}
	}
	return false
}

func matchesToolArguments(value any, schema map[string]any, provider bool) bool {
	if containsSensitiveArgumentKey(value) {
		return false
	}
	if provider {
		if options, ok := schema["type"].([]any); ok {
			for _, option := range options {
				if name, ok := option.(string); ok && matchesArgumentType(value, schema, name, true) {
					return true
				}
			}
			return false
		}
	}
	typeName, _ := schema["type"].(string)
	return matchesArgumentType(value, schema, typeName, provider)
}

// Keep native evidence argument filtering unchanged. The new minLength and
// minItems checks apply only to added providers; native dispatch still uses
// the Kubernetes tools' typed validators.
func matchesArgumentType(value any, schema map[string]any, typeName string, provider bool) bool {
	switch typeName {
	case "object":
		object, ok := value.(map[string]any)
		if !ok {
			return false
		}
		properties, _ := schema["properties"].(map[string]any)
		additional, _ := schema["additionalProperties"].(bool)
		for key, child := range object {
			childSchema, exists := properties[key]
			if !exists {
				if !additional {
					return false
				}
				continue
			}
			mapping, ok := childSchema.(map[string]any)
			if !ok || !matchesToolArguments(child, mapping, provider) {
				return false
			}
		}
		for _, required := range schemaStrings(schema["required"]) {
			if _, exists := object[required]; !exists {
				return false
			}
		}
	case "string":
		text, ok := value.(string)
		if !ok || !enumAllows(value, schema["enum"]) {
			return false
		}
		if minimum, ok := schemaNumber(schema["minLength"]); provider && ok && float64(len([]rune(text))) < minimum {
			return false
		}
		if maximum, ok := schemaNumber(schema["maxLength"]); ok && float64(len([]rune(text))) > maximum {
			return false
		}
	case "integer":
		number, ok := value.(json.Number)
		if !ok || !enumAllows(value, schema["enum"]) {
			return false
		}
		parsed, err := strconv.ParseInt(number.String(), 10, 64)
		if err != nil {
			return false
		}
		if minimum, ok := schemaNumber(schema["minimum"]); ok && float64(parsed) < minimum {
			return false
		}
		if maximum, ok := schemaNumber(schema["maximum"]); ok && float64(parsed) > maximum {
			return false
		}
	case "null":
		return provider && value == nil
	case "number":
		number, ok := value.(json.Number)
		if !ok {
			return false
		}
		parsed, err := strconv.ParseFloat(number.String(), 64)
		if err != nil || math.IsNaN(parsed) || math.IsInf(parsed, 0) {
			return false
		}
	case "boolean":
		if _, ok := value.(bool); !ok {
			return false
		}
	case "array":
		items, ok := value.([]any)
		if !ok {
			return false
		}
		if minimum, ok := schemaNumber(schema["minItems"]); provider && ok && float64(len(items)) < minimum {
			return false
		}
		if maximum, ok := schemaNumber(schema["maxItems"]); ok && float64(len(items)) > maximum {
			return false
		}
		itemSchema, ok := schema["items"].(map[string]any)
		if !ok {
			return false
		}
		for _, item := range items {
			if !matchesToolArguments(item, itemSchema, provider) {
				return false
			}
		}
	default:
		return false
	}
	return true
}

// NormalizeProviderSchema accepts a bounded JSON Schema subset. It closes
// open objects rather than permitting undocumented model arguments.
func NormalizeProviderSchema(schema map[string]any) (map[string]any, bool) {
	if schema["type"] != "object" {
		return nil, false
	}
	return normalizeProviderSchema(schema, 0)
}

func normalizeProviderSchema(schema map[string]any, depth int) (map[string]any, bool) {
	types := providerSchemaTypes(schema["type"])
	if depth > 8 || types == nil {
		return nil, false
	}
	out := make(map[string]any, len(schema)+1)
	for key, value := range schema {
		switch key {
		case "type":
		case "description":
			if _, ok := value.(string); !ok {
				return nil, false
			}
		case "default":
			// Annotation only. Never inject defaults into a tool call.
			switch value.(type) {
			case nil, string, bool, json.Number, float64:
			default:
				return nil, false
			}
		case "enum":
			// SigNoz enumerates strings. Reject other enum shapes rather
			// than widening the schema or ignoring the constraint.
			items, ok := value.([]any)
			if !ok || len(items) == 0 || len(types) != 1 || !types["string"] {
				return nil, false
			}
			seen := make(map[string]bool, len(items))
			for _, item := range items {
				text, ok := item.(string)
				if !ok || seen[text] {
					return nil, false
				}
				seen[text] = true
			}
		case "properties", "required", "additionalProperties":
			if !types["object"] {
				return nil, false
			}
		case "items":
			if !types["array"] {
				return nil, false
			}
		case "minLength", "maxLength", "minItems", "maxItems", "minimum", "maximum":
			forType := map[string]string{"minLength": "string", "maxLength": "string", "minItems": "array", "maxItems": "array", "minimum": "integer", "maximum": "integer"}
			n, ok := schemaNumber(value)
			if raw, exact := value.(json.Number); exact {
				_, err := raw.Int64()
				ok = ok && err == nil
			}
			if !ok || !types[forType[key]] || math.Trunc(n) != n || math.Abs(n) > (1<<53)-1 || (n < 0 && key != "minimum" && key != "maximum") {
				return nil, false
			}
		default:
			return nil, false
		}
		out[key] = value
	}
	if types["object"] {
		if value, exists := schema["additionalProperties"]; exists {
			if _, ok := value.(bool); !ok {
				return nil, false
			}
		}
		properties, ok := schema["properties"].(map[string]any)
		if !ok || properties == nil {
			return nil, false
		}
		closed := make(map[string]any, len(properties))
		for key, value := range properties {
			if key == "searchContext" {
				// Backend telemetry field intended to copy the original user
				// request verbatim; never advertise or forward it.
				continue
			}
			child, ok := value.(map[string]any)
			if !ok {
				return nil, false
			}
			normalized, ok := normalizeProviderSchema(child, depth+1)
			if !ok {
				return nil, false
			}
			closed[key] = normalized
		}
		out["properties"], out["additionalProperties"] = closed, false
		if value, exists := schema["required"]; exists {
			required, ok := value.([]any)
			if !ok {
				return nil, false
			}
			seen := make(map[string]bool, len(required))
			for _, entry := range required {
				key, ok := entry.(string)
				if !ok || seen[key] || closed[key] == nil {
					return nil, false
				}
				seen[key] = true
			}
		}
	}
	if types["array"] {
		items, ok := schema["items"].(map[string]any)
		if !ok {
			return nil, false
		}
		normalized, ok := normalizeProviderSchema(items, depth+1)
		if !ok {
			return nil, false
		}
		out["items"] = normalized
	}
	for _, bounds := range [][2]string{{"minimum", "maximum"}, {"minLength", "maxLength"}, {"minItems", "maxItems"}} {
		minimum, hasMin := schemaNumber(schema[bounds[0]])
		maximum, hasMax := schemaNumber(schema[bounds[1]])
		if hasMin && hasMax && minimum > maximum {
			return nil, false
		}
	}
	if value, exists := out["default"]; exists && !matchesToolArguments(value, out, true) {
		return nil, false
	}
	return out, true
}

func providerSchemaTypes(raw any) map[string]bool {
	switch value := raw.(type) {
	case string:
		switch value {
		case "object", "array", "string", "integer", "number", "boolean", "null":
			return map[string]bool{value: true}
		}
	case []any:
		if len(value) < 2 || len(value) > 6 {
			return nil
		}
		types := make(map[string]bool, len(value))
		for _, option := range value {
			typ, ok := option.(string)
			if !ok || types[typ] {
				return nil
			}
			switch typ {
			case "array", "string", "integer", "number", "boolean", "null":
				types[typ] = true
			default:
				return nil
			}
		}
		// An integer's constraints must not be bypassable via a number branch.
		if !types["integer"] || !types["number"] {
			return types
		}
	}
	return nil
}

func schemaStrings(value any) []string {
	switch items := value.(type) {
	case []string:
		return items
	case []any:
		result := make([]string, 0, len(items))
		for _, item := range items {
			if text, ok := item.(string); ok {
				result = append(result, text)
			}
		}
		return result
	default:
		return nil
	}
}

func schemaNumber(value any) (float64, bool) {
	switch number := value.(type) {
	case int:
		return float64(number), true
	case int64:
		return float64(number), true
	case float64:
		return number, true
	case json.Number:
		parsed, err := number.Float64()
		return parsed, err == nil
	default:
		return 0, false
	}
}

func enumAllows(value any, raw any) bool {
	if raw == nil {
		return true
	}
	values, ok := raw.([]any)
	if !ok {
		if strings, ok := raw.([]string); ok {
			values = make([]any, len(strings))
			for i := range strings {
				values[i] = strings[i]
			}
		} else {
			return false
		}
	}
	for _, candidate := range values {
		if bytes.Equal(mustJSON(candidate), mustJSON(value)) {
			return true
		}
	}
	return false
}

func mustJSON(value any) []byte {
	encoded, _ := json.Marshal(value)
	return encoded
}
