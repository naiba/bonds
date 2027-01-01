package services

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-vcard"
	"github.com/emersion/go-webdav/carddav"
	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
	"github.com/naiba/bonds/internal/search"
	"gorm.io/gorm"
)

func TestDavSyncBirthdayChanges(t *testing.T) {
	for _, edit := range []string{
		"module_create", "module_update", "module_delete", "profile_create", "profile_update", "profile_delete",
		"calendar_update", "calendar_delete", "reclassify", "anniversary_create", "remote_update",
	} {
		checkSnapshot := func(t *testing.T, snapshot string) {
			svc, subscriptions, _, vault, user, _ := setupDavSyncTest(t)
			db := svc.db
			check := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			sub, err := subscriptions.Create(vault, user, dto.CreateDavSubscriptionRequest{
				URI: "https://dav.example.com/contacts/", Username: "user", Password: "pwd", SyncWay: SyncWayPull,
			})
			check(err)
			const path = "/contacts/birthday.vcf"
			card := makeVCard("Calendar", "Reader", "person")
			if !strings.HasSuffix(edit, "_create") {
				card.SetValue(vcard.FieldBirthday, "1990-01-10")
			}
			obj := carddav.AddressObject{Path: path, ETag: "initial", Card: card}
			client := &mockCardDAVClient{
				syncCollFn: func(context.Context, string, *carddav.SyncQuery) (*carddav.SyncResponse, error) {
					return &carddav.SyncResponse{SyncToken: obj.ETag, Updated: []carddav.AddressObject{obj}}, nil
				},
				multiGetFn: func(context.Context, string, *carddav.AddressBookMultiGet) ([]carddav.AddressObject, error) {
					return []carddav.AddressObject{obj}, nil
				},
			}
			svc.SetClientFactory(&mockCardDAVClientFactory{client: client})
			pull := func(created, updated, skipped int) {
				t.Helper()
				r, err := svc.SyncSubscription(context.Background(), sub.ID, vault)
				check(err)
				if r.Created != created || r.Updated != updated || r.Skipped != skipped || r.Errors != 0 {
					t.Fatalf("pull %s: %+v", obj.ETag, r)
				}
			}
			pull(1, 0, 0)
			var c models.Contact
			check(db.First(&c, "vault_id = ? AND distant_uri = ?", vault, path).Error)
			var birth models.ContactImportantDateType
			check(db.First(&birth, "vault_id = ? AND internal_type = ?", vault, "birthdate").Error)
			dates := NewImportantDateService(db)
			req := dto.CreateImportantDateRequest{Label: "Birthday", ContactImportantDateTypeID: &birth.ID, Year: new(1990), Month: new(1), Day: new(11), DatePrecision: "full", CalendarType: "gregorian", RemindMe: new(true)}
			var date models.ContactImportantDate
			if !strings.HasSuffix(edit, "_create") {
				check(db.First(&date, "contact_id = ?", c.ID).Error)
				// Turning on a reminder alone does not change the BDAY projection.
				enable := dto.UpdateImportantDateRequest(req)
				enable.Day = new(10)
				_, err = dates.Update(date.ID, c.ID, vault, enable)
				check(err)
				check(db.First(&date, date.ID).Error)
			}
			applyEdit := func() {
				var changes dto.ImportantDateChangesRequest
				switch edit {
				case "module_create", "anniversary_create":
					if edit == "anniversary_create" {
						req.Label = "Anniversary"
						req.ContactImportantDateTypeID = nil
					}
					_, err = dates.Create(c.ID, vault, req)
				case "module_update", "reclassify":
					if edit == "reclassify" {
						req.ContactImportantDateTypeID = nil
						req.Day = new(10)
					}
					_, err = dates.Update(date.ID, c.ID, vault, dto.UpdateImportantDateRequest(req))
				case "module_delete":
					err = dates.Delete(date.ID, c.ID, vault)
				case "profile_create":
					changes.Create = []dto.CreateImportantDateRequest{req}
				case "profile_update":
					changes.Update = []dto.UpdateImportantDateWithIDRequest{{ID: date.ID, ImportantDate: dto.UpdateImportantDateRequest(req)}}
				case "profile_delete":
					changes.Delete = []uint{date.ID}
				case "calendar_update", "calendar_delete":
					err = CalendarWriteTransaction(db, func(tx *gorm.DB) error {
						if err := lockContactsBelongToVault(tx, []string{c.ID}, vault); err != nil {
							return err
						}
						if edit == "calendar_delete" {
							_, err := NewImportantDateService(tx).DeleteCalendarEvent(&date, vault)
							return err
						}
						_, err := NewImportantDateService(tx).UpdateCalendarFields(&date, vault, date.Label, time.Date(1990, 1, 11, 0, 0, 0, 0, time.UTC))
						return err
					})
				}
				if strings.HasPrefix(edit, "profile_") {
					_, err = NewContactService(db).UpdateContact(c.ID, vault, user, dto.UpdateContactRequest{FirstName: "Calendar", LastName: "Reader", ImportantDateChanges: &changes})
				}
				check(err)
			}
			if snapshot == "direct" {
				applyEdit()
			} else {
				// The remote response is already fixed when the local writer commits.
				original := *client
				*client = birthdaySnapshotClient(snapshot, obj, applyEdit)
				switch snapshot {
				case "empty":
					pull(0, 0, 0)
				case "other":
					pull(1, 0, 0)
				default:
					pull(0, 0, 1)
				}
				*client = original
				var checkpoint models.AddressBookSubscription
				check(db.First(&checkpoint, "id = ?", sub.ID).Error)
				if snapshot == "query" {
					if checkpoint.DistantSyncToken != nil {
						t.Fatal("query fallback retained expired token")
					}
				} else if ptrToStr(checkpoint.DistantSyncToken) != "snapshot" {
					t.Fatal("missing snapshot token")
				}
			}
			var dateID, reminderID uint
			verify := func(name string, day int) {
				t.Helper()
				var owner models.Contact
				check(db.First(&owner, "id = ?", c.ID).Error)
				if ptrToStr(owner.FirstName) != name {
					t.Fatalf("name = %q, want %q", ptrToStr(owner.FirstName), name)
				}
				var stored []models.ContactImportantDate
				var linked []models.ContactReminder
				var pending []models.ContactReminderScheduled
				check(db.Where("contact_id = ?", c.ID).Find(&stored).Error)
				check(db.Where("contact_id = ?", c.ID).Find(&linked).Error)
				check(db.Where("triggered_at IS NULL").Find(&pending).Error)
				if day == 0 {
					if len(stored)+len(linked)+len(pending) != 0 {
						t.Fatalf("deleted birthday returned: dates=%d linked=%d pending=%d", len(stored), len(linked), len(pending))
					}
					return
				}
				if len(stored) != 1 || len(linked) != 1 || len(pending) != 1 {
					t.Fatalf("dates=%d linked=%d pending=%d", len(stored), len(linked), len(pending))
				}
				d, r, p := stored[0], linked[0], pending[0]
				if dateID == 0 {
					dateID, reminderID = d.ID, r.ID
				}
				if d.ID != dateID || r.ID != reminderID || !sameOptionalUint(d.ContactImportantDateTypeID, req.ContactImportantDateTypeID) || !d.RemindMe || d.Day == nil || *d.Day != day || r.Day == nil || *r.Day != day ||
					r.ImportantDateID == nil || *r.ImportantDateID != dateID || p.ContactReminderID != reminderID || !strings.HasSuffix(ptrToStr(p.StartDate), fmt.Sprintf("-01-%02d", day)) {
					t.Fatalf("expected linked birthday on Jan %d: date=%+v reminder=%+v pending=%+v", day, d, r, p)
				}
			}
			day := *req.Day
			if strings.HasSuffix(edit, "_delete") {
				day = 0
			}
			if edit == "remote_update" {
				day = 10
			}
			verify("Calendar", day)
			obj.ETag = "renamed"
			obj.Card = makeVCard("Remote", "Reader", "person")
			if !strings.HasSuffix(edit, "_create") {
				obj.Card.SetValue(vcard.FieldBirthday, "1990-01-10")
			}
			name := "Calendar"
			if edit == "remote_update" || edit == "anniversary_create" {
				name = "Remote"
				if edit == "remote_update" {
					obj.Card.SetValue(vcard.FieldBirthday, "1990-01-12")
					day = 12
				}
				pull(0, 1, 0)
			} else {
				pull(0, 0, 1)
			}
			verify(name, day)
			pull(0, 0, 1)
			verify(name, day)
			if edit == "module_update" {
				// A rejected ETag must not prevent a distinct subsequent revision.
				obj.ETag = "later"
				obj.Card.SetValue(vcard.FieldBirthday, "1990-01-12")
				pull(0, 1, 0)
				verify("Remote", 12)
			}
			if edit == "remote_update" {
				obj.ETag = "removed"
				obj.Card = makeVCard("Remote", "Reader", "person")
				pull(0, 1, 0)
				verify(name, 0)
			}
		}
		for _, snapshot := range []string{"direct", "empty", "other", "full", "query"} {
			t.Run(edit+"/"+snapshot, func(t *testing.T) { checkSnapshot(t, snapshot) })
		}
	}
}

