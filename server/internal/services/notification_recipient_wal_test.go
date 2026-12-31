package services

import (
	"context"
	"errors"
	"testing"

	"github.com/mattn/go-sqlite3"
	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
	"github.com/naiba/bonds/internal/testutil"
	"gorm.io/gorm"
)

// Probe with a second WAL connection exactly after the recipient read.
// A reserved writer defers the other edit until the channel commits.
func TestNotificationRecipientWAL(t *testing.T) {
	db := testutil.SetupConcurrentTestDB(t)
	if db.Dialector.Name() != "sqlite" {
		t.Skip("SQLite WAL only")
	}
	owner, err := NewAuthService(db, testutil.TestJWTConfig()).Register(dto.RegisterRequest{FirstName: "Owner", Email: "owner@example.org", Password: "password123"}, "en")
	if err != nil {
		t.Fatal(err)
	}
	uid := owner.User.ID
	pool, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	other, err := pool.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	if _, err = other.ExecContext(context.Background(), "PRAGMA busy_timeout=0"); err != nil {
		t.Fatal(err)
	}
	svc := NewNotificationService(db)
	for _, op := range []string{"create", "edit"} {
		t.Run(op, func(t *testing.T) {
			var channel models.UserNotificationChannel
			if err := db.First(&channel, "user_id = ? AND type = ?", uid, "email").Error; err != nil {
				t.Fatal(err)
			}
			write := func() error {
				_, err := other.ExecContext(context.Background(), "UPDATE user_notification_channels SET fails = fails + 1 WHERE id = ?", channel.ID)
				return err
			}
			const hook = "test:competing_channel_writer"
			attempted, waited := false, false
			if err := db.Callback().Query().After("gorm:query").Register(hook, func(tx *gorm.DB) {
				if attempted || tx.Statement.Table != "users" {
					return
				}
				attempted = true
				err := write()
				var conflict sqlite3.Error
				if errors.As(err, &conflict) && conflict.Code == sqlite3.ErrBusy {
					waited = true
				} else if err != nil {
					tx.AddError(err)
				}
			}); err != nil {
				t.Fatal(err)
			}
			defer db.Callback().Query().Remove(hook)
			var result *dto.NotificationChannelResponse
			var err error
			if op == "create" {
				result, err = svc.Create(uid, dto.CreateNotificationChannelRequest{Label: op, Type: "webhook", Content: "https://example.org/events"})
			} else {
				result, err = svc.Update(channel.ID, uid, dto.UpdateNotificationChannelRequest{Label: op, Content: channel.Content})
			}
			if waited {
				if err := write(); err != nil {
					t.Fatal(err)
				}
			}
			if err != nil || !attempted || result == nil || result.Label != op {
				t.Fatalf("recipient read=%t deferred=%t channel commit=%v", attempted, waited, err)
			}
			var stored models.UserNotificationChannel
			if err := db.First(&stored, channel.ID).Error; err != nil || stored.Fails != channel.Fails+1 {
				t.Fatalf("other write: fails=%d err=%v", stored.Fails, err)
			}
			if err := db.First(&models.UserNotificationChannel{}, "id = ? AND label = ?", result.ID, op).Error; err != nil {
				t.Fatal(err)
			}
		})
	}
}
