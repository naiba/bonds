package services

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-vcard"
	"github.com/emersion/go-webdav/carddav"
	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
)

// A previous conflict forces GET. Without one, an outage can let a pull
// import the new occupant before the next conditional DELETE. Neither
// outcome should make the old publication a permanent owner of the href.
func TestDavWithdrawalAfterPathReuse(t *testing.T) {
	t.Run("unlinked", testDavUnlinkedName)

	for _, way := range []uint8{SyncWayPush, SyncWayBoth} {
		for _, scenario := range []string{"return", "preferred", "rate_limit", "delete", "away", "outage", "preferred_outage", "lookup_failure", "later_return", "tagless", "incomplete_tag", "takeover"} {
			t.Run(fmt.Sprintf("%d/%s", way, scenario), func(t *testing.T) {
				pull, books, cards, src, user, account := setupDavSyncTest(t)
				db := pull.db
				id := createPublishedBirthday(t, db, src, user)
				dest, err := NewVaultService(db).CreateVault(account, user, dto.CreateVaultRequest{Name: "Destination"}, "en")
				checkDavPublication(t, err)
				book := createPushSubscription(t, books, src, user, way)
				_, err = books.Update(book.ID, src, dto.UpdateDavSubscriptionRequest{AddressBookPath: "/people/"})
				checkDavPublication(t, err)
				var reminder models.ContactReminder
				checkDavPublication(t, db.First(&reminder).Error)
				old := "/people/assigned.vcf"
				next := "/people/" + id + ".vcf"
				tagless := scenario == "tagless" || scenario == "incomplete_tag"
				laterReturn := scenario == "later_return" || tagless
				lookupFailure := scenario == "lookup_failure"
				outage := scenario == "outage" || scenario == "preferred_outage" || lookupFailure
				preferred := scenario == "preferred" || scenario == "rate_limit" || scenario == "preferred_outage" || lookupFailure || laterReturn
				if preferred {
					old = next
				}
				state := models.ContactSubscriptionState{
					ContactID: id, AddressBookSubscriptionID: book.ID, DistantURI: old,
					DistantEtag: "confirmed", RejectedEtag: "previous-conflict",
				}
				if outage {
					state.RejectedEtag = ""
				}
				if tagless {
					card, err := cards.ExportContactToVCard(id, src)
					checkDavPublication(t, err)
					state.DistantEtag, state.RejectedEtag, state.CardDigest = "", "", davCardDigest(card)
				}
				checkDavPublication(t, db.Create(&state).Error)
				other := carddav.AddressObject{Path: old, ETag: "replacement", Card: makeVCard("Other", "", "different-uid")}
				other.Card.SetValue("BDAY", "1998-07-19")
				var published *carddav.AddressObject
				var gets, deletes, puts, searches int
				var failedRequests int
				returningAgain := false
				wantBirthday := "1992-04-11"
				client := &mockCardDAVClient{}
				factory := &mockCardDAVClientFactory{client: client}
				client.getAddrObjFn = func(ctx context.Context, path string) (*carddav.AddressObject, error) {
					gets++
					if lookupFailure && gets == 1 {
						failedRequests++
						ctx.Value(davConditionKey{}).(*davWriteCondition).status = http.StatusServiceUnavailable
						return nil, errors.New("replacement not readable yet")
					}
					if path != old {
						t.Errorf("unexpected lookup %s", path)
						return nil, errors.New("unexpected lookup")
					}
					if scenario == "takeover" && gets == 1 {
						// A delayed response cannot complete another worker's lease.
						checkDavPublication(t, db.Model(&state).UpdateColumn("push_lease_until", time.Now().UTC().Add(time.Minute)).Error)
					}
					if scenario == "return" {
						if gets >= 2 && gets <= 4 {
							failedRequests++
						}
						uncertain := other
						switch gets {
						case 2:
							uncertain.ETag = state.DistantEtag
							return &uncertain, nil
						case 3:
							uncertain.Path = "/people/different.vcf"
							return &uncertain, nil
						case 4:
							uncertain.Card = makeVCard("Other", "", "")
							return &uncertain, nil
						}
					}
					if gets == 1 && (scenario == "incomplete_tag" || scenario == "return" || scenario == "outage" || preferred && !outage && !laterReturn) {
						failedRequests++
						weak := other
						weak.ETag = ""
						return &weak, nil
					}
					return &other, nil
				}
				client.removeAllFn = func(ctx context.Context, path string) error {
					deletes++
					c := ctx.Value(davConditionKey{}).(*davWriteCondition)
					if returningAgain {
						if published == nil || path != published.Path || c.etag != "latest" {
							t.Fatalf("wrong second withdrawal %q", path)
						}
						published = nil
						return nil
					}
					if !outage || path != old || c.etag != "confirmed" {
						t.Errorf("unsafe DELETE %s with tag %q", path, c.etag)
					}
					c.status = http.StatusServiceUnavailable
					if deletes > 2 {
						c.status = http.StatusPreconditionFailed
					}
					failedRequests++
					return errors.New("withdrawal rejected")
				}
				client.putAddrObjFn = func(ctx context.Context, path string, card vcard.Card) (*carddav.AddressObject, error) {
					puts++
					if path == old {
						c := ctx.Value(davConditionKey{}).(*davWriteCondition)
						c.sent, c.status = true, http.StatusPreconditionFailed
						return nil, errors.New("path still occupied by a different UID")
					}
					if preferred && (puts == 1 || returningAgain) && strings.HasPrefix(path, "/people/") && strings.HasSuffix(path, ".vcf") {
						next = path
					}
					if path != next || card.Value("UID") != id || card.Value("BDAY") != wantBirthday || ctx.Value(davConditionKey{}).(*davWriteCondition).etag != "" {
						t.Errorf("unexpected PUT %s birthday %s", path, card.Value("BDAY"))
						return nil, errors.New("unexpected PUT")
					}
					if scenario == "rate_limit" && puts == 1 {
						c := ctx.Value(davConditionKey{}).(*davWriteCondition)
						c.sent, c.status = true, http.StatusTooManyRequests
						failedRequests++
						return nil, errors.New("retry later")
					}
					published = &carddav.AddressObject{Path: path, ETag: "latest", Card: card}
					return published, nil
				}
				client.queryFn = func(_ context.Context, _ string, query *carddav.AddressBookQuery) ([]carddav.AddressObject, error) {
					if tagless && len(query.PropFilters) == 1 && query.PropFilters[0].Name == vcard.FieldUID &&
						len(query.PropFilters[0].TextMatches) == 1 && query.PropFilters[0].TextMatches[0].Text == id {
						// The tagless PUT could have landed at a different href.
						searches++
						return nil, nil
					}
					if way == SyncWayPush {
						t.Fatal("push-only imported a card")
					}
					objects := []carddav.AddressObject{other}
					if published != nil {
						objects = append(objects, *published)
					}
					return objects, nil
				}
				push := NewDavPushService(db, books, cards)
				push.SetClientFactory(factory)
				if scenario == "delete" {
					contacts := NewContactService(db)
					contacts.SetDavPushService(push)
					checkDavPublication(t, contacts.DeleteContact(id, src))
					push.operationLocks.lock(id)()
				} else {
					mover := NewContactMoveService(db)
					mover.SetDavPushService(push)
					_, err = mover.Move(id, src, dest.ID, user)
					checkDavPublication(t, err)
					if laterReturn {
						// The old mapping must be gone before the move back.
						var count int64
						checkDavPublication(t, db.Model(&models.ContactSubscriptionState{}).Where("contact_id = ?", id).Count(&count).Error)
						if count != 0 || puts != 0 || tagless && searches != 1 {
							t.Fatal("withdrawal kept a departed owner")
						}
					}
					if scenario != "away" {
						editPublishedBirthday(t, db, id, dest.ID, 11)
						_, err = mover.Move(id, dest.ID, src, user)
						checkDavPublication(t, err)
					}
				}
				assertPending := func() {
					t.Helper()
					var row models.ContactSubscriptionState
					checkDavPublication(t, db.First(&row, state.ID).Error)
					if ptrToStr(row.RetiringUID) != id || row.DistantEtag != "confirmed" || puts != 0 {
						t.Fatalf("premature completion: %+v, PUTs=%d", row, puts)
					}
				}
				if scenario == "takeover" {
					assertPending()
					checkDavPublication(t, db.Model(&state).UpdateColumn("push_lease_until", time.Now().UTC().Add(-time.Minute)).Error)
				}
				if scenario == "return" || outage || preferred && !laterReturn {
					assertPending()
				}
				syncBook := func() {
					t.Helper()
					before := failedRequests
					worker := NewDavSyncService(db, books, cards)
					worker.SetClientFactory(factory)
					res, err := worker.SyncSubscription(context.Background(), book.ID, src)
					checkDavPublication(t, err)
					if res.Errors != failedRequests-before || res.Updated+res.Deleted != 0 {
						t.Fatalf("sync result %+v, failed requests %d", res, failedRequests-before)
					}
				}
				if scenario == "return" {
					// Same tag, a different href, and missing UID are not proof.
					for range 3 {
						syncBook()
						assertPending()
					}
				}
				if outage {
					syncBook()
					assertPending()
					if way == SyncWayBoth && scenario == "outage" {
						syncBook()
						assertPending()
					}
				}
				syncBook()
				if lookupFailure {
					if puts != 0 || gets != 1 {
						t.Fatalf("wrote without confirming occupant: GETs=%d PUTs=%d", gets, puts)
					}
					syncBook()
				}
				wantPuts := 1
				if scenario == "rate_limit" {
					if puts != 1 || published != nil {
						t.Fatal("rate-limited publication retried immediately")
					}
					wantPuts++
				}
				if scenario == "preferred_outage" || lookupFailure {
					wantDeletes := 3 // Two transient failures, then If-Match rejected.
					if way == SyncWayBoth {
						wantDeletes = 2 // The pull identified a new local owner.
					}
					wantGets := 1
					if lookupFailure {
						wantGets++
					}
					if gets != wantGets || deletes != wantDeletes {
						t.Fatalf("unexpected recovery GETs=%d DELETEs=%d", gets, deletes)
					}
				}
				reads, removals := gets, deletes
				syncBook()
				syncBook()
				if gets != reads || deletes != removals || other.Card.Value("BDAY") != "1998-07-19" {
					t.Fatalf("continued withdrawal after replacement: GETs=%d DELETEs=%d", gets, deletes)
				}
				residents := 1
				if way == SyncWayBoth {
					residents++
				}
				if scenario != "away" && scenario != "delete" {
					if puts != wantPuts || published == nil {
						t.Fatalf("latest birthday PUTs=%d published=%t", puts, published != nil)
					}
					assertMappedBirthday(t, pull, id, book.ID, next, reminder.ID, 11, residents)
					if scenario == "later_return" {
						// Moving away again removes source-scoped logs. The preferred
						// name still belongs to the independent card on return.
						returningAgain = true
						wantBirthday = "1992-04-12"
						mover := NewContactMoveService(db)
						mover.SetDavPushService(push)
						_, err = mover.Move(id, src, dest.ID, user)
						checkDavPublication(t, err)
						if published != nil {
							t.Fatal("second withdrawal pending")
						}
						editPublishedBirthday(t, db, id, dest.ID, 12)
						_, err = mover.Move(id, dest.ID, src, user)
						checkDavPublication(t, err)
						syncBook()
						syncBook()
						if published == nil || published.Card.Value("BDAY") != wantBirthday || puts != 2 || other.Card.Value("BDAY") != "1998-07-19" {
							t.Fatalf("second return lost or repeated birthday: PUTs=%d published=%t", puts, published != nil)
						}
						assertMappedBirthday(t, pull, id, book.ID, published.Path, reminder.ID, 12, residents)
					}
					return
				}
				var remaining int64
				checkDavPublication(t, db.Model(&models.ContactSubscriptionState{}).Where("contact_id = ?", id).Count(&remaining).Error)
				var pending []models.ContactReminderScheduled
				checkDavPublication(t, db.Where("triggered_at IS NULL").Find(&pending).Error)
				if puts != 0 || remaining != 0 || scenario == "delete" && len(pending) != 0 ||
					scenario == "away" && (len(pending) != 1 || pending[0].ContactReminderID != reminder.ID || !strings.HasSuffix(ptrToStr(pending[0].StartDate), "-04-09")) {
					t.Fatalf("PUTs=%d stale mappings=%d pending=%+v", puts, remaining, pending)
				}
			})
		}
	}
}

