package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/OctopusDeploy/cost-intelligence-argocd/pkg/prcost"
)

func TestEnvInput(t *testing.T) {
	t.Setenv("INPUT_ARGOCD-URL", "https://argocd.example.com")
	assert.Equal(t, "https://argocd.example.com", envInput("argocd-url"))

	t.Setenv("INPUT_GITHUB_TOKEN", "tok-underscore")
	assert.Equal(t, "tok-underscore", envInput("github-token"))
}

func TestParseFiguresMode(t *testing.T) {
	t.Parallel()

	m, err := parseFiguresMode("")
	require.NoError(t, err)
	assert.Equal(t, prcost.FiguresFull, m)

	m, err = parseFiguresMode("change-only")
	require.NoError(t, err)
	assert.Equal(t, prcost.FiguresChangeOnly, m)

	_, err = parseFiguresMode("invalid")
	require.Error(t, err)
}

func TestWriteOutputs(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		res  prcost.Result
		want string
	}{
		{
			name: "complete",
			res:  prcost.Result{Status: prcost.StatusComplete, MonthlyChange: 83.9, AppsEstimated: 2, CommentID: 1234},
			want: "monthly-change=83.90\nestimate-status=complete\napps-estimated=2\ncomment-id=1234\n",
		},
		{
			name: "partial",
			res:  prcost.Result{Status: prcost.StatusPartial, MonthlyChange: 83.9, AppsEstimated: 1, CommentID: 1234},
			want: "monthly-change=83.90\nestimate-status=partial\napps-estimated=1\ncomment-id=1234\n",
		},
		{
			name: "nothing priced leaves monthly-change empty",
			res:  prcost.Result{Status: prcost.StatusNone, CommentID: 1234},
			want: "monthly-change=\nestimate-status=none\napps-estimated=0\ncomment-id=1234\n",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			outPath := filepath.Join(t.TempDir(), "outputs")
			require.NoError(t, writeOutputs(outPath, tt.res))
			raw, err := os.ReadFile(outPath)
			require.NoError(t, err)
			assert.Equal(t, tt.want, string(raw))
		})
	}
}

// TestExecute_SkipsBeforeRequiringSecrets: GitHub withholds repository secrets from pull requests
// opened from forks and by Dependabot, so both are skipped before any input is validated.
func TestExecute_SkipsBeforeRequiringSecrets(t *testing.T) {
	tests := map[string]struct {
		headRepo, author, sender string
	}{
		"fork":                 {headRepo: "fork/gitops", author: "contributor", sender: "contributor"},
		"Dependabot as author": {headRepo: "acme/gitops", author: "dependabot[bot]", sender: "dependabot[bot]"},
		"Dependabot as actor":  {headRepo: "acme/gitops", author: "octocat", sender: "dependabot[bot]"},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			eventPath := filepath.Join(dir, "event.json")
			require.NoError(t, os.WriteFile(eventPath, []byte(`{
				"repository": {"full_name": "acme/gitops"},
				"sender": {"login": "`+tc.sender+`"},
				"pull_request": {
					"number": 55,
					"user": {"login": "`+tc.author+`"},
					"base": {"sha": "aaaaaaa", "repo": {"full_name": "acme/gitops"}},
					"head": {"sha": "bbbbbbb", "repo": {"full_name": "`+tc.headRepo+`"}}
				}
			}`), 0o600))
			outPath := filepath.Join(dir, "output")

			t.Setenv("GITHUB_EVENT_PATH", eventPath)
			t.Setenv("GITHUB_OUTPUT", outPath)
			t.Setenv("INPUT_ARGOCD-URL", "")
			t.Setenv("INPUT_ARGOCD_URL", "")
			t.Setenv("INPUT_ARGOCD-TOKEN", "")
			t.Setenv("INPUT_ARGOCD_TOKEN", "")
			t.Setenv("INPUT_GITHUB-TOKEN", "")
			t.Setenv("INPUT_GITHUB_TOKEN", "")
			t.Setenv("GITHUB_TOKEN", "")

			require.NoError(t, execute(context.Background()))
			raw, err := os.ReadFile(outPath)
			require.NoError(t, err)
			assert.Equal(t, "monthly-change=\nestimate-status=skipped\napps-estimated=0\ncomment-id=0\n", string(raw))
		})
	}
}

func TestParseFailOn(t *testing.T) {
	t.Parallel()

	for raw, want := range map[string]failOn{
		"":        failOnNever,
		"never":   failOnNever,
		"none":    failOnNone,
		"partial": failOnPartial,
		"PARTIAL": failOnPartial,
	} {
		got, err := parseFailOn(raw)
		require.NoError(t, err, raw)
		assert.Equal(t, want, got, raw)
	}
	got, err := parseFailOn("  None ")
	require.NoError(t, err)
	assert.Equal(t, failOnNone, got, "surrounding whitespace is ignored")
	for _, raw := range []string{"complete", "skipped", "always", "true"} {
		_, err := parseFailOn(raw)
		require.Error(t, err, raw)
		assert.Contains(t, err.Error(), `"never", "none" or "partial"`)
	}
}

