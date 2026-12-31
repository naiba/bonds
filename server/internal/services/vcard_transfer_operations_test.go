package services

import (
	"errors"
	"github.com/emersion/go-vcard"
	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
	"strings"
	"testing"
)

func importStructuredCard(t *testing.T, cards *VCardService, vault, user, middle string) string {
	t.Helper()
	data := "BEGIN:VCARD\r\nVERSION:4.0\r\nFN:Given Family\r\nN:Family;Given;" + middle + ";;\r\nADR:;;East,West\\,Side;City;;;\r\nEND:VCARD\r\n"
	result, err := cards.ImportVCard(vault, user, strings.NewReader(data))
	if err != nil || result.ImportedCount != 1 {
		t.Fatal(result, err)
	}
	return result.Contacts[0].ID
}

func structuredExport(t *testing.T, cards *VCardService, vault, id string) string {
	t.Helper()
	c, err := cards.ExportContactToVCard(id, vault)
	if err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	if err := vcard.NewEncoder(&out).Encode(c); err != nil {
		t.Fatal(err)
	}
	return out.String()
}

func TestMoveSharedAddressComponents(t *testing.T) {
	for _, method := range []string{"single", "batch"} {
		t.Run(method, func(t *testing.T) {
			mover, other, src, dst, user := setupContactMoveTest(t)
			cards := NewVCardService(mover.db)
			id := importStructuredCard(t, cards, src, user, "A,B")
			var link models.ContactAddress
			if err := mover.db.First(&link, "contact_id=?", id).Error; err != nil {
				t.Fatal(err)
			}
			if err := mover.db.Create(&models.ContactAddress{ContactID: other, AddressID: link.AddressID}).Error; err != nil {
				t.Fatal(err)
			}
			outside := structuredExport(t, cards, src, other)
			var err error
			if method == "single" {
				_, err = mover.Move(id, src, dst, user)
			} else {
				companion := importStructuredCard(t, cards, src, user, "C")
				_, err = mover.MoveMany([]string{id, companion}, src, dst, user)
			}
			if err != nil {
				t.Fatal(err)
			}
			moved := structuredExport(t, cards, dst, id)
			if !strings.Contains(moved, "N:Family;Given;A,B;;") || !strings.Contains(moved, `;;East,West\,Side;City;;;`) || !strings.Contains(outside, `;;East,West\,Side;City;;;`) || structuredExport(t, cards, src, other) != outside {
				t.Errorf("moved=%q shared=%q", moved, outside)
			}
		})
	}
}

func TestMergeNameComponentChoices(t *testing.T) {
	for _, choice := range []string{"A,B", `A\,B`} {
		t.Run(choice, func(t *testing.T) {
			svc, vault, user, _ := setupContactTest(t)
			cards := NewVCardService(svc.db)
			target := importStructuredCard(t, cards, vault, user, "A,B")
			source := importStructuredCard(t, cards, vault, user, `A\,B`)
			same := importStructuredCard(t, cards, vault, user, "A,B")
			req := dto.MergeContactsRequest{TargetContactID: target, SourceContactIDs: []string{source, same}}
			preview, err := svc.PreviewContactMerge(vault, user, req)
			if err != nil {
				t.Fatal(err)
			}
			var middle dto.ContactMergeField
			for _, field := range preview.Fields {
				if field.Key == "middle_name" {
					middle = field
				} else if field.Conflict {
					t.Errorf("unexpected conflict %s", field.Key)
				}
			}
			if !middle.Conflict || len(middle.Options) != 2 || middle.Options[0].ContactID != target || middle.Options[1].ContactID != source {
				t.Fatalf("middle name choices %+v", middle)
			}
			req.ReviewToken = preview.ReviewToken
			selected := target
			if choice != "A,B" {
				selected = source
			}
			req.FieldChoices = map[string]string{"middle_name": selected}
			if _, err = svc.MergeContacts(vault, user, req); err != nil {
				t.Fatal(err)
			}
			if got := structuredExport(t, cards, vault, target); !strings.Contains(got, "N:Family;Given;"+choice+";;") {
				t.Fatal(got)
			}
		})
	}
}

func TestMergeStaleComponentChoice(t *testing.T) {
	svc, vault, user, _ := setupContactTest(t)
	cards := NewVCardService(svc.db)
	target := importStructuredCard(t, cards, vault, user, "X")
	source := importStructuredCard(t, cards, vault, user, "A,B")
	req := reviewedContactMerge(t, svc, vault, user, target, source)
	req.FieldChoices["middle_name"] = source
	if err := svc.db.Model(&models.Contact{}).Where("id=?", source).UpdateColumn("name_lists", nil).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := svc.MergeContacts(vault, user, req); !errors.Is(err, ErrContactMergeReviewChanged) {
		t.Fatalf("changed structure accepted: %v", err)
	}
}
