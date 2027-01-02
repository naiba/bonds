package services

import (
	"fmt"
	"log"
	"time"

	calendarPkg "github.com/naiba/bonds/internal/calendar"
	"github.com/naiba/bonds/internal/database"
	"github.com/naiba/bonds/internal/models"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// expiredOneTimeReminderGrace is how far in the past a one-time reminder may
// lie and still be scheduled, so one created after today's preferred time is
// delivered late instead of never.
const expiredOneTimeReminderGrace = 48 * time.Hour

// BackfillImportantDateReminderSchedules reconciles existing notification dates
// before filling missing schedules on linked reminders.
func BackfillImportantDateReminderSchedules(db *gorm.DB) {
	startedAt := time.Now().UTC()
	if err := backfillReminderStarts(db); err != nil {
		log.Printf("[reminder-backfill] recipient starts: %v", err)
	}
	if err := reconcileReminderSchedules(db, startedAt); err != nil {
		log.Printf("[reminder-backfill] reconcile schedules: %v", err)
	}
	if err := repairLunarProjections(db, startedAt); err != nil {
		log.Printf("[reminder-backfill] legacy lunar projections: %v", err)
	}
	var ids []uint
	err := db.Model(&models.ContactReminder{}).Where("important_date_id IS NOT NULL").
		Where("NOT EXISTS (?)", db.Model(&models.ContactReminderScheduled{}).Select("1").Where("contact_reminder_id = contact_reminders.id")).
		Order("id").Pluck("id", &ids).Error
	if err != nil {
		log.Printf("[reminder-backfill] query failed: %v", err)
		return
	}
	for _, id := range ids {
		err := db.Transaction(func(tx *gorm.DB) error {
			var reminder models.ContactReminder
			result := reminderWrite(tx).Where("important_date_id IS NOT NULL AND id = ?", id).Limit(1).Find(&reminder)
			if result.Error != nil || result.RowsAffected == 0 {
				return result.Error
			}
			if err := lockReminderRecipients(tx, id); err != nil {
				return err
			}
			// Another instance or a channel editor may have scheduled it
			// while we waited. Recheck in a fresh statement after locking.
			var count int64
			if err := tx.Model(&models.ContactReminderScheduled{}).Where("contact_reminder_id = ?", id).Count(&count).Error; err != nil {
				return err
			}
			if count != 0 {
				return nil
			}
			// No pending row can also mean the recipient joined after the
			// occurrence. Recovery must not grant the creation grace period.
			return scheduleReminderRecipients(tx, &reminder, time.Now(), nil)
		})
		if err != nil {
			log.Printf("[reminder-backfill] schedule reminder %d: %v", id, err)
		}
	}
}

// Use the same audience boundary for scheduling, recovery and delivery. A stored schedule alone does not grant vault access.
func reminderRecipients(db *gorm.DB) *gorm.DB {
	return db.Table("contact_reminders AS r").
		Joins("JOIN contacts c ON c.id = r.contact_id AND c.deleted_at IS NULL").
		Joins("JOIN user_vault v ON v.vault_id = c.vault_id").
		Where("r.audience IN ? OR (r.audience = ? AND EXISTS (SELECT 1 FROM contact_reminder_selected_users a WHERE a.contact_reminder_id = r.id AND a.user_id = v.user_id))",
			[]string{"", models.ReminderAudienceAllVaultUsers}, models.ReminderAudienceSelectedUsers)
}

// A paused recipient may have no schedule at all. Seek only missing
// starts, including those of partially migrated vaults.
func backfillReminderStarts(db *gorm.DB) error {
	var last models.ContactReminderStart
	for {
		query := reminderRecipients(db).Select("r.id AS contact_reminder_id, v.user_id").
			Where("(r.month IS NOT NULL AND r.day IS NOT NULL) OR (r.calendar_type = ? AND r.original_month IS NOT NULL AND r.original_day IS NOT NULL)", "lunar").
			// Match reminderSeriesYear even before old projections have been populated.
			Where(`CASE WHEN r.calendar_type = ? AND r.original_month IS NOT NULL AND r.original_day IS NOT NULL
				THEN r.original_year ELSE r.year END IS NULL`, "lunar").
			Where("NOT EXISTS (SELECT 1 FROM contact_reminder_starts s WHERE s.contact_reminder_id = r.id AND s.user_id = v.user_id)")
		if last.ContactReminderID != 0 {
			query = query.Where("(r.id, v.user_id) > (?, ?)", last.ContactReminderID, last.UserID)
		}
		// Seek a full page at a time. Rediscovering and sorting the remaining
		// pairs after every insert made the first upgrade quadratic.
		var page []models.ContactReminderStart
		if err := query.Order("r.id, v.user_id").Limit(reminderQueryBatchSize).Find(&page).Error; err != nil {
			return err
		}
		for _, missing := range page {
			if err := backfillReminderStart(db, missing); err != nil {
				return err
			}
		}
		if len(page) < reminderQueryBatchSize {
			return nil
		}
		last = page[len(page)-1]
	}
}

func backfillReminderStart(db *gorm.DB, missing models.ContactReminderStart) error {
	// Discovery is optimistic. A deletion, move or edit can commit
	// before insertion. Re-read parent then recipient under the same
	// locks as deletion, in one transaction even on SQLite.
	return db.Transaction(func(tx *gorm.DB) error {
		var r models.ContactReminder
		parent := reminderWrite(tx).Where("id = ?", missing.ContactReminderID).Limit(1).Find(&r)
		if parent.Error != nil || parent.RowsAffected == 0 || reminderSeriesYear(&r) != nil {
			return parent.Error
		}
		var user models.User
		members := reminderRecipients(tx).Select("v.user_id").Where("r.id = ?", r.ID)
		recipient := reminderWrite(tx).Select("id", "timezone").Where("id = ? AND id IN (?)", missing.UserID, members).Limit(1).Find(&user)
		if recipient.Error != nil || recipient.RowsAffected == 0 {
			return recipient.Error
		}
		_, err := ensureReminderStart(tx, &r, &user, time.Now().In(userLocation(&user)))
		return err
	})
}

// Earlier schedulers could pick the next calendar year regardless of
// interval. Correct off-series deliveries in place before cron can advance
// from them. Preserve valid late deliveries, their IDs and all history.
func reconcileReminderSchedules(db *gorm.DB, startedAt time.Time) error {
	return reconcileLegacySchedules(db, db.Model(&models.ContactReminderScheduled{}), startedAt)
}

// A timestamp left by an interrupted upgrade is not evidence of an overdue
// attempt. Resolve it before dispatch or before retiming can carry it forward.
// Take the parent locks before any recipient or channel edit locks.
func reconcilePendingForChannels(db, channelIDs *gorm.DB) error {
	pending := db.Model(&models.ContactReminderScheduled{}).
		Where("triggered_at IS NULL AND user_notification_channel_id IN (?)", channelIDs)
	return reconcileLegacySchedules(db, pending, time.Now().UTC())
}

// Reuse the schema upgrade boundary. A legacy writer can also insert
// the first unconverted row after migration, during a rolling upgrade.
// In that case establish the boundary outside the parent transactions.
func reminderUpgradeStart(db *gorm.DB, startedAt time.Time) (time.Time, error) {
	marker := models.DataMigration{Name: models.ReminderLocalDaysStarted, CreatedAt: startedAt}
	result := db.Clauses(clause.OnConflict{DoNothing: true}).Create(&marker)
	if result.Error != nil {
		return time.Time{}, result.Error
	}
	if result.RowsAffected == 0 {
		if err := db.First(&marker).Error; err != nil {
			return time.Time{}, err
		}
	}
	return marker.CreatedAt, nil
}

func reconcileLegacySchedules(db, schedules *gorm.DB, startedAt time.Time) error {
	// Batch by parent, not schedule. Old concurrent editors could leave
	// several rows for one occurrence on opposite sides of a batch boundary.
	var reminders []models.ContactReminder
	legacy := schedules.Select("contact_reminder_id").Where("start_date IS NULL")
	var firstFailure error
	err := db.Select("id").Where("id IN (?)", legacy).FindInBatches(&reminders, 100, func(batch *gorm.DB, page int) error {
		if page == 1 {
			boundary, err := reminderUpgradeStart(batch, startedAt)
			if err != nil {
				return err
			}
			startedAt = boundary
		}
		for _, reminder := range reminders {
			if err := batch.Transaction(func(tx *gorm.DB) error {
				var current models.ContactReminder
				result := reminderWrite(tx).Where("id = ?", reminder.ID).Limit(1).Find(&current)
				if result.Error != nil || result.RowsAffected == 0 {
					return result.Error
				}
				if err := lockReminderRecipients(tx, current.ID); err != nil {
					return err
				}
				return reconcileReminderDeliveries(tx, &current, startedAt)
			}); err != nil && firstFailure == nil {
				// Another parent can be repaired independently of this rollback.
				firstFailure = fmt.Errorf("reminder %d: %w", reminder.ID, err)
			}
		}
		return nil
	}).Error
	if err != nil {
		// A rolling upgrade may have had no old rows at schema migration.
		// If discovery or the first marker write failed, save this scan's
		// clock independently before the next tick can skip a due birthday.
		if saveErr := database.RecordReminderUpgradeStart(db, startedAt); saveErr != nil {
			return fmt.Errorf("%w (record reminder upgrade start: %w)", err, saveErr)
		}
		return err
	}
	return firstFailure
}

func backfillDeliveredReminderDays(db *gorm.DB, r *models.ContactReminder) error {
	var rows []models.ContactReminderScheduled
	return db.Preload("UserNotificationChannel.User").
		Where("contact_reminder_id = ? AND start_date IS NULL AND triggered_at IS NOT NULL", r.ID).
		FindInBatches(&rows, 100, func(tx *gorm.DB, _ int) error {
			for i := range rows {
				row := &rows[i]
				user := row.UserNotificationChannel.User
				if user == nil {
					continue
				}
				day, _ := deliveredReminderDay(r, row, userLocation(user))
				if err := tx.Model(row).Where("start_date IS NULL").UpdateColumn("start_date", day.Format(time.DateOnly)).Error; err != nil {
					return err
				}
			}
			return nil
		}).Error
}

func reconcileReminderDeliveries(db *gorm.DB, r *models.ContactReminder, startedAt time.Time) error {
	// Older imports could materialize a pending January 1 from a missing
	// initial date. Keep the editable reminder and any delivery history.
	if !hasReminderDate(r) {
		if err := deletePendingReminders(db, "contact_reminder_id = ?", r.ID); err != nil {
			return err
		}
	}
	// Establish local history first, even when imported IDs put a pending
	// row before the delivery it might replace. Both passes share the lock.
	if err := backfillDeliveredReminderDays(db, r); err != nil {
		return err
	}
	var rows []models.ContactReminderScheduled
	return db.Preload("UserNotificationChannel.User").
		Where("contact_reminder_id = ? AND start_date IS NULL AND triggered_at IS NULL", r.ID).
		FindInBatches(&rows, 100, func(tx *gorm.DB, _ int) error {
			for i := range rows {
				row := &rows[i]
				ch := &row.UserNotificationChannel
				if ch.User == nil {
					continue
				}
				loc := userLocation(ch.User)
				local := row.ScheduledAt.In(loc)
				update := tx.Model(&models.ContactReminderScheduled{}).Where("id = ? AND start_date IS NULL", row.ID)
				start, err := ensureReminderStart(tx, r, ch.User, local)
				if err != nil {
					return err
				}
				update = update.Where("triggered_at IS NULL AND scheduled_at = ?", row.ScheduledAt)
				// Rows created by a later legacy writer cannot have been due
				// before they existed.
				asOf := startedAt.In(loc)
				if row.CreatedAt.After(asOf) {
					asOf = row.CreatedAt.In(loc)
				}
				// A future row can skip a whole interval. Compare civil days:
				// during a repeated midnight even today's 00:30 can be
				// earlier than the instant returned for local midnight.
				day := civilDay(local)
				candidate := reminderOccurrence{}
				if row.DueSince != nil || !day.After(civilDay(asOf)) {
					midnight := atLocalReminderTime(local, 0, 0, loc)
					candidate = scheduleFromStart(r, ch.PreferredTime, midnight, start)
				}
				// A shifted occurrence from the previous day may be the
				// exact due instant. Recomputing from now would skip the retry.
				if !candidate.valid || (!candidate.day.Equal(day) && !candidate.instant.Equal(local)) {
					candidate = scheduleFromStart(r, ch.PreferredTime, asOf, start)
				} else if row.DueSince != nil || !local.After(asOf) {
					// Only due deliveries and retries keep their old instant.
					// A paused channel may have changed its preferred hour.
					candidate.instant = local
				}
				// An old preference edit can leave another delivery on an already
				// consumed birthday. Check the corrected day for this channel too.
				pending, err := undeliveredReminderSchedule(tx, r, ch, candidate, start)
				if err != nil {
					return err
				}
				if pending != nil {
					first, err := pendingOnReminderDay(tx, r.ID, ch.ID, scheduledReminderDay(pending, loc), loc)
					if err != nil {
						return err
					}
					if first != nil && first.ID != row.ID {
						pending = nil
					}
				}
				if pending == nil || (!candidate.instant.Equal(local) && expiredOneTimeReminder(r, candidate.instant, asOf)) {
					if err := update.Delete(&models.ContactReminderScheduled{}).Error; err != nil {
						return err
					}
				} else if err := update.UpdateColumns(map[string]any{
					"scheduled_at": pending.ScheduledAt, "start_date": pending.StartDate,
				}).Error; err != nil {
					return err
				}
			}
			return nil
		}).Error
}

// Call under the reminder and recipient or channel locks. Midnight can
// occur twice or be skipped. Prefer the stored occurrence day
// in delivery order. A corrected row can move behind an unconverted
// duplicate when retimed. Prefer it, then an observed retry, before
// comparing clocks so a second pass cannot keep both.
func pendingOnReminderDay(db *gorm.DB, reminderID, channelID uint, day time.Time, loc *time.Location) (*models.ContactReminderScheduled, error) {
	rows, err := db.Model(&models.ContactReminderScheduled{}).
		Where("contact_reminder_id = ? AND user_notification_channel_id = ? AND triggered_at IS NULL", reminderID, channelID).
		Order("start_date IS NULL, due_since IS NULL, scheduled_at, id").Rows()
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var pending models.ContactReminderScheduled
		if err := db.ScanRows(rows, &pending); err != nil {
			return nil, err
		}
		if scheduledReminderDay(&pending, loc).Equal(day) {
			return &pending, nil
		}
	}
	return nil, rows.Err()
}

