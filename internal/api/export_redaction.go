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
	exportSensitiveKey      = regexp.MustCompile(`(?i)^` + sensitiveKey + `$`)
	exportAssignment        = regexp.MustCompile(`(?im)(?:^|[\t {,;?&(\[\x60])['"]?` + sensitiveKey + `['"]?[\t ]*[:=][\t ]*[^\r\n]*(?:\r?\n(?:[ \t]+[^\r\n]*))*`)
	exportConfigDocument    = regexp.MustCompile(`(?im)(?:^|[,{])[\t ]*['"]?kind['"]?[\t ]*:[\t ]*['"]?(?:secret|configmap)\b`)
	exportPEM               = regexp.MustCompile(`(?s)-----BEGIN [^\r\n-]*PRIVATE KEY-----.*?(?:-----END [^\r\n-]*PRIVATE KEY-----|$)`)
	exportCredential        = regexp.MustCompile(`(?i)\b(?:bearer|basic)\s+[a-z0-9._~+/-]+=*|\b(?:sk-[a-z0-9_-]{12,}|gh[pousr]_[a-z0-9_]{12,}|github_pat_[a-z0-9_]{12,}|AKIA[A-Z0-9]{16}|eyJ[a-z0-9_-]+\.[a-z0-9_-]+\.[a-z0-9_-]+)\b`)
	exportURL               = regexp.MustCompile(`(?i)\b[a-z][a-z0-9+.-]*://[^\s<>"'\x60]+`)
	exportYAMLName          = regexp.MustCompile(`(?im)(?:^|[\s{,])['"]?name['"]?[\t ]*:`)
	exportYAMLFence         = regexp.MustCompile(`(?mi)^[\t ]*(\x60{3,}|~{3,})(?:ya?ml)?[\t ]*\r?$`)
	exportYAMLSensitiveName = regexp.MustCompile(`(?i)(?:^|[\s{,])['"]?name['"]?[\t ]*:[\t ]*(?:[&!][^\s]+[\t ]+)*['"]?` + sensitiveKey + `(?:[\t \r,#}'"\]]|$)`)
	exportYAMLField         = regexp.MustCompile(`(?i)^[\t ]*(?:-[\t ]+)?(['"]?[a-z0-9_-]+['"]?)[\t ]*:`)
	exportYAMLValueField    = regexp.MustCompile(`(?i)^[\t ]*(?:-[\t ]+)?(['"]?value(?:From)?['"]?)(?:[\t ]*[:=]|[\t ]+|$)`)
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
	var b strings.Builder
	write := func(fragment string, fenced bool) {
		b.WriteString(scrubExportYAMLDocument(fragment, fenced))
	}
	start := 0
	var openFence string
	for _, m := range exportYAMLFence.FindAllStringSubmatchIndex(value, -1) {
		fence := value[m[2]:m[3]]
		if openFence == "" {
			write(value[start:m[0]], false)
			start = m[1]
			if start < len(value) && value[start] == '\n' {
				start++
			}
			b.WriteString(value[m[0]:start])
			openFence = fence
			continue
		}
		if fence[0] != openFence[0] || len(fence) < len(openFence) || strings.TrimSpace(value[m[3]:m[1]]) != "" {
			continue
		}
		write(value[start:m[0]], true)
		b.WriteString(value[m[0]:m[1]])
		start, openFence = m[1], ""
	}
	// Evidence can end mid-fence when it is truncated.
	write(value[start:], openFence != "")
	return b.String()
}

func scrubExportYAMLDocument(value string, fenced bool) string {
	if !exportYAMLName.MatchString(value) {
		return value
	}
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
			if changed || (fenced && exportYAMLSensitiveName.MatchString(value)) {
				return exportRedacted + "\n"
			}
			// A snippet in prose or truncated evidence may never reach the AST.
			// Redact suspect declarations without discarding the surrounding text.
			return scrubExportYAMLText(value)
		}
		dirty, indirect := scrubExportYAMLNode(doc)
		if indirect {
			// An alias may refer to a credential defined elsewhere in the document.
			return exportRedacted + "\n"
		}
		changed = changed || dirty
		documents = append(documents, doc)
	}
	if !changed {
		return scrubExportYAMLText(value)
	}
	var b strings.Builder
	encoder := yaml.NewEncoder(&b)
	encoder.SetIndent(2)
	for _, doc := range documents {
		if err := encoder.Encode(doc); err != nil {
			return exportRedacted + "\n"
		}
	}
	if err := encoder.Close(); err != nil {
		return exportRedacted + "\n"
	}
	return b.String()
}

// The fallback works on line boundaries rather than attempting to repair YAML.
// Value fields at the same indentation belong to the sensitive name until the
// next list entry, dedent, or prose boundary. Indented continuations are scrubbed
// with the value so a truncated quoted or block scalar cannot leak its tail.
func scrubExportYAMLText(value string) string {
	lines := strings.Split(value, "\n")
	remove := make([]bool, len(lines))
	changed := false
	for i, line := range lines {
		if !exportYAMLSensitiveName.MatchString(line) {
			continue
		}
		name := exportYAMLField.FindStringSubmatchIndex(line)
		if name == nil || !strings.EqualFold(strings.Trim(line[name[2]:name[3]], `"'`), "name") {
			// A malformed flow mapping can contain both name and value on one line.
			remove[i], changed = true, true
			for j := i + 1; j < len(lines) && yamlLineIndent(lines[j]) > yamlLineIndent(line); j++ {
				remove[j] = true
			}
			continue
		}
		if strings.Contains(line[name[1]:], ",") {
			// Also cover inline value fields on a truncated flow-style name line.
			remove[i], changed = true, true
		}
		column := name[2]
		nameStartsEntry := strings.HasPrefix(strings.TrimSpace(line), "-")
		for _, direction := range []int{-1, 1} {
			if direction == -1 && nameStartsEntry {
				continue // This name starts its list entry.
			}
			for j := i + direction; j >= 0 && j < len(lines); j += direction {
				other := lines[j]
				field := exportYAMLValueField.FindStringSubmatchIndex(other)
				listEntry := strings.HasPrefix(strings.TrimSpace(other), "-")
				if direction == -1 && strings.HasPrefix(strings.TrimSpace(other), "- {") && yamlLineIndent(other) < column {
					// The preceding line opened a flow mapping and may contain its value.
					remove[j], changed = true, true
					break
				}
				if field != nil && !(direction == 1 && listEntry) &&
					(field[2] == column || (direction == 1 && nameStartsEntry && field[2] >= yamlLineIndent(line))) {
					if strings.HasPrefix(strings.TrimSpace(other[field[1]:]), "*") {
						// A malformed document may define the sensitive value at the anchor.
						return exportRedacted + "\n"
					}
					remove[j], changed = true, true
					for k := j + 1; k < len(lines); k++ {
						if strings.TrimSpace(lines[k]) == "" {
							continue
						}
						if yamlLineIndent(lines[k]) <= field[2] {
							break
						}
						remove[k] = true
					}
					if listEntry {
						break
					}
					continue
				}
				if strings.TrimSpace(other) == "" || yamlLineIndent(other) > column {
					continue
				}
				break
			}
		}
	}
	if !changed {
		return value
	}
	for i, marked := range remove {
		if marked {
			lines[i] = exportRedacted
		}
	}
	return strings.Join(lines, "\n")
}

func yamlLineIndent(line string) int {
	return len(line) - len(strings.TrimLeft(line, " \t"))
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
					// A structured valueFrom may contain private references. Only mark
					// the document changed once this field has been replaced.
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
