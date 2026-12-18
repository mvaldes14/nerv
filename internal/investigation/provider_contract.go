package investigation

import (
	"bytes"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/santhosh-tekuri/jsonschema/v6"
)

// providerContract is process-local. Only the model projection and binding
// digest are checkpointed; the live contract is resolved at dispatch.
type providerContract struct {
	original   *jsonschema.Schema
	projection []byte
}

// ProviderSchemaError carries only NERV-owned diagnostic labels. Never log
// the backend's schema, property names, defaults, or compiler error text.
type ProviderSchemaError struct {
	Reason  string
	Keyword string
}

func (e *ProviderSchemaError) Error() string {
	if e.Keyword != "" {
		return e.Reason + ": " + e.Keyword
	}
	return e.Reason
}

// NewProviderToolDefinition prepares an immutable execution contract and a
// separate, closed model schema. The name and description belong to the
// catalog; neither participates in JSON Schema compilation.
func NewProviderToolDefinition(name, description string, source map[string]any) (ToolDefinition, error) {
	contract, projection, err := prepareProviderContract(source)
	if err != nil {
		return ToolDefinition{}, err
	}
	return ToolDefinition{Type: "function", Function: ToolFunction{Name: name, Description: description, Parameters: projection}, providerContract: contract}, nil
}

type offlineSchemaLoader struct{}

func (offlineSchemaLoader) Load(string) (any, error) {
	return nil, errors.New("external schema resolution disabled")
}

func prepareProviderContract(source map[string]any) (*providerContract, map[string]any, error) {
	if !boundedSchemaJSON(source, 0) {
		return nil, nil, &ProviderSchemaError{Reason: "schema_complexity_limit"}
	}
	// Own the source document before compiling; caller-owned maps and
	// slices must not alter the contract after registration.
	encodedSource, err := json.Marshal(source)
	if err != nil {
		return nil, nil, &ProviderSchemaError{Reason: "invalid_json_schema"}
	}
	source, err = decodeProviderSchema(encodedSource)
	if err != nil || !boundedSchemaJSON(source, 0) {
		return nil, nil, &ProviderSchemaError{Reason: "invalid_json_schema"}
	}
	projected, err := projectProviderSchema(source, 0)
	if err != nil {
		return nil, nil, err
	}
	projected, ok := NormalizeProviderSchema(projected)
	if !ok {
		return nil, nil, &ProviderSchemaError{Reason: "unsupported_schema_shape"}
	}
	const sourceURL = "urn:nerv:mcp-input"
	compiler := jsonschema.NewCompiler()
	compiler.DefaultDraft(jsonschema.Draft2020)
	compiler.UseLoader(offlineSchemaLoader{})
	if err := compiler.AddResource(sourceURL, source); err != nil {
		return nil, nil, &ProviderSchemaError{Reason: "invalid_json_schema"}
	}
	compiled, err := compiler.Compile(sourceURL)
	if err != nil {
		return nil, nil, &ProviderSchemaError{Reason: "invalid_json_schema"}
	}
	encoded, err := json.Marshal(projected)
	if err != nil {
		return nil, nil, &ProviderSchemaError{Reason: "invalid_json_schema"}
	}
	return &providerContract{original: compiled, projection: encoded}, projected, nil
}

// Bound the whole document, even annotations not visited as schemas. Also
// guard the standard validator's exact numeric arithmetic against tiny JSON
// values encoded with huge exponents. Transport caps total input bytes.
func boundedSchemaJSON(value any, depth int) bool {
	if depth > 32 {
		return false
	}
	switch node := value.(type) {
	case map[string]any:
		for _, child := range node {
			if !boundedSchemaJSON(child, depth+1) {
				return false
			}
		}
	case []any:
		for _, child := range node {
			if !boundedSchemaJSON(child, depth+1) {
				return false
			}
		}
	case json.Number:
		raw := node.String()
		if exponent := strings.IndexAny(raw, "eE"); exponent >= 0 {
			n, err := strconv.Atoi(raw[exponent+1:])
			return err == nil && n >= -1024 && n <= 1024
		}
	}
	return true
}

