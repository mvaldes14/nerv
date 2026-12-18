package investigation

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"

	"github.com/mvaldes14/nerv/internal/telemetry"
)

const addedToolPrefix = "ext_"

var (
	toolNamePattern      = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
	toolNamespacePattern = regexp.MustCompile(`^[a-z][a-z0-9]{0,23}$`)
	toolRevisionPattern  = regexp.MustCompile(`^[A-Za-z0-9_-]{1,96}$`)
)

// ToolProvider is an approved catalog, not a source of discovery or authorization.
// Revision is a non-secret route/policy revision. Change it whenever the backend
// identity or execution policy changes. The executor must honor cancellation
// and bound its own reads before constructing a ToolResult.
type ToolProvider struct {
	Namespace string
	Revision  string
	Executor  ToolExecutor
}

// ToolRegistry routes a fixed native catalog and optionally cached providers.
// Provider-local names never appear as unqualified aliases in the model catalog.
type ToolRegistry struct {
	definitions    []byte
	entries        map[string]registeredTool
	providerSource func() []*ToolRegistry
}

type toolBinding struct {
	Digest string `json:"digest"`
}

type registeredTool struct {
	executor    ToolExecutor
	localName   string
	binding     toolBinding
	schema      map[string]any
	contract    *providerContract
	native      bool
	outputLimit int
}

func NewToolRegistry(native ToolExecutor, maxOutputBytes int, providers ...ToolProvider) (*ToolRegistry, error) {
	if maxOutputBytes < 256 {
		return nil, fmt.Errorf("tool output limit must be at least 256 bytes")
	}
	r := &ToolRegistry{entries: make(map[string]registeredTool)}
	var catalog []ToolDefinition
	register := func(executor ToolExecutor, namespace, revision string, native bool) error {
		for _, def := range executor.Definitions() {
			local := def.Function.Name
			if !native {
				def.Function.Name = addedToolPrefix + namespace + "_" + local
				// Local validation is authoritative. Do not advertise provider
				// strict mode for schemas not checked against the model API's subset.
				def.Function.Strict = false
			}
			alias := def.Function.Name
			if def.Type != "function" || !toolNamePattern.MatchString(local) || !toolNamePattern.MatchString(alias) || (native && strings.HasPrefix(alias, addedToolPrefix)) {
				return fmt.Errorf("invalid tool name or definition type: %q", alias)
			}
			if _, exists := r.entries[alias]; exists {
				return fmt.Errorf("duplicate tool alias %q", alias)
			}
			encoded, err := json.Marshal(def)
			if err != nil {
				return fmt.Errorf("encode definition for %q: %w", alias, err)
			}
			// Clone maps before validation and publication; caller-owned catalog
			// mutations must not change either the schema or its binding.
			contract := def.providerContract
			def = ToolDefinition{}
			decoder := json.NewDecoder(bytes.NewReader(encoded))
			if !native {
				decoder.UseNumber()
			}
			if err := decoder.Decode(&def); err != nil {
				return fmt.Errorf("decode definition for %q: %w", alias, err)
			}
			if !native {
				if contract == nil {
					contract, _, err = prepareProviderContract(def.Function.Parameters)
					if err != nil {
						return fmt.Errorf("unsupported input schema for %q: %w", alias, err)
					}
				}
				def.Function.Parameters, err = decodeProviderSchema(contract.projection)
				if err != nil {
					return fmt.Errorf("decode prepared definition for %q: %w", alias, err)
				}
				encoded, err = json.Marshal(def)
				if err != nil {
					return fmt.Errorf("encode normalized definition for %q: %w", alias, err)
				}
			}
			// The projection preserves all source constraints on permitted
			// arguments. Keep its original binding format so unchanged tools
			// from older checkpoints can still dispatch after an upgrade.
			identity := fmt.Sprintf("%s\x00%s\x00%s\x00%s", namespace, revision, local, encoded)
			r.entries[alias] = registeredTool{executor: executor, localName: local, binding: toolBinding{Digest: fmt.Sprintf("%x", sha256.Sum256([]byte(identity)))}, schema: def.Function.Parameters, contract: contract, native: native, outputLimit: maxOutputBytes}
			catalog = append(catalog, def)
		}
		return nil
	}
	if native != nil {
		if err := register(native, "kubernetes", "native-v1", true); err != nil {
			return nil, err
		}
	}
	namespaces := make(map[string]bool, len(providers))
	for _, provider := range providers {
		if provider.Executor == nil || !toolNamespacePattern.MatchString(provider.Namespace) || !toolRevisionPattern.MatchString(provider.Revision) || namespaces[provider.Namespace] {
			return nil, fmt.Errorf("invalid or duplicate tool provider namespace %q, or missing executor/revision", provider.Namespace)
		}
		namespaces[provider.Namespace] = true
		if err := register(provider.Executor, provider.Namespace, provider.Revision, false); err != nil {
			return nil, err
		}
	}
	definitions, err := json.Marshal(catalog)
	if err != nil {
		return nil, fmt.Errorf("encode tool catalog: %w", err)
	}
	r.definitions = definitions
	return r, nil
}