func birthdaySnapshotClient(mode string, current carddav.AddressObject, edit func()) mockCardDAVClient {
	if mode == "other" {
		current = carddav.AddressObject{Path: "/contacts/other.vcf", ETag: "other", Card: makeVCard("Another", "Person", "other")}
	}
	objects := []carddav.AddressObject{current}
	return mockCardDAVClient{
		syncCollFn: func(_ context.Context, _ string, q *carddav.SyncQuery) (*carddav.SyncResponse, error) {
			if mode == "query" || mode == "full" && q.SyncToken != "" {
				return nil, errDavSyncTokenExpired
			}
			response := &carddav.SyncResponse{SyncToken: "snapshot"}
			if mode == "empty" {
				edit()
			} else {
				response.Updated = objects
			}
			return response, nil
		},
		multiGetFn: func(context.Context, string, *carddav.AddressBookMultiGet) ([]carddav.AddressObject, error) {
			edit()
			return objects, nil
		},
		queryFn: func(context.Context, string, *carddav.AddressBookQuery) ([]carddav.AddressObject, error) {
			edit()
			return objects, nil
		},
	}
}

func TestDavSyncBirthdayChangesRollBackWithMarker(t *testing.T) {
	ctx := setupImportantDateTest(t)
	var birth models.ContactImportantDateType
	if err := ctx.db.First(&birth, "vault_id = ? AND internal_type = ?", ctx.vaultID, "birthdate").Error; err != nil {
		t.Fatal(err)
	}
	rejected := errors.New("contact update rejected")
	if err := ctx.db.Callback().Update().Before("gorm:update").Register("birthday:reject_marker", func(tx *gorm.DB) {
		if tx.Statement.Table == "contacts" {
			tx.AddError(rejected)
		}
	}); err != nil {
		t.Fatal(err)
	}
	result, err := ctx.svc.Create(ctx.contactID, ctx.vaultID, dto.CreateImportantDateRequest{
		ContactImportantDateTypeID: &birth.ID, DatePrecision: "full",
		Year: new(1990), Month: new(1), Day: new(10), RemindMe: new(true),
	})
	if !errors.Is(err, rejected) || result != nil {
		t.Errorf("expected a rejected birthday with no result, got %+v, %v", result, err)
	}
	for _, record := range []any{&models.ContactImportantDate{}, &models.ContactReminder{}, &models.ContactReminderScheduled{}, &models.ContactReminderStart{}} {
		var count int64
		if err := ctx.db.Model(record).Count(&count).Error; err != nil || count != 0 {
			t.Errorf("after rollback %T count=%d, err=%v", record, count, err)
		}
	}
}

