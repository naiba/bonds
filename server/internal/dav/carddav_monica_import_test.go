package dav

import (
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/naiba/bonds/internal/models"
	"github.com/naiba/bonds/internal/services"
	"gorm.io/gorm"
)

func TestCardDAVMonicaFieldRecovery(t *testing.T) {
	const input = `{"version":"1.0-preview.1","account":{"instance":{"contact_field_types":[
 {"uuid":"phone","properties":{"type":"phone"}},{"uuid":"email","properties":{"type":"email"}}
 ]},"data":[{"type":"contacts","values":[{"uuid":"garden","properties":{"first_name":"Elm","birthdate":"2000-02-29"},"data":[
 {"type":"addresses","values":[{"properties":{"street":"First"}},{"properties":{"street":"Second"}}]},
 {"type":"contact_fields","values":[{"properties":{"type":"phone","data":"123"}},{"properties":{"type":"phone","data":"456"}},{"properties":{"type":"email","data":"elm@example.test"}}]}
 ]}]}]}}`
	for _, mode := range []string{"combined", "successive_fields", "registration_failure", "remote_failure"} {
		t.Run(mode, func(t *testing.T) {
			a, b := startAddressBookPeer(t, false), startAddressBookPeerWithLimit(t, false, 6)
			book := a.subscribe(t, b, services.SyncWayPush)
			importer := services.NewMonicaImportService(a.db, "")
			importer.SetDavPushService(a.push)
			// Recover phone, email and address independently, keeping the first
			// phone and address in every import and in every confirmed revision.
			var recovered atomic.Int32
			if err := a.db.Callback().Create().Before("gorm:create").Register("test:optional_fields", func(tx *gorm.DB) {
				switch row := tx.Statement.Dest.(type) {
				case *models.ContactInformation:
					if row.Data == "456" && recovered.Load() < 1 || row.Data == "elm@example.test" && recovered.Load() < 2 {
						tx.AddError(gorm.ErrInvalidTransaction)
					}
				case *models.Address:
					if row.Line1 != nil && *row.Line1 == "Second" && recovered.Load() < 3 {
						tx.AddError(gorm.ErrInvalidTransaction)
					}
				}
			}); err != nil {
				t.Fatal(err)
			}
			var rejectRegistration, rejectRemote atomic.Bool
			writingAddress, replayed := make(chan struct{}), make(chan struct{})
			if err := a.db.Callback().Update().Before("gorm:update").Register("test:monica_request", func(tx *gorm.DB) {
				if tx.Statement.Table == "contact_subscription_states" && rejectRegistration.CompareAndSwap(true, false) {
					tx.AddError(gorm.ErrInvalidTransaction)
				}
			}); err != nil {
				t.Fatal(err)
			}
			if err := b.db.Callback().Create().Before("gorm:create").Register("test:peer_address", func(tx *gorm.DB) {
				if tx.Statement.Table == "addresses" && rejectRemote.CompareAndSwap(true, false) {
					close(writingAddress)
					<-replayed
					tx.AddError(gorm.ErrInvalidTransaction)
				}
			}); err != nil {
				t.Fatal(err)
			}
			load := func(data string, contacts, addresses, failures int) {
				t.Helper()
				result, err := importer.Import(a.vault, a.user, []byte(data))
				if err != nil || result.ImportedContacts != contacts || result.SkippedCount != 1-contacts || result.ImportedAddresses != addresses || len(result.Errors) != failures {
					t.Fatalf("import %+v err=%v", result, err)
				}
			}
			state := func() models.ContactSubscriptionState {
				t.Helper()
				var s models.ContactSubscriptionState
				if err := a.db.First(&s, "address_book_subscription_id=?", book).Error; err != nil {
					t.Fatal(err)
				}
				return s
			}
			load(input, 1, 1, 3)
			waitForPeerPublications(t, a, b)
			original := state()
			if original.DistantEtag == "" || original.PushRequested || b.puts.Load() != 1 {
				t.Fatal("partial card not confirmed")
			}
			check := func(peer *addressBookPeer, fields int) {
				t.Helper()
				var c models.Contact
				if err := peer.db.Preload("ContactInformations").Preload("Addresses").Preload("ImportantDates").First(&c, "id=?", original.ContactID).Error; err != nil || peer.count(t) != 1 || len(c.ImportantDates) != 1 {
					t.Fatalf("contact or birthday missing or duplicated: %v", err)
				}
				d := c.ImportantDates[0]
				if d.Year == nil || *d.Year != 2000 || d.Month == nil || *d.Month != 2 || d.Day == nil || *d.Day != 29 {
					t.Fatal("birthday changed")
				}
				var info, streets []string
				for _, v := range c.ContactInformations {
					info = append(info, v.Data)
				}
				for _, v := range c.Addresses {
					if v.Line1 == nil {
						t.Fatal("empty address")
					}
					streets = append(streets, *v.Line1)
				}
				slices.Sort(info)
				slices.Sort(streets)
				t.Logf("recovered=%d info=%v streets=%v PUT=%d", fields, info, streets, b.puts.Load())
				wantStreets := []string{"First"}
				if fields == 3 {
					wantStreets = append(wantStreets, "Second")
				}
				wantInformation := []string{"123", "456", "elm@example.test"}[:1+min(fields, 2)]
				if !slices.Equal(info, wantInformation) || !slices.Equal(streets, wantStreets) {
					t.Fatal("incorrect recovered card")
				}
			}
			check(a, 0)
			check(b, 0)
			load(input, 0, 0, 3)
			waitForPeerPublications(t, a, b)
			if b.puts.Load() != 1 {
				t.Fatal("failed fields requested publication")
			}
			want := int32(2)
			switch mode {
			case "successive_fields":
				withoutBirthday := strings.Replace(input, `,"birthdate":"2000-02-29"`, "", 1)
				for n := 1; n <= 2; n++ {
					recovered.Store(int32(n))
					load(withoutBirthday, 0, 0, 3-n)
					waitForPeerPublications(t, a, b)
					check(a, n)
					check(b, n)
					if b.puts.Load() != int32(n+1) {
						t.Fatal("expected one publication per restored field")
					}
				}
				want = 4
			case "registration_failure":
				recovered.Store(3)
				rejectRegistration.Store(true)
				load(input, 0, 0, 1)
				waitForPeerPublications(t, a, b)
				check(a, 0)
				check(b, 0)
				if rejectRegistration.Load() || b.puts.Load() != 1 || state().DistantEtag != original.DistantEtag {
					t.Fatal("failed request did not roll back")
				}
			case "remote_failure":
				rejectRemote.Store(true)
				want = 3
			}
			recovered.Store(3)
			load(input, 0, 1, 0)
			if mode == "remote_failure" {
				// Replay the complete input while the remote transaction is open.
				func() {
					defer close(replayed)
					if s := state(); !s.PushRequested && s.PushLeaseUntil == nil {
						t.Fatal("no durable publication after recovery")
					}
					select {
					case <-writingAddress:
						load(input, 0, 0, 0)
						if s := state(); s.PushLeaseUntil == nil || s.PushRequested {
							t.Fatal("duplicate reimport changed the active request")
						}
					case <-time.After(10 * time.Second):
						t.Fatal("remote update did not reach address storage")
					}
				}()
				deadline := time.Now().Add(10 * time.Second)
				for {
					s := state()
					if s.PushLeaseUntil == nil {
						// The persisted mask covers TEL, EMAIL and ADR, not BDAY.
						const details = 1 | 2 | 4
						if !s.PushRequested || s.UnpublishedProperties != details || rejectRemote.Load() {
							t.Fatalf("failed publication pending=%t properties=%d PUT=%d", s.PushRequested, s.UnpublishedProperties, b.puts.Load())
						}
						break
					}
					if time.Now().After(deadline) {
						t.Fatal("failed PUT did not settle")
					}
					time.Sleep(10 * time.Millisecond)
				}
				t.Log("remote write rolled back with all three properties pending")
				check(a, 3)
				check(b, 0)
			}
			// A new scheduler must find the durable request even after a restart.
			if mode != "remote_failure" {
				waitForPeerPublications(t, a, b)
				if b.puts.Load() != want {
					t.Errorf("before scheduler PUT=%d want %d", b.puts.Load(), want)
				}
			}
			t.Logf("before scheduled sync PUT=%d", b.puts.Load())
			if err := services.NewDavSyncService(a.db, a.books, services.NewVCardService(a.db)).SyncAllDue(t.Context()); err != nil {
				t.Fatal(err)
			}
			check(a, 3)
			check(b, 3)
			if b.puts.Load() != want {
				t.Fatalf("after scheduler PUT=%d want %d", b.puts.Load(), want)
			}
			load(input, 0, 0, 0)
			waitForPeerPublications(t, a, b)
			a.sync(t, book)
			check(a, 3)
			check(b, 3)
			final := state()
			if final.ID != original.ID || final.DistantEtag == "" || final.PushRequested || final.UnpublishedProperties != 0 || b.puts.Load() != want || b.deletes.Load() != 0 {
				t.Fatalf("replay PUT=%d want %d or unconfirmed revision", b.puts.Load(), want)
			}
		})
	}
}