// A channel owns its logs and schedules, but deleting it must not make
// a delivered day upcoming again for this recipient. Keep only the latest
// day still relevant to a projection, even after a move to UTC-12.
// The caller holds the user and channel locks until deletion commits.
func retainDeliveredReminderDays(db *gorm.DB, ch *models.UserNotificationChannel) error {
	viewer, err := GetCalendarViewer(db, *ch.UserID)
	if err != nil {
		return err
	}
	earliest := civilDay(viewer.Now.UTC().Add(-12 * time.Hour))
	// The channel proves past delivery even if the recipient was deselected
	// or the contact moved. Lock those rows until cleanup: a reminder deletion
	// locks current vault members only, and removes schedules before starts.
	var rows []models.ContactReminderScheduled
	return reminderWrite(db).Preload("ContactReminder").
		Where("user_notification_channel_id = ? AND triggered_at IS NOT NULL", ch.ID).
		Where("start_date >= ? OR (start_date IS NULL AND scheduled_at >= ?)", earliest.Format(time.DateOnly), earliest.Add(-14*time.Hour)).
		FindInBatches(&rows, reminderQueryBatchSize, func(tx *gorm.DB, _ int) error {
			for i := range rows {
				row := &rows[i]
				r := &row.ContactReminder
				if !hasReminderDate(r) {
					continue
				}
				row.UserNotificationChannel = *ch
				row.UserNotificationChannel.User = &viewer.User
				day, matches := deliveredReminderDay(r, row, viewer.Now.Location())
				if r.Type == "one_time" && !matches {
					continue
				}
				if err := retainDeliveredReminderDay(tx, r, viewer, day); err != nil {
					return err
				}
			}
			return nil
		}).Error
}