// The same remote UID is retried until both the birthday and mapping are
// durable. A failed lookup must not be treated as a card without BDAY.
func TestDavNewBirthdayRetry(t *testing.T) {
	pull, books, _, vault, user, _ := setupDavSyncTest(t)
	db := pull.db
	book := createPushSubscription(t, books, vault, user, SyncWayPull)
	check := func(err error) { t.Helper(); checkDavPublication(t, err) }
	check(books.UpdateSyncStatus(&models.AddressBookSubscription{ID: book.ID}, new("before"), time.Now()))
	obj := carddav.AddressObject{Path: "/contacts/cedar.vcf", ETag: "new"}
	objects := func() []carddav.AddressObject { return []carddav.AddressObject{obj} }
	pull.SetClientFactory(&mockCardDAVClientFactory{client: &mockCardDAVClient{
		syncCollFn: func(context.Context, string, *carddav.SyncQuery) (*carddav.SyncResponse, error) {
			return &carddav.SyncResponse{SyncToken: "after", Updated: objects()}, nil
		},
		multiGetFn: func(context.Context, string, *carddav.AddressBookMultiGet) ([]carddav.AddressObject, error) {
			return objects(), nil
		},
	}})
	fail := errors.New("birthday unavailable")
	for _, step := range []string{"BDAY;CALSCALE=chinese:20240815", "BDAY;VALUE=text:19920411", "BDAY:19920411\r\nBDAY:19920412", "BDAY;X-APPLE-OMIT-YEAR=zero:16040229", "lookup", "insert", "accepted", "repeat"} {
		line := "BDAY;VALUE=date;CALSCALE=gregorian:19920411"
		if strings.HasPrefix(step, "BDAY") {
			line = step
		}
		var err error
		obj.Card, err = vcard.NewDecoder(strings.NewReader("BEGIN:VCARD\r\nVERSION:4.0\r\nUID:cedar\r\nFN:Cedar\r\n" + line + "\r\nEND:VCARD\r\n")).Decode()
		check(err)
		if step == "lookup" {
			check(db.Callback().Query().Before("gorm:query").Register("birthday:lookup", func(tx *gorm.DB) {
				if tx.Statement.Table == "contact_important_date_types" {
					tx.AddError(fail)
				}
			}))
		}
		if step == "insert" {
			check(db.Callback().Create().Before("gorm:create").Register("birthday:insert", func(tx *gorm.DB) {
				if tx.Statement.Table == "contact_important_dates" {
					tx.AddError(fail)
				}
			}))
		}
		result, err := pull.SyncSubscription(t.Context(), book.ID, vault)
		check(err)
		if step == "lookup" {
			check(db.Callback().Query().Remove("birthday:lookup"))
		}
		if step == "insert" {
			check(db.Callback().Create().Remove("birthday:insert"))
		}
		var stored models.AddressBookSubscription
		check(db.First(&stored, "id=?", book.ID).Error)
		token, want := "before", int64(0)
		if step == "accepted" || step == "repeat" {
			token, want = "after", 1
		}
		t.Logf("step=%q result=%+v token=%s", step, result, ptrToStr(stored.DistantSyncToken))
		if (result.Errors == 0) != (want == 1) || ptrToStr(stored.DistantSyncToken) != token {
			t.Fatal("unexpected sync acknowledgement")
		}
		for _, row := range []any{&models.Contact{}, &models.ContactImportantDate{}, &models.ContactSubscriptionState{}} {
			var count int64
			check(db.Model(row).Count(&count).Error)
			if count != want {
				t.Fatalf("%T count=%d want=%d", row, count, want)
			}
		}
		if want == 1 {
			var person models.Contact
			check(preloadContactVCardRelations(db).First(&person).Error)
			if BuildContactVCard(&person).Value(vcard.FieldBirthday) != "1992-04-11" {
				t.Fatal("lost imported date")
			}
		}
	}
}

