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
	return db.Where("heartbeat_at <= " + cutoff).Delete(&models.ContactReminderDeliveryClaim{}).Error
}

type reminderDeliveryClaim struct {
	db   *gorm.DB
	id   uint
	stop chan struct{}
	done chan struct{}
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
	for {
		select {
		case <-c.stop:
			return
		case <-ticker.C:
			result := c.db.Model(&models.ContactReminderDeliveryClaim{}).Where("id = ?", c.id).
				UpdateColumn("heartbeat_at", gorm.Expr("CURRENT_TIMESTAMP"))
			if result.Error != nil {
				log.Printf("[reminder-scheduler] Renew delivery claim %d: %v", c.id, result.Error)
			} else if result.RowsAffected == 0 {
				log.Printf("[reminder-scheduler] Lost delivery claim %d", c.id)
				return
			}
		}
	}
}

func (c *reminderDeliveryClaim) release() {
	close(c.stop)
	<-c.done
	if err := c.db.Delete(&models.ContactReminderDeliveryClaim{}, c.id).Error; err != nil {
		log.Printf("[reminder-scheduler] Release delivery claim %d: %v", c.id, err)
	}
}
