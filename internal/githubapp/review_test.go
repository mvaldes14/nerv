package githubapp

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/mvaldes14/nerv/internal/remediation"
)

const (
	reviewSHA   = "0123456789abcdef0123456789abcdef01234567"
	reviewToken = `{"token":"reader","permissions":{"contents":"read","metadata":"read"}}`
	reviewRef   = `{"object":{"sha":"` + reviewSHA + `"}}`
)

func reviewTarget() remediation.Target {
	return remediation.Target{ID: "nerv", Path: "apps/nerv.yaml", Resource: remediation.Resource{
		APIVersion: "apps/v1", Kind: "Deployment", Namespace: "nerv", Name: "nerv",
	}}
}

func newReviewClient(t *testing.T, handler http.HandlerFunc) *Client {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	return &Client{appID: "1", installationID: "42", privateKey: key, baseBranch: "release/live", apiURL: server.URL, http: server.Client()}
}

func writeManifest(w http.ResponseWriter, manifest string) {
	json.NewEncoder(w).Encode(map[string]string{"sha": "blob-sha", "encoding": "base64", "content": base64.StdEncoding.EncodeToString([]byte(manifest))})
}

func TestReviewTargetsPinsOneRevisionAndReadsOnlyConfiguredFiles(t *testing.T) {
	first := reviewTarget()
	second := first
	second.ID, second.Path, second.Resource.Name = "other", "other dir/ops#.yml", "other"
	third := first
	third.ID, third.Resource.Kind = "db", "StatefulSet"
	var calls []string
	client := newReviewClient(t, func(w http.ResponseWriter, r *http.Request) {
		calls = append(calls, r.Method+" "+r.RequestURI)
		if r.URL.Path == "/app/installations/42/access_tokens" {
			var scope map[string]any
			want := map[string]any{"repositories": []any{"apps"}, "permissions": map[string]any{"contents": "read"}}
			if err := json.NewDecoder(r.Body).Decode(&scope); err != nil || !reflect.DeepEqual(scope, want) {
				t.Errorf("token scope = %v; err = %v", scope, err)
			}
			io.WriteString(w, reviewToken)
			return
		}
		if r.Header.Get("Authorization") != "Bearer reader" {
			t.Error("missing scoped token")
		}
		switch r.URL.Path {
		case "/repos/org/apps/git/ref/heads/release/live":
			io.WriteString(w, reviewRef)
		case "/repos/org/apps/contents/" + first.Path:
			stateful := strings.NewReplacer("Deployment", "StatefulSet", "replicas: 1", "replicas: 0", "  namespace: nerv\n", "").Replace(testManifest)
			writeManifest(w, testManifest+"---\n"+stateful)
		case "/repos/org/apps/contents/" + second.Path:
			writeManifest(w, strings.NewReplacer("name: nerv", "name: other", "replicas: 1", "replicas: 1000").Replace(testManifest))
		default:
			t.Errorf("unexpected request %s", r.URL)
			http.NotFound(w, r)
		}
	})
	got, err := client.ReviewTargets(t.Context(), "org/apps", []remediation.Target{first, second, third})
	want := []remediation.TargetSnapshot{
		{Target: first, Replicas: 1, Revision: reviewSHA},
		{Target: second, Replicas: 1000, Revision: reviewSHA},
		{Target: third, Replicas: 0, Revision: reviewSHA},
	}
	if err != nil || !slices.Equal(got, want) {
		t.Fatalf("snapshots = %+v; err = %v", got, err)
	}
	if !slices.Equal(calls, []string{
		"POST /app/installations/42/access_tokens",
		"GET /repos/org/apps/git/ref/heads/release/live",
		"GET /repos/org/apps/contents/apps/nerv.yaml?ref=" + reviewSHA,
		"GET /repos/org/apps/contents/other%20dir/ops%23.yml?ref=" + reviewSHA,
	}) {
		t.Fatalf("unexpected requests: %v", calls)
	}
}

