package services

import (
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
	"gorm.io/gorm"
)

func TestContactMoveCalendarPublicationBeforeRecipients(t *testing.T) {
	for _, withReminder := range []bool{false, true} {
		name := "without_source_reminder"
		if withReminder {
			name = "with_source_reminder"
		}
		t.Run(name, func(t *testing.T) {
			move, moving, src, dst, user := setupContactMoveTest(t)
			db := move.db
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
