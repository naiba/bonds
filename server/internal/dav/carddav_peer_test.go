package dav

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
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
	return startAddressBookPeerWithLimit(t, loseFirst, 2)
}

func startAddressBookPeerWithLimit(t *testing.T, loseFirst bool, limit int32) *addressBookPeer {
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
			if n > limit {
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

func (p *addressBookPeer) rename(t *testing.T, id, name string) {
	t.Helper()
	r := p.db.Model(&models.Contact{}).Where("id = ? AND vault_id = ?", id, p.vault).Update("first_name", name)
	if r.Error != nil || r.RowsAffected != 1 {
		t.Fatalf("rename: %v rows=%d", r.Error, r.RowsAffected)
	}
	p.push.PushContactChange(id, p.vault)
}

func TestCardDAVPeerRevisionContinuity(t *testing.T) {
	for _, kind := range []string{"reverse", "conflict"} {
		t.Run(kind, func(t *testing.T) {
			a, b := startAddressBookPeer(t, false), startAddressBookPeer(t, false)
			reverse := b.subscribe(t, a, services.SyncWayPush)
			a.subscribe(t, b, services.SyncWayPush)
			id := a.create(t)
			a.rename(t, id, "Ash")
			var received models.Contact
			if err := b.db.First(&received, "id=?", id).Error; err != nil || received.FirstName == nil || *received.FirstName != "Ash" || b.puts.Load() != 2 {
				t.Fatal("missing second revision", err)
			}
			want, puts := "Birch", int32(1)
			if kind == "conflict" {
				want, puts = "Independent", 0
				if err := a.db.Model(&models.Contact{}).Where("id=?", id).Update("first_name", want).Error; err != nil {
					t.Fatal(err)
				}
			}
			b.rename(t, id, "Birch")
			for range 2 {
				b.sync(t, reverse)
			}
			var person models.Contact
			if err := a.db.First(&person, "id=?", id).Error; err != nil || person.FirstName == nil {
				t.Fatal(err)
			}
			t.Logf("forward=%d reverse=%d result=%s", b.puts.Load(), a.puts.Load(), *person.FirstName)
			if *person.FirstName != want || a.puts.Load() != puts || b.puts.Load() != 2 || a.count(t) != 1 || b.count(t) != 1 {
				t.Error("wrong reverse publication")
			}
		})
	}
}

func (b *addressBookPeer) anotherBook(t *testing.T) *addressBookPeer {
	t.Helper()
	var user models.User
	if err := b.db.First(&user, "id=?", b.user).Error; err != nil {
		t.Fatal(err)
	}
	v, err := services.NewVaultService(b.db).CreateVault(user.AccountID, b.user, dto.CreateVaultRequest{Name: "Second"}, "en")
	if err != nil {
		t.Fatal(err)
	}
	return &addressBookPeer{db: b.db, user: b.user, email: b.email, password: b.password, vault: v.ID, path: "/dav/addressbooks/" + b.user + "/" + v.ID + "/", books: b.books, push: b.push, server: b.server}
}

func TestCardDAVPeerSeparateBooks(t *testing.T) {
	a, b := startAddressBookPeer(t, false), startAddressBookPeerWithLimit(t, false, 6)
	second := b.anotherBook(t)
	first := a.subscribe(t, b, services.SyncWayBoth)
	id := a.create(t)
	second.subscribe(t, a, services.SyncWayPush)
	var lost atomic.Bool
	// Lose the second book's first receipt after the peer commits.
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut && !lost.Swap(true) {
			rec := httptest.NewRecorder()
			b.server.Config.Handler.ServeHTTP(rec, r)
			if rec.Code/100 != 2 {
				t.Errorf("second book PUT status %d", rec.Code)
			}
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		b.server.Config.Handler.ServeHTTP(w, r)
	}))
	defer proxy.Close()
	second.server = proxy
	other := a.subscribe(t, second, services.SyncWayBoth)
	a.push.PushContactChange(id, a.vault)
	t.Logf("first=%d second=%d", b.count(t), second.count(t))
	if b.count(t) != 1 || second.count(t) != 1 {
		t.Fatal("missing destination")
	}
	for range 2 {
		a.sync(t, other)
		a.sync(t, first)
	}
	var copy models.Contact
	if err := b.db.First(&copy, "vault_id=?", second.vault).Error; err != nil || copy.ID == id || copy.FirstName == nil || *copy.FirstName != "Hazel" || a.count(t) != 1 || b.count(t) != 1 || second.count(t) != 1 || b.puts.Load() != 3 {
		t.Fatalf("bad recovery: %v counts=%d/%d/%d PUTs=%d", err, a.count(t), b.count(t), second.count(t), b.puts.Load())
	}

	a.rename(t, id, "Pine")
	second.rename(t, copy.ID, "Elm")
	waitForPeerPublications(t, a, b)
	var original, firstCopy, secondCopy models.Contact
	for _, row := range []struct {
		peer   *addressBookPeer
		person *models.Contact
		want   string
	}{{a, &original, "Elm"}, {b, &firstCopy, "Elm"}, {second, &secondCopy, "Elm"}} {
		if err := row.peer.db.Where("vault_id=?", row.peer.vault).First(row.person).Error; err != nil || row.person.FirstName == nil || *row.person.FirstName != row.want || row.peer.count(t) != 1 {
			t.Errorf("wrong book after reversal: %v %v", err, row.person.FirstName)
		}
	}
	t.Logf("after reversal: forward=%d reverse=%d", b.puts.Load(), a.puts.Load())
	if a.puts.Load() != 1 || b.puts.Load() != 6 || secondCopy.ID != copy.ID || firstCopy.ID != id {
		t.Error("reversal did not reach exactly the other book")
	}
}

