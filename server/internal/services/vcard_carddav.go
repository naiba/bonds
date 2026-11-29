package services

import (
	"fmt"
	"strings"

	"github.com/emersion/go-vcard"
	"github.com/naiba/bonds/internal/models"
)

// BuildContactCardDAVV3 builds the CardDAV-compatible vCard 3.0 representation.
func BuildContactCardDAVV3(contact *models.Contact) vcard.Card {
	card := BuildContactVCard(contact)
	card.SetValue(vcard.FieldVersion, "3.0")
	delete(card, vcard.FieldKind)

	// vCard 3.0 requires a year. Apple's explicit omit-year parameter keeps
	// this leap-safe placeholder distinguishable from a real birth year.
	if birthday := card.Get(vcard.FieldBirthday); birthday != nil && strings.HasPrefix(birthday.Value, "--") {
		_, month, day := parseBirthdayString(birthday.Value)
		birthday.Value = fmt.Sprintf("1604-%02d-%02d", month, day)
		birthday.Params = vcard.Params{vcardParamAppleOmitYear: {"1604"}}
	}

	if anniversary := card.Value(vcard.FieldAnniversary); anniversary != "" {
		card.SetValue("X-ANNIVERSARY", anniversary)
		delete(card, vcard.FieldAnniversary)
	}
	for fieldName, fields := range card {
		for _, field := range fields {
			field.Params = cloneVCardParams(field.Params)
			convertCardDAVFieldParams(fieldName, field)
			if fieldName == vcard.FieldEmail && !field.Params.HasType("internet") {
				field.Params.Add(vcard.ParamType, "internet")
			}
		}
	}

	for _, field := range card[vcard.FieldPhoto] {
		delete(field.Params, vcard.ParamMediaType)
		field.Params.Set(vcard.ParamValue, "uri")
	}

	return card
}

func cloneVCardParams(params vcard.Params) vcard.Params {
	clone := make(vcard.Params, len(params))
	for name, values := range params {
		clone[name] = append([]string(nil), values...)
	}
	return clone
}

func convertCardDAVFieldParams(fieldName string, field *vcard.Field) {
	preferred := field.Params.Get(vcard.ParamPreferred)
	if preferred == "" {
		return
	}

	delete(field.Params, vcard.ParamPreferred)
	if preferred == "1" && (fieldName == vcard.FieldTelephone || fieldName == vcard.FieldEmail || fieldName == vcard.FieldIMPP) {
		if !field.Params.HasType("pref") {
			field.Params.Add(vcard.ParamType, "pref")
		}
	}
}

// CardDAVSyncFieldProperties maps each selectable CardDAV field group to the
// vCard properties BuildContactVCard emits for it. Properties outside this map
// (VERSION, UID, REV, N, FN) are always exposed so clients can identify cards.
var CardDAVSyncFieldProperties = map[string][]string{
	"nickname":     {vcard.FieldNickname},
	"organization": {vcard.FieldOrganization, vcard.FieldTitle},
	"birthday":     {vcard.FieldBirthday},
	"anniversary":  {vcard.FieldAnniversary, "X-ANNIVERSARY"},
	"phone":        {vcard.FieldTelephone},
	"email":        {vcard.FieldEmail},
	"address":      {vcard.FieldAddress},
	"social":       {vcardFieldSocialProfile, vcard.FieldIMPP, vcard.FieldURL},
	"note":         {vcard.FieldNote},
	"photo":        {vcard.FieldPhoto},
}

func hasCardDAVSyncField(field string) bool {
	_, ok := CardDAVSyncFieldProperties[field]
	return ok
}
