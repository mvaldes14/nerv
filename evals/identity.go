package evals

func containsResourceIdentity(value any, namespace, name string) bool {
	switch v := value.(type) {
	case map[string]any:
		if v["namespace"] == namespace && (v["name"] == name || v["pod"] == name || v["workload"] == name) {
			return true
		}
		for _, child := range v {
			if containsResourceIdentity(child, namespace, name) {
				return true
			}
		}
	case []any:
		for _, child := range v {
			if containsResourceIdentity(child, namespace, name) {
				return true
			}
		}
	}
	return false
}
