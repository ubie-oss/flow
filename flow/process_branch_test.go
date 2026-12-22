package flow

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/google/go-github/v75/github"
	"github.com/stretchr/testify/assert"
)

const testVersion = "v2"

// fakeCommit is a commit with the full contents of the files at that commit.
type fakeCommit struct {
	parent string
	files  map[string]string
}

type fakePR struct {
	head string
}

// fakeGitHub is an in-memory manifest repository that answers the endpoints flow uses.
type fakeGitHub struct {
	mu      sync.Mutex
	next    int
	commits map[string]fakeCommit
	trees   map[string]map[string]string
	refs    map[string]string // branch name to commit SHA
	prs     []*fakePR
	// failPRs is the number of pull request creations to fail before accepting them.
	failPRs int
}

func newFakeGitHub(t *testing.T, files map[string]string) (*fakeGitHub, *github.Client) {
	t.Helper()

	g := &fakeGitHub{
		commits: map[string]fakeCommit{"base": {files: files}},
		trees:   map[string]map[string]string{},
		refs:    map[string]string{"main": "base"},
	}
	server := httptest.NewServer(g)
	t.Cleanup(server.Close)

	client := github.NewClient(nil)
	baseURL, err := url.Parse(server.URL + "/")
	assert.NoError(t, err)
	client.BaseURL = baseURL
	return g, client
}

func (g *fakeGitHub) newSHA(kind string) string {
	g.next++
	return fmt.Sprintf("%s%d", kind, g.next)
}

