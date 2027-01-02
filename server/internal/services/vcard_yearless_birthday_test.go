package services

import (
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/emersion/go-vcard"
	"github.com/naiba/bonds/internal/models"
	"gorm.io/gorm"
)

func TestVCardYearlessBirthdayImportExport(t *testing.T) {
	for _, scenario := range []struct {
		name, property, canonical string
		year                      int
	}{
		{"apple", "BDAY;X-APPLE-OMIT-YEAR=1604:1604-02-27", "--0227", 0},
		{"apple_leap", "BDAY;X-APPLE-OMIT-YEAR=1604:16040229", "--0229", 0},
		{"standard", "BDAY:--0227", "--0227", 0},
		{"legacy", "BDAY:--02-27", "--0227", 0},
		{"real_1604", "BDAY:1604-02-27", "1604-02-27", 1604},
		{"known", "BDAY:1990-02-27", "1990-02-27", 1990},
		{"edited_known_year", "BDAY;X-APPLE-OMIT-YEAR=1604:1990-02-27", "1990-02-27", 1990},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			svc, _, vault, user := setupVCardTest(t)
			result, err := svc.ImportVCard(vault, user, strings.NewReader("BEGIN:VCARD\r\nVERSION:3.0\r\nFN:Birthday Example\r\n"+scenario.property+"\r\nEND:VCARD\r\n"))
			if err != nil || len(result.Contacts) != 1 {
				t.Fatalf("import: %+v %v", result, err)
			}
			id := result.Contacts[0].ID
			var date models.ContactImportantDate
			if err := svc.db.Where("contact_id = ?", id).First(&date).Error; err != nil {
				t.Fatal(err)
			}
			if (scenario.year == 0 && date.Year != nil) || (scenario.year != 0 && (date.Year == nil || *date.Year != scenario.year)) {
				t.Fatalf("persisted year: %v", date.Year)
			}
			if date.IsYearUnknown != (scenario.year == 0) || (scenario.year == 0 && date.DatePrecision != "month_day") || (scenario.year != 0 && date.DatePrecision != "full") {
				t.Fatalf("birthday precision: %+v", date)
			}
			if date.Month == nil || *date.Month != 2 || date.Day == nil {
				t.Fatalf("persisted birthday: %+v", date)
			}
			for _, bulk := range []bool{false, true} {
				var data []byte
				if bulk {
					data, err = svc.ExportVault(vault)
				} else {
					data, err = svc.ExportContact(id, vault)
				}
				if err != nil {
					t.Fatal(err)
				}
				if !strings.Contains(string(data), "BDAY:"+scenario.canonical+"\r\n") || strings.Contains(string(data), "X-APPLE-OMIT-YEAR") {
					t.Fatalf("canonical export: %s", data)
				}
			}
			contact, err := svc.loadContactForVCard(id, vault)
			if err != nil {
				t.Fatal(err)
			}
			card := BuildContactCardDAVV3(contact)
			want := scenario.canonical
			marker := ""
			if scenario.year == 0 {
				want = fmt.Sprintf("1604-%02d-%02d", *date.Month, *date.Day)
				marker = "1604"
			}
			if card.Value(vcard.FieldVersion) != "3.0" || card.Value(vcard.FieldBirthday) != want || card.Get(vcard.FieldBirthday).Params.Get("X-APPLE-OMIT-YEAR") != marker {
				t.Fatalf("CardDAV: %#v", card.Get(vcard.FieldBirthday))
			}
		})
	}
}

func TestVCardYearlessBirthdayInvalidImportRollsBack(t *testing.T) {
	for _, property := range []string{
		"BDAY;X-APPLE-OMIT-YEAR=1604:1604-02-30",
		"BDAY;X-APPLE-OMIT-YEAR=1604:--1301",
		"BDAY;X-APPLE-OMIT-YEAR=1604:0000-01-01",
		"BDAY;X-APPLE-OMIT-YEAR=unknown:1604-02-27",
		"BDAY;X-APPLE-OMIT-YEAR=:1604-02-27",
		"BDAY;X-APPLE-OMIT-YEAR=1604: ",
		"BDAY: \r\nBDAY:1604-02-27",
		"BDAY;X-APPLE-OMIT-YEAR=1604,1990:1604-02-27",
		"BDAY:--0227\r\nBDAY:1990-02-27",
	} {
		t.Run(property, func(t *testing.T) {
			svc, _, vault, user := setupVCardTest(t)
			var before int64
			if err := svc.db.Model(&models.Contact{}).Count(&before).Error; err != nil {
				t.Fatal(err)
			}
			_, err := svc.ImportVCard(vault, user, strings.NewReader("BEGIN:VCARD\r\nVERSION:3.0\r\nFN:Rejected Birthday\r\n"+property+"\r\nEND:VCARD\r\n"))
			if !errors.Is(err, ErrVCardInvalidData) {
				t.Fatalf("want invalid birthday, got %v", err)
			}
			var after int64
			if err := svc.db.Model(&models.Contact{}).Count(&after).Error; err != nil {
				t.Fatal(err)
			}
			if after != before {
				t.Fatalf("partial contact committed: %d -> %d", before, after)
			}
		})
	}
}

