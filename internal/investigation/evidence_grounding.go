package investigation

import (
	"encoding/json"
	"math"
	"regexp"
	"strconv"
	"strings"
)

var (
	answerNumberPattern = regexp.MustCompile(`\b\d+(?:\.\d+)?\b`)
	answerDatePattern   = regexp.MustCompile(`(?i)\b(?:\d{4}-\d{2}-\d{2}(?:[T ][0-9:.+\-Z]+)?|(?:jan(?:uary)?|feb(?:ruary)?|mar(?:ch)?|apr(?:il)?|may|jun(?:e)?|jul(?:y)?|aug(?:ust)?|sep(?:tember)?|oct(?:ober)?|nov(?:ember)?|dec(?:ember)?)\s+\d{1,2}(?:st|nd|rd|th)?(?:,?\s+\d{4})?)\b`)
	answerWordNumbers   = map[string]float64{"zero": 0, "one": 1, "two": 2, "three": 3, "four": 4, "five": 5, "six": 6, "seven": 7, "eight": 8, "nine": 9, "ten": 10}
)

type observedFact struct {
	path     string
	value    any
	identity string
}

type numericMention struct {
	value      float64
	unit       string
	start, end int
}

func evidenceContainsAnswerFact(item Evidence, answer string) bool {
	outcome := item.Outcome
	if outcome == "" {
		outcome = inferToolOutcome(ToolResult{Content: item.Summary})
	}
	if !strings.HasPrefix(item.Source, "tool.") || !usableAgentEvidence(outcome, item.Summary) {
		return false
	}
	var envelope map[string]any
	decoder := json.NewDecoder(strings.NewReader(item.Summary))
	decoder.UseNumber()
	if decoder.Decode(&envelope) != nil {
		return false
	}
	result, exists := envelope["result"]
	if !exists {
		result = envelope
	}
	if result == nil {
		return false
	}
	if rows, ok := result.([]any); ok && len(rows) == 0 {
		return strings.Contains(answer, "no ") && (strings.Contains(answer, "row") || strings.Contains(answer, "record") || strings.Contains(answer, "match"))
	}
	var count struct {
		MatchedCount  *int  `json:"matched_count"`
		CountComplete *bool `json:"count_complete"`
	}
	if encoded, err := json.Marshal(result); err == nil && json.Unmarshal(encoded, &count) == nil &&
		count.MatchedCount != nil && *count.MatchedCount == 0 && count.CountComplete != nil && *count.CountComplete {
		if strings.Contains(answer, "no ") && (strings.Contains(answer, "match") || strings.Contains(answer, "found")) {
			return true
		}
	}

	facts := make([]observedFact, 0, 16)
	collectObservedFacts(result, "", "", &facts)
	mentions := answerNumericMentions(answer)
	if len(mentions) > 0 {
		for _, mention := range mentions {
			metric := metricNearMention(answer, mention)
			if metric == "time" {
				continue
			}
			if metric == "" {
				return false
			}
			claimFacts := factsForAnswerClause(answer, mention.start, mention.end, facts)
			matched := false
			for _, fact := range claimFacts {
				if factMatchesMetric(fact.path, metric) && numericValueMatches(mention, fact.value) {
					matched = true
					break
				}
			}
			if !matched {
				return false
			}
		}
		return true
	}
	identities := answerResourceIdentities(answer)
	if len(identities) > 0 {
		facts = factsForIdentities(facts, identities)
	}
	for _, fact := range facts {
		if qualitativeFactMatches(fact, answer) {
			return true
		}
	}
	return leaderFindingMatches(result, answer)
}

func leaderFindingMatches(result any, answer string) bool {
	text := strings.ToLower(answer)
	if !strings.Contains(text, "highest") && !strings.Contains(text, "most") && !strings.Contains(text, "leader") && !strings.Contains(text, "top") {
		return false
	}
	metric := ""
	switch {
	case strings.Contains(text, "cpu"):
		metric = "cpu"
	case strings.Contains(text, "memory"):
		metric = "memory"
	default:
		return false
	}
	root, ok := result.(map[string]any)
	if !ok {
		return false
	}
	leaders, ok := root["pod_leaders"].(map[string]any)
	if !ok {
		return false
	}
	complete, _ := leaders["complete"].(bool)
	if !complete {
		complete, _ = root["complete"].(bool)
	}
	if !complete {
		return false
	}
	rows, ok := leaders[metric].([]any)
	if !ok || len(rows) == 0 {
		return false
	}
	leader, ok := rows[0].(map[string]any)
	if !ok {
		return false
	}
	name, _ := leader["name"].(string)
	if name == "" {
		name, _ = leader["pod"].(string)
	}
	if name == "" {
		return false
	}
	if !regexp.MustCompile(`(?i)\b` + regexp.QuoteMeta(name) + `\b`).MatchString(answer) {
		return false
	}
	identities := answerResourceIdentities(answer)
	if len(identities) == 0 {
		return true
	}
	namespace, _ := leader["namespace"].(string)
	if namespace == "" {
		return false
	}
	for _, identity := range identities {
		if identity == strings.ToLower(namespace+"/"+name) {
			return true
		}
	}
	return false
}

