package services

import (
	"errors"
	"testing"
	"time"

	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
	"github.com/naiba/bonds/internal/testutil"
	"gorm.io/gorm"
)

func setupRecipientDeletion(t *testing.T) *gorm.DB {
	t.Helper()
	db := testutil.SetupTestDB(t)
	if db.Dialector.Name() != "postgres" {
		t.Skip("requires PostgreSQL row locks")
	}
	// Retain the production foreign keys along the delivery chain.
	db.DisableForeignKeyConstraintWhenMigrating = false
	if err := db.AutoMigrate(&models.UserNotificationChannel{}, &models.UserNotificationSent{}, &models.ContactReminderScheduled{}); err != nil {
		t.Fatal(err)
	}
	return db
}

func createRecipientReminder(t *testing.T, db *gorm.DB, accountID, userID string) models.ContactReminder {
	t.Helper()
	vault := models.Vault{AccountID: accountID, Name: "Shared"}
	if err := db.Create(&vault).Error; err != nil {
		t.Fatal(err)
	}
	contact := models.Contact{VaultID: vault.ID}
	if err := db.Create(&contact).Error; err != nil {
		t.Fatal(err)
	}
	reminder := models.ContactReminder{ContactID: contact.ID, Label: "Birthday", Type: "recurring_year", Audience: models.ReminderAudienceSelectedUsers}
	for _, row := range []any{&models.UserVault{UserID: userID, VaultID: vault.ID, Permission: models.PermissionManager}, &reminder} {
		if err := db.Create(row).Error; err != nil {
			t.Fatal(err)
		}
	}
	return reminder
}

