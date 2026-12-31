package services

import (
	"errors"
	"fmt"
	"html"
	"log"
	"time"

	calendarPkg "github.com/naiba/bonds/internal/calendar"
	"github.com/naiba/bonds/internal/i18n"
	"github.com/naiba/bonds/internal/models"
	"github.com/naiba/bonds/internal/utils"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

func (s *ReminderSchedulerService) processOne(scheduled *models.ContactReminderScheduled) {
	defer func() {
		if recovered := recover(); recovered != nil {
			log.Printf("[reminder-scheduler] Panic processing scheduled reminder %d: %v", scheduled.ID, recovered)
		}
	}()

	// A label edit leaves the pending instant unchanged. Claim the scanned
	// pair before reading the message so an edit committed before the claim
	// is reflected in both the provider request and its receipt.
	claim, err := claimReminderDelivery(s.db, scheduled)
	if err != nil {
		log.Printf("[reminder-scheduler] Claim scheduled reminder %d: %v", scheduled.ID, err)
		return
	}
	if claim == nil {
		return
	}
	resultOwnsClaim := false
	defer func() {
		if resultOwnsClaim {
			claim.finishAttempt()
		} else {
			claim.release()
		}
	}()

	current, eligible, err := s.loadEligibleSchedule(scheduled, claim)
	if err != nil {
		log.Printf("[reminder-scheduler] Load delivery eligibility for scheduled reminder %d: %v", scheduled.ID, err)
		return
	}
	if current == nil {
		return
	}
	invalidDate := hasLunarReminderSource(&current.ContactReminder) && !hasReminderDate(&current.ContactReminder)
	if !eligible || invalidDate {
		// Materialized schedules are not authorization: membership and audience may change after scheduling.
		if err := s.discardIneligibleSchedule(current, invalidDate); err != nil {
			log.Printf("[reminder-scheduler] Discard ineligible scheduled reminder %d: %v", current.ID, err)
		}
		return
	}

	channel := &current.UserNotificationChannel
	reminder := &current.ContactReminder
	locale, enableAltCalendar := reminderDeliveryLocale(channel.User)
	user := channel.User
	if user == nil {
		return
	}
	contact := &reminder.Contact
	contactName := utils.FormatContactName(user.NameOrder, contact, i18n.T(locale, "reminder.unknown_contact"))
	// A gap can push the send past midnight without moving the event.
	localDelivery := scheduledReminderDay(current, userLocation(channel.User))
	subject, htmlBody := reminderDeliveryContent(reminder, localDelivery, locale, enableAltCalendar, contactName)

	// If storage goes offline during the provider call, a later retry
	// can still clear failures known to precede this attempt.
	var lastFailure reminderFailure
	if channel.Fails > 0 {
		lastFailure, err = lastReminderFailure(s.db, channel.ID)
		if err != nil {
			log.Printf("[reminder-scheduler] Read failure history for channel %d: %v", channel.ID, err)
			return
		}
	}

	// Loading recipients and formatting can overlap an in-place correction.
	// Commit the attempt against this exact instant as the last step before
	// dispatch. A conditional write serializes with both SQLite and Postgres
	// editors without holding their locks across external I/O.
	// A channel can be paused or its owner removed after the preload.
	// A merge may keep the same schedule and label but change its owner.
	// Match all FormatContactName inputs, including NULL parts and the
	// recipient template, so a rename leaves the row due for a fresh scan.
	eligibleChannels := reminderRecipients(s.db).Select("ch.id").
		Joins("JOIN user_notification_channels ch ON ch.user_id = v.user_id").
		Where("r.id = ? AND ch.id = ? AND ch.user_id = ? AND ch.active = ?", reminder.ID, channel.ID, channel.UserID, true).
		Where("r.label = ? AND ch.type = ? AND ch.content = ?", reminder.Label, channel.Type, channel.Content).
		Joins("JOIN users u ON u.id = ch.user_id").
		Where("COALESCE(u.name_order, '') = ? AND COALESCE(u.locale, '') = ? AND COALESCE(u.enable_alternative_calendar, false) = ?", user.NameOrder, user.Locale, user.EnableAlternativeCalendar).
		Where(map[string]any{
			"ch.failure_reset_at": channel.FailureResetAt,
			"c.id":                contact.ID, "c.vault_id": contact.VaultID,
			"c.first_name": contact.FirstName, "c.middle_name": contact.MiddleName, "c.last_name": contact.LastName,
			"c.maiden_name": contact.MaidenName, "c.nickname": contact.Nickname,
			"c.prefix": contact.Prefix, "c.suffix": contact.Suffix,
		})
	if current.DueSince == nil {
		current.DueSince = &current.ScheduledAt
	}
	// A previous sender can confirm after its lease was reaped. Never
	// dispatch a replacement while that confirmation awaits local recovery.
	confirmedDelivery := s.db.Model(&models.ContactReminderDeliveryClaim{}).Select("1").
		Where("contact_reminder_id = ? AND user_notification_channel_id = ? AND receipt IS NOT NULL", reminder.ID, channel.ID)
	attempt := pendingDelivery(s.db, current).
		Where("EXISTS (?)", s.db.Model(&models.ContactReminderDeliveryClaim{}).Select("1").Where("id = ? AND receipt IS NULL", claim.id)).
		Where("NOT EXISTS (?)", confirmedDelivery).
		Where("start_date IS NOT NULL").
		Where("contact_reminder_id = ? AND user_notification_channel_id IN (?)", reminder.ID, eligibleChannels).
		Update("due_since", current.DueSince)
	if attempt.Error != nil {
		log.Printf("[reminder-scheduler] Start delivery for scheduled reminder %d: %v", current.ID, attempt.Error)
		return
	}
	if attempt.RowsAffected == 0 {
		return
	}
	sendErr := s.sendReminder(channel, subject, htmlBody)
	if latest := claim.observeResult(channel, sendErr); latest.ID > lastFailure.ID {
		lastFailure = latest
	}
	// SentAt records the local observation, not the order across replicas.
	sentAt := s.db.NowFunc().UTC()
	if sendErr != nil {
		message := sendErr.Error()
		save := func() error { return s.handleFailure(claim, channel, subject, htmlBody, message, sentAt) }
		if err := save(); err != nil {
			// A later acceptance retires this rejection from the streak,
			// but a rolled-back attempt still needs its history entry.
			if err := save(); err != nil {
				log.Printf("[reminder-scheduler] Record failed delivery for scheduled reminder %d: %v", current.ID, err)
				claim.retryResult = save
			}
		}
		resultOwnsClaim = true
		return
	}
	// Once the provider accepts, a failed history write is never a reason
	// to send again. Keep the claim until its receipt has committed.
	resultOwnsClaim = true
	if err := claim.confirm(current, localDelivery, subject, htmlBody, sentAt, lastFailure); err != nil {
		log.Printf("[reminder-scheduler] Record successful delivery for scheduled reminder %d: %v", current.ID, err)
	}
}

func (s *ReminderSchedulerService) loadEligibleSchedule(scanned *models.ContactReminderScheduled, claim *reminderDeliveryClaim) (*models.ContactReminderScheduled, bool, error) {
	var scheduled models.ContactReminderScheduled
	// Reconciliation can move this ID into the future after the due scan.
	// Match the scanned instant at database precision (microseconds on
	// PostgreSQL) and leave changed rows pending for the next scan.
	// Our own claim is already committed. A sender outside this pool
	// must also pass this check before it can call the provider.
	foreign := s.db.Model(&models.ContactReminderDeliveryClaim{}).Select("1").
		Where("user_notification_channel_id = ? AND receipt IS NULL AND id NOT IN ?", claim.channelID, claim.localChannelClaims())
	err := s.db.Preload("ContactReminder.Contact").Preload("UserNotificationChannel.User").
		Where("NOT EXISTS (?)", foreign).
		Where("id = ? AND scheduled_at = ? AND start_date IS NOT NULL", scanned.ID, scanned.ScheduledAt).
		Where("contact_reminder_id = ? AND user_notification_channel_id = ?", scanned.ContactReminderID, scanned.UserNotificationChannelID).
		First(&scheduled).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("load schedule: %w", err)
	}
	// A delayed acceptance may undo an automatic pause. Keep other rows
	// from the same scan pending until eligibility can be checked again.
	if !scheduled.UserNotificationChannel.Active && scheduled.UserNotificationChannel.DisabledByFailures {
		return nil, false, nil
	}
	if scheduled.TriggeredAt != nil || !scheduled.UserNotificationChannel.Active || scheduled.UserNotificationChannel.UserID == nil {
		return &scheduled, false, nil
	}

	userID := *scheduled.UserNotificationChannel.UserID
	var membershipCount int64
	if err := s.db.Model(&models.UserVault{}).
		Where("vault_id = ? AND user_id = ?", scheduled.ContactReminder.Contact.VaultID, userID).
		Count(&membershipCount).Error; err != nil {
		return nil, false, fmt.Errorf("check vault membership: %w", err)
	}
	if membershipCount == 0 {
		return &scheduled, false, nil
	}
	audience := reminderAudienceOrDefault(scheduled.ContactReminder.Audience)
	if audience == models.ReminderAudienceAllVaultUsers {
		return &scheduled, true, nil
	}
	if audience != models.ReminderAudienceSelectedUsers {
		return &scheduled, false, nil
	}

	var recipientCount int64
	if err := s.db.Model(&models.ContactReminderSelectedUser{}).
		Where("contact_reminder_id = ? AND user_id = ?", scheduled.ContactReminderID, userID).
		Count(&recipientCount).Error; err != nil {
		return nil, false, fmt.Errorf("check selected recipient: %w", err)
	}
	return &scheduled, recipientCount > 0, nil
}

