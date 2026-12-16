package flow

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"

	"github.com/dlclark/regexp2"
	"github.com/google/go-github/v75/github"
	"github.com/ubie-oss/flow/v4/gitbot"
)

type PullRequests []PullRequest

type PullRequest struct {
	env string
	url string
}

const (
	// Need to test every regex because failures in regexp2.MustCompile results in panic
	// rewrite version but do not if there is comment "# do-not-rewrite" or "# no-rewrite"
	versionRewriteRegex = "(?!.*(do-not-rewrite|no-rewrite).*)(version: +\"?(?<version>[a-zA-Z0-9-_+.]*)\"?)"
	// the followings will be used with fmt.Sprintf and %s will be replaced
	imageRewriteRegexTemplate            = "%s:(?<version>[a-zA-Z0-9-_+.]*)"
	additionalRewriteKeysRegexTemplate   = "%s: +\"?(?<version>[a-zA-Z0-9-_+.]*)\"?"
	additionalRewritePrefixRegexTemplate = "%s(?<version>[a-zA-Z0-9-_+.]*)"
)

const (
	// autoMergeLabel marks the manifests whose PRs get auto-merge in the reserve mode.
	autoMergeLabel      = "automerge"
	autoMergeCommitBody = "Auto-merged by flow"
)

// Merge commit regex.
var mergeCommitRegex = regexp2.MustCompile("^Merge pull request #(?<number>\\d+) ", 0)

func (f *Flow) processImage(ctx context.Context, image, version string) error {
	app, err := getApplicationByImage(image)
	if err != nil {
		return err
	}

	prs := f.process(ctx, app, version)

	for _, pr := range prs {
		slog.Info("Processed PR", "url", pr.url)
	}
	return nil
}

func (f *Flow) getGitbotClient(ctx context.Context) (*github.Client, error) {
	if f.useApp {
		return gitbot.NewGitHubClientWithApp(ctx, *f.githubAppID, *f.githubAppInstlationID, *f.githubAppPrivateKey)
	}
	return gitbot.NewGitHubClient(ctx, *f.githubToken), nil
}

func (f *Flow) process(ctx context.Context, app *Application, version string) PullRequests {
	var prs PullRequests
	client, err := f.getGitbotClient(ctx)
	if err != nil {
		slog.Error("Failed to create GitHub client", "error", err)
		return prs
	}

	for _, manifest := range app.Manifests {
		if !shouldProcess(manifest, version) {
			continue
		}
		for attempt := 1; attempt <= f.maxRetries; attempt++ {
			err := f.processAttempt(ctx, client, app, manifest, version, attempt, &prs)
			if err == nil {
				break
			}
		}
	}
	return prs
}

func (f *Flow) processAttempt(ctx context.Context, client *github.Client, app *Application, manifest Manifest, version string, attempt int, prs *PullRequests) error {
	release := newRelease(*app, manifest, version, fmt.Sprintf("%d", attempt))

	oldVersionSet := map[string]interface{}{}
	for _, filePath := range manifest.Files {
		release.MakeChangeFunc(ctx, client, filePath, fmt.Sprintf(imageRewriteRegexTemplate, app.Image), func(m regexp2.Match) string {
			oldVersionSet[m.GroupByName("version").String()] = nil
			return fmt.Sprintf("%s:%s", app.Image, version)
		})
		release.MakeChangeFunc(ctx, client, filePath, versionRewriteRegex, func(m regexp2.Match) string {
			oldVersionSet[m.GroupByName("version").String()] = nil
			if f.enableVersionQuote {
				return fmt.Sprintf("version: \"%s\"", version)
			}
			return fmt.Sprintf("version: %s", version)
		})

		for _, key := range app.AdditionalRewriteKeys {
			release.MakeChangeFunc(ctx, client, filePath, fmt.Sprintf(additionalRewriteKeysRegexTemplate, key), func(m regexp2.Match) string {
				oldVersionSet[m.GroupByName("version").String()] = nil
				if f.enableVersionQuote {
					return fmt.Sprintf("%s: \"%s\"", key, version)
				}
				return fmt.Sprintf("%s: %s", key, version)
			})
		}
		for _, prefix := range app.AdditionalRewritePrefix {
			release.MakeChangeFunc(ctx, client, filePath, fmt.Sprintf(additionalRewritePrefixRegexTemplate, prefix), func(m regexp2.Match) string {
				oldVersionSet[m.GroupByName("version").String()] = nil
				return fmt.Sprintf("%s%s", prefix, version)
			})
		}
	}

	oldVersions := []string{}
	for oldVersion := range oldVersionSet {
		oldVersions = append(oldVersions, oldVersion)
	}
	body, assignees := generateBody(ctx, client, app, manifest, version, oldVersions)
	release.SetBody(body)
	release.SetAssignees(assignees)

	err := release.Commit(ctx, client)
	if err != nil {
		slog.Error("Error committing", "error", err)
		return err
	}

	if manifest.CommitWithoutPR {
		return nil
	}

	pr, err := release.CreatePullRequest(ctx, client)
	if err != nil {
		slog.Error("Error submitting PR", "error", err)
		return err
	}
	*prs = append(*prs, PullRequest{
		env: manifest.Env,
		url: pr.GetHTMLURL(),
	})

	if !f.enableAutoMerge {
		return nil
	}
	repo := release.GetRepo()
	if f.autoMergeMode == autoMergeModeReserve {
		// Never return an error here: the PR exists, and a retry would only open another one.
		if !slices.Contains(manifest.Labels, autoMergeLabel) {
			slog.Info("Skipping auto-merge for a manifest without the label", "label", autoMergeLabel, "url", pr.GetHTMLURL())
			return nil
		}
		reserveAutoMerge(ctx, client, repo.SourceOwner, repo.SourceRepo, pr)
		return nil
	}

	_, _, err = client.PullRequests.Merge(ctx, repo.SourceOwner, repo.SourceRepo, pr.GetNumber(), autoMergeCommitBody, &github.PullRequestOptions{
		MergeMethod: "squash",
	})
	if err != nil {
		slog.Error("Error merging PR", "pr_number", pr.GetNumber(), "error", err)
		return fmt.Errorf("error merging PR #%d: %w", pr.GetNumber(), err)
	}
	slog.Info("Successfully auto-merged PR", "pr_number", pr.GetNumber())
	return nil
}

