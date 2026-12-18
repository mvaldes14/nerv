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
	if !matchesArgumentSchema(value, schema) {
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

func matchesArgumentSchema(value any, schema map[string]any) bool {
	if containsSensitiveArgumentKey(value) {
		return false
	}
	typeName, _ := schema["type"].(string)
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
			if !ok || !matchesArgumentSchema(child, mapping) {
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
		if maximum, ok := schemaNumber(schema["maxItems"]); ok && float64(len(items)) > maximum {
			return false
		}
		itemSchema, ok := schema["items"].(map[string]any)
		if !ok {
			return false
		}
		for _, item := range items {
			if !matchesArgumentSchema(item, itemSchema) {
				return false
			}
		}
	default:
		return false
	}
	return true
}

// SupportsProviderSchema checks the same closed schema subset enforced by
// registration and execution. Discovery uses it to omit incompatible tools.
func SupportsProviderSchema(schema map[string]any) bool {
	return schema["type"] == "object" && supportedToolSchema(schema, 0)
}

// supportedToolSchema is a deliberately small, closed subset for added
// providers. Unknown constraints are rejected at registration, not ignored
// by the execution validator. It is not used for the native tool schemas.
func supportedToolSchema(schema map[string]any, depth int) bool {
	if depth > 8 {
		return false
	}
	typ, _ := schema["type"].(string)
	for key, value := range schema {
		switch key {
		case "type":
		case "description":
			if _, ok := value.(string); !ok {
				return false
			}
		case "properties", "required", "additionalProperties":
			if typ != "object" {
				return false
			}
		case "items":
			if typ != "array" {
				return false
			}
		case "maxLength", "maxItems", "minimum", "maximum":
			forType := map[string]string{"maxLength": "string", "maxItems": "array", "minimum": "integer", "maximum": "integer"}
			n, ok := schemaNumber(value)
			if raw, exact := value.(json.Number); exact {
				_, err := raw.Int64()
				ok = ok && err == nil
			}
			if !ok || typ != forType[key] || math.Trunc(n) != n || math.Abs(n) > (1<<53)-1 || (n < 0 && (key == "maxLength" || key == "maxItems")) {
				return false
			}
		default:
			return false
		}
	}
	switch typ {
	case "object":
		properties, ok := schema["properties"].(map[string]any)
		if !ok || schema["additionalProperties"] != false {
			return false
		}
		for _, value := range properties {
			child, ok := value.(map[string]any)
			if !ok || !supportedToolSchema(child, depth+1) {
				return false
			}
		}
		if value, exists := schema["required"]; exists {
			required, ok := value.([]any)
			if !ok {
				return false
			}
			seen := make(map[string]bool, len(required))
			for _, entry := range required {
				key, ok := entry.(string)
				if !ok || seen[key] || properties[key] == nil {
					return false
				}
				seen[key] = true
			}
		}
	case "array":
		items, ok := schema["items"].(map[string]any)
		return ok && supportedToolSchema(items, depth+1)
	case "integer":
		min, hasMin := schemaNumber(schema["minimum"])
		max, hasMax := schemaNumber(schema["maximum"])
		return !hasMin || !hasMax || min <= max
	case "string", "boolean":
	default:
		return false
	}
	return true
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