// The user lock serializes this write with permanent deletion. Both
// channel cleanup and a late receipt retain only a day that can still
// affect this recipient's upcoming list in a supported timezone.
func retainDeliveredReminderDay(tx *gorm.DB, r *models.ContactReminder, viewer *CalendarViewer, day time.Time) error {
	if !ValidCalendarYear(day.Year()) || day.Before(civilDay(viewer.Now.UTC().Add(-12*time.Hour))) {
		return nil
	}
	start, err := ensureReminderStart(tx, r, &viewer.User, viewer.Now)
	if err != nil {
		return err
	}
	if !ValidCalendarYear(start.Year()) {
		return nil
	}
	saved := models.ContactReminderStart{
		ContactReminderID: r.ID, UserID: viewer.User.ID,
		StartDate: start.Format(time.DateOnly), LastDeliveredDate: new(day.Format(time.DateOnly)),
	}
	// A second channel can be removed out of delivery order.
	return tx.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "contact_reminder_id"}, {Name: "user_id"}},
		DoUpdates: clause.AssignmentColumns([]string{"last_delivered_date"}),
		Where:     clause.Where{Exprs: []clause.Expression{gorm.Expr("contact_reminder_starts.last_delivered_date IS NULL OR contact_reminder_starts.last_delivered_date < excluded.last_delivered_date")}},
	}).Create(&saved).Error
}