func (g *fakeGitHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	defer g.mu.Unlock()

	reply := func(status int, body any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(body)
	}
	fail := func(status int, message string) { reply(status, map[string]any{"message": message}) }
	refBody := func(branch string) map[string]any {
		return map[string]any{"ref": "refs/heads/" + branch, "object": map[string]any{"type": "commit", "sha": g.refs[branch]}}
	}

	path := strings.TrimPrefix(r.URL.Path, "/repos/acme/manifests/")
	switch {
	case r.Method == http.MethodGet && strings.HasPrefix(path, "contents/"):
		name := strings.TrimPrefix(path, "contents/")
		content, ok := g.commits[g.refs[r.URL.Query().Get("ref")]].files[name]
		if !ok {
			fail(http.StatusNotFound, "Not Found")
			return
		}
		reply(http.StatusOK, map[string]any{"type": "file", "path": name, "encoding": "base64", "content": base64.StdEncoding.EncodeToString([]byte(content))})

	case r.Method == http.MethodGet && strings.HasPrefix(path, "git/ref/heads/"):
		branch := strings.TrimPrefix(path, "git/ref/heads/")
		if _, ok := g.refs[branch]; !ok {
			fail(http.StatusNotFound, "Not Found")
			return
		}
		reply(http.StatusOK, refBody(branch))

	case r.Method == http.MethodPost && path == "git/refs":
		var in struct{ Ref, SHA string }
		_ = json.NewDecoder(r.Body).Decode(&in)
		branch := strings.TrimPrefix(in.Ref, "refs/heads/")
		if _, ok := g.refs[branch]; ok {
			fail(http.StatusUnprocessableEntity, "Reference already exists")
			return
		}
		g.refs[branch] = in.SHA
		reply(http.StatusCreated, refBody(branch))

	case r.Method == http.MethodPatch && strings.HasPrefix(path, "git/refs/heads/"):
		var in struct{ SHA string }
		_ = json.NewDecoder(r.Body).Decode(&in)
		branch := strings.TrimPrefix(path, "git/refs/heads/")
		if g.commits[in.SHA].parent != g.refs[branch] {
			fail(http.StatusUnprocessableEntity, "Update is not a fast forward")
			return
		}
		g.refs[branch] = in.SHA
		reply(http.StatusOK, refBody(branch))

	case r.Method == http.MethodPost && path == "git/trees":
		var in struct {
			BaseTree string `json:"base_tree"`
			Tree     []struct{ Path, Content string }
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		files := map[string]string{}
		for name, content := range g.commits[in.BaseTree].files {
			files[name] = content
		}
		for _, entry := range in.Tree {
			files[entry.Path] = entry.Content
		}
		sha := g.newSHA("tree")
		g.trees[sha] = files
		reply(http.StatusCreated, map[string]any{"sha": sha})

	case r.Method == http.MethodGet && strings.HasPrefix(path, "commits/"):
		sha := strings.TrimPrefix(path, "commits/")
		reply(http.StatusOK, map[string]any{"sha": sha, "commit": map[string]any{}})

	case r.Method == http.MethodPost && path == "git/commits":
		var in struct {
			Tree    string
			Parents []string
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		sha := g.newSHA("commit")
		g.commits[sha] = fakeCommit{parent: in.Parents[0], files: g.trees[in.Tree]}
		reply(http.StatusCreated, map[string]any{"sha": sha})

	case r.Method == http.MethodPost && path == "pulls":
		var in struct{ Head string }
		_ = json.NewDecoder(r.Body).Decode(&in)
		if g.failPRs > 0 {
			g.failPRs--
			fail(http.StatusInternalServerError, "Server Error")
			return
		}
		for _, pr := range g.prs {
			if pr.head == in.Head {
				fail(http.StatusUnprocessableEntity, "Validation Failed")
				return
			}
		}
		g.prs = append(g.prs, &fakePR{head: in.Head})
		number := len(g.prs)
		reply(http.StatusCreated, map[string]any{"number": number, "html_url": fmt.Sprintf("https://github.com/acme/manifests/pull/%d", number)})

	case r.Method == http.MethodPost && strings.HasPrefix(path, "issues/") && strings.HasSuffix(path, "/labels"):
		reply(http.StatusOK, []any{})

	default:
		fail(http.StatusNotImplemented, r.Method+" "+r.URL.Path)
	}
}

// changedFiles returns the number of commits on the branch and the files they change.
func (g *fakeGitHub) changedFiles(branch string) (int, []string) {
	commits := 0
	for sha := g.refs[branch]; sha != "base"; sha = g.commits[sha].parent {
		commits++
	}
	changed := []string{}
	for name, content := range g.commits[g.refs[branch]].files {
		if content != g.commits["base"].files[name] {
			changed = append(changed, name)
		}
	}
	return commits, changed
}

// imagesOfOneSource returns applications built from the same source repository,
// each with its own image and manifest, and the contents of the manifests.
func imagesOfOneSource(names ...string) ([]Application, map[string]string) {
	apps := []Application{}
	files := map[string]string{}
	for _, name := range names {
		file := name + "/deployment.yaml"
		image := "example.com/" + name
		files[file] = fmt.Sprintf("image: %s:v1\n", image)
		apps = append(apps, Application{
			Image:       image,
			SourceOwner: "acme",
			SourceName:  "shop",
			Manifests:   []Manifest{{Env: "production", Files: []string{file}, HideSourceReleaseDesc: true}},
		})
	}
	return apps, files
}

func setTestConfig() {
	cfg = &Config{DefaultManifestOwner: "acme", DefaultManifestName: "manifests", DefaultBranch: "main"}
}

func TestProcessManifestsOpensOnePRPerImage(t *testing.T) {
	setTestConfig()
	// more images than maxRetries
	apps, files := imagesOfOneSource("web", "api", "worker", "batch", "admin")
	g, client := newFakeGitHub(t, files)
	f := &Flow{maxRetries: 3}

	for i := range apps {
		prs := f.processManifests(context.Background(), client, &apps[i], testVersion)
		assert.Len(t, prs, 1)
	}

	assert.Len(t, g.prs, len(apps))
	for i, pr := range g.prs {
		assert.Equal(t, fmt.Sprintf("rollout/production-shop-v2-%d", i+1), pr.head)
		commits, changed := g.changedFiles(pr.head)
		assert.Equal(t, 1, commits, "%s must not be updated after its PR was opened", pr.head)
		assert.Equal(t, apps[i].Manifests[0].Files, changed)
	}
}

func TestProcessManifestsOpensOnePRPerImageConcurrently(t *testing.T) {
	setTestConfig()
	apps, files := imagesOfOneSource("web", "api", "worker", "batch", "admin")
	g, client := newFakeGitHub(t, files)
	f := &Flow{maxRetries: 3}

	var wg sync.WaitGroup
	for i := range apps {
		wg.Add(1)
		go func() {
			defer wg.Done()
			f.processManifests(context.Background(), client, &apps[i], testVersion)
		}()
	}
	wg.Wait()

	assert.Len(t, g.prs, len(apps))
	all := []string{}
	for _, pr := range g.prs {
		commits, changed := g.changedFiles(pr.head)
		assert.Equal(t, 1, commits)
		assert.Len(t, changed, 1)
		all = append(all, changed...)
	}
	expected := []string{}
	for _, app := range apps {
		expected = append(expected, app.Manifests[0].Files...)
	}
	assert.ElementsMatch(t, expected, all)
}

func TestProcessManifestsSkipsBranchesInUse(t *testing.T) {
	setTestConfig()
	apps, files := imagesOfOneSource("web")
	g, client := newFakeGitHub(t, files)
	g.refs["rollout/production-shop-v2-1"] = "base"
	f := &Flow{maxRetries: 1}

	assert.Len(t, f.processManifests(context.Background(), client, &apps[0], testVersion), 1)
	assert.Equal(t, "rollout/production-shop-v2-2", g.prs[0].head)
	assert.Equal(t, "base", g.refs["rollout/production-shop-v2-1"], "the branch in use must be left as it is")
}

func TestProcessManifestsRetriesOnANewBranch(t *testing.T) {
	setTestConfig()
	apps, files := imagesOfOneSource("web")
	g, client := newFakeGitHub(t, files)
	g.failPRs = 1
	f := &Flow{maxRetries: 3}

	assert.Len(t, f.processManifests(context.Background(), client, &apps[0], testVersion), 1)
	assert.Len(t, g.prs, 1)
	assert.Equal(t, "rollout/production-shop-v2-2", g.prs[0].head)
}

func TestProcessManifestsGivesUpWhenNoBranchIsFree(t *testing.T) {
	setTestConfig()
	apps, files := imagesOfOneSource("web")
	g, client := newFakeGitHub(t, files)
	for i := 1; i <= maxBranchSuffix; i++ {
		g.refs[fmt.Sprintf("rollout/production-shop-v2-%d", i)] = "base"
	}
	f := &Flow{maxRetries: 3}

	assert.Empty(t, f.processManifests(context.Background(), client, &apps[0], testVersion))
	assert.Empty(t, g.prs)
	assert.Len(t, g.refs, maxBranchSuffix+1)
}

func TestProcessManifestsCommitsToBaseBranchWithoutPR(t *testing.T) {
	setTestConfig()
	apps, files := imagesOfOneSource("web", "api")
	g, client := newFakeGitHub(t, files)
	f := &Flow{maxRetries: 3}

	for i := range apps {
		apps[i].Manifests[0].CommitWithoutPR = true
		f.processManifests(context.Background(), client, &apps[i], testVersion)
	}

	assert.Empty(t, g.prs)
	assert.Len(t, g.refs, 1, "no branch must be created")
	commits, changed := g.changedFiles("main")
	assert.Equal(t, 2, commits)
	assert.ElementsMatch(t, []string{"web/deployment.yaml", "api/deployment.yaml"}, changed)
}