func TestCardDAVPeerBookIdentity(t *testing.T) {
	for _, method := range []string{"move", "pull"} {
		t.Run(method, func(t *testing.T) {
			a, b := startAddressBookPeer(t, false), startAddressBookPeerWithLimit(t, false, 3)
			second := b.anotherBook(t)
			a.subscribe(t, b, services.SyncWayPush)
			id := a.create(t)
			if method == "pull" {
				book := second.subscribe(t, a, services.SyncWayBoth)
				for range 2 {
					second.sync(t, book)
				}
			} else {
				a.subscribe(t, second, services.SyncWayPush)
				a.push.PushContactChange(id, a.vault)
			}
			var target models.Contact
			if err := b.db.First(&target, "vault_id=?", second.vault).Error; err != nil || target.ID == id {
				t.Fatal("missing independent copy", err)
			}
			if method == "move" {
				if _, err := services.NewContactMoveService(b.db).Move(id, b.vault, second.vault, b.user); err != nil {
					t.Fatal(err)
				}
			}
			backend := NewCardDAVBackend(b.db, t.TempDir())
			ctx := WithUserID(t.Context(), b.user)
			path := second.path + id + ".vcf"
			object, err := backend.GetAddressObject(ctx, path, nil)
			if err != nil || object.Path != path || object.Card.Value("UID") != id {
				t.Fatalf("peer path unavailable: %v", err)
			}
			if _, err := backend.GetAddressObject(ctx, second.path+target.ID+".vcf", nil); err == nil {
				t.Error("addressable by private key")
			}
			if err := backend.DeleteAddressObject(ctx, path); err != nil {
				t.Fatal(err)
			}
			var survivor models.Contact
			if err := b.db.First(&survivor, "id=?", id).Error; err != nil || b.count(t)+second.count(t) != 1 {
				t.Fatalf("deleted wrong contact: %v", err)
			}
			if method == "move" && (survivor.AddressBookUID() == id || survivor.VaultID != second.vault) {
				t.Fatal("duplicate resource after move")
			}
			t.Logf("%s: exactly one independent survivor", method)
		})
	}
}

func TestCardDAVPeerSourceQuery(t *testing.T) {
	for _, query := range []string{"?book=contacts/shared", "?book=contacts", "?book=contacts%2Fshared"} {
		t.Run(query, func(t *testing.T) {
			a, b := startAddressBookPeer(t, false), startAddressBookPeer(t, false)
			a.path += query
			reverse := b.subscribe(t, a, services.SyncWayPush)
			a.subscribe(t, b, services.SyncWayPush)
			id := a.create(t)
			var state models.ContactSubscriptionState
			if err := b.db.Where("address_book_subscription_id=? AND contact_id=?", reverse, id).First(&state).Error; err != nil {
				t.Fatal(err)
			}
			want := a.server.URL + strings.TrimSuffix(a.path, query) + id + ".vcf" + query
			t.Logf("reverse digest=%t requested=%t original target=%t", state.CardDigest != "", state.PushRequested, state.DistantURI == want)
			if state.DistantURI != want || state.CardDigest == "" || state.PushRequested || a.puts.Load() != 0 {
				t.Error("source not recognized at commit")
			}
			waitForPeerPublications(t, a, b)
			if a.puts.Load() != 0 {
				t.Errorf("echo PUTs=%d", a.puts.Load())
			}
			b.rename(t, id, "Birch")
			b.sync(t, reverse)
			var person models.Contact
			if err := a.db.First(&person, "id=?", id).Error; err != nil || person.FirstName == nil || *person.FirstName != "Birch" || a.puts.Load() != 1 || b.puts.Load() != 1 {
				t.Fatalf("reverse edit not delivered once: %d/%d %v", a.puts.Load(), b.puts.Load(), err)
			}
		})
	}
}

