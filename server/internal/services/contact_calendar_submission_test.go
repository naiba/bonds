package services

import (
	"context"
	"errors"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/emersion/go-vcard"
	"github.com/emersion/go-webdav/carddav"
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
				// The publication failure below requires a date exported by vCard.
				d, err := dates.Create(f.contactID, f.vaultID, dto.CreateImportantDateRequest{SubmissionID: key, SubmissionUserID: f.userID, Label: "Anniversary", Month: new(4), Day: new(9), RemindMe: new(true)})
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
			if got := f.expectPush(t, "date commit").Value(vcard.FieldAnniversary); got != "--0409" {
				t.Fatalf("published anniversary %q", got)
			}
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

func TestContactCalendarProfileWriteFaults(t *testing.T) {
	f := setupContactDetailPush(t)
	db := f.push.db
	svc := NewContactService(db)
	svc.SetDavPushService(f.push)
	key, err := svc.PrepareProfileSubmission(f.contactID, f.vaultID, f.userID, "")
	checkDavPublication(t, err)
	req := profileDateSubmission(key.SubmissionID)
	req.ChangedFields = &[]string{"first_name"}
	var original models.Contact
	checkDavPublication(t, db.First(&original, "id=?", f.contactID).Error)
	failure := errors.New("profile edit interrupted")
	var interrupt atomic.Value
	stop := func(tx *gorm.DB) {
		if interrupt.Load() != tx.Statement.Table || tx.Error != nil || tx.RowsAffected == 0 {
			return
		}
		// Do not mistake the SQLite write reservation for the profile update.
		if tx.Statement.Table == "contacts" && !slices.Contains(tx.Statement.Selects, "first_name") {
			return
		}
		tx.AddError(failure)
	}
	checkDavPublication(t, db.Callback().Create().After("gorm:create").Register("profile:order", stop))
	checkDavPublication(t, db.Callback().Update().After("gorm:update").Register("profile:merge", stop))
	write := func() (*dto.UpdateContactResponse, error) {
		return svc.UpdateContact(f.contactID, f.vaultID, f.userID, req)
	}
	for _, table := range []string{"contact_edit_orders", "contacts"} {
		interrupt.Store(table)
		if result, err := write(); !errors.Is(err, failure) || result != nil {
			t.Fatalf("after %s: %+v %v", table, result, err)
		}
		var after models.Contact
		checkDavPublication(t, db.First(&after, "id=?", f.contactID).Error)
		if ptrToStr(after.FirstName) != ptrToStr(original.FirstName) {
			t.Fatal("name escaped rollback")
		}
		calendarRowCount(t, db, &models.ContactEditOrder{}, 0)
		calendarRowCount(t, db, &models.ContactImportantDate{}, 0)
		calendarRowCount(t, db.Where("id = ? AND request_digest IS NULL", key.SubmissionID), &models.ContactProfileSubmission{}, 1)
		t.Logf("%s rolled back name, orders, dates and receipt", table)
	}
	interrupt.Store("")
	f.expectNoPush(t, "profile rollback")
	for range 2 {
		got, err := write()
		checkDavPublication(t, err)
		if got.FirstName != req.FirstName || len(got.CreatedImportantDateIDs) != 2 {
			t.Fatal("missing profile commit")
		}
	}
	f.expectPush(t, "profile commit")
	f.expectNoPush(t, "profile replay")
	calendarRowCount(t, db, &models.ContactEditOrder{}, 1)
	calendarRowCount(t, db, &models.ContactReminderScheduled{}, 2)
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

func TestContactCalendarAfterMerge(t *testing.T) {
	svc, vault, user, _ := setupContactTest(t)
	target, err := svc.CreateContact(vault, user, dto.CreateContactRequest{FirstName: "Cedar"})
	checkDavPublication(t, err)
	source, err := svc.CreateContact(vault, user, dto.CreateContactRequest{FirstName: "Juniper", Nickname: "Fern"})
	checkDavPublication(t, err)
	key := reserveCalendarEdit(t, svc.db, target.ID, vault, user, "profile", 0, "")
	merged, err := svc.MergeContacts(vault, user, reviewedContactMerge(t, svc, vault, user, target.ID, source.ID))
	checkDavPublication(t, err)
	if merged.Nickname != "Fern" {
		t.Fatal("merge did not adopt nickname")
	}
	_, err = svc.UpdateContact(target.ID, vault, user, dto.UpdateContactRequest{SubmissionID: key.SubmissionID, Nickname: "Larch", ChangedFields: &[]string{"nickname"}, ImportantDateChanges: &dto.ImportantDateChangesRequest{Create: []dto.CreateImportantDateRequest{{Label: "Festival", Month: new(1), Day: new(2), RemindMe: new(true)}}}})
	final, readErr := svc.EditSnapshot(target.ID, user, vault)
	checkDavPublication(t, readErr)
	if !errors.Is(err, ErrProfileSubmissionConflict) || final.Nickname != "Fern" || len(final.ImportantDates) != 0 {
		t.Fatalf("late mixed write after merge: err=%v nickname=%s dates=%d", err, final.Nickname, len(final.ImportantDates))
	}
}

func TestContactCalendarProfilePull(t *testing.T) {
	syncSvc, books, _, vault, user, _ := setupDavSyncTest(t)
	db := syncSvc.db
	profiles := NewContactService(db)
	dates := NewImportantDateService(db)
	c, err := profiles.CreateContact(vault, user, dto.CreateContactRequest{FirstName: "Cedar", LastName: "Tree"})
	checkDavPublication(t, err)
	var birth models.ContactImportantDateType
	checkDavPublication(t, db.First(&birth, "vault_id=? AND internal_type=?", vault, "birthdate").Error)
	d, err := dates.Create(c.ID, vault, dto.CreateImportantDateRequest{ContactImportantDateTypeID: &birth.ID, Year: new(1992), Month: new(1), Day: new(1), RemindMe: new(true)})
	checkDavPublication(t, err)
	sub, err := books.Create(vault, user, dto.CreateDavSubscriptionRequest{URI: "https://dav.example.com/people/", Username: "user", Password: "synthetic", SyncWay: SyncWayPull, AddressBookPath: "/people/"})
	checkDavPublication(t, err)
	path := "/people/cedar.vcf"
	checkDavPublication(t, upsertContactSubscriptionState(db, c.ID, sub.ID, path, "old"))
	checkDavPublication(t, db.Model(&models.AddressBookSubscription{}).Where("id = ?", sub.ID).Updates(map[string]any{"distant_sync_token": "start", "last_synchronized_at": time.Now().Add(time.Minute)}).Error)
	var contact models.Contact
	checkDavPublication(t, preloadContactVCardRelations(db).Take(&contact, "id=?", c.ID).Error)
	card := BuildContactVCard(&contact)
	card.SetName(&vcard.Name{GivenName: "Juniper", FamilyName: "Tree"})
	card.SetValue("FN", "Juniper Tree")
	revision := "name"
	client := &mockCardDAVClient{
		syncCollFn: func(context.Context, string, *carddav.SyncQuery) (*carddav.SyncResponse, error) {
			return &carddav.SyncResponse{SyncToken: revision, Updated: []carddav.AddressObject{{Path: path, ETag: revision}}}, nil
		},
		multiGetFn: func(context.Context, string, *carddav.AddressBookMultiGet) ([]carddav.AddressObject, error) {
			return []carddav.AddressObject{{Path: path, ETag: revision, Card: card}}, nil
		},
		putAddrObjFn: func(context.Context, string, vcard.Card) (*carddav.AddressObject, error) {
			t.Error("pull published")
			return nil, nil
		},
	}
	syncSvc.SetClientFactory(&mockCardDAVClientFactory{client: client})
	reserve := func() string { return reserveCalendarEdit(t, db, c.ID, vault, user, "profile", 0, "").SubmissionID }
	pull := func() {
		t.Helper()
		result, err := syncSvc.SyncSubscription(context.Background(), sub.ID, vault)
		checkDavPublication(t, err)
		var book models.AddressBookSubscription
		checkDavPublication(t, db.First(&book, "id = ?", sub.ID).Error)
		var state models.ContactSubscriptionState
		checkDavPublication(t, db.First(&state, "contact_id=?", c.ID).Error)
		t.Logf("pull %s updated=%d token=%s tag=%s queued=%v", revision, result.Updated, ptrToStr(book.DistantSyncToken), state.DistantEtag, state.PushRequested)
		if result.Updated != 1 || ptrToStr(book.DistantSyncToken) != revision || state.DistantEtag != revision || state.PushRequested {
			t.Fatal("incorrect pull checkpoint")
		}
	}
	old, independent := reserve(), reserve()
	pull()
	request := dto.UpdateContactRequest{FirstName: "Larch", ChangedFields: &[]string{"first_name"}, SubmissionID: old, ImportantDateChanges: &dto.ImportantDateChangesRequest{Update: []dto.UpdateImportantDateWithIDRequest{{ID: d.ID, ImportantDate: dto.UpdateImportantDateRequest{ContactImportantDateTypeID: &birth.ID, Year: new(1992), Month: new(1), Day: new(2)}}}}}
	_, err = profiles.UpdateContact(c.ID, vault, user, request)
	got, readErr := profiles.EditSnapshot(c.ID, user, vault)
	checkDavPublication(t, readErr)
	var pending []models.ContactReminderScheduled
	checkDavPublication(t, db.Find(&pending, "triggered_at IS NULL").Error)
	if err != ErrProfileSubmissionConflict || got.FirstName != "Juniper" || len(got.ImportantDates) != 1 || *got.ImportantDates[0].Day != 1 || len(pending) != 1 || pending[0].ScheduledAt.UTC().Day() != 1 {
		t.Fatalf("mixed write result=%v name=%s day=%d schedules=%d", err, got.FirstName, *got.ImportantDates[0].Day, len(pending))
	}
	revision = "etag-only"
	request.SubmissionID = reserve()
	pull()
	_, err = profiles.UpdateContact(c.ID, vault, user, dto.UpdateContactRequest{SubmissionID: independent, ChangedFields: &[]string{"first_met_at"}, FirstMetAt: new(time.Date(2025, 1, 2, 0, 0, 0, 0, time.UTC))})
	checkDavPublication(t, err)
	_, err = profiles.UpdateContact(c.ID, vault, user, request)
	checkDavPublication(t, err)
}

func TestContactCalendarDistinctFields(t *testing.T) {
	svc, vault, user, _ := setupContactTest(t)
	c, err := svc.CreateContact(vault, user, dto.CreateContactRequest{FirstName: "Cedar"})
	checkDavPublication(t, err)
	old := reserveCalendarEdit(t, svc.db, c.ID, vault, user, "profile", 0, "")
	_, err = svc.UpdateContact(c.ID, vault, user, dto.UpdateContactRequest{FirstName: "Juniper", ChangedFields: &[]string{"first_name"}})
	checkDavPublication(t, err)
	_, err = svc.UpdateContact(c.ID, vault, user, dto.UpdateContactRequest{FirstName: "Cedar", SubmissionID: old.SubmissionID, ChangedFields: &[]string{"first_met_at"}, FirstMetAt: new(time.Date(2025, 1, 2, 0, 0, 0, 0, time.UTC))})
	checkDavPublication(t, err)
	got, err := svc.EditSnapshot(c.ID, user, vault)
	checkDavPublication(t, err)
	if got.FirstName != "Juniper" || got.FirstMetAt == nil || got.FirstMetAt.Day() != 2 {
		t.Fatal("unrelated name and first meeting changes must both survive")
	}
}

func TestContactFavoriteSnapshotAndReceipt(t *testing.T) {
	move, contact, vault, _, user := setupContactMoveTest(t)
	db := move.db
	svc := NewContactService(db)
	var owner models.User
	checkDavPublication(t, db.First(&owner, "id=?", user).Error)
	other := models.User{AccountID: owner.AccountID, Email: "other-editor@example.org"}
	checkDavPublication(t, db.Create(&other).Error)
	checkDavPublication(t, db.Create(&models.UserVault{UserID: other.ID, VaultID: vault, Permission: models.PermissionEditor}).Error)
	for _, want := range []bool{true, false} {
		toggle, err := svc.ToggleFavorite(contact, user, vault)
		checkDavPublication(t, err)
		detail, err := svc.GetContact(contact, user, vault)
		checkDavPublication(t, err)
		var before, after models.ContactVaultUser
		checkDavPublication(t, db.Where("user_id=? AND contact_id=?", user, contact).First(&before).Error)
		snap, err := svc.EditSnapshot(contact, user, vault)
		checkDavPublication(t, err)
		separate, err := svc.EditSnapshot(contact, other.ID, vault)
		checkDavPublication(t, err)
		if separate.IsFavorite {
			t.Fatal("another user's favorite leaked")
		}
		assertRecipientCount(t, db, &models.ContactVaultUser{}, "user_id", other.ID, 0)
		saved, err := svc.UpdateContact(contact, vault, user, dto.UpdateContactRequest{FirstName: "Ash"})
		checkDavPublication(t, err)
		checkDavPublication(t, db.First(&after, before.ID).Error)
		t.Logf("want=%t detail=%t snapshot=%t saved=%t extra visits=%d", want, detail.IsFavorite, snap.IsFavorite, saved.IsFavorite, after.NumberOfViews-before.NumberOfViews)
		if toggle.IsFavorite != want || detail.IsFavorite != want || snap.IsFavorite != want || saved.IsFavorite != want || after.NumberOfViews != before.NumberOfViews {
			t.Error("favorite mismatch or additional view")
		}
	}
}

func TestContactEditRecoveryKeepsOrder(t *testing.T) {
	for _, kind := range []string{"profile", "date", "reminder", "del_date", "del_reminder"} {
		t.Run(kind, func(t *testing.T) {
			move, contact, vault, _, user := setupContactMoveTest(t)
			db := move.db
			dates, reminders := NewImportantDateService(db), NewReminderService(db)
			date, err := dates.Create(contact, vault, dto.CreateImportantDateRequest{Label: "Garden", Day: new(1), Month: new(4), RemindMe: new(true)})
			checkDavPublication(t, err)
			var linked models.ContactReminder
			checkDavPublication(t, db.First(&linked, "important_date_id=?", date.ID).Error)
			target := date.ID
			switch kind {
			case "profile":
				target = 0
			case "reminder", "del_reminder":
				target = linked.ID
			}
			reserve := func(previous string) string {
				receipt := reserveCalendarEdit(t, db, contact, vault, user, kind, target, previous)
				if receipt.PreviousCommitted {
					t.Fatal("conflict acknowledged as committed")
				}
				return receipt.SubmissionID
			}
			save := func(key, label string) error {
				edit := dto.UpdateImportantDateRequest{Label: label, Day: new(2), Month: new(4)}
				switch kind {
				case "profile":
					_, err := NewContactService(db).UpdateContact(contact, vault, user, dto.UpdateContactRequest{SubmissionID: key, FirstName: "Old", ImportantDateChanges: &dto.ImportantDateChangesRequest{Update: []dto.UpdateImportantDateWithIDRequest{{ID: date.ID, ImportantDate: edit}}}})
					return err
				case "reminder":
					_, err := reminders.Update(target, contact, vault, dto.UpdateReminderRequest{SubmissionID: key, SubmissionUserID: user, Label: label, Type: "recurring_year", Month: new(4), Day: new(2)})
					return err
				case "del_date":
					return dates.DeleteWithSubmission(target, contact, vault, user, key)
				case "del_reminder":
					return reminders.DeleteWithSubmission(target, contact, vault, user, key)
				default:
					edit.SubmissionID, edit.SubmissionUserID = key, user
					_, err := dates.Update(target, contact, vault, edit)
					return err
				}
			}
			original := reserve("")
			newer := reserveCalendarEdit(t, db, contact, vault, user, "date", date.ID, "")
			_, err = dates.Update(date.ID, contact, vault, dto.UpdateImportantDateRequest{SubmissionID: newer.SubmissionID, SubmissionUserID: user, Label: "Current", Day: new(3), Month: new(4)})
			checkDavPublication(t, err)
			if err := save(original, "Draft"); !errors.Is(err, ErrProfileSubmissionConflict) {
				t.Fatalf("expected initial conflict, got %v", err)
			}
			// Lose both the refusal and the first resolution response.
			reserve(original)
			retry := reserve(original)
			err = save(retry, "Revised")
			var saved models.ContactImportantDate
			var reminder models.ContactReminder
			checkDavPublication(t, db.Where("id=?", date.ID).Limit(1).Find(&saved).Error)
			checkDavPublication(t, db.Where("id=?", linked.ID).Limit(1).Find(&reminder).Error)
			t.Logf("retry=%v date=%q reminder=%q", err, saved.Label, reminder.Label)
			if !errors.Is(err, ErrProfileSubmissionConflict) || saved.Label != "Current" || *saved.Day != 3 || reminder.Label != "Current" || *reminder.Day != 3 {
				t.Fatal("resolution bypassed newer edit")
			}
			calendarRowCount(t, db.Where("contact_reminder_id=?", linked.ID), &models.ContactReminderScheduled{}, 1)
		})
	}
}

func TestImportantDateLegacyRenameKeepsSchedule(t *testing.T) {
	for _, entry := range []string{"date", "profile"} {
		t.Run(entry, func(t *testing.T) {
			ctx := setupImportantDateTest(t)
			check := func(err error) { t.Helper(); checkDavPublication(t, err) }
			d := models.ContactImportantDate{ContactID: ctx.contactID, Label: "Festival", CalendarType: "lunar", DatePrecision: "full", OriginalYear: new(2000), OriginalMonth: new(1), OriginalDay: new(31), Year: new(2000), Month: new(3), Day: new(5), RemindMe: true}
			check(ctx.db.Create(&d).Error)
			for i, label := range []string{"Festival", "Prepare"} {
				r := models.ContactReminder{ContactID: d.ContactID, ImportantDateID: &d.ID, Label: label, Type: "recurring_year", Month: new(4), Day: new(i + 1), CalendarType: "gregorian"}
				check(createScheduledReminder(ctx.db, ctx.vaultID, &r, nil))
			}
			schedules := func() []models.ContactReminderScheduled {
				var rows []models.ContactReminderScheduled
				check(ctx.db.Order("id").Find(&rows).Error)
				return rows
			}
			before := schedules()
			if len(before) != 2 {
				t.Fatalf("initial schedules=%d", len(before))
			}
			rename := dto.UpdateImportantDateRequest{ChangedFields: &[]string{"label"}, Label: "Garden"}
			if entry == "date" {
				_, err := ctx.svc.Update(d.ID, d.ContactID, ctx.vaultID, rename)
				check(err)
			} else {
				_, err := NewContactService(ctx.db).UpdateContact(d.ContactID, ctx.vaultID, ctx.userID, dto.UpdateContactRequest{ChangedFields: &[]string{}, ImportantDateChanges: &dto.ImportantDateChangesRequest{Update: []dto.UpdateImportantDateWithIDRequest{{ID: d.ID, ImportantDate: rename}}}})
				check(err)
			}
			var stored models.ContactImportantDate
			check(ctx.db.First(&stored, d.ID).Error)
			after := schedules()
			t.Logf("remind=%v schedules=%d -> %d", stored.RemindMe, len(before), len(after))
			if !stored.RemindMe || stored.Label != "Garden" || *stored.OriginalDay != 31 || len(after) != 2 {
				t.Fatal("rename lost a linked reminder")
			}
			for i, row := range before {
				var r models.ContactReminder
				check(ctx.db.First(&r, row.ContactReminderID).Error)
				if r.Label != []string{"Garden", "Prepare"}[i] || *r.Day != i+1 || *r.Month != 4 || *r.ImportantDateID != d.ID || after[i].ID != row.ID || after[i].ContactReminderID != r.ID || !after[i].ScheduledAt.Equal(row.ScheduledAt) || after[i].UserNotificationChannelID != row.UserNotificationChannelID {
					t.Fatal("rename moved a delivery or lost an independent title")
				}
			}
			_, err := ctx.svc.Update(d.ID, d.ContactID, ctx.vaultID, dto.UpdateImportantDateRequest{ChangedFields: &[]string{"remind_me"}, RemindMe: new(false)})
			check(err)
			calendarRowCount(t, ctx.db, &models.ContactReminder{}, 0)
			calendarRowCount(t, ctx.db, &models.ContactReminderScheduled{}, 0)
		})
	}
}

func TestContactEditResolutionReplay(t *testing.T) {
	move, contact, vault, _, user := setupContactMoveTest(t)
	db := move.db
	reserve := func(previous string) string {
		return reserveCalendarEdit(t, db, contact, vault, user, "date", 0, previous).SubmissionID
	}
	initial := reserve("")
	first, second := reserve(initial), reserve(initial)
	create := func(key string) uint {
		date, err := NewImportantDateService(db).Create(contact, vault, dto.CreateImportantDateRequest{SubmissionID: key, SubmissionUserID: user, Label: "Visit", Month: new(4), Day: new(1), RemindMe: new(true)})
		checkDavPublication(t, err)
		return date.ID
	}
	a, b := create(first), create(second)
	t.Logf("replayed resolution date IDs %d and %d", a, b)
	if a != b {
		t.Fatal("two deliveries of the resolution duplicated a date")
	}
	calendarRowCount(t, db, &models.ContactReminderScheduled{}, 1)
	var old, replacement models.ContactProfileSubmission
	checkDavPublication(t, db.First(&old, "id=?", initial).Error)
	checkDavPublication(t, db.First(&replacement, "id=?", second).Error)
	if old.Sequence != replacement.Sequence || !old.ExpiresAt.Equal(replacement.ExpiresAt) {
		t.Fatal("resolution outlived original order protection")
	}
}

func TestContactLabelLostConflict(t *testing.T) {
	svc, c, v, db := setupContactLabelTest(t)
	a := createTestLabel(t, db, v)
	var member models.UserVault
	checkDavPublication(t, db.First(&member, "vault_id=?", v).Error)
	pivot, err := svc.Add(c, v, dto.AddContactLabelRequest{LabelID: a.ID})
	checkDavPublication(t, err)
	reserve := func(previous string) string {
		return reserveCalendarEdit(t, db, c, v, member.UserID, "label", a.ID, previous).SubmissionID
	}
	remove := func(key string) error { return svc.RemoveWithSubmission(c, v, pivot.ID, &a.ID, member.UserID, key) }
	old := reserve("")
	_, err = svc.Update(c, v, pivot.ID, dto.UpdateContactLabelRequest{LabelID: a.ID})
	checkDavPublication(t, err)
	if !errors.Is(remove(old), ErrProfileSubmissionConflict) {
		t.Fatal("initial stale removal accepted")
	}
	err = remove(reserve(old))
	rows, readErr := svc.List(c, v)
	checkDavPublication(t, readErr)
	t.Logf("retry=%v retained=%d", err, len(rows))
	if !errors.Is(err, ErrProfileSubmissionConflict) || len(rows) != 1 || rows[0].ID != pivot.ID {
		t.Fatal("recovered removal revoked a newer choice")
	}
	checkDavPublication(t, remove(reserve("")))
	calendarRowCount(t, db, &models.ContactLabel{}, 0)
}

func TestFavoriteDuplicateHistory(t *testing.T) {
	move, contact, vault, _, user := setupContactMoveTest(t)
	svc := NewContactService(move.db)
	_, err := svc.ToggleFavorite(contact, user, vault)
	checkDavPublication(t, err)
	extra := models.ContactVaultUser{ContactID: contact, VaultID: vault, UserID: user, IsFavorite: true, NumberOfViews: 7}
	checkDavPublication(t, move.db.Create(&extra).Error)
	var history []models.ContactVaultUser
	checkDavPublication(t, move.db.Where("contact_id=? AND user_id=?", contact, user).Order("id").Find(&history).Error)
	if len(history) != 2 || !history[0].IsFavorite || !history[1].IsFavorite {
		t.Fatal("expected two historical favorites")
	}
	for _, want := range []bool{false, true} {
		receipt, err := svc.ToggleFavorite(contact, user, vault)
		checkDavPublication(t, err)
		list, _, err := svc.ListContacts(vault, user, 1, 20, "", "", "favorites")
		checkDavPublication(t, err)
		var after []models.ContactVaultUser
		checkDavPublication(t, move.db.Where("contact_id=? AND user_id=?", contact, user).Order("id").Find(&after).Error)
		t.Logf("favorite=%t receipt=%t filtered=%d history=%d", want, receipt.IsFavorite, len(list), len(after))
		if receipt.IsFavorite != want || (len(list) == 1) != want || len(after) != len(history) {
			t.Fatal("favorite filter disagrees with the saved choice")
		}
		for i, row := range after {
			if row.ID != history[i].ID || row.IsFavorite != want || row.NumberOfViews != history[i].NumberOfViews {
				t.Fatal("favorite write lost history or left a stale favorite")
			}
		}
	}
}