func TestNotificationEditDuringRecipientDeletion(t *testing.T) {
	for _, path := range []string{"admin_account", "admin_member", "managed_member", "cancel_account"} {
		t.Run(path, func(t *testing.T) {
			db := setupRecipientDeletion(t)
			shared := path == "admin_member" || path == "managed_member"
			home, retained := models.Account{}, models.Account{}
			for _, account := range []*models.Account{&home, &retained} {
				if err := db.Create(account).Error; err != nil {
					t.Fatal(err)
				}
			}
			actor := createTestUser(t, db, retained.ID, "manager@example.com")
			if shared {
				if err := db.Create(&models.AccountMembership{AccountID: home.ID, UserID: actor.ID, IsAdmin: true}).Error; err != nil {
					t.Fatal(err)
				}
			}
			user := models.User{AccountID: home.ID, Email: "recipient@example.com", IsAccountAdministrator: !shared}
			if err := db.Create(&user).Error; err != nil {
				t.Fatal(err)
			}
			if err := db.Create(&models.AccountMembership{AccountID: home.ID, UserID: user.ID, IsAdmin: !shared}).Error; err != nil {
				t.Fatal(err)
			}
			channel := models.UserNotificationChannel{UserID: &user.ID, Type: "email", Content: user.Email}
			other := models.UserNotificationChannel{UserID: &actor.ID, Type: "email", Content: actor.Email}
			// The old vault survives. No current vault membership or reminder
			// deletion can incidentally take the recipient lock for us.
			reminder := createRecipientReminder(t, db, retained.ID, actor.ID)
			for _, row := range []any{&channel, &other} {
				if err := db.Create(row).Error; err != nil {
					t.Fatal(err)
				}
			}
			now := time.Now().UTC()
			for _, row := range []any{
				&models.ContactReminderSelectedUser{ContactReminderID: reminder.ID, UserID: user.ID},
				&models.ContactReminderSelectedUser{ContactReminderID: reminder.ID, UserID: actor.ID},
				&models.ContactReminderStart{ContactReminderID: reminder.ID, UserID: user.ID, StartDate: "2026-01-01"},
				&models.ContactReminderScheduled{ContactReminderID: reminder.ID, UserNotificationChannelID: channel.ID, ScheduledAt: now, TriggeredAt: &now},
				&models.ContactReminderScheduled{ContactReminderID: reminder.ID, UserNotificationChannelID: channel.ID, ScheduledAt: now.AddDate(1, 0, 0)},
				&models.UserNotificationSent{UserNotificationChannelID: channel.ID, SentAt: now, SubjectLine: "Birthday"},
			} {
				if err := db.Create(row).Error; err != nil {
					t.Fatal(err)
				}
			}

			// Start a real edit after channel cleanup but before deleting
			// the user. Wait for a database lock conflict, not a timer.
			var edit chan error
			if err := db.Callback().Delete().Before("gorm:delete").Register("overlap_channel_edit", func(tx *gorm.DB) {
				if tx.Statement.Table != "users" {
					return
				}
				var pid int
				if err := tx.Session(&gorm.Session{NewDB: true}).Raw("SELECT pg_backend_pid()").Scan(&pid).Error; err != nil {
					tx.AddError(err)
					return
				}
				edit = make(chan error, 1)
				go func() {
					_, err := NewNotificationService(db).Update(channel.ID, user.ID, dto.UpdateNotificationChannelRequest{Content: channel.Content, PreferredTime: "18:00"})
					edit <- err
				}()
				tx.AddError(waitForReminderLockConflict(db, pid))
			}); err != nil {
				t.Fatal(err)
			}
			var err error
			switch path {
			case "admin_account", "admin_member":
				err = NewAdminService(db, "").DeleteUser(actor.ID, user.ID)
			case "managed_member":
				err = NewUserManagementService(db).Delete(user.ID, home.ID, actor.ID)
			case "cancel_account":
				err = NewAccountCancelService(db).Cancel(user.ID, home.ID, "")
			}
			if edit == nil {
				t.Fatalf("deletion did not reach user: %v", err)
			}
			if editErr := <-edit; err != nil || !errors.Is(editErr, ErrNotificationChannelNotFound) {
				t.Fatalf("delete = %v, channel update = %v, want success and channel not found", err, editErr)
			}
			for _, model := range []any{&models.AccountMembership{}, &models.ContactReminderSelectedUser{}, &models.ContactReminderStart{}, &models.UserNotificationChannel{}} {
				assertRecipientCount(t, db, model, "user_id", user.ID, 0)
			}
			for _, model := range []any{&models.ContactReminderScheduled{}, &models.UserNotificationSent{}} {
				assertRecipientCount(t, db, model, "user_notification_channel_id", channel.ID, 0)
			}
			assertRecipientCount(t, db, &models.User{}, "id", user.ID, 0)
			assertRecipientCount(t, db, &models.ContactReminderSelectedUser{}, "user_id", actor.ID, 1)
			assertRecipientCount(t, db, &models.UserNotificationChannel{}, "id", other.ID, 1)
			assertRecipientCount(t, db, &models.ContactReminder{}, "id", reminder.ID, 1)
			var accounts int64
			if shared {
				accounts = 1
			}
			assertRecipientCount(t, db, &models.Account{}, "id", home.ID, accounts)
		})
	}
}

func assertRecipientCount(t *testing.T, db *gorm.DB, model any, field string, id any, want int64) {
	t.Helper()
	var count int64
	if err := db.Model(model).Where(field+" = ?", id).Count(&count).Error; err != nil || count != want {
		t.Errorf("%T with %s %v: count = %d, want %d, err = %v", model, field, id, count, want, err)
	}
}