// A timezone or preference change can remove every pending row. The
// original local day must outlive those rows and be shared by new channels.
func ensureReminderStart(db *gorm.DB, r *models.ContactReminder, user *models.User, local time.Time) (time.Time, error) {
	if reminderSeriesYear(r) != nil || user == nil || !hasReminderDate(r) {
		return reminderSeriesStart(r, local), nil
	}
	var saved models.ContactReminderStart
	result := db.Where("contact_reminder_id = ? AND user_id = ?", r.ID, user.ID).Limit(1).Find(&saved)
	if result.Error != nil {
		return time.Time{}, result.Error
	}
	if result.RowsAffected > 0 {
		start := storedSeriesStart(r, &saved.StartDate, local)
		if legacyLunarProjection(r) && ValidCalendarYear(start.Year()) && saved.StartDate != start.Format(time.DateOnly) {
			// Preserve delivery history and any valid recipient-specific anchor.
			return start, db.Model(&saved).Where("start_date = ?", saved.StartDate).UpdateColumn("start_date", start.Format(time.DateOnly)).Error
		}
		return start, nil
	}
	start := reminderSeriesStart(r, local)
	if r.Type == "one_time" && r.DateChangedAt == nil {
		// Pre-migration edits may have happened years after creation.
		legacy, err := recipientOneTimeDate(db, r, user)
		if err != nil {
			return time.Time{}, err
		}
		if legacy != nil {
			start = storedSeriesStart(r, legacy, local)
		}
	} else if r.DateChangedAt == nil && r.UpdatedAt.After(r.CreatedAt) {
		var err error
		start, err = legacyRecurringStart(db, r, user.ID, local, start)
		if err != nil {
			return time.Time{}, err
		}
	}
	if !ValidCalendarYear(start.Year()) {
		// Preserve the out-of-range year for scheduleFromStart. A zero
		// time here would turn an exhausted series into January 1, year 1.
		return start, nil
	}
	saved = models.ContactReminderStart{ContactReminderID: r.ID, UserID: user.ID, StartDate: start.Format(time.DateOnly)}
	inserted := db.Clauses(clause.OnConflict{DoNothing: true}).Create(&saved)
	if inserted.Error != nil {
		return time.Time{}, inserted.Error
	}
	if inserted.RowsAffected == 0 {
		// Two channels can be enabled together. Use the winning insert.
		var current models.ContactReminderStart
		if err := db.Where("contact_reminder_id = ? AND user_id = ?", r.ID, user.ID).Take(&current).Error; err != nil {
			return time.Time{}, err
		}
		return storedSeriesStart(r, &current.StartDate, local), nil
	}
	return start, nil
}

