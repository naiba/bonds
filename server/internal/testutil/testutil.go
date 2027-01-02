package testutil

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/mattn/go-sqlite3"
	"github.com/naiba/bonds/internal/config"
	"github.com/naiba/bonds/internal/database"
	"gorm.io/driver/postgres"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// PostgresDSNEnv, when set, runs the suite against PostgreSQL instead of
// SQLite so dialect-specific behaviour is exercised on both databases the
// project supports. Each test gets a private schema or database, dropped on cleanup, so
// tests stay independent and can run in parallel.
const PostgresDSNEnv = "BONDS_TEST_POSTGRES_DSN"

var pgSchemaSeq atomic.Uint64

// SetupConcurrentTestDB allows a writer to commit during a read snapshot.
func SetupConcurrentTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	if os.Getenv(PostgresDSNEnv) != "" {
		return SetupTestDB(t)
	}
	// The :memory: fixture has a single connection. Use production WAL so
	// the move can commit on a second connection during a real read snapshot.
	db, err := database.Connect(&config.DatabaseConfig{Driver: "sqlite", DSN: filepath.Join(t.TempDir(), "calendar.db")}, false)
	if err != nil {
		t.Fatal(err)
	}
	pool, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pool.Close() })
	if err = database.AutoMigrate(db); err != nil {
		t.Fatal(err)
	}
	return db
}

func SetupTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	if dsn := os.Getenv(PostgresDSNEnv); dsn != "" {
		return setupPostgresTestDB(t, dsn)
	}
	return setupSQLiteTestDB(t, true)
}

// Without a database template, isolate tests using schemas on the supplied database.
func setupPostgresTestDB(t *testing.T, dsn string) *gorm.DB {
	t.Helper()
	if fixtureTemplate != nil && fixtureTemplate.dsn == dsn {
		return fixtureTemplate.clone(t)
	}
	schema := fmt.Sprintf("bonds_test_%d_%d", os.Getpid(), pgSchemaSeq.Add(1))
	admin, err := gorm.Open(postgres.Open(dsn), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("Failed to connect to PostgreSQL test database: %v", err)
	}
	if err := admin.Exec("CREATE SCHEMA " + schema).Error; err != nil {
		t.Fatalf("Failed to create test schema %s: %v", schema, err)
	}
	db, err := gorm.Open(postgres.Open(withSearchPath(dsn, schema)), &gorm.Config{
		Logger:                                   logger.Default.LogMode(logger.Silent),
		DisableForeignKeyConstraintWhenMigrating: true,
	})
	if err != nil {
		t.Fatalf("Failed to connect to test schema %s: %v", schema, err)
	}
	t.Cleanup(func() {
		admin.Exec("DROP SCHEMA IF EXISTS " + schema + " CASCADE")
		if sqlDB, err := db.DB(); err == nil {
			sqlDB.Close()
		}
		if sqlDB, err := admin.DB(); err == nil {
			sqlDB.Close()
		}
	})
	// Committing each table and index separately exhausts the PostgreSQL
	// suite's time budget. Commit all migrations together, then give tests
	// the pool so their own transactions and concurrent connections stay real.
	if err := db.Transaction(database.AutoMigrate); err != nil {
		t.Fatalf("Failed to migrate PostgreSQL test database: %v", err)
	}
	return db
}

// SetupTestDBWithFKConstraints creates a test DB with foreign-key constraints
// actually present in the schema and enforced. Use this for tests that need to
// catch FK violations (e.g. cascade-delete regressions). The default
// SetupTestDB strips FK constraints during migration, so `PRAGMA foreign_keys
// = ON` does nothing there — only this helper provides production-like FK
// behavior under SQLite.
func SetupTestDBWithFKConstraints(t *testing.T) *gorm.DB {
	t.Helper()
	db := setupSQLiteTestDB(t, false)
	if err := db.Exec("PRAGMA foreign_keys = ON").Error; err != nil {
		t.Fatalf("Failed to enable foreign keys: %v", err)
	}
	return db
}

