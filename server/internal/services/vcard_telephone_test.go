package services

import (
	"errors"
	"strings"
	"testing"

	"github.com/emersion/go-vcard"
	"github.com/naiba/bonds/internal/models"
)

func TestVCardTelephoneURIImport(t *testing.T) {
	svc, _, vault, user := setupVCardTest(t)
	for _, tc := range []struct{ label, field, want string }{
		{"uri", "TEL;VALUE=uri;TYPE=cell;PREF=1:tel:+15550101010", "+15550101010"},
		{"escaped label", "TEL;VALUE=uri;TYPE=cell;PREF=1:tel:+12025550123;label=Home%20Office", "+12025550123;label=Home%20Office"},
		{"parameters", "TEL;VALUE=uri;TYPE=cell;PREF=1:tel:+15550101010;ext=42", "+15550101010;ext=42"},
		{"local-context", "TEL;VALUE=URI;TYPE=cell;PREF=1:TEL:7042;phone-context=example.test", "7042;phone-context=example.test"},
		{"text", "TEL;VALUE=text;TYPE=cell;PREF=1:+1 (555) 010 1010", "+1 (555) 010 1010"},
		{"ascii", "TEL;ENCODING=7bit;TYPE=cell;PREF=1:+123", "+123"},
		{"plain", "TEL;ENCODING=8BIT;TYPE=cell;PREF=1:+123", "+123"},
		{"default-text", "TEL;TYPE=cell;PREF=1:+1 (555) 010 1010", "+1 (555) 010 1010"},
	} {
		t.Run(tc.label, func(t *testing.T) {
			wire := "BEGIN:VCARD\r\nVERSION:4.0\r\nFN:Imported Phone\r\nN:Phone;Imported;;;\r\n" + tc.field + "\r\nEND:VCARD\r\n"
			result, err := svc.ImportVCard(vault, user, strings.NewReader(wire))
			if err != nil || result.ImportedCount != 1 {
				t.Fatalf("import: %+v %v", result, err)
			}
			id := result.Contacts[0].ID
			var phone models.ContactInformation
			if err := svc.db.Where("contact_id = ?", id).First(&phone).Error; err != nil || phone.Data != tc.want || phone.Kind == nil || *phone.Kind != "mobile" || !phone.Pref {
				t.Fatalf("saved data=%q kind=%v pref=%v err=%v", phone.Data, phone.Kind, phone.Pref, err)
			}
			wireOut, err := svc.ExportContact(id, vault)
			if err != nil {
				t.Fatal(err)
			}
			card, err := vcard.NewDecoder(strings.NewReader(string(wireOut))).Decode()
			if err != nil {
				t.Fatal(err)
			}
			if card.Value(vcard.FieldTelephone) != tc.want {
				t.Fatalf("export telephone=%q", card.Value(vcard.FieldTelephone))
			}
			again, err := svc.ImportVCard(vault, user, strings.NewReader(string(wireOut)))
			if err != nil || again.ImportedCount != 1 {
				t.Fatalf("reimport: %+v %v", again, err)
			}
			var reread models.ContactInformation
			if err := svc.db.Where("contact_id = ?", again.Contacts[0].ID).First(&reread).Error; err != nil || reread.Data != tc.want {
				t.Fatalf("parameter loss: %q %v", reread.Data, err)
			}
		})
	}
	var beforeTypes int64
	if err := svc.db.Model(&models.Contact{}).Where("vault_id = ?", vault).Count(&beforeTypes).Error; err != nil {
		t.Fatal(err)
	}
	// Ambiguous or unsupported value types cannot silently select a phone representation.
	for _, field := range []string{"TEL;VALUE=uri;VALUE=text:tel:+15550101010", "TEL;VALUE=:tel:+15550101010", "TEL;VALUE=binary:tel:+15550101010"} {
		wire := "BEGIN:VCARD\r\nVERSION:4.0\r\nFN:Ambiguous Phone\r\n" + field + "\r\nEND:VCARD\r\n"
		if _, err := svc.ImportVCard(vault, user, strings.NewReader(wire)); !errors.Is(err, ErrVCardInvalidData) {
			t.Fatalf("ambiguous value type %q: %v", field, err)
		}
		var afterTypes int64
		if err := svc.db.Model(&models.Contact{}).Where("vault_id = ?", vault).Count(&afterTypes).Error; err != nil || afterTypes != beforeTypes {
			t.Fatalf("ambiguous input escaped rollback: %d %v", afterTypes, err)
		}
	}
	// Invalid data later in a multi-card import must roll back the whole batch.
	var before int64
	if err := svc.db.Model(&models.Contact{}).Where("vault_id = ?", vault).Count(&before).Error; err != nil {
		t.Fatal(err)
	}
	good := "BEGIN:VCARD\r\nVERSION:4.0\r\nFN:Batch Phone\r\nTEL;VALUE=uri:tel:+15550101010\r\nEND:VCARD\r\n"
	for _, bad := range []string{"sip:person@example.test", "tel:", "tel:+1555;ext=%ZZ", "tel:+1555;ext=1;ext=2", "tel:7042"} {
		rejected := strings.Replace(good, "TEL;VALUE=uri:tel:+15550101010", "ORG:Rejected import company\r\nTEL;VALUE=uri:"+bad, 1)
		if _, err := svc.ImportVCard(vault, user, strings.NewReader(good+rejected)); !errors.Is(err, ErrVCardInvalidData) {
			t.Fatalf("%q: %v", bad, err)
		}
		var count int64
		if err := svc.db.Model(&models.Contact{}).Where("vault_id = ?", vault).Count(&count).Error; err != nil || count != before {
			t.Fatalf("batch rollback: %d want %d %v", count, before, err)
		}
		if err := svc.db.Model(&models.Company{}).Where("vault_id = ? AND name = ?", vault, "Rejected import company").Count(&count).Error; err != nil || count != 0 {
			t.Fatalf("company rollback: %d %v", count, err)
		}
	}
	if result, err := svc.ImportVCard(vault, user, strings.NewReader(good)); err != nil || result.ImportedCount != 1 {
		t.Fatalf("retry: %+v %v", result, err)
	}
}

