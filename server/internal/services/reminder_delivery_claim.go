package services

import (
	"log"
	"sync"
	"sync/atomic"
	"time"

	"github.com/naiba/bonds/internal/models"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Only accelerate a sender whose database writes have failed. A healthy
// sender still heartbeats once a minute, including during a slow delivery.
const deliveryWriteRetry = 5 * time.Second

func releaseAbandonedDeliveries(db *gorm.DB) error {
	missedTick, expired := "datetime('now', '-90 seconds')", "datetime('now', '-3 minutes')"
	if db.Dialector.Name() == "postgres" {
		missedTick, expired = "CURRENT_TIMESTAMP - INTERVAL '90 seconds'", "CURRENT_TIMESTAMP - INTERVAL '3 minutes'"
	}

	// Keep the first observation even if a slow scan skips several cron
	// ticks. An upper bound here would strand a crashed sender indefinitely.
	err := db.Model(&models.ContactReminderDeliveryClaim{}).
		Where("receipt IS NULL AND heartbeat_at <= "+missedTick+" AND unresponsive_since IS NULL").
		UpdateColumn("unresponsive_since", gorm.Expr("CURRENT_TIMESTAMP")).Error
	if err != nil {
		return err
	}

	// Two successful scans do not imply that storage was writable between
	// them. Give blocked senders two retry periods after this scan starts.
	// Check the whole batch together, never hold a transaction while waiting,
	// and never include a claim that only became stale during the wait.
	stale := db.Model(&models.ContactReminderDeliveryClaim{}).
		Where("receipt IS NULL AND heartbeat_at <= " + expired + " AND unresponsive_since <= " + missedTick).
		Session(&gorm.Session{})
	var ids []uint
	if err := stale.Order("id").Limit(reminderQueryBatchSize).Pluck("id", &ids).Error; err != nil || len(ids) == 0 {
		return err
	}

	// A read-only database also suppresses heartbeats and receipts. Test
	// writability twice per retry period without advancing the observation.
	// An interruption or a stalled probe defers recovery to the next scan.
	batch := stale.Where("id IN ?", ids).Session(&gorm.Session{})
	for range 4 {
		start := time.Now()
		time.Sleep(deliveryWriteRetry / 2)
		probe := batch.UpdateColumn("unresponsive_since", gorm.Expr("unresponsive_since"))
		if probe.Error != nil || probe.RowsAffected == 0 || time.Since(start) >= deliveryWriteRetry {
			return probe.Error
		}
	}
	// A renewal clears the observation and a confirmation sets receipt.
	// Recheck both in the delete so either can win even after the last probe.
	return batch.Delete(&models.ContactReminderDeliveryClaim{}).Error
}

type reminderDeliveryClaim struct {
	db          *gorm.DB
	id          uint
	channelID   uint
	lastFailure atomic.Uint64
	stop        chan struct{}
	done        chan struct{}

	// Set only if even the confirmation could not be stored. Closing
	// stop transfers this payload to the worker before its next heartbeat.
	unsavedReceipt func() error
}

// Provider calls can overlap within one pool: each sender can observe
// committed rejections at return, without waiting for a database query.
// A different process cannot share that observation. Leave its channel
// pending while it owns an unconfirmed claim. Never lock across network I/O.
var liveReminderClaims = struct {
	sync.Mutex
	claims map[*reminderDeliveryClaim]struct{}
}{claims: make(map[*reminderDeliveryClaim]struct{})}

func (c *reminderDeliveryClaim) localChannelClaims() []uint {
	liveReminderClaims.Lock()
	defer liveReminderClaims.Unlock()
	var ids []uint
	for other := range liveReminderClaims.claims {
		if c.db.Config.ConnPool == other.db.Config.ConnPool && c.channelID == other.channelID {
			ids = append(ids, other.id)
		}
	}
	return ids
}

func (c *reminderDeliveryClaim) publishFailure(id uint) {
	liveReminderClaims.Lock()
	defer liveReminderClaims.Unlock()
	for other := range liveReminderClaims.claims {
		if c.db.Config.ConnPool == other.db.Config.ConnPool && c.channelID == other.channelID {
			// Transaction callbacks can resume out of commit order.
			if uint64(id) > other.lastFailure.Load() {
				other.lastFailure.Store(uint64(id))
			}
		}
	}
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
	claim := &reminderDeliveryClaim{db: db, id: owner.ID, channelID: owner.UserNotificationChannelID, stop: make(chan struct{}), done: make(chan struct{})}
	liveReminderClaims.Lock()
	liveReminderClaims.claims[claim] = struct{}{}
	liveReminderClaims.Unlock()
	go claim.renew()
	return claim, nil
}

func (c *reminderDeliveryClaim) renew() {
	defer close(c.done)
	defer func() {
		liveReminderClaims.Lock()
		delete(liveReminderClaims.claims, c)
		liveReminderClaims.Unlock()
	}()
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
			ticker.Reset(deliveryWriteRetry)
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
				UpdateColumns(map[string]any{
					"heartbeat_at":       gorm.Expr("CURRENT_TIMESTAMP"),
					"unresponsive_since": nil,
				})
			if result.Error != nil {
				ticker.Reset(deliveryWriteRetry)
				log.Printf("[reminder-scheduler] Renew delivery claim %d: %v", c.id, result.Error)
			} else if saveReceipt == nil {
				// A heartbeat can succeed while the channel transaction
				// still fails. Only slow sends may return to minute ticks.
				ticker.Reset(time.Minute)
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
