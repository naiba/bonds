package dav

import (
	"slices"
	"strings"

	"github.com/emersion/go-vcard"
	"github.com/naiba/bonds/internal/models"
	"github.com/naiba/bonds/internal/services"
)

// Filter before encoding photos: conditions need only already-loaded contact
// fields and labels, and must not retain or read image payloads for excluded contacts.
func matchesCardDAVMemberSync(contact *models.Contact, sync *models.CardDAVMemberSync) bool {
	if !contact.Listed {
		return false
	}
	if sync == nil || len(sync.Conditions) == 0 {
		return true
	}
	// An unknown combinator matches nothing rather than widening the book.
	if sync.Match != "all" && sync.Match != "any" {
		return false
	}
	for _, condition := range sync.Conditions {
		met := cardDAVConditionMet(contact, condition)
		if sync.Match == "all" && !met {
			return false
		}
		if sync.Match == "any" && met {
			return true
		}
	}
	return sync.Match == "all"
}

func cardDAVConditionMet(contact *models.Contact, condition models.CardDAVSyncCondition) bool {
	switch condition.Type {
	case models.CardDAVConditionFieldFilled:
		return cardDAVFieldPresent(contact, condition.Field)
	case models.CardDAVConditionHasLabel:
		// A deleted label keeps matching nothing: silently widening a
		// label-restricted address book to the whole vault would leak contacts.
		return condition.LabelID != nil && slices.ContainsFunc(contact.Labels, func(label models.Label) bool {
			return label.ID == *condition.LabelID
		})
	}
	return false
}

func cardDAVFieldPresent(contact *models.Contact, field string) bool {
	nonblank := func(value *string) bool { return value != nil && strings.TrimSpace(*value) != "" }
	switch field {
	case "first_name":
		return nonblank(contact.FirstName)
	case "last_name":
		return nonblank(contact.LastName)
	case "nickname":
		return nonblank(contact.Nickname)
	case "job_title", "organization":
		for _, employment := range services.ContactVCardEmployments(contact) {
			if (field == "job_title" && employment.Title != "") || (field == "organization" && employment.Company != "") {
				return true
			}
		}
	case "phone", "email":
		for _, info := range contact.ContactInformations {
			if ptrToStr(info.ContactInformationType.Type) == field && strings.TrimSpace(info.Data) != "" {
				return true
			}
		}
	case "address":
		for _, address := range contact.Addresses {
			// Use only address components actually exported by BuildContactVCard.
			if nonblank(address.Line1) || nonblank(address.City) || nonblank(address.Province) || nonblank(address.PostalCode) || nonblank(address.Country) {
				return true
			}
		}
	}
	return false
}

// cardDAVAddressBookView is what one member's address book for one vault
// exposes, decided only by that member's own sync configuration. Every read and
// write entry point must use the view of the requesting user, otherwise one
// member's devices could see or overwrite data according to another member's choices.
type cardDAVAddressBookView struct {
	member *models.CardDAVMemberSync
}

func (b *CardDAVBackend) loadCardDAVAddressBookView(userID, vaultID string) (cardDAVAddressBookView, error) {
	var membership models.UserVault
	if err := b.db.Where("user_id = ? AND vault_id = ?", userID, vaultID).First(&membership).Error; err != nil {
		return cardDAVAddressBookView{}, err
	}
	return cardDAVAddressBookView{member: membership.CardDAVSync}, nil
}

// labelIDsForNewContact returns the labels a contact created on this member's
// device receives so it stays in the label-filtered book: every still existing
// label condition under "all", the first still existing one under "any".
// Returning a deleted label here would make writes reject what reads accept.
func (view cardDAVAddressBookView) labelIDsForNewContact(existingLabelIDs []uint) []uint {
	if view.member == nil {
		return nil
	}
	var labelIDs []uint
	for _, condition := range view.member.Conditions {
		if condition.Type != models.CardDAVConditionHasLabel || condition.LabelID == nil || !slices.Contains(existingLabelIDs, *condition.LabelID) {
			continue
		}
		labelIDs = append(labelIDs, *condition.LabelID)
		if view.member.Match == "any" {
			break
		}
	}
	return labelIDs
}

func (view cardDAVAddressBookView) matches(contact *models.Contact) bool {
	return matchesCardDAVMemberSync(contact, view.member)
}

// excludedProperties returns the vCard properties hidden from this member's devices.
func (view cardDAVAddressBookView) excludedProperties() []string {
	if view.member == nil || len(view.member.SyncFields) == 0 {
		return nil
	}
	var excluded []string
	for field, properties := range services.CardDAVSyncFieldProperties {
		if !slices.Contains(view.member.SyncFields, field) {
			excluded = append(excluded, properties...)
		}
	}
	return excluded
}

// restoreExcludedProperties makes a client card safe to reconcile: hidden
// properties are taken from the stored card (or dropped for new contacts), so a
// client that never received them cannot overwrite or delete them.
func (view cardDAVAddressBookView) restoreExcludedProperties(incoming vcard.Card, stored vcard.Card) vcard.Card {
	excluded := view.excludedProperties()
	if len(excluded) == 0 {
		return incoming
	}
	card := make(vcard.Card, len(incoming))
	for name, fields := range incoming {
		card[name] = fields
	}
	for _, name := range excluded {
		delete(card, name)
		if fields := stored[name]; len(fields) > 0 {
			card[name] = fields
		}
	}
	return card
}
