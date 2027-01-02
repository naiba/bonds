package dav

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/emersion/go-vcard"
	"github.com/emersion/go-webdav"
	"github.com/emersion/go-webdav/carddav"
	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
	"github.com/naiba/bonds/internal/services"
	"gorm.io/gorm"
)

func TestCardDAVYearlessBirthdayLifecycle(t *testing.T) {
	for _, entry := range []string{"carddav", "subscription"} {
		t.Run(entry, func(t *testing.T) {
			backend, db, ctx, vault, user := setupCardDAVTest(t)
			contact := createTestContact(t, db, vault, user, "Yearless", "Birthday")
			var kind models.ContactImportantDateType
			if err := db.Where("vault_id = ? AND internal_type = ?", vault, "birthdate").First(&kind).Error; err != nil {
				t.Fatal(err)
			}
			month, day := 2, 29
			birthday := models.ContactImportantDate{ContactID: contact.ID, Label: "Birthdate", ContactImportantDateTypeID: &kind.ID, Month: &month, Day: &day, DatePrecision: "month_day", IsYearUnknown: true}
			ordinary := models.ContactImportantDate{ContactID: contact.ID, Label: "Ordinary date", Month: &month, Day: &day}
			for _, date := range []*models.ContactImportantDate{&birthday, &ordinary} {
				if err := db.Create(date).Error; err != nil {
					t.Fatal(err)
				}
			}
			reminder := models.ContactReminder{ContactID: contact.ID, ImportantDateID: &birthday.ID, Label: "Birthday reminder", Type: "recurring_year", Month: &month, Day: &day}
			if err := db.Create(&reminder).Error; err != nil {
				t.Fatal(err)
			}
			path := "/dav/addressbooks/" + user + "/" + vault + "/" + contact.ID + ".vcf"
			read := func() vcard.Card {
				t.Helper()
				object, err := backend.GetAddressObject(ctx, path, &carddav.AddressDataRequest{AllProp: true})
				if err != nil {
					t.Fatal(err)
				}
				// Exercise the wire codec as clients do; parameters must survive encoding.
				var wire bytes.Buffer
				if err := vcard.NewEncoder(&wire).Encode(object.Card); err != nil {
					t.Fatal(err)
				}
				card, err := vcard.NewDecoder(&wire).Decode()
				if err != nil {
					t.Fatal(err)
				}
				return card
			}
			revision := 0
			write := func(card vcard.Card) error {
				revision++
				if entry == "carddav" {
					_, err := backend.PutAddressObject(ctx, path, card, nil)
					return err
				}
				return db.Transaction(func(tx *gorm.DB) error {
					_, _, err := services.NewVCardService(tx).UpsertContactFromVCard(tx, card, vault, user, AccountIDFromContext(ctx), contact.ID, "/remote/birthday.vcf", fmt.Sprint(revision), nil)
					return err
				})
			}
			assertDate := func(wantDay int) {
				t.Helper()
				var got models.ContactImportantDate
				if err := db.First(&got, birthday.ID).Error; err != nil {
					t.Fatal(err)
				}
				if got.Year != nil || got.Month == nil || *got.Month != 2 || got.Day == nil || *got.Day != wantDay || !got.IsYearUnknown {
					t.Fatalf("birthday changed: %+v", got)
				}
				var retained models.ContactImportantDate
				if err := db.First(&retained, ordinary.ID).Error; err != nil || retained.Label != ordinary.Label || retained.Day == nil || *retained.Day != 29 || retained.ContactImportantDateTypeID != nil {
					t.Fatalf("ordinary date changed: %+v %v", retained, err)
				}
				var linked models.ContactReminder
				if err := db.First(&linked, reminder.ID).Error; err != nil || linked.Year != nil || linked.Day == nil || *linked.Day != wantDay || linked.ImportantDateID == nil || *linked.ImportantDateID != birthday.ID {
					t.Fatalf("reminder changed: %+v %v", linked, err)
				}
			}
			for i := 0; i < 2; i++ {
				card := read()
				if card.Value(vcard.FieldVersion) != "3.0" || card.Value(vcard.FieldBirthday) != "1604-02-29" || card.Get(vcard.FieldBirthday).Params.Get("X-APPLE-OMIT-YEAR") != "1604" {
					t.Fatalf("invalid 3.0 birthday: %+v", card.Get(vcard.FieldBirthday))
				}
				if err := write(card); err != nil {
					t.Fatal(err)
				}
				assertDate(29)
			}
			card := read()
			card.SetValue(vcard.FieldNickname, "Must roll back")
			card.Get(vcard.FieldBirthday).Value = "1604-02-30" // an invalid date must not partially update the contact
			if err := write(card); err == nil {
				t.Fatal("ambiguous birthday accepted")
			}
			assertDate(29)
			var unchanged models.Contact
			if err := db.First(&unchanged, "id = ?", contact.ID).Error; err != nil {
				t.Fatal(err)
			}
			if unchanged.Nickname != nil {
				t.Fatalf("nickname partially committed: %s", *unchanged.Nickname)
			}
			card = read()
			card.Get(vcard.FieldBirthday).Value = "1604-02-27"
			if err := write(card); err != nil {
				t.Fatal(err)
			}
			assertDate(27)
			if err := write(read()); err != nil {
				t.Fatal(err)
			}
			assertDate(27)
			canonical, err := services.NewVCardService(db).ExportContact(contact.ID, vault)
			if err != nil || !strings.Contains(string(canonical), "BDAY:--0227\r\n") {
				t.Fatalf("export: %s %v", canonical, err)
			}
			// A client can enter a real year without removing its old parameter.
			card = read()
			card.Get(vcard.FieldBirthday).Value = "1990-02-27"
			if err := write(card); err != nil {
				t.Fatal(err)
			}
			var known models.ContactImportantDate
			if err := db.First(&known, birthday.ID).Error; err != nil {
				t.Fatal(err)
			}
			if known.Year == nil || *known.Year != 1990 || known.IsYearUnknown || known.DatePrecision != "full" {
				t.Fatalf("explicit year lost: %+v", known)
			}
			card = read()
			if card.Get(vcard.FieldBirthday).Params.Get("X-APPLE-OMIT-YEAR") != "" {
				t.Fatal("known year exported with omit-year marker")
			}
			card.Get(vcard.FieldBirthday).Value = "--0227"
			if err := write(card); err != nil {
				t.Fatal(err)
			}
			assertDate(27)
			card = read()
			delete(card, vcard.FieldBirthday)
			for i := 0; i < 2; i++ {
				if err := write(card); err != nil {
					t.Fatal(err)
				}
			}
			var dates []models.ContactImportantDate
			if err := db.Where("contact_id = ?", contact.ID).Find(&dates).Error; err != nil {
				t.Fatal(err)
			}
			if len(dates) != 1 || dates[0].ID != ordinary.ID {
				t.Fatalf("deletion affected unrelated date: %+v", dates)
			}
		})
	}
}

