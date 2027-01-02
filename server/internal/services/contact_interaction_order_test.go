package services

import (
	"errors"
	"testing"
	"time"

	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
	"gorm.io/gorm"
)

func TestCalendarAfterInteraction(t *testing.T) {
	testCalendarAfterInteraction(t, nil, time.Date(2026, 8, 2, 10, 0, 0, 0, time.UTC))
}

func TestDelayedCalendarAcrossMidnight(t *testing.T) {
	previous := time.Date(2026, 11, 2, 0, 10, 0, 0, time.UTC)
	testCalendarAfterInteraction(t, &previous, previous.Add(2*time.Hour).In(time.FixedZone("west", -8*3600)))
}

func testCalendarAfterInteraction(t *testing.T, previous *time.Time, newer time.Time) {
	for _, kind := range []string{"post", "activity", "independent"} {
		t.Run(kind, func(t *testing.T) {
			f := setupPostTestFull(t)
			var user models.User
			check := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			check(f.db.First(&user).Error)
			v := f.vaultID
			svc := NewContactService(f.db)
			c, err := svc.CreateContact(v, user.ID, dto.CreateContactRequest{FirstName: "Oak", LastTalkedTo: previous, StayInTouchFrequencyDays: new(7)})
			check(err)
			dates := NewImportantDateService(f.db)
			d, err := dates.Create(c.ID, v, dto.CreateImportantDateRequest{Label: "Day", Month: new(1), Day: new(1), RemindMe: new(true)})
			check(err)

			older := newer.AddDate(-1, 0, 0)
			req := dto.UpdateContactRequest{FirstName: "Oak", LastTalkedTo: &older, StayInTouchFrequencyDays: new(7), ImportantDateChanges: &dto.ImportantDateChangesRequest{Update: []dto.UpdateImportantDateWithIDRequest{{ID: d.ID, ImportantDate: dto.UpdateImportantDateRequest{Label: "Day", Day: new(2), Month: new(1), RemindMe: new(true)}}}}}
			key, err := svc.PrepareProfileSubmission(c.ID, v, user.ID, "")
			check(err)
			req.SubmissionID = key.SubmissionID
			req.ChangedFields = &[]string{"last_talked_to"}
			if kind == "independent" {
				req.ChangedFields = &[]string{"first_name"}
				req.FirstName = "Redwood"
			}
			if kind == "activity" {
				var typ models.ActivityType
				check(f.db.First(&typ).Error)
				check(f.db.Model(&typ).Update("counts_as_interaction", true).Error)
				_, err = NewActivityService(f.db).Create(v, dto.ActivityUpsertRequest{PrimaryContactID: c.ID, ActivityTypeID: typ.ID, Title: "Visit", StartDate: &newer})
			} else {
				_, err = f.svc.Create(f.journalID, v, dto.CreatePostRequest{Title: "Visit", WrittenAt: newer, ContactIDs: []string{c.ID}, UpdateLastContacted: true})
			}
			check(err)
			var before, after models.Contact
			check(f.db.First(&before, "id=?", c.ID).Error)
			if before.StayInTouchTriggerDate == nil || !before.StayInTouchTriggerDate.Equal(newer.AddDate(0, 0, 7)) || before.LastTalkedTo == nil || !before.LastTalkedTo.Equal(newer) {
				t.Errorf("interaction did not update date: %+v", before.LastTalkedTo)
			}
			_, late := svc.UpdateContact(c.ID, v, user.ID, req)
			check(f.db.First(&after, "id=?", c.ID).Error)
			var final models.ContactImportantDate
			check(f.db.First(&final, d.ID).Error)
			var pending []models.ContactReminderScheduled
			check(f.db.Where("triggered_at IS NULL").Find(&pending).Error)
			if len(pending) != 1 {
				t.Fatal(len(pending))
			}
			t.Logf("%s %s interaction=%v trigger=%v delayed error=%v final=%v trigger=%v calendar=%d pending=%s", f.db.Dialector.Name(), kind, before.LastTalkedTo, before.StayInTouchTriggerDate, late, after.LastTalkedTo, after.StayInTouchTriggerDate, *final.Day, pending[0].ScheduledAt)
			var reminder models.ContactReminder
			check(f.db.First(&reminder, pending[0].ContactReminderID).Error)
			target := 1
			if kind == "independent" {
				target = 2
			}
			if (late == nil) != (kind == "independent") || late != nil && !errors.Is(late, ErrProfileSubmissionConflict) || !after.LastTalkedTo.Equal(newer) || *reminder.Day != target || *final.Day != target || pending[0].ScheduledAt.Day() != target {
				t.Error("delayed mixed request lost accepted interaction or rejected independent change")
			}
		})
	}
}

