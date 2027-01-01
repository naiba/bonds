package testutil

import (
	"fmt"
	"net/url"
	"os"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/naiba/bonds/internal/database"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

type postgresTemplate struct {
	admin *gorm.DB
	dsn   string
	uri   url.URL
	name  string
}

// Set only by TestMain before any tests start. Each package has its own process.
var fixtureTemplate *postgresTemplate

// RunWithPostgresTemplate avoids rebuilding every table and index thousands
// of times in the services suite. Only the pristine migration result is copied.
// Keep using schemas for roles without CREATEDB and DSNs we cannot retarget.
func RunWithPostgresTemplate(m *testing.M) (status int) {
	dsn := os.Getenv(PostgresDSNEnv)
	uri, err := url.Parse(dsn)
	if err != nil || (uri.Scheme != "postgres" && uri.Scheme != "postgresql") {
		return m.Run()
	}
	params := uri.Query()
	if params.Has("dbname") || params.Has("service") || params.Has("search_path") {
		return m.Run()
	}
	admin, err := gorm.Open(postgres.Open(dsn), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		panic("cannot open PostgreSQL test database")
	}
	pool, err := admin.DB()
	if err != nil {
		panic(err)
	}
	defer pool.Close()
	var allowed bool
	if err := admin.Raw("SELECT rolcreatedb OR rolsuper FROM pg_roles WHERE rolname = current_user").Row().Scan(&allowed); err != nil {
		panic(err)
	}
	if !allowed {
		return m.Run()
	}
	// A killed test process can leave its template behind. Never reuse or
	// drop a previous run's database, even if a container reuses a PID.
	f := &postgresTemplate{admin: admin, dsn: dsn, uri: *uri, name: "bonds_empty_" + strings.ReplaceAll(uuid.NewString(), "-", "")}
	if err := admin.Exec("CREATE DATABASE " + f.name + " TEMPLATE template0").Error; err != nil {
		panic(err)
	}
	defer func() {
		if err := admin.Exec("DROP DATABASE " + f.name).Error; err != nil {
			fmt.Fprintln(os.Stderr, "drop PostgreSQL test template:", err)
			status = 1
		}
	}()
	// PostgreSQL requires all connections to the source to be closed
	// before CREATE DATABASE can copy it.
	db := f.open(f.name)
	source, err := db.DB()
	if err != nil {
		panic(err)
	}
	err = db.Transaction(database.AutoMigrate)
	if closeErr := source.Close(); closeErr != nil {
		panic(closeErr)
	}
	if err != nil {
		panic(err)
	}
	fixtureTemplate = f
	return m.Run()
}

func (f *postgresTemplate) open(name string) *gorm.DB {
	uri := f.uri
	uri.Path = "/" + name
	db, err := gorm.Open(postgres.Open(uri.String()), &gorm.Config{
		Logger:                                   logger.Default.LogMode(logger.Silent),
		DisableForeignKeyConstraintWhenMigrating: true,
	})
	if err != nil {
		panic("cannot open PostgreSQL test copy")
	}
	var actual string
	if err := db.Raw("SELECT current_database()").Row().Scan(&actual); err != nil || actual != name {
		panic("unexpected PostgreSQL test database")
	}
	return db
}

func (f *postgresTemplate) clone(t *testing.T) *gorm.DB {
	t.Helper()
	name := fmt.Sprintf("%s_%d", f.name, pgSchemaSeq.Add(1))
	if err := f.admin.Exec("CREATE DATABASE " + name + " TEMPLATE " + f.name).Error; err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := f.admin.Exec("DROP DATABASE " + name).Error; err != nil {
			t.Errorf("drop test database: %v", err)
		}
	})
	db := f.open(name)
	pool, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := pool.Close(); err != nil {
			t.Error(err)
		}
	})
	if err := parseFixtureModels(db); err != nil {
		t.Fatal(err)
	}
	return db
}
