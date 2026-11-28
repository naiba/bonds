package dav

import (
	"slices"
	"strings"

	"github.com/emersion/go-vcard"
	"github.com/naiba/bonds/internal/models"
	"github.com/naiba/bonds/internal/services"
)

// Filter before encoding photos: presence rules need only already-loaded contact
// fields, and must not retain or read image payloads for excluded contacts.
func matchesCardDAVFilter(contact *models.Contact, filter *models.CardDAVFilter) bool {
	if !contact.Listed {
		return false
	}
	if filter == nil || len(filter.Fields) == 0 {
		return true
	}
	if filter.Match != "all" && filter.Match != "any" {
		return false
	}
	for _, field := range filter.Fields {
		present := cardDAVFieldPresent(contact, field)
		if filter.Match == "all" && !present {
			return false
		}
		if filter.Match == "any" && present {
			return true
		}
	}
	return filter.Match == "all"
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
// exposes: the shared vault presence filter first, then the member's own label
// and field selection. Every read and write entry point must use the view of
// the requesting user, otherwise one member's devices could see or overwrite
// data according to another member's choices.
type cardDAVAddressBookView struct {
	filter *models.CardDAVFilter
	member *models.CardDAVMemberSync
}

func (b *CardDAVBackend) loadCardDAVAddressBookView(userID, vaultID string) (cardDAVAddressBookView, error) {
	var vault models.Vault
	if err := b.db.First(&vault, "id = ?", vaultID).Error; err != nil {
		return cardDAVAddressBookView{}, err
	}
	var membership models.UserVault
	if err := b.db.Where("user_id = ? AND vault_id = ?", userID, vaultID).First(&membership).Error; err != nil {
		return cardDAVAddressBookView{}, err
	}
	return cardDAVAddressBookView{filter: vault.CardDAVFilter, member: membership.CardDAVSync}, nil
}

func (view cardDAVAddressBookView) labelID() *uint {
	if view.member == nil {
		return nil
	}
	return view.member.LabelID
}

func (view cardDAVAddressBookView) matches(contact *models.Contact) bool {
	if !matchesCardDAVFilter(contact, view.filter) {
		return false
	}
	// A deleted label keeps matching nothing: silently widening a
	// label-restricted address book to the whole vault would leak contacts.
	labelID := view.labelID()
	return labelID == nil || slices.ContainsFunc(contact.Labels, func(label models.Label) bool {
		return label.ID == *labelID
	})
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
