package storage

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"log"
	"strconv"
	"strings"

	"github.com/golang-migrate/migrate/v4"
	"github.com/golang-migrate/migrate/v4/database/postgres"
	"github.com/golang-migrate/migrate/v4/source/iofs"
)

//go:embed migrations/*.sql
var migrationsFS embed.FS

// migrationLockName is the advisory lock replicas hold while they check the schema version and migrate.
// golang-migrate takes its own lock only inside Up, so without this one a replica reading the version
// could see another replica's migration half done (dirty), or a newer replica could move the schema
// between the read and Up.
const migrationLockName = "migrations"

// runMigrations applies all pending up-migrations embedded in the binary.
// It is idempotent — re-running on an already-migrated database is a no-op. Replicas starting together
// take turns: each one checks the version and migrates while holding the migration lock.
func runMigrations(ctx context.Context, db *sql.DB) error {
	release, err := acquireLock(ctx, db, migrationLockName)
	if err != nil {
		return err
	}
	defer release()

	// The migrator keeps its connection until closed, so it gets one this function owns and returns
	// to the pool, rather than a connection the pool never sees again.
	conn, err := db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("taking a connection to migrate on: %w", err)
	}
	m, err := newMigrator(ctx, conn)
	if err != nil {
		_ = conn.Close()
		return err
	}
	defer func() {
		// Closing the migrator closes the source and the connection, never the pool: the driver is
		// built from a connection, not from the *sql.DB.
		_, _ = m.Close()
	}()

	ahead, err := aheadOfBinary(m)
	if err != nil {
		return err
	}
	if ahead {
		return nil
	}

	if err := m.Up(); err != nil && !errors.Is(err, migrate.ErrNoChange) {
		return fmt.Errorf("applying migrations: %w", err)
	}

	return nil
}

// aheadOfBinary reports whether a newer release migrated the database past every migration this binary
// knows. golang-migrate fails on that ("no migration found for version N"), which would stop a rolled-back
// release from starting. Releases keep migrations additive for one release, so the older code still works
// on the newer schema; the schema is left alone. A dirty database stays an error: a half-applied
// migration is never hidden.
func aheadOfBinary(m *migrate.Migrate) (bool, error) {
	version, dirty, err := m.Version()
	if errors.Is(err, migrate.ErrNilVersion) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("reading schema version: %w", err)
	}
	if dirty {
		return false, fmt.Errorf("database is dirty at schema version %d: a migration did not finish, fix it by hand before starting", version)
	}
	latest, err := latestMigrationVersion()
	if err != nil {
		return false, err
	}
	if version <= latest {
		return false, nil
	}
	log.Printf("Database schema is at version %d, newer than the %d this release knows: a newer release migrated it. Starting without migrating; roll forward to that release to use its features.", version, latest)
	return true, nil
}

// latestMigrationVersion is the highest migration number embedded in the binary.
func latestMigrationVersion() (uint, error) {
	entries, err := migrationsFS.ReadDir("migrations")
	if err != nil {
		return 0, fmt.Errorf("reading embedded migrations: %w", err)
	}
	var latest uint64
	for _, e := range entries {
		prefix, _, ok := strings.Cut(e.Name(), "_")
		if !ok {
			continue
		}
		n, err := strconv.ParseUint(prefix, 10, 32)
		if err != nil {
			return 0, fmt.Errorf("migration %q has no numeric prefix: %w", e.Name(), err)
		}
		latest = max(latest, n)
	}
	return uint(latest), nil
}

// newMigrator returns a migrator over the migrations embedded in the binary, running on conn.
// Closing the migrator closes conn but not the pool it came from.
func newMigrator(ctx context.Context, conn *sql.Conn) (*migrate.Migrate, error) {
	src, err := iofs.New(migrationsFS, "migrations")
	if err != nil {
		return nil, fmt.Errorf("creating migration source: %w", err)
	}

	driver, err := postgres.WithConnection(ctx, conn, &postgres.Config{})
	if err != nil {
		return nil, fmt.Errorf("creating postgres migration driver: %w", err)
	}

	m, err := migrate.NewWithInstance("iofs", src, "postgres", driver)
	if err != nil {
		return nil, fmt.Errorf("creating migrator: %w", err)
	}
	return m, nil
}
