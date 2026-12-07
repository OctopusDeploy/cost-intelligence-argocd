package main

import (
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

	outPath := filepath.Join(t.TempDir(), "outputs")
	err := writeOutputs(outPath, prcost.Result{
		MonthlyChange: 83.9,
		AppsEstimated: 2,
		CommentID:     1234,
	})
	require.NoError(t, err)

	raw, err := os.ReadFile(outPath)
	require.NoError(t, err)
	assert.Equal(t, "monthly-change=83.90\napps-estimated=2\ncomment-id=1234\n", string(raw))
}
