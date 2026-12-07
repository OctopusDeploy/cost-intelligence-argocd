package prcost

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParsePullRequestEvent(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	sameRepo := filepath.Join(dir, "same.json")
	require.NoError(t, os.WriteFile(sameRepo, []byte(`{
		"repository": {"full_name": "acme/gitops"},
		"pull_request": {
			"number": 42,
			"base": {"sha": "aaaaaaa", "repo": {"full_name": "acme/gitops"}},
			"head": {"sha": "bbbbbbb", "repo": {"full_name": "acme/gitops"}}
		}
	}`), 0o600))

	ev, err := ParsePullRequestEvent(sameRepo)
	require.NoError(t, err)
	assert.Equal(t, "acme/gitops", ev.RepoFullName)
	assert.Equal(t, 42, ev.Number)
	assert.False(t, ev.IsFork())
	assert.Empty(t, ev.SkipReason())

	forkRepo := filepath.Join(dir, "fork.json")
	require.NoError(t, os.WriteFile(forkRepo, []byte(`{
		"repository": {"full_name": "acme/gitops"},
		"pull_request": {
			"number": 43,
			"base": {"sha": "aaaaaaa", "repo": {"full_name": "acme/gitops"}},
			"head": {"sha": "bbbbbbb", "repo": {"full_name": "contributor/gitops"}}
		}
	}`), 0o600))

	evFork, err := ParsePullRequestEvent(forkRepo)
	require.NoError(t, err)
	assert.True(t, evFork.IsFork())
	assert.Equal(t, "from a fork", evFork.SkipReason())

	dependabot := filepath.Join(dir, "dependabot.json")
	require.NoError(t, os.WriteFile(dependabot, []byte(`{
		"repository": {"full_name": "acme/gitops"},
		"sender": {"login": "octocat"},
		"pull_request": {
			"number": 44,
			"user": {"login": "dependabot[bot]"},
			"base": {"sha": "aaaaaaa", "repo": {"full_name": "acme/gitops"}},
			"head": {"sha": "bbbbbbb", "repo": {"full_name": "acme/gitops"}}
		}
	}`), 0o600))

	evBot, err := ParsePullRequestEvent(dependabot)
	require.NoError(t, err)
	assert.Equal(t, "dependabot[bot]", evBot.AuthorLogin)
	assert.Equal(t, "octocat", evBot.SenderLogin)
	assert.Equal(t, "opened by Dependabot", evBot.SkipReason())
	assert.Equal(t, "opened by Dependabot", PullRequestEvent{
		BaseRepoFullName: "acme/gitops", HeadRepoFullName: "acme/gitops", SenderLogin: "dependabot[bot]",
	}.SkipReason())
}

func TestGitHubClient_FilesMergeBaseAndUpsertComment(t *testing.T) {
	t.Parallel()

	// Seed a comment from another user quoting the marker: UpsertComment must NOT overwrite it.
	comments := []map[string]any{
		{"id": 10, "body": "quoting " + CommentMarker, "user": map[string]string{"login": "contributor"}},
	}
	var methodUsed string
	var patchedID string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "Bearer gh-token", r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/user":
			// Standard GITHUB_TOKEN returns 403 on /user and posts as github-actions[bot].
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"message": "Resource not accessible by integration"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/gitops/pulls/42/files":
			_, _ = w.Write([]byte(`[
				{"filename":"apps/new/deploy.yaml","previous_filename":"apps/checkout/deploy.yaml"},
				{"filename":"README.md"}
			]`))
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/gitops/compare/aaaaaaa...bbbbbbb":
			_, _ = w.Write([]byte(`{"merge_base_commit": {"sha": "1234567"}}`))
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/gitops/issues/42/comments":
			_ = json.NewEncoder(w).Encode(comments)
		case r.Method == http.MethodPost && r.URL.Path == "/repos/acme/gitops/issues/42/comments":
			methodUsed = http.MethodPost
			var body map[string]string
			require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
			comments = append(comments, map[string]any{
				"id":   99,
				"body": body["body"],
				"user": map[string]string{"login": "github-actions[bot]"},
			})
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id": 99}`))
		case r.Method == http.MethodPatch && r.URL.Path == "/repos/acme/gitops/issues/comments/99":
			methodUsed = http.MethodPatch
			patchedID = "99"
			var body map[string]string
			require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
			comments[1]["body"] = body["body"]
			_, _ = w.Write([]byte(`{"id": 99}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	cli := NewGitHubClient(srv.URL, "gh-token", "")
	files, err := cli.ListPRFiles(context.Background(), "acme/gitops", 42)
	require.NoError(t, err)
	assert.Equal(t, []string{"apps/new/deploy.yaml", "apps/checkout/deploy.yaml", "README.md"}, files)

	mb, err := cli.MergeBase(context.Background(), "acme/gitops", "aaaaaaa", "bbbbbbb")
	require.NoError(t, err)
	assert.Equal(t, "1234567", mb)

	// First upsert ignores contributor's quoted marker and posts a new comment as the bot.
	id, err := cli.UpsertComment(context.Background(), "acme/gitops", 42, CommentMarker+"\nfirst")
	require.NoError(t, err)
	assert.Equal(t, int64(99), id)
	assert.Equal(t, http.MethodPost, methodUsed)
	assert.Equal(t, "quoting "+CommentMarker, comments[0]["body"])

	// Second upsert patches the bot's comment (99) in place, leaving comment 10 untouched.
	id, err = cli.UpsertComment(context.Background(), "acme/gitops", 42, CommentMarker+"\nsecond")
	require.NoError(t, err)
	assert.Equal(t, int64(99), id)
	assert.Equal(t, http.MethodPatch, methodUsed)
	assert.Equal(t, "99", patchedID)
	assert.Equal(t, CommentMarker+"\nsecond", comments[1]["body"])

	// Custom GitHub App installation token with explicit commentAuthor matches that app's bot.
	comments = append(comments, map[string]any{
		"id":   120,
		"body": CommentMarker + "\ncustom-bot",
		"user": map[string]string{"login": "my-cost-app[bot]"},
	})
	customCli := NewGitHubClient(srv.URL, "gh-token", "my-cost-app[bot]")
	foundID, ok, err := customCli.FindComment(context.Background(), "acme/gitops", 42)
	require.NoError(t, err)
	assert.True(t, ok)
	assert.Equal(t, int64(120), foundID)
}
