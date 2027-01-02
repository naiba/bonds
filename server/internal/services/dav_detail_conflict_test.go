package services

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/emersion/go-vcard"
	"github.com/emersion/go-webdav/carddav"
	"github.com/naiba/bonds/internal/database"
	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
	"gorm.io/gorm"
)

// A failed conditional PUT cannot acknowledge a local edit. Exercise the
// real publication worker, then pull the independent revision after restart.
func TestDavDetailConflict(t *testing.T) {
	for _, mode := range []string{"phone", "email", "preferred", "remove-phone", "add-phone", "add-email", "address", "remove-address", "add-address", "first-pull", "empty-delta", "newer-conflict", "remote-birthday", "legacy", "pull-only", "delayed-confirmation", "confirmed", "kind-alias", "coordinates"} {
		t.Run(mode, func(t *testing.T) {
			pull, books, cards, vault, user, _ := setupDavSyncTest(t)
			db := pull.db
			check := func(err error) { t.Helper(); checkDavPublication(t, err) }
			id := createPublishedBirthday(t, db, vault, user)
			infos := NewContactInformationService(db)
			addresses := NewAddressService(db)
			var phone, email models.ContactInformationType
			check(db.Where("type=?", "phone").First(&phone).Error)
			check(db.Where("type=?", "email").First(&email).Error)
			number, err := infos.Create(id, vault, dto.CreateContactInformationRequest{TypeID: phone.ID, Data: "+15550100", Kind: "mobile"})
			check(err)
			mail, err := infos.Create(id, vault, dto.CreateContactInformationRequest{TypeID: email.ID, Data: "old@example.test"})
			check(err)
			address, err := addresses.Create(id, vault, dto.CreateAddressRequest{City: "Vienna"})
			check(err)
			path := "/people/" + id + ".vcf"
			old, err := cards.ExportContactToVCard(id, vault)
			check(err)
			old.SetName(&vcard.Name{GivenName: "Remote"})
			old.SetValue("FN", "Remote")
			remote := carddav.AddressObject{Path: path, ETag: "independent", Card: old}
			if mode == "remote-birthday" {
				// A phone conflict cannot reserve an independent remote birthday.
				remote.Card.SetValue("BDAY", "19920414")
			}
			changed := mode != "kind-alias" && mode != "coordinates"
			conflict := changed && mode != "confirmed"
			wantPhone, wantEmail, wantCity := "+15550100", "old@example.test", "Vienna"
			switch mode {
			case "email":
				wantEmail = "new@example.test"
			case "remove-phone":
				wantPhone = ""
			case "address":
				wantCity = "Graz"
			case "remove-address":
				wantCity = ""
			case "phone", "first-pull", "empty-delta", "newer-conflict", "remote-birthday", "legacy", "pull-only", "delayed-confirmation", "confirmed":
				wantPhone = "+15550199"
			}
			verify := func(stage string, card vcard.Card) {
				t.Helper()
				phones := cardFieldValues(card, "TEL")
				slices.Sort(phones)
				mailValues := cardFieldValues(card, "EMAIL")
				slices.Sort(mailValues)
				emails := strings.Join(mailValues, ",")
				cities := []string{}
				for _, a := range card.Addresses() {
					cities = append(cities, a.Locality)
				}
				slices.Sort(cities)
				wantNumbers := wantPhone
				if mode == "add-phone" {
					wantNumbers += ",+15550101"
				}
				wantMail, wantCities := wantEmail, wantCity
				if mode == "add-email" {
					wantMail = "extra@example.test," + wantMail
				}
				if mode == "add-address" {
					wantCities = "Graz," + wantCities
				}
				name := "River"
				if stage == "readback" && !conflict {
					name = "Remote"
				}
				t.Logf("%s name=%s phones=%v mail=%s cities=%v", stage, card.Value("FN"), phones, emails, cities)
				for _, field := range card["EMAIL"] {
					if field.Value == "extra@example.test" && field.Params.Get("PREF") != "" {
						t.Errorf("%s non-preferred email became preferred", stage)
					}
				}
				if card.Value("FN") != name || strings.Join(phones, ",") != wantNumbers || emails != wantMail || strings.Join(cities, ",") != wantCities || mode == "preferred" && (card.Get("TEL") == nil || card.Get("TEL").Params.Get("PREF") != "") {
					t.Errorf("%s lost a local edit or rejected an unrelated remote change", stage)
				}
			}
			var puts atomic.Int32
			sent := make(chan struct{}, 1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				expected := `"base"`
				if mode == "delayed-confirmation" && puts.Load() == 1 {
					expected = `"published"`
				}
				if r.Method != "PUT" || r.URL.Path != path || r.Header.Get("If-Match") != expected || r.Header.Get("If-None-Match") != "" {
					t.Errorf("unsafe request %s %s", r.Method, r.URL.Path)
					w.WriteHeader(400)
					return
				}
				attempt := puts.Add(1)
				card, err := vcard.NewDecoder(r.Body).Decode()
				if mode == "delayed-confirmation" && attempt == 1 {
					if err != nil || card.Value("TEL") != "+15550150" {
						t.Error("incorrect first publication")
					}
					// Commit the second edit before the first receipt reaches the worker.
					if _, err := infos.Update(number.ID, id, vault, dto.UpdateContactInformationRequest{TypeID: phone.ID, Data: wantPhone, Kind: "cell"}); err != nil {
						t.Error(err)
					}
					w.Header().Set("ETag", `"published"`)
					w.WriteHeader(http.StatusNoContent)
					return
				}
				if err != nil {
					t.Error(err)
				} else {
					verify("PUT", card)
				}
				if mode == "confirmed" {
					w.Header().Set("ETag", `"published"`)
					w.WriteHeader(http.StatusNoContent)
				} else {
					w.WriteHeader(412)
				}
				select {
				case sent <- struct{}{}:
				default:
				}
			}))
			defer server.Close()
			way := uint8(SyncWayBoth)
			if !changed || mode == "pull-only" {
				way = SyncWayPull
			}
			book, err := books.Create(vault, user, dto.CreateDavSubscriptionRequest{URI: server.URL + "/", AddressBookPath: "/people/", Username: "calendar", Password: "synthetic", SyncWay: way})
			check(err)
			if mode == "legacy" {
				check(db.Model(&models.Contact{}).Where("id=?", id).UpdateColumns(map[string]any{"distant_uri": path, "distant_uuid": id, "distant_etag": "base"}).Error)
			} else {
				check(upsertContactSubscriptionState(db, id, book.ID, path, "base"))
			}
			if mode != "first-pull" {
				check(books.UpdateSyncStatus(&models.AddressBookSubscription{ID: book.ID}, new("start"), time.Now()))
			}
			push := NewDavPushService(db, books, cards)
			infos.SetDavPushService(push)
			addresses.SetDavPushService(push)
			switch mode {
			case "delayed-confirmation":
				_, err = infos.Update(number.ID, id, vault, dto.UpdateContactInformationRequest{TypeID: phone.ID, Data: "+15550150", Kind: "cell"})
			case "email":
				_, err = infos.Update(mail.ID, id, vault, dto.UpdateContactInformationRequest{TypeID: email.ID, Data: wantEmail})
			case "preferred":
				_, err = infos.Update(number.ID, id, vault, dto.UpdateContactInformationRequest{TypeID: phone.ID, Data: wantPhone, Kind: "mobile", Pref: new(false)})
			case "remove-phone":
				err = infos.Delete(number.ID, id, vault)
			case "add-phone":
				_, err = infos.Create(id, vault, dto.CreateContactInformationRequest{TypeID: phone.ID, Data: "+15550101", Pref: new(false)})
			case "add-email":
				_, err = infos.Create(id, vault, dto.CreateContactInformationRequest{TypeID: email.ID, Data: "extra@example.test", Pref: new(false)})
			case "remove-address":
				err = addresses.Delete(address.ID, id, vault)
			case "add-address":
				_, err = addresses.Create(id, vault, dto.CreateAddressRequest{City: "Graz"})
			case "address", "coordinates":
				_, err = addresses.Update(address.ID, id, vault, dto.UpdateAddressRequest{City: wantCity, Latitude: new(1.0), Longitude: new(2.0)})
			default:
				_, err = infos.Update(number.ID, id, vault, dto.UpdateContactInformationRequest{TypeID: phone.ID, Data: wantPhone, Kind: "cell"})
			}
			check(err)
			if way == SyncWayBoth {
				select {
				case <-sent:
					push.operationLocks.lock(id)()
				case <-time.After(5 * time.Second):
					t.Fatal("missing conditional PUT")
				}
			}
			if mode == "confirmed" {
				remote.Card.Get("TEL").Value = wantPhone
			}
			empty := mode == "empty-delta"
			client := &mockCardDAVClient{
				syncCollFn: func(context.Context, string, *carddav.SyncQuery) (*carddav.SyncResponse, error) {
					if empty {
						empty = false
						return &carddav.SyncResponse{SyncToken: "empty"}, nil
					}
					return &carddav.SyncResponse{SyncToken: "changed", Updated: []carddav.AddressObject{remote}}, nil
				},
				multiGetFn: func(context.Context, string, *carddav.AddressBookMultiGet) ([]carddav.AddressObject, error) {
					return []carddav.AddressObject{remote}, nil
				},
			}
			for round := range 3 {
				if (mode == "newer-conflict" || mode == "remote-birthday") && round == 1 {
					// A second remote name change still contains the old phone.
					remote.ETag = "next"
					remote.Card.SetName(&vcard.Name{GivenName: "Second"})
					remote.Card.SetValue("FN", "Second")
				}
				pull = NewDavSyncService(db, books, cards)
				pull.SetClientFactory(&mockCardDAVClientFactory{client: client})
				result, err := pull.SyncSubscription(context.Background(), book.ID, vault)
				check(err)
				if result.Errors != 0 {
					t.Fatalf("pull=%+v", result)
				}
				got, err := cards.ExportContactToVCard(id, vault)
				check(err)
				verify("readback", got)
			}
			var state models.ContactSubscriptionState
			check(db.First(&state, "contact_id=?", id).Error)
			t.Logf("PUTs=%d accepted=%s rejected=%s pending=%d", puts.Load(), state.DistantEtag, state.RejectedEtag, state.UnpublishedProperties)
			var pending uint8
			if conflict && way == SyncWayBoth {
				switch mode {
				case "email", "add-email":
					pending = davEmail
				case "address", "remove-address", "add-address":
					pending = davAddress
				default:
					pending = davTelephone
				}
			}
			if state.UnpublishedProperties != pending {
				t.Errorf("pending properties=%d want %d", state.UnpublishedProperties, pending)
			}
			wantAccepted, wantRejected := "independent", ""
			var wantPuts int32
			if way == SyncWayBoth {
				wantPuts = 1
			}
			if conflict {
				wantAccepted, wantRejected = "base", remote.ETag
			}
			if mode == "delayed-confirmation" {
				wantAccepted, wantPuts = "published", 2
			}
			if state.PushRequested || state.CardDigest != "" || state.PushLeaseUntil != nil || puts.Load() != wantPuts || state.DistantEtag != wantAccepted || state.RejectedEtag != wantRejected {
				t.Error("incorrect conflict settlement")
			}
			if key := map[string]string{"add-email": "EMAIL", "add-phone": "TEL", "add-address": "ADR"}[mode]; key != "" {
				card, err := cards.ExportContactToVCard(id, vault)
				check(err)
				card.SetValue("FN", "Ash")
				card.SetName(&vcard.Name{GivenName: "Ash"})
				slices.Reverse(card[key])
				remote.Card = card
				// Duplicates and parameters are meaningful, but order is not.
				for _, stage := range []string{"duplicate", "parameter", "reversed"} {
					remote.ETag = stage
					fields := card[key]
					switch stage {
					case "duplicate":
						card[key] = append(slices.Clone(fields), fields[0])
					case "parameter":
						changed := *fields[0]
						changed.Params = cloneVCardParams(changed.Params)
						changed.Params.Set("PREF", "2")
						card[key] = slices.Clone(fields)
						card[key][0] = &changed
					}
					result, err := pull.SyncSubscription(t.Context(), book.ID, vault)
					check(err)
					card[key] = fields
					got, err := cards.ExportContactToVCard(id, vault)
					check(err)
					t.Logf("%s %s updates=%d name=%s", key, stage, result.Updated, got.Value("FN"))
					want := "River"
					if stage == "reversed" {
						want = "Ash"
					}
					if result.Errors != 0 || got.Value("FN") != want || len(got[key]) != 2 || (result.Updated == 1) != (stage == "reversed") {
						t.Fatalf("incorrect %s convergence for %s", key, stage)
					}
				}
			}
			if mode == "newer-conflict" || mode == "remote-birthday" {
				// A matching TEL resolves only the outstanding edit. An
				// independent EMAIL and a subsequent TEL must both be accepted.
				for i, value := range []string{wantPhone, "+15550177"} {
					remote.Card.Get("TEL").Value = value
					remote.Card.Get("EMAIL").Value = "second@example.test"
					remote.ETag = []string{"matched", "later"}[i]
					result, err := pull.SyncSubscription(context.Background(), book.ID, vault)
					check(err)
					got, err := cards.ExportContactToVCard(id, vault)
					check(err)
					t.Logf("resolved %s updates=%d phone=%s birthday=%s", remote.ETag, result.Updated, got.Value("TEL"), got.Value("BDAY"))
					if mode == "remote-birthday" && strings.ReplaceAll(got.Value("BDAY"), "-", "") != "19920414" {
						t.Fatal("phone convergence blocked independent birthday")
					}
					if result.Errors != 0 || result.Updated != 1 || got.Value("TEL") != value || got.Value("EMAIL") != "second@example.test" || got.Value("FN") != "Second" || puts.Load() != 1 {
						t.Fatal("converged contact blocked an independent edit")
					}
				}
			}
			if mode == "phone" {
				// A new, deliberate edit can resolve the observed conflict.
				// Its receipt must allow an independent, newer revision.
				var updates atomic.Int32
				published := make(chan struct{}, 1)
				client.getAddrObjFn = func(context.Context, string) (*carddav.AddressObject, error) {
					return &remote, nil
				}
				client.putAddrObjFn = func(ctx context.Context, uri string, card vcard.Card) (*carddav.AddressObject, error) {
					condition := ctx.Value(davConditionKey{}).(*davWriteCondition)
					if condition.etag != "independent" || uri != path || card.Value("TEL") != "+15550188" {
						t.Error("unsafe conflict resolution")
					}
					updates.Add(1)
					published <- struct{}{}
					return &carddav.AddressObject{Path: uri, ETag: "corrected", Card: card}, nil
				}
				push.SetClientFactory(&mockCardDAVClientFactory{client: client})
				_, err = infos.Update(number.ID, id, vault, dto.UpdateContactInformationRequest{TypeID: phone.ID, Data: "+15550188", Kind: "cell"})
				check(err)
				select {
				case <-published:
					push.operationLocks.lock(id)()
				case <-time.After(5 * time.Second):
					t.Fatal("missing correction")
				}
				remote.Card.Get("TEL").Value = "+15550188"
				remote.ETag = "after-correction"
				result, err := pull.SyncSubscription(context.Background(), book.ID, vault)
				check(err)
				readback, err := cards.ExportContactToVCard(id, vault)
				check(err)
				t.Logf("correction PUTs=%d remote name=%s phone=%s updated=%d", updates.Load(), readback.Value("FN"), readback.Value("TEL"), result.Updated)
				if updates.Load() != 1 || result.Updated != 1 || result.Errors != 0 || readback.Value("FN") != "Remote" || readback.Value("TEL") != "+15550188" {
					t.Error("confirmed correction blocked an independent edit")
				}
			}
		})
	}
}