func TestAccountCancelLocksRecipientsInOrder(t *testing.T) {
	db := setupRecipientDeletion(t)
	account := models.Account{}
	if err := db.Create(&account).Error; err != nil {
		t.Fatal(err)
	}
	// Insert the last user first. The editor owns the larger ID, so
	// cancellation must already hold the smaller one when it blocks.
	for _, id := range []string{"z", "a"} {
		for _, row := range []any{
			&models.User{ID: id, Email: id + "@example.com", AccountID: account.ID},
			&models.AccountMembership{UserID: id, AccountID: account.ID, IsAdmin: true},
		} {
			if err := db.Create(row).Error; err != nil {
				t.Fatal(err)
			}
		}
	}
	// Only z belongs to the vault. Per-vault recipient ordering alone
	// would still acquire z before the other account member.
	reminder := createRecipientReminder(t, db, account.ID, "z")
	channel := models.UserNotificationChannel{UserID: new("z"), Type: "email", Content: "z@example.com"}
	if err := db.Create(&channel).Error; err != nil {
		t.Fatal(err)
	}
	var done chan error
	err := db.Transaction(func(tx *gorm.DB) error {
		var pid int
		if err := tx.Raw("SELECT pg_backend_pid()").Scan(&pid).Error; err != nil {
			return err
		}
		if _, err := NewNotificationService(tx).Update(channel.ID, "z", dto.UpdateNotificationChannelRequest{Content: channel.Content, Label: "Inbox"}); err != nil {
			return err
		}
		done = make(chan error, 1)
		go func() { done <- NewAccountCancelService(db).Cancel("a", account.ID, "") }()
		if err := waitForReminderLockConflict(db, pid); err != nil {
			return err
		}
		var available []string
		if err := db.Raw("SELECT id FROM users WHERE id = 'a' FOR NO KEY UPDATE SKIP LOCKED").Scan(&available).Error; err != nil {
			return err
		}
		if len(available) != 0 {
			return errors.New("cancellation waited on z before locking a")
		}
		return nil
	})
	if done == nil {
		t.Fatalf("could not edit channel: %v", err)
	}
	if cancelErr := <-done; err != nil || cancelErr != nil {
		t.Fatalf("edit = %v, cancel = %v", err, cancelErr)
	}
	assertRecipientCount(t, db, &models.ContactReminder{}, "id", reminder.ID, 0)
	assertRecipientCount(t, db, &models.User{}, "account_id", account.ID, 0)
	assertRecipientCount(t, db, &models.UserNotificationChannel{}, "id", channel.ID, 0)
}

func TestReminderSelectionDuringMemberDeletion(t *testing.T) {
	for _, action := range []string{"create", "update"} {
		t.Run(action, func(t *testing.T) {
			db := setupRecipientDeletion(t)
			account := models.Account{}
			if err := db.Create(&account).Error; err != nil {
				t.Fatal(err)
			}
			owner := createTestUser(t, db, account.ID, "manager@example.com")
			user := createTestUser(t, db, account.ID, "recipient@example.com")
			reminder := createRecipientReminder(t, db, account.ID, owner.ID)
			var contact models.Contact
			if err := db.First(&contact, "id = ?", reminder.ContactID).Error; err != nil {
				t.Fatal(err)
			}
			if err := db.Create(&models.UserVault{UserID: user.ID, VaultID: contact.VaultID, Permission: models.PermissionViewer}).Error; err != nil {
				t.Fatal(err)
			}
			var done chan error
			err := db.Transaction(func(tx *gorm.DB) error {
				var pid int
				if err := tx.Raw("SELECT pg_backend_pid()").Scan(&pid).Error; err != nil {
					return err
				}
				if err := NewUserManagementService(tx).Delete(user.ID, account.ID, owner.ID); err != nil {
					return err
				}
				// The old membership is still visible until this transaction commits.
				done = make(chan error, 1)
				go func() {
					service := NewReminderService(db)
					selected := []string{user.ID}
					if action == "create" {
						_, err := service.Create(contact.ID, contact.VaultID, dto.CreateReminderRequest{
							Label: "Visit", Type: reminder.Type, Month: new(6), Day: new(2),
							Audience: reminder.Audience, SelectedUserIDs: selected,
						})
						done <- err
						return
					}
					_, err := service.Update(reminder.ID, contact.ID, contact.VaultID, dto.UpdateReminderRequest{
						Label: "Visit", Type: reminder.Type, Month: new(6), Day: new(2),
						SelectedUserIDs: &selected,
					})
					done <- err
				}()
				return waitForReminderLockConflict(db, pid)
			})
			if done == nil {
				t.Fatalf("could not remove member: %v", err)
			}
			if editErr := <-done; err != nil || !errors.Is(editErr, ErrReminderAudienceUserNotInVault) {
				t.Fatalf("delete = %v, reminder write = %v, want success and ineligible recipient", err, editErr)
			}
			assertRecipientCount(t, db, &models.ContactReminderSelectedUser{}, "user_id", user.ID, 0)
			assertRecipientCount(t, db, &models.ContactReminder{}, "contact_id", contact.ID, 1)
			assertRecipientCount(t, db, &models.ContactReminder{}, "label", reminder.Label, 1)
		})
	}
}

