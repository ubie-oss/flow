package gitbot

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/google/go-github/v75/github"
)

const enableAutoMergeMutation = `mutation($pullRequestId: ID!, $mergeMethod: PullRequestMergeMethod!, $commitBody: String) {
  enablePullRequestAutoMerge(input: {pullRequestId: $pullRequestId, mergeMethod: $mergeMethod, commitBody: $commitBody}) {
    clientMutationId
  }
}`

type graphQLRequest struct {
	Query     string         `json:"query"`
	Variables map[string]any `json:"variables"`
}

type graphQLResponse struct {
	Errors []struct {
		Message string `json:"message"`
	} `json:"errors"`
}

// EnableAutoMerge turns on auto-merge for a pull request, as `gh pr merge --auto` does.
// GitHub then merges it once its required checks and reviews pass.
// mergeMethod is a GraphQL PullRequestMergeMethod: MERGE, SQUASH or REBASE.
// GitHub refuses the request when the pull request can already be merged.
func EnableAutoMerge(ctx context.Context, client *github.Client, pullRequestNodeID, mergeMethod, commitBody string) error {
	req, err := client.NewRequest(http.MethodPost, "graphql", graphQLRequest{
		Query: enableAutoMergeMutation,
		Variables: map[string]any{
			"pullRequestId": pullRequestNodeID,
			"mergeMethod":   mergeMethod,
			"commitBody":    commitBody,
		},
	})
	if err != nil {
		return err
	}

	var resp graphQLResponse
	if _, err := client.Do(ctx, req, &resp); err != nil {
		return fmt.Errorf("enablePullRequestAutoMerge: %w", err)
	}
	if len(resp.Errors) > 0 {
		msgs := make([]string, 0, len(resp.Errors))
		for _, e := range resp.Errors {
			msgs = append(msgs, e.Message)
		}
		return fmt.Errorf("enablePullRequestAutoMerge: %w", errors.New(strings.Join(msgs, "; ")))
	}
	return nil
}
