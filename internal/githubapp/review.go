package githubapp

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"regexp"
	"strings"

	"github.com/mvaldes14/nerv/internal/remediation"
)

var commitSHAPattern = regexp.MustCompile(`^[0-9a-fA-F]{40}$`)

// ReviewTargets reads only configured manifests at one immutable base revision.
func (c *Client) ReviewTargets(ctx context.Context, repository string, targets []remediation.Target) ([]remediation.TargetSnapshot, error) {
	if len(targets) == 0 || len(targets) > remediation.MaxReviewTargets {
		return nil, fmt.Errorf("GitHub review requires 1 to %d targets", remediation.MaxReviewTargets)
	}
	config := remediation.Config{Executor: remediation.ExecutorGitOps, Repository: repository, Targets: targets}
	if config.Validate() != nil || !fs.ValidPath(repository) || !fs.ValidPath(c.baseBranch) || c.baseBranch == "." {
		return nil, errors.New("invalid GitHub review configuration")
	}
	owner, name, _ := strings.Cut(repository, "/")

	// Do not follow redirects outside the configured repository and paths.
	reader := *c
	httpClient := *c.http
	httpClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	reader.http = &httpClient
	token, err := reader.requestInstallationToken(ctx, map[string]any{
		"repositories": []string{name},
		"permissions":  map[string]string{"contents": "read"},
	})
	if err != nil || token.Permissions["contents"] != "read" {
		return nil, reviewError(ctx, "obtain read-only GitHub installation token")
	}
	for _, permission := range token.Permissions {
		if permission != "read" {
			return nil, errors.New("GitHub review requires a read-only installation token")
		}
	}
	revision, err := reader.getRef(ctx, token.Token, owner, name, c.baseBranch)
	if err != nil || !commitSHAPattern.MatchString(revision) {
		return nil, reviewError(ctx, "resolve GitHub review base revision")
	}

	type manifest struct {
		content []byte
		matched map[int]bool
	}
	files := make(map[string]manifest)
	snapshots := make([]remediation.TargetSnapshot, 0, len(targets))
	for _, target := range targets {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		file, ok := files[target.Path]
		if !ok {
			response, err := reader.getContent(ctx, token.Token, owner, name, target.Path, revision)
			if err != nil {
				return nil, reviewError(ctx, "read GitHub review manifest")
			}
			file = manifest{content: response.Content, matched: make(map[int]bool)}
			files[target.Path] = file
		}
		edit, err := editableReplicas(ctx, file.content, target.Resource)
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if err != nil || file.matched[edit.line] {
			return nil, errors.New("GitHub review target must identify one uniquely editable replica count")
		}
		file.matched[edit.line] = true
		snapshots = append(snapshots, remediation.TargetSnapshot{Target: target, Replicas: edit.current, Revision: revision})
	}
	return snapshots, nil
}

// GitHub API errors can include untrusted response text.
func reviewError(ctx context.Context, message string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return errors.New(message)
}
