package services

import (
	"errors"
	"strings"
	"testing"

	"github.com/naiba/bonds/internal/database"
	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
	"github.com/naiba/bonds/internal/testutil"
	"gorm.io/gorm"
)

func TestContactEditHistoryDeletion(t *testing.T) {
	for _, mode := range []string{"upgraded-vault", "upgraded-account", "upgraded-admin", "rollback", "fresh", "fresh-account", "fresh-admin", "current", "current-account", "current-admin"} {
		t.Run(mode, func(t *testing.T) {
			var db *gorm.DB
			if strings.HasPrefix(mode, "current") {
				db = testutil.SetupTestDB(t)
			} else {
				db = testutil.SetupTestDBWithFKConstraints(t)
				if !strings.HasPrefix(mode, "fresh") {
					checkDavPublication(t, db.Migrator().DropTable(&models.ContactEditOrder{}, &models.ContactProfileSubmission{}))
					checkDavPublication(t, database.AutoMigrate(db))
					for _, table := range []string{"contact_profile_submissions", "contact_edit_orders"} {
						var count int64
						checkDavPublication(t, db.Raw("SELECT COUNT(*) FROM pragma_foreign_key_list(?)", table).Scan(&count).Error)
						if count != 0 {
							t.Fatalf("expected upgraded table %s without a foreign key", table)
						}
					}
				}
			}
			svc := NewContactService(db)
			seed := func(email string) (models.User, string, string) {
				owner := createCalendarTestOwner(t, db, email)
				vault, err := NewVaultService(db).CreateVault(owner.AccountID, owner.ID, dto.CreateVaultRequest{Name: "Garden"}, "en")
				checkDavPublication(t, err)
				c, err := svc.CreateContact(vault.ID, owner.ID, dto.CreateContactRequest{FirstName: "Iris"})
				checkDavPublication(t, err)
				key, err := svc.PrepareProfileSubmission(c.ID, vault.ID, owner.ID, "")
				checkDavPublication(t, err)
				_, err = svc.UpdateContact(c.ID, vault.ID, owner.ID, dto.UpdateContactRequest{FirstName: "Rose", SubmissionID: key.SubmissionID})
				checkDavPublication(t, err)
				return owner, vault.ID, c.ID
			}
			owner, vault, id := seed("garden@example.test")
			admin, _, other := seed("other@example.test")
			counts := func(id string) [3]int64 {
				var rows [3]int64
				checkDavPublication(t, db.Unscoped().Model(&models.Contact{}).Where("id=?", id).Count(&rows[0]).Error)
				checkDavPublication(t, db.Model(&models.ContactProfileSubmission{}).Where("contact_id=? AND request_digest IS NOT NULL", id).Count(&rows[1]).Error)
				checkDavPublication(t, db.Model(&models.ContactEditOrder{}).Where("contact_id=?", id).Count(&rows[2]).Error)
				return rows
			}
			before := counts(id)
			if before[0] != 1 || before[1] != 1 || before[2] == 0 || counts(other) != before {
				t.Fatal(before)
			}
			checkDavPublication(t, svc.DeleteContact(id, vault))
			remove := func() error {
				switch mode {
				case "upgraded-account", "fresh-account", "current-account":
					return NewAccountCancelService(db).Cancel(owner.ID, owner.AccountID, "")
				case "upgraded-admin", "fresh-admin", "current-admin":
					return NewAdminService(db, t.TempDir()).DeleteUser(admin.ID, owner.ID)
				}
				return NewVaultService(db).DeleteVault(vault)
			}
			if mode == "rollback" {
				blocked := errors.New("order removal failed")
				checkDavPublication(t, db.Callback().Delete().Before("gorm:delete").Register("delete:order", func(tx *gorm.DB) {
					if tx.Statement.Table == "contact_edit_orders" {
						tx.AddError(blocked)
					}
				}))
				err := remove()
				checkDavPublication(t, db.Callback().Delete().Remove("delete:order"))
				if !errors.Is(err, blocked) || counts(id) != before || counts(other) != before {
					t.Fatalf("incomplete rollback: %v %v", err, counts(id))
				}
			}
			checkDavPublication(t, remove())
			if got := counts(id); got != [3]int64{} || counts(other) != before {
				t.Fatalf("contact, receipts, orders: deleted=%v other=%v", got, counts(other))
			}
			t.Logf("contact/receipts/orders %v -> zero; other unchanged", before)
		})
	}
}