func TestVCardYearlessBirthdaySubscriptionCreate(t *testing.T) {
	svc, _, vault, user := setupVCardTest(t)
	var owner models.User
	if err := svc.db.First(&owner, "id = ?", user).Error; err != nil {
		t.Fatal(err)
	}
	card, err := vcard.NewDecoder(strings.NewReader("BEGIN:VCARD\r\nVERSION:3.0\r\nFN:Remote Birthday\r\nBDAY;X-APPLE-OMIT-YEAR=1604:1604-02-29\r\nEND:VCARD\r\n")).Decode()
	if err != nil {
		t.Fatal(err)
	}
	var id, action string
	err = svc.db.Transaction(func(tx *gorm.DB) error {
		var err error
		id, action, err = svc.UpsertContactFromVCard(tx, card, vault, user, owner.AccountID, "", "/remote/yearless.vcf", "initial", nil)
		return err
	})
	if err != nil || action != "created" || id == "" {
		t.Fatalf("subscription create: %s %s %v", id, action, err)
	}
	var date models.ContactImportantDate
	if err := svc.db.Where("contact_id = ?", id).First(&date).Error; err != nil {
		t.Fatal(err)
	}
	if date.Year != nil || date.Month == nil || *date.Month != 2 || date.Day == nil || *date.Day != 29 || !date.IsYearUnknown {
		t.Fatalf("persisted subscription birthday: %+v", date)
	}
	data, err := svc.ExportContact(id, vault)
	if err != nil || !strings.Contains(string(data), "BDAY:--0229\r\n") {
		t.Fatalf("subscription export: %s %v", data, err)
	}
}

func TestVCardImportPreservesUnsupportedUnmarkedBirthdayBehavior(t *testing.T) {
	svc, _, vault, user := setupVCardTest(t)
	// Text birthdays cannot be represented by ImportantDate. File import has
	// always kept the contact while omitting that optional, unrepresentable date.
	result, err := svc.ImportVCard(vault, user, strings.NewReader("BEGIN:VCARD\r\nVERSION:4.0\r\nFN:Text Birthday\r\nN:Birthday;Text;;;\r\nBDAY;VALUE=text:Unknown\r\nEND:VCARD\r\n"))
	if err != nil || len(result.Contacts) != 1 {
		t.Fatalf("unmarked optional birthday blocked import: %+v %v", result, err)
	}
	var contact models.Contact
	if err := svc.db.First(&contact, "id = ?", result.Contacts[0].ID).Error; err != nil {
		t.Fatal(err)
	}
	if contact.FirstName == nil || *contact.FirstName != "Text" {
		t.Fatalf("contact not preserved: %+v", contact)
	}
	var count int64
	if err := svc.db.Model(&models.ContactImportantDate{}).Where("contact_id = ?", contact.ID).Count(&count).Error; err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatalf("invented date for text birthday: %d", count)
	}
}

func TestBirthdayImportTransaction(t *testing.T) {
	svc, _, vault, user := setupVCardTest(t)
	upload := func(field string) error {
		_, err := svc.ImportVCard(vault, user, strings.NewReader("BEGIN:VCARD\r\nVERSION:4.0\r\nFN:Cedar\r\n"+field+"\r\nEND:VCARD\r\n"))
		return err
	}
	check := func(people, birthdays int64) {
		t.Helper()
		var count, dates int64
		if err := svc.db.Model(&models.Contact{}).Where("first_name=?", "Cedar").Count(&count).Error; err != nil {
			t.Fatal(err)
		}
		if err := svc.db.Model(&models.ContactImportantDate{}).Count(&dates).Error; err != nil {
			t.Fatal(err)
		}
		if count != people || dates != birthdays {
			t.Errorf("people=%d birthdays=%d want %d/%d", count, dates, people, birthdays)
		}
	}
	if err := upload("BDAY;VALUE=text:20240815"); err != nil {
		t.Fatal(err)
	}
	check(1, 0)
	failure := errors.New("birthday lookup unavailable")
	if err := svc.db.Callback().Query().Before("gorm:query").Register("reject:birthdate", func(tx *gorm.DB) {
		if tx.Statement.Table == "contact_important_date_types" {
			tx.AddError(failure)
		}
	}); err != nil {
		t.Fatal(err)
	}
	if err := upload("BDAY:19920412"); !errors.Is(err, failure) {
		t.Errorf("lookup error suppressed: %v", err)
	}
	check(1, 0)
	if err := svc.db.Callback().Query().Remove("reject:birthdate"); err != nil {
		t.Fatal(err)
	}
	if err := svc.db.Callback().Create().Before("gorm:create").Register("reject:date", func(tx *gorm.DB) {
		if tx.Statement.Table == "contact_important_dates" {
			tx.AddError(failure)
		}
	}); err != nil {
		t.Fatal(err)
	}
	if err := upload("BDAY:19920412"); !errors.Is(err, failure) {
		t.Fatalf("insert error suppressed: %v", err)
	}
	check(1, 0)
	if err := svc.db.Callback().Create().Remove("reject:date"); err != nil {
		t.Fatal(err)
	}
	if err := upload("BDAY:19920412"); err != nil {
		t.Fatal(err)
	}
	check(2, 1)
}