func collectObservedFacts(value any, path, inheritedIdentity string, facts *[]observedFact) {
	switch item := value.(type) {
	case map[string]any:
		identity := resourceIdentity(item)
		if identity == "" {
			identity = inheritedIdentity
		}
		for key, child := range item {
			childPath := key
			if path != "" {
				childPath = path + "." + key
			}
			collectObservedFacts(child, childPath, identity, facts)
		}
	case []any:
		arrayIdentity := inheritedIdentity
		if arrayIdentity == "" && len(item) == 1 {
			if row, ok := item[0].(map[string]any); ok {
				arrayIdentity = resourceIdentity(row)
			}
		}
		*facts = append(*facts, observedFact{path: path + ".returned_count", value: json.Number(strconv.Itoa(len(item))), identity: arrayIdentity})
		for _, child := range item {
			collectObservedFacts(child, path, inheritedIdentity, facts)
		}
	default:
		*facts = append(*facts, observedFact{path: strings.ToLower(path), value: item, identity: inheritedIdentity})
	}
}

func factsForAnswerClause(answer string, start, end int, facts []observedFact) []observedFact {
	clauseStart, clauseEnd := start, end
	for clauseStart > 0 && !strings.ContainsRune(".!?;", rune(answer[clauseStart-1])) {
		clauseStart--
	}
	for clauseEnd < len(answer) && !strings.ContainsRune(".!?;", rune(answer[clauseEnd])) {
		clauseEnd++
	}
	identities := answerResourceIdentities(answer[clauseStart:clauseEnd])
	if len(identities) == 0 {
		return facts
	}
	return factsForIdentities(facts, identities)
}

func factsForIdentities(facts []observedFact, identities []string) []observedFact {
	filtered := make([]observedFact, 0, len(facts))
	for _, fact := range facts {
		for _, identity := range identities {
			if fact.identity == identity {
				filtered = append(filtered, fact)
				break
			}
		}
	}
	return filtered
}

func resourceIdentity(item map[string]any) string {
	namespace, _ := item["namespace"].(string)
	name, _ := item["name"].(string)
	if name == "" {
		name, _ = item["pod"].(string)
	}
	if namespace == "" || name == "" {
		return ""
	}
	return strings.ToLower(namespace + "/" + name)
}

func answerResourceIdentities(answer string) []string {
	matches := namespacedResourcePattern.FindAllStringSubmatch(strings.ToLower(answer), -1)
	identities := make([]string, 0, len(matches))
	for _, match := range matches {
		if len(match) == 3 && !apiVersionPattern.MatchString(match[2]) {
			identities = append(identities, match[1]+"/"+match[2])
		}
	}
	return identities
}

func answerNumericMentions(answer string) []numericMention {
	clean := namespacedResourcePattern.ReplaceAllStringFunc(answer, func(match string) string { return strings.Repeat(" ", len(match)) })
	clean = answerDatePattern.ReplaceAllStringFunc(clean, func(match string) string { return strings.Repeat(" ", len(match)) })
	mentions := make([]numericMention, 0)
	for _, bounds := range answerNumberPattern.FindAllStringIndex(clean, -1) {
		lineStart := strings.LastIndex(clean[:bounds[0]], "\n") + 1
		if strings.TrimSpace(clean[lineStart:bounds[0]]) == "" && bounds[1] < len(clean) && (clean[bounds[1]] == '.' || clean[bounds[1]] == ')') {
			continue // Ignore numeric list markers, not answer claims.
		}
		value, err := strconv.ParseFloat(clean[bounds[0]:bounds[1]], 64)
		if err == nil && !math.IsInf(value, 0) && !math.IsNaN(value) {
			mentions = append(mentions, numericMention{value: value, unit: answerNumericUnit(clean, bounds[1]), start: bounds[0], end: bounds[1]})
		}
	}
	for word, value := range answerWordNumbers {
		pattern := regexp.MustCompile(`(?i)\b` + word + `\b`)
		for _, bounds := range pattern.FindAllStringIndex(clean, -1) {
			mentions = append(mentions, numericMention{value: value, unit: answerNumericUnit(clean, bounds[1]), start: bounds[0], end: bounds[1]})
		}
	}
	return mentions
}