func TestCardDAVPeerAnniversary(t *testing.T) {
	a, b, c := startAddressBookPeerWithLimit(t, false, 5), startAddressBookPeerWithLimit(t, false, 5), startAddressBookPeerWithLimit(t, false, 5)
	b.subscribe(t, c, services.SyncWayPush)
	book := a.subscribe(t, b, services.SyncWayPush)
	id := a.create(t)
	waitForPeerPublications(t, b)
	dates := services.NewImportantDateService(a.db)
	date, err := dates.Create(id, a.vault, dto.CreateImportantDateRequest{Label: "Anniversary", Year: new(2010), Month: new(5), Day: new(14), DatePrecision: "full"})
	if err != nil {
		t.Fatal(err)
	}
	check := func(puts int32, want string) {
		t.Helper()
		a.push.PushContactChange(id, a.vault)
		waitForPeerPublications(t, b)
		a.sync(t, book)
		for _, peer := range []*addressBookPeer{b, c} {
			var contact models.Contact
			if err := peer.db.Preload("ImportantDates").First(&contact, "id=?", id).Error; err != nil {
				t.Fatal(err)
			}
			got := services.BuildContactVCard(&contact).Value("ANNIVERSARY")
			t.Logf("PUT=%d dates=%d anniversary=%q", peer.puts.Load(), len(contact.ImportantDates), got)
			if got != want || peer.puts.Load() != puts || len(contact.ImportantDates) > 1 || (want == "") != (len(contact.ImportantDates) == 0) {
				t.Errorf("want PUT=%d anniversary=%q", puts, want)
			}
		}
	}
	check(2, "2010-05-14")
	if _, err := dates.Update(date.ID, id, a.vault, dto.UpdateImportantDateRequest{Label: "Anniversary", Month: new(2), Day: new(29), DatePrecision: "month_day"}); err != nil {
		t.Fatal(err)
	}
	check(3, "--0229")
	if err := dates.Delete(date.ID, id, a.vault); err != nil {
		t.Fatal(err)
	}
	check(4, "")
}

func TestCardDAVPeerAnniversaryRecovery(t *testing.T) {
	for _, fault := range []string{"insert", "response"} {
		t.Run(fault, func(t *testing.T) {
			a, b := startAddressBookPeer(t, false), startAddressBookPeer(t, fault == "response")
			id := a.create(t)
			if _, err := services.NewImportantDateService(a.db).Create(id, a.vault, dto.CreateImportantDateRequest{Label: "Anniversary", Year: new(2010), Month: new(5), Day: new(14), DatePrecision: "full"}); err != nil {
				t.Fatal(err)
			}
			book := a.subscribe(t, b, services.SyncWayPush)
			var block atomic.Bool
			block.Store(fault == "insert")
			if err := b.db.Callback().Create().Before("gorm:create").Register("test:anniversary", func(tx *gorm.DB) {
				if tx.Statement.Table == "contact_important_dates" && block.Load() {
					tx.AddError(errors.New("anniversary storage unavailable"))
				}
			}); err != nil {
				t.Fatal(err)
			}
			a.push.PushContactChange(id, a.vault)
			block.Store(false)
			var state models.ContactSubscriptionState
			if err := a.db.First(&state, "contact_id=?", id).Error; err != nil {
				t.Fatal(err)
			}
			if !state.PushRequested || state.DistantEtag != "" || (b.count(t) == 0) != (fault == "insert") {
				t.Fatalf("wrong commit before recovery pending=%t contacts=%d", state.PushRequested, b.count(t))
			}
			for range 2 {
				a.sync(t, book)
			}
			var rows []models.ContactImportantDate
			want := int32(1)
			if fault == "insert" {
				want++
			}
			if err := b.db.Find(&rows, "contact_id=?", id).Error; err != nil || len(rows) != 1 || rows[0].Year == nil || *rows[0].Year != 2010 || rows[0].Month == nil || *rows[0].Month != 5 || rows[0].Day == nil || *rows[0].Day != 14 || b.count(t) != 1 || b.puts.Load() != want {
				t.Fatalf("after replay dates=%d PUT=%d err=%v", len(rows), b.puts.Load(), err)
			}
			if err := a.db.First(&state, "contact_id=?", id).Error; err != nil || state.PushRequested || state.DistantEtag == "" {
				t.Fatal("unconfirmed retry", err)
			}
			t.Logf("after replay dates=%d PUT=%d", len(rows), b.puts.Load())
		})
	}
}

func TestCardDAVPeerPulledAnniversary(t *testing.T) {
	a, b := startAddressBookPeer(t, false), startAddressBookPeer(t, false)
	id := a.create(t)
	dates := services.NewImportantDateService(a.db)
	d, err := dates.Create(id, a.vault, dto.CreateImportantDateRequest{Label: "Anniversary", Month: new(5), Day: new(14), DatePrecision: "month_day"})
	if err != nil {
		t.Fatal(err)
	}
	book := b.subscribe(t, a, services.SyncWayBoth)
	for _, day := range []int{14, 15} {
		if day == 15 {
			if _, err := dates.Update(d.ID, id, a.vault, dto.UpdateImportantDateRequest{Label: "Anniversary", Month: new(5), Day: new(day), DatePrecision: "month_day"}); err != nil {
				t.Fatal(err)
			}
		}
		b.sync(t, book)
		var rows []models.ContactImportantDate
		if err := b.db.Find(&rows, "contact_id=?", id).Error; err != nil || len(rows) != 1 || rows[0].Year != nil || rows[0].Month == nil || *rows[0].Month != 5 || rows[0].Day == nil || *rows[0].Day != day {
			t.Fatalf("pull day=%d dates=%d err=%v", day, len(rows), err)
		}
	}
	b.rename(t, id, "Ash")
	var kept models.ContactImportantDate
	if err := a.db.First(&kept, d.ID).Error; err != nil || kept.Day == nil || *kept.Day != 15 || a.puts.Load() != 1 {
		t.Fatal("reverse edit lost anniversary", err)
	}
}

