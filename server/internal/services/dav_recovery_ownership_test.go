package services

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-vcard"
	"github.com/emersion/go-webdav/carddav"
	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
	"gorm.io/gorm"
)

func TestDavRejectedWithdrawal(t *testing.T) {
	for _, mode := range []string{"renamed", "same_path", "strong_readback", "delete_destination"} {
		t.Run(mode, func(t *testing.T) {
			pull, books, cards, src, user, account := setupDavSyncTest(t)
			db := pull.db
			id := createPublishedBirthday(t, db, src, user)
			dest, err := NewVaultService(db).CreateVault(account, user, dto.CreateVaultRequest{Name: "Destination"}, "en")
			checkDavPublication(t, err)
			way := uint8(SyncWayBoth)
			if mode == "delete_destination" {
				way = SyncWayPush
			}
			book := createPushSubscription(t, books, src, user, way)
			_, err = books.Update(book.ID, src, dto.UpdateDavSubscriptionRequest{AddressBookPath: "/people/"})
			checkDavPublication(t, err)
			path := "/people/" + id + ".vcf"
			checkDavPublication(t, upsertContactSubscriptionState(db, id, book.ID, path, "published"))
			remote := carddav.AddressObject{Path: path, Card: makeVCard("River", "", id)}
			remote.Card.SetValue("BDAY", "19920408")
			calls, removed := 0, 0
			client := &mockCardDAVClient{}
			client.queryFn = func(context.Context, string, *carddav.AddressBookQuery) ([]carddav.AddressObject, error) {
				return []carddav.AddressObject{remote}, nil
			}
			client.getAddrObjFn = func(ctx context.Context, p string) (*carddav.AddressObject, error) {
				if p != remote.Path {
					ctx.Value(davConditionKey{}).(*davWriteCondition).status = 404
					return nil, errors.New("missing")
				}
				return &remote, nil
			}
			client.removeAllFn = func(ctx context.Context, p string) error {
				calls++
				if mode == "delete_destination" && calls == 1 {
					return errors.New("offline")
				}
				if p != remote.Path || ctx.Value(davConditionKey{}).(*davWriteCondition).etag != remote.ETag {
					t.Error("wrong conditional DELETE")
				}
				removed++
				return nil
			}
			factory := &mockCardDAVClientFactory{client: client}
			pull.SetClientFactory(factory)
			push := NewDavPushService(db, books, cards)
			push.SetClientFactory(factory)
			if mode != "delete_destination" {
				checkDavPublication(t, books.UpdateSyncStatus(&models.AddressBookSubscription{ID: book.ID}, nil, time.Now().Add(-time.Hour)))
				editPublishedBirthday(t, db, id, src, 11)
				for i := range 3 {
					if i == 2 && mode == "strong_readback" {
						remote.ETag = "independent"
					}
					result, err := pull.SyncSubscription(context.Background(), book.ID, src)
					checkDavPublication(t, err)
					if result.Skipped != 1 || result.Errors != 0 {
						t.Fatalf("pull %d: %+v", i, result)
					}
				}
				var date models.ContactImportantDate
				checkDavPublication(t, db.First(&date, "contact_id = ?", id).Error)
				if *date.Day != 11 {
					t.Fatal("lost local winner")
				}
				remote.ETag = "independent"
				if mode == "renamed" {
					remote.Path = "/people/moved.vcf"
				}
			} else {
				remote.ETag = "published"
				remote.Card.SetValue("BDAY", "19920409")
			}
			move := NewContactMoveService(db)
			move.SetDavPushService(push)
			_, err = move.Move(id, src, dest.ID, user)
			checkDavPublication(t, err)
			if mode != "delete_destination" {
				if calls != 0 || removed != 0 {
					t.Errorf("DELETE calls=%d removed=%d for independent edit", calls, removed)
				}
				return
			}
			if calls != 1 || removed != 0 {
				t.Fatal("expected interrupted DELETE")
			}
			target := createPushSubscription(t, books, dest.ID, user, SyncWayPush)
			mapping := models.ContactSubscriptionState{AddressBookSubscriptionID: target.ID, ContactID: id, PushAttemptID: "rejected"}
			checkDavPublication(t, db.Create(&mapping).Error)
			checkDavPublication(t, db.Create(&models.DavPutRejection{StateID: mapping.ID, AttemptID: mapping.PushAttemptID}).Error)
			checkDavPublication(t, NewVaultService(db).DeleteVault(dest.ID))
			var pending []models.ContactSubscriptionState
			checkDavPublication(t, db.Find(&pending).Error)
			if len(pending) != 1 || pending[0].AddressBookSubscriptionID != book.ID || pending[0].RetiringUID == nil {
				t.Errorf("source withdrawal missing, pending=%d", len(pending))
			}
			for range 2 {
				_, err = pull.SyncSubscription(context.Background(), book.ID, src)
				checkDavPublication(t, err)
			}
			if calls != 2 || removed != 1 {
				t.Errorf("DELETE calls=%d removed=%d", calls, removed)
			}
			for _, model := range []any{&models.ContactSubscriptionState{}, &models.DavPutRejection{}} {
				var count int64
				checkDavPublication(t, db.Model(model).Count(&count).Error)
				if count != 0 {
					t.Errorf("%T: %d orphan rows", model, count)
				}
			}
		})
	}
}