func TestInteractionRefreshesCatchUpPrompt(t *testing.T) {
	svc, v, u, _ := setupContactTest(t)
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now().UTC().Truncate(time.Second)
	older := now.AddDate(0, 0, -30)
	person := func(name string, last time.Time) string {
		c, err := svc.CreateContact(v, u, dto.CreateContactRequest{FirstName: name, LastTalkedTo: &last, StayInTouchFrequencyDays: new(7)})
		check(err)
		return c.ID
	}
	primary := person("Oak", older)
	newer := person("Pine", now)
	key, err := svc.PrepareProfileSubmission(newer, v, u, "")
	check(err)
	assertNext := func(id string, last time.Time, due bool) {
		t.Helper()
		var c models.Contact
		check(svc.db.First(&c, "id=?", id).Error)
		prompts, err := svc.ListCatchUpPrompts(v, u)
		check(err)
		found := false
		for _, p := range prompts {
			if p.ContactID == id {
				found = true
			}
		}
		t.Logf("interaction=%v trigger=%v due=%t", c.LastTalkedTo, c.StayInTouchTriggerDate, found)
		if c.LastTalkedTo == nil || !c.LastTalkedTo.Equal(last) || c.StayInTouchTriggerDate == nil || !c.StayInTouchTriggerDate.Equal(last.AddDate(0, 0, 7)) || found != due {
			t.Errorf("expected interaction %v and prompt due=%t", last, due)
		}
	}
	assertNext(primary, older, true)
	var typ models.ActivityType
	check(svc.db.First(&typ).Error)
	check(svc.db.Model(&typ).Update("counts_as_interaction", true).Error)
	activities := NewActivityService(svc.db)
	yesterday := now.AddDate(0, 0, -1)
	req := dto.ActivityUpsertRequest{PrimaryContactID: primary, ParticipantIDs: &[]string{newer}, ActivityTypeID: typ.ID, Title: "Visit", StartDate: &yesterday}
	event, err := activities.Create(v, req)
	check(err)
	assertNext(primary, yesterday, false)
	req.StartDate = &now
	_, err = activities.Update(v, event.ID, req)
	check(err)
	assertNext(primary, now, false)
	req.StartDate = &older
	_, err = activities.Update(v, event.ID, req)
	check(err)
	assertNext(primary, now, false)
	check(svc.db.Model(&typ).Update("counts_as_interaction", false).Error)
	tomorrow := now.AddDate(0, 0, 1)
	req.StartDate = &tomorrow
	_, err = activities.Create(v, req)
	check(err)
	assertNext(primary, now, false)
	assertNext(newer, now, false)
	_, err = svc.UpdateContact(newer, v, u, dto.UpdateContactRequest{ChangedFields: &[]string{"last_talked_to"}, LastTalkedTo: &yesterday, SubmissionID: key.SubmissionID})
	check(err)
}

