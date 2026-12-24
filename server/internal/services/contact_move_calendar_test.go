package services

import (
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
	"gorm.io/gorm"
)

func requireCalendarMoveConstraints(t *testing.T, db *gorm.DB) {
	t.Helper()
	if db.Dialector.Name() != "postgres" {
		t.Skip("requires PostgreSQL shared and exclusive advisory locks")
	}
	db.DisableForeignKeyConstraintWhenMigrating = false
	if err := db.AutoMigrate(&models.Contact{}, &models.ContactImportantDate{}, &models.ContactReminder{}, &models.ContactReminderScheduled{}); err != nil {
		t.Fatal(err)
	}
	var constrained int64
	if err := db.Raw(`SELECT count(DISTINCT conrelid) FROM pg_constraint
				WHERE contype = 'f' AND confrelid = 'contacts'::regclass
				AND conrelid IN ('contact_important_dates'::regclass, 'contact_reminders'::regclass)`).
		Scan(&constrained).Error; err != nil || constrained != 2 {
		t.Fatalf("expected foreign keys from dates and reminders to contacts: %d, %v", constrained, err)
	}
}

func TestContactMoveCalendarPublicationBeforeRecipients(t *testing.T) {
	for _, withReminder := range []bool{false, true} {
		name := "without_source_reminder"
		if withReminder {
			name = "with_source_reminder"
		}
		t.Run(name, func(t *testing.T) {
			move, moving, src, dst, user := setupContactMoveTest(t)
			db := move.db
			requireCalendarMoveConstraints(t, db)
			present, err := NewContactService(db).CreateContact(dst, user, dto.CreateContactRequest{FirstName: "Resident"})
			if err != nil {
				t.Fatal(err)
			}
			birthday := func(contact, vault string, enabled bool) error {
				_, err := NewImportantDateService(db).Create(contact, vault, dto.CreateImportantDateRequest{
					Label: "Birthday", DatePrecision: "month_day", Month: new(7), Day: new(9), RemindMe: &enabled,
				})
				return err
			}
			if err := birthday(moving, src, withReminder); err != nil {
				t.Fatal(err)
			}

			// Pause creation with a shared publication lock until the move asks
			// for exclusive publication. Neither callback takes database locks.
			recipient, publication := make(chan struct{}), make(chan struct{})
			var paused atomic.Bool
			var release sync.Once
			if err := db.Callback().Query().Before("gorm:query").Register("birthday:before_recipients", func(tx *gorm.DB) {
				_, locked := tx.Statement.Clauses["FOR"]
				if tx.Statement.Table == "users" && locked && paused.CompareAndSwap(false, true) {
					close(recipient)
					select {
					case <-publication:
					case <-time.After(10 * time.Second):
						t.Error("move did not request publication")
					}
				}
			}); err != nil {
				t.Fatal(err)
			}
			if err := db.Callback().Raw().Before("gorm:raw").Register("move:before_publication", func(tx *gorm.DB) {
				if strings.Contains(tx.Statement.SQL.String(), "pg_advisory_xact_lock(") &&
					len(tx.Statement.Vars) > 0 && tx.Statement.Vars[0] == "bonds:calendar:publication:"+dst {
					release.Do(func() { close(publication) })
				}
			}); err != nil {
				t.Fatal(err)
			}
			created := make(chan error, 1)
			go func() { created <- birthday(present.ID, dst, true) }()
			select {
			case <-recipient:
			case err := <-created:
				t.Fatalf("save ended before locking recipients: %v", err)
			case <-time.After(10 * time.Second):
				t.Fatal("save did not reach recipients")
			}
			_, moveErr := move.Move(moving, src, dst, user)
			if saveErr := <-created; moveErr != nil || saveErr != nil {
				t.Fatalf("move: %v, save: %v", moveErr, saveErr)
			}
			for id, enabled := range map[string]bool{moving: withReminder, present.ID: true} {
				dates, err := NewImportantDateService(db).List(id, dst)
				if err != nil || len(dates) != 1 || dates[0].RemindMe != enabled {
					t.Fatalf("destination birthday: %+v, %v", dates, err)
				}
				var links []models.ContactReminder
				if err := db.Where("contact_id = ?", id).Find(&links).Error; err != nil {
					t.Fatal(err)
				}
				if !enabled {
					if len(links) != 0 {
						t.Fatal("unexpected reminder")
					}
					continue
				}
				if len(links) != 1 || links[0].ImportantDateID == nil || *links[0].ImportantDateID != dates[0].ID {
					t.Fatal("lost or duplicated birthday link")
				}
				var pending []models.ContactReminderScheduled
				if err := db.Where("contact_reminder_id = ?", links[0].ID).Find(&pending).Error; err != nil || len(pending) != 1 ||
					pending[0].TriggeredAt != nil || pending[0].StartDate == nil || !strings.HasSuffix(*pending[0].StartDate, "-07-09") {
					t.Fatalf("expected one pending July birthday: %+v, %v", pending, err)
				}
			}
		})
	}
}

