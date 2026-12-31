package dav

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/labstack/echo/v5"
	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
	"github.com/naiba/bonds/internal/services"
	"github.com/naiba/bonds/internal/testutil"
	"gorm.io/gorm"
)

type addressBookPeer struct {
	db                                 *gorm.DB
	user, email, password, vault, path string
	books                              *services.DavClientService
	push                               *services.DavPushService
	server                             *httptest.Server
	puts, deletes                      atomic.Int32
}

func startAddressBookPeer(t *testing.T, loseFirst bool) *addressBookPeer {
	t.Helper()
	p := &addressBookPeer{db: testutil.SetupTestDB(t)}
	p.user, p.email, p.password = createDAVHTTPTestUser(t, p.db)
	var user models.User
	if err := p.db.First(&user, "id=?", p.user).Error; err != nil {
		t.Fatal(err)
	}
	vault, err := services.NewVaultService(p.db).CreateVault(user.AccountID, p.user, dto.CreateVaultRequest{Name: "People"}, "en")
	if err != nil {
		t.Fatal(err)
	}
	p.vault = vault.ID
	p.path = "/dav/addressbooks/" + p.user + "/" + p.vault + "/"
	p.books = services.NewDavClientService(p.db, "synthetic")
	p.push = services.NewDavPushService(p.db, p.books, services.NewVCardService(p.db))
	app := echo.New()
	SetupDAVRoutesWithPush(app, p.db, t.TempDir(), p.push)
	p.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut {
			n := p.puts.Add(1)
			// Bound a broken circular publication without hiding the second write.
			if n > 2 {
				w.WriteHeader(412)
				return
			}
			if loseFirst && n == 1 {
				rec := httptest.NewRecorder()
				app.ServeHTTP(rec, r)
				if rec.Code/100 != 2 {
					t.Errorf("first PUT failed %d", rec.Code)
				}
				w.WriteHeader(http.StatusBadGateway)
				return
			}
		}
		if r.Method == http.MethodDelete {
			p.deletes.Add(1)
		}
		app.ServeHTTP(w, r)
	}))
	t.Cleanup(p.server.Close)
	return p
}

func (p *addressBookPeer) subscribe(t *testing.T, remote *addressBookPeer, way uint8) string {
	t.Helper()
	book, err := p.books.Create(p.vault, p.user, dto.CreateDavSubscriptionRequest{URI: remote.server.URL + "/", Username: remote.email, Password: remote.password, SyncWay: way, AddressBookPath: remote.path})
	if err != nil {
		t.Fatal(err)
	}
	return book.ID
}

func (p *addressBookPeer) create(t *testing.T) string {
	t.Helper()
	c, err := services.NewContactService(p.db).CreateContact(p.vault, p.user, dto.CreateContactRequest{FirstName: "Hazel"})
	if err != nil {
		t.Fatal(err)
	}
	p.push.PushContactChange(c.ID, p.vault)
	return c.ID
}

func (p *addressBookPeer) count(t *testing.T) int64 {
	t.Helper()
	var n int64
	if err := p.db.Model(&models.Contact{}).Where("vault_id=?", p.vault).Count(&n).Error; err != nil {
		t.Fatal(err)
	}
	return n
}

func (p *addressBookPeer) sync(t *testing.T, book string) {
	t.Helper()
	result, err := services.NewDavSyncService(p.db, p.books, services.NewVCardService(p.db)).SyncSubscription(t.Context(), book, p.vault)
	if err != nil || result.Errors != 0 {
		t.Fatalf("sync %+v %v", result, err)
	}
}

