package testutil

import (
	"database/sql"
	"os"
	"testing"

	"github.com/naiba/bonds/internal/database"
	"gorm.io/gorm"
)

func TestPostgresFixtureIsolation(t *testing.T) {
	if os.Getenv(PostgresDSNEnv) == "" {
		t.Skip("requires PostgreSQL")
	}

	first := SetupTestDB(t)
	// Count the catalog transactions, not elapsed time on a shared runner.
	var tables, transactions int
	err := first.Raw(`SELECT count(*), count(DISTINCT xmin::text) FROM pg_class
		WHERE relnamespace = current_schema()::regnamespace AND relkind = 'r'`).Row().Scan(&tables, &transactions)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("%d tables created in %d transactions", tables, transactions)
	if tables < len(database.AllModels()) || transactions != 1 {
		t.Errorf("expected all fixture tables in a single transaction")
	}

	insert := func(t *testing.T, db *gorm.DB, account string) {
		t.Helper()
		var id int
		if err := db.Raw("INSERT INTO genders (account_id) VALUES (?) RETURNING id", account).Row().Scan(&id); err != nil || id != 1 {
			t.Fatalf("first gender ID = %d, error = %v", id, err)
		}
	}
	insert(t, first, "first")
	var pool *sql.DB
	var schema string
	t.Run("concurrent fixture", func(t *testing.T) {
		second := SetupConcurrentTestDB(t)
		var err error
		pool, err = second.DB()
		if err != nil {
			t.Fatal(err)
		}
		if err := second.Raw("SELECT current_schema()").Row().Scan(&schema); err != nil {
			t.Fatal(err)
		}
		insert(t, second, "second")
		tx := second.Begin()
		defer tx.Rollback()
		if err := tx.Exec("DELETE FROM genders").Error; err != nil {
			t.Fatal(err)
		}
		var account string
		if err := second.Raw("SELECT account_id FROM genders").Row().Scan(&account); err != nil || account != "second" {
			t.Fatalf("independent connection read %q, error = %v", account, err)
		}
	})
	if pool == nil || pool.Stats().OpenConnections != 0 || pool.Ping() == nil {
		t.Fatal("fixture pool still open after cleanup")
	}
	var dropped bool
	var account string
	if err := first.Raw("SELECT to_regnamespace(?) IS NULL, account_id FROM genders", schema).Row().Scan(&dropped, &account); err != nil || !dropped || account != "first" {
		t.Fatalf("schema dropped = %t, surviving account = %q, error = %v", dropped, account, err)
	}
}
