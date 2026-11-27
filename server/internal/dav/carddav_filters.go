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
	// A deleted filter label keeps matching nothing: silently widening a
	// privacy-restricted address book to the whole vault would leak contacts.
	if filter != nil && filter.LabelID != nil && !slices.ContainsFunc(contact.Labels, func(label models.Label) bool {
		return label.ID == *filter.LabelID
	}) {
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

func (b *CardDAVBackend) vaultCardDAVFilter(vaultID string) (*models.CardDAVFilter, error) {
	var vault models.Vault
	if err := b.db.First(&vault, "id = ?", vaultID).Error; err != nil {
		return nil, err
	}
	return vault.CardDAVFilter, nil
}

// cardDAVExcludedProperties returns the vCard properties hidden from clients.
func cardDAVExcludedProperties(filter *models.CardDAVFilter) []string {
	if filter == nil || len(filter.SyncFields) == 0 {
		return nil
	}
	var excluded []string
	for field, properties := range services.CardDAVSyncFieldProperties {
		if !slices.Contains(filter.SyncFields, field) {
			excluded = append(excluded, properties...)
		}
	}
	return excluded
}

// restoreCardDAVExcludedProperties makes a client card safe to reconcile: hidden
// properties are taken from the stored card (or dropped for new contacts), so a
// client that never received them cannot overwrite or delete them.
func restoreCardDAVExcludedProperties(incoming vcard.Card, stored vcard.Card, filter *models.CardDAVFilter) vcard.Card {
	excluded := cardDAVExcludedProperties(filter)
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
