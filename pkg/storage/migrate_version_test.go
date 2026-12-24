package storage

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLatestMigrationVersion_IsTheNumberOfContiguousUpMigrations(t *testing.T) {
	entries, err := migrationsFS.ReadDir("migrations")
	require.NoError(t, err)
	ups := 0
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".up.sql") {
			ups++
		}
	}

	got, err := latestMigrationVersion()

	require.NoError(t, err)
	assert.Equal(t, uint(ups), got, "migrations are numbered 1..N without gaps")
}

// golang-migrate sends a file as one request, which PostgreSQL runs as one transaction, and CREATE INDEX
// CONCURRENTLY cannot run in one: with a second statement in the file the build fails and leaves the
// database dirty. A migration that builds an index concurrently is therefore a file of its own.
func TestMigrations_AConcurrentIndexBuildIsTheOnlyStatementOfItsFile(t *testing.T) {
	entries, err := migrationsFS.ReadDir("migrations")
	require.NoError(t, err)
	found := 0
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".up.sql") {
			continue
		}
		body, err := migrationsFS.ReadFile("migrations/" + e.Name())
		require.NoError(t, err)
		var code []string
		for line := range strings.SplitSeq(string(body), "\n") {
			if line, _, _ = strings.Cut(line, "--"); strings.TrimSpace(line) != "" {
				code = append(code, line)
			}
		}
		var statements []string
		for s := range strings.SplitSeq(strings.Join(code, "\n"), ";") {
			if strings.TrimSpace(s) != "" {
				statements = append(statements, s)
			}
		}
		if !strings.Contains(strings.ToUpper(strings.Join(code, " ")), "CONCURRENTLY") {
			continue
		}
		found++
		assert.Len(t, statements, 1, "%s builds an index concurrently, so it holds nothing else", e.Name())
	}
	assert.Positive(t, found, "the cluster index is built concurrently")
}
