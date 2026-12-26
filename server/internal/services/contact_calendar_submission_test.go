package services

import (
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
	"github.com/naiba/bonds/internal/testutil"
	"gorm.io/gorm"
)

func reserveCalendarEdit(t *testing.T, db *gorm.DB, contact, vault, user, kind string, target uint, previous string) *dto.ProfileSubmissionResponse {
	t.Helper()
	response, err := NewContactService(db).PrepareContactEdit(contact, vault, user, dto.PrepareProfileSubmissionRequest{Kind: kind, TargetID: target, PreviousSubmissionID: previous})
	checkDavPublication(t, err)
	return response
}

func calendarRowCount(t *testing.T, db *gorm.DB, model any, want int64) {
	t.Helper()
	var count int64
	checkDavPublication(t, db.Model(model).Count(&count).Error)
	if count != want {
		t.Fatalf("%T: got %d, want %d", model, count, want)
	}
}

func TestContactCalendarConcurrentCreation(t *testing.T) {
	db := testutil.SetupConcurrentTestDB(t)
	_, contact, vault, _, user := setupContactMoveWithDB(t, db)
	other, err := NewContactService(db).CreateContact(vault, user, dto.CreateContactRequest{FirstName: "Fern"})
	checkDavPublication(t, err)
	for _, kind := range []string{"date", "reminder"} {
		key := func() string { return reserveCalendarEdit(t, db, contact, vault, user, kind, 0, "").SubmissionID }
		create := func(owner, actor, op, id string, day int) (uint, error) {
			if op == "date" {
				d, err := NewImportantDateService(db).Create(owner, vault, dto.CreateImportantDateRequest{SubmissionID: id, SubmissionUserID: actor, Label: "Garden", Month: new(4), Day: &day, RemindMe: new(true)})
				if err != nil {
					return 0, err
				}
				return d.ID, nil
			}
			service := NewReminderService(db)
			service.SetFeedRecorder(NewFeedRecorder(db))
			r, err := service.Create(owner, vault, dto.CreateReminderRequest{SubmissionID: id, SubmissionUserID: actor, Label: "Garden", Month: new(4), Day: &day, Type: "recurring_year"})
			if err != nil {
				return 0, err
			}
			return r.ID, nil
		}
		id := key()
		type result struct {
			id  uint
			err error
		}
		start := make(chan struct{})
		results := make(chan result, 2)
		for range 2 {
			go func() { <-start; row, err := create(contact, user, kind, id, 9); results <- result{row, err} }()
		}
		close(start)
		a, b := <-results, <-results
		checkDavPublication(t, a.err)
		checkDavPublication(t, b.err)
		if a.id == 0 || a.id != b.id {
			t.Fatalf("%s concurrent IDs: %d and %d", kind, a.id, b.id)
		}
		if _, err := create(contact, user, kind, id, 10); !errors.Is(err, ErrProfileSubmissionConflict) {
			t.Fatalf("different content: %v", err)
		}
		if _, err := create(other.ID, user, kind, id, 9); !errors.Is(err, ErrProfileSubmissionConflict) {
			t.Fatalf("different owner: %v", err)
		}
		if _, err := create(contact, other.ID, kind, id, 9); err == nil {
			t.Fatal("different actor accepted")
		}
		wrong := "date"
		if kind == "date" {
			wrong = "reminder"
		}
		if _, err := create(contact, user, wrong, id, 9); !errors.Is(err, ErrProfileSubmissionConflict) {
			t.Fatalf("different kind: %v", err)
		}
		for range 2 {
			recovered := reserveCalendarEdit(t, db, contact, vault, user, kind, 0, id)
			if !recovered.PreviousCommitted || recovered.TargetID != a.id {
				t.Fatalf("lost %s identity: %+v", kind, recovered)
			}
		}
		abandoned := key()
		for range 2 {
			resolved := reserveCalendarEdit(t, db, contact, vault, user, kind, 0, abandoned)
			if resolved.PreviousCommitted || resolved.TargetID != 0 {
				t.Fatal("unsent draft committed")
			}
		}
		if _, err := create(contact, user, kind, abandoned, 9); !errors.Is(err, ErrProfileSubmissionConflict) {
			t.Fatalf("sealed create: %v", err)
		}
		independent, err := create(contact, user, kind, key(), 9)
		checkDavPublication(t, err)
		if independent == a.id {
			t.Fatal("two equal drafts collapsed")
		}
		t.Logf("%s shared ID=%d independent ID=%d", kind, a.id, independent)
	}
	calendarRowCount(t, db, &models.ContactImportantDate{}, 2)
	calendarRowCount(t, db, &models.ContactReminder{}, 4)
	calendarRowCount(t, db, &models.ContactReminderScheduled{}, 4)
	calendarRowCount(t, db.Where("action = ?", ActionReminderCreated), &models.ContactFeedItem{}, 2)
	for _, name := range []string{"birthdate", "deceased_date"} {
		var typ models.ContactImportantDateType
		checkDavPublication(t, db.Where("vault_id = ? AND internal_type = ?", vault, name).Take(&typ).Error)
		for i := range 2 {
			req := dto.CreateImportantDateRequest{SubmissionID: reserveCalendarEdit(t, db, contact, vault, user, "date", 0, "").SubmissionID, SubmissionUserID: user, ContactImportantDateTypeID: &typ.ID, Month: new(4), Day: new(9)}
			_, err := NewImportantDateService(db).Create(contact, vault, req)
			if i == 0 {
				checkDavPublication(t, err)
			} else if !errors.Is(err, ErrImportantDateSingletonConflict) {
				t.Fatalf("%s duplicate: %v", name, err)
			}
		}
	}
}