func TestCardDAVYearlessBirthdayHTTPCreate(t *testing.T) {
	e, db := setupDAVHTTPTestWithDB(t)
	user, email, password := createDAVHTTPTestUser(t, db)
	vault, _ := createDAVHTTPTestContact(t, db, user, "Existing", "Contact")
	path := "/dav/addressbooks/" + user + "/" + vault + "/new-birthday.vcf"
	request := func(method, target, body string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, target, strings.NewReader(body))
		req.SetBasicAuth(email, password)
		req.Header.Set("Content-Type", "text/vcard")
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)
		return rec
	}
	body := "BEGIN:VCARD\r\nVERSION:3.0\r\nFN:New Birthday\r\nN:Birthday;New;;;\r\nBDAY;X-APPLE-OMIT-YEAR=1604:1604-02-30\r\nEND:VCARD\r\n"
	var before int64
	if err := db.Model(&models.Contact{}).Count(&before).Error; err != nil {
		t.Fatal(err)
	}
	rec := request("PUT", path, body)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid create: %d %s", rec.Code, rec.Body.String())
	}
	var after int64
	if err := db.Model(&models.Contact{}).Count(&after).Error; err != nil {
		t.Fatal(err)
	}
	if before != after {
		t.Fatalf("rejected create committed contact: %d -> %d", before, after)
	}
	rec = request("PUT", path, strings.Replace(body, "02-30", "02-27", 1))
	if rec.Code != http.StatusCreated {
		t.Fatalf("valid retry: %d %s", rec.Code, rec.Body.String())
	}
	location := rec.Header().Get("Location")
	if location == "" {
		t.Fatal("missing created object location")
	}
	rec = request("GET", location, "")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Header().Get("Content-Type"), "text/vcard") {
		t.Fatalf("GET: %d %s", rec.Code, rec.Body.String())
	}
	card, err := vcard.NewDecoder(strings.NewReader(rec.Body.String())).Decode()
	if err != nil {
		t.Fatal(err)
	}
	if card.Value(vcard.FieldVersion) != "3.0" || card.Value(vcard.FieldBirthday) != "1604-02-27" || card.Get(vcard.FieldBirthday).Params.Get("X-APPLE-OMIT-YEAR") != "1604" {
		t.Fatalf("GET birthday: %s", rec.Body.String())
	}
	var date models.ContactImportantDate
	if err := db.Where("contact_id = ?", card.Value(vcard.FieldUID)).First(&date).Error; err != nil {
		t.Fatal(err)
	}
	if date.Year != nil || date.Month == nil || *date.Month != 2 || date.Day == nil || *date.Day != 27 {
		t.Fatalf("stored birthday: %+v", date)
	}
}