func TestReminderDeliveryDuringRecipientDeletion(t *testing.T) {
	ctx := setupReminderSchedulerTest(t)
	db := ctx.db
	if db.Dialector.Name() != "postgres" {
		t.Skip("requires PostgreSQL row locks")
	}
	user := createTestUser(t, db, ctx.accountID, "recipient@example.com")
	channel := models.UserNotificationChannel{UserID: &user.ID, Type: "email", Content: user.Email, Active: true}
	// A legacy yearless series has a due schedule but no personal start yet.
	reminder := models.ContactReminder{ContactID: ctx.contactID, Label: "Visit", Type: "recurring_year", Month: new(6), Day: new(2)}
	for _, row := range []any{&models.UserVault{UserID: user.ID, VaultID: ctx.vaultID, Permission: models.PermissionViewer}, &channel, &reminder} {
		if err := db.Create(row).Error; err != nil {
			t.Fatal(err)
		}
	}
	due := time.Date(time.Now().UTC().Year()-1, 6, 2, 9, 0, 0, 0, time.UTC)
	ctx.createScheduled(t, reminder.ID, channel.ID, due, nil)
	var done chan error
	err := db.Transaction(func(tx *gorm.DB) error {
		var pid int
		if err := tx.Raw("SELECT pg_backend_pid()").Scan(&pid).Error; err != nil {
			return err
		}
		NewReminderSchedulerService(tx, ctx.mailer, nil).ProcessDueReminders()
		if len(ctx.mailer.calls) != 1 || ctx.mailer.calls[0].To != user.Email {
			return errors.New("expected one delivery to the retiring recipient")
		}
		assertRecipientCount(t, tx, &models.ContactReminderStart{}, "user_id", user.ID, 1)
		assertRecipientCount(t, tx, &models.ContactReminderScheduled{}, "user_notification_channel_id", channel.ID, 2)
		done = make(chan error, 1)
		go func() { done <- NewUserManagementService(db).Delete(user.ID, ctx.accountID, ctx.userID) }()
		return waitForReminderLockConflict(db, pid)
	})
	if done == nil {
		t.Fatalf("delivery failed: %v", err)
	}
	if deleteErr := <-done; err != nil || deleteErr != nil {
		t.Fatalf("delivery = %v, deletion = %v", err, deleteErr)
	}
	assertRecipientCount(t, db, &models.ContactReminderStart{}, "user_id", user.ID, 0)
	assertRecipientCount(t, db, &models.ContactReminderScheduled{}, "user_notification_channel_id", channel.ID, 0)
	assertRecipientCount(t, db, &models.UserNotificationSent{}, "user_notification_channel_id", channel.ID, 0)
	assertRecipientCount(t, db, &models.UserNotificationChannel{}, "id", channel.ID, 0)
	assertRecipientCount(t, db, &models.User{}, "id", user.ID, 0)
	assertRecipientCount(t, db, &models.ContactReminder{}, "id", reminder.ID, 1)
}