// reserveAutoMerge turns on auto-merge for pr. GitHub refuses that when pr can already be
// merged, so only then it merges pr right away; any other refusal leaves pr open, because a
// merge then could skip the required checks. Both calls are pinned to the head commit that
// flow pushed, so another commit pushed to the branch meanwhile is not merged, and nothing
// is called when that commit or the PR's node ID is unknown.
// Failures are only logged.
func reserveAutoMerge(ctx context.Context, client *github.Client, owner, repo string, pr *github.PullRequest) {
	head := pr.GetHead().GetSHA()
	if head == "" || pr.GetNodeID() == "" {
		slog.Error("Cannot pin auto-merge to flow's commit; PR is left open",
			"url", pr.GetHTMLURL(), "head_sha", head, "node_id", pr.GetNodeID())
		return
	}

	reserveErr := gitbot.EnableAutoMerge(ctx, client, pr.GetNodeID(), "SQUASH", autoMergeCommitBody, head)
	if reserveErr == nil {
		slog.Info("Enabled auto-merge for PR", "url", pr.GetHTMLURL())
		return
	}
	if !errors.Is(reserveErr, gitbot.ErrAlreadyMergeable) {
		slog.Error("Could not enable auto-merge; PR is left open", "url", pr.GetHTMLURL(), "reserve_error", reserveErr)
		return
	}

	_, _, mergeErr := client.PullRequests.Merge(ctx, owner, repo, pr.GetNumber(), autoMergeCommitBody, &github.PullRequestOptions{
		MergeMethod: "squash",
		SHA:         head,
	})
	if mergeErr != nil {
		slog.Error("Could not enable auto-merge or merge PR; it is left open",
			"url", pr.GetHTMLURL(), "reserve_error", reserveErr, "merge_error", mergeErr)
		return
	}
	slog.Info("Merged PR right away because it can already be merged",
		"url", pr.GetHTMLURL(), "reserve_error", reserveErr)
}

func shouldProcess(m Manifest, version string) bool {
	if version == "" {
		return false
	}
	// ignore latest tag
	if version == "latest" {
		return false
	}
	for _, prefix := range m.Filters.ExcludePrefixes {
		if strings.HasPrefix(version, prefix) {
			return false
		}
	}

	if len(m.Filters.IncludePrefixes) == 0 {
		return true
	}

	for _, prefix := range m.Filters.IncludePrefixes {
		if strings.HasPrefix(version, prefix) {
			return true
		}
	}

	return false
}