// Historical conflicts only trigger a fresh read. The name may be free
// again, or the owner may have independently updated the same UID.
func testDavUnlinkedName(t *testing.T) {
	for _, vacant := range []bool{false, true} {
		t.Run(fmt.Sprintf("vacant=%t", vacant), func(t *testing.T) {
			pull, books, cards, vault, user, _ := setupDavSyncTest(t)
			id := createPublishedBirthday(t, pull.db, vault, user)
			book := createPushSubscription(t, books, vault, user, SyncWayPush)
			_, err := books.Update(book.ID, vault, dto.UpdateDavSubscriptionRequest{AddressBookPath: "/people/"})
			checkDavPublication(t, err)
			path := "/people/" + id + ".vcf"
			checkDavPublication(t, pull.db.Create(&models.DavSyncLog{
				AddressBookSubscriptionID: book.ID, ContactID: &id, Action: "unlinked",
				DistantURI: path, DistantEtag: "withdrawn",
			}).Error)
			var gets, puts int
			client := &mockCardDAVClient{}
			client.getAddrObjFn = func(ctx context.Context, target string) (*carddav.AddressObject, error) {
				gets++
				if target != path {
					t.Fatalf("queried %q", target)
				}
				if vacant {
					ctx.Value(davConditionKey{}).(*davWriteCondition).status = http.StatusNotFound
					return nil, errors.New("gone")
				}
				other := makeVCard("Independent", "", id)
				other.SetValue("BDAY", "1998-07-19")
				return &carddav.AddressObject{Card: other, Path: path, ETag: "independent"}, nil
			}
			client.putAddrObjFn = func(ctx context.Context, target string, card vcard.Card) (*carddav.AddressObject, error) {
				puts++
				if !vacant || path != target || card.Value("UID") != id || card.Value("BDAY") != "1992-04-09" || ctx.Value(davConditionKey{}).(*davWriteCondition).etag != "" {
					t.Fatalf("unexpected create %q", target)
				}
				return &carddav.AddressObject{Card: card, Path: path, ETag: "new"}, nil
			}
			factory := &mockCardDAVClientFactory{client: client}
			push := NewDavPushService(pull.db, books, cards)
			push.SetClientFactory(factory)
			push.PushContactChange(id, vault)
			for range 2 {
				worker := NewDavSyncService(pull.db, books, cards)
				worker.SetClientFactory(factory)
				_, err := worker.SyncSubscription(context.Background(), book.ID, vault)
				checkDavPublication(t, err)
			}
			var mappings []models.ContactSubscriptionState
			checkDavPublication(t, pull.db.Where("contact_id = ?", id).Find(&mappings).Error)
			if gets != 1 || len(mappings) != puts || !vacant && puts != 0 || vacant && (puts != 1 || mappings[0].DistantEtag != "new" || mappings[0].PushRequested) {
				t.Fatalf("GETs=%d PUTs=%d mappings=%+v", gets, puts, mappings)
			}
		})
	}
}