// Legacy deliveries also changed UpdatedAt. Use the earliest schedule
// creation that explains both its own delivery and the pending day. A
// successor may be years later and must not become the series start.
func legacyRecurringStart(db *gorm.DB, r *models.ContactReminder, userID string, local, original time.Time) (time.Time, error) {
	rows, err := db.Table("contact_reminder_scheduled AS s").
		Select("s.created_at, s.scheduled_at, s.triggered_at").
		Joins("JOIN user_notification_channels AS c ON c.id = s.user_notification_channel_id").
		Where("s.contact_reminder_id = ? AND c.user_id = ? AND s.start_date IS NULL", r.ID, userID).
		Order("s.triggered_at IS NOT NULL, s.created_at, s.id").Rows()
	if err != nil {
		return time.Time{}, err
	}
	defer rows.Close()
	onSeries := func(start, day time.Time) bool {
		return scheduleFromStart(r, nil, day, start).on(day)
	}
	var pending *time.Time
	var created time.Time
	for rows.Next() {
		var row models.ContactReminderScheduled
		if err := db.ScanRows(rows, &row); err != nil {
			return time.Time{}, err
		}
		day := civilDay(row.ScheduledAt.In(local.Location()))
		if row.TriggeredAt == nil {
			// Other recipients can update the parent after this channel
			// already scheduled its successor.
			pending, created = &day, row.CreatedAt
			continue
		}
		if pending == nil {
			break
		}
		series := *r
		series.DateChangedAt = &row.CreatedAt
		start := reminderSeriesStart(&series, local)
		if onSeries(start, day) && onSeries(start, *pending) {
			return start, nil
		}
	}
	if err := rows.Err(); err != nil {
		return time.Time{}, err
	}
	// Another member's first delivery overwrites both timestamps on
	// the parent. The recipient's own pending row still dates the edit.
	if pending != nil && created.After(r.CreatedAt) {
		edited := *r
		edited.DateChangedAt = &created
		if start := reminderSeriesStart(&edited, local); onSeries(start, *pending) {
			return start, nil
		}
	}
	return original, nil
}

// Lock parents before their schedules. NO KEY UPDATE allows foreign-key
// checks by an editor that already owns another parent.
func reminderWrite(tx *gorm.DB) *gorm.DB {
	return tx.Clauses(clause.Locking{Strength: "NO KEY UPDATE"})
}

// A pending row can disappear or be replaced while an editor waits. Use
// stable user rows instead, in ID order, before either side rebuilds.
// Include previous recipients on audience changes and vault moves.
func lockReminderRecipients(tx *gorm.DB, reminderID uint) error {
	return lockRecipientsForReminders(tx, tx.Where("id = ?", reminderID))
}

func lockRecipientsForReminders(tx, reminders *gorm.DB, previousVaultIDs ...string) error {
	contacts := reminders.Model(&models.ContactReminder{}).Select("contact_id")
	vaults := tx.Unscoped().Model(&models.Contact{}).Select("vault_id").Where("id IN (?)", contacts)
	members := tx.Model(&models.UserVault{}).Select("user_id").Where("vault_id IN (?)", vaults)
	if len(previousVaultIDs) > 0 {
		members = members.Or("vault_id IN ?", previousVaultIDs)
	}
	return lockReminderUsers(tx.Where("id IN (?)", members))
}

// Deleting a user must take the same lock as a channel edit before either
// touches starts, channels or schedules. Waiting until DELETE users inverts
// the lock order, even if no reminders are currently scheduled.
func lockReminderUsers(users *gorm.DB) error {
	var ids []string
	return reminderWrite(users).Model(&models.User{}).Order("id").Pluck("id", &ids).Error
}

func deletePendingReminders(db *gorm.DB, condition string, value any) error {
	return db.Where(condition, value).Where("triggered_at IS NULL").Delete(&models.ContactReminderScheduled{}).Error
}

func rescheduleEditedReminder(db *gorm.DB, r, previous *models.ContactReminder, previouslyEligible func(string) bool) error {
	if err := lockReminderRecipients(db, r.ID); err != nil {
		return err
	}
	// Resolve legacy deliveries against the *old* series while recipients
	// are locked. Across the date line the same instant can also match
	// tomorrow's new occurrence, suppressing it permanently.
	if err := backfillDeliveredReminderDays(db, previous); err != nil {
		return err
	}
	if err := db.Where("contact_reminder_id = ?", r.ID).Delete(&models.ContactReminderStart{}).Error; err != nil {
		return err
	}
	if previouslyEligible == nil {
		return reschedulePendingReminder(db, r)
	}
	if err := deletePendingReminders(db, "contact_reminder_id = ?", r.ID); err != nil {
		return err
	}
	return scheduleReminderRecipients(db, r, time.Now(), previouslyEligible)
}

func reschedulePendingReminder(db *gorm.DB, reminder *models.ContactReminder) error {
	if err := deletePendingReminders(db, "contact_reminder_id = ?", reminder.ID); err != nil {
		return err
	}
	return scheduleReminderForVaultUsers(db, reminder)
}

// The first reminder and a new member can both be invisible until commit.
// Share the vault row with other creators, but wait for a membership write
// before discovering recipients. Always take this lock before reminder locks.
func lockReminderMemberships(tx *gorm.DB, vaultID string) error {
	return tx.Clauses(clause.Locking{Strength: clause.LockingStrengthShare}).Select("id").First(&models.Vault{}, "id = ?", vaultID).Error
}

