package prcost

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"strings"
)

const (
	defaultGitHubAPIURL  = "https://api.github.com"
	defaultCommentAuthor = "github-actions[bot]"
	maxGitHubPages       = 30
)

// PullRequestEvent holds the fields the Action reads from GITHUB_EVENT_PATH.
type PullRequestEvent struct {
	RepoFullName     string
	Number           int
	BaseSHA          string
	HeadSHA          string
	BaseRepoFullName string
	HeadRepoFullName string
	// AuthorLogin is the pull request's author, SenderLogin the user whose action triggered the run
	// (the event's sender, which GitHub also sets as GITHUB_ACTOR).
	AuthorLogin string
	SenderLogin string
}

// dependabotLogin is the account Dependabot opens and updates pull requests as.
const dependabotLogin = "dependabot[bot]"

// IsFork reports whether the pull request originates from a fork repository.
func (e PullRequestEvent) IsFork() bool {
	return e.HeadRepoFullName == "" || !strings.EqualFold(e.HeadRepoFullName, e.BaseRepoFullName)
}

// SkipReason returns why the pull request is not estimated, or "" when it is. GitHub withholds
// repository secrets from pull requests opened from forks and from runs Dependabot triggers, so the
// Argo CD token is empty there.
func (e PullRequestEvent) SkipReason() string {
	switch {
	case e.IsFork():
		return "from a fork"
	case e.AuthorLogin == dependabotLogin || e.SenderLogin == dependabotLogin:
		return "opened by Dependabot"
	default:
		return ""
	}
}