func TestCardDAVPeerIndependentAnniversary(t *testing.T) {
	for _, kind := range []string{"edit", "delete"} {
		t.Run(kind, func(t *testing.T) {
			a, b := startAddressBookPeer(t, false), startAddressBookPeer(t, false)
			id := a.create(t)
			source := services.NewImportantDateService(a.db)
			target := services.NewImportantDateService(b.db)
			request := dto.CreateImportantDateRequest{Label: "Anniversary", Month: new(5), Day: new(14), DatePrecision: "month_day"}
			original, err := source.Create(id, a.vault, request)
			if err != nil {
				t.Fatal(err)
			}
			book := b.subscribe(t, a, services.SyncWayPull)
			b.sync(t, book)
			var local models.ContactImportantDate
			if err := b.db.First(&local, "contact_id=?", id).Error; err != nil {
				t.Fatal(err)
			}
			request.Day = new(15)
			if _, err = source.Update(original.ID, id, a.vault, dto.UpdateImportantDateRequest(request)); err != nil {
				t.Fatal(err)
			}
			request.Day = new(16)
			if kind == "edit" {
				_, err = target.Update(local.ID, id, b.vault, dto.UpdateImportantDateRequest(request))
			} else {
				err = target.Delete(local.ID, id, b.vault)
			}
			if err != nil {
				t.Fatal(err)
			}
			for range 2 {
				b.sync(t, book)
			}
			var rows []models.ContactImportantDate
			if err := b.db.Find(&rows, "contact_id=?", id).Error; err != nil {
				t.Fatal(err)
			}
			if kind == "edit" && (len(rows) != 1 || rows[0].ID != local.ID || rows[0].Day == nil || *rows[0].Day != 16) || kind == "delete" && len(rows) != 0 {
				t.Fatalf("pull replaced independent %s, rows=%d", kind, len(rows))
			}
			var mapping models.ContactSubscriptionState
			if err := b.db.First(&mapping, "contact_id=?", id).Error; err != nil || mapping.RejectedEtag == "" || mapping.RejectedDigest == "" {
				t.Fatal("missing revision refusal", err)
			}
		})
	}
}

func TestCardDAVPeerAnniversaryRevision(t *testing.T) {
	for _, scenario := range []string{"next", "echo"} {
		t.Run(scenario, func(t *testing.T) {
			local := scenario == "echo"
			a, b := startAddressBookPeer(t, false), startAddressBookPeer(t, false)
			book := b.subscribe(t, a, services.SyncWayBoth)
			a.subscribe(t, b, services.SyncWayPush)
			id := a.create(t)
			request := dto.CreateImportantDateRequest{Label: "Anniversary", Month: new(5), Day: new(14), DatePrecision: "month_day"}
			dates := services.NewImportantDateService(a.db)
			d, err := dates.Create(id, a.vault, request)
			if err != nil {
				t.Fatal(err)
			}
			a.push.PushContactChange(id, a.vault)
			var current models.ContactImportantDate
			if err := b.db.First(&current, "contact_id=?", id).Error; err != nil || current.Day == nil || *current.Day != 14 || b.puts.Load() != 2 {
				t.Fatal("missing second PUT", err)
			}
			want := 15
			if local {
				// Commit a local change before the first pull confirms the prior PUT.
				// The echo does not acknowledge this later local value.
				want = 16
				request.Day = new(16)
				if _, err := services.NewImportantDateService(b.db).Update(current.ID, id, b.vault, dto.UpdateImportantDateRequest(request)); err != nil {
					t.Fatal(err)
				}
				b.sync(t, book)
			}
			request.Day = new(15)
			if _, err := dates.Update(d.ID, id, a.vault, dto.UpdateImportantDateRequest(request)); err != nil {
				t.Fatal(err)
			}
			for range 2 {
				b.sync(t, book)
			}
			var rows []models.ContactImportantDate
			var state models.ContactSubscriptionState
			if err := b.db.Find(&rows, "contact_id=?", id).Error; err != nil || len(rows) != 1 || rows[0].ID != current.ID || rows[0].Day == nil {
				t.Fatal("wrong anniversary count or identity", err)
			}
			if err := b.db.First(&state, "contact_id=?", id).Error; err != nil {
				t.Fatal(err)
			}
			t.Logf("local=%t day=%d want=%d rejected=%t", local, *rows[0].Day, want, state.RejectedDigest != "")
			if *rows[0].Day != want || (state.RejectedDigest != "") != local || a.puts.Load() != 0 || b.puts.Load() != 2 {
				t.Error("mistook publication or echo for an independent edit")
			}
		})
	}
}

func (p *addressBookPeer) syncFields(t *testing.T, fields ...string) {
	t.Helper()
	if _, err := services.NewCardDAVMemberSyncService(p.db).Update(p.vault, p.user, dto.UpdateCardDAVMemberSyncRequest{Match: "all", SyncFields: fields}); err != nil {
		t.Fatal(err)
	}
}