func TestCardDAVUnchangedLegacyBirthday(t *testing.T) {
	for _, tc := range []struct{ year, month, day int }{
		{0, 1, 1}, {1999, 4, 31}, {1, 1, 1}, {2000, 2, 29},
	} {
		value := fmt.Sprintf("%04d-%02d-%02d", tc.year, tc.month, tc.day)
		t.Run(value, func(t *testing.T) {
			e, db := setupDAVHTTPTestWithDB(t)
			user, email, password := createDAVHTTPTestUser(t, db)
			vault, contact := createDAVHTTPTestContact(t, db, user, "Legacy", "Birthday")
			var kind models.ContactImportantDateType
			if err := db.Where("vault_id = ? AND internal_type = ?", vault, "birthdate").First(&kind).Error; err != nil {
				t.Fatal(err)
			}
			birthday := models.ContactImportantDate{ContactID: contact, Label: "Birthday", ContactImportantDateTypeID: &kind.ID, Year: &tc.year, Month: &tc.month, Day: &tc.day, DatePrecision: "full"}
			if err := db.Create(&birthday).Error; err != nil {
				t.Fatal(err)
			}
			linked := models.ContactReminder{ContactID: contact, ImportantDateID: &birthday.ID, Label: "Call", Type: "recurring_year", Month: &tc.month, Day: &tc.day}
			if err := db.Create(&linked).Error; err != nil {
				t.Fatal(err)
			}
			path := "/dav/addressbooks/" + user + "/" + vault + "/" + contact + ".vcf"
			request := func(method, body string, status int) string {
				t.Helper()
				req := httptest.NewRequest(method, path, strings.NewReader(body))
				req.SetBasicAuth(email, password)
				req.Header.Set("Content-Type", "text/vcard")
				rec := httptest.NewRecorder()
				e.ServeHTTP(rec, req)
				if rec.Code != status {
					t.Fatalf("%s: got %d, want %d: %s", method, rec.Code, status, rec.Body.String())
				}
				return rec.Body.String()
			}
			line := "BDAY:" + value + "\r\n"
			body := request(http.MethodGet, "", http.StatusOK)
			if !strings.Contains(body, line) {
				t.Fatalf("missing original birthday: %s", body)
			}
			changed := strings.Replace(body, line, line+"NICKNAME:River\r\n", 1)
			request(http.MethodPut, changed, http.StatusCreated)
			for _, invalid := range []string{"BDAY:0000-02-01\r\n", line + "BDAY:2001-01-01\r\n", "BDAY;X-APPLE-OMIT-YEAR=0000:" + value + "\r\n"} {
				bad := strings.Replace(strings.Replace(changed, line, invalid, 1), "NICKNAME:River", "NICKNAME:Rejected", 1)
				request(http.MethodPut, bad, http.StatusBadRequest)
			}
			after := request(http.MethodGet, "", http.StatusOK)
			if !strings.Contains(after, line) || !strings.Contains(after, "NICKNAME:River\r\n") {
				t.Fatalf("lost birthday or nickname: %s", after)
			}
			var stored models.ContactImportantDate
			if err := db.First(&stored, birthday.ID).Error; err != nil || stored.Year == nil || *stored.Year != tc.year || stored.IsYearUnknown {
				t.Fatalf("original birthday changed: %+v, %v", stored, err)
			}
			var reminder models.ContactReminder
			if err := db.First(&reminder, linked.ID).Error; err != nil || reminder.ImportantDateID == nil || *reminder.ImportantDateID != birthday.ID || reminder.Label != "Call" {
				t.Fatalf("linked reminder changed: %+v, %v", reminder, err)
			}
			request(http.MethodPut, strings.Replace(after, line, "BDAY:1996-02-29\r\n", 1), http.StatusCreated)
			if !strings.Contains(request(http.MethodGet, "", http.StatusOK), "BDAY:1996-02-29\r\n") {
				t.Fatal("valid birthday correction was ignored")
			}
		})
	}
}

