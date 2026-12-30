package services

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-vcard"
	"github.com/emersion/go-webdav/carddav"
	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
	"github.com/naiba/bonds/internal/testutil"
	"gorm.io/gorm"
)

func TestDavContactBirthdayCommit(t *testing.T) {
	for _, mode := range []string{"create", "update", "remove", "csv", "rollback"} {
		t.Run(mode, func(t *testing.T) {
			pull, books, cards, vault, user, _ := setupDavSyncTest(t)
			db := pull.db
			var birth models.ContactImportantDateType
			checkDavPublication(t, db.First(&birth, "internal_type=?", "birthdate").Error)
			birthday := dto.CreateImportantDateRequest{Label: "Birthday", ContactImportantDateTypeID: &birth.ID, DatePrecision: "full", Year: new(1992), Month: new(4), Day: new(10), RemindMe: new(true)}
			var date models.ContactImportantDate
			if mode != "create" && mode != "csv" {
				createPublishedBirthday(t, db, vault, user)
				checkDavPublication(t, db.First(&date).Error)
			}
			prefixes := map[string]string{}
			for _, prefix := range []string{"/pine/", "/ash/"} {
				book, err := books.Create(vault, user, dto.CreateDavSubscriptionRequest{URI: "https://dav.example.test/", AddressBookPath: prefix, Username: "reader", Password: "synthetic", SyncWay: SyncWayPush})
				checkDavPublication(t, err)
				prefixes[book.ID] = prefix
				if date.ID != 0 && mode != "rollback" {
					checkDavPublication(t, upsertContactSubscriptionState(db, date.ContactID, book.ID, prefix+date.ContactID+".vcf", "original"))
				}
			}
			pub := NewDavPushService(db, books, cards)
			contacts := NewContactService(db)
			contacts.SetDavPushService(pub)
			interrupt := testutil.InterruptDavPublisher(t, db)
			wait := interrupt()
			failure := errors.New("second destination failed")
			if mode == "rollback" {
				count := 0
				checkDavPublication(t, db.Callback().Create().Before("gorm:create").Register("test:reject_second_book", func(tx *gorm.DB) {
					if tx.Statement.Table == "contact_subscription_states" {
						count++
						if count == 2 {
							tx.AddError(failure)
						}
					}
				}))
			}
			want := "19920410"
			switch mode {
			case "create":
				_, err := contacts.CreateContact(vault, user, dto.CreateContactRequest{FirstName: "River", ImportantDates: []dto.CreateImportantDateRequest{birthday}})
				checkDavPublication(t, err)
			case "csv":
				csv := NewCSVImportService(db)
				csv.SetDavPushService(pub)
				result, err := csv.Import(vault, user, csvData([]string{"name", "birthday"}, []string{"River", "1992-04-10"}), dto.CSVColumnMapping{FirstName: "name", Birthday: "birthday"})
				checkDavPublication(t, err)
				if result.ImportedContacts != 1 || len(result.Errors) != 0 {
					t.Fatal(result)
				}
			default:
				changes := &dto.ImportantDateChangesRequest{Update: []dto.UpdateImportantDateWithIDRequest{{ID: date.ID, ImportantDate: dto.UpdateImportantDateRequest(birthday)}}}
				if mode == "remove" {
					want = ""
					changes = &dto.ImportantDateChangesRequest{Delete: []uint{date.ID}}
				}
				_, err := contacts.UpdateContact(date.ContactID, vault, user, dto.UpdateContactRequest{FirstName: "River", ImportantDateChanges: changes})
				if mode == "rollback" {
					if !errors.Is(err, failure) {
						t.Fatalf("expected publication error, got %v", err)
					}
					var n int64
					checkDavPublication(t, db.Model(&models.ContactSubscriptionState{}).Count(&n).Error)
					checkDavPublication(t, db.First(&date).Error)
					var schedules []models.ContactReminderScheduled
					checkDavPublication(t, db.Find(&schedules).Error)
					if n != 0 || *date.Day != 9 || len(schedules) != 1 || !strings.HasSuffix(ptrToStr(schedules[0].StartDate), "-04-09") {
						t.Fatal("partial edit after registration failure")
					}
					return
				}
				checkDavPublication(t, err)
			}
			wait()
			var contact models.Contact
			checkDavPublication(t, db.Take(&contact).Error)
			waitForContactDAVLockRemoval(t, &pub.operationLocks, contact.ID)
			var schedules []models.ContactReminderScheduled
			checkDavPublication(t, db.Where("triggered_at IS NULL").Find(&schedules).Error)
			if mode == "csv" || mode == "remove" {
				if len(schedules) != 0 {
					t.Fatal("unexpected reminder")
				}
			} else if len(schedules) != 1 || !strings.HasSuffix(ptrToStr(schedules[0].StartDate), "-04-10") {
				t.Fatal("missing or stale schedule")
			}
			writes := map[string]int{}
			factory := &mockCardDAVClientFactory{client: &mockCardDAVClient{putAddrObjFn: func(ctx context.Context, path string, card vcard.Card) (*carddav.AddressObject, error) {
				c := ctx.Value(davConditionKey{}).(*davWriteCondition)
				c.sent = true
				writes[path]++
				tag := ""
				if date.ID != 0 {
					tag = "original"
				}
				if c.etag != tag || card.Value("UID") != contact.ID || strings.ReplaceAll(card.Value("BDAY"), "-", "") != want {
					t.Errorf("unexpected birthday publication at %s", path)
				}
				return &carddav.AddressObject{Path: path, Card: card, ETag: "published"}, nil
			}}}
			for range 2 {
				for id := range prefixes {
					worker := NewDavSyncService(db, books, cards)
					worker.SetClientFactory(factory)
					_, err := worker.SyncSubscription(t.Context(), id, vault)
					checkDavPublication(t, err)
				}
			}
			for id, prefix := range prefixes {
				path := prefix + contact.ID + ".vcf"
				if writes[path] != 1 {
					t.Fatalf("wanted one PUT per book, got %v", writes)
				}
				var state models.ContactSubscriptionState
				checkDavPublication(t, db.Take(&state, "address_book_subscription_id=?", id).Error)
				if state.DistantURI != path || state.DistantEtag != "published" || state.PushRequested || state.PushLeaseUntil != nil {
					t.Fatal("publication not completed")
				}
			}
		})
	}
}