func (p *addressBookPeer) assertPeerDate(t *testing.T, id string, dateID uint, label string, day int, remind bool) {
	t.Helper()
	var dates []models.ContactImportantDate
	var reminders []models.ContactReminder
	if err := p.db.Find(&dates, "contact_id=?", id).Error; err != nil {
		t.Fatal(err)
	}
	if err := p.db.Find(&reminders, "contact_id=?", id).Error; err != nil {
		t.Fatal(err)
	}
	t.Logf("dates=%d reminders=%d expected day=%d", len(dates), len(reminders), day)
	if day == 0 {
		if len(dates) != 0 || len(reminders) != 0 {
			t.Error("unexpected retained or restored date")
		}
		return
	}
	if len(dates) != 1 || dateID != 0 && dates[0].ID != dateID || label != "" && dates[0].Label != label || dates[0].Day == nil || *dates[0].Day != day {
		t.Error("date identity or value changed")
	}
	if remind && (len(reminders) != 1 || reminders[0].ImportantDateID == nil || *reminders[0].ImportantDateID != dateID || reminders[0].Day == nil || *reminders[0].Day != day) || !remind && len(reminders) != 0 {
		t.Error("incorrect linked reminder")
	}
}

func TestCardDAVPeerBirthdayVisibility(t *testing.T) {
	a, b := startAddressBookPeerWithLimit(t, false, 5), startAddressBookPeer(t, false)
	a.syncFields(t, "phone")
	id := a.create(t)
	book := b.subscribe(t, a, services.SyncWayBoth)
	b.sync(t, book)
	var initial, after models.ContactSubscriptionState
	if err := b.db.First(&initial, "contact_id=?", id).Error; err != nil {
		t.Fatal(err)
	}
	var kind models.ContactImportantDateType
	if err := b.db.First(&kind, "vault_id=? AND internal_type=?", b.vault, "birthdate").Error; err != nil {
		t.Fatal(err)
	}
	d, err := services.NewImportantDateService(b.db).Create(id, b.vault, dto.CreateImportantDateRequest{Label: "Birthday", ContactImportantDateTypeID: &kind.ID, Month: new(4), Day: new(9), DatePrecision: "month_day", RemindMe: new(true)})
	if err != nil {
		t.Fatal(err)
	}
	b.push.PushContactChange(id, b.vault)
	if err = b.db.First(&after, initial.ID).Error; err != nil {
		t.Fatal(err)
	}
	if a.puts.Load() != 1 || after.DistantEtag != initial.DistantEtag || after.CardDigest != "" || after.PushRequested {
		t.Error("filtered birthday was acknowledged")
	}
	a.assertPeerDate(t, id, 0, "", 0, false)
	a.rename(t, id, "Ash")
	for range 2 {
		b.sync(t, book)
	}
	b.assertPeerDate(t, id, d.ID, "Birthday", 9, true)
	if a.puts.Load() != 1 {
		t.Fatal("repeated a refused birthday")
	}
	// When the member opts back in, observe the competing revision first.
	a.syncFields(t, "birthday")
	b.sync(t, book)
	b.assertPeerDate(t, id, d.ID, "Birthday", 9, true)
	b.rename(t, id, "Birch")
	a.assertPeerDate(t, id, 0, "", 9, false)
	if a.puts.Load() != 2 {
		t.Fatal("expected one explicit correction")
	}
	a.syncFields(t, "phone")
	a.rename(t, id, "Cedar")
	b.sync(t, book)
	b.assertPeerDate(t, id, d.ID, "Birthday", 9, true)
	a.syncFields(t, "birthday")
	b.sync(t, book)
	var accepted models.ContactImportantDate
	if err := a.db.First(&accepted, "contact_id=?", id).Error; err != nil {
		t.Fatal(err)
	}
	if err := services.NewImportantDateService(a.db).Delete(accepted.ID, id, a.vault); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		b.sync(t, book)
	}
	b.assertPeerDate(t, id, 0, "", 0, false)
}