func TestVCardImportInvalidValueRollsBackBatch(t *testing.T) {
	svc, _, vault, user := setupVCardTest(t)
	const good = "BEGIN:VCARD\r\nVERSION:4.0\r\nFN:First\r\nBDAY:--0229\r\nEND:VCARD\r\n"
	for _, property := range []string{
		"BDAY;VALUE=date;VALUE=text:--0229",
		"BDAY;VALUE=:--0229",
		"TEL;VALUE=uri,text:tel:+15550101010",
		"TEL;VALUE=uri:tel:+1555;ext=%ZZ",
		"TEL;ENCODING=BASE64:KzEyMw==",
		"item1.TEL;ENCODING=b:KzEyMw==",
		"TEL;ENCODING=QUOTED-PRINTABLE:=2B123",
		"TEL;ENCODING=BASE64:%%%",
		"item7.bday;ENCODING=b:QUJ",
		"BDAY;ENCODING=QUOTED-PRINTABLE:1992=ZZ0411",
		"TEL;ENCODING=QUOTED-PRINTABLE:555=",
		"TEL;CHARSET=UTF-8:\xff",
		"BDAY;CHARSET=UTF-16LE:1",
	} {
		t.Run(property, func(t *testing.T) {
			var before, after int64
			contacts := svc.db.Model(&models.Contact{}).Where("vault_id = ?", vault)
			if err := contacts.Count(&before).Error; err != nil {
				t.Fatal(err)
			}
			bad := "BEGIN:VCARD\r\nVERSION:4.0\r\nFN:Second\r\n" + property + "\r\nEND:VCARD\r\n"
			_, err := svc.ImportVCard(vault, user, strings.NewReader(good+bad))
			if dbErr := contacts.Count(&after).Error; dbErr != nil {
				t.Fatal(dbErr)
			}
			if !errors.Is(err, ErrVCardInvalidData) || before != after {
				t.Fatalf("expected invalid data and full rollback, got %v, contacts %d -> %d", err, before, after)
			}
		})
	}
}

func TestVCardImportReadFailure(t *testing.T) {
	const first = "BEGIN:VCARD\r\nVERSION:4.0\r\nFN:Birch\r\nBDAY:--0229\r\nEND:VCARD\r\n"
	const next = "BEGIN:VCARD\r\nVERSION:4.0\r\nFN:Willow\r\nBDAY:1992-04-09\r\nEND:VCARD"
	for _, tc := range []struct {
		name, cut string
		fault     error
	}{
		{"between_cards", "\r\n", errors.New("file read failed")},
		{"partial_line", "BEGIN:VCARD\r\nFN:Will", io.ErrUnexpectedEOF},
		{"folded_line", "BEGIN:VCARD\r\nFN:Wil\r\n lo", io.ErrNoProgress},
		{"trailing_read", next + "\r\n\r\n", io.ErrClosedPipe},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, _, vault, user := setupVCardTest(t)
			db := svc.db
			counts := func() [3]int64 {
				t.Helper()
				var rows [3]int64
				for i, m := range []any{&models.Contact{}, &models.ContactVaultUser{}, &models.ContactImportantDate{}} {
					if err := db.Model(m).Count(&rows[i]).Error; err != nil {
						t.Fatal(err)
					}
				}
				return rows
			}
			before := counts()
			inserted := 0
			if err := db.Callback().Create().After("gorm:create").Register("test:staged_birthday", func(tx *gorm.DB) {
				if tx.Statement.Table == "contact_important_dates" && tx.Error == nil {
					inserted++
				}
			}); err != nil {
				t.Fatal(err)
			}
			r := io.MultiReader(strings.NewReader(first+tc.cut), iotest.ErrReader(tc.fault))
			response, err := svc.ImportVCard(vault, user, r)
			after := counts()
			t.Logf("staged birthdays=%d before=%v after=%v error=%v", inserted, before, after, err)
			if inserted < 1 || !errors.Is(err, tc.fault) || response != nil || after != before {
				t.Fatal("lost read failure or committed partial import")
			}
			response, err = NewVCardService(db).ImportVCard(vault, user, strings.NewReader(first+next))
			got := counts()
			if err != nil || response.ImportedCount != 2 || response.SkippedCount != 0 || len(response.Errors) != 0 || got != [3]int64{before[0] + 2, before[1] + 2, before[2] + 2} {
				t.Fatalf("retry: rows=%v error=%v", got, err)
			}
		})
	}
}
