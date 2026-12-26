package services

import (
	"errors"
	"testing"
	"time"

	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
	"gorm.io/gorm"
)

func TestContactCalendarDeletionReceipt(t *testing.T) {
	for _, kind := range []string{"date", "reminder"} {
		t.Run(kind, func(t *testing.T) {
			move, contact, vault, other, user := setupContactMoveTest(t)
			db := move.db
			dates, reminders := NewImportantDateService(db), NewReminderService(db)
			remove := dates.DeleteWithSubmission
			if kind == "reminder" {
				remove = reminders.DeleteWithSubmission
			}
			create := func() uint {
				if kind == "date" {
					d, err := dates.Create(contact, vault, dto.CreateImportantDateRequest{Label: "Garden", Day: new(1), Month: new(1), RemindMe: new(true)})
					checkDavPublication(t, err)
					return d.ID
				}
				r, err := reminders.Create(contact, vault, dto.CreateReminderRequest{Label: "Garden", Type: "recurring_year", Day: new(1), Month: new(1)})
				checkDavPublication(t, err)
				return r.ID
			}
			id, second := create(), create()
			reserve := func(op, previous string) string {
				return reserveCalendarEdit(t, db, contact, vault, user, op, id, previous).SubmissionID
			}
			op := "del_" + kind
			sealed := reserve(op, "")
			expired := reserve(op, sealed)
			checkDavPublication(t, db.Model(&models.ContactProfileSubmission{}).Where("id = ?", expired).Update("expires_at", time.Now().UTC()).Error)
			for _, key := range []string{expired, sealed, reserve(kind, "")} {
				if err := remove(id, contact, vault, user, key); !errors.Is(err, ErrProfileSubmissionConflict) {
					t.Fatalf("invalid reservation: %v", err)
				}
			}
			key := reserve(op, "")
			if remove(id, contact, other, user, key) == nil || remove(id, contact, vault, contact, key) == nil || !errors.Is(remove(second, contact, vault, user, key), ErrProfileSubmissionConflict) {
				t.Fatal("accepted a foreign deletion")
			}
			calendarRowCount(t, db, &models.ContactReminderScheduled{}, 2)
			// Fail after the cascade but before the receipt can be committed.
			failure := errors.New("delete receipt unavailable")
			interrupt := true
			checkDavPublication(t, db.Callback().Update().After("gorm:update").Register("removal:receipt", func(tx *gorm.DB) {
				if interrupt && tx.Statement.Table == "contact_profile_submissions" && tx.RowsAffected > 0 {
					tx.AddError(failure)
				}
			}))
			if err := remove(id, contact, vault, user, key); !errors.Is(err, failure) {
				t.Fatalf("delete rollback: %v", err)
			}
			interrupt = false
			calendarRowCount(t, db, &models.ContactReminderScheduled{}, 2)
			checkDavPublication(t, remove(id, contact, vault, user, key))
			calendarRowCount(t, db, &models.ContactReminderScheduled{}, 1)
			replacement := create()
			checkDavPublication(t, remove(id, contact, vault, user, key))
			if remove(id, contact, vault, contact, key) == nil || replacement == id {
				t.Fatal("receipt escaped its owner or identity")
			}
			calendarRowCount(t, db, &models.ContactReminderScheduled{}, 2)
			calendarRowCount(t, db, &models.ContactReminder{}, 2)
			if kind == "date" {
				calendarRowCount(t, db, &models.ContactImportantDate{}, 2)
			}
			if !reserveCalendarEdit(t, db, contact, vault, user, op, id, key).PreviousCommitted {
				t.Fatal("missing deletion receipt")
			}
			t.Logf("%s scoped, sealed, expired and update keys rejected; receipt failure rolled back, replay preserved IDs %d and %d", kind, second, replacement)
		})
	}
}