// A REPORT can see a committed PUT while the publisher is still waiting
// for its response. Expire the lease at that boundary, then deliver the
// original receipt after another worker has finished.
func TestDavBirthdayRestartAfterReport(t *testing.T) {
	for _, mode := range []string{"confirmed", "newer", "before_stage", "before_report"} {
		t.Run(mode, func(t *testing.T) {
			pull, books, cards, vault, user, _ := setupDavSyncTest(t)
			db := pull.db
			id := createPublishedBirthday(t, db, vault, user)
			book := createPushSubscription(t, books, vault, user, SyncWayBoth)
			var sub models.AddressBookSubscription
			var contact models.Contact
			checkDavPublication(t, db.First(&sub, "id=?", book.ID).Error)
			checkDavPublication(t, db.First(&contact, "id=?", id).Error)
			card, err := cards.ExportContactToVCard(id, vault)
			checkDavPublication(t, err)
			path := book.URI + id + ".vcf"
			remote := carddav.AddressObject{Path: path, Card: card, ETag: "edition"}
			if mode == "before_stage" {
				checkDavPublication(t, upsertContactSubscriptionState(db, id, book.ID, path, remote.ETag))
				editPublishedBirthday(t, db, id, vault, 10)
				checkDavPublication(t, db.First(&contact, "id=?", id).Error)
				card, err = cards.ExportContactToVCard(id, vault)
				checkDavPublication(t, err)
			}
			digest := davCardDigest(card)
			claim, _, err := reserveDavPush(db, &sub, &contact, digest, time.Now().Add(time.Minute))
			checkDavPublication(t, err)
			writes := 0
			client := &mockCardDAVClient{
				queryFn: func(context.Context, string, *carddav.AddressBookQuery) ([]carddav.AddressObject, error) {
					return []carddav.AddressObject{remote}, nil
				},
				putAddrObjFn: func(ctx context.Context, uri string, out vcard.Card) (*carddav.AddressObject, error) {
					c := ctx.Value(davConditionKey{}).(*davWriteCondition)
					if c.etag != remote.ETag || uri != path {
						t.Error("incorrect conditional update")
					}
					c.sent = true
					writes++
					remote = carddav.AddressObject{Path: uri, Card: out, ETag: "updated"}
					return &remote, nil
				}}
			factory := &mockCardDAVClientFactory{client: client}
			restart := func() {
				worker := NewDavSyncService(db, books, cards)
				worker.SetClientFactory(factory)
				result, err := worker.SyncSubscription(t.Context(), book.ID, vault)
				checkDavPublication(t, err)
				if result.Errors+result.Created+result.Deleted+result.Updated != 0 {
					t.Fatal(result)
				}
			}
			edit := func() {
				var date models.ContactImportantDate
				checkDavPublication(t, db.First(&date).Error)
				pub := NewDavPushService(db, books, cards)
				dates := NewImportantDateService(db)
				dates.SetDavPushService(pub)
				wait := testutil.InterruptDavPublisher(t, db)()
				_, err := dates.Update(date.ID, id, vault, dto.UpdateImportantDateRequest{Label: date.Label, ContactImportantDateTypeID: date.ContactImportantDateTypeID, DatePrecision: "full", Year: date.Year, Month: date.Month, Day: new(10), RemindMe: new(true)})
				checkDavPublication(t, err)
				wait()
				waitForContactDAVLockRemoval(t, &pub.operationLocks, id)
			}
			if mode != "before_stage" {
				checkDavPublication(t, stageDavWrite(db, &sub, &claim, &davWriteCondition{path: path}, digest))
				if mode == "before_report" {
					edit()
				}
				restart()
				var row models.ContactSubscriptionState
				checkDavPublication(t, db.First(&row, claim.ID).Error)
				if row.DistantEtag != "edition" || row.CardDigest != "" || row.PendingCreate || row.PushRequested != (mode == "before_report") {
					t.Fatalf("REPORT did not confirm staged version: %+v", row)
				}
				if mode == "newer" {
					edit()
				}
			}
			checkDavPublication(t, db.Model(&claim).Where("push_lease_until IS NOT NULL").UpdateColumn("push_lease_until", time.Now().UTC().Add(-time.Minute)).Error)
			restart()
			if mode != "before_stage" {
				_, _, err := finishDavPush(db, claim, davPushFinished, &contact, digest, &davPushReceipt{book: &sub, path: path, etag: "edition"})
				if err != nil && !errors.Is(err, errDavObjectChanged) {
					t.Fatal(err)
				}
			}
			restart()
			expected, day := 1, "19920410"
			if mode == "confirmed" {
				expected = 0
				day = "19920409"
			}
			var schedules []models.ContactReminderScheduled
			checkDavPublication(t, db.Where("triggered_at IS NULL").Find(&schedules).Error)
			if len(schedules) != 1 || !strings.HasSuffix(ptrToStr(schedules[0].StartDate), "-04-"+day[6:]) {
				t.Fatal("expected a single matching birthday schedule")
			}
			var final models.ContactSubscriptionState
			checkDavPublication(t, db.First(&final, claim.ID).Error)
			if writes != expected || strings.ReplaceAll(remote.Card.Value("BDAY"), "-", "") != day || final.DistantEtag != remote.ETag || final.PushRequested || final.PushLeaseUntil != nil {
				t.Fatalf("extra PUTs=%d, birthday=%s state=%+v", writes, remote.Card.Value("BDAY"), final)
			}
		})
	}
}

