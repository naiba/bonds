package dav

import (
	"bytes"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/emersion/go-vcard"
	"github.com/emersion/go-webdav/carddav"
	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
	"github.com/naiba/bonds/internal/services"
	"gorm.io/gorm"
)

func TestBirthdaySnapshotAcrossVaultMove(t *testing.T) {
	for _, view := range []string{"dates", "reminders", "contact", "list", "vcard", "export", "CardDAV", "addressbook"} {
		t.Run(view, func(t *testing.T) {
			check := func(e error) {
				t.Helper()
				if e != nil {
					t.Fatal(e)
				}
			}
			_, db, ctx, src, u := setupCardDAVTest(t)
			db = calendarWriterDB(t, db)
			backend := NewCardDAVBackend(db, t.TempDir())
			dst, err := services.NewVaultService(db).CreateVault(AccountIDFromContext(ctx), u, dto.CreateVaultRequest{Name: "Second"}, "en")
			check(err)
			contacts := services.NewContactService(db)
			person, err := contacts.CreateContact(src, u, dto.CreateContactRequest{FirstName: "River"})
			check(err)
			id := person.ID
			var birth models.ContactImportantDateType
			check(db.Where("vault_id=? AND internal_type=?", src, "birthdate").First(&birth).Error)
			dates := services.NewImportantDateService(db)
			_, err = dates.Create(id, src, dto.CreateImportantDateRequest{Label: "Birthday", ContactImportantDateTypeID: &birth.ID, DatePrecision: "full", Year: new(1992), Month: new(4), Day: new(9), RemindMe: new(true)})
			check(err)
			cards := services.NewVCardService(db)
			birthday := func(c *dto.ContactResponse) string {
				if c == nil || c.Birthdate == nil {
					return ""
				}
				d := c.Birthdate
				return fmt.Sprintf("%04d%02d%02d", *d.Year, *d.Month, *d.Day)
			}
			read := func(v string) (string, error) {
				book := "/dav/addressbooks/" + u + "/" + v + "/"
				var card vcard.Card
				switch view {
				case "dates":
					list, err := dates.List(id, v)
					if err != nil || len(list) == 0 {
						return "", err
					}
					if len(list) != 1 {
						t.Fatal("duplicate date")
					}
					return fmt.Sprintf("%04d%02d%02d", *list[0].Year, *list[0].Month, *list[0].Day), nil
				case "reminders":
					list, err := services.NewReminderService(db).List(id, v)
					if err != nil || len(list) == 0 {
						return "", err
					}
					if len(list) != 1 {
						t.Fatal("duplicate reminder")
					}
					return fmt.Sprintf("%04d%02d%02d", *list[0].Year, *list[0].Month, *list[0].Day), nil
				case "contact":
					c, e := contacts.GetContact(id, u, v)
					return birthday(c), e
				case "list":
					list, _, e := contacts.ListContacts(v, u, 1, 10, "", "", "")
					if e != nil || len(list) == 0 {
						return "", e
					}
					return birthday(&list[0]), nil
				case "vcard", "export":
					var data []byte
					var e error
					if view == "vcard" {
						data, e = cards.ExportContact(id, v)
					} else {
						data, e = cards.ExportVault(v)
					}
					if e != nil || len(data) == 0 {
						return "", e
					}
					card, e = vcard.NewDecoder(bytes.NewReader(data)).Decode()
					check(e)
				case "CardDAV":
					obj, e := backend.GetAddressObject(ctx, book+id+".vcf", &carddav.AddressDataRequest{AllProp: true})
					if e != nil {
						return "", e
					}
					card = obj.Card
				case "addressbook":
					objs, e := backend.ListAddressObjects(ctx, book, &carddav.AddressDataRequest{AllProp: true})
					if e != nil || len(objs) == 0 {
						return "", e
					}
					card = objs[0].Card
				}
				return strings.ReplaceAll(card.Value("BDAY"), "-", ""), nil
			}
			before, e := read(src)
			check(e)
			if before != "19920409" {
				t.Fatal("bad initial", before)
			}
			// Commit the move after reading the owner but before loading the birthday.
			table := "contact_important_dates"
			if view == "reminders" {
				table = "contact_reminders"
			}
			var moved atomic.Bool
			check(db.Callback().Query().Before("gorm:query").Register("calendar:reader_move", func(tx *gorm.DB) {
				if tx.Statement.Table != table || !moved.CompareAndSwap(false, true) {
					return
				}
				_, e := services.NewContactMoveService(db).Move(id, src, dst.ID, u)
				check(e)
				var d models.ContactImportantDate
				check(db.First(&d, "contact_id=?", id).Error)
				_, e = dates.Update(d.ID, id, dst.ID, dto.UpdateImportantDateRequest{Label: d.Label, ContactImportantDateTypeID: d.ContactImportantDateTypeID, DatePrecision: "full", CalendarType: "gregorian", Year: d.Year, Month: d.Month, Day: new(10), RemindMe: new(true)})
				check(e)
			}))
			during, de := read(src)
			after, ae := read(src)
			target, te := read(dst.ID)
			check(te)
			t.Logf("view=%s source before=%s during=%s err=%v after=%q err=%v destination=%s", view, before, during, de, after, ae, target)
			if !moved.Load() || after != "" || target != "19920410" {
				t.Fatal("move boundaries invalid")
			}
			if de != nil || during != before {
				t.Error("expected the source birthday from before the move")
			}
		})
	}
}