func TestReviewTargetsRejectsInvalidScopeBeforeAuthentication(t *testing.T) {
	client := newReviewClient(t, func(w http.ResponseWriter, r *http.Request) { t.Errorf("unexpected request %s", r.URL) })
	target := reviewTarget()
	badPath := target
	badPath.Path = "../other.yaml"
	many := make([]remediation.Target, remediation.MaxReviewTargets+1)
	for i := range many {
		many[i] = target
		many[i].ID = string(rune('a' + i))
	}
	for _, tc := range []struct {
		repo    string
		targets []remediation.Target
	}{
		{"org/apps", nil}, {"org/apps", many}, {"org/apps", []remediation.Target{badPath}},
		{"org/apps/other", []remediation.Target{target}}, {"org/..", []remediation.Target{target}},
	} {
		if got, err := client.ReviewTargets(t.Context(), tc.repo, tc.targets); err == nil || got != nil {
			t.Fatalf("invalid scope accepted: %+v", tc)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := client.ReviewTargets(ctx, "org/apps", []remediation.Target{target}); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled review: %v", err)
	}
}

func TestReviewTargetsFailsClosedWithoutResponseText(t *testing.T) {
	first := reviewTarget()
	second := first
	second.ID, second.Path = "other", "other.yaml"
	client := newReviewClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/app/installations/42/access_tokens":
			io.WriteString(w, reviewToken)
		case "/repos/org/apps/git/ref/heads/release/live":
			io.WriteString(w, reviewRef)
		case "/repos/org/apps/contents/apps/nerv.yaml":
			writeManifest(w, testManifest)
		case "/repos/org/apps/contents/other.yaml":
			http.Error(w, `{"message":"PRIVATE"}`, http.StatusForbidden)
		case "/repos/org/apps/contents/parse.yaml":
			writeManifest(w, testManifest+"---\n*PRIVATE\n")
		case "/repos/org/apps/contents/redirect.yaml":
			http.Redirect(w, r, "/unexpected", http.StatusFound)
		case "/repos/org/apps/contents/duplicate.yaml":
			writeManifest(w, testManifest+"---\n"+testManifest)
		case "/repos/org/apps/contents/unsafe.yaml":
			writeManifest(w, strings.Replace(testManifest, "replicas: 1", "replicas: '2'", 1))
		default:
			t.Errorf("unexpected request %s", r.URL)
		}
	})
	for _, path := range []string{second.Path, "parse.yaml", "redirect.yaml", "duplicate.yaml", "unsafe.yaml", first.Path} {
		second.Path = path
		got, err := client.ReviewTargets(t.Context(), "org/apps", []remediation.Target{first, second})
		if err == nil || strings.Contains(err.Error(), "PRIVATE") || got != nil {
			t.Errorf("%s: got %+v, err = %v", path, got, err)
		}
	}
}

func TestUpdateReplicasRejectsAmbiguousOrUnsafeEdits(t *testing.T) {
	for name, manifest := range map[string]string{
		"nested duplicate":      testManifest + "  template:\n    spec:\n      containers:\n        - name: app\n          name: other\n",
		"nested merge":          testManifest + "  template:\n    metadata:\n      <<: {name: app}\n",
		"duplicate document":    testManifest + "---\n" + strings.Replace(testManifest, "  namespace: nerv\n", "", 1),
		"duplicate replicas":    strings.Replace(testManifest, "replicas: 1", "replicas: 1\n  replicas: 2", 1),
		"duplicate name":        strings.Replace(testManifest, "name: nerv", "name: nerv\n  name: other", 1),
		"merge":                 strings.Replace(testManifest, "spec:", "spec:\n  <<: {replicas: 3}", 1),
		"missing":               strings.Replace(testManifest, "replicas:", "other:", 1),
		"quoted":                strings.Replace(testManifest, "replicas: 1", "replicas: '1'", 1),
		"anchored":              strings.Replace(testManifest, "replicas: 1", "replicas: &shared 1", 1),
		"octal":                 strings.Replace(testManifest, "replicas: 1", "replicas: 010", 1),
		"negative":              strings.Replace(testManifest, "replicas: 1", "replicas: -1", 1),
		"over limit":            strings.Replace(testManifest, "replicas: 1", "replicas: 1001", 1),
		"flow":                  "apiVersion: apps/v1\nkind: Deployment\nmetadata: {name: nerv}\nspec: {replicas: 1}\n",
		"invalid trailing YAML": testManifest + "---\n*PRIVATE\n",
	} {
		t.Run(name, func(t *testing.T) {
			if updated, _, err := updateReplicas(t.Context(), []byte(manifest), reviewTarget().Resource, 3, 4); err == nil || updated != nil || strings.Contains(err.Error(), "PRIVATE") {
				t.Fatalf("unsafe edit: %s; err = %v", updated, err)
			}
		})
	}
}

