package services

import (
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/i18n"
	"github.com/naiba/bonds/internal/models"
	"gorm.io/gorm"
)

var (
	ErrNotificationChannelNotFound = errors.New("notification channel not found")
	ErrInvalidVerificationToken    = errors.New("invalid verification token")
	// ErrNotificationChannelNotVerified 表示邮件渠道的地址尚未验证，不能启用。
	ErrNotificationChannelNotVerified = errors.New("notification channel is not verified")
)

type NotificationService struct {
	db       *gorm.DB
	mailer   Mailer
	sender   NotificationSender
	settings *SystemSettingService
}

func NewNotificationService(db *gorm.DB) *NotificationService {
	return &NotificationService{db: db}
}

func (s *NotificationService) SetMailer(mailer Mailer) {
	s.mailer = mailer
}

func (s *NotificationService) SetSender(sender NotificationSender) {
	s.sender = sender
}

func (s *NotificationService) SetSystemSettings(settings *SystemSettingService) {
	s.settings = settings
}

func (s *NotificationService) List(userID string) ([]dto.NotificationChannelResponse, error) {
	var channels []models.UserNotificationChannel
	if err := s.db.Where("user_id = ?", userID).Order("created_at DESC").Find(&channels).Error; err != nil {
		return nil, err
	}
	result := make([]dto.NotificationChannelResponse, len(channels))
	for i, ch := range channels {
		result[i] = toNotificationChannelResponse(&ch)
	}
	return result, nil
}

func (s *NotificationService) Create(userID string, req dto.CreateNotificationChannelRequest) (*dto.NotificationChannelResponse, error) {
	token := uuid.New().String()
	ch := models.UserNotificationChannel{
		UserID:            &userID,
		Type:              req.Type,
		Label:             strPtrOrNil(req.Label),
		Content:           req.Content,
		PreferredTime:     strPtrOrNil(req.PreferredTime),
		VerificationToken: &token,
	}
	if req.Type != "email" {
		ch.VerifiedAt = new(time.Now())
		ch.Active = true
	}
	if err := s.withReminderRecipient(userID, func(tx *gorm.DB) error {
		if err := tx.Create(&ch).Error; err != nil {
			return err
		}
		if !ch.Active {
			return nil
		}
		return scheduleAllContactReminders(tx, ch.ID, userID)
	}); err != nil {
		return nil, err
	}
	if req.Type == "email" && s.mailer != nil {
		locale := s.loadUserLocale(userID)
		subject, body := notificationVerificationContent(s.getAppURL(), ch.ID, token, locale)
		_ = s.mailer.Send(req.Content, subject, body)
	}

	resp := toNotificationChannelResponse(&ch)
	return &resp, nil
}

// Channel creation and edits share the recipient lock with date and
// timezone edits, even if there is no pending row to lock yet.
func (s *NotificationService) withReminderRecipient(userID string, write func(*gorm.DB) error) error {
	// SQLite ignores FOR UPDATE. Reserve its writer before reading the
	// recipient so a concurrent commit cannot invalidate this snapshot.
	return CalendarWriteTransaction(s.db, func(tx *gorm.DB) error {
		var user models.User
		if err := reminderWrite(tx).Select("id").First(&user, "id = ?", userID).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrNotificationChannelNotFound
			}
			return err
		}
		return write(tx)
	})
}

func (s *NotificationService) editChannel(id uint, userID string, edit func(*gorm.DB, *models.UserNotificationChannel) error) (*models.UserNotificationChannel, error) {
	var ch models.UserNotificationChannel
	err := s.withReminderRecipient(userID, func(tx *gorm.DB) error {
		// Read the latest preference before deciding whether to rebuild. A
		// concurrent edit may have committed while this request waited.
		if err := reminderWrite(tx).Where("id = ? AND user_id = ?", id, userID).First(&ch).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrNotificationChannelNotFound
			}
			return err
		}
		return edit(tx, &ch)
	})
	return &ch, err
}