// TestFinish_FailOn: the step fails when the estimate is as bad as fail-on allows or worse, after the
// outputs are written so a later step with `if: always()` can still read them.
func TestFinish_FailOn(t *testing.T) {
	t.Parallel()

	tests := []struct {
		failOn failOn
		status prcost.EstimateStatus
		fails  bool
	}{
		{failOnNever, prcost.StatusNone, false},
		{failOnNever, prcost.StatusPartial, false},
		{failOnNone, prcost.StatusNone, true},
		{failOnNone, prcost.StatusPartial, false},
		{failOnNone, prcost.StatusComplete, false},
		{failOnPartial, prcost.StatusNone, true},
		{failOnPartial, prcost.StatusPartial, true},
		{failOnPartial, prcost.StatusComplete, false},
		// A pull request from a fork or Dependabot is not estimated by design, never a failure.
		{failOnPartial, prcost.StatusSkipped, false},
		{failOnNone, prcost.StatusSkipped, false},
	}
	for _, tt := range tests {
		t.Run(string(tt.failOn)+"/"+string(tt.status), func(t *testing.T) {
			t.Parallel()
			outPath := filepath.Join(t.TempDir(), "outputs")
			err := finish(outPath, prcost.Result{Status: tt.status, CommentID: 9}, tt.failOn)
			if tt.fails {
				require.Error(t, err)
				assert.Contains(t, err.Error(), string(tt.status))
			} else {
				require.NoError(t, err)
			}
			raw, readErr := os.ReadFile(outPath)
			require.NoError(t, readErr)
			assert.Contains(t, string(raw), "estimate-status="+string(tt.status)+"\n", "outputs are written either way")
		})
	}
}

// A run for a commit that is no longer the pull request's head posts nothing (comment ID 0); the run for
// the newer commit owns the result, so the older one must not turn the check red.
func TestFinish_SupersededRunNeverFails(t *testing.T) {
	t.Parallel()

	outPath := filepath.Join(t.TempDir(), "outputs")
	require.NoError(t, finish(outPath, prcost.Result{Status: prcost.StatusNone, CommentID: 0}, failOnPartial))
	raw, err := os.ReadFile(outPath)
	require.NoError(t, err)
	assert.Contains(t, string(raw), "estimate-status=none\n", "outputs are still written")
}

func TestExecute_RejectsInvalidFailOn(t *testing.T) {
	dir := t.TempDir()
	eventPath := filepath.Join(dir, "event.json")
	require.NoError(t, os.WriteFile(eventPath, []byte(`{
		"repository": {"full_name": "acme/gitops"},
		"sender": {"login": "octocat"},
		"pull_request": {
			"number": 55,
			"user": {"login": "octocat"},
			"base": {"sha": "aaaaaaa", "repo": {"full_name": "acme/gitops"}},
			"head": {"sha": "bbbbbbb", "repo": {"full_name": "acme/gitops"}}
		}
	}`), 0o600))
	t.Setenv("GITHUB_EVENT_PATH", eventPath)
	t.Setenv("GITHUB_OUTPUT", filepath.Join(dir, "output"))
	t.Setenv("INPUT_ARGOCD-URL", "https://argocd.invalid")
	t.Setenv("INPUT_ARGOCD-TOKEN", "token")
	t.Setenv("INPUT_GITHUB-TOKEN", "token")
	t.Setenv("INPUT_FAIL-ON", "sometimes")

	err := execute(context.Background())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid fail-on input")
}

// TestExecute_SkippedPullRequestIgnoresFailOn: a fork's pull request has no token to estimate with, so
// fail-on does not turn that into a failure.
func TestExecute_SkippedPullRequestIgnoresFailOn(t *testing.T) {
	dir := t.TempDir()
	eventPath := filepath.Join(dir, "event.json")
	require.NoError(t, os.WriteFile(eventPath, []byte(`{
		"repository": {"full_name": "acme/gitops"},
		"sender": {"login": "contributor"},
		"pull_request": {
			"number": 55,
			"user": {"login": "contributor"},
			"base": {"sha": "aaaaaaa", "repo": {"full_name": "acme/gitops"}},
			"head": {"sha": "bbbbbbb", "repo": {"full_name": "fork/gitops"}}
		}
	}`), 0o600))
	t.Setenv("GITHUB_EVENT_PATH", eventPath)
	t.Setenv("GITHUB_OUTPUT", filepath.Join(dir, "output"))
	t.Setenv("INPUT_FAIL-ON", "partial")

	require.NoError(t, execute(context.Background()))
}