func TestContactCalendarEditOrder(t *testing.T) {
	move, contact, vault, destination, user := setupContactMoveTest(t)
	db := move.db
	profiles, dates, reminders := NewContactService(db), NewImportantDateService(db), NewReminderService(db)
	key := func(kind string, target uint) string {
		return reserveCalendarEdit(t, db, contact, vault, user, kind, target, "").SubmissionID
	}
	create := dto.CreateImportantDateRequest{SubmissionUserID: user, SubmissionID: key("date", 0), Label: "Festival", Day: new(1), Month: new(1), Year: new(2025), RemindMe: new(true)}
	first, err := dates.Create(contact, vault, create)
	checkDavPublication(t, err)
	var linked models.ContactReminder
	checkDavPublication(t, db.Where("important_date_id = ?", first.ID).First(&linked).Error)
	day := func(n int) dto.UpdateImportantDateRequest {
		return dto.UpdateImportantDateRequest{Label: "Festival", Day: &n, Month: new(1), Year: new(2025), RemindMe: new(true)}
	}
	update := func(id uint, n int, submission string) error {
		req := day(n)
		req.SubmissionID = submission
		req.SubmissionUserID = user
		_, err := dates.Update(id, contact, vault, req)
		return err
	}
	batch := func(n int) dto.UpdateContactRequest {
		return dto.UpdateContactRequest{FirstName: "Unexpected", SubmissionID: key("profile", 0), ImportantDateChanges: &dto.ImportantDateChangesRequest{Create: []dto.CreateImportantDateRequest{dto.CreateImportantDateRequest(day(8))}, Update: []dto.UpdateImportantDateWithIDRequest{{ID: first.ID, ImportantDate: day(n)}}}}
	}
	stale := batch(2)
	linkedEdit := dto.UpdateReminderRequest{SubmissionID: key("reminder", linked.ID), SubmissionUserID: user, Label: "Festival", Type: "recurring_year", Month: new(1), Day: new(3), Year: new(2025)}
	_, err = reminders.Update(linked.ID, contact, vault, linkedEdit)
	checkDavPublication(t, err)
	if _, err = profiles.UpdateContact(contact, vault, user, stale); !errors.Is(err, ErrProfileSubmissionConflict) {
		t.Fatalf("late batch: %v", err)
	}
	detail, err := profiles.EditSnapshot(contact, user, vault)
	checkDavPublication(t, err)
	if detail.FirstName == "Unexpected" || len(detail.ImportantDates) != 1 || *detail.ImportantDates[0].Day != 1 {
		t.Fatal("partial stale batch or linked date mutation")
	}
	calendarRowCount(t, db, &models.ContactReminderScheduled{}, 1)
	// A newer profile edit changes the linked reminder as well. An older
	// reminder request cannot undo just that side of the transaction.
	linkedEdit.SubmissionID = key("reminder", linked.ID)
	current := batch(4)
	current.ImportantDateChanges.Create = nil
	current.ChangedFields = &[]string{}
	_, err = profiles.UpdateContact(contact, vault, user, current)
	checkDavPublication(t, err)
	if _, err = reminders.Update(linked.ID, contact, vault, linkedEdit); !errors.Is(err, ErrProfileSubmissionConflict) {
		t.Fatalf("stale linked reminder: %v", err)
	}
	accepted := key("date", first.ID)
	checkDavPublication(t, update(first.ID, 2, accepted))
	old := key("date", first.ID)
	checkDavPublication(t, update(first.ID, 3, ""))
	// A committed update returns current detail on replay, without
	// reapplying its original day after an intervening legacy write.
	repeat := day(2)
	repeat.SubmissionID, repeat.SubmissionUserID = accepted, user
	replayed, err := dates.Update(first.ID, contact, vault, repeat)
	checkDavPublication(t, err)
	if replayed.ID != first.ID || *replayed.Day != 3 {
		t.Fatalf("replayed update: %+v", replayed)
	}
	if err := update(first.ID, 2, old); !errors.Is(err, ErrProfileSubmissionConflict) {
		t.Fatalf("legacy edit overwritten: %v", err)
	}
	restored, err := dates.Create(contact, vault, create)
	checkDavPublication(t, err)
	if restored.ID != first.ID || *restored.Day != 3 {
		t.Fatalf("replayed creation: %+v", restored)
	}
	calendarRowCount(t, db, &models.ContactReminderScheduled{}, 1)
	// A different date and an unrelated reminder are independent resources.
	second, err := dates.Create(contact, vault, dto.CreateImportantDateRequest(day(5)))
	checkDavPublication(t, err)
	separate, err := reminders.Create(contact, vault, dto.CreateReminderRequest{Label: "Walk", Month: new(1), Day: new(6), Type: "recurring_year"})
	checkDavPublication(t, err)
	separateEdit := linkedEdit
	separateEdit.SubmissionID = key("reminder", separate.ID)
	separateEdit.Day = new(7)
	independent := key("date", second.ID)
	checkDavPublication(t, update(first.ID, 2, key("date", first.ID)))
	checkDavPublication(t, update(second.ID, 8, independent))
	_, err = reminders.Update(separate.ID, contact, vault, separateEdit)
	checkDavPublication(t, err)
	for id, want := range map[uint]int{first.ID: 2, second.ID: 8} {
		var d models.ContactImportantDate
		checkDavPublication(t, db.First(&d, id).Error)
		if *d.Day != want {
			t.Fatalf("date %d lost", id)
		}
	}
	calendarRowCount(t, db.Where("id = ? AND day = ?", separate.ID, 7), &models.ContactReminder{}, 1)
	stale = batch(9)
	checkDavPublication(t, dates.Delete(first.ID, contact, vault))
	if _, err = profiles.UpdateContact(contact, vault, user, stale); !errors.Is(err, ErrProfileSubmissionConflict) {
		t.Fatalf("deleted date revived: %v", err)
	}
	calendarRowCount(t, db, &models.ContactReminderScheduled{}, 2)
	calendarRowCount(t, db.Where("important_date_id = ?", first.ID), &models.ContactReminder{}, 0)
	checkDavPublication(t, db.Model(&models.UserVault{}).Where("user_id = ? AND vault_id = ?", user, vault).Update("permission", models.PermissionViewer).Error)
	if _, err = reminders.Update(separate.ID, contact, vault, separateEdit); !errors.Is(err, ErrInsufficientPerm) {
		t.Fatalf("revoked replay: %v", err)
	}
	checkDavPublication(t, db.Model(&models.UserVault{}).Where("user_id = ? AND vault_id = ?", user, vault).Update("permission", models.PermissionManager).Error)
	checkDavPublication(t, db.Model(&models.ContactProfileSubmission{}).Where("id = ?", create.SubmissionID).Update("expires_at", time.Now().UTC()).Error)
	key("profile", 0)
	if _, err = dates.Create(contact, vault, create); !errors.Is(err, ErrProfileSubmissionConflict) {
		t.Fatalf("expired replay: %v", err)
	}
	_, err = move.Move(contact, vault, destination, user)
	checkDavPublication(t, err)
	if _, err = reminders.Update(separate.ID, contact, destination, separateEdit); !errors.Is(err, ErrProfileSubmissionConflict) {
		t.Fatalf("cross-vault replay: %v", err)
	}
}