func pendingDelivery(db *gorm.DB, row *models.ContactReminderScheduled) *gorm.DB {
	return db.Model(&models.ContactReminderScheduled{}).
		Where("id = ? AND scheduled_at = ? AND triggered_at IS NULL", row.ID, row.ScheduledAt)
}

func (s *ReminderSchedulerService) discardIneligibleSchedule(row *models.ContactReminderScheduled, invalidDate bool) error {
	pending := pendingDelivery(s.db, row).
		Where("contact_reminder_id = ? AND user_notification_channel_id = ?", row.ContactReminderID, row.UserNotificationChannelID)
	if invalidDate {
		// A concurrent correction may retain the same delivery instant.
		r := &row.ContactReminder
		unchanged := s.db.Model(&models.ContactReminder{}).Select("1").Where(map[string]any{
			"id": row.ContactReminderID, "calendar_type": r.CalendarType,
			"year": r.Year, "month": r.Month, "day": r.Day,
			"original_year": r.OriginalYear, "original_month": r.OriginalMonth, "original_day": r.OriginalDay,
		})
		pending = pending.Where("EXISTS (?)", unchanged)
	} else {
		// The audience and its selection can come from different commits.
		// Recheck eligibility in the DELETE so an expansion keeps due rows.
		channels := reminderRecipientChannels(s.db, row.ContactReminderID, reminderRecipients(s.db))
		pending = pending.Where("user_notification_channel_id NOT IN (?)", channels)
	}
	return pending.Delete(&models.ContactReminderScheduled{}).Error
}

