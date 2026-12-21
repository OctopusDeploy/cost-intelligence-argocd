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
