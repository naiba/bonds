package mcp

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
	"github.com/naiba/bonds/internal/services"
	"gorm.io/gorm"
)

// Move an occurrence out of the requested window as its title changes.
// Neither version matches the combination of the old date and new title.
func TestCalendarSearchSnapshot(t *testing.T) {
	for _, kind := range []string{"important_date", "reminder"} {
		t.Run(kind, func(t *testing.T) {
			ctx := setupMCPNameOrderTest(t)
			db := ctx.db
			check := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			check(db.Model(&models.User{}).Where("id = ?", ctx.userID).Update("timezone", "UTC").Error)
			today := time.Now().UTC()
			var id uint
			var move func() error
			query, table := "下个月生日", "contact_important_dates"
			const title = "Birthday visit"
			if kind == "important_date" {
				dates := services.NewImportantDateService(db)
				next := time.Date(today.Year(), today.Month()+1, 10, 0, 0, 0, 0, time.UTC)
				row, err := dates.Create(ctx.contact.ID, ctx.vaultID, dto.CreateImportantDateRequest{
					Label: title, Year: new(1994), Month: new(int(next.Month())), Day: new(10), DatePrecision: "full", CalendarType: "gregorian",
				})
				check(err)
				id = row.ID
				move = func() error {
					_, err := dates.Update(id, ctx.contact.ID, ctx.vaultID, dto.UpdateImportantDateRequest{
						Label: "Birthday moved", Year: new(1994), Month: new(int(next.AddDate(0, 1, 0).Month())), Day: new(10), DatePrecision: "full", CalendarType: "gregorian",
					})
					return err
				}
			} else {
				query, table = "今天的提醒", "contact_reminders"
				reminders := services.NewReminderService(db)
				row, err := reminders.Create(ctx.contact.ID, ctx.vaultID, dto.CreateReminderRequest{
					Label: title, Type: "one_time", Year: new(today.Year()), Month: new(int(today.Month())), Day: new(today.Day()), CalendarType: "gregorian",
				})
				check(err)
				id = row.ID
				move = func() error {
					tomorrow := today.AddDate(0, 0, 1)
					_, err := reminders.Update(id, ctx.contact.ID, ctx.vaultID, dto.UpdateReminderRequest{
						Label: "Birthday moved", Type: "one_time", Year: new(tomorrow.Year()), Month: new(int(tomorrow.Month())), Day: new(tomorrow.Day()), CalendarType: "gregorian",
					})
					return err
				}
			}
			searcher := NewBondsSearcher(db, nil, services.NewVaultService(db))
			find := func() string {
				t.Helper()
				resp, err := searcher.Search(ctx.userID, SearchBondsArgs{VaultID: ctx.vaultID, Query: query, PerPage: 1})
				check(err)
				if len(resp.Results) == 0 {
					return ""
				}
				if len(resp.Results) != 1 || resp.Results[0].Type != kind || resp.Results[0].ID != fmt.Sprint(id) {
					t.Fatalf("wrong page %+v", resp.Results)
				}
				return resp.Results[0].Title
			}
			before := find()
			changed := false
			check(db.Callback().Row().Before("gorm:row").Register("calendar:move_before_reading_label", func(tx *gorm.DB) {
				if !changed && tx.Statement.Table == table && strings.Contains(strings.Join(tx.Statement.Selects, ","), ".label") {
					changed = true
					check(move())
				}
			}))
			during, after := find(), find()
			if !changed || before != title || during != title || after != "" {
				t.Fatalf("changed=%t titles before=%q during=%q after=%q", changed, before, during, after)
			}
		})
	}
}