// The same address object can alternate between native v4 and Apple v3.
// A change in representation alone must not create a second birthday.
func TestSubscriptionBirthdayPrecisionAndDelivery(t *testing.T) {
	pull, books, _, vault, user, _ := setupDavSyncTest(t)
	db := pull.db
	sub := createPushSubscription(t, books, vault, user, SyncWayPull)
	check := func(e error) { t.Helper(); checkDavPublication(t, e) }
	obj := carddav.AddressObject{Path: "/contacts/birch.vcf"}
	objects := func() []carddav.AddressObject { return []carddav.AddressObject{obj} }
	pull.SetClientFactory(&mockCardDAVClientFactory{client: &mockCardDAVClient{
		syncCollFn: func(context.Context, string, *carddav.SyncQuery) (*carddav.SyncResponse, error) {
			return &carddav.SyncResponse{SyncToken: obj.ETag, Updated: objects()}, nil
		},
		multiGetFn: func(context.Context, string, *carddav.AddressBookMultiGet) ([]carddav.AddressObject, error) {
			return objects(), nil
		},
	}})
	var id, reminderID uint
	for i, step := range []struct {
		field, canonical string
		year, month, day int
	}{
		{"BDAY:19920411", "1992-04-11", 1992, 4, 11},
		{"BDAY;CALSCALE=gregorian;VALUE=date:19920412", "1992-04-12", 1992, 4, 12},
		{"BDAY;VALUE=date-and-or-time:--0229", "--0229", 0, 2, 29},
		{"BDAY;X-APPLE-OMIT-YEAR=1604:16040229", "--0229", 0, 2, 29},
		{"BDAY:16040229", "1604-02-29", 1604, 2, 29},
		{"BDAY;X-APPLE-OMIT-YEAR=1604:19920413", "1992-04-13", 1992, 4, 13},
		{"BDAY;VALUE=text:", "", 0, 0, 0},
	} {
		version := "4.0"
		if strings.Contains(step.field, "APPLE") {
			version = "3.0"
		}
		obj.ETag = fmt.Sprint("revision-", i)
		var err error
		obj.Card, err = vcard.NewDecoder(strings.NewReader("BEGIN:VCARD\r\nVERSION:" + version + "\r\nUID:birch\r\nFN:Birch\r\n" + step.field + "\r\nEND:VCARD\r\n")).Decode()
		check(err)
		r, err := pull.SyncSubscription(t.Context(), sub.ID, vault)
		check(err)
		if r.Errors != 0 {
			t.Fatalf("failed to apply %q: %+v", step.field, r)
		}
		var person models.Contact
		check(preloadContactVCardRelations(db).First(&person).Error)
		if got := BuildContactVCard(&person).Value("BDAY"); got != step.canonical {
			t.Fatalf("%s exported %q", step.field, got)
		}
		if step.canonical == "" {
			for _, row := range []any{&models.ContactImportantDate{}, &models.ContactReminder{}, &models.ContactReminderScheduled{}} {
				var n int64
				check(db.Model(row).Count(&n).Error)
				if n != 0 {
					t.Fatalf("explicit empty birthday left %d %T", n, row)
				}
			}
			continue
		}
		if len(person.ImportantDates) != 1 {
			t.Fatalf("%d dates", len(person.ImportantDates))
		}
		date := person.ImportantDates[0]
		if i == 0 {
			id = date.ID
			_, err = NewImportantDateService(db).Update(id, person.ID, vault, dto.UpdateImportantDateRequest{RemindMe: new(true), ChangedFields: &[]string{"remind_me"}})
			check(err)
		}
		if date.ID != id || date.IsYearUnknown != (step.year == 0) || (step.year == 0 && (date.Year != nil || date.DatePrecision != "month_day")) || (step.year != 0 && (date.Year == nil || *date.Year != step.year || date.DatePrecision != "full")) {
			t.Fatalf("wrong precision: %+v", date)
		}
		var reminders []models.ContactReminder
		var rows []models.ContactReminderScheduled
		check(db.Find(&reminders).Error)
		check(db.Find(&rows, "triggered_at IS NULL").Error)
		if len(reminders) != 1 || len(rows) != 1 {
			t.Fatalf("reminders=%d pending=%d", len(reminders), len(rows))
		}
		if i == 0 {
			reminderID = reminders[0].ID
		}
		at := rows[0].ScheduledAt.UTC()
		now := time.Now().UTC()
		occurrence := func(y int) time.Time {
			m := time.Month(step.month)
			d := min(step.day, time.Date(y, m+1, 0, 0, 0, 0, 0, time.UTC).Day())
			return time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
		}
		want := occurrence(now.Year())
		if want.Before(now.Truncate(24 * time.Hour)) {
			want = occurrence(now.Year() + 1)
		}
		t.Logf("source=%s export=%s delivery=%v", step.field, step.canonical, at)
		if reminders[0].ID != reminderID || *reminders[0].ImportantDateID != id || rows[0].ContactReminderID != reminderID || !at.Truncate(24*time.Hour).Equal(want) {
			t.Fatalf("expected one linked delivery on %v", want)
		}
	}
}