func TestContactCalendarSubmissionFaults(t *testing.T) {
	f := setupContactDetailPush(t)
	db := f.push.db
	dates := NewImportantDateService(db)
	dates.SetDavPushService(f.push)
	reminders := NewReminderService(db)
	reminders.SetFeedRecorder(NewFeedRecorder(db))
	// Fail after the SQL statement, including the receipt or final publication
	// request. Neither the schedule nor the reservation may escape rollback.
	var interrupt atomic.Value
	failure := errors.New("calendar transaction interrupted")
	stop := func(tx *gorm.DB) {
		if table, ok := interrupt.Load().(string); ok && tx.Statement.Table == table && tx.Error == nil && tx.RowsAffected > 0 {
			tx.AddError(failure)
		}
	}
	checkDavPublication(t, db.Callback().Create().After("gorm:create").Register("calendar:insert", stop))
	checkDavPublication(t, db.Callback().Update().After("gorm:update").Register("calendar:update", stop))
	for i, kind := range []string{"reminder", "date"} {
		key := reserveCalendarEdit(t, db, f.contactID, f.vaultID, f.userID, kind, 0, "").SubmissionID
		write := func() (uint, error) {
			if kind == "date" {
				d, err := dates.Create(f.contactID, f.vaultID, dto.CreateImportantDateRequest{SubmissionID: key, SubmissionUserID: f.userID, Label: "Garden", Month: new(4), Day: new(9), RemindMe: new(true)})
				if err != nil {
					return 0, err
				}
				return d.ID, nil
			}
			r, err := reminders.Create(f.contactID, f.vaultID, dto.CreateReminderRequest{SubmissionID: key, SubmissionUserID: f.userID, Label: "Walk", Month: new(4), Day: new(9), Type: "recurring_year"})
			if err != nil {
				return 0, err
			}
			return r.ID, nil
		}
		tables := []string{"contact_reminders", "contact_reminder_scheduled", "contact_profile_submissions"}
		if kind == "date" {
			tables = append(tables, "contact_important_dates", "contact_subscription_states")
		} else {
			tables = append(tables, "contact_feed_items")
		}
		for _, table := range tables {
			interrupt.Store(table)
			if _, err := write(); !errors.Is(err, failure) {
				t.Fatalf("%s after %s: %v", kind, table, err)
			}
			interrupt.Store("")
			calendarRowCount(t, db, &models.ContactImportantDate{}, 0)
			calendarRowCount(t, db, &models.ContactSubscriptionState{}, 0)
			calendarRowCount(t, db, &models.ContactReminder{}, int64(i))
			calendarRowCount(t, db, &models.ContactReminderScheduled{}, int64(i))
			calendarRowCount(t, db.Where("action = ?", ActionReminderCreated), &models.ContactFeedItem{}, int64(i))
			calendarRowCount(t, db.Where("id = ? AND request_digest IS NULL", key), &models.ContactProfileSubmission{}, 1)
			t.Logf("%s rolled back after %s", kind, table)
		}
		f.expectNoPush(t, "calendar rollback")
		id, err := write()
		checkDavPublication(t, err)
		if kind == "date" {
			f.expectPush(t, "date commit")
		}
		replay, err := write()
		checkDavPublication(t, err)
		if replay != id {
			t.Fatalf("replayed %d as %d", id, replay)
		}
		calendarRowCount(t, db, &models.ContactReminderScheduled{}, int64(i+1))
		calendarRowCount(t, db.Where("action = ?", ActionReminderCreated), &models.ContactFeedItem{}, 1)
		f.expectNoPush(t, "calendar replay")
	}
}