// WithProviderSource adds immutable provider-only registries from a local cache.
// The source must be non-blocking and must not return duplicate aliases.
func (r *ToolRegistry) WithProviderSource(source func() []*ToolRegistry) *ToolRegistry {
	copy := *r
	copy.providerSource = source
	return &copy
}

func (r *ToolRegistry) snapshot() *ToolRegistry {
	if r.providerSource == nil {
		return r
	}
	providers := r.providerSource()
	if len(providers) == 0 {
		return r
	}
	merged := &ToolRegistry{entries: make(map[string]registeredTool)}
	for k, entry := range r.entries {
		merged.entries[k] = entry
	}
	defs := r.definitionsCopy()
	for _, provider := range providers {
		for _, def := range provider.definitionsCopy() {
			alias := def.Function.Name
			entry, exists := provider.entries[alias]
			if !exists || entry.native {
				continue
			}
			if _, duplicate := merged.entries[alias]; !duplicate {
				merged.entries[alias] = entry
				defs = append(defs, def)
			}
		}
	}
	merged.definitions, _ = json.Marshal(defs) // Copied from validated catalogs.
	return merged
}

func (r *ToolRegistry) Definitions() []ToolDefinition {
	return r.snapshot().definitionsCopy()
}

func (r *ToolRegistry) definitionsCopy() []ToolDefinition {
	var definitions []ToolDefinition
	_ = json.Unmarshal(r.definitions, &definitions) // Built by NewToolRegistry.
	return definitions
}

func (r *ToolRegistry) bindings() map[string]toolBinding {
	bindings := make(map[string]toolBinding, len(r.entries))
	for name, entry := range r.entries {
		bindings[name] = entry.binding
	}
	return bindings
}

func (r *ToolRegistry) Execute(ctx context.Context, call ToolCall) ToolResult {
	snapshot := r.snapshot()
	return snapshot.executeBound(ctx, call, snapshot.entries[call.Function.Name].binding, false)
}

func (r *ToolRegistry) executeBound(ctx context.Context, call ToolCall, binding toolBinding, legacy bool) ToolResult {
	// Only a pending added-provider call needs the current catalog.
	if !legacy && strings.HasPrefix(call.Function.Name, addedToolPrefix) {
		r = r.snapshot()
	}
	entry, ok := r.entries[call.Function.Name]
	if !ok || (legacy && !entry.native) || (!legacy && (binding.Digest == "" || entry.binding != binding)) {
		return failedProviderTool(call, EvidenceUnavailable, "dispatch", "tool_binding_unavailable")
	}
	if entry.native {
		result := entry.executor.Execute(ctx, call)
		if (result.CallID != "" && result.CallID != call.ID) || (result.Name != "" && result.Name != call.Function.Name) {
			return failedProviderTool(call, EvidenceExecutionError, "normalize", "tool_identity_mismatch")
		}
		return result // Keep native telemetry, output, and typed argument semantics.
	}
	return r.executeAdded(ctx, call, entry)
}