func TestSubscriptionFormattedName(t *testing.T) {
	pull, books, _, vault, user, _ := setupDavSyncTest(t)
	engine, err := search.NewBleveEngine(t.TempDir() + "/names.bleve")
	checkDavPublication(t, err)
	t.Cleanup(func() { engine.Close() })
	index := NewSearchServiceWithDB(pull.db, engine)
	pull.vcardService.SetSearchService(index)
	sub := createPushSubscription(t, books, vault, user, SyncWayPull)
	obj := carddav.AddressObject{Path: "/contacts/rose.vcf"}
	pull.SetClientFactory(&mockCardDAVClientFactory{client: &mockCardDAVClient{
		syncCollFn: func(context.Context, string, *carddav.SyncQuery) (*carddav.SyncResponse, error) {
			return &carddav.SyncResponse{SyncToken: obj.ETag, Updated: []carddav.AddressObject{obj}}, nil
		},
		multiGetFn: func(context.Context, string, *carddav.AddressBookMultiGet) ([]carddav.AddressObject, error) {
			return []carddav.AddressObject{obj}, nil
		},
	}})
	var id string
	for _, step := range []struct {
		tag, fn, first, family, export, day string
		created, updated                    int
	}{
		{"spring", "Dr Rose II", "", "", "Dr Rose II", "11", 1, 0},
		{"summer", "June", "June", "", "Dr June Rose II", "12", 0, 1},
		{"autumn", "Dr Rose II", "", "", "Dr Rose II", "13", 0, 1},
		{"autumn", "Dr Rose II", "", "", "Dr Rose II", "13", 0, 0},
		{"harvest", "Dr June Rose Grove II", "June", "Grove", "Dr June Rose Grove II", "13", 0, 1},
		{"winter", "Snow\\NDrop", "Snow\nDrop", "", "Dr Snow\nDrop Rose II", "14", 0, 1},
		{"winter", "Snow\\NDrop", "Snow\nDrop", "", "Dr Snow\nDrop Rose II", "14", 0, 0},
	} {
		obj.ETag = step.tag
		var err error
		obj.Card, err = vcard.NewDecoder(strings.NewReader("BEGIN:VCARD\r\nVERSION:4.0\r\nUID:rose\r\nN:;;Rose;Dr;II\r\nFN:" + step.fn + "\r\nBDAY:199204" + step.day + "\r\nEND:VCARD\r\n")).Decode()
		checkDavPublication(t, err)
		result, err := pull.SyncSubscription(t.Context(), sub.ID, vault)
		checkDavPublication(t, err)
		var people []models.Contact
		checkDavPublication(t, preloadContactVCardRelations(pull.db).Find(&people).Error)
		if len(people) != 1 || id != "" && people[0].ID != id || result.Errors != 0 || result.Created != step.created || result.Updated != step.updated || result.Skipped != 1-step.created-step.updated {
			t.Fatalf("%s contacts=%d result=%+v", step.tag, len(people), result)
		}
		person := people[0]
		id = person.ID
		for _, term := range []string{"Rose", "June", "Snow", "Grove"} {
			hits, err := index.Search(vault, term, 1, 10)
			checkDavPublication(t, err)
			want := strings.Contains(step.export, term)
			t.Logf("%s %s hits=%d expected=%t", step.tag, term, hits.Total, want)
			if want && (hits.Total != 1 || len(hits.Contacts) != 1 || hits.Contacts[0].ID != id) || !want && hits.Total != 0 {
				t.Errorf("%s stale or missing search result for %q", step.tag, term)
			}
		}
		var state models.ContactSubscriptionState
		var book models.AddressBookSubscription
		checkDavPublication(t, pull.db.First(&state, "contact_id=?", id).Error)
		checkDavPublication(t, pull.db.First(&book, "id=?", sub.ID).Error)
		card := BuildContactVCard(&person)
		t.Logf("%s first=%q FN=%q N=%q birthday=%q result=%+v", step.tag, ptrToStr(person.FirstName), card.Value("FN"), card.Value("N"), card.Value("BDAY"), result)
		if ptrToStr(person.FirstName) != step.first || card.Value("FN") != step.export || card.Value("N") != step.family+";"+step.first+";Rose;Dr;II" || len(person.ImportantDates) != 1 || card.Value("BDAY") != "1992-04-"+step.day || state.DistantEtag != step.tag || ptrToStr(book.DistantSyncToken) != step.tag || state.PushRequested {
			t.Errorf("%s invalid name, date or revision, expected %q", step.tag, step.export)
		}
	}
}
