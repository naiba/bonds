package services

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/i18n"
	"github.com/naiba/bonds/internal/models"
	userTimezone "github.com/naiba/bonds/internal/timezone"
	"gorm.io/gorm"
)

var (
	ErrInvalidNameOrder      = errors.New("name_order must contain at least one variable like %first_name%")
	ErrInvalidWeekStart      = errors.New("week_start must be sunday or monday")
	ErrInvalidViewPreference = errors.New("invalid view preference")
	ErrInvalidTimezone       = errors.New("timezone is not a valid IANA timezone")

	// ErrUnsupportedLocale is returned when a caller tries to persist a locale
	// code that the embedded i18n bundle does not load. Without this guard the
	// preference would silently be ignored at translation time (the UI falls
	// back to English), making the saved value look like a no-op to the user.
	ErrUnsupportedLocale = errors.New("locale is not supported")

	// validNameOrderVars lists all allowed template variables for name_order.
	validNameOrderVars = map[string]bool{
		"first_name":  true,
		"last_name":   true,
		"middle_name": true,
		"nickname":    true,
		"maiden_name": true,
	}
)

type PreferenceService struct {
	db *gorm.DB
}

func NewPreferenceService(db *gorm.DB) *PreferenceService {
	return &PreferenceService{db: db}
}

func (s *PreferenceService) Get(userID string) (*dto.PreferencesResponse, error) {
	var user models.User
	if err := s.db.First(&user, "id = ?", userID).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrUserNotFound
		}
		return nil, err
	}
	tz := userTimezone.Default
	if user.Timezone != nil {
		if normalized, err := userTimezone.Normalize(*user.Timezone); err == nil {
			tz = normalized
		}
	}
	columns := defaultContactListColumns()
	if err := json.Unmarshal([]byte(user.ContactListColumns), &columns); err != nil || !validContactListColumns(columns) {
		columns = defaultContactListColumns()
	}
	return &dto.PreferencesResponse{
		NameOrder:                 user.NameOrder,
		DateFormat:                user.DateFormat,
		WeekStart:                 normalizedWeekStart(user.WeekStart),
		Timezone:                  tz,
		Locale:                    user.Locale,
		NumberFormat:              user.NumberFormat,
		DistanceFormat:            user.DistanceFormat,
		DefaultMapSite:            user.DefaultMapSite,
		HelpShown:                 user.HelpShown,
		EnableAlternativeCalendar: user.EnableAlternativeCalendar,
		ContactSortOrder:          normalizedChoice(user.ContactSortOrder, "name", "name", "first_met_at", "updated_at"),
		ContactListColumns:        columns,
		DashboardTab:              normalizedChoice(user.DashboardTab, "feed", "feed", "activities", "life_metrics"),
		TaskView:                  normalizedChoice(user.TaskView, "list", "list", "kanban"),
		TaskSort:                  normalizedChoice(user.TaskSort, "custom", "custom", "due_date"),
		Theme:                     normalizedChoice(user.Theme, "system", "light", "dark", "system"),
	}, nil
}

func (s *PreferenceService) UpdateNameOrder(userID string, req dto.UpdateNameOrderRequest) error {
	if err := ValidateNameOrder(req.NameOrder); err != nil {
		return err
	}
	return s.db.Model(&models.User{}).Where("id = ?", userID).Update("name_order", req.NameOrder).Error
}

func (s *PreferenceService) UpdateDateFormat(userID string, req dto.UpdateDateFormatRequest) error {
	return s.db.Model(&models.User{}).Where("id = ?", userID).Update("date_format", req.DateFormat).Error
}

func (s *PreferenceService) UpdateTimezone(userID string, req dto.UpdateTimezoneRequest) error {
	timezone, err := userTimezone.Normalize(req.Timezone)
	if err != nil {
		return ErrInvalidTimezone
	}
	return s.updatePreferences(userID, map[string]any{"timezone": timezone})
}

func (s *PreferenceService) UpdateLocale(userID string, req dto.UpdateLocaleRequest) error {
	if !i18n.IsSupported(req.Locale) {
		return ErrUnsupportedLocale
	}
	return s.db.Model(&models.User{}).Where("id = ?", userID).Update("locale", req.Locale).Error
}

func (s *PreferenceService) UpdateNumberFormat(userID string, req dto.UpdateNumberFormatRequest) error {
	return s.db.Model(&models.User{}).Where("id = ?", userID).Update("number_format", req.NumberFormat).Error
}

func (s *PreferenceService) UpdateDistanceFormat(userID string, req dto.UpdateDistanceFormatRequest) error {
	return s.db.Model(&models.User{}).Where("id = ?", userID).Update("distance_format", req.DistanceFormat).Error
}

func (s *PreferenceService) UpdateMapsPreference(userID string, req dto.UpdateMapsPreferenceRequest) error {
	return s.db.Model(&models.User{}).Where("id = ?", userID).Update("default_map_site", req.DefaultMapSite).Error
}