func reminderDeliveryLocale(user *models.User) (string, bool) {
	if user == nil {
		return i18n.Default, false
	}
	locale := user.Locale
	if locale == "" {
		locale = i18n.Default
	}
	return locale, user.EnableAlternativeCalendar
}

func reminderDeliveryContent(reminder *models.ContactReminder, scheduledAt time.Time, locale string, enableAltCalendar bool, contactName string) (string, string) {
	date := formatReminderDate(reminder, scheduledAt, enableAltCalendar)
	params := map[string]string{"label": reminder.Label, "contact": contactName, "date": date}
	subject := i18n.Tt(locale, "reminder.subject", params)
	// 正文是 HTML（模板自带 <p>/<strong>），而标签和联系人姓名是 vault 成员随手填的文本，
	// 邮件还会发给其他成员：不转义的话可以往别人收到的邮件里塞链接、图片。
	// 标题是纯文本邮件头，保持原样。
	htmlParams := map[string]string{
		"label":   html.EscapeString(reminder.Label),
		"contact": html.EscapeString(contactName),
		"date":    html.EscapeString(date),
	}
	body := i18n.Tt(locale, "reminder.body", htmlParams)
	return subject, body
}

func (s *ReminderSchedulerService) sendReminder(channel *models.UserNotificationChannel, subject, body string) error {
	switch channel.Type {
	case "email":
		return s.mailer.Send(channel.Content, subject, body)
	case "shoutrrr", "telegram", "ntfy", "gotify", "webhook":
		if s.sender == nil {
			return fmt.Errorf("notification sender is not configured for channel %d", channel.ID)
		}
		return s.sender.Send(channel.Content, subject, body)
	default:
		return fmt.Errorf("unknown notification channel type %q", channel.Type)
	}
}