func TestLocalDialStringBatch(t *testing.T) {
	svc, _, vault, user := setupVCardTest(t)
	const first = "BEGIN:VCARD\r\nVERSION:4.0\r\nFN:Oak\r\nBDAY:--0229\r\nEND:VCARD\r\n"
	const prefix = "BEGIN:VCARD\r\nVERSION:4.0\r\nFN:Cedar\r\nTEL;VALUE=uri:tel:"
	const end = "\r\nEND:VCARD\r\n"
	for _, bad := range []string{"*#06#", "12;phone-context=example..com", "12;phone-context=+", "12;phone-context=example.com#", "12;phone-context=example.com;PHONE-context=+1", "+123;phone-context=example.com", "+1#2", "*#;phone-context=example.com;ext=A", "12;phone-context=example.com;flag=%ZZ",
		"+1;label=Home Office", "+1;label=desk%2", "+1;label=desk%0Aremote", "+1;label=%00", "+1;isub=home office", "+1;isub=%ZZ", "+1;isub=%0D", "+1;ext=1%202", "+1%202", "12;phone-context=example%20.com", "+1;la%20bel=test",
	} {
		t.Run("rollback/"+bad, func(t *testing.T) {
			var before, after int64
			if err := svc.db.Model(&models.Contact{}).Count(&before).Error; err != nil {
				t.Fatal(err)
			}
			_, err := svc.ImportVCard(vault, user, strings.NewReader(first+prefix+bad+end))
			if dbErr := svc.db.Model(&models.Contact{}).Count(&after).Error; dbErr != nil || !errors.Is(err, ErrVCardInvalidData) || before != after {
				t.Errorf("bad=%q before=%d after=%d err=%v db=%v", bad, before, after, err, dbErr)
			}
		})
	}
	for _, good := range []string{"*#06#;phone-context=example.com", "##21#;PHONE-CONTEXT=+1-202", "a*#;phone-context=local.example.;isub=x%2Fy", "12#;phone-context=+1;flag=%23",
		"+12025550123;label=Home%20Office", "*#06#;phone-context=example.com;label=A%20B%3Bext%3D9", "+123;isub=desk%20west", "+1;label=work%C2%A0space%25",
	} {
		t.Run("accept/"+good, func(t *testing.T) {
			res, err := svc.ImportVCard(vault, user, strings.NewReader(first+prefix+good+end))
			if err != nil || res.ImportedCount != 2 || res.SkippedCount != 0 {
				t.Fatalf("valid %q: %+v %v", good, res, err)
			}
			var phones []models.ContactInformation
			if err := svc.db.Where("contact_id = ?", res.Contacts[1].ID).Find(&phones).Error; err != nil || len(phones) != 1 || phones[0].Data != good {
				t.Fatalf("subscriber %q: %v %v", good, phones, err)
			}
			t.Logf("imported=2 phone=%s", phones[0].Data)
		})
	}
}

