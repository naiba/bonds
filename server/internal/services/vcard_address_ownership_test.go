package services

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Each test starts with one list separator and one literal comma. A device
// changes the first comma to literal text, without changing any visible text.
func TestAddressHistoryDuringCardSync(t *testing.T) {
	for _, phase := range []string{"late-edit", "late-delete", "city-only", "before-count", "after-count", "lost-binding"} {
		t.Run(phase, func(t *testing.T) {
			_, _, cards, vault, user, account := setupDavSyncTest(t)
			db := cards.db
			if phase != "lost-binding" && db.Dialector.Name() != "postgres" {
				t.Skip("requires PostgreSQL read committed row locks")
			}
			check := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			id := importStructuredCard(t, cards, vault, user, "A,B")
			var link models.ContactAddress
			check(db.First(&link, "contact_id=?", id).Error)
			shared := phase != "city-only"
			other := models.Contact{VaultID: vault, FirstName: new("Other")}
			if shared {
				check(db.Create(&other).Error)
				check(db.Create(&models.ContactAddress{ContactID: other.ID, AddressID: link.AddressID}).Error)
			}
			card, err := cards.ExportContactToVCard(id, vault)
			check(err)
			card.Get("ADR").SetListSeparators(nil)
			syncCard := func(tx *gorm.DB) error {
				_, _, err := cards.UpsertContactFromVCard(tx, card, vault, user, account, id, "/people/a.vcf", "edit", nil)
				return err
			}
			service := NewAddressService(db)
			remove := func() error { return service.DeleteHistory(link.AddressID, link.ID, id, vault) }
			assertState := func(changed bool) {
				t.Helper()
				want := ";;East,West\\,Side;City;;;"
				if changed {
					want = ";;East\\,West\\,Side;City;;;"
					if !shared {
						want = ";;East\\,West\\,Side;Next;;;"
					}
				}
				got := structuredExport(t, cards, vault, id)
				if !strings.Contains(got, want) || strings.Count(got, "ADR") != 1 {
					t.Errorf("owner want %q got %q", want, got)
				}
				if shared {
					outside := structuredExport(t, cards, vault, other.ID)
					if !strings.Contains(outside, ";;East,West\\,Side;City;;;") {
						t.Errorf("other owner's address changed: %q", outside)
					}
				}
				var binding models.ContactAddress
				var orphans int64
				check(db.Model(&models.Address{}).Where("vault_id=? AND NOT EXISTS (SELECT 1 FROM contact_address WHERE address_id=addresses.id)", vault).Count(&orphans).Error)
				err := db.First(&binding, "id=? AND contact_id=?", link.ID, id).Error
				t.Logf("split=%v orphans=%d association=%v", binding.AddressID != link.AddressID, orphans, err)
				if err != nil || (binding.AddressID != link.AddressID) != (changed && shared) || orphans != 0 {
					t.Error("lost, misdirected or orphaned address")
				}
			}
			if phase == "lost-binding" {
				interrupt := true
				check(db.Callback().Update().Before("gorm:update").Register("address:lose_binding", func(tx *gorm.DB) {
					if interrupt && tx.Statement.Table == "contact_address" {
						interrupt = false
						tx.Statement.AddClause(clause.Where{Exprs: []clause.Expression{clause.Expr{SQL: "1=0"}}})
					}
				}))
				err := CalendarWriteTransaction(db, syncCard)
				if interrupt || !errors.Is(err, ErrAddressNotFound) {
					t.Errorf("zero-row rebind: %v", err)
				}
				assertState(false)
				for range 2 {
					check(CalendarWriteTransaction(db, syncCard))
					assertState(true)
				}
				return
			}
			tx := db.Begin()
			check(tx.Error)
			defer tx.Rollback()
			var pid int
			check(tx.Raw("SELECT pg_backend_pid()").Scan(&pid).Error)
			done := make(chan error, 1)
			started := false
			if phase == "before-count" || phase == "after-count" {
				// Observe a confirmed wait, or let a missing lock expose a committed
				// deletion before the device uses the association it read.
				race := func(q *gorm.DB) {
					if _, count := q.Statement.Dest.(*int64); !count || q.Statement.Table != "contact_address" || started {
						return
					}
					started = true
					go func() { done <- remove() }()
					if err := awaitAddressDeletion(db, pid, done); err != nil {
						q.AddError(err)
					}
				}
				callback := db.Callback().Query().Before("gorm:query")
				if phase == "after-count" {
					callback = db.Callback().Query().After("gorm:after_query")
				}
				check(callback.Register("address:concurrent_delete", race))
				check(syncCard(tx))
				if !started {
					t.Fatal("did not reach association count")
				}
			} else {
				check(syncCard(tx))
				go func() {
					if phase == "late-delete" {
						done <- remove()
						return
					}
					_, err := service.UpdateHistory(link.AddressID, link.ID, id, vault, dto.UpdateAddressRequest{Line1: "East,West,Side", City: "Next"})
					done <- err
				}()
				check(waitForReminderLockConflict(db, pid))
			}
			check(tx.Commit().Error)
			err = <-done
			t.Logf("local write result=%v", err)
			if shared && !errors.Is(err, ErrAddressNotFound) || !shared && err != nil {
				t.Errorf("unexpected local write result: %v", err)
			}
			assertState(true)
		})
	}
}

// Another owner has a different parent lock. Losing the last two references
// concurrently must not leave the old address behind in the source vault.
func TestSharedAddressLastReferences(t *testing.T) {
	for _, op := range []string{"move", "delete"} {
		t.Run(op, func(t *testing.T) {
			mover, other, src, dst, user := setupContactMoveTest(t)
			db := mover.db
			if db.Dialector.Name() != "postgres" {
				t.Skip("requires PostgreSQL row locks")
			}
			cards := NewVCardService(db)
			id := importStructuredCard(t, cards, src, user, "A,B")
			check := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			var link models.ContactAddress
			check(db.First(&link, "contact_id=?", id).Error)
			check(db.Create(&models.ContactAddress{ContactID: other, AddressID: link.AddressID}).Error)
			tx := db.Begin()
			check(tx.Error)
			defer tx.Rollback()
			var pid int
			check(tx.Raw("SELECT pg_backend_pid()").Scan(&pid).Error)
			if op == "move" {
				_, err := NewContactMoveService(tx).Move(id, src, dst, user)
				check(err)
			} else {
				check(NewAddressService(tx).Delete(link.AddressID, id, src))
			}
			done := make(chan error, 1)
			go func() { done <- NewAddressService(db).Delete(link.AddressID, other, src) }()
			check(awaitAddressDeletion(db, pid, done))
			check(tx.Commit().Error)
			check(<-done)
			var old int64
			check(db.Model(&models.Address{}).Where("vault_id=?", src).Count(&old).Error)
			t.Logf("addresses left in source=%d", old)
			if old != 0 {
				t.Error("last references removed but shared address left behind")
			}
			if op == "move" && !strings.Contains(structuredExport(t, cards, dst, id), ";;East,West\\,Side;City;;;") {
				t.Error("moved address lost")
			}
		})
	}
}

func awaitAddressDeletion(db *gorm.DB, pid int, done chan error) error {
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case err := <-done:
			done <- err
			return nil
		default:
		}
		var waiting bool
		if err := db.Raw("SELECT EXISTS(SELECT 1 FROM pg_stat_activity WHERE ? = ANY(pg_blocking_pids(pid)))", pid).Scan(&waiting).Error; err != nil {
			return err
		}
		if waiting {
			return nil
		}
		time.Sleep(time.Millisecond)
	}
	return errors.New("could not establish delete order")
}
