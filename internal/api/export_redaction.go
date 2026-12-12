package api

import (
	"bytes"
	"encoding/json"
	"io"
	"net/url"
	"regexp"
	"slices"
	"strings"

	"go.yaml.in/yaml/v3"
)

const exportRedacted = "[REDACTED]"

// Export content can have originated in logs, alerts, tool output or user input.
// Drop sensitive structured fields and scrub recognizable credentials in text as
// well as exact values from the service's private configuration.
type exportRedactor struct {
	private     *strings.Replacer
	exactValues map[string]struct{}
}

func newExportRedactor(values []string) exportRedactor {
	var variants []string
	for _, value := range values {
		if value = strings.TrimSpace(value); value != "" {
			if parsed, err := url.Parse(value); err == nil && parsed.Scheme != "" && parsed.User != nil {
				if password, ok := parsed.User.Password(); ok && password != "" {
					variants = append(variants, password, url.QueryEscape(password), url.PathEscape(password))
				}
			}
			encoded, _ := json.Marshal(value)
			variants = append(variants, value, string(encoded[1:len(encoded)-1]), url.QueryEscape(value), url.PathEscape(value))
		}
	}
	// A shorter secret may be a substring of another. Match the longest first.
	slices.SortFunc(variants, func(a, b string) int {
		if len(a) != len(b) {
			return len(b) - len(a)
		}
		return strings.Compare(a, b)
	})
	var replacements []string
	exactValues := make(map[string]struct{}, len(variants))
	for _, value := range slices.Compact(variants) {
		replacements = append(replacements, value, exportRedacted)
		exactValues[value] = struct{}{}
	}
	return exportRedactor{private: strings.NewReplacer(replacements...), exactValues: exactValues}
}

const sensitiveKey = `(?:authorization|authentication|proxy[-_ ]?authorization|(?:set[-_ ]?)?cookie|(?:[a-z0-9]+[-_.])*(?:password|passwd|pwd|secrets?|token|credentials?|api[-_ ]?key|access[-_ ]?key(?:[-_ ]?id)?|private[-_ ]?key|client[-_ ]?secret|connection[-_ ]?string|database[-_ ]?url|headers|config(?:uration)?|env|environment))`

var (
	exportSensitiveKey   = regexp.MustCompile(`(?i)^` + sensitiveKey + `$`)
	exportAssignment     = regexp.MustCompile(`(?im)(?:^|[\t {,;?&(\[\x60])['"]?` + sensitiveKey + `['"]?[\t ]*[:=][\t ]*[^\r\n]*(?:\r?\n(?:[ \t]+[^\r\n]*))*`)
	exportConfigDocument = regexp.MustCompile(`(?im)(?:^|[,{])[\t ]*['"]?kind['"]?[\t ]*:[\t ]*['"]?(?:secret|configmap)\b`)
	exportPEM            = regexp.MustCompile(`(?s)-----BEGIN [^\r\n-]*PRIVATE KEY-----.*?(?:-----END [^\r\n-]*PRIVATE KEY-----|$)`)
	exportCredential     = regexp.MustCompile(`(?i)\b(?:bearer|basic)\s+[a-z0-9._~+/-]+=*|\b(?:sk-[a-z0-9_-]{12,}|gh[pousr]_[a-z0-9_]{12,}|github_pat_[a-z0-9_]{12,}|AKIA[A-Z0-9]{16}|eyJ[a-z0-9_-]+\.[a-z0-9_-]+\.[a-z0-9_-]+)\b`)
	exportURL            = regexp.MustCompile(`(?i)\b[a-z][a-z0-9+.-]*://[^\s<>"'\x60]+`)
	exportYAMLName       = regexp.MustCompile(`(?im)(?:^|[\s{,])['"]?name['"]?[\t ]*:`)
	exportYAMLFence      = regexp.MustCompile(`(?mi)^[\t ]*(\x60{3,}|~{3,})(?:ya?ml)?[\t ]*\r?$`)
)

func (r exportRedactor) text(value string) string {
	if value == "" {
		return value
	}
	if cleaned, ok := r.structured([]byte(value)); ok {
		return string(cleaned)
	}
	return r.plain(value)
}

func (r exportRedactor) plain(value string) string {
	if exportConfigDocument.MatchString(value) {
		return exportRedacted
	}
	value = scrubExportYAML(value)
	value = exportPEM.ReplaceAllString(value, exportRedacted)
	value = exportURL.ReplaceAllStringFunc(value, func(raw string) string {
		if r.private.Replace(raw) != raw {
			return exportRedacted
		}
		parsed, err := url.Parse(raw)
		if err != nil {
			return exportRedacted
		}
		if parsed.User == nil && parsed.RawQuery == "" && parsed.Fragment == "" {
			return raw
		}
		parsed.User, parsed.RawQuery, parsed.ForceQuery, parsed.Fragment, parsed.RawFragment = nil, "", false, "", ""
		return parsed.String() + " " + exportRedacted
	})
	value = exportAssignment.ReplaceAllString(value, " "+exportRedacted)
	value = exportCredential.ReplaceAllString(value, exportRedacted)
	return r.private.Replace(value)
}