func TestContactCalendarRemovalOrder(t *testing.T) {
	move, contact, vault, _, user := setupContactMoveTest(t)
	db := move.db
	dates, reminders, profiles := NewImportantDateService(db), NewReminderService(db), NewContactService(db)
	d, err := dates.Create(contact, vault, dto.CreateImportantDateRequest{Label: "Garden", Day: new(1), Month: new(1), RemindMe: new(true)})
	checkDavPublication(t, err)
	var linked models.ContactReminder
	checkDavPublication(t, db.First(&linked, "important_date_id = ?", d.ID).Error)
	reserve := func(kind string, id uint) string {
		return reserveCalendarEdit(t, db, contact, vault, user, kind, id, "").SubmissionID
	}
	batch := func() dto.UpdateContactRequest {
		return dto.UpdateContactRequest{SubmissionID: reserve("profile", 0), FirstName: "Obsolete", ImportantDateChanges: &dto.ImportantDateChangesRequest{Delete: []uint{d.ID}}}
	}
	stale := batch()
	removal := reserve("del_reminder", linked.ID)
	edit := dto.UpdateImportantDateRequest{Label: "Garden", Day: new(3), Month: new(1)}
	_, err = dates.Update(d.ID, contact, vault, edit)
	checkDavPublication(t, err)
	conflict := func(err error) {
		t.Helper()
		if !errors.Is(err, ErrProfileSubmissionConflict) {
			t.Fatalf("wanted whole-operation conflict, got %v", err)
		}
	}
	_, err = profiles.UpdateContact(contact, vault, user, stale)
	conflict(err)
	conflict(reminders.DeleteWithSubmission(linked.ID, contact, vault, user, removal))
	calendarRowCount(t, db.Where("first_name = ?", "Obsolete"), &models.Contact{}, 0)
	calendarRowCount(t, db, &models.ContactReminderScheduled{}, 1)
	stale = batch()
	checkDavPublication(t, reminders.DeleteWithSubmission(linked.ID, contact, vault, user, reserve("del_reminder", linked.ID)))
	_, err = profiles.UpdateContact(contact, vault, user, stale)
	conflict(err)
	calendarRowCount(t, db.Where("id = ? AND remind_me = ?", d.ID, false), &models.ContactImportantDate{}, 1)
	calendarRowCount(t, db, &models.ContactReminderScheduled{}, 0)
	edit.SubmissionUserID, edit.SubmissionID = user, reserve("date", d.ID)
	_, err = profiles.UpdateContact(contact, vault, user, batch())
	checkDavPublication(t, err)
	if _, err := dates.Update(d.ID, contact, vault, edit); err == nil {
		t.Fatal("late edit restored deleted date")
	}
	calendarRowCount(t, db, &models.ContactImportantDate{}, 0)
	calendarRowCount(t, db, &models.ContactReminder{}, 0)
	calendarRowCount(t, db, &models.ContactReminderScheduled{}, 0)
}

func TestContactCalendarNicknameOnly(t *testing.T) {
	move, contact, vault, _, user := setupContactMoveTest(t)
	db := move.db
	service := NewContactService(db)
	_, err := service.UpdateContact(contact, vault, user, dto.UpdateContactRequest{Nickname: "Birch"})
	checkDavPublication(t, err)
	key := reserveCalendarEdit(t, db, contact, vault, user, "profile", 0, "")
	req := dto.UpdateContactRequest{SubmissionID: key.SubmissionID, ChangedFields: &[]string{"first_met_at"}, FirstMetDatePrecision: new("year"), FirstMetYear: new(2025)}
	for range 2 {
		_, err = service.UpdateContact(contact, vault, user, req)
		checkDavPublication(t, err)
	}
	req.SubmissionID = ""
	req.FirstMetDatePrecision = new("unrecognized")
	if _, err := service.UpdateContact(contact, vault, user, req); err == nil {
		t.Fatal("invalid precision accepted")
	}
	req = dto.UpdateContactRequest{ChangedFields: &[]string{"nickname"}}
	if _, err := service.UpdateContact(contact, vault, user, req); err == nil {
		t.Fatal("last valid name cleared")
	}
	calendarRowCount(t, db.Where("id = ? AND nickname = ? AND first_met_year = ?", contact, "Birch", 2025), &models.Contact{}, 1)
}