func createScheduledReminder(tx *gorm.DB, vaultID string, r *models.ContactReminder, selected []string) error {
	if err := lockReminderMemberships(tx, vaultID); err != nil {
		return err
	}
	if err := validateReminderAudienceUsers(tx, vaultID, r.Audience, selected); err != nil {
		return err
	}
	if err := models.CreateCalendarRecord(tx, vaultID, r); err != nil {
		return err
	}
	if len(selected) != 0 {
		if err := replaceReminderSelectedUsers(tx, r.ID, selected); err != nil {
			return err
		}
	}
	return scheduleReminderForVaultUsers(tx, r)
}

// Check both sides of a membership change in SQL. Expanding the entire
// previous selection as bind parameters fails for large vaults.
func reminderRecipientChannels(tx *gorm.DB, id uint, recipients *gorm.DB) *gorm.DB {
	users := recipients.Select("v.user_id").Where("r.id = ?", id)
	return channelsForReminderScheduling(tx.Model(&models.UserNotificationChannel{})).
		Select("id").Where("user_id IN (?)", users)
}

func discardIneligiblePendingReminders(tx *gorm.DB, id uint, recipients *gorm.DB) error {
	channels := reminderRecipientChannels(tx, id, recipients)
	return deletePendingReminders(tx.Where("user_notification_channel_id NOT IN (?)", channels), "contact_reminder_id = ?", id)
}

// A clock edit may defer an already due delivery beyond now, even
// before its first scan. Only replace dates that have never been due.
// SQLite compares the stored timestamps as UTC text.
func futureReminderProjections(tx *gorm.DB, now time.Time) *gorm.DB {
	return tx.Where("due_since IS NULL AND scheduled_at > ?", now.UTC())
}

// Retain due deliveries and retries only for continuing recipients.
func reconcileReminderAudience(tx *gorm.DB, r *models.ContactReminder, continuing *gorm.DB, now time.Time) error {
	if err := discardIneligiblePendingReminders(tx, r.ID, continuing); err != nil {
		return err
	}
	return scheduleReminderRecipients(tx, r, now, nil)
}

func scheduleReminderForVaultUsers(db *gorm.DB, reminder *models.ContactReminder) error {
	return scheduleReminderRecipients(db, reminder, time.Now(), func(string) bool { return true })
}

// Only creation and date edits grant a grace period. Membership changes
// and startup reconciliation pass nil to schedule future occurrences only.
func scheduleReminderRecipients(db *gorm.DB, reminder *models.ContactReminder, now time.Time, allowGrace func(string) bool) error {
	// A saved selection can outlive membership or a move to another vault.
	userIDs := reminderRecipients(db).Select("v.user_id").Where("r.id = ?", reminder.ID)
	var users []models.User
	// GORM preloads channels with an IN list for this batch of users.
	// Keep the primary-key lock order across batches.
	return reminderWrite(db).Select("id", "timezone").
		Preload("NotificationChannels", channelsForReminderScheduling).Where("id IN (?)", userIDs).
		FindInBatches(&users, reminderQueryBatchSize, func(tx *gorm.DB, _ int) error {
			for i := range users {
				futureOnly := allowGrace == nil || !allowGrace(users[i].ID)
				if err := scheduleRecipientReminders(tx, reminder, &users[i], now, futureOnly); err != nil {
					return err
				}
			}
			return nil
		}).Error
}

func scheduleRecipientReminders(db *gorm.DB, reminder *models.ContactReminder, user *models.User, now time.Time, futureOnly bool) error {
	local := now.In(userLocation(user))
	start, err := ensureReminderStart(db, reminder, user, local)
	if err != nil {
		return err
	}
	for j := range user.NotificationChannels {
		channel := &user.NotificationChannels[j]
		if futureOnly {
			if err := ensurePendingReminderSchedule(db, reminder, channel, local, start, nil); err != nil {
				return err
			}
			continue
		}
		pending, err := pendingReminderSchedule(db, reminder, channel, local, start)
		if err != nil {
			return err
		}
		if pending == nil || expiredOneTimeReminder(reminder, pending.ScheduledAt, now) {
			continue
		}
		if err := db.Create(pending).Error; err != nil {
			return err
		}
	}
	return nil
}

func calcInitialSchedule(reminder *models.ContactReminder, preferredTime *string, location *time.Location) time.Time {
	return calcInitialScheduleAt(reminder, preferredTime, location, time.Now().In(location))
}

func expiredOneTimeReminder(r *models.ContactReminder, scheduled, now time.Time) bool {
	return r.Type == "one_time" && scheduled.Before(now.Add(-expiredOneTimeReminderGrace))
}

// Rebuilding a schedule can move a send time past "now" on a day that
// already fired. Deduplicate by recipient channel and occurrence day, not
// the preferred hour or the reminder's aggregate last-triggered timestamp.
func pendingReminderSchedule(db *gorm.DB, r *models.ContactReminder, ch *models.UserNotificationChannel, local, start time.Time) (*models.ContactReminderScheduled, error) {
	if !hasReminderDate(r) {
		return nil, nil
	}
	occurrence := scheduleFromStart(r, ch.PreferredTime, local, start)
	return undeliveredReminderSchedule(db, r, ch, occurrence, start)
}