func (s *PreferenceService) UpdateHelpShown(userID string, req dto.UpdateHelpShownRequest) error {
	return s.db.Model(&models.User{}).Where("id = ?", userID).Update("help_shown", req.HelpShown).Error
}

func ValidateNameOrder(nameOrder string) error {
	foundVar, err := validateNameOrderSegment(nameOrder, false)
	if err != nil {
		return err
	}
	if !foundVar {
		return ErrInvalidNameOrder
	}
	return nil
}

func validateNameOrderSegment(segment string, inConditional bool) (bool, error) {
	foundVar := false
	for i := 0; i < len(segment); {
		switch segment[i] {
		case '%':
			end := strings.IndexByte(segment[i+1:], '%')
			if end < 0 {
				return false, fmt.Errorf("%w: unmatched %% in name_order", ErrInvalidNameOrder)
			}
			varName := segment[i+1 : i+1+end]
			if !validNameOrderVars[varName] {
				return false, fmt.Errorf("%w: unknown variable in name_order: %%%s%%", ErrInvalidNameOrder, varName)
			}
			foundVar = true
			i += end + 2
		case '{':
			if inConditional {
				return false, fmt.Errorf("%w: nested conditional blocks are not allowed", ErrInvalidNameOrder)
			}
			end := strings.IndexByte(segment[i+1:], '}')
			if end < 0 {
				return false, fmt.Errorf("%w: unclosed conditional block", ErrInvalidNameOrder)
			}
			block := segment[i+1 : i+1+end]
			blockFoundVar, err := validateNameOrderConditional(block)
			if err != nil {
				return false, err
			}
			foundVar = foundVar || blockFoundVar
			i += end + 2
		case '}':
			return false, fmt.Errorf("%w: unopened conditional block", ErrInvalidNameOrder)
		default:
			i++
		}
	}
	return foundVar, nil
}

func validateNameOrderConditional(block string) (bool, error) {
	conditionField, template, ok := strings.Cut(block, "?")
	if !ok || conditionField == "" || template == "" {
		return false, fmt.Errorf("%w: malformed conditional block", ErrInvalidNameOrder)
	}
	if strings.ContainsAny(conditionField, "{}% ") {
		return false, fmt.Errorf("%w: malformed conditional condition", ErrInvalidNameOrder)
	}
	if !validNameOrderVars[conditionField] {
		return false, fmt.Errorf("%w: unknown conditional field: %s", ErrInvalidNameOrder, conditionField)
	}
	return validateNameOrderSegment(template, true)
}

func (s *PreferenceService) UpdateAll(userID string, req dto.UpdatePreferencesRequest) (*dto.PreferencesResponse, error) {
	updates := map[string]interface{}{}
	if req.NameOrder != "" {
		if err := ValidateNameOrder(req.NameOrder); err != nil {
			return nil, err
		}
		updates["name_order"] = req.NameOrder
	}
	if req.DateFormat != "" {
		updates["date_format"] = req.DateFormat
	}
	if req.WeekStart != "" {
		if !isValidWeekStart(req.WeekStart) {
			return nil, ErrInvalidWeekStart
		}
		updates["week_start"] = req.WeekStart
	}
	if req.Timezone != "" {
		timezone, err := userTimezone.Normalize(req.Timezone)
		if err != nil {
			return nil, ErrInvalidTimezone
		}
		updates["timezone"] = timezone
	}
	if req.Locale != "" {
		if !i18n.IsSupported(req.Locale) {
			return nil, ErrUnsupportedLocale
		}
		updates["locale"] = req.Locale
	}
	if req.NumberFormat != "" {
		updates["number_format"] = req.NumberFormat
	}
	if req.DistanceFormat != "" {
		updates["distance_format"] = req.DistanceFormat
	}
	if req.DefaultMapSite != "" {
		updates["default_map_site"] = req.DefaultMapSite
	}
	if req.HelpShown != nil {
		updates["help_shown"] = *req.HelpShown
	}
	if req.EnableAlternativeCalendar != nil {
		updates["enable_alternative_calendar"] = *req.EnableAlternativeCalendar
	}
	if req.ContactSortOrder != "" {
		if !isChoice(req.ContactSortOrder, "name", "first_met_at", "updated_at") {
			return nil, ErrInvalidViewPreference
		}
		updates["contact_sort_order"] = req.ContactSortOrder
	}
	if req.ContactListColumns != nil {
		if !validContactListColumns(req.ContactListColumns) {
			return nil, ErrInvalidViewPreference
		}
		encoded, err := json.Marshal(req.ContactListColumns)
		if err != nil {
			return nil, err
		}
		updates["contact_list_columns"] = string(encoded)
	}
	if req.DashboardTab != "" {
		if !isChoice(req.DashboardTab, "feed", "activities", "life_metrics") {
			return nil, ErrInvalidViewPreference
		}
		updates["dashboard_tab"] = req.DashboardTab
	}
	if req.TaskView != "" {
		if !isChoice(req.TaskView, "list", "kanban") {
			return nil, ErrInvalidViewPreference
		}
		updates["task_view"] = req.TaskView
	}
	if req.TaskSort != "" {
		if !isChoice(req.TaskSort, "custom", "due_date") {
			return nil, ErrInvalidViewPreference
		}
		updates["task_sort"] = req.TaskSort
	}
	if req.Theme != "" {
		if !isChoice(req.Theme, "light", "dark", "system") {
			return nil, ErrInvalidViewPreference
		}
		updates["theme"] = req.Theme
	}
	if len(updates) == 0 {
		return s.Get(userID)
	}
	if err := s.updatePreferences(userID, updates); err != nil {
		return nil, err
	}
	return s.Get(userID)
}