func TestDelayedCalendarAfterProfileReference(t *testing.T) {
	for _, action := range []string{"merge", "delete", "bulk", "move", "template", "import", "sameImport", "independent"} {
		t.Run(action, func(t *testing.T) {
			move, _, v, away, u := setupContactMoveTest(t)
			svc := NewContactService(move.db)
			check := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			person := func(name string, ref *string) string {
				c, e := svc.CreateContact(v, u, dto.CreateContactRequest{FirstName: name, FirstMetThroughContactID: ref})
				check(e)
				return c.ID
			}
			target := person("Maple", nil)
			source := person("Oak", nil)
			other := person("Cedar", nil)
			owner := person("Birch", &source)
			dates := NewImportantDateService(svc.db)
			day, e := dates.Create(owner, v, dto.CreateImportantDateRequest{Label: "Festival", Day: new(1), Month: new(1), RemindMe: new(true)})
			check(e)
			key, e := svc.PrepareProfileSubmission(owner, v, u, "")
			check(e)
			req := dto.UpdateContactRequest{
				SubmissionID: key.SubmissionID, ChangedFields: &[]string{"first_met_through_contact_id"}, FirstMetThroughContactID: &other,
				ImportantDateChanges: &dto.ImportantDateChangesRequest{Update: []dto.UpdateImportantDateWithIDRequest{{
					ID: day.ID, ImportantDate: dto.UpdateImportantDateRequest{Label: "Festival", Day: new(2), Month: new(1), RemindMe: new(true)},
				}}},
			}
			var wantRef *string
			var wantTemplate *uint
			switch action {
			case "merge":
				_, e = svc.MergeContacts(v, u, reviewedContactMerge(t, svc, v, u, target, source))
				wantRef = &target
			case "delete":
				e = svc.DeleteContact(source, v)
			case "bulk":
				_, e = svc.DeleteContacts([]string{target, source}, v)
			case "move":
				_, e = move.Move(owner, v, away, u)
				check(e)
				_, e = move.Move(owner, away, v, u)
			case "template":
				create := func(name string) *uint {
					row, e := NewContactLayoutService(svc.db).Create(v, "en", dto.CreateContactLayoutTemplateRequest{Name: name})
					check(e)
					return &row.ID
				}
				wantTemplate = create("Family")
				wantRef = &source
				req.ChangedFields = &[]string{"template_id"}
				req.TemplateID = create("Friends")
				_, e = NewContactTemplateService(svc.db).UpdateTemplate(owner, v, u, dto.UpdateContactTemplateRequest{TemplateID: wantTemplate})
			case "import", "sameImport":
				introducer := target
				wantRef = &target
				if action == "sameImport" {
					introducer = source
					wantRef = &other
				}
				check(svc.db.Model(&models.Contact{}).Where("id=?", owner).UpdateColumn("distant_uuid", "owner").Error)
				check(svc.db.Model(&models.Contact{}).Where("id=?", introducer).UpdateColumn("distant_uuid", "introducer").Error)
				data := []byte(`{"version":"1.0-preview.1","account":{"uuid":"test-account","data":[{"count":2,"type":"contacts","values":[{"uuid":"owner","properties":{"first_name":"Birch","first_met_through":"introducer"}},{"uuid":"introducer","properties":{"first_name":"Tree"}}]}]}}`)
				imported, err := NewMonicaImportService(svc.db, "").Import(v, u, data)
				check(err)
				if len(imported.Errors) > 0 || imported.ImportedContacts != 0 {
					t.Fatal(imported)
				}
			case "independent":
				_, e = svc.ToggleArchive(owner, v, u)
				wantRef = &other
			}
			check(e)
			_, late := svc.UpdateContact(owner, v, u, req)
			wantDay := 1
			if action == "independent" || action == "sameImport" {
				check(late)
				wantDay = 2
			} else if !errors.Is(late, ErrProfileSubmissionConflict) {
				t.Errorf("expected conflict, got %v", late)
			}
			var c models.Contact
			check(svc.db.First(&c, "id=?", owner).Error)
			var d models.ContactImportantDate
			check(svc.db.First(&d, day.ID).Error)
			var pending []models.ContactReminderScheduled
			check(svc.db.Where("triggered_at IS NULL").Find(&pending).Error)
			retained := sameProfileValue(c.FirstMetThroughContactID, wantRef) && sameProfileValue(c.TemplateID, wantTemplate)
			t.Logf("%s late=%v reference retained=%t day=%d pending=%d", action, late, retained, *d.Day, len(pending))
			if !retained || *d.Day != wantDay || len(pending) != 1 || pending[0].ScheduledAt.UTC().Day() != wantDay {
				t.Error("wrong profile, calendar or schedule")
			}
		})
	}
}