func TestSoftBreakImportRollback(t *testing.T) {
	svc, _, vault, user := setupVCardTest(t)
	const first = "BEGIN:VCARD\r\nVERSION:4.0\r\nFN:Oak\r\nBDAY:--0229\r\nEND:VCARD\r\n"
	const note = "FN:Cedar\r\nNOTE;ENCODING=QUOTED-PRINTABLE:Contact=\r\nVERSION:notes\r\n"
	const version = "VERSION:2.1\r\n"
	for _, bad := range []string{"TEL;VALUE=uri:tel:*#06#", "BDAY;ENCODING=QUOTED-PRINTABLE:19=ZZ"} {
		for _, body := range []string{version + note + bad + "\r\n", note + bad + "\r\n" + version} {
			t.Run(strings.Split(bad, ";")[0], func(t *testing.T) {
				var before, after int64
				if err := svc.db.Model(&models.Contact{}).Count(&before).Error; err != nil {
					t.Fatal(err)
				}
				_, err := svc.ImportVCard(vault, user, strings.NewReader(first+"BEGIN:VCARD\r\n"+body+"END:VCARD\r\n"))
				if dbErr := svc.db.Model(&models.Contact{}).Count(&after).Error; dbErr != nil || !errors.Is(err, ErrVCardInvalidData) || before != after {
					t.Errorf("before=%d after=%d err=%v db=%v", before, after, err, dbErr)
				}
			})
		}
	}
}

func TestVCardPhoneTransferDeclarations(t *testing.T) {
	svc, _, vault, user := setupVCardTest(t)
	const prefix = "BEGIN:VCARD\r\nVERSION:2.1\r\nFN:Maple\r\n"
	const end = "\r\nEND:VCARD\r\n"
	const valid = prefix + "TEL;ENCODING=QUOTED-PRINTABLE:=2B1=\r\n23" + end
	for _, field := range []string{
		"TEL;CHARSET=UNKNOWN:123",
		"TEL;CHARSET=UTF-8;CHARSET=UTF-8:123",
		"BDAY;ENCODING=UNKNOWN:19920411",
		"BDAY;ENCODING=b;ENCODING=b:19920411",
	} {
		bad := prefix + field + end
		for _, body := range []string{valid + bad, bad + valid} {
			result, err := svc.ImportVCard(vault, user, strings.NewReader(body))
			if err != nil || result.ImportedCount != 1 || result.SkippedCount != 1 || len(result.Errors) != 1 || len(result.Contacts) != 1 {
				t.Fatalf("%s: expected one import and one reported skip, got %+v, %v", field, result, err)
			}
			var phones []models.ContactInformation
			if err := svc.db.Find(&phones, "contact_id=?", result.Contacts[0].ID).Error; err != nil || len(phones) != 1 || phones[0].Data != "+123" {
				t.Fatalf("%s: wrong decoded phone %+v, %v", field, phones, err)
			}
		}
	}
}