func TestDavDetailCommit(t *testing.T) {
	t.Run("birthday", func(t *testing.T) {
		pull, books, _, vault, user, _ := setupDavSyncTest(t)
		db := pull.db
		check := func(err error) { t.Helper(); checkDavPublication(t, err) }
		id := createPublishedBirthday(t, db, vault, user)
		book := createPushSubscription(t, books, vault, user, SyncWayPull)
		check(upsertContactSubscriptionState(db, id, book.ID, "/people/"+id+".vcf", "base"))
		var d models.ContactImportantDate
		check(db.First(&d, "contact_id=?", id).Error)
		dates := NewImportantDateService(db)
		fault := errors.New("birthday conflict marker interrupted")
		check(db.Callback().Update().After("gorm:update").Register("birthday:marker", func(tx *gorm.DB) {
			if tx.Statement.Table == "contact_subscription_states" {
				tx.AddError(fault)
			}
		}))
		err := dates.Delete(d.ID, id, vault)
		check(db.Callback().Update().Remove("birthday:marker"))
		if !errors.Is(err, fault) {
			t.Fatalf("delete error=%v", err)
		}
		for _, remaining := range []int64{1, 0} {
			if remaining == 0 {
				check(dates.Delete(d.ID, id, vault))
			}
			var state models.ContactSubscriptionState
			check(db.First(&state, "contact_id=?", id).Error)
			var datesCount, reminders, pending int64
			check(db.Model(&models.ContactImportantDate{}).Where("id=?", d.ID).Count(&datesCount).Error)
			check(db.Model(&models.ContactReminder{}).Where("important_date_id=?", d.ID).Count(&reminders).Error)
			check(db.Model(&models.ContactReminderScheduled{}).Where("triggered_at IS NULL").Count(&pending).Error)
			t.Logf("dates=%d reminders=%d pending=%d properties=%d", datesCount, reminders, pending, state.UnpublishedProperties)
			if datesCount != remaining || reminders != remaining || pending != remaining || (state.UnpublishedProperties == davBirthday) != (remaining == 0) || state.PushRequested || state.DistantEtag != "base" {
				t.Fatal("birthday deletion must commit with its pull conflict marker")
			}
		}
	})
	t.Run("upgrade", func(t *testing.T) {
		pull, books, _, vault, user, _ := setupDavSyncTest(t)
		db := pull.db
		book := createPushSubscription(t, books, vault, user, SyncWayBoth)
		id := createPublishedBirthday(t, db, vault, user)
		path := "/people/" + id + ".vcf"
		checkDavPublication(t, upsertContactSubscriptionState(db, id, book.ID, path, "accepted"))
		for _, column := range []string{"unpublished_properties", "anniversary_id", "rejected_local_at", "rejected_birthday_digest"} {
			checkDavPublication(t, db.Exec("ALTER TABLE contact_subscription_states DROP COLUMN "+column).Error)
		}
		for range 2 {
			checkDavPublication(t, database.AutoMigrate(db))
			var state models.ContactSubscriptionState
			checkDavPublication(t, db.First(&state, "contact_id = ?", id).Error)
			if state.AnniversaryID != nil || state.RejectedLocalAt != nil || state.RejectedBirthdayDigest != "" || state.UnpublishedProperties != 0 || state.AddressBookSubscriptionID != book.ID || state.DistantEtag != "accepted" || state.DistantURI != path || state.PushRequested {
				t.Fatal("upgrade lost an accepted revision or invented a pending edit")
			}
		}
	})
	for _, mode := range []string{"phone", "shared-address"} {
		t.Run(mode, func(t *testing.T) {
			pull, books, cards, vault, user, _ := setupDavSyncTest(t)
			db := pull.db
			check := func(err error) { t.Helper(); checkDavPublication(t, err) }
			id := createPublishedBirthday(t, db, vault, user)
			other := createPublishedBirthday(t, db, vault, user)
			infos := NewContactInformationService(db)
			addresses := NewAddressService(db)
			var phone models.ContactInformationType
			check(db.Where("type=?", "phone").First(&phone).Error)
			number, err := infos.Create(id, vault, dto.CreateContactInformationRequest{TypeID: phone.ID, Data: "+15550100"})
			check(err)
			address, err := addresses.Create(id, vault, dto.CreateAddressRequest{City: "Vienna"})
			check(err)
			check(db.Create(&models.ContactAddress{ContactID: other, AddressID: address.ID}).Error)
			book := createPushSubscription(t, books, vault, user, SyncWayBoth)
			check(books.UpdateSyncStatus(&models.AddressBookSubscription{ID: book.ID}, new("start"), time.Now()))
			push := NewDavPushService(db, books, cards)
			infos.SetDavPushService(push)
			addresses.SetDavPushService(push)
			var puts atomic.Int32
			received := make(chan vcard.Card, 4)
			push.SetClientFactory(&mockCardDAVClientFactory{client: &mockCardDAVClient{putAddrObjFn: func(_ context.Context, path string, card vcard.Card) (*carddav.AddressObject, error) {
				puts.Add(1)
				received <- card
				return &carddav.AddressObject{Path: path, ETag: "published", Card: card}, nil
			}}})
			var before []models.Contact
			check(db.Order("id").Find(&before).Error)
			fault := errors.New("mapping insert interrupted")
			injected := 0
			check(db.Callback().Create().After("gorm:create").Register("detail:publication", func(tx *gorm.DB) {
				if tx.Statement.Table == "contact_subscription_states" {
					injected++
					if mode == "phone" || injected == 2 {
						tx.AddError(fault)
					}
				}
			}))
			edit := func() error {
				if mode == "phone" {
					_, err := infos.Update(number.ID, id, vault, dto.UpdateContactInformationRequest{TypeID: phone.ID, Data: "+15550199"})
					return err
				}
				_, err := addresses.UpdateHistory(address.ID, address.ContactAddressID, id, vault, dto.UpdateAddressRequest{City: "Graz"})
				return err
			}
			err = edit()
			check(db.Callback().Create().Remove("detail:publication"))
			if !errors.Is(err, fault) {
				t.Errorf("edit error=%v injections=%d", err, injected)
			}
			var count int64
			check(db.Model(&models.ContactSubscriptionState{}).Count(&count).Error)
			if count != 0 || puts.Load() != 0 {
				t.Error("partial publication")
			}
			for _, c := range before {
				var got models.Contact
				check(db.First(&got, "id=?", c.ID).Error)
				card, err := cards.ExportContactToVCard(c.ID, vault)
				check(err)
				t.Logf("injections=%d mappings=%d PUTs=%d city=%s phone=%s", injected, count, puts.Load(), card.Addresses()[0].Locality, card.Value("TEL"))
				if !got.LastUpdatedAt.Equal(*c.LastUpdatedAt) || card.Addresses()[0].Locality != "Vienna" || c.ID == id && card.Value("TEL") != "+15550100" {
					t.Error("detail and conflict marker must roll back with the queue")
				}
			}
			check(edit())
			expected := map[string]bool{id: true}
			if mode == "shared-address" {
				expected[other] = true
			}
			for range len(expected) {
				select {
				case card := <-received:
					uid := card.Value("UID")
					if !expected[uid] || mode == "phone" && card.Value("TEL") != "+15550199" || mode == "shared-address" && card.Addresses()[0].Locality != "Graz" {
						t.Fatal("incorrect retry publication")
					}
					push.operationLocks.lock(uid)()
					var stored models.ContactSubscriptionState
					check(db.First(&stored, "contact_id=?", uid).Error)
					if stored.DistantEtag != "published" || stored.UnpublishedProperties != 0 || stored.PushRequested || stored.PushLeaseUntil != nil {
						t.Fatal("unsettled retry")
					}
					expected[uid] = false
				case <-time.After(5 * time.Second):
					t.Fatal("missing retry")
				}
			}
			if int(puts.Load()) != len(expected) {
				t.Fatal("replayed retry")
			}
			t.Logf("retry published %d unique cards", puts.Load())

		})
	}
}