// A provider may return after the channel has been redirected. The attempt
// still belongs in the log, but only its destination owns the failure streak.
// Label and preferred-time edits do not change that destination.
func sameDeliveryTarget(sent, current *models.UserNotificationChannel) bool {
	return sent.ID == current.ID && sent.Type == current.Type && sent.Content == current.Content &&
		sent.UserID != nil && current.UserID != nil && *sent.UserID == *current.UserID
}

func recordReminderSuccess(tx *gorm.DB, deliveryID uint, scheduled *models.ContactReminderScheduled, receipt *reminderReceipt, confirm bool) error {
	day, now := receipt.Day, time.Time(receipt.SentAt)
	// Editors lock the parent before replacing pending rows. Lock the
	// reminder, then channel, before touching the schedule too. Taking
	// the schedule first can deadlock after the message has gone out.
	var reminder models.ContactReminder
	parent := reminderWrite(tx).Where("id = ?", scheduled.ContactReminderID).Limit(1).Find(&reminder)
	if parent.Error != nil {
		return parent.Error
	}
	// The parent lock serializes this marker with reminder removal. Roll
	// it back together with the claim, counter and successor on any error.
	if parent.RowsAffected != 0 {
		accepted := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&models.ContactReminderAcceptance{DeliveryID: deliveryID, ContactReminderID: reminder.ID})
		if accepted.Error != nil || accepted.RowsAffected == 0 {
			return accepted.Error
		}
	}
	var channel models.UserNotificationChannel
	if err := reminderWrite(tx).Preload("User").First(&channel, scheduled.UserNotificationChannelID).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			// The channel was removed while the provider was sending.
			// Keep the original local day without recreating its logs or
			// schedules. A deleted user or replaced series cannot inherit it.
			if parent.RowsAffected == 0 || reminderDateChanged(&reminder, receipt.originalSeries()) || !hasReminderDate(&reminder) {
				return nil
			}
			viewer, err := GetCalendarViewer(reminderWrite(tx), receipt.UserID)
			if errors.Is(err, ErrUserNotFound) {
				return nil
			}
			if err != nil {
				return err
			}
			if err := retainDeliveredReminderDay(tx, &reminder, viewer, day); err != nil {
				return err
			}
			// The parent still owns the acceptance. Count it in the same
			// transaction that consumes the receipt, without reviving the channel.
			return trackReminderAcceptance(tx, &reminder, now)
		}
		return err
	}
	// The channel owns its delivery history and failure count. Disabling
	// the annual reminder while sending must not erase that outcome.
	if channel.UserID == nil || *channel.UserID != receipt.UserID {
		return nil
	}
	history := models.UserNotificationSent{UserNotificationChannelID: channel.ID, ReminderDeliveryID: &deliveryID,
		SentAt: now, SubjectLine: receipt.Subject, Payload: &receipt.Body}
	// Consuming the claim already selected one writer. A SQLite table
	// rebuilt for foreign keys need not have the separate unique index.
	if err := tx.Create(&history).Error; err != nil {
		return fmt.Errorf("create success log: %w", err)
	}
	if confirm {
		if err := confirmChannelSuccess(tx, &channel, receipt); err != nil {
			return err
		}
	}
	if parent.RowsAffected == 0 {
		return nil
	}
	result := pendingDelivery(tx, scheduled).
		Updates(map[string]any{"triggered_at": now, "start_date": day.Format(time.DateOnly)})
	if result.Error != nil {
		return fmt.Errorf("mark schedule triggered: %w", result.Error)
	}
	if result.RowsAffected == 0 {
		// Sending runs outside the transaction. A rebuild may have
		// replaced the pending row while the mailer was in flight.
		if err := recordRebuiltDelivery(tx, scheduled, &channel, &reminder, day, now); err != nil {
			return err
		}
	}
	if err := trackReminderAcceptance(tx, &reminder, now); err != nil {
		return err
	}
	if result.RowsAffected == 0 {
		return nil // The replacement, if any, owns the next delivery.
	}
	return rescheduleRecurringReminder(tx, scheduled, &channel, &reminder)
}

