package gitbot

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/google/go-github/v75/github"
)

const enableAutoMergeMutation = `mutation($pullRequestId: ID!, $mergeMethod: PullRequestMergeMethod!, $commitBody: String, $expectedHeadOid: GitObjectID) {
  enablePullRequestAutoMerge(input: {pullRequestId: $pullRequestId, mergeMethod: $mergeMethod, commitBody: $commitBody, expectedHeadOid: $expectedHeadOid}) {
    pullRequest {
      autoMergeRequest {
        enabledAt
      }
    }
  }
}`

type graphQLRequest struct {
	Query     string         `json:"query"`
	Variables map[string]any `json:"variables"`
}

type enableAutoMergeResponse struct {
	Data *struct {
		EnablePullRequestAutoMerge *struct {
			PullRequest *struct {
				AutoMergeRequest *struct {
					EnabledAt *string `json:"enabledAt"`
				} `json:"autoMergeRequest"`
			} `json:"pullRequest"`
		} `json:"enablePullRequestAutoMerge"`
	} `json:"data"`
	Errors []struct {
		Message string `json:"message"`
	} `json:"errors"`
}

// enabled reports whether the response shows auto-merge turned on for the pull request.
func (r *enableAutoMergeResponse) enabled() bool {
	if r.Data == nil || r.Data.EnablePullRequestAutoMerge == nil {
		return false
	}
	pr := r.Data.EnablePullRequestAutoMerge.PullRequest
	return pr != nil && pr.AutoMergeRequest != nil && pr.AutoMergeRequest.EnabledAt != nil
}

// EnableAutoMerge turns on auto-merge for a pull request, as `gh pr merge --auto` does.
// GitHub then merges it once its required checks and reviews pass.
// mergeMethod is a GraphQL PullRequestMergeMethod: MERGE, SQUASH or REBASE.
// When expectedHeadSHA is set, GitHub refuses the request if the pull request's head is another commit.
// GitHub also refuses the request when the pull request can already be merged.
// It returns an error unless the response shows auto-merge turned on.
func EnableAutoMerge(ctx context.Context, client *github.Client, pullRequestNodeID, mergeMethod, commitBody, expectedHeadSHA string) error {
	vars := map[string]any{
		"pullRequestId": pullRequestNodeID,
		"mergeMethod":   mergeMethod,
		"commitBody":    commitBody,
	}
	if expectedHeadSHA != "" {
		vars["expectedHeadOid"] = expectedHeadSHA
	}
	req, err := client.NewRequest(http.MethodPost, "graphql", graphQLRequest{
		Query:     enableAutoMergeMutation,
		Variables: vars,
	})
	if err != nil {
		return err
	}

	var resp enableAutoMergeResponse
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
	// An empty body or a null payload carries no error, but auto-merge is not confirmed either.
	if !resp.enabled() {
		return errors.New("enablePullRequestAutoMerge: the response does not show auto-merge enabled")
	}
	return nil
}
