package api

import (
	"bytes"
	"encoding/json"
	"net/url"
	"regexp"
	"slices"
	"strings"
)

const exportRedacted = "[REDACTED]"

// Export content can have originated in logs, alerts, tool output or user input.
// Drop sensitive structured fields and scrub recognizable credentials in text as
// well as exact values from the service's private configuration.
type exportRedactor struct{ private *strings.Replacer }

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
	for _, value := range slices.Compact(variants) {
		replacements = append(replacements, value, exportRedacted)
	}
	return exportRedactor{private: strings.NewReplacer(replacements...)}
}

const sensitiveKey = `(?:authorization|authentication|proxy[-_ ]?authorization|(?:set[-_ ]?)?cookie|(?:[a-z0-9]+[-_.])*(?:password|passwd|pwd|secrets?|token|credentials?|api[-_ ]?key|access[-_ ]?key(?:[-_ ]?id)?|private[-_ ]?key|client[-_ ]?secret|connection[-_ ]?string|database[-_ ]?url|headers|config(?:uration)?|env|environment))`

var (
	exportSensitiveKey   = regexp.MustCompile(`(?i)^` + sensitiveKey + `$`)
	exportAssignment     = regexp.MustCompile(`(?im)(?:^|[\t {,;?&(\[\x60])['"]?` + sensitiveKey + `['"]?[\t ]*[:=][\t ]*[^\r\n]*(?:\r?\n(?:[ \t]+[^\r\n]*))*`)
	exportConfigDocument = regexp.MustCompile(`(?im)(?:^|[,{])[\t ]*['"]?kind['"]?[\t ]*:[\t ]*['"]?(?:secret|configmap)\b`)
	exportPEM            = regexp.MustCompile(`(?s)-----BEGIN [^\r\n-]*PRIVATE KEY-----.*?(?:-----END [^\r\n-]*PRIVATE KEY-----|$)`)
	exportCredential     = regexp.MustCompile(`(?i)\b(?:bearer|basic)\s+[a-z0-9._~+/-]+=*|\b(?:sk-[a-z0-9_-]{12,}|gh[pousr]_[a-z0-9_]{12,}|github_pat_[a-z0-9_]{12,}|AKIA[A-Z0-9]{16}|eyJ[a-z0-9_-]+\.[a-z0-9_-]+\.[a-z0-9_-]+)\b`)
	exportURL            = regexp.MustCompile(`(?i)\b[a-z][a-z0-9+.-]*://[^\s<>"'\x60]+`)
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
	}
	return value
}
