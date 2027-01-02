package dav

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
	"github.com/naiba/bonds/internal/services"
	"github.com/naiba/bonds/internal/testutil"
)

func TestCardDAVCalendarContention(t *testing.T) {
	for _, source := range []string{"put", "pull"} {
		for _, action := range []string{"move", "member"} {
			t.Run(source+"_"+action, func(t *testing.T) {
				backend, db, ctx, vault, user := setupCardDAVTest(t)
				if db.Dialector.Name() != "postgres" {
					t.Skip("requires independent row locks")
				}
				check := func(err error) {
					t.Helper()
					if err != nil {
						t.Fatal(err)
					}
				}
				account := AccountIDFromContext(ctx)
				person := createTestContact(t, db, vault, user, "Maple", "Leaf")
				dates := services.NewImportantDateService(db)
				var birth models.ContactImportantDateType
				check(db.First(&birth, "vault_id=? AND internal_type=?", vault, "birthdate").Error)
				var compete func() error
				var moved string
				var anniversary uint
				if action == "member" {
					// Insert the anniversary first, so its reminder sorts before the birthday.
					date, err := dates.Create(person.ID, vault, dto.CreateImportantDateRequest{Label: "Anniversary", Month: new(5), Day: new(14), Year: new(2001), DatePrecision: "full", RemindMe: new(true)})
					check(err)
					anniversary = date.ID
					member, err := services.NewAuthService(db, testutil.TestJWTConfig()).Register(dto.RegisterRequest{FirstName: "New", LastName: "Reader", Email: "reader@example.com", Password: "password123"}, "en")
					check(err)
					check(db.Model(&models.User{}).Where("id=?", member.User.ID).Update("account_id", account).Error)
					check(db.Create(&models.AccountMembership{AccountID: account, UserID: member.User.ID}).Error)
					compete = func() error {
						_, err := services.NewVaultUsersService(db).Add(vault, dto.AddVaultUserRequest{Email: "reader@example.com", Permission: 200})
						return err
					}
				} else {
					from, err := services.NewVaultService(db).CreateVault(account, user, dto.CreateVaultRequest{Name: "Other"}, "en")
					check(err)
					moved = createTestContact(t, db, from.ID, user, "Beech", "Tree").ID
					_, err = dates.Create(moved, from.ID, dto.CreateImportantDateRequest{Label: "Event", Month: new(7), Day: new(15), Year: new(2001), DatePrecision: "full", RemindMe: new(true)})
					check(err)
					compete = func() error {
						_, err := services.NewContactMoveService(db).Move(moved, from.ID, vault, user)
						return err
					}
				}
				_, err := dates.Create(person.ID, vault, dto.CreateImportantDateRequest{Label: "Birthday", ContactImportantDateTypeID: &birth.ID, Month: new(4), Day: new(9), Year: new(1992), DatePrecision: "full", RemindMe: new(true)})
				check(err)
				path := "/dav/addressbooks/" + user + "/" + vault + "/" + person.ID + ".vcf"
				obj, err := backend.GetAddressObject(ctx, path, nil)
				check(err)
				obj.Card.SetValue("BDAY", "1992-04-10")
				obj.Card.SetValue("X-ANNIVERSARY", "2002-06-11")
				sync := func() error {
					_, err := backend.PutAddressObject(context.WithValue(ctx, cardDAVPublicationSource{}, "peer"), path, obj.Card, nil)
					return err
				}
				if source == "pull" {
					server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						body, _ := io.ReadAll(r.Body)
						if !strings.Contains(string(body), "addressbook-query") {
							w.WriteHeader(http.StatusNotImplemented)
							return
						}
						w.Header().Set(services.DavPublicationHeader, services.DavStableContactID)
						w.Header().Set("Content-Type", "application/xml")
						w.WriteHeader(http.StatusMultiStatus)
						fmt.Fprintf(w, `<d:multistatus xmlns:d="DAV:" xmlns:c="urn:ietf:params:xml:ns:carddav"><d:response><d:href>/people/maple.vcf</d:href><d:propstat><d:prop><d:getetag>"new"</d:getetag><c:address-data>BEGIN:VCARD
VERSION:3.0
UID:%s
FN:Maple Leaf
N:Leaf;Maple;;;
BDAY:1992-04-10
X-ANNIVERSARY:2002-06-11
END:VCARD
</c:address-data></d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat></d:response></d:multistatus>`, person.ID)
					}))
					defer server.Close()
					books := services.NewDavClientService(db, "test")
					sub, err := books.Create(vault, user, dto.CreateDavSubscriptionRequest{URI: server.URL + "/", Username: "test", Password: "test", AddressBookPath: "/people/", SyncWay: services.SyncWayPull})
					check(err)
					check(db.Create(&models.ContactSubscriptionState{ContactID: person.ID, AddressBookSubscriptionID: sub.ID, DistantURI: "/people/maple.vcf", DistantEtag: "old", AnniversaryID: &anniversary}).Error)
					check(books.UpdateSyncStatus(&models.AddressBookSubscription{ID: sub.ID}, nil, time.Now().UTC()))
					sync = func() error {
						res, err := services.NewDavSyncService(db, books, services.NewVCardService(db)).SyncSubscription(ctx, sub.ID, vault)
						if err != nil || res.Errors != 0 || res.Updated != 1 {
							return fmt.Errorf("pull %+v err=%v", res, err)
						}
						return nil
					}
				}
				testutil.RunWithLockContention(t, db, "users", "FOR NO KEY UPDATE", sync, compete)
				saved, err := backend.GetAddressObject(ctx, path, nil)
				check(err)
				if saved.Card.Value("BDAY") != "1992-04-10" || saved.Card.Value("X-ANNIVERSARY") != "2002-06-11" {
					t.Fatalf("saved dates %s %s", saved.Card.Value("BDAY"), saved.Card.Value("X-ANNIVERSARY"))
				}
				want := map[string]int{"-04-10": 2, "-06-11": 2}
				if moved != "" {
					check(db.First(&models.Contact{}, "id=? AND vault_id=?", moved, vault).Error)
					want = map[string]int{"-04-10": 1, "-07-15": 1}
				}
				var scheduled []models.ContactReminderScheduled
				check(db.Preload("ContactReminder").Preload("UserNotificationChannel").Where("triggered_at IS NULL").Find(&scheduled).Error)
				seen := map[string]bool{}
				for _, row := range scheduled {
					day := *row.StartDate
					key := *row.UserNotificationChannel.UserID + day
					if seen[key] || row.ContactReminder.ContactID != person.ID && row.ContactReminder.ContactID != moved {
						t.Fatal("duplicate or unrelated schedule")
					}
					seen[key] = true
					want[day[len(day)-6:]]--
				}
				for day, n := range want {
					if n != 0 {
						t.Errorf("%s missing schedules=%d", day, n)
					}
				}
			})
		}
	}
}
