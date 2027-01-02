package services

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf16"

	"github.com/emersion/go-vcard"
	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
	"github.com/naiba/bonds/internal/testutil"
	"gorm.io/gorm"
)

// A conflict can clear without a new edit. Neither the scheduler nor
// "sync now" may turn a previously rejected version into a publication.
func TestDavBirthdayProtocolRejection(t *testing.T) {
	for _, existing := range []bool{false, true} {
		for _, reason := range []string{"no-uid-conflict", "supported-address-data", "valid-address-object-resource",
			"valid-address-data", "max-resource-size", "conflict_status", "byte_order_mark", "conflict_without_condition", "settlement_rollback",
			"utf16le", "utf16be", "conflict_utf16le", "conflict_utf16be", "rejection_outage", "precondition_outage", "receipt_utf16be_outage", "receipt_rejection_outage", "receipt_precondition_outage", "receipt_rollback", "permission", "outage", "rate_limit", "precondition"} {
			t.Run(fmt.Sprintf("existing_%t/%s", existing, reason), func(t *testing.T) {
				pull, books, cards, vault, user, _ := setupDavSyncTest(t)
				db := pull.db
				id := createPublishedBirthday(t, db, vault, user)
				var d models.ContactImportantDate
				var reminder models.ContactReminder
				checkDavPublication(t, db.First(&d).Error)
				checkDavPublication(t, db.First(&reminder).Error)
				path := "/people/" + id + ".vcf"
				outage := strings.HasSuffix(reason, "_outage")
				var blocked atomic.Bool
				var failures atomic.Int32
				var rollback atomic.Bool
				failOnce := func(tx *gorm.DB) {
					if tx.Statement.Table == "contact_subscription_states" && (blocked.Load() || rollback.Swap(false)) {
						failures.Add(1)
						tx.AddError(errors.New("interrupted rejection settlement"))
					}
				}
				if reason == "settlement_rollback" || outage {
					checkDavPublication(t, db.Callback().Delete().After("gorm:delete").Register("test:rollback_rejection", failOnce))
					checkDavPublication(t, db.Callback().Update().After("gorm:update").Register("test:rollback_rejection", failOnce))
				}
				interruptedReceipt := outage && strings.HasPrefix(reason, "receipt_")
				var attempts atomic.Int32
				if reason == "receipt_rollback" || interruptedReceipt {
					checkDavPublication(t, db.Callback().Create().After("gorm:create").Register("test:rollback_receipt", func(tx *gorm.DB) {
						if tx.Statement.Table == "dav_put_rejections" && (!interruptedReceipt || attempts.Add(1) == 1) {
							if !interruptedReceipt {
								failures.Add(1)
							}
							tx.AddError(errors.New("interrupted rejection receipt"))
						}
					}))
				}
				var mu sync.Mutex
				var days []string
				var remote string
				attempted := make(chan string, 16)
				persistent := reason == "permission" || reason == "outage" || reason == "conflict_without_condition"
				transient := persistent || reason == "rate_limit"
				lookups := 0
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					mu.Lock()
					defer mu.Unlock()
					if (reason == "outage" || outage) && r.Method == "GET" && r.URL.Path == path {
						lookups++
						if remote == "" {
							w.WriteHeader(404)
						} else {
							w.Header().Set("Content-Type", "text/vcard")
							w.Header().Set("ETag", `"`+remote+`"`)
							fmt.Fprintf(w, "BEGIN:VCARD\r\nVERSION:4.0\r\nUID:%s\r\nFN:Iris\r\nBDAY:%s\r\nEND:VCARD\r\n", id, remote)
						}
						return
					}
					if (reason == "outage" || outage) && !existing && r.Method == "REPORT" && r.URL.Path == "/people/" {
						w.Header().Set("Content-Type", "application/xml")
						w.WriteHeader(207)
						fmt.Fprint(w, `<d:multistatus xmlns:d="DAV:"/>`)
						return
					}
					if r.Method != "PUT" || r.URL.Path != path {
						t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
						w.WriteHeader(400)
						return
					}
					card, err := vcard.NewDecoder(r.Body).Decode()
					if err != nil || card.Value("UID") != id {
						t.Error("wrong contact")
						w.WriteHeader(400)
						return
					}
					match, create := "", "*"
					if remote != "" {
						match, create = `"`+remote+`"`, ""
					}
					if r.Header.Get("If-Match") != match || r.Header.Get("If-None-Match") != create {
						t.Error("wrong conditional write")
					}
					day := strings.ReplaceAll(card.Value("BDAY"), "-", "")
					days = append(days, day)
					attempted <- day
					if day == "19920411" && (len(days) == 1 || days[len(days)-2] != day || persistent) {
						blocked.Store(outage)
						if strings.Contains(reason, "utf16") {
							status := http.StatusForbidden
							if strings.HasPrefix(reason, "conflict_") {
								status = http.StatusConflict
							}
							w.Header().Set("Content-Type", "application/xml; charset=utf-16")
							w.WriteHeader(status)
							_, err := w.Write(encodedDavRejection(strings.HasSuffix(reason, "le"), "UTF-16"))
							if err != nil {
								t.Error(err)
							}
							return
						}
						switch reason {
						case "outage":
							w.WriteHeader(503)
						case "conflict_without_condition":
							w.WriteHeader(409)
						case "permission":
							w.WriteHeader(403)
						case "precondition", "precondition_outage", "receipt_precondition_outage":
							w.WriteHeader(412)
						case "rate_limit":
							w.WriteHeader(429)
						default:
							name := reason
							if outage || reason == "receipt_rollback" {
								name = "no-uid-conflict"
							}
							if reason == "settlement_rollback" {
								rollback.Store(true)
								name = "no-uid-conflict"
							}
							w.Header().Set("Content-Type", "application/xml; charset=utf-8")
							status := http.StatusForbidden
							if reason == "conflict_status" {
								status, name = http.StatusConflict, "no-uid-conflict"
							}
							w.WriteHeader(status)
							if reason == "byte_order_mark" {
								name = "no-uid-conflict"
								fmt.Fprint(w, "\uFEFF")
							}
							condition := "<card:" + name + "/>"
							if name == "no-uid-conflict" {
								condition = "<card:no-uid-conflict><href>/people/independent.vcf</href></card:no-uid-conflict>"
							}
							fmt.Fprintf(w, `<error xmlns="DAV:" xmlns:card="urn:ietf:params:xml:ns:carddav">%s</error>`, condition)
						}
						return
					}
					remote = day
					w.Header().Set("ETag", `"`+day+`"`)
					if create != "" {
						w.WriteHeader(201)
					} else {
						w.WriteHeader(204)
					}
				}))
				defer server.Close()
				sub, err := books.Create(vault, user, dto.CreateDavSubscriptionRequest{URI: server.URL + "/", AddressBookPath: "/people/", Username: "calendar", Password: "synthetic", SyncWay: SyncWayPush})
				checkDavPublication(t, err)
				push := NewDavPushService(db, books, cards)
				dates := NewImportantDateService(db)
				dates.SetDavPushService(push)
				edit := func(day int) {
					t.Helper()
					_, err := dates.Update(d.ID, id, vault, dto.UpdateImportantDateRequest{
						Label: d.Label, ContactImportantDateTypeID: d.ContactImportantDateTypeID, DatePrecision: "full",
						CalendarType: "gregorian", Year: d.Year, Month: d.Month, Day: &day, RemindMe: new(true),
					})
					checkDavPublication(t, err)
					deadline := time.After(5 * time.Second)
					for {
						select {
						case got := <-attempted:
							if got == fmt.Sprintf("199204%02d", day) {
								push.operationLocks.lock(id)()
								return
							}
						case <-deadline:
							t.Fatalf("no PUT for day %d", day)
						}
					}
				}
				offset := 0
				if existing {
					edit(10)
					offset++
				}
				edit(11)
				if reason == "receipt_rollback" && failures.Load() != 1 {
					t.Fatal("expected a single failed receipt followed by direct settlement")
				}
				if outage {
					blocked.Store(false)
					if interruptedReceipt && attempts.Load() != 2 {
						t.Errorf("refusal registration attempts: %d, want two", attempts.Load())
					}
					var staged models.ContactSubscriptionState
					checkDavPublication(t, db.Where("contact_id=?", id).Take(&staged).Error)
					if failures.Load() < 2 || staged.PushLeaseUntil == nil || staged.CardDigest == "" {
						t.Fatal("mapping did not roll back twice")
					}
					checkDavPublication(t, db.Model(&staged).UpdateColumn("push_lease_until", time.Now().UTC().Add(-time.Second)).Error)
					t.Logf("lost %d mapping commits after rejection, expiring the lease", failures.Load())
				}
				var counts []int
				for range 6 {
					checkDavPublication(t, NewDavSyncService(db, books, cards).SyncAllDue(context.Background()))
					mu.Lock()
					counts = append(counts, len(days)-offset)
					mu.Unlock()
				}
				_, err = NewDavSyncService(db, books, cards).SyncSubscription(context.Background(), sub.ID, vault)
				checkDavPublication(t, err)
				var logged int64
				checkDavPublication(t, db.Model(&models.DavSyncLog{}).Where("action=?", "error").Count(&logged).Error)
				mu.Lock()
				count := len(days)
				t.Logf("six scheduled scans %v, after manual sync %v remote=%q errors=%d", counts, days, remote, logged)
				prior := ""
				if existing {
					prior = "19920410"
				}
				if !transient && (count-offset != 1 || remote != prior || logged != 1 || rollback.Load()) {
					t.Error("definitive rejection replayed or lost")
				}
				if persistent && (counts[5] != 4 || count-offset != 5 || logged != 5 || remote == "19920411") {
					t.Error("manual takeover or automatic limit failed")
				}
				if reason == "outage" && lookups != 4 {
					t.Errorf("expected verification before each retry, got %d", lookups)
				}
				if reason == "rate_limit" && (count-offset != 2 || remote != "19920411" || logged != 1) {
					t.Error("throttled request not recovered exactly once")
				}
				mu.Unlock()
				if !transient {
					var unconsumed int64
					checkDavPublication(t, db.Model(&models.DavPutRejection{}).Count(&unconsumed).Error)
					if unconsumed != 0 {
						t.Error("unconsumed refusal")
					}
					var states []models.ContactSubscriptionState
					checkDavPublication(t, db.Where("contact_id=?", id).Find(&states).Error)
					if len(states) != offset || existing && (states[0].DistantEtag != "19920410" || states[0].ScheduledAttempts != 0 || states[0].PushRequested || states[0].CardDigest != "" || states[0].PushLeaseUntil != nil) {
						t.Errorf("wrong mapping after rejection: %+v", states)
					}
					checkDavPublication(t, db.First(&d, d.ID).Error)
					checkDavPublication(t, db.First(&reminder, reminder.ID).Error)
					var pending int64
					checkDavPublication(t, db.Model(&models.ContactReminderScheduled{}).Where("contact_reminder_id=? AND triggered_at IS NULL", reminder.ID).Count(&pending).Error)
					if *d.Day != 11 || *reminder.Day != 11 || pending != 1 {
						t.Error("rejection changed local calendar")
					}
				}
				edit(12)
				checkDavPublication(t, NewDavSyncService(db, books, cards).SyncAllDue(context.Background()))
				mu.Lock()
				defer mu.Unlock()
				if len(days) != count+1 || remote != "19920412" {
					t.Errorf("later birthday lost or repeated %v", days)
				}
				assertMappedBirthday(t, pull, id, sub.ID, path, reminder.ID, 12, 1)
			})
		}
	}
}