func TestCardDAVCorrectLegacyBirthdayToYearless(t *testing.T) {
	backend, db, ctx, vault, user := setupCardDAVTest(t)
	contact := createTestContact(t, db, vault, user, "Legacy", "Birthday")
	var kind models.ContactImportantDateType
	if err := db.Where("vault_id = ? AND internal_type = ?", vault, "birthdate").First(&kind).Error; err != nil {
		t.Fatal(err)
	}
	date := models.ContactImportantDate{ContactID: contact.ID, Label: "Birthdate", ContactImportantDateTypeID: &kind.ID, Year: new(0), Month: new(1), Day: new(1), DatePrecision: "full"}
	if err := db.Create(&date).Error; err != nil {
		t.Fatal(err)
	}
	path := "/dav/addressbooks/" + user + "/" + vault + "/" + contact.ID + ".vcf"
	obj, err := backend.GetAddressObject(ctx, path, &carddav.AddressDataRequest{AllProp: true})
	if err != nil || obj.Card.Value(vcard.FieldBirthday) != "0000-01-01" {
		t.Fatalf("legacy birthday: %v, %v", obj, err)
	}
	obj.Card.SetValue(vcard.FieldBirthday, "--0101")
	if _, err := backend.PutAddressObject(ctx, path, obj.Card, nil); err != nil {
		t.Fatal(err)
	}
	var corrected models.ContactImportantDate
	if err := db.First(&corrected, date.ID).Error; err != nil || corrected.Year != nil || !corrected.IsYearUnknown || corrected.DatePrecision != "month_day" || corrected.Month == nil || *corrected.Month != 1 || corrected.Day == nil || *corrected.Day != 1 {
		t.Fatalf("yearless correction not saved: %+v, %v", corrected, err)
	}
}