func trackReminderAcceptance(tx *gorm.DB, reminder *models.ContactReminder, now time.Time) error {
	tracking := tx.Model(reminder)
	// A delivery must not look like an edit when checking one-time
	// consumption or recovering an imported lunar series start.
	if reminder.Type == "one_time" || lacksLunarSourceYear(reminder) {
		tracking = tracking.Omit("UpdatedAt")
	}
	// The parent is locked. Count every distinct provider acceptance but
	// don't move the last success back when an earlier channel recovers.
	updates := map[string]any{"number_times_triggered": gorm.Expr("number_times_triggered + 1")}
	if reminder.LastTriggeredAt == nil || now.After(*reminder.LastTriggeredAt) {
		updates["last_triggered_at"] = now
	}
	if err := tracking.Updates(updates).Error; err != nil {
		return fmt.Errorf("update reminder tracking: %w", err)
	}
	return nil
}

// Preserve a successful delivery without reviving deleted reminders or
// advancing an already consumed row. A different date may be an edit or
// the next occurrence, so only consume a replacement for the same day.
func recordRebuiltDelivery(tx *gorm.DB, sent *models.ContactReminderScheduled, channel *models.UserNotificationChannel, reminder *models.ContactReminder, day, now time.Time) error {
	history := models.ContactReminderScheduled{ID: sent.ID, UserNotificationChannelID: channel.ID, ContactReminderID: reminder.ID,
		ScheduledAt: sent.ScheduledAt, DueSince: sent.DueSince, StartDate: new(day.Format(time.DateOnly)), TriggeredAt: &now, CreatedAt: sent.CreatedAt}
	// A correction can reuse the ID for a different instant while the
	// transport is sending. Keep its future row and log the original
	// delivery separately. Only one sender advances a shared occurrence.
	var current models.ContactReminderScheduled
	found := tx.Where("id = ?", sent.ID).Limit(1).Find(&current)
	if found.Error != nil {
		return found.Error
	}
	if found.RowsAffected != 0 {
		if current.TriggeredAt != nil {
			return nil
		}
		history.ID = 0
	}
	insert := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&history)
	if insert.Error != nil || insert.RowsAffected == 0 {
		return insert.Error
	}

	// A later pending occurrence may sort before the replacement by ID.
	// Match the sent civil day in the channel's current zone.
	pending, err := pendingOnReminderDay(tx, reminder.ID, channel.ID, day, userLocation(channel.User))
	if err != nil || pending == nil {
		return err
	}
	deleted := tx.Where("id = ? AND triggered_at IS NULL", pending.ID).Delete(&models.ContactReminderScheduled{})
	if deleted.Error != nil || deleted.RowsAffected == 0 {
		return deleted.Error
	}
	return rescheduleRecurringReminder(tx, pending, channel, reminder)
}