func TestCardDAVPeerAnniversaryIdentity(t *testing.T) {
	for _, scenario := range []string{"replaced", "relabelled", "remote-delete", "rollback", "hidden", "same-record"} {
		t.Run(scenario, func(t *testing.T) {
			a, b := startAddressBookPeerWithLimit(t, false, 5), startAddressBookPeer(t, false)
			id := a.create(t)
			source, target := services.NewImportantDateService(a.db), services.NewImportantDateService(b.db)
			req := dto.CreateImportantDateRequest{Label: "Anniversary", Month: new(5), Day: new(14), DatePrecision: "month_day"}
			d, err := source.Create(id, a.vault, req)
			if err != nil {
				t.Fatal(err)
			}
			book := b.subscribe(t, a, services.SyncWayBoth)
			b.sync(t, book)
			var local models.ContactImportantDate
			if err = b.db.First(&local, "contact_id=?", id).Error; err != nil {
				t.Fatal(err)
			}
			want, day, label, remind := local.ID, 14, "Anniversary", false
			switch scenario {
			case "replaced":
				second := req
				second.Day, second.RemindMe = new(16), new(true)
				other, err := target.Create(id, b.vault, second)
				if err != nil {
					t.Fatal(err)
				}
				a.rename(t, id, "Before")
				b.sync(t, book)
				if err = target.Delete(local.ID, id, b.vault); err != nil {
					t.Fatal(err)
				}
				want, day, remind = other.ID, 16, true
				fallthrough
			case "same-record":
				if scenario == "same-record" {
					day = 15
				}
				req.Day = new(15)
				_, err = source.Update(d.ID, id, a.vault, dto.UpdateImportantDateRequest(req))
			case "relabelled":
				label = "Wedding"
				_, err = target.Update(local.ID, id, b.vault, dto.UpdateImportantDateRequest{Label: label, ChangedFields: &[]string{"label"}})
				a.rename(t, id, "Ash")
			case "rollback":
				if _, err := target.Update(local.ID, id, b.vault, dto.UpdateImportantDateRequest{RemindMe: new(true), ChangedFields: &[]string{"remind_me"}}); err != nil {
					t.Fatal(err)
				}
				a.rename(t, id, "Before")
				b.sync(t, book)
				var before, after models.ContactSubscriptionState
				if err := b.db.First(&before, "contact_id=?", id).Error; err != nil {
					t.Fatal(err)
				}
				if err := source.Delete(d.ID, id, a.vault); err != nil {
					t.Fatal(err)
				}
				// Fail the mapping acknowledgement after the date and reminder deletes.
				var failures atomic.Int32
				if err := b.db.Callback().Create().Before("gorm:create").Register("test:anniversary_ack", func(tx *gorm.DB) {
					if tx.Statement.Table == "contact_subscription_states" && failures.CompareAndSwap(0, 1) {
						tx.AddError(errors.New("acknowledgement unavailable"))
					}
				}); err != nil {
					t.Fatal(err)
				}
				result, err := services.NewDavSyncService(b.db, b.books, services.NewVCardService(b.db)).SyncSubscription(t.Context(), book, b.vault)
				if err != nil || result.Errors != 1 || failures.Load() != 1 {
					t.Fatalf("missing failure: %+v %v", result, err)
				}
				if err := b.db.First(&after, before.ID).Error; err != nil || after.DistantEtag != before.DistantEtag {
					t.Fatal("advanced failed deletion", err)
				}
				b.assertPeerDate(t, id, local.ID, "Anniversary", 14, true)
				day = 0
			case "remote-delete":
				err = source.Delete(d.ID, id, a.vault)
				day = 0
			case "hidden":
				a.syncFields(t, "phone")
				a.rename(t, id, "Ash")
			}
			if err != nil {
				t.Fatal(err)
			}
			for range 2 {
				b.sync(t, book)
			}
			b.assertPeerDate(t, id, want, label, day, remind)
			if scenario == "hidden" {
				// An omitted value while hidden may really have been deleted.
				if err := source.Delete(d.ID, id, a.vault); err != nil {
					t.Fatal(err)
				}
				b.sync(t, book)
				b.assertPeerDate(t, id, local.ID, label, 14, false)
				a.syncFields(t, "anniversary")
				b.sync(t, book)
				b.assertPeerDate(t, id, 0, "", 0, false)
			}
			if scenario == "remote-delete" || scenario == "rollback" {
				b.rename(t, id, "Birch")
				a.assertPeerDate(t, id, 0, "", 0, false)
				if a.puts.Load() != 1 {
					t.Error("expected one reverse name change")
				}
			}
		})
	}
}

