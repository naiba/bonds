package services

import (
	"maps"
	"testing"

	"github.com/emersion/go-vcard"
	"github.com/naiba/bonds/internal/models"
)

func TestDavQuotedContentIDUpgrade(t *testing.T) {
	const ref = "cid:desk.%22a%40b%20c%5C%22d%22.part+tag%40example.org"
	for _, tc := range []struct {
		name string
		uid  string
		text *bool
	}{
		{"known_text", "River", new(true)},
		{"known_uri", ref, new(false)},
		{"inferred_text", ref, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := models.ContactSubscriptionState{UIDIsText: tc.text}
			owner := models.Contact{DistantUUID: &tc.uid}
			base := vcard.Card{}
			base.SetValue(vcard.FieldVersion, "4.0")
			base.SetValue(vcard.FieldFormattedName, "River")
			base.SetValue(vcard.FieldBirthday, "1992-04-11")
			addSocialVCardFields(base, &models.ContactInformation{Data: "https://example.org/river"})
			addSocialVCardFields(base, &models.ContactInformation{Data: ref})
			current := davSubscriptionCard(base, &owner, state)
			if len(current[vcard.FieldIMPP]) != 2 || current[vcard.FieldIMPP][1].Value != ref {
				t.Fatal("missing current IMPP")
			}
			// The previous producer kept the handle but did not derive its IMPP.
			previous := maps.Clone(current)
			previous[vcard.FieldIMPP] = previous[vcard.FieldIMPP][:1]
			if tc.text == nil {
				previous.Set(vcard.FieldUID, &vcard.Field{Value: ref, Params: vcard.Params{vcard.ParamValue: {"text"}}})
			}
			staged := davExportDigest(previous)
			if !sameDavSubscriptionExport(state, current, staged, davExportDigest(current)) {
				t.Error("would repeat an accepted publication after upgrade")
			}
			if !matchesDavCard(staged, previous) || matchesDavCard(staged, current) {
				t.Error("independently added IMPP must not authorize a write")
			}
			if len(current[vcard.FieldIMPP]) != 2 {
				t.Fatal("comparison mutated the current export")
			}
			current.SetValue(vcard.FieldBirthday, "1992-04-12")
			if sameDavSubscriptionExport(state, current, staged, davExportDigest(current)) {
				t.Error("newer birthday was consumed")
			}
		})
	}
}