func (r *ToolRegistry) executeAdded(ctx context.Context, call ToolCall, entry registeredTool) (result ToolResult) {
	// The ID comes from the model; don't record it in added-provider telemetry.
	ctx, span := telemetry.StartTool(ctx, call.Function.Name, "function", "")
	defer func() {
		if result.Error == "" {
			span.End(nil, "")
			return
		}
		span.ToolFailure(string(result.Outcome), result.FailureStage, result.ErrorClass, 0)
		span.End(errors.New(result.Error), result.ErrorClass)
	}()
	if outcome := toolContextFailure(ctx); outcome != "" {
		return failedProviderTool(call, outcome, "execute", "tool_context_done")
	}
	args, ok := providerArguments(call.Function.Arguments, entry.schema, entry.contract)
	if !ok || call.Type != "function" || call.ID == "" {
		return failedProviderTool(call, EvidenceInvalidArguments, "validate", "tool_arguments_invalid")
	}
	local := call
	local.Function.Name = entry.localName
	local.Function.Arguments = args
	reply := entry.executor.Execute(ctx, local)
	if outcome := toolContextFailure(ctx); outcome != "" {
		return failedProviderTool(call, outcome, "execute", "tool_context_done")
	}
	if reply.CallID != call.ID || reply.Name != entry.localName {
		return failedProviderTool(call, EvidenceExecutionError, "normalize", "tool_identity_mismatch")
	}
	if reply.Error != "" || (reply.Outcome != "" && reply.Outcome != EvidenceSuccess) {
		outcome := reply.Outcome
		switch outcome {
		case EvidenceUnavailable, EvidenceForbidden, EvidenceInvalidArguments, EvidenceTimeout:
		default:
			outcome = EvidenceExecutionError
		}
		return failedProviderTool(call, outcome, "execute", "tool_provider_failure")
	}
	if len(reply.Content) > entry.outputLimit {
		return failedProviderTool(call, EvidenceUnavailable, "normalize", "tool_output_limit")
	}
	var compact bytes.Buffer
	trimmed := strings.TrimSpace(reply.Content)
	if (!strings.HasPrefix(trimmed, "{") && !strings.HasPrefix(trimmed, "[")) || hasCorruptedText(trimmed) || json.Compact(&compact, []byte(trimmed)) != nil {
		return failedProviderTool(call, EvidenceExecutionError, "normalize", "tool_output_invalid")
	}
	// Put provider data in an opaque string. Its status fields are not NERV
	// outcomes, and its resource identities do not prove Kubernetes state.
	content, _ := json.Marshal(map[string]any{"ok": true, "result": map[string]string{"observation": compact.String()}})
	if len(content) > entry.outputLimit {
		return failedProviderTool(call, EvidenceUnavailable, "normalize", "tool_output_limit")
	}
	return ToolResult{CallID: call.ID, Name: call.Function.Name, Content: string(content), Outcome: EvidenceSuccess}
}

func toolContextFailure(ctx context.Context) EvidenceOutcome {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return EvidenceTimeout
	}
	if ctx.Err() != nil {
		return EvidenceUnavailable
	}
	return ""
}

func failedProviderTool(call ToolCall, outcome EvidenceOutcome, stage, class string) ToolResult {
	content, _ := json.Marshal(map[string]any{"ok": false, "error_class": class})
	return ToolResult{CallID: call.ID, Name: call.Function.Name, Content: string(content), Error: string(outcome), Outcome: outcome, FailureStage: stage, ErrorClass: class}
}

// Validate both against NERV's closed argument policy and against the compiled
// upstream contract. Canonical re-encoding forwards the exact validated values.
func providerArguments(raw string, schema map[string]any, contract *providerContract) (string, bool) {
	if raw == "" || len(raw) > maxPersistedToolArguments {
		return "", false
	}
	d := json.NewDecoder(strings.NewReader(raw))
	d.UseNumber()
	var args map[string]any
	var trailing any
	if d.Decode(&args) != nil || args == nil || d.Decode(&trailing) != io.EOF || !boundedSchemaJSON(args, 0) {
		return "", false
	}
	if !matchesToolArguments(args, schema, true) || contract == nil || contract.original.Validate(args) != nil {
		return "", false
	}
	canonical, err := json.Marshal(args)
	return string(canonical), err == nil && len(canonical) <= maxPersistedToolArguments
}
