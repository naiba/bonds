package services

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/emersion/go-vcard"
	"github.com/emersion/go-webdav/carddav"
	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
)

func TestDavWireReceipt(t *testing.T) {
	for name, note := range map[string]string{"crlf": "a\r\nb", "cr": "a\rb", "lf": "a\nb", "independent": "a\r\nb"} {
		t.Run(name, func(t *testing.T) {
			syncer, books, cards, vault, user, _ := setupDavSyncTest(t)
			db := syncer.db
			id := createPublishedBirthday(t, db, vault, user)
			checkDavPublication(t, db.Model(&models.Contact{}).Where("id=?", id).UpdateColumn("description", note).Error)
			book := createPushSubscription(t, books, vault, user, SyncWayPush)
			_, err := books.Update(book.ID, vault, dto.UpdateDavSubscriptionRequest{AddressBookPath: "/people/"})
			checkDavPublication(t, err)
			var remote carddav.AddressObject
			puts, gets := 0, 0
			client := &mockCardDAVClient{}
			client.putAddrObjFn = func(ctx context.Context, path string, c vcard.Card) (*carddav.AddressObject, error) {
				puts++
				var wire strings.Builder
				checkDavPublication(t, vcard.NewEncoder(&wire).Encode(c))
				accepted, err := vcard.NewDecoder(strings.NewReader(wire.String())).Decode()
				checkDavPublication(t, err)
				if accepted.Value("NOTE") != "a\nb" {
					t.Fatalf("sent note %q", accepted.Value("NOTE"))
				}
				if name == "independent" {
					accepted.SetValue("NOTE", "changed")
				}
				remote = carddav.AddressObject{Path: path, ETag: "received", Card: accepted}
				ctx.Value(davConditionKey{}).(*davWriteCondition).sent = true
				return nil, errors.New("lost receipt")
			}
			client.getAddrObjFn = func(ctx context.Context, path string) (*carddav.AddressObject, error) { gets++; return &remote, nil }
			factory := &mockCardDAVClientFactory{client: client}
			push := NewDavPushService(db, books, cards)
			push.SetClientFactory(factory)
			push.PushContactChange(id, vault)
			var staged models.ContactSubscriptionState
			checkDavPublication(t, db.First(&staged, "contact_id=?", id).Error)
			if matchesDavCard(staged.CardDigest, remote.Card) != (name != "independent") {
				t.Errorf("wire match=%v", matchesDavCard(staged.CardDigest, remote.Card))
			}
			syncer.SetClientFactory(factory)
			for range 2 {
				_, err := syncer.SyncSubscription(t.Context(), book.ID, vault)
				checkDavPublication(t, err)
			}
			var final models.ContactSubscriptionState
			checkDavPublication(t, db.Find(&final, "contact_id=?", id).Error)
			if puts != 1 || gets < 1 || final.PushRequested || name != "independent" && (final.PendingCreate || final.DistantEtag != "received") || name == "independent" && final.DistantEtag == "received" {
				t.Fatalf("puts=%d gets=%d state=%+v", puts, gets, final)
			}
		})
	}
}

func TestDavAssignedUIDAfterPush(t *testing.T) {
	syncer, books, cards, vault, user, _ := setupDavSyncTest(t)
	db := syncer.db
	id := createPublishedBirthday(t, db, vault, user)
	book := createPushSubscription(t, books, vault, user, SyncWayBoth)
	_, err := books.Update(book.ID, vault, dto.UpdateDavSubscriptionRequest{AddressBookPath: "/people/"})
	checkDavPublication(t, err)
	remote := carddav.AddressObject{Path: "/people/assigned.vcf", ETag: "accepted"}
	var puts int
	client := &mockCardDAVClient{}
	client.putAddrObjFn = func(ctx context.Context, path string, c vcard.Card) (*carddav.AddressObject, error) {
		puts++
		if puts > 1 && (path != remote.Path || c.Value("UID") != "assigned") {
			t.Errorf("update to %s as %s", path, c.Value("UID"))
		}
		remote.Card = c
		remote.Card.SetValue("UID", "assigned")
		return &carddav.AddressObject{Path: remote.Path, ETag: remote.ETag}, nil
	}
	client.queryFn = func(context.Context, string, *carddav.AddressBookQuery) ([]carddav.AddressObject, error) {
		return []carddav.AddressObject{remote}, nil
	}
	factory := &mockCardDAVClientFactory{client: client}
	syncer.SetClientFactory(factory)
	push := NewDavPushService(db, books, cards)
	push.SetClientFactory(factory)
	push.PushContactChange(id, vault)
	for range 2 {
		result, err := syncer.SyncSubscription(t.Context(), book.ID, vault)
		checkDavPublication(t, err)
		if result.Skipped != 1 || result.Created+result.Errors+result.Updated != 0 {
			t.Fatalf("confirmed pull %+v", result)
		}
		assertPublishedBirthday(t, db, id, book.ID, remote.Path, remote.ETag)
	}
	editPublishedBirthday(t, db, id, vault, 11)
	push.PushContactChange(id, vault)
	if puts != 2 {
		t.Fatalf("puts=%d", puts)
	}
	remote.ETag = "replacement"
	remote.Card.SetValue("UID", "different")
	result, err := syncer.SyncSubscription(t.Context(), book.ID, vault)
	checkDavPublication(t, err)
	if result.Created != 1 || result.Errors != 0 {
		t.Fatalf("real replacement %+v", result)
	}
}
