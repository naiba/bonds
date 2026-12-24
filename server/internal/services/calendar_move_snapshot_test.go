package services

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/naiba/bonds/internal/config"
	"github.com/naiba/bonds/internal/database"
	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
	"github.com/naiba/bonds/internal/testutil"
	"gorm.io/gorm"
)

func calendarMoveDB(t *testing.T) *gorm.DB {
	t.Helper()
	if os.Getenv(testutil.PostgresDSNEnv) != "" {
		return testutil.SetupTestDB(t)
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

func TestCalendarSnapshotDuringContactMove(t *testing.T) {
	for _, view := range []string{"reminders", "calendar", "ics"} {
		for _, direction := range []string{"in", "out"} {
			t.Run(view+"/"+direction, func(t *testing.T) {
				db := calendarMoveDB(t)
				move, id, src, dst, user := setupContactMoveWithDB(t, db)
				check := func(err error) {
					t.Helper()
					if err != nil {
						t.Fatal(err)
					}
				}
				_, err := NewContactService(db).CreateContact(dst, user, dto.CreateContactRequest{FirstName: "Resident"})
				check(err)
				var birth models.ContactImportantDateType
				check(db.First(&birth, "vault_id=? AND internal_type=?", src, "birthdate").Error)
				_, err = NewImportantDateService(db).Create(id, src, dto.CreateImportantDateRequest{Label: "Birthday", ContactImportantDateTypeID: &birth.ID, DatePrecision: "full", Year: new(1995), Month: new(7), Day: new(9), RemindMe: new(true)})
				check(err)

				vault := dst
				if direction == "out" {
					vault = src
				}
				moved := false
				check(db.Callback().Query().After("gorm:after_query").Register("calendar:move_between_reads", func(tx *gorm.DB) {
					if moved || tx.Statement.Table != "contacts" {
						return
					}
					moved = true
					_, err := move.Move(id, src, dst, user)
					check(err)
				}))
				read := func(vault string, want int) {
					t.Helper()
					switch view {
					case "reminders":
						rows, err := NewVaultReminderService(db).List(vault, user)
						check(err)
						if len(rows) != want || want == 1 && (rows[0].ContactID != id || rows[0].ContactName != "John" || rows[0].ContactFirstName != "John" || rows[0].NextOccurrence == nil || !strings.HasSuffix(*rows[0].NextOccurrence, "-07-09")) {
							t.Fatalf("reminders=%+v want %d for John", rows, want)
						}
					case "calendar":
						result, err := NewCalendarService(db).GetCalendarDay(vault, user, 2027, 7, 9, "en")
						check(err)
						dates, reminders := result.ImportantDates, result.Reminders
						if len(dates) != want || len(reminders) != want || want == 1 && (dates[0].ContactID != id || reminders[0].ContactID != id || dates[0].ContactName != "John" || reminders[0].ContactName != "John") {
							t.Fatalf("calendar=%+v want %d pairs for John", result, want)
						}
					case "ics":
						feed, err := NewCalendarICSService(db).ExportVault(vault, user)
						check(err)
						if strings.Count(string(feed), "BEGIN:VEVENT") != 2*want || strings.Count(string(feed), "SUMMARY:John - Birthday\r\n") != want || strings.Count(string(feed), "SUMMARY:Birthday\r\n") != want {
							t.Fatalf("feed=%s want %d pairs for John", feed, want)
						}
					}
				}
				before := 0
				if direction == "out" {
					before = 1
				}
				read(vault, before)
				if !moved {
					t.Fatal("move did not run between reads")
				}
				read(src, 0)
				read(dst, 1)
			})
		}
	}
}

// The snapshot must not expand the contact list into one bind parameter per
// person. Keep the calendar sparse to exercise the contact count independently
// of the reminder batching tests.
func TestCalendarLargeVaultContactSelection(t *testing.T) {
	move, id, src, dst, user := setupContactMoveTest(t)
	db := move.db
	size := 32768
	if db.Dialector.Name() == "postgres" {
		size = 65536
	}
	result := db.Exec(`WITH RECURSIVE residents(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM residents WHERE n < ?)
		INSERT INTO contacts(id, vault_id, first_name, listed)
		SELECT 'resident-' || n, ?, 'Resident', true FROM residents`, size, dst)
	if result.Error != nil {
		t.Fatal(result.Error)
	}
	var count int64
	if err := db.Model(&models.Contact{}).Where("vault_id = ?", dst).Count(&count).Error; err != nil || count != int64(size) {
		t.Fatalf("residents=%d, want %d: %v", count, size, err)
	}
	_, err := NewImportantDateService(db).Create(id, src, dto.CreateImportantDateRequest{
		Label: "Anniversary", DatePrecision: "full", Year: new(2000), Month: new(5), Day: new(20), RemindMe: new(true),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := move.Move(id, src, dst, user); err != nil {
		t.Fatal(err)
	}
	rows, err := NewVaultReminderService(db).List(dst, user)
	if err != nil || len(rows) != 1 || rows[0].ContactID != id || rows[0].ContactName != "John" {
		t.Fatalf("vault reminders: %+v, %v", rows, err)
	}
	month, err := NewCalendarService(db).GetCalendarMonth(dst, user, 2027, 5, "en")
	if err != nil || len(month.ImportantDates) != 1 || month.ImportantDates[0].ContactName != "John" ||
		len(month.Reminders) != 1 || month.Reminders[0].ContactID != id || month.Reminders[0].ContactName != "John" {
		t.Fatalf("calendar: %+v, %v", month, err)
	}
	feed, err := NewCalendarICSService(db).ExportVault(dst, user)
	if err != nil || strings.Count(string(feed), "BEGIN:VEVENT") != 2 || !strings.Contains(string(feed), "SUMMARY:John - Anniversary\r\n") {
		t.Fatalf("calendar export: %s, %v", feed, err)
	}
	reports := NewReportService(db)
	dates, err := reports.ImportantDatesReport(dst, user)
	if err != nil || len(dates) != 1 || dates[0].ContactID != id {
		t.Fatalf("dates %+v, %v", dates, err)
	}
	overview, err := reports.Overview(dst, user)
	if err != nil || overview.TotalContacts != size+1 || overview.TotalImportantDates != 1 {
		t.Fatalf("overview %+v, %v", overview, err)
	}
	ages, err := reports.DemographicsReport(dst, user, "en")
	if err != nil || ages.TotalContacts != size+1 {
		t.Fatalf("demographics %+v, %v", ages, err)
	}
	assertKnownBirthdays(t, ages, 0)
}

func TestMergePreviewBirthdaySnapshot(t *testing.T) {
	db := calendarMoveDB(t)
	move, target, src, dst, user := setupContactMoveWithDB(t, db)
	source := createPublishedBirthday(t, db, src, user)
	service := NewContactService(db)
	req := dto.MergeContactsRequest{TargetContactID: target, SourceContactIDs: []string{source}}
	before, err := service.PreviewContactMerge(src, user, req)
	checkDavPublication(t, err)
	if len(before.Dates) != 1 || *before.Dates[0].Day != 9 || before.ReviewToken == "" {
		t.Fatal("missing initial birthday")
	}
	moved := false
	checkDavPublication(t, db.Callback().Query().Before("gorm:query").Register("merge:move_before_dates", func(tx *gorm.DB) {
		if moved || tx.Statement.Table != "contact_important_dates" {
			return
		}
		moved = true
		_, err := move.Move(source, src, dst, user)
		checkDavPublication(t, err)
		editPublishedBirthday(t, db, source, dst, 10)
	}))
	during, err := service.PreviewContactMerge(src, user, req)
	checkDavPublication(t, err)
	if !moved || len(during.Dates) != 1 || *during.Dates[0].Day != 9 || during.ReviewToken != before.ReviewToken {
		t.Errorf("source date changed within preview: %+v", during.Dates)
	}
	if _, err := service.PreviewContactMerge(src, user, req); err != ErrContactNotFound {
		t.Fatalf("stale contact still visible: %v", err)
	}
	after, err := NewImportantDateService(db).List(source, dst)
	checkDavPublication(t, err)
	if len(after) != 1 || *after[0].Day != 10 {
		t.Fatalf("destination dates %+v", after)
	}
	_, err = move.Move(source, dst, src, user)
	checkDavPublication(t, err)
	req.ReviewToken = before.ReviewToken
	if _, err = service.MergeContacts(src, user, req); err != ErrContactMergeReviewChanged {
		t.Fatalf("stale preview merge: %v", err)
	}
	current, err := service.PreviewContactMerge(src, user, req)
	checkDavPublication(t, err)
	if len(current.Dates) != 1 || *current.Dates[0].Day != 10 {
		t.Fatalf("new preview dates %+v", current.Dates)
	}
}