func TestDavRecoveryCancellation(t *testing.T) {
	for _, mode := range []string{"put", "delete"} {
		t.Run(mode, func(t *testing.T) {
			pull, books, _, src, user, _ := setupDavSyncTest(t)
			db := pull.db
			book := createPushSubscription(t, books, src, user, SyncWayPush)
			_, err := books.Update(book.ID, src, dto.UpdateDavSubscriptionRequest{AddressBookPath: "/people/"})
			checkDavPublication(t, err)
			objects := map[string]carddav.AddressObject{}
			for range 2 {
				id := createPublishedBirthday(t, db, src, user)
				path := "/people/" + id + ".vcf"
				row := models.ContactSubscriptionState{ContactID: id, AddressBookSubscriptionID: book.ID, DistantURI: path, DistantEtag: "initial", PushRequested: true}
				if mode == "delete" {
					row.RetiringUID = &id
					row.PushRequested = false
				}
				checkDavPublication(t, db.Create(&row).Error)
				objects[path] = carddav.AddressObject{Path: path, ETag: "initial", Card: makeVCard("River", "", id)}
			}
			client := &mockCardDAVClient{}
			pull.SetClientFactory(&mockCardDAVClientFactory{client: client})
			parent, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			calls := 0
			completed := map[string]int{}
			republished := map[string]int{}
			attempt := func(ctx context.Context, path string) error {
				calls++
				if calls == 1 {
					deadline, _ := ctx.Deadline()
					limit, _ := parent.Deadline()
					cancel()
					if ctx.Err() == nil || deadline.After(limit) {
						t.Errorf("detached %s request", mode)
					}
					return context.Canceled
				}
				completed[path]++
				return nil
			}
			client.getAddrObjFn = func(ctx context.Context, path string) (*carddav.AddressObject, error) {
				obj := objects[path]
				return &obj, nil
			}
			client.putAddrObjFn = func(ctx context.Context, path string, card vcard.Card) (*carddav.AddressObject, error) {
				ctx.Value(davConditionKey{}).(*davWriteCondition).sent = true
				// Both contacts are back in the book. The old version must
				// be withdrawn once before publishing the current one.
				if mode == "delete" {
					if completed[path] != 1 {
						t.Error("publication before withdrawal")
					}
					republished[path]++
				} else if err := attempt(ctx, path); err != nil {
					return nil, err
				}
				return &carddav.AddressObject{Path: path, Card: card, ETag: "confirmed"}, nil
			}
			client.removeAllFn = func(ctx context.Context, path string) error {
				if mode != "delete" {
					t.Error("unexpected withdrawal")
				}
				return attempt(ctx, path)
			}
			_, err = pull.syncSubscription(parent, book.ID, src, true)
			if !errors.Is(err, context.Canceled) || calls != 1 {
				t.Errorf("canceled after first request: calls=%d err=%v", calls, err)
			}
			var pending []models.ContactSubscriptionState
			checkDavPublication(t, db.Find(&pending).Error)
			if len(pending) != 2 || pending[0].ScheduledAttempts+pending[1].ScheduledAttempts != 1 || pending[0].PushLeaseUntil != nil || pending[1].PushLeaseUntil != nil {
				t.Errorf("pending after cancellation=%d, expected two available and only one attempted", len(pending))
			}
			for range 2 {
				_, err = pull.SyncSubscription(context.Background(), book.ID, src)
				checkDavPublication(t, err)
			}
			for path := range objects {
				if mode == "delete" && republished[path] != 1 {
					t.Errorf("republished %d times", republished[path])
				}
				if completed[path] != 1 {
					t.Errorf("%s completed %d times", mode, completed[path])
				}
			}
			var remaining int64
			checkDavPublication(t, db.Model(&models.ContactSubscriptionState{}).Where("retiring_uid IS NOT NULL OR push_requested OR push_lease_until IS NOT NULL").Count(&remaining).Error)
			if remaining != 0 {
				t.Errorf("unfinished requests=%d", remaining)
			}
		})
	}
}