func TestProfileOrderCompatibility(t *testing.T) {
	for _, resource := range []string{"profile", "profile:other"} {
		t.Run(resource, func(t *testing.T) {
			svc, v, u, _ := setupContactTest(t)
			c, err := svc.CreateContact(v, u, dto.CreateContactRequest{FirstName: "Birch"})
			checkDavPublication(t, err)
			key, err := svc.PrepareProfileSubmission(c.ID, v, u, "")
			checkDavPublication(t, err)
			order := models.ContactEditOrder{ContactID: c.ID, Resource: resource, Sequence: 1, ExpiresAt: time.Now().Add(time.Hour)}
			checkDavPublication(t, svc.db.Create(&order).Error)
			req := dto.UpdateContactRequest{SubmissionID: key.SubmissionID, ChangedFields: &[]string{"listed"}, Listed: new(false)}
			if _, err := svc.UpdateContact(c.ID, v, u, req); !errors.Is(err, ErrProfileSubmissionConflict) {
				t.Fatalf("ignored live %s: %v", resource, err)
			}
			checkDavPublication(t, svc.db.Model(&order).UpdateColumn("expires_at", time.Now().Add(-time.Hour)).Error)
			result, err := svc.UpdateContact(c.ID, v, u, req)
			checkDavPublication(t, err)
			if result.Listed {
				t.Fatal("archive did not apply after expiry")
			}
			calendarRowCount(t, svc.db.Where("resource=? AND expires_at>?", resource, time.Now()), &models.ContactEditOrder{}, 0)
		})
	}
}

func TestProfileActionOrderRollback(t *testing.T) {
	svc, v, u, _ := setupContactTest(t)
	c, err := svc.CreateContact(v, u, dto.CreateContactRequest{FirstName: "Birch"})
	checkDavPublication(t, err)
	key, err := svc.PrepareProfileSubmission(c.ID, v, u, "")
	checkDavPublication(t, err)
	failure := errors.New("archive interrupted")
	stop := true
	checkDavPublication(t, svc.db.Callback().Update().After("gorm:update").Register("profile:archive", func(tx *gorm.DB) {
		if stop && tx.Statement.Table == "contacts" && tx.RowsAffected == 1 {
			tx.AddError(failure)
		}
	}))
	if _, err := svc.ToggleArchive(c.ID, v, u); !errors.Is(err, failure) {
		t.Fatal(err)
	}
	stop = false
	calendarRowCount(t, svc.db.Where("listed=?", true), &models.Contact{}, 1)
	calendarRowCount(t, svc.db, &models.ContactEditOrder{}, 0)
	for range 2 {
		result, err := svc.UpdateContact(c.ID, v, u, dto.UpdateContactRequest{SubmissionID: key.SubmissionID, ChangedFields: &[]string{"listed"}, Listed: new(false)})
		checkDavPublication(t, err)
		if result.Listed {
			t.Fatal("reservation blocked after rollback")
		}
	}
	calendarRowCount(t, svc.db, &models.ContactEditOrder{}, 1)
}

