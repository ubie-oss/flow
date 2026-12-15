package flow

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/google/go-github/v75/github"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// headSHA is the head commit of the pull request that fakeGitHub opens.
const headSHA = "new"

// fakeGitHub serves the GitHub API calls processAttempt makes and counts them.
type fakeGitHub struct {
	graphqlErrors []string       // returned by the auto-merge mutation, if any
	graphqlBody   map[string]any // replaces the whole mutation response, if set
	mergeStatus   int            // status of the REST merge call

	mu        sync.Mutex
	pulls     int
	graphql   int
	merges    int
	variables map[string]any
	mergeSHA  string
}

func (g *fakeGitHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	defer g.mu.Unlock()

	path := r.URL.Path
	switch {
	case r.Method == http.MethodGet && strings.HasPrefix(path, "/repos/o/r/contents/"):
		writeJSON(w, map[string]any{
			"type": "file", "encoding": "base64",
			"content": base64.StdEncoding.EncodeToString([]byte("image: app:v1\n")),
		})
	case r.Method == http.MethodGet && path == "/repos/o/r/git/ref/heads/main":
		writeJSON(w, map[string]any{"ref": "refs/heads/main", "object": map[string]any{"sha": "base"}})
	case r.Method == http.MethodGet && strings.HasPrefix(path, "/repos/o/r/git/ref/"):
		w.WriteHeader(http.StatusNotFound)
		writeJSON(w, map[string]any{"message": "Not Found"})
	case r.Method == http.MethodPost && path == "/repos/o/r/git/refs":
		writeJSON(w, map[string]any{"ref": "refs/heads/rollout", "object": map[string]any{"sha": "base"}})
	case r.Method == http.MethodPost && path == "/repos/o/r/git/trees":
		writeJSON(w, map[string]any{"sha": "tree"})
	case r.Method == http.MethodGet && path == "/repos/o/r/commits/base":
		writeJSON(w, map[string]any{"sha": "base", "commit": map[string]any{"message": "base"}})
	case r.Method == http.MethodPost && path == "/repos/o/r/git/commits":
		writeJSON(w, map[string]any{"sha": "new"})
	case r.Method == http.MethodPatch && strings.HasPrefix(path, "/repos/o/r/git/refs/"):
		writeJSON(w, map[string]any{"ref": "refs/heads/rollout", "object": map[string]any{"sha": "new"}})
	case r.Method == http.MethodPost && path == "/repos/o/r/pulls":
		g.pulls++
		writeJSON(w, map[string]any{"number": 7, "node_id": "PR_7", "html_url": "https://github.com/o/r/pull/7", "head": map[string]any{"sha": headSHA}})
	case r.Method == http.MethodPost && path == "/repos/o/r/issues/7/labels":
		writeJSON(w, []any{})
	case r.Method == http.MethodPost && path == "/graphql":
		g.graphql++
		var body struct {
			Variables map[string]any `json:"variables"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		g.variables = body.Variables
		if g.graphqlBody != nil {
			writeJSON(w, g.graphqlBody)
			return
		}
		if len(g.graphqlErrors) > 0 {
			errs := []map[string]any{}
			for _, m := range g.graphqlErrors {
				errs = append(errs, map[string]any{"message": m})
			}
			writeJSON(w, map[string]any{"data": map[string]any{"enablePullRequestAutoMerge": nil}, "errors": errs})
			return
		}
		writeJSON(w, map[string]any{"data": map[string]any{"enablePullRequestAutoMerge": map[string]any{
			"pullRequest": map[string]any{"autoMergeRequest": map[string]any{"enabledAt": "2026-12-15T00:00:00Z"}},
		}}})
	case r.Method == http.MethodPut && path == "/repos/o/r/pulls/7/merge":
		g.merges++
		var body struct {
			SHA string `json:"sha"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		g.mergeSHA = body.SHA
		w.WriteHeader(g.mergeStatus)
		writeJSON(w, map[string]any{"merged": g.mergeStatus == http.StatusOK, "message": "merge result"})
	default:
		w.WriteHeader(http.StatusNotImplemented)
		writeJSON(w, map[string]any{"message": fmt.Sprintf("unexpected %s %s", r.Method, r.URL.Path)})
	}
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func TestProcessAttemptAutoMerge(t *testing.T) {
	tests := []struct {
		name          string
		mode          string
		labels        []string
		graphqlErrors []string
		graphqlBody   map[string]any
		mergeStatus   int
		wantErr       bool
		wantGraphQL   int
		wantMerges    int
		wantErrorLog  bool // one ERROR record carries both the reserve and the merge error
	}{
		{
			name:        "reserve: auto-merge is turned on",
			mode:        autoMergeModeReserve,
			labels:      []string{autoMergeLabel},
			mergeStatus: http.StatusOK,
			wantGraphQL: 1,
		},
		{
			name:          "reserve: merges now when GitHub refuses auto-merge",
			mode:          autoMergeModeReserve,
			labels:        []string{autoMergeLabel},
			graphqlErrors: []string{"Pull request is in clean status"},
			mergeStatus:   http.StatusOK,
			wantGraphQL:   1,
			wantMerges:    1,
		},
		{
			name:          "reserve: a failed merge does not fail the attempt",
			mode:          autoMergeModeReserve,
			labels:        []string{autoMergeLabel},
			graphqlErrors: []string{"Pull request is in clean status"},
			mergeStatus:   http.StatusMethodNotAllowed,
			wantGraphQL:   1,
			wantMerges:    1,
			wantErrorLog:  true,
		},
		{
			name:        "reserve: a null payload is not taken as auto-merge enabled",
			mode:        autoMergeModeReserve,
			labels:      []string{autoMergeLabel},
			graphqlBody: map[string]any{"data": map[string]any{"enablePullRequestAutoMerge": nil}},
			mergeStatus: http.StatusOK,
			wantGraphQL: 1,
			wantMerges:  1,
		},
		{
			name:        "reserve: null data is not taken as auto-merge enabled",
			mode:        autoMergeModeReserve,
			labels:      []string{autoMergeLabel},
			graphqlBody: map[string]any{"data": nil},
			mergeStatus: http.StatusOK,
			wantGraphQL: 1,
			wantMerges:  1,
		},
		{
			name:        "reserve: an empty response is not taken as auto-merge enabled",
			mode:        autoMergeModeReserve,
			labels:      []string{autoMergeLabel},
			graphqlBody: map[string]any{},
			mergeStatus: http.StatusOK,
			wantGraphQL: 1,
			wantMerges:  1,
		},
		{
			name:        "reserve: manifests without the label are not merged",
			mode:        autoMergeModeReserve,
			mergeStatus: http.StatusOK,
		},
		{
			name:        "immediate: a failed merge fails the attempt",
			mode:        autoMergeModeImmediate,
			mergeStatus: http.StatusMethodNotAllowed,
			wantErr:     true,
			wantMerges:  1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg = &Config{GitAuthor: GitAuthor{Name: "flow", Email: "flow@example.com"}}
			var logs bytes.Buffer
			prevLogger := slog.Default()
			slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
			defer slog.SetDefault(prevLogger)

			gh := &fakeGitHub{graphqlErrors: tt.graphqlErrors, graphqlBody: tt.graphqlBody, mergeStatus: tt.mergeStatus}
			srv := httptest.NewServer(gh)
			defer srv.Close()

			client := github.NewClient(nil)
			base, err := url.Parse(srv.URL + "/")
			require.NoError(t, err)
			client.BaseURL = base

			f := &Flow{enableAutoMerge: true, autoMergeMode: tt.mode}
			app := &Application{SourceOwner: "o", SourceName: "app", ManifestOwner: "o", ManifestName: "r", ManifestBaseBranch: "main", Image: "app"}
			manifest := Manifest{Env: "qa", Files: []string{"a.yaml"}, HideSourceReleaseDesc: true, Labels: tt.labels}

			var prs PullRequests
			err = f.processAttempt(context.Background(), client, app, manifest, "v2", 1, &prs)

			if tt.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
			assert.Equal(t, 1, gh.pulls)
			assert.Len(t, prs, 1)
			assert.Equal(t, tt.wantGraphQL, gh.graphql)
			assert.Equal(t, tt.wantMerges, gh.merges)
			if tt.wantGraphQL > 0 {
				assert.Equal(t, "PR_7", gh.variables["pullRequestId"])
				assert.Equal(t, "SQUASH", gh.variables["mergeMethod"])
				assert.Equal(t, headSHA, gh.variables["expectedHeadOid"])
			}
			if tt.wantMerges > 0 {
				// The reserve mode pins the merge to flow's commit; the immediate mode is unchanged.
				wantSHA := ""
				if tt.mode == autoMergeModeReserve {
					wantSHA = headSHA
				}
				assert.Equal(t, wantSHA, gh.mergeSHA)
			}
			assert.Equal(t, tt.wantErrorLog, hasErrorLogWith(t, logs.Bytes(), "reserve_error", "merge_error"))
		})
	}
}

// hasErrorLogWith reports whether one ERROR record in the JSON log has all the keys.
func hasErrorLogWith(t *testing.T, log []byte, keys ...string) bool {
	t.Helper()
	for line := range bytes.SplitSeq(bytes.TrimSpace(log), []byte("\n")) {
		if len(line) == 0 {
			continue
		}
		var rec map[string]any
		require.NoError(t, json.Unmarshal(line, &rec))
		if rec["level"] != "ERROR" {
			continue
		}
		found := true
		for _, k := range keys {
			if _, ok := rec[k]; !ok {
				found = false
			}
		}
		if found {
			return true
		}
	}
	return false
}

func TestNewAutoMergeMode(t *testing.T) {
	tests := []struct {
		env     string
		want    string
		wantErr bool
	}{
		{env: "", want: autoMergeModeImmediate},
		{env: "immediate", want: autoMergeModeImmediate},
		{env: "reserve", want: autoMergeModeReserve},
		{env: "later", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.env, func(t *testing.T) {
			t.Setenv("FLOW_GITHUB_APP_ID", "")
			t.Setenv("FLOW_AUTO_MERGE_MODE", tt.env)
			f, err := New(&Config{})
			if tt.wantErr {
				assert.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, f.autoMergeMode)
		})
	}
}
