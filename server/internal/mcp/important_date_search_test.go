package mcp

import (
	"errors"
	"fmt"
	"testing"

	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
	"github.com/naiba/bonds/internal/services"
	"gorm.io/gorm"
)

func TestImportantDateSearchAfterDeletion(t *testing.T) {
	ctx := setupMCPNameOrderTest(t)
	vaults := services.NewVaultService(ctx.db)
	search := NewBondsSearcher(ctx.db, nil, vaults)
	reader := NewResourceFetcher(ctx.db, vaults)
	dates := services.NewImportantDateService(ctx.db)
	req := dto.CreateImportantDateRequest{Label: "OrchidAnniversary", DatePrecision: "full", Year: new(2008), Month: new(2)}
	create := func(day int) uint {
		t.Helper()
		req.Day = &day
		date, err := dates.Create(ctx.contact.ID, ctx.vaultID, req)
		if err != nil {
			t.Fatal(err)
		}
		return date.ID
	}
	check := func(want uint, day, limit int) {
		t.Helper()
		page, err := search.Search(ctx.userID, SearchBondsArgs{VaultID: ctx.vaultID, Query: req.Label, PerPage: limit})
		if err != nil {
			t.Fatal(err)
		}
		if want == 0 {
			if len(page.Results) != 0 {
				t.Errorf("deleted anniversary is still searchable: %+v", page.Results)
			}
			return
		}
		if len(page.Results) != 1 || page.Results[0].ID != fmt.Sprint(want) || page.Results[0].Type != "important_date" {
			t.Errorf("expected only live date %d, got %+v", want, page.Results)
			return
		}
		value, err := reader.Fetch(ctx.userID, FetchResourceArgs{URI: page.Results[0].ResourceURI})
		date, ok := value.(models.ContactImportantDate)
		if err != nil || !ok || date.ID != want || date.Day == nil || *date.Day != day {
			t.Errorf("wrong search resource for date %d: %v", want, err)
		}
	}
	first := create(29)
	check(first, 29, 1)
	if err := dates.Delete(first, ctx.contact.ID, ctx.vaultID); err != nil {
		t.Fatal(err)
	}
	if _, err := reader.Fetch(ctx.userID, FetchResourceArgs{URI: fmt.Sprintf("bonds://important-date/%d", first)}); !errors.Is(err, gorm.ErrRecordNotFound) {
		t.Fatalf("fetch after deletion: %v", err)
	}
	check(0, 0, 20)
	second := create(28)
	check(second, 28, 1)
	check(second, 28, 20)
}