// A post and an activity can share participants but only a later instant
// advances a contact's prompt or supersedes a pending profile edit.
func TestInteractionParticipantOrder(t *testing.T) {
	for _, kind := range []string{"activity", "post"} {
		t.Run(kind, func(t *testing.T) {
			f := setupPostTestFull(t)
			check := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			var user models.User
			check(f.db.First(&user).Error)
			contacts := NewContactService(f.db)
			instant := time.Date(2026, 11, 2, 2, 10, 0, 0, time.UTC)
			previous := instant.Add(-2 * time.Hour)
			western := instant.In(time.FixedZone("west", -8*3600))
			participant := func(name string, at *time.Time) string {
				row, err := contacts.CreateContact(f.vaultID, user.ID, dto.CreateContactRequest{FirstName: name, LastTalkedTo: at, StayInTouchFrequencyDays: new(7)})
				check(err)
				_, err = contacts.PrepareProfileSubmission(row.ID, f.vaultID, user.ID, "")
				check(err)
				return row.ID
			}
			first := participant("Alder", &previous)
			same := participant("Elm", &instant)
			fresh := participant("Fir", nil)
			checkContact := func(id string, want *time.Time, orders int64) {
				t.Helper()
				var c models.Contact
				check(f.db.First(&c, "id=?", id).Error)
				if want == nil && (c.LastTalkedTo != nil || c.StayInTouchTriggerDate != nil) || want != nil && (c.LastTalkedTo == nil || !c.LastTalkedTo.Equal(*want) || c.StayInTouchTriggerDate == nil || !c.StayInTouchTriggerDate.Equal(want.AddDate(0, 0, 7))) {
					t.Fatalf("last %v trigger %v want %v + 7 days", c.LastTalkedTo, c.StayInTouchTriggerDate, want)
				}
				calendarRowCount(t, f.db.Where("contact_id=?", id), &models.ContactEditOrder{}, orders)
			}
			var update func(*gorm.DB, time.Time) error
			if kind == "activity" {
				var typ models.ActivityType
				check(f.db.First(&typ).Error)
				check(f.db.Model(&typ).Update("counts_as_interaction", false).Error)
				req := dto.ActivityUpsertRequest{Title: "Walk", PrimaryContactID: first, ParticipantIDs: &[]string{same, fresh}, ActivityTypeID: typ.ID, StartDate: &western}
				event, err := NewActivityService(f.db).Create(f.vaultID, req)
				check(err)
				check(f.db.Model(&typ).Update("counts_as_interaction", true).Error)
				update = func(db *gorm.DB, when time.Time) error {
					req.StartDate = &when
					_, err := NewActivityService(db).Update(f.vaultID, event.ID, req)
					return err
				}
			} else {
				post, err := f.svc.Create(f.journalID, f.vaultID, dto.CreatePostRequest{Title: "Walk", WrittenAt: western, ContactIDs: []string{first, same, fresh}})
				check(err)
				update = func(db *gorm.DB, when time.Time) error {
					_, err := NewPostService(db).Update(post.ID, f.journalID, f.vaultID, dto.UpdatePostRequest{Title: "Walk", WrittenAt: when, UpdateLastContacted: true})
					return err
				}
			}
			checkContact(first, &previous, 0)
			checkContact(fresh, nil, 0)
			failure := errors.New("interaction order unavailable")
			blocked := true
			check(f.db.Callback().Create().After("gorm:create").Register("test:interaction_order", func(tx *gorm.DB) {
				if blocked && tx.Statement.Schema != nil && tx.Statement.Schema.Name == "ContactEditOrder" {
					tx.AddError(failure)
				}
			}))
			if err := update(f.db, western); !errors.Is(err, failure) {
				t.Fatalf("expected registration failure, got %v", err)
			}
			blocked = false
			checkContact(first, &previous, 0)
			checkContact(fresh, nil, 0)
			check(update(f.db, western))
			checkContact(first, &instant, 1)
			checkContact(fresh, &instant, 1)
			checkContact(same, &instant, 0)
			// Complete another writer after the old request begins, before it locks.
			later := instant.Add(time.Hour)
			pool, err := f.db.DB()
			check(err)
			pending := f.db.WithContext(t.Context())
			pending.Statement.ConnPool = &editBeforeTransaction{pool, func() {
				_, err := f.svc.Create(f.journalID, f.vaultID, dto.CreatePostRequest{Title: "Later", ContactIDs: []string{first}, WrittenAt: later, UpdateLastContacted: true})
				check(err)
			}}
			check(update(pending, previous))
			checkContact(first, &later, 1)
			checkContact(same, &instant, 0)
			checkContact(fresh, &instant, 1)
		})
	}
}
