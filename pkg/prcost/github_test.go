package prcost

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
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

// Two runs for one PR can both find no comment and both post one. Each run then keeps the oldest
// managed comment, writes its body there and deletes the others, so the PR ends with one comment.
func TestGitHubClient_UpsertCommentRemovesADuplicateFromAConcurrentRun(t *testing.T) {
	t.Parallel()

	bot := map[string]string{"login": "github-actions[bot]"}
	comments := map[int64]map[string]any{}
	var deleted []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/user":
			w.WriteHeader(http.StatusForbidden)
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/gitops/issues/42/comments":
			list := []map[string]any{}
			for _, id := range []int64{100, 101} {
				if c, ok := comments[id]; ok {
					list = append(list, c)
				}
			}
			_ = json.NewEncoder(w).Encode(list)
		case r.Method == http.MethodPost && r.URL.Path == "/repos/acme/gitops/issues/42/comments":
			var body map[string]string
			require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
			// The other run posted first, after this run found nothing.
			comments[100] = map[string]any{"id": 100, "body": CommentMarker + "\nother run", "user": bot}
			comments[101] = map[string]any{"id": 101, "body": body["body"], "user": bot}
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id": 101}`))
		case r.Method == http.MethodPatch && r.URL.Path == "/repos/acme/gitops/issues/comments/100":
			var body map[string]string
			require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
			comments[100]["body"] = body["body"]
			_, _ = w.Write([]byte(`{"id": 100}`))
		case r.Method == http.MethodDelete && r.URL.Path == "/repos/acme/gitops/issues/comments/101":
			deleted = append(deleted, "101")
			delete(comments, 101)
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	cli := NewGitHubClient(srv.URL, "gh-token", "")
	id, err := cli.UpsertComment(context.Background(), "acme/gitops", 42, CommentMarker+"\nthis run")
	require.NoError(t, err)
	assert.Equal(t, int64(100), id)
	assert.Equal(t, []string{"101"}, deleted)
	require.Len(t, comments, 1)
	assert.Equal(t, CommentMarker+"\nthis run", comments[100]["body"])
}

// When both runs remove the same duplicate, the second delete finds it gone. That is not an error.
func TestGitHubClient_UpsertCommentToleratesADuplicateAlreadyRemoved(t *testing.T) {
	t.Parallel()

	bot := map[string]string{"login": "github-actions[bot]"}
	posted := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/user":
			w.WriteHeader(http.StatusForbidden)
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/gitops/issues/42/comments":
			if !posted {
				_, _ = w.Write([]byte(`[]`))
				return
			}
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"id": 100, "body": CommentMarker, "user": bot},
				{"id": 101, "body": CommentMarker, "user": bot},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/repos/acme/gitops/issues/42/comments":
			posted = true
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id": 101}`))
		case r.Method == http.MethodPatch && r.URL.Path == "/repos/acme/gitops/issues/comments/100":
			_, _ = w.Write([]byte(`{"id": 100}`))
		case r.Method == http.MethodDelete && r.URL.Path == "/repos/acme/gitops/issues/comments/101":
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message": "Not Found"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	id, err := NewGitHubClient(srv.URL, "gh-token", "").UpsertComment(context.Background(), "acme/gitops", 42, CommentMarker)
	require.NoError(t, err)
	assert.Equal(t, int64(100), id)
}

// A duplicate that an earlier pair of runs left behind (each saw only its own comment) is removed
// by the next run, which updates the oldest comment.
func TestGitHubClient_UpsertCommentRemovesAnExistingDuplicate(t *testing.T) {
	t.Parallel()

	bot := map[string]string{"login": "github-actions[bot]"}
	var patched, deleted []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/user":
			w.WriteHeader(http.StatusForbidden)
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/gitops/issues/42/comments":
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"id": 100, "body": CommentMarker, "user": bot},
				{"id": 150, "body": "quoting " + CommentMarker, "user": map[string]string{"login": "alice"}},
				{"id": 101, "body": CommentMarker, "user": bot},
			})
		case r.Method == http.MethodPatch:
			patched = append(patched, r.URL.Path)
			_, _ = w.Write([]byte(`{"id": 100}`))
		case r.Method == http.MethodDelete:
			deleted = append(deleted, r.URL.Path)
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	id, err := NewGitHubClient(srv.URL, "gh-token", "").UpsertComment(context.Background(), "acme/gitops", 42, CommentMarker+"\nnew")
	require.NoError(t, err)
	assert.Equal(t, int64(100), id)
	assert.Equal(t, []string{"/repos/acme/gitops/issues/comments/100"}, patched)
	assert.Equal(t, []string{"/repos/acme/gitops/issues/comments/101"}, deleted)
}