func TestDavBirthdayConflictContinuity(t *testing.T) {
	for _, mode := range []string{"rename", "mixed", "empty-delta", "converged"} {
		t.Run(mode, func(t *testing.T) {
			pull, books, cards, vault, user, _ := setupDavSyncTest(t)
			db := pull.db
			id := createPublishedBirthday(t, db, vault, user)
			path := "/people/" + id + ".vcf"
			var writes atomic.Int32
			sent := make(chan struct{})
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != "PUT" || r.URL.Path != path || r.Header.Get("If-Match") != "\"base\"" {
					t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
				}
				if writes.Add(1) == 1 {
					close(sent)
				}
				w.WriteHeader(http.StatusPreconditionFailed)
			}))
			defer server.Close()
			book, err := books.Create(vault, user, dto.CreateDavSubscriptionRequest{URI: server.URL + "/", AddressBookPath: "/people/", Username: "calendar", Password: "synthetic", SyncWay: SyncWayBoth})
			checkDavPublication(t, err)
			checkDavPublication(t, upsertContactSubscriptionState(db, id, book.ID, path, "base"))
			checkDavPublication(t, books.UpdateSyncStatus(&models.AddressBookSubscription{ID: book.ID}, new("start"), time.Now()))
			remote := carddav.AddressObject{Path: path, ETag: "first", Card: makeVCard("Ash", "", id)}
			remote.Card.SetValue("BDAY", "19920409")
			push := NewDavPushService(db, books, cards)
			if mode == "mixed" {
				var d models.ContactImportantDate
				checkDavPublication(t, db.First(&d, "contact_id=?", id).Error)
				contacts := NewContactService(db)
				contacts.SetDavPushService(push)
				req := dto.UpdateContactRequest{FirstName: "Willow", ImportantDateChanges: &dto.ImportantDateChangesRequest{
					Update: []dto.UpdateImportantDateWithIDRequest{{ID: d.ID, ImportantDate: dto.UpdateImportantDateRequest{
						Label: d.Label, ContactImportantDateTypeID: d.ContactImportantDateTypeID, DatePrecision: "full", CalendarType: "gregorian", Year: d.Year, Month: d.Month, Day: new(10), RemindMe: new(true),
					}}},
				}}
				reservation, err := contacts.PrepareContactEdit(id, vault, user, dto.PrepareProfileSubmissionRequest{})
				checkDavPublication(t, err)
				req.SubmissionID = reservation.SubmissionID
				fault := errors.New("interrupted mixed publication request")
				checkDavPublication(t, db.Callback().Update().After("gorm:update").Register("mixed:publication", func(tx *gorm.DB) {
					if fields, ok := tx.Statement.Dest.(map[string]any); ok && tx.Statement.Table == "contact_subscription_states" && fields["push_requested"] == true {
						tx.AddError(fault)
					}
				}))
				_, err = contacts.UpdateContact(id, vault, user, req)
				checkDavPublication(t, db.Callback().Update().Remove("mixed:publication"))
				if !errors.Is(err, fault) || writes.Load() != 0 {
					t.Fatalf("interrupted mixed edit: %v PUT=%d", err, writes.Load())
				}
				assertPublishedBirthday(t, db, id, book.ID, path, "base")
				initial, err := cards.ExportContactToVCard(id, vault)
				checkDavPublication(t, err)
				if initial.Value("FN") != "River" {
					t.Fatal("interrupted edit committed the rename")
				}
				t.Log("interrupted profile request rolled back name, date and schedule, no PUT")
				_, err = contacts.UpdateContact(id, vault, user, req)
				checkDavPublication(t, err)
				select {
				case <-sent:
					push.operationLocks.lock(id)()
				case <-time.After(5 * time.Second):
					t.Fatal("missing mixed profile PUT")
				}
				// A lost response must not re-queue the same logical edit.
				_, err = contacts.UpdateContact(id, vault, user, req)
				checkDavPublication(t, err)
				saved, err := cards.ExportContactToVCard(id, vault)
				checkDavPublication(t, err)
				if saved.Value("FN") != "Willow" {
					t.Fatalf("saved name=%q", saved.Value("FN"))
				}
			} else {
				editPublishedBirthday(t, db, id, vault, 10)
				push.PushContactChange(id, vault)
			}
			empty := false
			client := &mockCardDAVClient{
				syncCollFn: func(context.Context, string, *carddav.SyncQuery) (*carddav.SyncResponse, error) {
					if empty {
						return &carddav.SyncResponse{SyncToken: "empty"}, nil
					}
					return &carddav.SyncResponse{SyncToken: remote.ETag, Updated: []carddav.AddressObject{remote}}, nil
				},
				multiGetFn: func(context.Context, string, *carddav.AddressBookMultiGet) ([]carddav.AddressObject, error) {
					return []carddav.AddressObject{remote}, nil
				},
			}
			syncDay := func(day int) {
				t.Helper()
				service := NewDavSyncService(db, books, cards)
				service.SetClientFactory(&mockCardDAVClientFactory{client: client})
				result, err := service.SyncSubscription(t.Context(), book.ID, vault)
				checkDavPublication(t, err)
				var d models.ContactImportantDate
				var r models.ContactReminder
				var pending []models.ContactReminderScheduled
				checkDavPublication(t, db.First(&d, "contact_id=?", id).Error)
				checkDavPublication(t, db.First(&r, "important_date_id=?", d.ID).Error)
				checkDavPublication(t, db.Find(&pending, "contact_reminder_id=? AND triggered_at IS NULL", r.ID).Error)
				t.Logf("remote=%s empty=%t updates=%d PUT=%d day=%d reminder=%d pending=%d", remote.ETag, empty, result.Updated, writes.Load(), *d.Day, *r.Day, len(pending))
				if result.Errors != 0 || writes.Load() != 1 || *d.Day != day || *r.Day != day || len(pending) != 1 || !strings.HasSuffix(ptrToStr(pending[0].StartDate), time.Date(1992, 4, day, 0, 0, 0, 0, time.UTC).Format("-01-02")) {
					t.Fatalf("want birthday and reminder on %d", day)
				}
			}
			syncDay(10)
			want := 10
			if mode == "empty-delta" {
				editPublishedBirthday(t, db, id, vault, 13)
				empty = true
				syncDay(13)
				empty = false
				remote.Card.SetValue("BDAY", "19920412")
				want = 13
			} else if mode == "converged" {
				remote.Card.SetValue("BDAY", "19920410")
			}
			remote.ETag = "second"
			remote.Card.SetName(&vcard.Name{GivenName: "Birch"})
			remote.Card.SetValue("FN", "Birch")
			syncDay(want)
			syncDay(want)
			remote.ETag = "independent"
			remote.Card.SetValue("BDAY", "19920411")
			syncDay(11)
		})
	}
}
