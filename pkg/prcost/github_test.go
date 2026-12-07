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
}

func TestGitHubClient_FilesAndUpsertComment(t *testing.T) {
	t.Parallel()

	var comments []map[string]any
	var methodUsed string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "Bearer gh-token", r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/gitops/pulls/42/files":
			_, _ = w.Write([]byte(`[{"filename":"apps/checkout/deploy.yaml"},{"filename":"README.md"}]`))
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/gitops/issues/42/comments":
			_ = json.NewEncoder(w).Encode(comments)
		case r.Method == http.MethodPost && r.URL.Path == "/repos/acme/gitops/issues/42/comments":
			methodUsed = http.MethodPost
			var body map[string]string
			require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
			comments = append(comments, map[string]any{"id": 99, "body": body["body"]})
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id": 99}`))
		case r.Method == http.MethodPatch && r.URL.Path == "/repos/acme/gitops/issues/comments/99":
			methodUsed = http.MethodPatch
			var body map[string]string
			require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
			comments[0]["body"] = body["body"]
			_, _ = w.Write([]byte(`{"id": 99}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	cli := NewGitHubClient(srv.URL, "gh-token")
	files, err := cli.ListPRFiles(context.Background(), "acme/gitops", 42)
	require.NoError(t, err)
	assert.Equal(t, []string{"apps/checkout/deploy.yaml", "README.md"}, files)

	// First upsert posts a new comment.
	id, err := cli.UpsertComment(context.Background(), "acme/gitops", 42, CommentMarker+"\nfirst")
	require.NoError(t, err)
	assert.Equal(t, int64(99), id)
	assert.Equal(t, http.MethodPost, methodUsed)

	// Second upsert patches the existing comment in place.
	id, err = cli.UpsertComment(context.Background(), "acme/gitops", 42, CommentMarker+"\nsecond")
	require.NoError(t, err)
	assert.Equal(t, int64(99), id)
	assert.Equal(t, http.MethodPatch, methodUsed)
	assert.Equal(t, CommentMarker+"\nsecond", comments[0]["body"])
}
