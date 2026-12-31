package services

import (
	"log"
	"sync"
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
	db        *gorm.DB
	id        uint
	channelID uint
	// Both fields are protected by liveReminderClaims. Only overlapping
	// senders in this pool and channel share the history boundary.
	lastFailure *reminderFailure
	rejection   *models.UserNotificationChannel
	stop        chan struct{}
	done        chan struct{}

	// Set only when the provider result could not be stored. Closing
	// stop transfers this payload to the worker before its next heartbeat.
	retryResult func() error
}

// Overlapping senders in a pool share one failure boundary per channel.
// At provider return each can snapshot it without a database round trip.
// A different process cannot share that observation. Leave its channel
// pending while it owns an unconfirmed claim. Never lock across network I/O.
var liveReminderClaims = struct {
	sync.Mutex
	claims map[*reminderDeliveryClaim]struct{}
}{claims: make(map[*reminderDeliveryClaim]struct{})}

// Compare the locked channel with the dispatch snapshot, not sender clocks.
// A rejection may be recorded long after a manual reactivation.
func sameFailurePeriod(a, b *time.Time) bool {
	return a == b || a != nil && b != nil && a.Equal(*b)
}

// Order outcomes at provider return, before even reading the clock. An
// earlier rejection can still be waiting to start its first transaction.
// Retire those pending rejections and snapshot the published ones together.
func (c *reminderDeliveryClaim) observeResult(channel *models.UserNotificationChannel, sendErr error) reminderFailure {
	liveReminderClaims.Lock()
	defer liveReminderClaims.Unlock()
	if sendErr != nil {
		c.rejection = channel
	} else {
		for other := range liveReminderClaims.claims {
			if other.lastFailure == c.lastFailure && other.rejection != nil && sameDeliveryTarget(other.rejection, channel) &&
				sameFailurePeriod(other.rejection.FailureResetAt, channel.FailureResetAt) {
				other.rejection = nil
			}
		}
	}
	return *c.lastFailure
}

// Called under the database channel lock. Either a later success already
// retired this rejection, or it will see the identity of this transaction
// and check its actual commit outcome. Never hold the registry across I/O.
func (c *reminderDeliveryClaim) publishFailure(historyID uint, current *models.UserNotificationChannel) bool {
	liveReminderClaims.Lock()
	defer liveReminderClaims.Unlock()
	if c.rejection == nil || !sameDeliveryTarget(c.rejection, current) ||
		!sameFailurePeriod(c.rejection.FailureResetAt, current.FailureResetAt) {
		c.rejection = nil
		return false
	}
	*c.lastFailure = reminderFailure{ID: historyID, ReminderDeliveryID: c.id}
	return true
}

func (c *reminderDeliveryClaim) localChannelClaims() []uint {
	liveReminderClaims.Lock()
	defer liveReminderClaims.Unlock()
	var ids []uint
	for other := range liveReminderClaims.claims {
		if c.lastFailure == other.lastFailure {
			ids = append(ids, other.id)
		}
	}
	return ids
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
	for other := range liveReminderClaims.claims {
		if db.Config.ConnPool == other.db.Config.ConnPool && claim.channelID == other.channelID {
			claim.lastFailure = other.lastFailure
			break
		}
	}
	if claim.lastFailure == nil {
		claim.lastFailure = new(reminderFailure)
	}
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
	var saveResult func() error
	for {
		select {
		case <-stop:
			saveResult = c.retryResult
			if saveResult == nil {
				return
			}
			stop = nil
			ticker.Reset(deliveryWriteRetry)
		case <-ticker.C:
			// A short storage outage can outlast all synchronous writes.
			// Retain the claim and retry storage without calling the provider.
			if saveResult != nil {
				if err := saveResult(); err == nil {
					return
				} else {
					log.Printf("[reminder-scheduler] Persist delivery result %d: %v", c.id, err)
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
			} else if saveResult == nil {
				// A heartbeat can succeed while the channel transaction
				// still fails. Only slow sends may return to minute ticks.
				ticker.Reset(time.Minute)
			}
			// Even if the lease is gone, wait for the provider's result.
			// The sender can still hand off an unsaved result.
		}
	}
}

func (c *reminderDeliveryClaim) finishAttempt() {
	close(c.stop)
	if c.retryResult == nil {
		<-c.done
	}
}

func (c *reminderDeliveryClaim) release() {
	c.finishAttempt()
	if err := c.db.Where("receipt IS NULL").Delete(&models.ContactReminderDeliveryClaim{}, c.id).Error; err != nil {
		log.Printf("[reminder-scheduler] Release delivery claim %d: %v", c.id, err)
	}
}