// Removing duplicates is best effort: once the comment is posted, a failure to list or delete is
// logged and does not fail the run.
func TestGitHubClient_UpsertCommentCleanupFailureDoesNotFailTheRun(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name     string
		listFail bool
		delFail  bool
		wantID   int64
	}{
		{name: "list after posting fails", listFail: true, wantID: 101},
		{name: "deleting a duplicate fails", delFail: true, wantID: 101},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			bot := map[string]string{"login": "github-actions[bot]"}
			posted := false
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.Method == http.MethodGet && r.URL.Path == "/user":
					w.WriteHeader(http.StatusForbidden)
				case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/gitops/issues/42/comments":
					switch {
					case !posted:
						_, _ = w.Write([]byte(`[]`))
					case tc.listFail:
						w.WriteHeader(http.StatusBadGateway)
					default:
						_ = json.NewEncoder(w).Encode([]map[string]any{
							{"id": 101, "body": CommentMarker, "user": bot},
							{"id": 102, "body": CommentMarker, "user": bot},
						})
					}
				case r.Method == http.MethodPost:
					posted = true
					w.WriteHeader(http.StatusCreated)
					_, _ = w.Write([]byte(`{"id": 101}`))
				case r.Method == http.MethodDelete && tc.delFail:
					w.WriteHeader(http.StatusInternalServerError)
				case r.Method == http.MethodDelete:
					w.WriteHeader(http.StatusNoContent)
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer srv.Close()

			cli := NewGitHubClient(srv.URL, "gh-token", "")
			var logged []string
			cli.Logf = func(format string, _ ...any) { logged = append(logged, format) }
			id, err := cli.UpsertComment(context.Background(), "acme/gitops", 42, CommentMarker)
			require.NoError(t, err)
			assert.Equal(t, tc.wantID, id)
			assert.NotEmpty(t, logged)
		})
	}
}

// fullPullRequest answers GitHub's file list with full pages of 100 files up to its cap of 3,000, and
// the pull request itself with changedFiles and head.
func fullPullRequest(t *testing.T, changedFiles int, head string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/repos/acme/gitops/pulls/42/files":
			page, _ := strconv.Atoi(r.URL.Query().Get("page"))
			batch := []map[string]string{}
			for i := range 100 {
				if n := (page-1)*100 + i; n < min(changedFiles, 3000) {
					batch = append(batch, map[string]string{"filename": fmt.Sprintf("apps/f%d.yaml", n)})
				}
			}
			_ = json.NewEncoder(w).Encode(batch)
		case "/repos/acme/gitops/pulls/42":
			_ = json.NewEncoder(w).Encode(map[string]any{"changed_files": changedFiles, "head": map[string]string{"sha": head}})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestGitHubClient_ListPRFilesFailsWhenGitHubCannotListThemAll(t *testing.T) {
	t.Parallel()

	files, err := NewGitHubClient(fullPullRequest(t, 3000, "bbbbbbb").URL, "gh-token", "").ListPRFiles(context.Background(), "acme/gitops", 42)
	require.NoError(t, err, "exactly 3,000 files are all listed")
	assert.Len(t, files, 3000)

	_, err = NewGitHubClient(fullPullRequest(t, 3500, "bbbbbbb").URL, "gh-token", "").ListPRFiles(context.Background(), "acme/gitops", 42)
	require.Error(t, err, "a list cut short could miss an application's files and report no change")
	assert.Contains(t, err.Error(), "3000 of its 3500 changed files")
}

func TestGitHubClient_HeadIsCurrent(t *testing.T) {
	t.Parallel()

	cli := NewGitHubClient(fullPullRequest(t, 1, "bbbbbbb").URL, "gh-token", "")

	current, err := cli.HeadIsCurrent(context.Background(), "acme/gitops", 42, "bbbbbbb")
	require.NoError(t, err)
	assert.True(t, current)

	current, err = cli.HeadIsCurrent(context.Background(), "acme/gitops", 42, "aaaaaaa")
	require.NoError(t, err)
	assert.False(t, current, "a newer commit was pushed since the run started")
}

// A test server closes the idle connections of http.DefaultTransport when it shuts down, so a
// client sharing that transport can lose a request to another test's cleanup.
func TestNewGitHubClient_HasItsOwnTransport(t *testing.T) {
	t.Parallel()
	transport, ok := NewGitHubClient("", "gh-token", "").httpClient.Transport.(*http.Transport)
	require.True(t, ok, "the client has no transport of its own")
	assert.NotSame(t, http.DefaultTransport, transport)
	assert.NotNil(t, transport.Proxy, "the runner's proxy settings still apply")
}