// Save and reschedule in the same transaction. A failed rebuild must
// leave both the previous preference and its deliveries intact.
func saveChannel(tx *gorm.DB, ch *models.UserNotificationChannel, rebuild bool, fields ...string) error {
	if err := tx.Model(ch).Select(fields).Updates(ch).Error; err != nil {
		return err
	}
	if !ch.Active || !rebuild {
		return nil
	}
	if err := deletePendingReminders(tx, "user_notification_channel_id = ?", ch.ID); err != nil {
		return err
	}
	return scheduleAllContactReminders(tx, ch.ID, *ch.UserID)
}

// Only a user reset or a different destination starts a new period.
// Two edits under the channel lock can share a database timestamp.
func nextFailureReset(previous *time.Time, now time.Time) *time.Time {
	at := now.UTC().Truncate(time.Microsecond)
	if previous != nil && !at.After(*previous) {
		at = previous.UTC().Truncate(time.Microsecond).Add(time.Microsecond)
	}
	return &at
}

func (s *NotificationService) Update(id uint, userID string, req dto.UpdateNotificationChannelRequest) (*dto.NotificationChannelResponse, error) {
	// A failed repair only blocks edits that would retime an old delivery.
	channel := channelsForReminderScheduling(s.db.Model(&models.UserNotificationChannel{})).
		Select("id").Where("id = ? AND user_id = ?", id, userID)
	repairErr := reconcilePendingForChannels(s.db, channel)
	var verifyEmail bool
	ch, err := s.editChannel(id, userID, func(tx *gorm.DB, ch *models.UserNotificationChannel) error {
		targetChanged := ch.Content != req.Content
		verifyEmail = ch.Type == "email" && targetChanged
		// An implicit 09:00 and an explicit 09:00 must keep the same
		// pending delivery, including overdue retries.
		oldHour, oldMinute := parsePreferredNotificationTime(ch.PreferredTime)
		hour, minute := parsePreferredNotificationTime(&req.PreferredTime)
		preferredTimeChanged := oldHour != hour || oldMinute != minute
		ch.Label = strPtrOrNil(req.Label)
		ch.Content = req.Content
		ch.PreferredTime = strPtrOrNil(req.PreferredTime)
		fields := []string{"label", "content", "preferred_time"}
		// A replacement endpoint starts with its own failure count, even
		// for channels that do not require address verification.
		if targetChanged {
			ch.Fails = 0
			ch.FailureResetAt = nextFailureReset(ch.FailureResetAt, time.Now())
			ch.DisabledByFailures = false
			fields = append(fields, "fails", "failure_reset_at", "disabled_by_failures")
		}
		if verifyEmail {
			ch.VerificationToken = new(uuid.New().String())
			ch.VerifiedAt = nil
			ch.Active = false
			fields = append(fields, "verification_token", "verified_at", "active")
		}
		if err := saveChannel(tx, ch, false, fields...); err != nil {
			return err
		}
		if maintainsReminderSchedules(ch) && preferredTimeChanged {
			if repairErr != nil {
				return repairErr
			}
			return scheduleChannelReminders(tx, ch.ID, userID, true, nil)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if verifyEmail {
		s.resendChannelVerification(ch, userID)
	}
	resp := toNotificationChannelResponse(ch)
	return &resp, nil
}

func (s *NotificationService) Toggle(id uint, userID string) (*dto.NotificationChannelResponse, error) {
	ch, err := s.editChannel(id, userID, func(tx *gorm.DB, ch *models.UserNotificationChannel) error {
		if ch.Active {
			ch.Active = false
			return saveChannel(tx, ch, false, "active")
		}
		// 邮件渠道必须先证明地址归属才能启用。
		if ch.Type == "email" && ch.VerifiedAt == nil {
			verified, err := verifyOwnAccountAddress(tx, ch, userID)
			if err != nil {
				return err
			}
			if !verified {
				return ErrNotificationChannelNotVerified
			}
		}
		// A failure pause still maintains schedules, including due retries.
		// Rebuilding from now would discard them. Only a voluntary pause
		// makes the recipient newly eligible for future occurrences.
		rebuild := !ch.DisabledByFailures
		ch.Fails = 0
		ch.FailureResetAt = nextFailureReset(ch.FailureResetAt, time.Now())
		ch.DisabledByFailures = false
		ch.Active = true
		return saveChannel(tx, ch, rebuild, "active", "verified_at", "fails", "failure_reset_at", "disabled_by_failures")
	})
	if errors.Is(err, ErrNotificationChannelNotVerified) {
		s.resendChannelVerification(ch, userID)
	}
	if err != nil {
		return nil, err
	}
	resp := toNotificationChannelResponse(ch)
	return &resp, nil
}

// Callers hold the user lock. Only a permanent identity deletion removes
// selections and personal starts, even those left in a previous vault.
func deleteReminderRecipientData(tx *gorm.DB, userID string) error {
	// A delivery holding the channel can still insert a missing start for
	// a legacy series. Wait for its commit before clearing personal rows.
	if err := deleteNotificationChannels(tx, tx.Where("user_id = ?", userID)); err != nil {
		return err
	}
	for _, model := range []any{&models.ContactReminderStart{}, &models.ContactReminderSelectedUser{}} {
		if err := tx.Where("user_id = ?", userID).Delete(model).Error; err != nil {
			return err
		}
	}
	return nil
}

// Both delivery history and logs reference the channel with NO ACTION.
// Delete them under the same channel locks as the parent, including when
// the whole user is being removed.
func deleteNotificationChannels(tx *gorm.DB, scope *gorm.DB) error {
	channels := scope.Model(&models.UserNotificationChannel{}).Session(&gorm.Session{})
	var ids []uint
	if err := reminderWrite(channels).Order("id").Pluck("id", &ids).Error; err != nil {
		return err
	}
	for batch := range slices.Chunk(ids, reminderQueryBatchSize) {
		for _, child := range []any{&models.ContactReminderScheduled{}, &models.UserNotificationSent{}} {
			if err := tx.Where("user_notification_channel_id IN ?", batch).Delete(child).Error; err != nil {
				return err
			}
		}
		if err := tx.Delete(&models.UserNotificationChannel{}, batch).Error; err != nil {
			return err
		}
	}
	return nil
}

func (s *NotificationService) Delete(id uint, userID string) error {
	_, err := s.editChannel(id, userID, func(tx *gorm.DB, ch *models.UserNotificationChannel) error {
		if err := retainDeliveredReminderDays(tx, ch); err != nil {
			return err
		}
		return deleteNotificationChannels(tx, tx.Where("id = ?", ch.ID))
	})
	return err
}

func (s *NotificationService) Verify(id uint, userID, token string) error {
	_, err := s.editChannel(id, userID, func(tx *gorm.DB, ch *models.UserNotificationChannel) error {
		if ch.VerificationToken == nil || *ch.VerificationToken != token {
			return ErrInvalidVerificationToken
		}
		// Reopening a valid link must not reactivate a paused channel or
		// replace a due delivery (including one awaiting a retry).
		if ch.VerifiedAt != nil {
			return nil
		}
		ch.VerifiedAt = new(time.Now())
		ch.Active = true
		return saveChannel(tx, ch, true, "verified_at", "active")
	})
	return err
}

func (s *NotificationService) SendTest(id uint, userID string) error {
	var ch models.UserNotificationChannel
	if err := s.db.Where("id = ? AND user_id = ?", id, userID).First(&ch).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return ErrNotificationChannelNotFound
		}
		return err
	}

	locale := s.loadUserLocale(userID)
	subject := i18n.T(locale, "notification.channel.test.subject")
	body := i18n.T(locale, "notification.channel.test.body")
	var sendErr error

	switch ch.Type {
	case "email":
		if s.mailer != nil {
			sendErr = s.mailer.Send(ch.Content, subject, body)
		}
	case "shoutrrr", "telegram", "ntfy", "gotify", "webhook":
		if s.sender != nil {
			sendErr = s.sender.Send(ch.Content, subject, body)
		}
	}

	now := time.Now().UTC()
	sent := models.UserNotificationSent{
		UserNotificationChannelID: ch.ID,
		SentAt:                    now,
		SubjectLine:               subject,
		Payload:                   &body,
	}
	if sendErr != nil {
		errMsg := sendErr.Error()
		sent.Error = &errMsg
	}
	// The channel may be deleted while a test message is in flight.
	if _, err := s.editChannel(id, userID, func(tx *gorm.DB, _ *models.UserNotificationChannel) error { return tx.Create(&sent).Error }); err != nil {
		return err
	}
	return sendErr
}

func (s *NotificationService) ListLogs(id uint, userID string) ([]dto.NotificationLogResponse, error) {
	var ch models.UserNotificationChannel
	if err := s.db.Where("id = ? AND user_id = ?", id, userID).First(&ch).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrNotificationChannelNotFound
		}
		return nil, err
	}
	var logs []models.UserNotificationSent
	if err := s.db.Where("user_notification_channel_id = ?", id).Order("sent_at DESC").Find(&logs).Error; err != nil {
		return nil, err
	}
	result := make([]dto.NotificationLogResponse, len(logs))
	for i, l := range logs {
		result[i] = dto.NotificationLogResponse{
			ID:          l.ID,
			SentAt:      responseTime(l.SentAt),
			SubjectLine: l.SubjectLine,
			Payload:     ptrToStr(l.Payload),
			Error:       ptrToStr(l.Error),
			CreatedAt:   responseTime(l.CreatedAt),
		}
	}
	return result, nil
}