func TestCardDAVLegacyLunarProjection(t *testing.T) {
	b, db, ctx, vault, user := setupCardDAVTest(t)
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	c := createTestContact(t, db, vault, user, "Festival", "Guest")
	var kind models.ContactImportantDateType
	check(db.First(&kind, "vault_id = ? AND internal_type = ?", vault, "birthdate").Error)
	// The legacy converter filled the cache using lunar year zero.
	d := models.ContactImportantDate{ContactID: c.ID, Label: "Festival", ContactImportantDateTypeID: &kind.ID, Month: new(10), Day: new(2), Year: new(0), CalendarType: "lunar", OriginalMonth: new(8), OriginalDay: new(15)}
	check(db.Create(&d).Error)
	book := "/dav/addressbooks/" + user + "/" + vault + "/"
	path := book + c.ID + ".vcf"
	for _, stage := range []string{"echo", "other field", "birthday"} {
		obj, err := b.GetAddressObject(ctx, path, nil)
		check(err)
		report, err := b.QueryAddressObjects(ctx, book, &carddav.AddressBookQuery{DataRequest: carddav.AddressDataRequest{AllProp: true}})
		check(err)
		if len(report) != 1 || report[0].ETag != obj.ETag {
			t.Fatalf("unexpected report: %v", report)
		}
		for _, v := range []carddav.AddressObject{*obj, report[0]} {
			card := mustDecodeAddressObjectCard(t, v)
			field := card.Get("BDAY")
			if field == nil || field.Value != "1604-09-12" || field.Params.Get("X-APPLE-OMIT-YEAR") != "1604" {
				t.Errorf("%s unexpected date: %+v", stage, field)
			}
		}
		card := mustDecodeAddressObjectCard(t, *obj)
		if stage == "other field" {
			card.SetValue("NICKNAME", "Harvest")
		}
		if stage == "birthday" {
			if card.Value("NICKNAME") != "Harvest" {
				t.Fatal("unrelated nickname edit did not persist")
			}
			card.Get("BDAY").Value = "1604-09-13"
		}
		_, err = b.PutAddressObject(ctx, path, card, &carddav.PutAddressObjectOptions{IfMatch: webdav.ConditionalMatch("\"" + obj.ETag + "\"")})
		if stage == "birthday" {
			if err == nil {
				t.Fatal("allowed change to protected date")
			}
		} else {
			check(err)
		}
		var stored models.ContactImportantDate
		check(db.First(&stored, d.ID).Error)
		if stored.CalendarType != "lunar" || stored.OriginalYear != nil || *stored.OriginalMonth != 8 || *stored.OriginalDay != 15 {
			t.Fatal("lost original lunar source")
		}
	}
}

func TestCardDAVCompletePropertyReplacement(t *testing.T) {
	e, db := setupDAVHTTPTestWithDB(t)
	user, email, password := createDAVHTTPTestUser(t, db)
	vault, _ := createDAVHTTPTestContact(t, db, user, "Existing", "Contact")
	path := "/dav/addressbooks/" + user + "/" + vault + "/cedar.vcf"
	send := func(method, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.SetBasicAuth(email, password)
		req.Header.Set("Content-Type", "text/vcard")
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)
		return rec
	}
	const card = "BEGIN:VCARD\r\nVERSION:4.0\r\nFN:Cedar\r\nN:;Cedar;;;\r\nEMAIL;X-SOURCE=\"home\",\"work\":extra@example.org\r\nBDAY;X-SOURCE=\"one,two\",\r\n \"three\":19920412\r\nEND:VCARD\r\n"
	created := send("PUT", card)
	if created.Code != 201 {
		t.Fatal(created.Code, created.Body.String())
	}
	path = created.Header().Get("Location")
	verify := func() {
		t.Helper()
		read := send("GET", "")
		actual, err := vcard.NewDecoder(read.Body).Decode()
		if read.Code != 200 || err != nil || strings.ReplaceAll(actual.Value("BDAY"), "-", "") != "19920412" || len(actual["EMAIL"]) != 1 || actual.Value("EMAIL") != "extra@example.org" {
			t.Fatalf("incomplete read %v %d %v", actual, read.Code, err)
		}
	}
	verify()
	for _, invalid := range []string{strings.Replace(card, "three\"", "three", 1), strings.Replace(card, "END:VCARD", "EMAIL;TYPE=home\r\nEND:VCARD", 1), card + card} {
		if got := send("PUT", invalid); got.Code != 400 {
			t.Errorf("accepted incomplete replacement: %d", got.Code)
		}
		verify()
	}
}

