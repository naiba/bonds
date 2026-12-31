package testutil

import (
	"database/sql"
	"testing"
)

func TestSQLiteFixtureLifetime(t *testing.T) {
	for _, disableFK := range []bool{true, false} {
		var pool *sql.DB
		name := "with_foreign_keys"
		if disableFK {
			name = "without_foreign_keys"
		}
		t.Run(name, func(t *testing.T) {
			db := setupSQLiteTestDB(t, disableFK)
			var err error
			pool, err = db.DB()
			if err != nil {
				t.Fatal(err)
			}
			if err := pool.Ping(); err != nil {
				t.Fatal(err)
			}
		})
		if pool == nil {
			t.Fatal("missing fixture")
		}
		t.Logf("disable foreign keys=%t, open after cleanup=%d", disableFK, pool.Stats().OpenConnections)
		if pool.Stats().OpenConnections != 0 || pool.Ping() == nil {
			t.Error("the test retained a connection and its entire in-memory database")
		}
	}
}

func TestSQLiteFixtureIsolation(t *testing.T) {
	for _, disableFK := range []bool{false, true, false, true} {
		db := setupSQLiteTestDB(t, disableFK)
		var keys int
		if err := db.Raw("SELECT count(*) FROM pragma_foreign_key_list('contacts')").Scan(&keys).Error; err != nil || (keys == 0) != disableFK {
			t.Fatalf("disableFK=%t, contacts foreign keys=%d: %v", disableFK, keys, err)
		}
		for _, statement := range []string{
			"CREATE TABLE fixture_changes (payload BLOB)",
			"INSERT INTO fixture_changes VALUES (zeroblob(4194304))",
			"INSERT INTO contact_reminder_acceptances (delivery_id,contact_reminder_id) VALUES (1, 1)",
		} {
			if err := db.Exec(statement).Error; err != nil {
				t.Fatal(err)
			}
		}
	}
}
