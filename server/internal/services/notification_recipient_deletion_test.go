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
	testReminderSelectionDuringDeletion(t, false)
}

func TestReminderSelectionDuringInvitedUserDeletion(t *testing.T) {
	testReminderSelectionDuringDeletion(t, true)
}

func acceptRecipientInvitation(t *testing.T, db *gorm.DB, vaultID, ownerID string) models.User {
	t.Helper()
	service := NewInvitationService(db, &NoopMailer{}, "https://bonds.test")
	response, err := service.CreateVault(vaultID, ownerID, dto.CreateVaultInvitationRequest{
		Email: "invitee@example.test", Permission: models.PermissionViewer,
	})
	if err != nil {
		t.Fatal(err)
	}
	var invitation models.Invitation
	if err := db.First(&invitation, response.ID).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := service.Accept(dto.AcceptInvitationRequest{
		Token: invitation.Token, FirstName: "Invitee", Password: "inviteepass1",
	}, "en"); err != nil {
		t.Fatal(err)
	}
	var user models.User
	if err := db.First(&user, "email = ?", invitation.Email).Error; err != nil {
		t.Fatal(err)
	}
	return user
}

func testReminderSelectionDuringDeletion(t *testing.T, external bool) {
	t.Helper()
	for _, action := range []string{"create", "update", "reschedule"} {
		t.Run(action, func(t *testing.T) {
			db := setupRecipientDeletion(t)
			account := models.Account{}
			if err := db.Create(&account).Error; err != nil {
				t.Fatal(err)
			}
			owner := createTestUser(t, db, account.ID, "manager@example.com")
			reminder := createRecipientReminder(t, db, account.ID, owner.ID)
			var contact models.Contact
			if err := db.First(&contact, "id = ?", reminder.ContactID).Error; err != nil {
				t.Fatal(err)
			}
			var user models.User
			if external {
				user = acceptRecipientInvitation(t, db, contact.VaultID, owner.ID)
				if user.AccountID == account.ID {
					t.Fatal("vault invitation unexpectedly joined the owner's account")
				}
			} else {
				user = createTestUser(t, db, account.ID, "recipient@example.com")
				if err := db.Create(&models.UserVault{UserID: user.ID, VaultID: contact.VaultID, Permission: models.PermissionViewer}).Error; err != nil {
					t.Fatal(err)
				}
			}
			// Seed the same date and label for an audience-only update, and
			// retain the owner's selection to check rollback in all cases.
			original := dto.UpdateReminderRequest{Label: reminder.Label, Type: reminder.Type, Month: new(6), Day: new(2)}
			service := NewReminderService(db)
			edit := original
			edit.SelectedUserIDs = &[]string{owner.ID}
			if _, err := service.Update(reminder.ID, contact.ID, contact.VaultID, edit); err != nil {
				t.Fatal(err)
			}
			var done chan error
			err := db.Transaction(func(tx *gorm.DB) error {
				var pid int
				if err := tx.Raw("SELECT pg_backend_pid()").Scan(&pid).Error; err != nil {
					return err
				}
				if external {
					if err := NewAdminService(tx, "").DeleteUser(owner.ID, user.ID); err != nil {
						return err
					}
				} else if err := NewUserManagementService(tx).Delete(user.ID, account.ID, owner.ID); err != nil {
					return err
				}
				// The old membership is still visible until this transaction commits.
				done = make(chan error, 1)
				go func() {
					selected := []string{user.ID}
					if action == "create" {
						_, err := service.Create(contact.ID, contact.VaultID, dto.CreateReminderRequest{
							Label: "Visit", Type: reminder.Type, Month: new(6), Day: new(2),
							Audience: reminder.Audience, SelectedUserIDs: selected,
						})
						done <- err
						return
					}
					edit.SelectedUserIDs = &selected
					if action == "reschedule" {
						edit.Label, edit.Day = "Visit", new(3)
					}
					_, err := service.Update(reminder.ID, contact.ID, contact.VaultID, edit)
					done <- err
				}()
				return waitForReminderLockConflict(db, pid)
			})
			if done == nil {
				t.Fatalf("could not remove member: %v", err)
			}
			if editErr := <-done; err != nil || !errors.Is(editErr, ErrReminderAudienceUserNotInVault) {
				t.Errorf("delete = %v, reminder write = %v, want success and ineligible recipient", err, editErr)
			}
			assertRecipientCount(t, db, &models.User{}, "id", user.ID, 0)
			assertRecipientCount(t, db, &models.UserVault{}, "user_id", user.ID, 0)
			assertRecipientCount(t, db, &models.ContactReminderStart{}, "user_id", user.ID, 0)
			assertRecipientCount(t, db, &models.ContactReminderSelectedUser{}, "user_id", user.ID, 0)
			assertRecipientCount(t, db, &models.ContactReminder{}, "contact_id", contact.ID, 1)
			assertRecipientCount(t, db, &models.ContactReminder{}, "label", reminder.Label, 1)
			list, err := service.List(contact.ID, contact.VaultID)
			if err != nil || len(list) != 1 || list[0].ID != reminder.ID ||
				list[0].Day == nil || *list[0].Day != *original.Day || list[0].Month == nil || *list[0].Month != *original.Month ||
				len(list[0].SelectedUserIDs) != 1 || list[0].SelectedUserIDs[0] != owner.ID {
				t.Errorf("expected the original date and selection, got %+v, %v", list, err)
			}
			original.Label = "Renamed"
			updated, err := service.Update(reminder.ID, contact.ID, contact.VaultID, original)
			if err != nil || updated.Label != original.Label || len(updated.SelectedUserIDs) != 1 || updated.SelectedUserIDs[0] != owner.ID {
				t.Errorf("rename after deletion: %+v, %v", updated, err)
			}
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

func TestAdminDeleteUserProtectsExternalVaultManager(t *testing.T) {
	admin, auth, vaults := setupAdminTest(t)
	owner := registerTestUser(t, auth, "owner@example.test")
	vault, err := vaults.CreateVault(owner.User.AccountID, owner.User.ID, dto.CreateVaultRequest{Name: "Shared"}, "en")
	if err != nil {
		t.Fatal(err)
	}
	db := admin.db
	user := acceptRecipientInvitation(t, db, vault.ID, owner.User.ID)
	home, err := vaults.CreateVault(user.AccountID, user.ID, dto.CreateVaultRequest{Name: "Personal"}, "en")
	if err != nil {
		t.Fatal(err)
	}
	setPermission := func(id string, permission int) {
		t.Helper()
		if err := db.Model(&models.UserVault{}).Where("vault_id = ? AND user_id = ?", vault.ID, id).Update("permission", permission).Error; err != nil {
			t.Fatal(err)
		}
	}
	setPermission(user.ID, models.PermissionManager)
	setPermission(owner.User.ID, models.PermissionViewer)
	if err := admin.DeleteUser(owner.User.ID, user.ID); !errors.Is(err, ErrLastVaultManager) {
		t.Fatalf("delete sole external manager: %v, want ErrLastVaultManager", err)
	}
	assertRecipientCount(t, db, &models.User{}, "id", user.ID, 1)
	assertRecipientCount(t, db, &models.UserVault{}, "user_id", user.ID, 2)
	assertRecipientCount(t, db, &models.Vault{}, "id", home.ID, 1)

	setPermission(owner.User.ID, models.PermissionManager)
	if err := admin.DeleteUser(owner.User.ID, user.ID); err != nil {
		t.Fatal(err)
	}
	assertRecipientCount(t, db, &models.Vault{}, "id", home.ID, 0)
	assertRecipientCount(t, db, &models.Vault{}, "id", vault.ID, 1)
	assertRecipientCount(t, db, &models.UserVault{}, "user_id", user.ID, 0)
}

// A former recipient is outside the user locks taken by reminder deletion.
// Deleting their channel must not recreate a personal date after its parent is gone.
func TestFormerRecipientChannelAndReminderDeletion(t *testing.T) {
	ctx := setupReminderSchedulerTest(t)
	db := ctx.db
	if db.Dialector.Name() != "postgres" {
		t.Skip("requires PostgreSQL row locks")
	}
	user := createTestUser(t, db, ctx.accountID, "former@example.com")
	channel := models.UserNotificationChannel{UserID: &user.ID, Type: "email", Content: user.Email}
	now := time.Now().UTC()
	reminder := models.ContactReminder{
		ContactID: ctx.contactID, Label: "Visit", Type: "recurring_year",
		Year: new(now.Year()), Month: new(int(now.Month())), Day: new(now.Day()),
	}
	for _, row := range []any{&channel, &reminder} {
		if err := db.Create(row).Error; err != nil {
			t.Fatal(err)
		}
	}
	ctx.createScheduled(t, reminder.ID, channel.ID, now, &now)

	var done chan error
	if err := db.Callback().Create().Before("gorm:create").Register("delete_reminder_before_saving_delivery", func(tx *gorm.DB) {
		if tx.Statement.Table != "contact_reminder_starts" {
			return
		}
		var pid int
		if err := tx.Session(&gorm.Session{NewDB: true}).Raw("SELECT pg_backend_pid()").Scan(&pid).Error; err != nil {
			tx.AddError(err)
			return
		}
		done = make(chan error, 1)
		go func() { done <- NewReminderService(db).Delete(reminder.ID, ctx.contactID, ctx.vaultID) }()
		tx.AddError(waitForReminderLockConflict(db, pid))
	}); err != nil {
		t.Fatal(err)
	}
	err := NewNotificationService(db).Delete(channel.ID, user.ID)
	if done == nil {
		t.Fatalf("channel deletion did not retain the delivered day: %v", err)
	}
	if deleteErr := <-done; err != nil || deleteErr != nil {
		t.Fatalf("delete channel = %v, delete reminder = %v", err, deleteErr)
	}
	assertRecipientCount(t, db, &models.UserNotificationChannel{}, "id", channel.ID, 0)
	assertRecipientCount(t, db, &models.ContactReminder{}, "id", reminder.ID, 0)
	for _, model := range []any{&models.ContactReminderStart{}, &models.ContactReminderScheduled{}} {
		assertRecipientCount(t, db, model, "contact_reminder_id", reminder.ID, 0)
	}
}

func TestReminderLateReceiptAfterRecipientDeletion(t *testing.T) {
	ctx := setupReminderSchedulerTest(t)
	db := ctx.db
	user := createTestUser(t, db, ctx.accountID, "recipient@example.com")
	ch := models.UserNotificationChannel{UserID: &user.ID, Type: "email", Content: user.Email, Active: true}
	now := time.Now().UTC().Truncate(time.Minute)
	reminder := models.ContactReminder{ContactID: ctx.contactID, Label: "Visit", Type: "recurring_year", Year: new(now.Year()), Month: new(int(now.Month())), Day: new(now.Day())}
	for _, row := range []any{&models.UserVault{UserID: user.ID, VaultID: ctx.vaultID, Permission: models.PermissionViewer}, &ch, &reminder} {
		if err := db.Create(row).Error; err != nil {
			t.Fatal(err)
		}
	}
	ctx.createScheduled(t, reminder.ID, ch.ID, now, nil)
	mail := &preferenceChangeMailer{change: func() {
		if err := NewUserManagementService(db).Delete(user.ID, ctx.accountID, ctx.userID); err != nil {
			t.Fatal(err)
		}
	}}
	NewReminderSchedulerService(db, mail, nil).ProcessDueReminders()
	if len(mail.calls) != 1 || mail.calls[0].To != user.Email {
		t.Fatalf("sends: %v", mail.calls)
	}
	assertRecipientCount(t, db, &models.User{}, "id", user.ID, 0)
	assertRecipientCount(t, db, &models.ContactReminderStart{}, "user_id", user.ID, 0)
	assertRecipientCount(t, db, &models.ContactReminder{}, "id", reminder.ID, 1)
}
