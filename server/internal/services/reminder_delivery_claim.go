package services

import (
	"log"
	"time"

	"github.com/naiba/bonds/internal/models"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Use the database clock throughout. A crashed sender cannot release its
// claim, but a slow provider can take arbitrarily many scheduler ticks.
func releaseAbandonedDeliveries(db *gorm.DB) error {
	cutoff := "datetime('now', '-3 minutes')"
	if db.Dialector.Name() == "postgres" {
		cutoff = "CURRENT_TIMESTAMP - INTERVAL '3 minutes'"
	}
	return db.Where("receipt IS NULL AND heartbeat_at <= " + cutoff).Delete(&models.ContactReminderDeliveryClaim{}).Error
}

type reminderDeliveryClaim struct {
	db   *gorm.DB
	id   uint
	stop chan struct{}
	done chan struct{}

	// Set only if even the confirmation could not be stored. Closing
	// stop transfers this payload to the worker before its next heartbeat.
	unsavedReceipt func() error
}

// A short, unique insert leaves the connection and business rows free
// during network I/O. Another channel can still deliver the same birthday.
func claimReminderDelivery(db *gorm.DB, row *models.ContactReminderScheduled) (*reminderDeliveryClaim, error) {
	owner := models.ContactReminderDeliveryClaim{
		ContactReminderID:         row.ContactReminderID,
		UserNotificationChannelID: row.UserNotificationChannelID,
	}
	created := db.Clauses(clause.OnConflict{DoNothing: true}).Create(&owner)
	if created.Error != nil || created.RowsAffected == 0 {
		return nil, created.Error
	}
	claim := &reminderDeliveryClaim{db: db, id: owner.ID, stop: make(chan struct{}), done: make(chan struct{})}
	go claim.renew()
	return claim, nil
}

func (c *reminderDeliveryClaim) renew() {
	defer close(c.done)
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	stop := c.stop
	var saveReceipt func() error
	for {
		select {
		case <-stop:
			saveReceipt = c.unsavedReceipt
			if saveReceipt == nil {
				return
			}
			stop = nil
		case <-ticker.C:
			// A short storage outage can outlast all synchronous writes.
			// Keep the live claim until any replica can recover the receipt.
			if saveReceipt != nil {
				if err := saveReceipt(); err == nil {
					return
				} else {
					log.Printf("[reminder-scheduler] Persist confirmation %d: %v", c.id, err)
				}
			}
			result := c.db.Model(&models.ContactReminderDeliveryClaim{}).Where("id = ?", c.id).
				UpdateColumn("heartbeat_at", gorm.Expr("CURRENT_TIMESTAMP"))
			if result.Error != nil {
				log.Printf("[reminder-scheduler] Renew delivery claim %d: %v", c.id, result.Error)
			}
			// Even if the lease is gone, wait for the provider's result.
			// The sender can still hand off an unsaved confirmation.
		}
	}
}

func (c *reminderDeliveryClaim) finishAttempt() {
	close(c.stop)
	if c.unsavedReceipt == nil {
		<-c.done
	}
}

func (c *reminderDeliveryClaim) release() {
	c.finishAttempt()
	if err := c.db.Where("receipt IS NULL").Delete(&models.ContactReminderDeliveryClaim{}, c.id).Error; err != nil {
		log.Printf("[reminder-scheduler] Release delivery claim %d: %v", c.id, err)
	}
}
