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