func TestCalendarDeviceProtectsBirthday(t *testing.T) {
	for _, version := range []string{"3.0", "4.0"} {
		t.Run(version, func(t *testing.T) {
			e, db := setupDAVHTTPTestWithDB(t)
			user, email, password := createDAVHTTPTestUser(t, db)
			vault, _ := createDAVHTTPTestContact(t, db, user, "Existing", "Contact")
			path := "/dav/addressbooks/" + user + "/" + vault + "/cedar.vcf"
			send := func(method, field, tag string) *httptest.ResponseRecorder {
				body := "BEGIN:VCARD\r\nVERSION:" + version + "\r\nFN:Cedar\r\nN:;Cedar;;;\r\nEMAIL:extra@example.org\r\n" + field + "\r\nEND:VCARD\r\n"
				req := httptest.NewRequest(method, path, strings.NewReader(body))
				req.SetBasicAuth(email, password)
				req.Header.Set("Content-Type", "text/vcard")
				if tag == "*" {
					req.Header.Set("If-None-Match", tag)
				} else if tag != "" {
					req.Header.Set("If-Match", tag)
				}
				rec := httptest.NewRecorder()
				e.ServeHTTP(rec, req)
				return rec
			}
			read := func(want string) string {
				get := send("GET", "", "")
				data, err := vcard.NewDecoder(get.Body).Decode()
				if err != nil || get.Code != 200 || data.Value("EMAIL") != "extra@example.org" || strings.ReplaceAll(data.Value("BDAY"), "-", "") != want {
					t.Fatalf("expected birthday %s, got %s %v", want, data.Value("BDAY"), err)
				}
				return get.Header().Get("ETag")
			}
			for _, table := range []string{"contact_important_date_types", "contact_important_dates"} {
				callbacks := db.Callback().Query()
				hook := "gorm:query"
				if table == "contact_important_dates" {
					callbacks = db.Callback().Create()
					hook = "gorm:create"
				}
				triggered := false
				if err := callbacks.Before(hook).Register("birthday:failure", func(tx *gorm.DB) {
					if tx.Statement.Table == table {
						triggered = true
						tx.AddError(fmt.Errorf("cannot access %s", table))
					}
				}); err != nil {
					t.Fatal(err)
				}
				result := send("PUT", "BDAY:19920411", "*")
				if err := callbacks.Remove("birthday:failure"); err != nil {
					t.Fatal(err)
				}
				if !triggered || result.Code != 500 {
					t.Fatalf("%s failure not propagated: %d", table, result.Code)
				}
			}
			var reminder models.ContactReminder
			var pending models.ContactReminderScheduled
			for _, create := range []bool{true, false} {
				tag := "*"
				if !create {
					rec := send("PUT", "BDAY:19920411", tag)
					if rec.Code != 201 {
						t.Fatal(rec.Code)
					}
					path = rec.Header().Get("Location")
					var day models.ContactImportantDate
					if err := db.First(&day).Error; err != nil {
						t.Fatal(err)
					}
					_, err := services.NewImportantDateService(db).Update(day.ID, day.ContactID, vault, dto.UpdateImportantDateRequest{RemindMe: new(true), ChangedFields: &[]string{"remind_me"}})
					if err != nil {
						t.Fatal(err)
					}
					if err := db.First(&reminder, "important_date_id=?", day.ID).Error; err != nil {
						t.Fatal(err)
					}
					if err := db.First(&pending, "contact_reminder_id=?", reminder.ID).Error; err != nil {
						t.Fatal(err)
					}
					tag = read("19920411")
					if tag == "" {
						t.Fatal("no ETag")
					}
				}
				for _, field := range []string{"BDAY :19920412", "item.one.BDAY:19920412", ".BDAY:19920412", "BDAY;X BAD=a:19920412", "BDAY;VALUE=text:20240815", "BDAY;CALSCALE=chinese:20240815", "BDAY;CALSCALE=gregorian;CALSCALE=gregorian:19920412", "BDAY;VALUE=date;VALUE=text:19920412", "BDAY:--02-2-9", "BDAY:19920411\r\nBDAY:19920412", "BDAY;X-APPLE-OMIT-YEAR=bad:16040229", "NOTE;ENCODING=QUOTED-PRINTABLE:Back=",
					"NICKNAME;ENCODING=b:QUJD", "TITLE;ENCODING=QUOTED-PRINTABLE:Office=20East",
					"VERSION:" + version, "VERSION;VALUE=text:" + version, "UID:cedar\r\nitem7.uId:willow", "BDAY;ENCODING=b:20240815", "BDAY;ENCODING=BASE64:20240815", "BDAY;ENCODING=:20240815", "BDAY;ENCODING=b;ENCODING=b:20240815", "PHOTO;ENCODING=b:QUJ", "PHOTO;ENCODING=b:QUJ=\r\n REU=", "NOTE;ENCODING=QUOTED-PRINTABLE:Bad=ZZ"} {
					rec := send("PUT", field, tag)
					t.Logf("create=%t %s status=%d", create, field, rec.Code)
					if rec.Code != 400 {
						t.Errorf("expected rejection of %q", field)
					}
					if !create && read("19920411") != tag {
						t.Fatal("revision changed")
					}
				}
				if create {
					var count int64
					if err := db.Model(&models.Contact{}).Where("first_name=?", "Cedar").Count(&count).Error; err != nil || count != 0 {
						t.Errorf("created %d contacts: %v", count, err)
					}
				} else {
					var preserved models.ContactReminderScheduled
					if err := db.First(&preserved, "id=? AND contact_reminder_id=? AND triggered_at IS NULL", pending.ID, reminder.ID).Error; err != nil || !preserved.ScheduledAt.Equal(pending.ScheduledAt) {
						t.Fatalf("lost pending delivery: %v", err)
					}
					// The wire representation must be intact before projecting
					// the member's writable fields. An invisible birthday is
					// not a request to replace the CRM's date.
					member := services.NewCardDAVMemberSyncService(db)
					fields := func(names ...string) {
						if _, err := member.Update(vault, user, dto.UpdateCardDAVMemberSyncRequest{Match: "all", SyncFields: names}); err != nil {
							t.Fatal(err)
						}
					}
					fields("email")
					for _, field := range []string{"", "BDAY:", "BDAY;VALUE=text:20240815", "BDAY;ENCODING=b:20240815", "PHOTO;ENCODING=b:QUJ"} {
						before := read("")
						code := 201
						if strings.HasPrefix(field, "PHOTO") {
							code = 400
						}
						res := send("PUT", field, before)
						if res.Code != code {
							t.Fatalf("filtered %q: %d", field, res.Code)
						}
						if code == 400 && read("") != before {
							t.Fatal("malformed transfer changed filtered card")
						}
						if err := db.First(&preserved, "id=? AND contact_reminder_id=? AND triggered_at IS NULL", pending.ID, reminder.ID).Error; err != nil || !preserved.ScheduledAt.Equal(pending.ScheduledAt) {
							t.Fatalf("changed hidden schedule: %v", err)
						}
					}
					fields()
					tag = read("19920411")
					if res := send("PUT", "item1.BDAY;VALUE=date;CALSCALE=gregorian:19920412", tag); res.Code != 201 {
						t.Fatal(res.Code)
					}
					if read("19920412") == tag || send("PUT", "BDAY:19920411", tag).Code != 412 {
						t.Fatal("stale revision allowed")
					}
					tag = read("19920412")
					photo := "PHOTO;ENCODING=b:QUJD\r\n REU="
					if version == "4.0" {
						photo = "PHOTO:data:image/jpeg;base64,QUJDREU="
					}
					if res := send("PUT", photo, tag); res.Code != 201 || read("") == tag || send("PUT", photo, tag).Code != 412 {
						t.Fatalf("photo replacement or stale replay: %d", res.Code)
					}
					for _, model := range []any{&models.ContactReminder{}, &models.ContactReminderScheduled{}, &models.ContactSubscriptionState{}} {
						var n int64
						if err := db.Model(model).Count(&n).Error; err != nil || n != 0 {
							t.Fatalf("%T after clear: %d %v", model, n, err)
						}
					}
				}
			}
		})
	}
}
