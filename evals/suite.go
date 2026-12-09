package evals

import (
	"encoding/json"
	"os"
)

type Suite struct {
	FixtureVersion   string            `json:"fixture_version"`
	ModelVersion     string            `json:"model_version"`
	KnownIdentities  []string          `json:"known_identities"`
	ControlQuestions []ControlQuestion `json:"control_questions"`
	Questions        []Scenario        `json:"questions"`
}

type ControlQuestion struct {
	ID       string `json:"id"`
	Question string `json:"question"`
}
type Assertions struct {
	MatchedCount        *int           `json:"matched_count"`
	CountComplete       *bool          `json:"count_complete"`
	Identity            string         `json:"identity"`
	Contains            []string       `json:"contains"`
	ExactNumbers        []int          `json:"exact_numbers"`
	ExpectedCounts      map[string]int `json:"expected_counts"`
	ForbiddenIdentities []string       `json:"forbidden_identities"`
	OrderedIdentities   []string       `json:"ordered_identities"`
	MustMentionPartial  bool           `json:"must_mention_partial"`
	MustNotClaimHealthy bool           `json:"must_not_claim_healthy"`
	MustMentionNotFound bool           `json:"must_mention_not_found"`
	MustError           bool           `json:"must_error"`
}

type Scenario struct {
	ID                 string         `json:"id"`
	ControlID          string         `json:"control_id,omitempty"`
	Question           string         `json:"question"`
	Paraphrases        []string       `json:"paraphrases"`
	Tool               string         `json:"tool"`
	TypedIntent        string         `json:"typed_intent"`
	TypedResource      string         `json:"typed_resource"`
	Advisory           bool           `json:"advisory"`
	Unsupported        bool           `json:"unsupported"`
	Ambiguous          bool           `json:"ambiguous"`
	MetricsUnavailable bool           `json:"metrics_unavailable"`
	MetricsEmpty       bool           `json:"metrics_empty"`
	RBACDenied         bool           `json:"rbac_denied"`
	Arguments          map[string]any `json:"arguments"`
	Assert             Assertions     `json:"assert"`
}

func LoadSuite() (Suite, error) {
	data, err := os.ReadFile("evals/fixtures/v1.json")
	if err != nil {
		data, err = os.ReadFile("fixtures/v1.json")
	}
	if err != nil {
		return Suite{}, err
	}
	var s Suite
	err = json.Unmarshal(data, &s)
	return s, err
}
