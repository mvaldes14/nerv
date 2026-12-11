package investigation

import "testing"

func TestDefaultDecisionPolicyInvestigatesEverySupportedSource(t *testing.T) {
	for _, source := range []string{SourceHTTPAsk, SourceCLI, SourceHTTPAlert, SourceKubernetesDetector} {
		t.Run(source, func(t *testing.T) {
			got := (defaultDecisionEngine{}).Evaluate(Request{Source: source})
			if got.Action != "investigate" || got.Provider != "nerv.local" {
				t.Fatalf("decision = %+v, want local investigate policy", got)
			}
		})
	}
}