func TestReviewTargetsRejectsUnscopedTokenAndInvalidRevision(t *testing.T) {
	client := newReviewClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/app/installations/42/access_tokens":
			var scope struct{ Repositories []string }
			if err := json.NewDecoder(r.Body).Decode(&scope); err != nil || len(scope.Repositories) != 1 {
				t.Error("invalid token scope")
				return
			}
			if scope.Repositories[0] == "write" {
				io.WriteString(w, `{"token":"PRIVATE","permissions":{"contents":"read","pull_requests":"write"}}`)
				return
			}
			io.WriteString(w, reviewToken)
		case "/repos/org/invalid/git/ref/heads/release/live":
			io.WriteString(w, `{"object":{"sha":"PRIVATE"}}`)
		default:
			t.Errorf("unexpected request %s", r.URL)
		}
	})
	for _, repo := range []string{"org/write", "org/invalid"} {
		got, err := client.ReviewTargets(t.Context(), repo, []remediation.Target{reviewTarget()})
		if err == nil || got != nil || strings.Contains(err.Error(), "PRIVATE") {
			t.Errorf("%s: got %+v, err = %v", repo, got, err)
		}
	}
}

func TestUpdateReplicasCanceledBeforeParsing(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if got, _, err := updateReplicas(ctx, []byte("invalid: ["), reviewTarget().Resource, 1, 2); !errors.Is(err, context.Canceled) || got != nil {
		t.Fatalf("expected cancellation before parsing, got %q, %v", got, err)
	}
}

func TestUpdateReplicasRejectsUnicodeLineBreaks(t *testing.T) {
	for _, sep := range []string{"\u0085", "\u2028", "\u2029"} {
		manifest := strings.Replace(testManifest, "\n", sep, 1)
		if got, _, err := updateReplicas(t.Context(), []byte(manifest), reviewTarget().Resource, 1, 2); err == nil || got != nil {
			t.Fatalf("accepted ambiguous line break %q", sep)
		}
	}
}

func TestUpdateReplicasPreservesNonTargetBytes(t *testing.T) {
	manifest := strings.ReplaceAll(testManifest, "replicas: 1 # retained", "replicas:   1    # retained 1")
	manifest = strings.ReplaceAll(manifest, "\n", "\r\n")
	got, current, err := updateReplicas(t.Context(), []byte(manifest), reviewTarget().Resource, 1, 123)
	if err != nil || current != 1 || string(got) != strings.Replace(manifest, "replicas:   1", "replicas:   123", 1) {
		t.Fatalf("unexpected edit: %q; current = %d, err = %v", got, current, err)
	}
	mixed := strings.Replace(testManifest, "\n", "\r", 1) + "---\n" + strings.Replace(testManifest, "name: nerv", "name: other", 1)
	if _, _, err := updateReplicas(t.Context(), []byte(mixed), reviewTarget().Resource, 1, 2); err == nil {
		t.Fatal("accepted ambiguous line numbering")
	}
}