func undeliveredReminderSchedule(db *gorm.DB, r *models.ContactReminder, ch *models.UserNotificationChannel, occurrence reminderOccurrence, start time.Time) (*models.ContactReminderScheduled, error) {
	for occurrence.valid {
		pending, err := undeliveredReminderOccurrence(db, r, ch, occurrence)
		if err != nil || pending != nil {
			return pending, err
		}
		next := nextScheduleFromStart(r, ch.PreferredTime, occurrence.day, occurrence.instant.Location(), start)
		if !next.valid || !next.instant.After(occurrence.instant) {
			return nil, nil
		}
		occurrence = next
	}
	return nil, nil
}

var errReminderInstantOutOfRange = fmt.Errorf("%w: scheduled instant outside SQLite timestamp range", ErrReminderInvalidDate)

// Check just this occurrence. Advancing a retry from an old interval
// would create a successor out of phase with the current series.
func undeliveredReminderOccurrence(db *gorm.DB, r *models.ContactReminder, ch *models.UserNotificationChannel, occurrence reminderOccurrence) (*models.ContactReminderScheduled, error) {
	instant := occurrence.instant
	if !occurrence.valid || !ValidCalendarYear(occurrence.day.Year()) {
		return nil, nil
	}
	delivered, err := occurrenceAlreadyDelivered(db, r, ch, occurrence.day, instant.Location())
	if err != nil || delivered {
		return nil, err
	}
	// A valid western December 31 may be January 1 of UTC year 10000.
	// PostgreSQL can store the instant. SQLite's timestamp scanner cannot
	// read it back, so fail the entire edit instead of dropping a delivery.
	if instant.UTC().Year() > 9999 && db.Dialector.Name() == "sqlite" {
		return nil, errReminderInstantOutOfRange
	}
	// Persist the civil day before converting to UTC. Otherwise every
	// normal pending row looks like an unprocessed legacy schedule.
	row := models.ContactReminderScheduled{
		ContactReminderID: r.ID, UserNotificationChannelID: ch.ID,
		ScheduledAt: instant.UTC(), StartDate: new(occurrence.day.Format(time.DateOnly)),
	}
	return &row, nil
}

// Both migration and calendar reads use the latest receipt first, then
// pending channels in scheduled order to recover a missing recipient year.
const recipientScheduleOrder = "s.triggered_at IS NULL, s.triggered_at DESC, s.scheduled_at ASC"

// A new channel shares this recipient's one-off date. Before start_date,
// an edit could be years after creation and preferred hours could split
// the same event across two years. The latest matching delivery can
// belong to a partially sent one-off following years of annual history.
func recipientOneTimeDate(db *gorm.DB, r *models.ContactReminder, user *models.User) (*string, error) {
	var rows []models.ContactReminderScheduled
	if err := db.Table("contact_reminder_scheduled AS s").
		Select("s.user_notification_channel_id, s.scheduled_at, s.start_date, s.triggered_at, s.created_at").
		Preload("UserNotificationChannel.User").
		Joins("JOIN user_notification_channels AS c ON c.id = s.user_notification_channel_id").
		Where("s.contact_reminder_id = ? AND c.user_id = ?", r.ID, user.ID).
		Order(recipientScheduleOrder).Find(&rows).Error; err != nil {
		return nil, err
	}
	return legacyOneTimeDate(r, rows, userLocation(user)), nil
}

func legacyOneTimeDate(r *models.ContactReminder, rows []models.ContactReminderScheduled, loc *time.Location) *string {
	// An annual series converted to a one-off keeps all earlier years.
	// Compare a pending row with this recipient's latest delivery, even
	// if another member has since received the new one-off. A same-day
	// rename that rolled a channel into next year fails the date check.
	if len(rows) > 0 && rows[0].TriggeredAt != nil && r.LastTriggeredAt != nil {
		last := *rows[0].TriggeredAt
		for i := range rows {
			row := &rows[i]
			if row.TriggeredAt != nil || !row.CreatedAt.After(last) {
				continue
			}
			edited := *r
			edited.DateChangedAt = &row.CreatedAt
			target := reminderSeriesStart(&edited, row.CreatedAt.In(loc))
			if scheduledReminderDay(row, loc).Equal(target) {
				return new(target.Format(time.DateOnly))
			}
		}
	}
	for i := range rows {
		if staleLunarOneTimeSchedule(r, &rows[i], loc) {
			continue
		}
		if day, ok := deliveredReminderDay(r, &rows[i], loc); ok {
			return new(day.Format(time.DateOnly))
		}
	}
	return nil
}

