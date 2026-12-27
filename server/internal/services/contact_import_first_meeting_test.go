package services

import (
	"fmt"
	"testing"
	"time"

	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
)

func TestMonicaFirstMetAfterMerge(t *testing.T) {
	for _, input := range []string{"2025-01-01T08:00:00+08:00", "2025-01-01T00:00:00+08:00", "2025-01-01T13:30:00+08:00", "2025-01-01"} {
		t.Run(input, func(t *testing.T) {
			svc, vault, user, _ := setupMonicaImportTest(t)
			data := fmt.Sprintf(`{"version":"1.0-preview.1","account":{"uuid":"import","data":[{"count":1,"type":"contacts","values":[{"uuid":"spruce","properties":{"first_name":"Spruce","first_met_date":%q},"data":[]}]}],"properties":{},"instance":{}}}`, input)
			check := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			result, err := svc.Import(vault, user, []byte(data))
			check(err)
			if result.ImportedContacts != 1 {
				t.Fatal(result.Errors)
			}
			var source models.Contact
			check(svc.DB.First(&source, "vault_id=? AND first_name=?", vault, "Spruce").Error)
			contacts := NewContactService(svc.DB)
			target, err := contacts.CreateContact(vault, user, dto.CreateContactRequest{FirstName: "Spruce"})
			check(err)
			want := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
			if input == "2025-01-01T13:30:00+08:00" {
				want = want.Add(5*time.Hour + 30*time.Minute)
			}
			verify := func(stage, id string) {
				t.Helper()
				got, err := contacts.GetContact(id, user, vault)
				check(err)
				t.Logf("%s input=%s output=%s", stage, input, got.FirstMetAt)
				instant := input == "2025-01-01T08:00:00+08:00" || input == "2025-01-01T13:30:00+08:00"
				if got.FirstMetIsInstant == nil || *got.FirstMetIsInstant != instant || got.FirstMetAt == nil || !got.FirstMetAt.Equal(want) || want.Hour() == 0 && got.FirstMetAt.Format(time.DateOnly) != "2025-01-01" {
					t.Errorf("%s changed first meeting, expected %s", stage, want)
				}
			}
			verify("import", source.ID)
			_, err = contacts.MergeContacts(vault, user, reviewedContactMerge(t, contacts, vault, user, target.ID, source.ID))
			check(err)
			verify("merge", target.ID)
			_, err = contacts.UpdateContact(target.ID, vault, user, dto.UpdateContactRequest{FirstName: "Pine", ChangedFields: &[]string{"first_name"}, FirstMetAt: new(time.Date(2020, 4, 1, 0, 0, 0, 0, time.UTC))})
			check(err)
			verify("rename", target.ID)
			for _, req := range []dto.UpdateContactRequest{
				{FirstMetDatePrecision: new("year"), FirstMetYear: new(1992)},
				{FirstMetDatePrecision: new("month"), FirstMetYear: new(1992), FirstMetMonth: new(2)},
				{FirstMetDatePrecision: new("full"), FirstMetYear: new(1992), FirstMetMonth: new(2), FirstMetDay: new(29)},
				{},
			} {
				req.ChangedFields = &[]string{"first_met_at"}
				got, e := contacts.UpdateContact(target.ID, vault, user, req)
				check(e)
				if got.FirstMetDatePrecision == "full" {
					if got.FirstMetIsInstant == nil || *got.FirstMetIsInstant || got.FirstMetAt == nil || got.FirstMetAt.UTC().Format(time.DateOnly) != "1992-02-29" {
						t.Error("invalid civil selection")
					}
				} else if got.FirstMetIsInstant != nil || got.FirstMetAt != nil {
					t.Error("stale first meeting semantics")
				}
			}
		})
	}
}
