package services

import (
	"net/url"
	"os"
	"testing"

	"github.com/naiba/bonds/internal/testutil"
)

func TestMain(m *testing.M) {
	os.Exit(testutil.RunWithPostgresTemplate(m))
}

func TestPostgresServiceFixtures(t *testing.T) {
	dsn := os.Getenv(testutil.PostgresDSNEnv)
	if dsn == "" {
		t.Skip("requires PostgreSQL")
	}
	first := testutil.SetupTestDB(t)
	var name string
	var canCreate bool
	if err := first.Raw("SELECT current_database(), rolcreatedb OR rolsuper FROM pg_roles WHERE rolname = current_user").Row().Scan(&name, &canCreate); err != nil {
		t.Fatal(err)
	}
	uri, err := url.Parse(dsn)
	copyExpected := err == nil && canCreate && (uri.Scheme == "postgres" || uri.Scheme == "postgresql") &&
		!uri.Query().Has("dbname") && !uri.Query().Has("service") && !uri.Query().Has("search_path")
	if err := first.Exec("INSERT INTO genders (account_id) VALUES ('parent')").Error; err != nil {
		t.Fatal(err)
	}
	if err := first.Exec("CREATE TABLE fixture_edits (id serial PRIMARY KEY)").Error; err != nil {
		t.Fatal(err)
	}
	var other, schema string
	t.Run("fresh copy", func(t *testing.T) {
		second := testutil.SetupConcurrentTestDB(t)
		var untouched bool
		var markers int
		if err := second.Raw(`SELECT current_database(), current_schema(), to_regclass('fixture_edits') IS NULL,
   count(*) FROM data_migrations WHERE name IN ('calendar_publication_and_reminders', 'explicit_birthdate_types')`).Row().Scan(&other, &schema, &untouched, &markers); err != nil {
			t.Fatal(err)
		}
		if (name != other) != copyExpected || !untouched || markers != 2 {
			t.Fatalf("expected independent fixtures, same database=%t clean=%t migration markers=%d", name == other, untouched, markers)
		}
		var id int
		if err := second.Raw("INSERT INTO genders (account_id) VALUES ('child') RETURNING id").Row().Scan(&id); err != nil || id != 1 {
			t.Fatalf("fresh gender sequence returned %d, err=%v", id, err)
		}
		t.Logf("separate database=%t, migration markers=%d, first ID=%d", name != other, markers, id)
	})
	var dropped, intact bool
	gone, key := "NOT EXISTS(SELECT FROM pg_database WHERE datname = ?)", other
	if !copyExpected {
		gone, key = "to_regnamespace(?) IS NULL", schema
	}
	if err := first.Raw("SELECT "+gone+", to_regclass('fixture_edits') IS NOT NULL AND (SELECT account_id FROM genders) = 'parent'", key).Row().Scan(&dropped, &intact); err != nil || !dropped || !intact {
		t.Fatalf("child fixture dropped=%t parent intact=%t err=%v", dropped, intact, err)
	}
}