func TestContactCalendarSnapshot(t *testing.T) {
	move, contact, vault, _, user := setupContactMoveTest(t)
	db := move.db
	svc := NewContactService(db)
	var visit models.ContactVaultUser
	checkDavPublication(t, db.Where("user_id=? AND contact_id=?", user, contact).First(&visit).Error)
	first, err := svc.EditSnapshot(contact, user, vault)
	checkDavPublication(t, err)
	met := time.Date(2025, 1, 2, 0, 0, 0, 0, time.UTC)
	_, err = svc.UpdateContact(contact, vault, user, dto.UpdateContactRequest{FirstName: "Blossom", LastName: "Tree", FirstMetAt: &met})
	checkDavPublication(t, err)
	req := profileDateSubmission(reserveCalendarEdit(t, db, contact, vault, user, "profile", 0, "").SubmissionID)
	req.FirstName = first.FirstName
	req.ChangedFields = &[]string{}
	_, err = svc.UpdateContact(contact, vault, user, req)
	checkDavPublication(t, err)
	fresh, err := svc.EditSnapshot(contact, user, vault)
	checkDavPublication(t, err)
	if fresh.FirstName != "Blossom" || fresh.LastName != "Tree" || fresh.FirstMetAt == nil || !fresh.FirstMetAt.Equal(met) || len(fresh.ImportantDates) != 2 {
		t.Fatalf("stale detail: %+v", fresh)
	}
	var after models.ContactVaultUser
	checkDavPublication(t, db.First(&after, visit.ID).Error)
	if visit.NumberOfViews != after.NumberOfViews {
		t.Fatal("editing counted as a visit")
	}
}