func newRelease(app Application, manifest Manifest, version, branchSuffix string) gitbot.Release {
	branchName := fmt.Sprintf("%s-%s", getBranchName(app, manifest, version), branchSuffix)
	message := getCommitMessage(app, manifest, version)

	// Use base a branch configured in app level
	baseBranch := app.ManifestBaseBranch

	// if baseBranch is not specified in each config use global
	if baseBranch == "" {
		baseBranch = cfg.DefaultBranch
	}

	// if not specified use master
	if baseBranch == "" {
		baseBranch = "master"
	}

	// If a branch is specified in each manifest use it
	if manifest.BaseBranch != "" {
		baseBranch = manifest.BaseBranch
	}

	// Commit in a new branch by default
	commitBranch := branchName
	// If manifest should be commited without a PR, commit to baseBranch
	if manifest.CommitWithoutPR {
		commitBranch = baseBranch
	}

	manifestOwner := cfg.DefaultManifestOwner
	if manifest.ManifestOwner != "" {
		manifestOwner = manifest.ManifestOwner
	} else if app.ManifestOwner != "" {
		manifestOwner = app.ManifestOwner
	}

	manifestName := cfg.DefaultManifestName
	if manifest.ManifestName != "" {
		manifestName = manifest.ManifestName
	} else if app.ManifestName != "" {
		manifestName = app.ManifestName
	}

	var labels []string
	labels = append(labels, app.SourceName)
	labels = append(labels, manifest.Env)
	labels = append(labels, manifest.Labels...)

	return gitbot.NewRelease(
		gitbot.Repo{
			SourceOwner:  manifestOwner,
			SourceRepo:   manifestName,
			BaseBranch:   baseBranch,
			CommitBranch: commitBranch,
		},
		gitbot.Author{
			Name:  cfg.GitAuthor.Name,
			Email: cfg.GitAuthor.Email,
		},
		message,
		"",
		labels,
	)
}

func getBranchName(a Application, m Manifest, version string) string {
	branch := "rollout/"
	branch += m.Env

	if a.Name != "" {
		branch += "-" + a.Name
	} else {
		repo := a.SourceName
		if m.ShowSourceOwner {
			repo = fmt.Sprintf("%s-%s", a.SourceOwner, repo)
		}

		if !m.HideSourceName {
			branch += "-" + repo
		}
	}

	branch += "-" + version
	return branch
}

func getCommitMessage(a Application, m Manifest, version string) string {
	message := "Rollout"
	message += " " + m.Env

	if a.Name != "" {
		message += " " + a.Name
	} else {
		repo := a.SourceName
		if m.ShowSourceOwner {
			repo = fmt.Sprintf("%s/%s", a.SourceOwner, repo)
		}

		if !m.HideSourceName {
			message += " " + repo
		}
	}

	message += " " + version
	return message
}

func getApplicationByImage(image string) (*Application, error) {
	for _, app := range cfg.ApplicationList {
		if image == app.Image {
			return &app, nil
		}
	}
	return nil, errors.New("No application found for image " + image)
}

func generateBody(ctx context.Context, client *github.Client, app *Application, manifest Manifest, version string, oldVersions []string) (string, []string) {
	var body string
	assigneeSet := map[string]struct{}{}
	var assignees []string

	if !manifest.HideSourceReleaseDesc {
		body += "# Release\n"
		body += fmt.Sprintf("https://github.com/%s/%s/releases/tag/%s\n", app.SourceOwner, app.SourceName, version)
		body += "\n"

		body += "## Changes\n\n"
		for _, oldVersion := range oldVersions {
			body += fmt.Sprintf("https://github.com/%s/%s/compare/%s...%s\n\n", app.SourceOwner, app.SourceName, oldVersion, version)
			if !manifest.HideSourceReleasePullRequests {
				body += "### Pull Requests\n\n"
				prNumbers := []int{}
				cmp, _, err := client.Repositories.CompareCommits(ctx, app.SourceOwner, app.SourceName, oldVersion, version, nil)
				if err != nil {
					slog.Error("Error comparing commits", "error", err)
					continue
				}
				for _, commit := range cmp.Commits {
					if commit.Commit.Message != nil {
						m, err := mergeCommitRegex.FindStringMatch(*commit.Commit.Message)
						if err != nil {
							slog.Error("Error finding string match", "error", err)
							continue
						}
						if m != nil {
							number, err := strconv.Atoi(m.GroupByName("number").String())
							if err != nil {
								slog.Error("Error converting number string", "error", err)
								continue
							}
							prNumbers = append(prNumbers, number)
						}
					}
				}
				for _, number := range prNumbers {
					pr, _, err := client.PullRequests.Get(ctx, app.SourceOwner, app.SourceName, number)
					if err != nil {
						slog.Error("Error getting pull request", "error", err)
						continue
					}
					body += fmt.Sprintf("- %s by @%s in %s/%s#%d\n", *pr.Title, *pr.User.Login, app.SourceOwner, app.SourceName, *pr.Number)
					for _, a := range pr.Assignees {
						if a == nil || a.Login == nil {
							continue
						}
						login := *a.Login
						if _, ok := assigneeSet[login]; ok {
							continue
						}
						assigneeSet[login] = struct{}{}
						assignees = append(assignees, login)
					}
				}
				body += "\n"
			}
		}
		body += "\n"
	}

	if manifest.PRBody != "" {
		body += fmt.Sprintf("\n---\n%s", manifest.PRBody)
	}

	return body, assignees
}