// Projection is intentionally lossless for validation constraints. It lowers
// equivalent schema spellings, omits annotations not needed for invocation,
// and lets NormalizeProviderSchema apply NERV's stricter object policy. Never
// drop an unknown constraint to get a tool past the model API.
func projectProviderSchema(source map[string]any, depth int) (map[string]any, error) {
	if depth > 8 {
		return nil, &ProviderSchemaError{Reason: "schema_complexity_limit"}
	}
	projected := make(map[string]any, len(source))
	for _, key := range slices.Sorted(maps.Keys(source)) {
		value := source[key]
		switch key {
		case "$schema":
			if depth != 0 || (value != "https://json-schema.org/draft/2020-12/schema" && value != "https://json-schema.org/draft/2020-12/schema#") {
				return nil, &ProviderSchemaError{Reason: "unsupported_schema_dialect", Keyword: key}
			}
		case "title", "$comment", "examples", "deprecated", "readOnly", "writeOnly":
			// Standard annotations; the original is still metaschema-checked.
		case "anyOf", "oneOf":
			_, hasType := source["type"]
			_, alreadyProjected := projected["type"]
			types := primitiveUnion(value)
			if hasType || alreadyProjected || types == nil {
				return nil, &ProviderSchemaError{Reason: "unsupported_schema_union", Keyword: key}
			}
			projected["type"] = types
		case "properties":
			children, ok := value.(map[string]any)
			if !ok {
				return nil, &ProviderSchemaError{Reason: "unsupported_schema_shape", Keyword: key}
			}
			properties := make(map[string]any, len(children))
			for _, name := range slices.Sorted(maps.Keys(children)) {
				if name == "searchContext" {
					// This previously omitted telemetry field must never be
					// forwarded, and may not be required by the source.
					continue
				}
				child, ok := children[name].(map[string]any)
				if !ok {
					return nil, &ProviderSchemaError{Reason: "unsupported_schema_shape", Keyword: key}
				}
				var err error
				properties[name], err = projectProviderSchema(child, depth+1)
				if err != nil {
					return nil, err
				}
			}
			projected[key] = properties
		case "items":
			child, ok := value.(map[string]any)
			if !ok {
				return nil, &ProviderSchemaError{Reason: "unsupported_schema_shape", Keyword: key}
			}
			var err error
			projected[key], err = projectProviderSchema(child, depth+1)
			if err != nil {
				return nil, err
			}
		case "type", "description", "default", "enum", "required", "additionalProperties", "minLength", "maxLength", "minItems", "maxItems", "minimum", "maximum":
			projected[key] = value
		case "$ref", "$dynamicRef", "$defs", "definitions", "$id", "$anchor", "$dynamicAnchor":
			return nil, &ProviderSchemaError{Reason: "unsupported_schema_reference", Keyword: key}
		case "format", "pattern", "allOf", "not", "if", "then", "else", "const", "patternProperties", "dependentSchemas", "dependentRequired", "minProperties", "maxProperties", "propertyNames", "unevaluatedProperties", "prefixItems", "contains", "minContains", "maxContains", "uniqueItems", "unevaluatedItems", "multipleOf", "exclusiveMinimum", "exclusiveMaximum":
			return nil, &ProviderSchemaError{Reason: "unsupported_schema_keyword", Keyword: key}
		default:
			return nil, &ProviderSchemaError{Reason: "unknown_schema_keyword"}
		}
	}
	return projected, nil
}

func primitiveUnion(value any) []any {
	branches, ok := value.([]any)
	if !ok || len(branches) < 2 || len(branches) > 6 {
		return nil
	}
	types := make([]any, 0, len(branches))
	for _, branch := range branches {
		node, ok := branch.(map[string]any)
		if !ok || len(node) != 1 {
			return nil
		}
		kind, ok := node["type"].(string)
		if !ok || kind == "object" || kind == "array" {
			return nil
		}
		types = append(types, kind)
	}
	// Disjoint types are required even for anyOf so both forms share the
	// same rules; this also excludes numeric-bound bypass via number.
	if providerSchemaTypes(types) == nil {
		return nil
	}
	return types
}

func decodeProviderSchema(raw []byte) (map[string]any, error) {
	var schema map[string]any
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	err := decoder.Decode(&schema)
	return schema, err
}