func (s *ReminderSchedulerService) handleFailure(claim *reminderDeliveryClaim, channel *models.UserNotificationChannel, subject, body, errMsg string, now time.Time) error {
	return s.db.Transaction(func(tx *gorm.DB) error {
		// Consume the claim in the same transaction as the failure. After
		// a lost commit reply only a rollback leaves this attempt to retry.
		released := tx.Where("receipt IS NULL").Delete(&models.ContactReminderDeliveryClaim{}, claim.id)
		if released.Error != nil {
			return released.Error
		}
		if released.RowsAffected == 0 {
			// Expiry can also remove a live claim. Distinguish that case
			// from a committed failure without touching a replacement owner.
			var logged int64
			if err := tx.Model(&models.UserNotificationSent{}).Where("reminder_delivery_id = ?", claim.id).Count(&logged).Error; err != nil || logged != 0 {
				return err
			}
		}
		// Deletion may have completed while the provider was responding.
		var current models.UserNotificationChannel
		result := reminderWrite(tx).Where("id = ?", channel.ID).Limit(1).Find(&current)
		if result.Error != nil || result.RowsAffected == 0 {
			return result.Error
		}
		attempt := models.UserNotificationSent{
			UserNotificationChannelID: channel.ID, ReminderDeliveryID: &claim.id,
			SentAt: now, SubjectLine: subject, Payload: &body, Error: &errMsg,
		}
		if err := tx.Create(&attempt).Error; err != nil {
			return fmt.Errorf("create failure log: %w", err)
		}
		if !claim.publishFailure(attempt.ID, &current) {
			// Keep the delivery ID for retries after a lost commit reply,
			// even when a redirect or later acceptance precludes counting it.
			return tx.Model(&attempt).UpdateColumn("excluded_from_streak", true).Error
		}
		newFails := current.Fails + 1
		updates := map[string]interface{}{"fails": newFails}
		disable := newFails >= maxChannelFails && current.Active
		if disable {
			updates["active"] = false
			updates["disabled_by_failures"] = true
		}
		if err := tx.Model(&current).Updates(updates).Error; err != nil {
			return fmt.Errorf("increment channel failures: %w", err)
		}
		if disable {
			log.Printf("[reminder-scheduler] Channel %d auto-disabled after %d failures", channel.ID, newFails)
		}
		return nil
	})
}

func rescheduleRecurringReminder(db *gorm.DB, scheduled *models.ContactReminderScheduled, channel *models.UserNotificationChannel, reminder *models.ContactReminder) error {
	if reminder.Type == "one_time" {
		return nil
	}
	location := userLocation(channel.User)
	base := scheduled.ScheduledAt.In(location)
	start, err := ensureReminderStart(db, reminder, channel.User, base)
	if err != nil {
		return err
	}
	day := scheduledReminderDay(scheduled, location)
	var nextSchedule reminderOccurrence
	// A retained due attempt can be off the newly edited interval. Seek
	// from the series start after this day, just like calendar expansion.
	// 0001-01-01 UTC is both a valid series start and Go's zero time.
	if reminderInterval(reminder) > 1 && hasReminderDate(reminder) {
		tomorrow := atLocalReminderTime(day.AddDate(0, 0, 1), 0, 0, location)
		nextSchedule = scheduleFromStart(reminder, channel.PreferredTime, tomorrow, start)
	} else {
		nextSchedule = nextScheduleFromStart(reminder, channel.PreferredTime, day, location, start)
	}
	next, err := undeliveredReminderSchedule(db, reminder, channel, nextSchedule, start)
	// The provider already accepted this occurrence. A retry cannot
	// extend SQLite's timestamp range. Record the delivery so a later
	// preference change can rebuild from the correct day. Other failures
	// must leave the receipt available for recovery.
	if errors.Is(err, errReminderInstantOutOfRange) {
		log.Printf("[reminder-scheduler] Cannot schedule successor of delivery %d: %v", scheduled.ID, err)
		return nil
	}
	if err != nil || next == nil {
		return err
	}
	// A rebuild or upgrade may already have scheduled the successor.
	return createPendingReminderOnce(db, next, location)
}

func nextRecurringSchedule(reminder *models.ContactReminder, preferredTime *string, base time.Time, location *time.Location) (time.Time, bool) {
	next := nextScheduleFromStart(reminder, preferredTime, civilDay(base.In(location)), location, reminderSeriesStart(reminder, base))
	return next.instant, next.valid
}