func (s *PreferenceService) updatePreferences(userID string, updates map[string]any) error {
	return s.db.Transaction(func(tx *gorm.DB) error {
		zone, changeZone := updates["timezone"].(string)
		var previous *time.Location
		if changeZone {
			var user models.User
			if err := reminderWrite(tx).Select("timezone").First(&user, "id = ?", userID).Error; err != nil {
				return err
			}
			previous = userLocation(&user)
		}
		if err := tx.Model(&models.User{}).Where("id = ?", userID).Updates(updates).Error; err != nil {
			return err
		}
		if changeZone && previous.String() != zone {
			return rebuildPendingReminderSchedulesForUser(tx, userID, previous, userTimezone.Location(&zone))
		}
		return nil
	})
}

func rebuildPendingReminderSchedulesForUser(db *gorm.DB, userID string, previous, next *time.Location) error {
	var channels []models.UserNotificationChannel
	if err := reminderWrite(db).Select("id", "preferred_time").Where("user_id = ? AND active = ?", userID, true).Order("id").Find(&channels).Error; err != nil {
		return err
	}
	if len(channels) == 0 {
		return nil
	}
	channelIDs := make([]uint, 0, len(channels))
	preferred := make(map[uint]*string, len(channels))
	for _, channel := range channels {
		channelIDs = append(channelIDs, channel.ID)
		preferred[channel.ID] = channel.PreferredTime
	}
	// Resolve the requested wall time in both zones. The offsets at an
	// already shifted instant can agree even if only one zone skipped
	// midnight. Preserve unchanged deliveries, including overdue retries.
	var rows []models.ContactReminderScheduled
	if err := db.Select("id", "user_notification_channel_id", "scheduled_at", "start_date").Where("user_notification_channel_id IN ? AND triggered_at IS NULL", channelIDs).
		FindInBatches(&rows, 100, func(tx *gorm.DB, _ int) error {
			var changed []uint
			for _, row := range rows {
				day, err := time.Parse(time.DateOnly, ptrToStr(row.StartDate))
				if err != nil {
					day = civilDay(row.ScheduledAt.In(previous))
				}
				hour, minute := parsePreferredNotificationTime(preferred[row.UserNotificationChannelID])
				before := atLocalReminderTime(day, hour, minute, previous)
				after := atLocalReminderTime(day, hour, minute, next)
				if !before.Equal(after) {
					changed = append(changed, row.ID)
				}
			}
			if len(changed) > 0 {
				return deletePendingReminders(tx, "id IN ?", changed)
			}
			return nil
		}).Error; err != nil {
		return err
	}
	for _, channelID := range channelIDs {
		if err := scheduleAllContactReminders(db, channelID, userID); err != nil {
			return err
		}
	}
	return nil
}

func defaultContactListColumns() []string {
	return []string{"name", "nickname", "first_met_at", "status", "updated_at"}
}

func validContactListColumns(columns []string) bool {
	if len(columns) == 0 || len(columns) > 8 {
		return false
	}
	allowed := map[string]bool{
		"name": true, "nickname": true, "birthday": true, "age": true,
		"groups": true, "status": true, "first_met_at": true, "updated_at": true,
	}
	seen := make(map[string]bool, len(columns))
	for _, column := range columns {
		if !allowed[column] || seen[column] {
			return false
		}
		seen[column] = true
	}
	return seen["name"]
}

func isChoice(value string, choices ...string) bool {
	for _, choice := range choices {
		if value == choice {
			return true
		}
	}
	return false
}

func normalizedChoice(value, fallback string, choices ...string) string {
	if isChoice(value, choices...) {
		return value
	}
	return fallback
}

func isValidWeekStart(weekStart string) bool {
	return weekStart == "sunday" || weekStart == "monday"
}

func normalizedWeekStart(weekStart string) string {
	if isValidWeekStart(weekStart) {
		return weekStart
	}
	return "sunday"
}