func TestVaultDeletionDuringBirthdayPublication(t *testing.T) {
	pull, books, cards, vault, user, _ := setupDavSyncTest(t)
	db := pull.db
	if db.Dialector.Name() != "postgres" {
		t.Skip("requires PostgreSQL row locks")
	}
	id := createPublishedBirthday(t, db, vault, user)
	createPushSubscription(t, books, vault, user, SyncWayBoth)
	var date models.ContactImportantDate
	checkDavPublication(t, db.First(&date, "contact_id=?", id).Error)
	svc := NewImportantDateService(db)
	push := NewDavPushService(db, books, cards)
	push.SetClientFactory(&mockCardDAVClientFactory{client: &mockCardDAVClient{}})
	svc.SetDavPushService(push)
	done := make(chan error, 1)
	started := false
	// Pause after the cascade owns the contact. The editor must wait on
	// the book without preventing the cascade from finishing.
	checkDavPublication(t, db.Callback().Query().After("gorm:query").Register("test:publish_during_cascade", func(tx *gorm.DB) {
		if tx.Statement.Table != "contacts" || !strings.Contains(tx.Statement.SQL.String(), "NOWAIT") || started {
			return
		}
		started = true
		var pid int
		if err := tx.Session(&gorm.Session{NewDB: true}).Raw("SELECT pg_backend_pid()").Scan(&pid).Error; err != nil {
			tx.AddError(err)
			return
		}
		go func() {
			_, err := svc.Update(date.ID, id, vault, dto.UpdateImportantDateRequest{Label: date.Label, ContactImportantDateTypeID: date.ContactImportantDateTypeID, DatePrecision: "full", CalendarType: "gregorian", Year: date.Year, Month: date.Month, Day: new(11), RemindMe: new(true)})
			done <- err
		}()
		if err := waitForReminderLockConflict(db, pid); err != nil {
			tx.AddError(err)
		}
	}))
	err := NewVaultService(db).DeleteVault(vault)
	if !started {
		t.Fatalf("contact lock not reached: %v", err)
	}
	editErr := <-done
	if err != nil || !(errors.Is(editErr, ErrImportantDateNotFound) || errors.Is(editErr, ErrContactNotFound)) {
		t.Fatalf("cascade=%v subsequent edit=%v", err, editErr)
	}
	for _, m := range []any{&models.Vault{}, &models.Contact{}, &models.AddressBookSubscription{}, &models.ContactSubscriptionState{}, &models.ContactReminder{}} {
		var count int64
		checkDavPublication(t, db.Unscoped().Model(m).Count(&count).Error)
		if count != 0 {
			t.Errorf("%T: %d remaining", m, count)
		}
	}
}
