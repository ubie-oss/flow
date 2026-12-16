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

// ErrAlreadyMergeable is wrapped by the error of EnableAutoMerge when GitHub refuses
// auto-merge only because the pull request can be merged now.
var ErrAlreadyMergeable = errors.New("the pull request can already be merged")

// mergeableStatuses are the merge states GitHub names when it refuses auto-merge for a pull
// request that can be merged now, e.g. "Pull request Pull request is in clean status".
var mergeableStatuses = []string{"clean status", "unstable status", "has_hooks status"}

// mergeableNow reports whether a GraphQL error message says the pull request can be merged now.
func mergeableNow(msg string) bool {
	msg = strings.ToLower(msg)
	for _, s := range mergeableStatuses {
		if strings.Contains(msg, s) {
			return true
		}
	}
	return false
}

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
// GitHub also refuses the request when the pull request can already be merged; the error then
// wraps ErrAlreadyMergeable.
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
		mergeable := true
		for _, e := range resp.Errors {
			msgs = append(msgs, e.Message)
			mergeable = mergeable && mergeableNow(e.Message)
		}
		joined := strings.Join(msgs, "; ")
		if mergeable {
			return fmt.Errorf("enablePullRequestAutoMerge: %s: %w", joined, ErrAlreadyMergeable)
		}
		return fmt.Errorf("enablePullRequestAutoMerge: %w", errors.New(joined))
	}
	// An empty body or a null payload carries no error, but auto-merge is not confirmed either.
	if !resp.enabled() {
		return errors.New("enablePullRequestAutoMerge: the response does not show auto-merge enabled")
	}
	return nil
}