// The original timezone of pre-migration history is unknown. Read
// only instants that could have been on this day in UTC-12..UTC+14.
func occurrenceAlreadyDelivered(db *gorm.DB, r *models.ContactReminder, ch *models.UserNotificationChannel, day time.Time, loc *time.Location) (bool, error) {
	var history []models.ContactReminderScheduled
	if err := db.Select("scheduled_at,start_date,triggered_at,created_at").
		Where("user_notification_channel_id = ? AND contact_reminder_id = ? AND triggered_at IS NOT NULL", ch.ID, r.ID).
		Where("start_date = ? OR (start_date IS NULL AND scheduled_at >= ? AND scheduled_at < ?)", day.Format(time.DateOnly), day.Add(-14*time.Hour), day.Add(36*time.Hour)).
		Find(&history).Error; err != nil {
		return false, err
	}
	for i := range history {
		// A channel rebuild may precede migration. Apply the same wall
		// clock checks as backfill before treating a nearby day as sent.
		history[i].UserNotificationChannel = *ch
		if delivered, _ := deliveredReminderDay(r, &history[i], loc); delivered.Equal(day) {
			return true, nil
		}
	}
	return false, nil
}

func calcInitialScheduleAt(r *models.ContactReminder, preferredTime *string, location *time.Location, now time.Time) time.Time {
	now = now.In(location)
	return scheduleFromStart(r, preferredTime, now, reminderSeriesStart(r, now)).instant
}

// Some time zones skip midnight. Go can resolve a missing wall time to
// the previous day. Move it forward by the gap, leaving the preference
// unchanged for the next occurrence.
func atLocalReminderTime(day time.Time, hour, minute int, loc *time.Location) time.Time {
	y, m, d := day.Date()
	local := time.Date(y, m, d, hour, minute, 0, 0, loc)
	if local.Hour() == hour && local.Minute() == minute && local.Day() == d {
		return local
	}
	want := time.Date(y, m, d, hour, minute, 0, 0, time.UTC)
	wall := time.Date(local.Year(), local.Month(), local.Day(), local.Hour(), local.Minute(), 0, 0, time.UTC)
	if wall.Before(want) {
		return local.Add(want.Sub(wall))
	}
	return local
}

// NextOccurrence may skip an unrepresentable civil day. Adding years to
// that result shifts multi-year series. Only project years on the original
// interval, both when seeking from the start and after a delivery.
func lunarReminderOnOrAfter(r *models.ContactReminder, converter calendarPkg.Converter, year int, earliest time.Time) (time.Time, bool) {
	date := calendarPkg.DateInfo{Month: *r.OriginalMonth, Day: *r.OriginalDay}
	if !calendarPkg.ValidLunarMonthDay(date.Month, date.Day) {
		return time.Time{}, false
	}
	interval := reminderInterval(r)
	for date.Year = year; date.Year <= lastCalendarYear; date.Year += interval {
		if projected, err := converter.ToGregorian(date); err == nil {
			day := calendarDay(projected)
			if !day.Before(earliest) && ValidCalendarYear(day.Year()) {
				return day, true
			}
		}
		if interval > lastCalendarYear-date.Year {
			break
		}
	}
	return time.Time{}, false
}

func scheduleFromStart(r *models.ContactReminder, preferredTime *string, now, start time.Time) reminderOccurrence {
	if !ValidCalendarYear(start.Year()) || !ValidCalendarYear(now.Year()) {
		return reminderOccurrence{}
	}
	location := now.Location()
	hour, minute := parsePreferredNotificationTime(preferredTime)
	atPreferredTime := func(day time.Time) reminderOccurrence {
		return occurrenceAt(day, atLocalReminderTime(day, hour, minute, location))
	}
	if r.Type == "one_time" {
		return atPreferredTime(start)
	}

	// Jump by whole intervals from the same start used by the calendar
	// and ICS. Using the current year here silently resets the phase.
	interval := reminderInterval(r)
	today := civilDay(now)
	// Shortly after midnight the previous day's preferred time can still
	// be ahead of us, including at the start of a new month or year.
	yesterday := today.AddDate(0, 0, -1)
	if !atPreferredTime(yesterday).instant.Before(now) {
		today = yesterday
	}
	candidate := start
	if today.After(start) {
		switch r.Type {
		case "recurring_week":
			weeks := int((today.Unix() - start.Unix()) / (7 * 86400))
			candidate = start.AddDate(0, 0, weeks/interval*interval*7)
		case "recurring_month":
			months := (today.Year()-start.Year())*12 + int(today.Month()-start.Month())
			day := reminderMonthDay(r, start)
			candidate = addMonthsOnAnchorDay(start, months/interval*interval, &day)
		case "recurring_year":
			if hasLunarReminderSource(r) {
				converter, ok := calendarPkg.Get(calendarPkg.Lunar)
				if !ok {
					return reminderOccurrence{}
				}
				year := calendarYearForGregorianDate(converter, start)
				years := calendarYearForGregorianDate(converter, today) - year
				candidate, ok = lunarReminderOnOrAfter(r, converter, year+years/interval*interval, today)
				if !ok {
					return reminderOccurrence{}
				}
			} else {
				years := today.Year() - start.Year()
				candidate = addMonthsOnAnchorDay(start, 12*(years/interval*interval), r.Day)
			}
		}
	}
	scheduled := atPreferredTime(candidate)
	if scheduled.instant.Before(now) {
		// Never fall back to an already consumed occurrence at the date limit.
		return nextScheduleFromStart(r, preferredTime, candidate, location, start)
	}
	return scheduled
}