func nextScheduleFromStart(reminder *models.ContactReminder, preferredTime *string, base time.Time, location *time.Location, start time.Time) reminderOccurrence {
	// 频率小于 1 时“下一次”会等于（甚至早于）本次，调度器每一轮都会重发同一条提醒。
	// 接口层已拒绝这种取值，这里兜底的是历史数据和导入数据（Monica 导出里可能是 0）。
	frequency := reminderInterval(reminder)
	// Advance calendar days before attaching the preferred time. AddDate
	// in the recipient's zone can itself land in a skipped hour.
	// An unrepresentable successor must not roll back a successful
	// delivery. Bound intervals before multiplication, including old rows.
	remainingYears := lastCalendarYear - base.Year()
	var next time.Time
	switch reminder.Type {
	case "recurring_week":
		if frequency > (remainingYears+1)*53 {
			return reminderOccurrence{}
		}
		next = base.AddDate(0, 0, frequency*7)
	case "recurring_month":
		if frequency > remainingYears*12+int(time.December-base.Month()) {
			return reminderOccurrence{}
		}
		// A legacy delivery can predate the stored series date. Use
		// its local day, never day 1 from Go's zero time.
		if !hasReminderDate(reminder) {
			start = base
		}
		day := reminderMonthDay(reminder, start)
		next = addMonthsOnAnchorDay(base, frequency, &day)
	case "recurring_year":
		// A lunar year can begin in the preceding Gregorian year.
		if frequency > remainingYears+1 {
			return reminderOccurrence{}
		}
		if hasLunarReminderSource(reminder) {
			yearly, ok := calcNextYearlySchedule(reminder, base, time.UTC)
			if !ok {
				// An exhausted lunar series has no Gregorian fallback.
				return reminderOccurrence{}
			}
			next = yearly
		} else {
			next = addMonthsOnAnchorDay(base, 12*frequency, reminder.Day)
		}
	default:
		return reminderOccurrence{}
	}
	if !ValidCalendarYear(next.Year()) {
		return reminderOccurrence{}
	}
	hour, minute := parsePreferredNotificationTime(preferredTime)
	return occurrenceAt(next, atLocalReminderTime(next, hour, minute, location))
}

func calcNextYearlySchedule(reminder *models.ContactReminder, now time.Time, location *time.Location) (time.Time, bool) {
	if !hasLunarReminderSource(reminder) {
		return time.Time{}, false
	}
	converter, ok := calendarPkg.Get(calendarPkg.Lunar)
	if !ok {
		return time.Time{}, false
	}
	year := calendarYearForGregorianDate(converter, now)
	next, ok := lunarReminderOnOrAfter(reminder, converter, year, civilDay(now).AddDate(0, 0, 1))
	if !ok {
		return time.Time{}, false
	}
	return atLocalReminderTime(next, now.Hour(), now.Minute(), location), true
}

// addMonthsOnAnchorDay 把 base 往后推 months 个月，日子取提醒自己的锚点日，
// 并截断到目标月份的天数。
//
// 不能用 base.AddDate(0, months, 0)：1 月 31 日 + 1 个月会被规整成 3 月 3 日，
// 之后每一次都从 3 日接着推，月底的提醒就永久漂走了；2 月 29 日的每年提醒同理
// 会漂到 3 月 1 日。锚点日缺失时退回 base 当天的日子。
func addMonthsOnAnchorDay(base time.Time, months int, anchorDay *int) time.Time {
	day := base.Day()
	if anchorDay != nil && *anchorDay >= 1 && *anchorDay <= 31 {
		day = *anchorDay
	}
	firstOfTarget := time.Date(base.Year(), base.Month(), 1, base.Hour(), base.Minute(), 0, 0, base.Location()).AddDate(0, months, 0)
	if lastDay := firstOfTarget.AddDate(0, 1, -1).Day(); day > lastDay {
		day = lastDay
	}
	return time.Date(firstOfTarget.Year(), firstOfTarget.Month(), day, base.Hour(), base.Minute(), 0, 0, base.Location())
}