func encodedDavRejection(little bool, declaration string) []byte {
	var order binary.AppendByteOrder = binary.BigEndian
	if little {
		order = binary.LittleEndian
	}
	document := fmt.Sprintf(`<?xml version="1.0" encoding="%s"?><error xmlns="DAV:" xmlns:c="urn:ietf:params:xml:ns:carddav"><c:no-uid-conflict><href>/people/independent.vcf</href></c:no-uid-conflict><responsedescription>冲突 🌱</responsedescription></error>`, declaration)
	data := order.AppendUint16(nil, 0xfeff)
	for _, unit := range utf16.Encode([]rune(document)) {
		data = order.AppendUint16(data, unit)
	}
	return data
}

// Stop after persisting a rejection. A different process can observe
// two more edits with identical final bytes, even at the same lease
// deadline. Neither the old response nor its delayed settlement owns it.
func TestDavRejectionAttemptIdentity(t *testing.T) {
	worker, books, cards, vault, user, _ := setupDavSyncTest(t)
	db := worker.db
	id := createPublishedBirthday(t, db, vault, user)
	book := createPushSubscription(t, books, vault, user, SyncWayPush)
	var sub models.AddressBookSubscription
	var date models.ContactImportantDate
	checkDavPublication(t, db.First(&sub, "id=?", book.ID).Error)
	checkDavPublication(t, db.First(&date).Error)
	dates := NewImportantDateService(db)
	dates.SetDavPushService(NewDavPushService(db, books, cards))
	interrupt := testutil.InterruptDavPublisher(t, db)
	save := func(day int) {
		stop := interrupt()
		_, err := dates.Update(date.ID, id, vault, dto.UpdateImportantDateRequest{Label: date.Label, ContactImportantDateTypeID: date.ContactImportantDateTypeID, CalendarType: "gregorian", DatePrecision: "full", Year: date.Year, Month: date.Month, Day: &day, RemindMe: new(true)})
		checkDavPublication(t, err)
		stop()
	}
	count := func(want int64) {
		t.Helper()
		var n int64
		checkDavPublication(t, db.Model(&models.DavPutRejection{}).Count(&n).Error)
		if n != want {
			t.Fatalf("pending refusals %d, want %d", n, want)
		}
	}
	deadline := time.Now().UTC().Add(time.Minute)
	var contact models.Contact
	stage := func() models.ContactSubscriptionState {
		var queued models.ContactSubscriptionState
		checkDavPublication(t, db.First(&queued, "contact_id=?", id).Error)
		checkDavPublication(t, preloadContactVCardRelations(db).Take(&contact, "id=?", id).Error)
		digest := davCardDigest(BuildContactVCard(&contact))
		held, create, err := claimDavPush(db, &sub, &contact, nil, deadline, queued.ID, true)
		checkDavPublication(t, err)
		if !create || held.ID != queued.ID {
			t.Fatal("queued edit lost on takeover")
		}
		path, err := davPushPath(db, &sub, held, id)
		checkDavPublication(t, err)
		checkDavPublication(t, withPushOwner(db, &sub, id, func(tx *gorm.DB, _ *models.Contact) error {
			return stageDavWrite(tx, &sub, &held, &davWriteCondition{path: path}, digest)
		}))
		return held
	}
	save(11)
	old := stage()
	// Lose the registration acknowledgement. Re-entering it must
	// identify the existing receipt without another INSERT.
	var inserts atomic.Int32
	checkDavPublication(t, db.Callback().Create().After("gorm:create").Register("test:count_refusal", func(tx *gorm.DB) {
		if tx.Statement.Table == "dav_put_rejections" {
			inserts.Add(1)
		}
	}))
	for range 2 {
		checkDavPublication(t, recordDavRejection(db.Session(&gorm.Session{NewDB: true}), old))
	}
	if inserts.Load() != 1 {
		t.Fatal("repeated refusal insert after lost acknowledgement")
	}
	count(1)
	// Simulate exit with no local settlement. The next claim must
	// consume only this receipt and preserve both later edits.
	save(12)
	save(11)
	current := stage()
	count(0)
	if current.CardDigest == "" || current.CardDigest != old.CardDigest || current.PushAttemptID == "" || current.PushAttemptID == old.PushAttemptID {
		t.Fatal("expected distinct attempts for identical contents")
	}
	checkDavPublication(t, recordDavRejection(db, old))
	_, _, err := finishDavPush(db, old, davPushRejected, &contact, old.CardDigest, nil)
	checkDavPublication(t, err)
	count(0)
	var row models.ContactSubscriptionState
	checkDavPublication(t, db.First(&row, current.ID).Error)
	if !sameDavAttempt(row, current) || row.PushLeaseUntil == nil || !row.PushLeaseUntil.Equal(*current.PushLeaseUntil) || row.ScheduledAttempts != 1 || row.PushRequested {
		t.Fatal("stale refusal changed active attempt or budget")
	}
	// A stale receipt with the same mapping ID is not confirmation.
	checkDavPublication(t, db.Create(&models.DavPutRejection{StateID: current.ID, AttemptID: old.PushAttemptID}).Error)
	checkDavPublication(t, recordDavRejection(db, current))
	count(1)
	var saved models.DavPutRejection
	checkDavPublication(t, db.First(&saved, "state_id = ?", current.ID).Error)
	if saved.AttemptID != current.PushAttemptID {
		t.Fatal("ignored conflict with an earlier attempt")
	}
	// The direct settlement commits but the caller loses its return.
	for range 2 {
		_, _, err = finishDavPush(db, current, davPushRejected, &contact, current.CardDigest, nil)
		checkDavPublication(t, err)
		count(0)
	}
	checkDavPublication(t, NewDavSyncService(db, books, cards).SyncAllDue(context.Background()))
	var remaining int64
	checkDavPublication(t, db.Model(&models.ContactSubscriptionState{}).Where("contact_id=?", id).Count(&remaining).Error)
	if remaining != 0 {
		t.Fatal("settled rejected create survived takeover")
	}
	save(12)
	current = stage()
	checkDavPublication(t, recordDavRejection(db, current))
	count(1)
	checkDavPublication(t, books.Delete(book.ID, vault))
	count(0)
	checkDavPublication(t, recordDavRejection(db, current))
	count(0)
}