// Ordinary clients omit the peer header. Save through the DAV route and let
// the real subscription worker encounter a stale conditional write.
func TestCardDAVDeviceEditConflict(t *testing.T) {
	type fields struct{ birthday, phone, email, city string }
	original := fields{"1992-04-09", "+15550101", "old@example.test", "Graz"}
	modes := []string{"birthday", "phone", "email", "address", "combined", "remove", "pull-only"}
	// SQLite serializes writers before they can read the address book.
	if os.Getenv(testutil.PostgresDSNEnv) != "" {
		modes = append(modes, "pull-before-lock")
	}
	for _, mode := range modes {
		t.Run(mode, func(t *testing.T) {
			a, b := startAddressBookPeerWithLimit(t, false, 5), startAddressBookPeer(t, false)
			id := a.create(t)
			send := func(p *addressBookPeer, name string, f fields) int {
				t.Helper()
				lines := []string{"BEGIN:VCARD", "VERSION:3.0", "UID:" + id, "FN:" + name, "N:;" + name + ";;;"}
				if f.birthday != "" {
					lines = append(lines, "BDAY:"+f.birthday)
				}
				if f.phone != "" {
					lines = append(lines, "TEL;TYPE=VOICE:"+f.phone)
				}
				if f.email != "" {
					lines = append(lines, "EMAIL:"+f.email)
				}
				if f.city != "" {
					lines = append(lines, "ADR:;;;"+f.city+";;;")
				}
				body := strings.Join(append(lines, "END:VCARD", ""), "\r\n")
				req, err := http.NewRequest("PUT", p.server.URL+p.path+id+".vcf", strings.NewReader(body))
				if err != nil {
					t.Fatal(err)
				}
				req.SetBasicAuth(p.email, p.password)
				req.Header.Set("Content-Type", "text/vcard; charset=utf-8")
				res, err := p.server.Client().Do(req)
				if err != nil {
					t.Fatal(err)
				}
				res.Body.Close()
				return res.StatusCode
			}
			put := func(p *addressBookPeer, name string, f fields) {
				t.Helper()
				if status := send(p, name, f); status/100 != 2 {
					t.Fatalf("device PUT %d", status)
				}
				waitForPeerPublications(t, p)
			}
			put(a, "Hazel", original)
			way := uint8(services.SyncWayBoth)
			wantSourcePuts := int32(2) // seed, then one refused PUT
			if mode == "pull-only" || mode == "pull-before-lock" {
				way = services.SyncWayPull
				wantSourcePuts = 1
			}
			book := b.subscribe(t, a, way)
			b.sync(t, book)
			var d models.ContactImportantDate
			if err := b.db.First(&d, "contact_id=?", id).Error; err != nil {
				t.Fatal(err)
			}
			_, err := services.NewImportantDateService(b.db).Update(d.ID, id, b.vault, dto.UpdateImportantDateRequest{
				Label: d.Label, ContactImportantDateTypeID: d.ContactImportantDateTypeID, DatePrecision: "full",
				CalendarType: "gregorian", Year: d.Year, Month: d.Month, Day: d.Day, RemindMe: new(true),
			})
			if err != nil {
				t.Fatal(err)
			}
			assertFields := func(want fields, name string) {
				t.Helper()
				card, err := services.NewVCardService(b.db).ExportContactToVCard(id, b.vault)
				if err != nil {
					t.Fatal(err)
				}
				got := fields{birthday: card.Value("BDAY"), phone: card.Value("TEL"), email: card.Value("EMAIL")}
				if addresses := card.Addresses(); len(addresses) > 0 {
					got.city = addresses[0].Locality
				}
				t.Logf("stored=%+v name=%s PUT to source=%d", got, card.Value("FN"), a.puts.Load())
				if got != want || name != "" && card.Value("FN") != name {
					t.Fatalf("want %+v name=%s", want, name)
				}
				var pending []models.ContactReminderScheduled
				if err := b.db.Where("triggered_at IS NULL").Find(&pending).Error; err != nil {
					t.Fatal(err)
				}
				if want.birthday == "" {
					b.assertPeerDate(t, id, 0, "", 0, false)
					if len(pending) != 0 {
						t.Fatal("removed birthday still scheduled")
					}
				} else {
					day, err := time.Parse("2006-01-02", want.birthday)
					if err != nil {
						t.Fatal(err)
					}
					b.assertPeerDate(t, id, d.ID, "", day.Day(), true)
					if len(pending) != 1 || pending[0].StartDate == nil || !strings.HasSuffix(*pending[0].StartDate, want.birthday[4:]) {
						t.Fatal("wrong birthday schedule")
					}
				}
			}
			assertFields(original, "Hazel")
			local := original
			switch mode {
			case "birthday", "pull-only", "pull-before-lock":
				local.birthday = "1992-04-10"
			case "phone":
				local.phone = "+15550102"
			case "email":
				local.email = "new@example.test"
			case "address":
				local.city = "Linz"
			case "combined":
				local = fields{"1992-04-10", "+15550102", "new@example.test", "Linz"}
			case "remove":
				local = fields{}
			}
			a.rename(t, id, "Ash")
			wantDevicePuts := int32(1)
			if mode == "combined" {
				wantDevicePuts++
				err := b.db.Callback().Update().After("gorm:update").Register("device:publication", func(tx *gorm.DB) {
					if values, ok := tx.Statement.Dest.(map[string]any); ok && tx.Statement.Table == "contact_subscription_states" && values["push_requested"] == true {
						tx.AddError(errors.New("interrupted device publication request"))
					}
				})
				if err != nil {
					t.Fatal(err)
				}
				status := send(b, "Interrupted", local)
				if err := b.db.Callback().Update().Remove("device:publication"); err != nil {
					t.Fatal(err)
				}
				var state models.ContactSubscriptionState
				if err := b.db.First(&state, "contact_id=?", id).Error; err != nil {
					t.Fatal(err)
				}
				if status != http.StatusInternalServerError || state.PushRequested || state.UnpublishedProperties != 0 || a.puts.Load() != 1 {
					t.Fatalf("device rollback: status=%d pending=%t properties=%d PUT=%d", status, state.PushRequested, state.UnpublishedProperties, a.puts.Load())
				}
				assertFields(original, "Hazel")
				t.Log("device request interrupted, no publication, retrying")
			}
			var interleaved atomic.Bool
			if mode == "pull-before-lock" {
				// On a pull-only book, an incoming revision can commit after
				// the device opens its transaction but before it locks the owner.
				if err := b.db.Callback().Query().Before("gorm:query").Register("device:earlier_pull", func(tx *gorm.DB) {
					if tx.Statement.Unscoped && tx.Statement.Table == "contacts" && interleaved.CompareAndSwap(false, true) {
						result, err := services.NewDavSyncService(b.db, b.books, services.NewVCardService(b.db)).SyncSubscription(t.Context(), book, b.vault)
						if err != nil {
							tx.AddError(err)
						} else if result.Updated != 1 || result.Errors != 0 {
							tx.AddError(errors.New("expected one earlier rename"))
						}
					}
				}); err != nil {
					t.Fatal(err)
				}
			}
			put(b, "Hazel", local)
			if mode == "pull-before-lock" {
				if err := b.db.Callback().Query().Remove("device:earlier_pull"); err != nil {
					t.Fatal(err)
				}
				if !interleaved.Load() {
					t.Fatal("device did not wait for the earlier pull")
				}
				a.rename(t, id, "Rowan")
			}
			assertFields(local, "Hazel")
			b.sync(t, book)
			assertFields(local, "")
			a.rename(t, id, "Birch")
			b.sync(t, book)
			assertFields(local, "")
			if a.puts.Load() != wantSourcePuts {
				t.Fatalf("want %d source PUTs, got %d", wantSourcePuts, a.puts.Load())
			}
			// A matching edit unblocks a remote name change, including an
			// independent change to a birthday the device left untouched.
			if local.birthday == original.birthday {
				local.birthday = "1992-04-11"
			}
			put(a, "Cedar", local)
			b.sync(t, book)
			b.sync(t, book)
			assertFields(local, "Cedar")
			if a.puts.Load() != wantSourcePuts+1 || b.puts.Load() != wantDevicePuts {
				t.Fatal("unexpected publication on readback")
			}
		})
	}
}