// ParsePullRequestEvent reads and parses a GitHub Actions pull_request webhook payload file.
func ParsePullRequestEvent(path string) (PullRequestEvent, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return PullRequestEvent{}, fmt.Errorf("read GitHub event file: %w", err)
	}
	var payload struct {
		PullRequest *struct {
			Number int `json:"number"`
			User   struct {
				Login string `json:"login"`
			} `json:"user"`
			Base struct {
				SHA  string `json:"sha"`
				Repo *struct {
					FullName string `json:"full_name"`
				} `json:"repo"`
			} `json:"base"`
			Head struct {
				SHA  string `json:"sha"`
				Repo *struct {
					FullName string `json:"full_name"`
				} `json:"repo"`
			} `json:"head"`
		} `json:"pull_request"`
		Repository struct {
			FullName string `json:"full_name"`
		} `json:"repository"`
		Sender struct {
			Login string `json:"login"`
		} `json:"sender"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return PullRequestEvent{}, fmt.Errorf("parse GitHub event JSON: %w", err)
	}
	if payload.PullRequest == nil {
		return PullRequestEvent{}, errors.New("GitHub event does not contain a pull_request payload")
	}
	pr := payload.PullRequest
	if pr.Number <= 0 || pr.Base.SHA == "" || pr.Head.SHA == "" {
		return PullRequestEvent{}, errors.New("pull_request payload is missing number or base/head SHA")
	}
	ev := PullRequestEvent{
		RepoFullName: payload.Repository.FullName,
		Number:       pr.Number,
		BaseSHA:      pr.Base.SHA,
		HeadSHA:      pr.Head.SHA,
		AuthorLogin:  pr.User.Login,
		SenderLogin:  payload.Sender.Login,
	}
	if pr.Base.Repo != nil {
		ev.BaseRepoFullName = pr.Base.Repo.FullName
	}
	if pr.Head.Repo != nil {
		ev.HeadRepoFullName = pr.Head.Repo.FullName
	}
	if ev.RepoFullName == "" {
		ev.RepoFullName = ev.BaseRepoFullName
	}
	if ev.RepoFullName == "" {
		return PullRequestEvent{}, errors.New("GitHub event is missing repository full_name")
	}
	return ev, nil
}

// GitHubClient talks to the GitHub REST API to list PR files and upsert the cost comment.
type GitHubClient struct {
	apiURL        string
	token         string
	commentAuthor string
	httpClient    *http.Client
	// Logf, when set, receives failures to remove duplicate comments, which never fail a run.
	Logf func(format string, args ...any)
}

// NewGitHubClient constructs a GitHubClient targeting apiURL (defaults to https://api.github.com).
// commentAuthor, when non-empty, specifies the GitHub login expected to own managed PR comments
// (for custom GitHub App installation tokens whose /user endpoint returns 403).
func NewGitHubClient(apiURL, token, commentAuthor string) *GitHubClient {
	return &GitHubClient{
		apiURL:        strings.TrimRight(cmp.Or(strings.TrimSpace(apiURL), defaultGitHubAPIURL), "/"),
		token:         token,
		commentAuthor: strings.TrimSpace(commentAuthor),
		// Its own transport, like the Argo CD client: nothing else closes its connections.
		httpClient: &http.Client{
			Timeout:   defaultHTTPTimeout,
			Transport: http.DefaultTransport.(*http.Transport).Clone(),
		},
	}
}

// ListPRFiles returns the list of file paths modified in a pull request, including both the new
// and previous paths for renamed files so removed workloads are still matched.
func (c *GitHubClient) ListPRFiles(ctx context.Context, repo string, prNumber int) ([]string, error) {
	var files []string
	listed := 0
	lastFull := false
	for page := 1; page <= maxGitHubPages; page++ {
		endpoint := fmt.Sprintf("%s/repos/%s/pulls/%d/files?per_page=100&page=%d", c.apiURL, repo, prNumber, page)
		var batch []struct {
			Filename         string `json:"filename"`
			PreviousFilename string `json:"previous_filename"`
		}
		if err := c.doJSON(ctx, http.MethodGet, endpoint, nil, &batch); err != nil {
			return nil, err
		}
		for _, f := range batch {
			if f.Filename != "" {
				files = append(files, f.Filename)
				listed++
			}
			if f.PreviousFilename != "" && f.PreviousFilename != f.Filename {
				files = append(files, f.PreviousFilename)
			}
		}
		lastFull = len(batch) == 100
		if !lastFull {
			break
		}
	}
	if lastFull {
		// GitHub lists at most 3,000 files of a pull request. An application whose files were left out
		// would be reported as unchanged, so a list cut short fails the run instead.
		pr, err := c.pullRequest(ctx, repo, prNumber)
		if err != nil {
			return nil, err
		}
		if pr.ChangedFiles > listed {
			return nil, fmt.Errorf("GitHub lists only %d of its %d changed files, so applications could be missed", listed, pr.ChangedFiles)
		}
	}
	return files, nil
}

// HeadIsCurrent reports whether sha is still the pull request's head commit on GitHub, so a run for an
// older commit does not overwrite the comment of the run for a newer one.
func (c *GitHubClient) HeadIsCurrent(ctx context.Context, repo string, prNumber int, sha string) (bool, error) {
	pr, err := c.pullRequest(ctx, repo, prNumber)
	if err != nil {
		return false, err
	}
	return pr.Head.SHA == sha, nil
}

type pullRequestState struct {
	ChangedFiles int `json:"changed_files"`
	Head         struct {
		SHA string `json:"sha"`
	} `json:"head"`
}

func (c *GitHubClient) pullRequest(ctx context.Context, repo string, prNumber int) (pullRequestState, error) {
	var pr pullRequestState
	endpoint := fmt.Sprintf("%s/repos/%s/pulls/%d", c.apiURL, repo, prNumber)
	if err := c.doJSON(ctx, http.MethodGet, endpoint, nil, &pr); err != nil {
		return pullRequestState{}, err
	}
	return pr, nil
}

// MergeBase resolves the common ancestor commit SHA between baseSHA and headSHA so base manifests
// reflect the PR's actual diff rather than unrelated commits on the target branch.
func (c *GitHubClient) MergeBase(ctx context.Context, repo, baseSHA, headSHA string) (string, error) {
	endpoint := fmt.Sprintf("%s/repos/%s/compare/%s...%s", c.apiURL, repo, baseSHA, headSHA)
	var resp struct {
		MergeBaseCommit struct {
			SHA string `json:"sha"`
		} `json:"merge_base_commit"`
	}
	if err := c.doJSON(ctx, http.MethodGet, endpoint, nil, &resp); err != nil {
		return "", err
	}
	if resp.MergeBaseCommit.SHA == "" {
		return baseSHA, nil
	}
	return resp.MergeBaseCommit.SHA, nil
}

// resolveCommentAuthor resolves the login that owns comments created with c.token. If an explicit
// commentAuthor was configured (for custom GitHub App tokens), it is used directly; otherwise /user
// is queried and HTTP 403 falls back to github-actions[bot].
func (c *GitHubClient) resolveCommentAuthor(ctx context.Context) (string, error) {
	if c.commentAuthor != "" {
		return c.commentAuthor, nil
	}
	var user struct {
		Login string `json:"login"`
	}
	status, err := c.doJSONWithStatus(ctx, http.MethodGet, c.apiURL+"/user", nil, &user)
	if err != nil {
		if status == http.StatusForbidden {
			return defaultCommentAuthor, nil
		}
		return "", err
	}
	return cmp.Or(user.Login, defaultCommentAuthor), nil
}

// FindComment returns the ID of the oldest PR comment authored by this Action's token identity
// containing CommentMarker, or (0, false, nil).
func (c *GitHubClient) FindComment(ctx context.Context, repo string, prNumber int) (int64, bool, error) {
	ids, err := c.managedComments(ctx, repo, prNumber)
	if err != nil || len(ids) == 0 {
		return 0, false, err
	}
	return ids[0], true, nil
}

// managedComments returns the IDs of every PR comment authored by this Action's token identity and
// containing CommentMarker, oldest first.
func (c *GitHubClient) managedComments(ctx context.Context, repo string, prNumber int) ([]int64, error) {
	author, err := c.resolveCommentAuthor(ctx)
	if err != nil {
		return nil, err
	}
	var ids []int64
	for page := 1; page <= maxGitHubPages; page++ {
		endpoint := fmt.Sprintf("%s/repos/%s/issues/%d/comments?per_page=100&page=%d", c.apiURL, repo, prNumber, page)
		var batch []struct {
			ID   int64  `json:"id"`
			Body string `json:"body"`
			User struct {
				Login string `json:"login"`
			} `json:"user"`
		}
		if err := c.doJSON(ctx, http.MethodGet, endpoint, nil, &batch); err != nil {
			return nil, err
		}
		for _, comment := range batch {
			if strings.EqualFold(comment.User.Login, author) && strings.Contains(comment.Body, CommentMarker) {
				ids = append(ids, comment.ID)
			}
		}
		if len(batch) < 100 {
			break
		}
	}
	slices.Sort(ids)
	return ids, nil
}

// UpsertComment updates the oldest Cost Intelligence PR comment if one exists, or posts a new one.
// It then removes any other managed comment: two runs for one pull request can both find none and
// both post one. Each run keeps the oldest, so both end on the same comment, and a duplicate left by
// runs that missed each other is removed by the next run. Removal is best effort: once the comment is
// written, a failure to remove a duplicate is logged and does not fail the run.
func (c *GitHubClient) UpsertComment(ctx context.Context, repo string, prNumber int, body string) (int64, error) {
	ids, err := c.managedComments(ctx, repo, prNumber)
	if err != nil {
		return 0, err
	}
	payload := struct {
		Body string `json:"body"`
	}{Body: body}
	if len(ids) > 0 {
		if err := c.patchComment(ctx, repo, ids[0], payload); err != nil {
			return 0, err
		}
		c.deleteComments(ctx, repo, ids[1:])
		return ids[0], nil
	}
	var resp struct {
		ID int64 `json:"id"`
	}
	endpoint := fmt.Sprintf("%s/repos/%s/issues/%d/comments", c.apiURL, repo, prNumber)
	if err := c.doJSON(ctx, http.MethodPost, endpoint, payload, &resp); err != nil {
		return 0, err
	}
	ids, err = c.managedComments(ctx, repo, prNumber)
	if err != nil {
		c.logf("Could not check pull request #%d for duplicate cost comments: %v", prNumber, err)
		return resp.ID, nil
	}
	if len(ids) < 2 {
		return resp.ID, nil
	}
	keep := ids[0]
	if keep != resp.ID {
		if err := c.patchComment(ctx, repo, keep, payload); err != nil {
			c.logf("Could not update the oldest cost comment %d: %v", keep, err)
			return resp.ID, nil
		}
	}
	c.deleteComments(ctx, repo, ids[1:])
	return keep, nil
}

func (c *GitHubClient) patchComment(ctx context.Context, repo string, id int64, payload any) error {
	endpoint := fmt.Sprintf("%s/repos/%s/issues/comments/%d", c.apiURL, repo, id)
	return c.doJSON(ctx, http.MethodPatch, endpoint, payload, nil)
}

// deleteComments removes duplicate managed comments. One another run already deleted is not an error;
// any other failure is logged.
func (c *GitHubClient) deleteComments(ctx context.Context, repo string, ids []int64) {
	for _, id := range ids {
		endpoint := fmt.Sprintf("%s/repos/%s/issues/comments/%d", c.apiURL, repo, id)
		if status, err := c.doJSONWithStatus(ctx, http.MethodDelete, endpoint, nil, nil); err != nil && status != http.StatusNotFound {
			c.logf("Could not delete duplicate cost comment %d: %v", id, err)
		}
	}
}

func (c *GitHubClient) logf(format string, args ...any) {
	if c.Logf != nil {
		c.Logf(format, args...)
	}
}

func (c *GitHubClient) doJSON(ctx context.Context, method, endpoint string, body, dst any) error {
	_, err := c.doJSONWithStatus(ctx, method, endpoint, body, dst)
	return err
}

func (c *GitHubClient) doJSONWithStatus(ctx context.Context, method, endpoint string, body, dst any) (int, error) {
	var bodyReader io.Reader = http.NoBody
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return 0, fmt.Errorf("encode GitHub request: %w", err)
		}
		bodyReader = bytes.NewReader(encoded)
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, bodyReader)
	if err != nil {
		return 0, fmt.Errorf("create GitHub request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-Github-Api-Version", "2022-11-28")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return 0, err
	}
	defer func() { _ = resp.Body.Close() }()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxAPIRespBytes+1))
	if err != nil {
		return resp.StatusCode, fmt.Errorf("read GitHub response: %w", err)
	}
	if int64(len(raw)) > maxAPIRespBytes {
		return resp.StatusCode, fmt.Errorf("GitHub response exceeded %d bytes", maxAPIRespBytes)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return resp.StatusCode, fmt.Errorf("GitHub HTTP %d: %s", resp.StatusCode, extractAPIError(raw))
	}
	if dst != nil {
		if err := json.Unmarshal(raw, dst); err != nil {
			return resp.StatusCode, fmt.Errorf("decode GitHub response: %w", err)
		}
	}
	return resp.StatusCode, nil
}