func TestDavUnchangedCalendarProjection(t *testing.T) {
	for _, mode := range []string{"create", "update", "delete", "profile", "birthday reminder", "second anniversary"} {
		t.Run(mode, func(t *testing.T) {
			f := setupContactDetailPush(t)
			db := f.push.db
			dates := NewImportantDateService(db)
			req := dto.CreateImportantDateRequest{Label: "Concert", Day: new(7), Month: new(4), Year: new(1995), DatePrecision: "full"}
			if mode == "birthday reminder" {
				var birth models.ContactImportantDateType
				checkDavPublication(t, db.First(&birth, "vault_id = ? AND internal_type = ?", f.vaultID, "birthdate").Error)
				req.ContactImportantDateTypeID = &birth.ID
			}
			if mode == "second anniversary" {
				req.Label = "Anniversary"
			}
			first, err := dates.Create(f.contactID, f.vaultID, req)
			checkDavPublication(t, err)
			checkDavPublication(t, upsertContactSubscriptionState(db, f.contactID, f.subscriptionID, "/people/calendar.vcf", "original"))
			checkDavPublication(t, db.Model(&models.ContactSubscriptionState{}).Where("contact_id = ?", f.contactID).Updates(map[string]any{"scheduled_attempts": 3, "push_requested": true}).Error)
			dates.SetDavPushService(f.push)
			// Inspect the durable decision before any asynchronous worker can claim
			// the mapping. A stopped request must stay stopped even after restart.
			release := f.push.operationLocks.lock(f.contactID)
			defer release()
			req.RemindMe = new(true)
			if mode != "birthday reminder" {
				req.Day = new(8)
			}
			switch mode {
			case "create", "second anniversary":
				_, err = dates.Create(f.contactID, f.vaultID, req)
			case "update", "birthday reminder":
				_, err = dates.Update(first.ID, f.contactID, f.vaultID, dto.UpdateImportantDateRequest(req))
			case "delete":
				err = dates.Delete(first.ID, f.contactID, f.vaultID)
			case "profile":
				contacts := NewContactService(db)
				contacts.SetDavPushService(f.push)
				_, err = contacts.UpdateContact(f.contactID, f.vaultID, f.userID, dto.UpdateContactRequest{FirstName: "Remote", ImportantDateChanges: &dto.ImportantDateChangesRequest{Create: []dto.CreateImportantDateRequest{req}}})
			}
			checkDavPublication(t, err)
			var state models.ContactSubscriptionState
			checkDavPublication(t, db.Take(&state, "contact_id = ?", f.contactID).Error)
			t.Logf("after %s: scheduled attempts %d, queued %t", mode, state.ScheduledAttempts, state.PushRequested)
			if state.ScheduledAttempts != 3 || !state.PushRequested || state.DistantEtag != "original" {
				t.Error("unchanged card restarted exhausted publication")
			}
			rows, err := dates.List(f.contactID, f.vaultID)
			checkDavPublication(t, err)
			if mode == "delete" {
				if len(rows) != 0 {
					t.Fatal("ordinary date not deleted")
				}
			} else if len(rows) == 0 || !rows[0].RemindMe || *rows[0].Day != *req.Day {
				t.Fatal("local date or linked reminder not saved")
			}
		})
	}
}