func TestDavPeerMappingReservations(t *testing.T) {
	for _, kind := range []string{"requested", "create", "leased", "attempt", "withdrawal", "path", "identity"} {
		t.Run(kind, func(t *testing.T) {
			push, books, _, contacts, vault, user, _ := setupDavPushTest(t)
			sub := createPushSubscription(t, books, vault, user, SyncWayPush)
			db := push.db
			var book models.AddressBookSubscription
			checkDavPublication(t, db.First(&book, "id=?", sub.ID).Error)
			created, err := contacts.CreateContact(vault, user, dto.CreateContactRequest{FirstName: "Ash"})
			checkDavPublication(t, err)
			var owner models.Contact
			checkDavPublication(t, db.First(&owner, "id=?", created.ID).Error)
			href := davCreatePath(&book, owner.ID)
			state := models.ContactSubscriptionState{ContactID: owner.ID, AddressBookSubscriptionID: book.ID, DistantURI: href, CardDigest: "unsettled", DistantEtag: "previous"}
			switch kind {
			case "requested":
				state.PushRequested = true
			case "create":
				state.PendingCreate = true
			case "leased":
				state.PushLeaseUntil = new(time.Now().Add(time.Minute))
			case "attempt":
				state.PushAttemptID = "in-flight"
			case "withdrawal":
				state.RetiringUID = &owner.ID
			case "path":
				state.DistantURI = davCreatePath(&book, "other")
			case "identity":
				state.AssignedUID = new("other")
			}
			checkDavPublication(t, db.Create(&state).Error)
			var before models.ContactSubscriptionState
			checkDavPublication(t, db.First(&before, state.ID).Error)
			card := BuildContactVCard(&owner)
			card.SetValue("FN", "Willow")
			err = CalendarWriteTransaction(db, func(tx *gorm.DB) error {
				var publication DavPublication
				if err := publication.LockBooks(tx, push, vault); err != nil {
					return err
				}
				return publication.QueueFromPeer(tx, &owner, davPublicationSource("contacts", owner.ID), card)
			})
			checkDavPublication(t, err)
			var current models.ContactSubscriptionState
			checkDavPublication(t, db.First(&current, state.ID).Error)
			if !reflect.DeepEqual(before, current) {
				t.Fatal("incoming revision displaced a reserved or unrelated mapping")
			}
		})
	}
}