// A newer reservation can expire first when two writers have different
// clocks. Its expiry must not disable ordering for a still-live older key.
func TestContactCalendarReservationLifetime(t *testing.T) {
	move, contact, vault, _, user := setupContactMoveTest(t)
	db := move.db
	dates := NewImportantDateService(db)
	first, err := dates.Create(contact, vault, dto.CreateImportantDateRequest{Label: "Festival", Month: new(1), Day: new(1), RemindMe: new(true)})
	checkDavPublication(t, err)
	key := func() string {
		return reserveCalendarEdit(t, db, contact, vault, user, "date", first.ID, "").SubmissionID
	}
	update := func(id string, day int) error {
		_, err := dates.Update(first.ID, contact, vault, dto.UpdateImportantDateRequest{SubmissionID: id, SubmissionUserID: user, Label: "Festival", Month: new(1), Day: &day, RemindMe: new(true)})
		return err
	}
	old, current := key(), key()
	checkDavPublication(t, update(current, 3))
	expired := key()
	checkDavPublication(t, db.Model(&models.ContactProfileSubmission{}).Where("id = ?", expired).Update("expires_at", time.Now().UTC().Add(-time.Minute)).Error)
	if err := update(old, 2); !errors.Is(err, ErrProfileSubmissionConflict) {
		t.Errorf("earlier still-live request after unrelated expiration: %v", err)
	}
	var date models.ContactImportantDate
	checkDavPublication(t, db.First(&date, first.ID).Error)
	t.Logf("final day %d", *date.Day)
	if *date.Day != 3 {
		t.Fatal("late request rolled the date back")
	}
	calendarRowCount(t, db.Where("important_date_id = ? AND day = ?", first.ID, 3), &models.ContactReminder{}, 1)
}