// Re-encode structured output from its parsed values rather than reusing the
// input bytes. Shadowed duplicate keys must not bypass scrubbing. Other content
// falls back to plain-text scrubbing.
func (r exportRedactor) structured(raw []byte) ([]byte, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || (trimmed[0] != '{' && trimmed[0] != '[') || !json.Valid(trimmed) {
		return nil, false
	}
	decoder := json.NewDecoder(bytes.NewReader(trimmed))
	decoder.UseNumber()
	var decoded any
	if decoder.Decode(&decoded) != nil {
		return []byte(`"[REDACTED]"`), true
	}
	clean := r.walk(decoded)
	result, _ := json.Marshal(clean)
	return result, true
}

func (r exportRedactor) walk(value any) any {
	switch item := value.(type) {
	case map[string]any:
		kind, _ := item["kind"].(string)
		name, _ := item["name"].(string)
		_, hasValue := item["value"]
		if strings.EqualFold(kind, "Secret") || strings.EqualFold(kind, "ConfigMap") ||
			(hasValue && exportSensitiveKey.MatchString(name)) {
			return exportRedacted
		}
		for key, child := range item {
			if exportSensitiveKey.MatchString(key) || r.plain(key) != key {
				delete(item, key)
				continue
			}
			item[key] = r.walk(child)
		}
	case []any:
		for i, child := range item {
			item[i] = r.walk(child)
		}
	case string:
		return r.text(item)
	case json.Number:
		if _, match := r.exactValues[item.String()]; match {
			return exportRedacted
		}
	}
	return value
}

// YAML (including fenced snippets in notes) can pair a sensitive environment
// variable name with a generic `value` key. Scrub that value before the generic
// line redactor, preserving other YAML fields and non-sensitive declarations.
func scrubExportYAML(value string) string {
	if !exportYAMLName.MatchString(value) {
		return value
	}
	if cleaned, changed := scrubExportYAMLDocument(value); changed {
		return cleaned
	}
	var b strings.Builder
	start := 0
	var openFence string
	contentStart := 0
	for _, m := range exportYAMLFence.FindAllStringSubmatchIndex(value, -1) {
		fence := value[m[2]:m[3]]
		if openFence == "" {
			openFence, contentStart = fence, m[1]
			continue
		}
		if fence[0] != openFence[0] || len(fence) < len(openFence) || strings.TrimSpace(value[m[3]:m[1]]) != "" {
			continue
		}
		if cleaned, changed := scrubExportYAMLDocument(value[contentStart:m[0]]); changed {
			b.WriteString(value[start:contentStart])
			b.WriteByte('\n')
			b.WriteString(cleaned)
			start = m[0]
		}
		openFence = ""
	}
	// Evidence can end mid-fence when it is truncated.
	if openFence != "" {
		if cleaned, changed := scrubExportYAMLDocument(value[contentStart:]); changed {
			b.WriteString(value[start:contentStart])
			b.WriteByte('\n')
			b.WriteString(cleaned)
			return b.String()
		}
	}
	b.WriteString(value[start:])
	return b.String()
}

func scrubExportYAMLDocument(value string) (string, bool) {
	decoder := yaml.NewDecoder(strings.NewReader(value))
	var documents []*yaml.Node
	changed := false
	for {
		doc := new(yaml.Node)
		err := decoder.Decode(doc)
		if err == io.EOF {
			break
		}
		if err != nil {
			return exportRedacted + "\n", changed
		}
		dirty, indirect := scrubExportYAMLNode(doc)
		if indirect {
			// An alias may refer to a credential defined elsewhere in the document.
			return exportRedacted + "\n", true
		}
		changed = changed || dirty
		documents = append(documents, doc)
	}
	if !changed {
		return value, false
	}
	var b strings.Builder
	encoder := yaml.NewEncoder(&b)
	encoder.SetIndent(2)
	for _, doc := range documents {
		if err := encoder.Encode(doc); err != nil {
			return exportRedacted + "\n", true
		}
	}
	if err := encoder.Close(); err != nil {
		return exportRedacted + "\n", true
	}
	return b.String(), true
}

func scrubExportYAMLNode(node *yaml.Node) (changed, indirect bool) {
	if node.Kind == yaml.MappingNode {
		for i := 0; i < len(node.Content); i += 2 {
			key, name := node.Content[i], node.Content[i+1]
			if key.Value != "name" {
				continue
			}
			if name.Kind == yaml.AliasNode {
				name = name.Alias
			}
			if name == nil || !exportSensitiveKey.MatchString(name.Value) {
				continue
			}
			for j := 0; j < len(node.Content); j += 2 {
				switch node.Content[j].Value {
				case "value", "valueFrom":
					if node.Content[j+1].Kind == yaml.AliasNode {
						return true, true
					}
					node.Content[j+1] = &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: exportRedacted, Style: yaml.DoubleQuotedStyle}
					changed = true
				}
			}
			break
		}
	}
	for _, child := range node.Content {
		dirty, alias := scrubExportYAMLNode(child)
		if alias {
			return true, true
		}
		changed = changed || dirty
	}
	return changed, false
}