func TestDavCalendarReclassification(t *testing.T) {
	f := setupContactDetailPush(t)
	dates := NewImportantDateService(f.push.db)
	dates.SetDavPushService(f.push)
	req := dto.CreateImportantDateRequest{Label: "Anniversary", Day: new(7), Month: new(4), Year: new(1995), DatePrecision: "full"}
	first, err := dates.Create(f.contactID, f.vaultID, req)
	checkDavPublication(t, err)
	verify := func(day string) {
		t.Helper()
		if got := f.expectPush(t, "anniversary changed").Value(vcard.FieldAnniversary); got != day {
			t.Fatalf("anniversary %q want %q", got, day)
		}
	}
	verify("1995-04-07")
	req.Day = new(8)
	second, err := dates.Create(f.contactID, f.vaultID, req)
	checkDavPublication(t, err)
	req.Label = "Concert"
	req.Day = new(7)
	_, err = dates.Update(first.ID, f.contactID, f.vaultID, dto.UpdateImportantDateRequest(req))
	checkDavPublication(t, err)
	verify("1995-04-08")
	checkDavPublication(t, dates.Delete(second.ID, f.contactID, f.vaultID))
	verify("")
	contacts := NewContactService(f.push.db)
	contacts.SetDavPushService(f.push)
	_, err = contacts.UpdateContact(f.contactID, f.vaultID, f.userID, dto.UpdateContactRequest{FirstName: "Meadow", ImportantDateChanges: &dto.ImportantDateChangesRequest{Delete: []uint{first.ID}}})
	checkDavPublication(t, err)
	if f.expectPush(t, "mixed name and ordinary date").Value(vcard.FieldFormattedName) != "Meadow" {
		t.Fatal("missing profile change")
	}
}