func waitForPeerPublications(t *testing.T, peers ...*addressBookPeer) {
	t.Helper()
	// An incoming PUT queues any outbound work before the HTTP response.
	// Observe committed requests, including a worker still waiting to run.
	deadline := time.Now().Add(10 * time.Second)
	for {
		var unsettled int64
		for _, peer := range peers {
			var n int64
			if err := peer.db.Model(&models.ContactSubscriptionState{}).Where("push_requested OR push_lease_until IS NOT NULL").Count(&n).Error; err != nil {
				t.Fatal(err)
			}
			unsettled += n
		}
		if unsettled == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("pending writes: %d", unsettled)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestCardDAVPeerPublication(t *testing.T) {
	for _, kind := range []string{"pull", "lost", "reciprocal", "both"} {
		t.Run(kind, func(t *testing.T) {
			a, b := startAddressBookPeer(t, false), startAddressBookPeer(t, kind == "lost")
			way := uint8(services.SyncWayBoth)
			if kind == "reciprocal" {
				way = services.SyncWayPush
				b.subscribe(t, a, way)
			}
			var reverse string
			var third *addressBookPeer
			if kind == "both" {
				reverse = b.subscribe(t, a, way)
				third = startAddressBookPeer(t, false)
				b.subscribe(t, third, services.SyncWayPush)
			}
			book := a.subscribe(t, b, way)
			id := a.create(t)
			if b.puts.Load() != 1 || b.count(t) != 1 {
				t.Fatal("missing initial publication")
			}
			if kind == "reciprocal" || third != nil {
				waitForPeerPublications(t, a, b)
			}
			for range 2 {
				a.sync(t, book)
				if reverse != "" {
					b.sync(t, reverse)
				}
			}
			var state models.ContactSubscriptionState
			err := a.db.First(&state, "address_book_subscription_id=? AND contact_id=?", book, id).Error
			t.Logf("contacts=%d/%d PUT=%d/%d", a.count(t), b.count(t), a.puts.Load(), b.puts.Load())
			if err != nil || state.DistantEtag == "" || state.PendingCreate || state.PushRequested || a.count(t) != 1 || b.count(t) != 1 || a.puts.Load() != 0 || b.puts.Load() != 1 {
				t.Fatalf("identity after sync %+v %v", state, err)
			}
			if reverse != "" {
				if third.count(t) != 1 || third.puts.Load() != 1 {
					t.Fatal("non-origin subscription missed the first write")
				}
				if err := b.db.Model(&models.Contact{}).Where("id=?", id).Update("first_name", "Ash").Error; err != nil {
					t.Fatal(err)
				}
				b.push.PushContactChange(id, b.vault)
				for range 2 {
					b.sync(t, reverse)
					a.sync(t, book)
				}
				for _, peer := range []*addressBookPeer{a, b, third} {
					want := int32(1)
					if peer == third {
						want = 2
					}
					var person models.Contact
					if err := peer.db.First(&person, "id=?", id).Error; err != nil || person.FirstName == nil || *person.FirstName != "Ash" || peer.count(t) != 1 || peer.puts.Load() != want {
						t.Fatalf("reverse edit not synchronized exactly once: %v contacts=%d puts=%d", err, peer.count(t), peer.puts.Load())
					}
				}
			}
		})
	}
}

func TestCardDAVConditionalDelete(t *testing.T) {
	for _, kind := range []string{"stale", "weak", "empty", "multi", "unconditional", "none_match"} {
		t.Run(kind, func(t *testing.T) {
			a, b := startAddressBookPeer(t, false), startAddressBookPeer(t, false)
			book := a.subscribe(t, b, services.SyncWayPush)
			id := a.create(t)
			request := func(method string, headers http.Header) (int, string) {
				req, err := http.NewRequest(method, a.server.URL+a.path+id+".vcf", nil)
				if err != nil {
					t.Fatal(err)
				}
				for key, values := range headers {
					req.Header[key] = values
				}
				req.SetBasicAuth(a.email, a.password)
				resp, err := a.server.Client().Do(req)
				if err != nil {
					t.Fatal(err)
				}
				defer resp.Body.Close()
				return resp.StatusCode, resp.Header.Get("ETag")
			}
			_, old := request("GET", nil)
			if err := a.db.Model(&models.Contact{}).Where("id=?", id).Update("first_name", "Ash").Error; err != nil {
				t.Fatal(err)
			}
			a.push.PushContactChange(id, a.vault)
			_, current := request("GET", nil)
			if old == "" || current == "" || old == current || b.puts.Load() != 2 || b.count(t) != 1 {
				t.Fatal("missing second revision")
			}
			headers := http.Header{"If-Match": {old}}
			switch kind {
			case "multi":
				headers["If-Match"] = []string{old, current}
			case "unconditional":
				headers = nil
			case "empty":
				headers["If-Match"] = []string{""}
			case "weak":
				headers["If-Match"] = []string{"W/" + current}
			case "none_match":
				headers = http.Header{"If-None-Match": {current}}
			}
			status, _ := request("DELETE", headers)
			// The publication lock outlives local commit through remote withdrawal.
			if a.count(t) == 0 {
				a.push.PushContactChange(id, a.vault)
			}
			a.sync(t, book)
			t.Logf("DELETE status=%d local=%d remote=%d withdrawals=%d", status, a.count(t), b.count(t), b.deletes.Load())
			if kind == "multi" || kind == "unconditional" {
				if status/100 != 2 || a.count(t) != 0 || b.count(t) != 0 || b.deletes.Load() != 1 {
					t.Error("accepted delete failed")
				}
			} else if status != 412 || a.count(t) != 1 || b.count(t) != 1 || b.deletes.Load() != 0 {
				t.Error("conditional delete escaped")
			}
		})
	}
}

func TestCardDAVPulledPeerPublication(t *testing.T) {
	for _, mode := range []string{"return", "forward", "forward_lost"} {
		t.Run(mode, func(t *testing.T) {
			a, b := startAddressBookPeer(t, false), startAddressBookPeer(t, false)
			id := a.create(t)
			source := b.subscribe(t, a, services.SyncWayBoth)
			b.sync(t, source)
			var person models.Contact
			if err := b.db.First(&person).Error; err != nil {
				t.Fatal(err)
			}
			target := a
			if mode != "return" {
				target = startAddressBookPeer(t, mode == "forward_lost")
			}
			reverse := target.subscribe(t, b, services.SyncWayBoth)
			book := source
			if mode != "return" {
				book = b.subscribe(t, target, services.SyncWayBoth)
			}
			if err := b.db.Model(&person).Update("first_name", "Ash").Error; err != nil {
				t.Fatal(err)
			}
			b.push.PushContactChange(person.ID, b.vault)
			waitForPeerPublications(t, a, target)
			for range 2 {
				b.sync(t, book)
				target.sync(t, reverse)
			}
			waitForPeerPublications(t, a, b, target)
			for _, p := range []*addressBookPeer{a, b, target} {
				var updated models.Contact
				if err := p.db.First(&updated, "id=?", id).Error; err != nil || updated.FirstName == nil || *updated.FirstName != "Ash" || p.count(t) != 1 {
					t.Errorf("pull before edit: origin=%d sender=%d target=%d puts=%d/%d/%d", a.count(t), b.count(t), target.count(t), a.puts.Load(), b.puts.Load(), target.puts.Load())
					break
				}
			}
			if a.puts.Load() != 1 || b.puts.Load() != 0 || target.puts.Load() != 1 {
				t.Error("redundant peer write")
			}
		})
	}
}

func TestCardDAVOccupiedPeerID(t *testing.T) {
	for _, deleted := range []bool{false, true} {
		a, b := startAddressBookPeer(t, false), startAddressBookPeer(t, false)
		id := a.create(t)
		existing := models.Contact{ID: id, VaultID: b.vault, FirstName: new("Existing")}
		if err := b.db.Create(&existing).Error; err != nil {
			t.Fatal(err)
		}
		if deleted {
			if err := b.db.Delete(&existing).Error; err != nil {
				t.Fatal(err)
			}
		}
		book := b.subscribe(t, a, services.SyncWayPull)
		for range 2 {
			b.sync(t, book)
		}
		var original, imported models.Contact
		if err := b.db.Unscoped().First(&original, "id = ?", id).Error; err != nil || original.DeletedAt.Valid != deleted || original.FirstName == nil || *original.FirstName != "Existing" {
			t.Fatalf("reused existing identity: %v", err)
		}
		if err := b.db.First(&imported, "id <> ?", id).Error; err != nil || imported.FirstName == nil || *imported.FirstName != "Hazel" {
			t.Fatalf("missing separate contact: %v", err)
		}
		var n int64
		if err := b.db.Unscoped().Model(&models.Contact{}).Count(&n).Error; err != nil || n != 2 {
			t.Fatalf("contacts=%d err=%v", n, err)
		}
	}
}

func TestCardDAVImportedPeerPublication(t *testing.T) {
	const input = `{"version":"1.0-preview.1","account":{"uuid":"garden","data":[{"count":1,"type":"contacts","values":[{"uuid":"dc4f7033-42b6-4434-8acd-a952466b0f58","properties":{"first_name":"Laurel"},"data":[]}]}]}}`
	for _, mode := range []string{"reciprocal", "lost"} {
		t.Run(mode, func(t *testing.T) {
			a, b := startAddressBookPeer(t, false), startAddressBookPeer(t, mode == "lost")
			importer := services.NewMonicaImportService(a.db, t.TempDir())
			if result, err := importer.Import(a.vault, a.user, []byte(input)); err != nil || a.count(t) != 1 {
				t.Fatalf("import: %+v %v", result, err)
			}
			var person models.Contact
			if err := a.db.First(&person).Error; err != nil || person.DistantUUID == nil || *person.DistantUUID == person.ID {
				t.Fatal("missing external identity", err)
			}
			book := a.subscribe(t, b, services.SyncWayBoth)
			if mode == "reciprocal" {
				b.subscribe(t, a, services.SyncWayPush)
			}
			a.push.PushContactChange(person.ID, a.vault)
			waitForPeerPublications(t, b)
			for range 2 {
				a.sync(t, book)
			}
			waitForPeerPublications(t, a, b)
			t.Logf("imported peer contacts=%d/%d PUT=%d/%d", a.count(t), b.count(t), a.puts.Load(), b.puts.Load())
			if a.puts.Load() != 0 || b.puts.Load() != 1 || b.count(t) != 1 || a.count(t) != 1 {
				t.Fatal("duplicate publication of imported contact")
			}
			var remote models.Contact
			if err := b.db.First(&remote, "id = ?", person.ID).Error; err != nil || remote.FirstName == nil || *remote.FirstName != "Laurel" {
				t.Fatal("incorrect peer identity", err)
			}
			if _, err := importer.Import(a.vault, a.user, []byte(input)); err != nil || a.count(t) != 1 {
				t.Fatal("import identity changed", err)
			}
		})
	}
}