// withSearchPath pins a DSN to one schema. libpq accepts two DSN spellings and
// they take parameters differently: a URL takes a query parameter, a
// keyword/value string takes another space-separated pair.
func withSearchPath(dsn, schema string) string {
	if strings.HasPrefix(dsn, "postgres://") || strings.HasPrefix(dsn, "postgresql://") {
		sep := "?"
		if strings.Contains(dsn, "?") {
			sep = "&"
		}
		return dsn + sep + "search_path=" + schema
	}
	return dsn + " search_path=" + schema
}

func setupSQLiteTestDB(t *testing.T, disableFKConstraintMigration bool) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{
		Logger:                                   logger.Default.LogMode(logger.Silent),
		DisableForeignKeyConstraintWhenMigrating: disableFKConstraintMigration,
	})
	if err != nil {
		t.Fatalf("Failed to connect to test database: %v", err)
	}
	// SQLite :memory: creates a separate database per connection.
	// Limit to 1 open connection so all queries hit the same in-memory DB.
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatalf("Failed to get underlying sql.DB: %v", err)
	}
	sqlDB.SetMaxOpenConns(1)
	// Each idle connection retains its entire in-memory schema and data.
	// Release it after this test and its subtests, not at package exit.
	t.Cleanup(func() { sqlDB.Close() })
	if err := initializeSQLiteFixture(db, sqlDB, disableFKConstraintMigration); err != nil {
		t.Fatalf("Failed to migrate test database: %v", err)
	}
	return db
}

// Building every table and index for every test can exhaust the service
// package timeout. Cache only the pristine migrated bytes, separately for
// each foreign-key mode. No test data, connection or GORM state is shared.
type sqliteFixture struct {
	sync.Mutex
	image []byte
}

var withConstraints, withoutConstraints sqliteFixture

// Copying an empty database bypasses AutoMigrate on this pool. Parse the
// models now so GORM completion channels are not bound to a synctest clock.
func parseFixtureModels(db *gorm.DB) error {
	for _, model := range database.AllModels() {
		if err := (&gorm.Statement{DB: db}).Parse(model); err != nil {
			return err
		}
	}
	return nil
}

func initializeSQLiteFixture(db *gorm.DB, pool *sql.DB, disableFK bool) error {
	fixture := &withConstraints
	if disableFK {
		fixture = &withoutConstraints
	}
	fixture.Lock()
	defer fixture.Unlock()
	if fixture.image == nil {
		if err := database.AutoMigrate(db); err != nil {
			return err
		}
	} else {
		if err := parseFixtureModels(db); err != nil {
			return err
		}
	}
	conn, err := pool.Conn(context.Background())
	if err != nil {
		return err
	}
	defer conn.Close()
	return conn.Raw(func(raw any) error {
		dest := raw.(*sqlite3.SQLiteConn)
		if fixture.image == nil {
			// System SQLite builds without serialization keep using the
			// freshly migrated connection and migrate again next time.
			fixture.image, _ = dest.Serialize("main")
			return nil
		}
		// Deserialize has a fixed size. Copy into the test's own growable
		// database so inserts and schema changes are unrestricted.
		source, err := (&sqlite3.SQLiteDriver{}).Open(":memory:")
		if err != nil {
			return err
		}
		defer source.Close()
		src := source.(*sqlite3.SQLiteConn)
		if err := src.Deserialize(fixture.image, "main"); err != nil {
			return err
		}
		backup, err := dest.Backup("main", src, "main")
		if err != nil {
			return err
		}
		done, err := backup.Step(-1)
		finishErr := backup.Finish()
		if err != nil {
			return err
		}
		if !done {
			return fmt.Errorf("incomplete SQLite fixture backup")
		}
		return finishErr
	})
}

func TestJWTConfig() *config.JWTConfig {
	return &config.JWTConfig{
		Secret:     "test-secret-key",
		ExpiryHrs:  24,
		RefreshHrs: 168,
	}
}
