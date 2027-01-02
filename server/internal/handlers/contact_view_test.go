package handlers_test

import (
	"encoding/json"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/labstack/echo/v5"
	"github.com/naiba/bonds/internal/config"
	"github.com/naiba/bonds/internal/database"
	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/handlers"
	"github.com/naiba/bonds/internal/models"
	"github.com/naiba/bonds/internal/services"
	"github.com/naiba/bonds/internal/testutil"
	"gorm.io/gorm"
)

func TestConcurrentBirthdayProfileViews(t *testing.T) {
	db, err := database.Connect(&config.DatabaseConfig{Driver: "sqlite", DSN: filepath.Join(t.TempDir(), "profiles.db")}, false)
	if err != nil {
		t.Fatal(err)
	}
	pool, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if err := database.AutoMigrate(db); err != nil {
		t.Fatal(err)
	}
	u, err := services.NewAuthService(db, testutil.TestJWTConfig()).Register(dto.RegisterRequest{FirstName: "Calendar", LastName: "Reader", Password: "synthetic-password", Email: "reader@example.org"}, "en")
	if err != nil {
		t.Fatal(err)
	}
	v, err := services.NewVaultService(db).CreateVault(u.User.AccountID, u.User.ID, dto.CreateVaultRequest{Name: "Dates"}, "en")
	if err != nil {
		t.Fatal(err)
	}
	svc := services.NewContactService(db)
	c, err := svc.CreateContact(v.ID, u.User.ID, dto.CreateContactRequest{FirstName: "Calendar"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = services.NewImportantDateService(db).Create(c.ID, v.ID, dto.CreateImportantDateRequest{Label: "Birthday", Year: new(1990), Month: new(1), Day: new(10), DatePrecision: "full", RemindMe: new(true)})
	if err != nil {
		t.Fatal(err)
	}

	if _, err := svc.ToggleFavorite(c.ID, u.User.ID, v.ID); err != nil {
		t.Fatal(err)
	}
	e := echo.New()
	handler := handlers.NewContactHandler(svc)
	e.GET("/api/vaults/:vault_id/contacts/:id", func(ctx *echo.Context) error {
		ctx.Set("user_id", u.User.ID)
		return handler.Get(ctx)
	})
	read := func() int {
		req := httptest.NewRequest("GET", "/api/vaults/"+v.ID+"/contacts/"+c.ID, nil)
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)
		if rec.Code == 200 {
			var result struct {
				Success bool
				Data    dto.ContactResponse
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil || !result.Success || !result.Data.IsFavorite || result.Data.ID != c.ID || len(result.Data.ImportantDates) != 1 || result.Data.ImportantDates[0].Day == nil || *result.Data.ImportantDates[0].Day != 10 {
				t.Errorf("invalid favorite or birthday: %+v, %v", result, err)
			}
		} else {
			t.Logf("GET status=%d response=%s", rec.Code, rec.Body.String())
		}
		return rec.Code
	}
	count := func() int {
		var history models.ContactVaultUser
		if err := db.First(&history, "contact_id = ? AND user_id = ?", c.ID, u.User.ID).Error; err != nil {
			t.Fatal(err)
		}
		return history.NumberOfViews
	}
	before := count()
	a, b := read(), read()
	seq := count()
	t.Logf("sequential reads %d %d views delta=%d", a, b, seq-before)
	if a != 200 || b != 200 || seq-before != 2 {
		t.Fatal("sequential reads failed")
	}
	// Complete another request just before the first write, on a separate WAL connection.
	var overlap atomic.Bool
	var concurrent int
	err = db.Callback().Update().Before("gorm:update").Register("calendar:profile_http_overlap", func(tx *gorm.DB) {
		if tx.Statement.Table == "contact_vault_user" && overlap.CompareAndSwap(false, true) {
			concurrent = read()
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	first := read()
	after := count()
	t.Logf("overlap %t reads %d %d views delta=%d", overlap.Load(), first, concurrent, after-seq)
	if !overlap.Load() || first != 200 || concurrent != 200 || after-seq != 2 {
		t.Error("expected both birthday profile GETs to succeed and views recorded")
	}

	// Start independent handlers together as well as forcing the precise
	// snapshot interleaving above. Every completed GET counts once.
	const readers = 4
	start := make(chan struct{})
	status := make(chan int, readers)
	for range readers {
		go func() {
			<-start
			status <- read()
		}()
	}
	close(start)
	for range readers {
		if code := <-status; code != 200 {
			t.Errorf("parallel GET returned %d", code)
		}
	}
	if delta := count() - after; delta != readers {
		t.Errorf("parallel views delta = %d, want %d", delta, readers)
	}
}