func (s *NotificationService) ScheduleAllContactReminders(channelID uint, userID string) error {
	return s.withReminderRecipient(userID, func(tx *gorm.DB) error {
		return scheduleAllContactReminders(tx, channelID, userID)
	})
}

// verifyOwnAccountAddress 把“地址就是该用户已验证的登录邮箱”视为已证明归属，
// 并把渠道标记为已验证。这也是 SMTP 配置之前创建的渠道（当时发不出验证邮件）
// 仍能启用的途径。
func verifyOwnAccountAddress(tx *gorm.DB, ch *models.UserNotificationChannel, userID string) (bool, error) {
	var user models.User
	if err := tx.First(&user, "id = ?", userID).Error; err != nil {
		return false, err
	}
	// EmailVerifiedAt 也会在未证明归属时被填上（见 User.EmailOwnershipUnproven），
	// 只凭它放行会让借邀请链接或免验证注册占用的邮箱直接收到提醒邮件。
	if user.EmailVerifiedAt == nil || user.EmailOwnershipUnproven || !strings.EqualFold(strings.TrimSpace(user.Email), strings.TrimSpace(ch.Content)) {
		return false, nil
	}
	now := time.Now()
	ch.VerifiedAt = &now
	return true, nil
}

// resendChannelVerification 给尚未验证的邮件渠道重发验证邮件，沿用已有的验证令牌。
func (s *NotificationService) resendChannelVerification(ch *models.UserNotificationChannel, userID string) {
	if s.mailer == nil {
		return
	}
	if ch.VerificationToken == nil {
		token := uuid.New().String()
		if err := s.db.Model(ch).Update("verification_token", token).Error; err != nil {
			return
		}
		ch.VerificationToken = &token
	}
	subject, body := notificationVerificationContent(s.getAppURL(), ch.ID, *ch.VerificationToken, s.loadUserLocale(userID))
	_ = s.mailer.Send(ch.Content, subject, body)
}