func TestContactMoveCalendarBatchPublication(t *testing.T) {
	for _, scenario := range []struct {
		name                   string
		sourceReminder, enable bool
		day                    int
	}{
		{"reschedule_then_create", true, false, 10},
		{"reschedule_then_enable", true, true, 10},
		{"without_source_reminder", false, false, 10},
		{"rename_then_create", true, false, 9},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			move, moving, src, dst, user := setupContactMoveTest(t)
			db := move.db
			requireCalendarMoveConstraints(t, db)
			contacts := NewContactService(db)
			resident, err := contacts.CreateContact(dst, user, dto.CreateContactRequest{FirstName: "Resident"})
			if err != nil {
				t.Fatal(err)
			}
			dates := NewImportantDateService(db)
			date := func(label string, day int, enabled bool) dto.CreateImportantDateRequest {
				return dto.CreateImportantDateRequest{Label: label, CalendarType: "gregorian", DatePrecision: "month_day", Month: new(7), Day: &day, RemindMe: &enabled}
			}
			if _, err := dates.Create(moving, src, date("Moved", 8, scenario.sourceReminder)); err != nil {
				t.Fatal(err)
			}
			first, err := dates.Create(resident.ID, dst, date("First", 9, true))
			if err != nil {
				t.Fatal(err)
			}
			// The profile editor omits unchanged reminder switches.
			changes := &dto.ImportantDateChangesRequest{Update: []dto.UpdateImportantDateWithIDRequest{{
				ID: first.ID, ImportantDate: dto.UpdateImportantDateRequest{Label: "Revised", CalendarType: "gregorian", DatePrecision: "month_day", Month: new(7), Day: &scenario.day},
			}}}
			if scenario.enable {
				second, err := dates.Create(resident.ID, dst, date("Other", 12, false))
				if err != nil {
					t.Fatal(err)
				}
				changes.Update = append(changes.Update, dto.UpdateImportantDateWithIDRequest{ID: second.ID, ImportantDate: dto.UpdateImportantDateRequest{
					Label: "Other", CalendarType: "gregorian", DatePrecision: "month_day", Month: new(7), Day: new(12), RemindMe: new(true),
				}})
			} else {
				changes.Create = []dto.CreateImportantDateRequest{date("Other", 12, true)}
			}

			// Let the move publish first, precisely as the batch asks to publish.
			// If it already locked a recipient, the two transactions deadlock.
			batch, published := make(chan struct{}), make(chan struct{})
			var pause, release sync.Once
			target := func(tx *gorm.DB, sql string) bool {
				return strings.Contains(tx.Statement.SQL.String(), sql) && len(tx.Statement.Vars) > 0 && tx.Statement.Vars[0] == "bonds:calendar:publication:"+dst
			}
			if err := db.Callback().Raw().Before("gorm:raw").Register("profile:before_publication", func(tx *gorm.DB) {
				if target(tx, "pg_advisory_xact_lock_shared(") {
					pause.Do(func() {
						close(batch)
						select {
						case <-published:
						case <-time.After(10 * time.Second):
							t.Error("move did not publish")
						}
					})
				}
			}); err != nil {
				t.Fatal(err)
			}
			if err := db.Callback().Raw().After("gorm:raw").Register("move:after_publication", func(tx *gorm.DB) {
				if tx.Error == nil && target(tx, "pg_advisory_xact_lock(") {
					release.Do(func() { close(published) })
				}
			}); err != nil {
				t.Fatal(err)
			}
			saved := make(chan error, 1)
			go func() {
				_, err := contacts.UpdateContact(resident.ID, dst, user, dto.UpdateContactRequest{FirstName: "Resident", ImportantDateChanges: changes})
				saved <- err
			}()
			select {
			case <-batch:
			case err := <-saved:
				t.Fatalf("edit ended before publication: %v", err)
			case <-time.After(10 * time.Second):
				t.Fatal("edit did not reach publication")
			}
			_, moveErr := move.Move(moving, src, dst, user)
			if saveErr := <-saved; saveErr != nil || moveErr != nil {
				t.Fatalf("save: %v, move: %v", saveErr, moveErr)
			}

			want := map[string]int{"Moved": 8, "Revised": scenario.day, "Other": 12}
			for _, owner := range []string{moving, resident.ID} {
				items, err := dates.List(owner, dst)
				if err != nil {
					t.Fatal(err)
				}
				for _, item := range items {
					day := want[item.Label]
					enabled := owner == resident.ID || scenario.sourceReminder
					if day == 0 || (item.Label == "Moved") != (owner == moving) || item.Day == nil || *item.Day != day || item.RemindMe != enabled {
						t.Fatalf("unexpected destination date: %+v", item)
					}
					delete(want, item.Label)
					var links []models.ContactReminder
					if err := db.Where("important_date_id = ?", item.ID).Find(&links).Error; err != nil {
						t.Fatal(err)
					}
					if !enabled && len(links) == 0 {
						continue
					}
					if !enabled || len(links) != 1 || links[0].ContactID != owner || links[0].Label != item.Label {
						t.Fatalf("wrong links for %s: %+v", item.Label, links)
					}
					var rows []models.ContactReminderScheduled
					if err := db.Where("contact_reminder_id = ? AND triggered_at IS NULL", links[0].ID).Find(&rows).Error; err != nil || len(rows) != 1 || !strings.HasSuffix(ptrToStr(rows[0].StartDate), fmt.Sprintf("-07-%02d", day)) {
						t.Fatalf("wrong schedule for %s: %+v, %v", item.Label, rows, err)
					}
				}
			}
			if len(want) != 0 {
				t.Fatalf("missing destination dates: %v", want)
			}
		})
	}
}
