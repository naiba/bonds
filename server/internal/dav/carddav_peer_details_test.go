package dav

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/emersion/go-vcard"
	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
	"github.com/naiba/bonds/internal/services"
	"gorm.io/gorm"
)

func (p *addressBookPeer) contactCard(t *testing.T, id string) vcard.Card {
	t.Helper()
	c, err := services.NewVCardService(p.db).ExportContactToVCard(id, p.vault)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func (p *addressBookPeer) setDetail(t *testing.T, id, key, value string) {
	t.Helper()
	c := p.contactCard(t, id)
	delete(c, key)
	if value != "" {
		if key == vcard.FieldAddress {
			c.SetAddress(&vcard.Address{StreetAddress: value})
		} else {
			c.SetValue(key, value)
		}
	}
	var user models.User
	if err := p.db.First(&user, "id=?", p.user).Error; err != nil {
		t.Fatal(err)
	}
	if err := p.db.Transaction(func(tx *gorm.DB) error { return services.ReplaceContactVCardFields(tx, c, id, p.vault, user.AccountID) }); err != nil {
		t.Fatal(err)
	}
	p.assertDetail(t, id, key, value)
}

func (p *addressBookPeer) assertDetail(t *testing.T, id, key, want string) {
	t.Helper()
	c := p.contactCard(t, id)
	got := c.Value(key)
	if key == vcard.FieldAddress && c.Address() != nil {
		got = c.Address().StreetAddress
	}
	if got != want || (want == "" && len(c[key]) != 0) || len(c[key]) > 1 {
		t.Errorf("%s got %q (%d), want %q", key, got, len(c[key]), want)
	}
}

func TestCardDAVPeerDetailVisibility(t *testing.T) {
	for _, detail := range []struct{ key, field, value string }{
		{"TEL", "phone", "5550101"}, {"EMAIL", "email", "maple@example.test"}, {"ADR", "address", "Maple Lane"},
	} {
		for _, scenario := range []string{"create", "update", "pull", "hidden-delete"} {
			t.Run(detail.key+"/"+scenario, func(t *testing.T) {
				a, b := startAddressBookPeerWithLimit(t, false, 6), startAddressBookPeerWithLimit(t, false, 6)
				id := a.create(t)
				key, value := detail.key, detail.value
				if scenario == "create" || scenario == "pull" {
					a.setDetail(t, id, key, value)
				}
				if scenario != "pull" {
					b.syncFields(t, "birthday")
				}
				book := a.subscribe(t, b, services.SyncWayBoth)
				b.subscribe(t, a, services.SyncWayPush)
				a.push.PushContactChange(id, a.vault)
				if scenario == "create" {
					if b.count(t) != 0 {
						t.Error("accepted a filtered creation")
						b.rename(t, id, "Ash")
						a.sync(t, book)
					}
					a.assertDetail(t, id, key, value)
				} else {
					var previous models.ContactSubscriptionState
					if err := a.db.First(&previous, "contact_id=?", id).Error; err != nil {
						t.Fatal(err)
					}
					if scenario == "update" {
						// The device endpoint persists the edit and its unpublished
						// property together. A direct DB write would omit the latter.
						line := key + ":" + value
						if key == "ADR" {
							line = "ADR:;;" + value + ";;;;"
						}
						body := strings.Join([]string{"BEGIN:VCARD", "VERSION:3.0", "UID:" + id, "N:;Hazel;;;", "FN:Hazel", line, "END:VCARD", ""}, "\r\n")
						req, err := http.NewRequest("PUT", a.server.URL+a.path+id+".vcf", strings.NewReader(body))
						if err != nil {
							t.Fatal(err)
						}
						req.SetBasicAuth(a.email, a.password)
						req.Header.Set("Content-Type", "text/vcard")
						res, err := a.server.Client().Do(req)
						if err != nil {
							t.Fatal(err)
						}
						res.Body.Close()
						if res.StatusCode/100 != 2 {
							t.Fatalf("device PUT %d", res.StatusCode)
						}
						waitForPeerPublications(t, a, b)
						a.assertDetail(t, id, key, value)
					} else if scenario == "hidden-delete" {
						b.setDetail(t, id, key, value)
						a.push.PushContactChange(id, a.vault)
						b.assertDetail(t, id, key, value)
					} else {
						b.syncFields(t, "birthday")
						if err := b.db.Model(&models.Contact{}).Where("id = ?", id).Update("first_name", "Birch").Error; err != nil {
							t.Fatal(err)
						}
						for range 2 {
							a.sync(t, book)
						}
						a.assertDetail(t, id, key, value)
					}
					if scenario != "pull" {
						var after models.ContactSubscriptionState
						if err := a.db.First(&after, previous.ID).Error; err != nil {
							t.Fatal(err)
						}
						if !after.UpdatedAt.Equal(previous.UpdatedAt) || after.DistantEtag != previous.DistantEtag {
							t.Errorf("filtered %s advanced accepted revision", key)
						}
					}
				}
				if scenario != "pull" {
					var state models.ContactSubscriptionState
					if err := a.db.Where("contact_id=?", id).Find(&state).Error; err != nil {
						t.Fatal(err)
					}
					if state.PushRequested || state.CardDigest != "" || (scenario == "create" && state.DistantEtag != "") {
						t.Errorf("acknowledged filtered %s, pending=%t tag=%q", key, state.PushRequested, state.DistantEtag)
					}
					if scenario == "hidden-delete" {
						return
					}
					if scenario == "update" {
						b.rename(t, id, "Ash")
						a.sync(t, book)
						a.assertDetail(t, id, key, value)
					}
				}
				b.syncFields(t, detail.field)
				a.sync(t, book)
				a.rename(t, id, "Cedar")
				b.assertDetail(t, id, key, value)
				b.setDetail(t, id, key, "")
				for range 2 {
					a.sync(t, book)
				}
				a.assertDetail(t, id, key, "")
				if a.count(t) != 1 || b.count(t) != 1 {
					t.Error("unexpected contact count")
				}
			})
		}
	}
}

func TestCardDAVPeerDisplayFallback(t *testing.T) {
	for _, path := range []string{"push", "pull", "lost"} {
		for _, given := range []string{"", "Unknown"} {
			t.Run(path+"/given="+given, func(t *testing.T) {
				a, b := startAddressBookPeer(t, false), startAddressBookPeer(t, path == "lost")
				c, err := services.NewContactService(a.db).CreateContact(a.vault, a.user, dto.CreateContactRequest{FirstName: given, Nickname: "Maple"})
				if err != nil {
					t.Fatal(err)
				}
				reverse := b.subscribe(t, a, services.SyncWayBoth)
				if path == "pull" {
					b.sync(t, reverse)
				} else {
					book := a.subscribe(t, b, services.SyncWayBoth)
					a.push.PushContactChange(c.ID, a.vault)
					if path == "lost" {
						a.sync(t, book)
					}
				}
				check := func(p *addressBookPeer) {
					t.Helper()
					var row models.Contact
					if err := p.db.First(&row, "id=?", c.ID).Error; err != nil {
						t.Fatal(err)
					}
					if (given == "" && row.FirstName != nil) || (given != "" && (row.FirstName == nil || *row.FirstName != given)) || row.LastName != nil || row.Nickname == nil || *row.Nickname != "Maple" {
						t.Errorf("unexpected saved names N=%q nickname=%q", p.contactCard(t, c.ID).Value("N"), p.contactCard(t, c.ID).Value("NICKNAME"))
					}
					if p.contactCard(t, c.ID).Value("FN") != "Unknown" || p.count(t) != 1 {
						t.Error("display or contact count changed")
					}
				}
				check(b)
				b.setDetail(t, c.ID, "TEL", "5550102")
				b.push.PushContactChange(c.ID, b.vault)
				b.sync(t, reverse)
				check(a)
				check(b)
				a.assertDetail(t, c.ID, "TEL", "5550102")
				if a.puts.Load() != 1 || b.puts.Load() > 1 {
					t.Errorf("PUT counts %d/%d", a.puts.Load(), b.puts.Load())
				}
			})
		}
	}
}

// A failed reverse mapping must roll back the contact as well. Recovery
// starts with a fresh sync worker and must not create a duplicate on replay.
func TestCardDAVPeerDetailRollback(t *testing.T) {
	a, b := startAddressBookPeer(t, false), startAddressBookPeer(t, false)
	id := a.create(t)
	a.setDetail(t, id, "TEL", "5550101")
	book := a.subscribe(t, b, services.SyncWayBoth)
	b.subscribe(t, a, services.SyncWayPush)
	var interrupted atomic.Bool
	if err := b.db.Callback().Create().Before("gorm:create").Register("test:peer_receipt", func(tx *gorm.DB) {
		if tx.Statement.Table == "contact_subscription_states" && interrupted.CompareAndSwap(false, true) {
			tx.AddError(errors.New("reverse mapping unavailable"))
		}
	}); err != nil {
		t.Fatal(err)
	}
	a.push.PushContactChange(id, a.vault)
	var rows int64
	if err := b.db.Model(&models.ContactSubscriptionState{}).Count(&rows).Error; err != nil {
		t.Fatal(err)
	}
	if !interrupted.Load() || b.count(t) != 0 || rows != 0 || b.puts.Load() != 1 {
		t.Fatalf("incomplete rollback: contacts=%d receipts=%d PUT=%d", b.count(t), rows, b.puts.Load())
	}
	for range 2 {
		a.sync(t, book)
	}
	b.assertDetail(t, id, "TEL", "5550101")
	if err := b.db.Model(&models.ContactSubscriptionState{}).Where("contact_id=?", id).Count(&rows).Error; err != nil {
		t.Fatal(err)
	}
	if rows != 1 || b.count(t) != 1 || b.puts.Load() != 2 || a.puts.Load() != 0 {
		t.Fatalf("unexpected recovery: contacts=%d receipts=%d PUT=%d/%d", b.count(t), rows, b.puts.Load(), a.puts.Load())
	}
}

// A device can edit a pulled contact by sending its GET representation back.
// A real FN-only name with the same spelling remains valid.
func TestCardDAVDeviceDisplayFallback(t *testing.T) {
	p := startAddressBookPeer(t, false)
	c, err := services.NewContactService(p.db).CreateContact(p.vault, p.user, dto.CreateContactRequest{Nickname: "Maple"})
	if err != nil {
		t.Fatal(err)
	}
	endpoint := p.server.URL + p.path + c.ID + ".vcf"
	request := func(method string, body io.Reader) *http.Response {
		t.Helper()
		req, err := http.NewRequest(method, endpoint, body)
		if err != nil {
			t.Fatal(err)
		}
		req.SetBasicAuth(p.email, p.password)
		req.Header.Set("Content-Type", "text/vcard")
		res, err := p.server.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		if res.StatusCode/100 != 2 {
			res.Body.Close()
			t.Fatalf("%s status=%d", method, res.StatusCode)
		}
		return res
	}
	res := request("GET", nil)
	card, err := vcard.NewDecoder(res.Body).Decode()
	res.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if card.Value("N") != ";;;;" || card.Value("FN") != "Unknown" {
		t.Fatal("unexpected representation")
	}
	card.SetValue("TEL", "5550103")
	for _, explicit := range []bool{false, true} {
		if explicit {
			delete(card, "N")
		}
		var body bytes.Buffer
		if err := vcard.NewEncoder(&body).Encode(card); err != nil {
			t.Fatal(err)
		}
		request("PUT", &body).Body.Close()
		p.assertDetail(t, c.ID, "TEL", "5550103")
		var row models.Contact
		if err := p.db.First(&row, "id=?", c.ID).Error; err != nil {
			t.Fatal(err)
		}
		if row.Nickname == nil || *row.Nickname != "Maple" || !explicit && row.FirstName != nil || explicit && (row.FirstName == nil || *row.FirstName != "Unknown") {
			t.Errorf("explicit FN=%t persisted N=%q", explicit, p.contactCard(t, c.ID).Value("N"))
		}
	}
}