// The pull-only subscription does not share the destination push lock
// with MoveMany. Pause at the alternate insert, after the original ID was
// found in the other vault but before its new public UID is visible.
func TestCardDAVPeerPullDuringMove(t *testing.T) {
	if os.Getenv("BONDS_TEST_POSTGRES_DSN") == "" {
		t.Skip("requires PostgreSQL row locks")
	}
	remote, origin := startAddressBookPeer(t, false), startAddressBookPeer(t, false)
	target := origin.anotherBook(t)
	uid := remote.create(t)
	db := target.db
	if err := db.Create(&models.Contact{ID: uid, VaultID: origin.vault, FirstName: new("Rowan")}).Error; err != nil {
		t.Fatal(err)
	}
	book := target.subscribe(t, remote, services.SyncWayPull)
	move := services.NewContactMoveService(db)
	move.SetDavPushService(target.push)
	done := make(chan error, 1)
	var started, waiting bool
	const key = "peer:reserve_public_uid"
	if err := db.Callback().Create().Before("gorm:create").Register(key, func(tx *gorm.DB) {
		contact, ok := tx.Statement.Dest.(*models.Contact)
		if !ok || contact.DavUID == nil || *contact.DavUID != uid || started {
			return
		}
		started = true
		go func() {
			_, err := move.MoveMany([]string{uid}, origin.vault, target.vault, target.user)
			done <- err
		}()
		// Release the insert as soon as the competing commit finishes or the
		// server confirms that the move is waiting on this transaction.
		for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); {
			if len(done) > 0 {
				return
			}
			if err := tx.Session(&gorm.Session{NewDB: true}).Raw("SELECT EXISTS(SELECT 1 FROM pg_locks WHERE NOT granted AND pg_backend_pid() = ANY(pg_blocking_pids(pid)))").Scan(&waiting).Error; err != nil {
				tx.AddError(err)
				return
			}
			if waiting {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		tx.AddError(errors.New("move neither committed nor waited on the pull"))
	}); err != nil {
		t.Fatal(err)
	}
	r, err := services.NewDavSyncService(db, target.books, services.NewVCardService(db)).SyncSubscription(t.Context(), book, target.vault)
	if started {
		if moveErr := <-done; moveErr != nil {
			t.Fatal(moveErr)
		}
	}
	if removeErr := db.Callback().Create().Remove(key); removeErr != nil {
		t.Fatal(removeErr)
	}
	if err != nil || !started || r.Errors != 0 {
		t.Fatalf("pull=%+v err=%v insert=%t", r, err, started)
	}
	backend := NewCardDAVBackend(db, t.TempDir())
	for range 2 {
		var rows []models.Contact
		if err := db.Where("vault_id=?", target.vault).Find(&rows).Error; err != nil || len(rows) != 2 || origin.count(t) != 0 {
			t.Fatalf("target contacts=%d err=%v", len(rows), err)
		}
		t.Logf("move waited=%t distinct paths=%t", waiting, rows[0].AddressBookUID() != rows[1].AddressBookUID())
		for _, c := range rows {
			name := "Hazel"
			if c.ID == uid {
				name = "Rowan"
			}
			public := c.AddressBookUID()
			obj, err := backend.GetAddressObject(WithUserID(t.Context(), target.user), target.path+public+".vcf", nil)
			if err != nil || obj.Card.Value("UID") != public || !strings.Contains(obj.Card.Value("FN"), name) || (public == uid) != (name == "Hazel") {
				t.Errorf("wrong public identity for %s: %v", name, err)
			}
		}
		target.sync(t, book)
	}
	if !waiting || remote.puts.Load() != 0 || remote.deletes.Load() != 0 {
		t.Error("pull and move did not serialize cleanly")
	}
}