func metricNearMention(answer string, mention numericMention) string {
	start, end := mention.start-48, mention.end+48
	if start < 0 {
		start = 0
	}
	if end > len(answer) {
		end = len(answer)
	}
	context := strings.ToLower(answer[start:end])
	markers := []struct {
		metric string
		regex  *regexp.Regexp
	}{
		{"time", regexp.MustCompile(`\b(?:seconds?|minutes?|hours?|days?|weeks?|months?|years?|ago|timestamp|window)\b`)},
		{"cpu", regexp.MustCompile(`\b(?:cpu|millicores?|cores?)\b`)},
		{"memory", regexp.MustCompile(`\b(?:memory|bytes?|kib|mib|gib|kb|mb|gb)\b`)},
		{"restart", regexp.MustCompile(`\b(?:restarts?|restartcount)\b`)},
		{"utilization", regexp.MustCompile(`%|\b(?:utili[sz]ation|percent(?:age)?)\b`)},
		{"replicas", regexp.MustCompile(`\breplicas?\b`)},
		{"count", regexp.MustCompile(`\b(?:count|pods?|workloads?|containers?|events?|items?|records?|rows?|matches)\b`)},
	}
	bestMetric, bestDistance := "", len(context)+1
	ambiguous := false
	for _, marker := range markers {
		for _, bounds := range marker.regex.FindAllStringIndex(context, -1) {
			distance := 0
			mentionStart, mentionEnd := mention.start-start, mention.end-start
			switch {
			case bounds[1] < mentionStart:
				distance = mentionStart - bounds[1]
			case bounds[0] > mentionEnd:
				distance = bounds[0] - mentionEnd
			}
			if distance < bestDistance {
				bestMetric, bestDistance, ambiguous = marker.metric, distance, false
			} else if distance == bestDistance && marker.metric != bestMetric {
				ambiguous = true
			}
		}
	}
	if bestDistance > 36 || ambiguous {
		return ""
	}
	return bestMetric
}

func factMatchesMetric(path, metric string) bool {
	path = strings.ToLower(path)
	switch metric {
	case "cpu":
		return strings.Contains(path, "cpu")
	case "memory":
		return strings.Contains(path, "memory") || strings.Contains(path, "bytes")
	case "restart":
		return strings.Contains(path, "restart")
	case "utilization":
		return strings.Contains(path, "utilization") || strings.Contains(path, "utilisation") || strings.Contains(path, "_pct") || strings.Contains(path, "percent")
	case "replicas":
		return strings.Contains(path, "replica")
	case "count":
		for _, key := range []string{"count", "replica", "ready", "total", "observed", "eligible", "returned", "matched", "items"} {
			if strings.Contains(path, key) {
				return true
			}
		}
	}
	return false
}

func answerNumericUnit(answer string, end int) string {
	if end >= len(answer) {
		return ""
	}
	match := regexp.MustCompile(`(?i)^\s*(%|millicores?|cores?|bytes?|kib|mib|gib|kb|mb|gb)`).FindStringSubmatch(answer[end:])
	if len(match) == 2 {
		return strings.ToLower(match[1])
	}
	return ""
}

func numericValueMatches(mention numericMention, raw any) bool {
	var value float64
	switch item := raw.(type) {
	case json.Number:
		parsed, err := item.Float64()
		if err != nil {
			return false
		}
		value = parsed
	case float64:
		value = item
	case int:
		value = float64(item)
	default:
		return false
	}
	observed := mention.value
	switch mention.unit {
	case "kib":
		observed *= 1024
	case "mib":
		observed *= 1024 * 1024
	case "gib":
		observed *= 1024 * 1024 * 1024
	case "kb":
		observed *= 1000
	case "mb":
		observed *= 1000 * 1000
	case "gb":
		observed *= 1000 * 1000 * 1000
	}
	return math.Abs(value-observed) < 1e-9
}

func qualitativeValueMatches(fact observedFact, answer, candidate string) bool {
	bounds := regexp.MustCompile(`(?i)\b` + regexp.QuoteMeta(candidate) + `\b`).FindStringIndex(answer)
	if bounds == nil {
		return false
	}
	start, end := bounds[0], bounds[1]
	prefixStart := start - 24
	if prefixStart < 0 {
		prefixStart = 0
	}
	if regexp.MustCompile(`(?i)\b(?:not|no|never|isn't|aren't|wasn't|weren't|is not|are not|was not|were not|not currently)\s+$`).MatchString(answer[prefixStart:start]) {
		return false
	}
	clauseStart, clauseEnd := start, end
	for clauseStart > 0 && !strings.ContainsRune(".!?;", rune(answer[clauseStart-1])) {
		clauseStart--
	}
	for clauseEnd < len(answer) && !strings.ContainsRune(".!?;", rune(answer[clauseEnd])) {
		clauseEnd++
	}
	identities := answerResourceIdentities(answer[clauseStart:clauseEnd])
	if len(identities) == 0 {
		return true
	}
	for _, identity := range identities {
		if fact.identity == identity {
			return true
		}
	}
	return false
}

func qualitativeFactMatches(fact observedFact, answer string) bool {
	key := fact.path
	for _, marker := range []string{"phase", "status", "state", "reason", "health", "ready", "message", "error"} {
		if !strings.Contains(key, marker) {
			continue
		}
		switch value := fact.value.(type) {
		case string:
			candidate := strings.ToLower(strings.TrimSpace(value))
			if len(candidate) >= 3 && candidate != "true" && candidate != "false" && qualitativeValueMatches(fact, answer, candidate) {
				return true
			}
		case bool:
			if marker == "health" && value && qualitativeValueMatches(fact, answer, "healthy") {
				return true
			}
			if marker == "ready" && value && qualitativeValueMatches(fact, answer, "ready") {
				return true
			}
		}
	}
	return false
}
