package services

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/emersion/go-vcard"
	"github.com/naiba/bonds/internal/models"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

var ErrVCardUnsafeReplacement = errors.New("vCard update would discard local data")

// ReplaceContactVCardFields reconciles the DAV projection record by record.
// Whole-group comparisons made harmless phone parameter reordering, adding a
// birthday beside an unrelated date, or adding an address block all DAV updates.
// Both subscription pulls and CardDAV PUT must run this in their transaction.
func ReplaceContactVCardFields(db *gorm.DB, card vcard.Card, contactID, vaultID, accountID string) error {
	var current models.Contact
	if err := preloadVCardDetails(db).First(&current, "id = ? AND vault_id = ?", contactID, vaultID).Error; err != nil {
		return err
	}
	if err := reconcileVCardOrganization(db, card, contactID, vaultID, true); err != nil {
		return err
	}
	// A full replacement can remove a standalone title without deleting a job.
	// Keep this out of incremental imports (including birthday-only imports),
	// and preserve real employment records when their ORG/TITLE is omitted.
	if len(effectiveVCardOrganizations(card)) == 0 && len(card[vcard.FieldTitle]) == 0 &&
		hasStandaloneEmployment(&current) {
		current.JobPosition = nil
		if err := updateContactProfile(db, &current, vaultID, "job_position"); err != nil {
			return err
		}
	}
	if err := reconcileVCardBirthday(db, card, &current); err != nil {
		return err
	}
	if err := reconcileVCardInformation(db, card, &current, accountID); err != nil {
		return err
	}
	return reconcileVCardAddresses(db, card, &current)
}

func reconcileVCardBirthday(db *gorm.DB, card vcard.Card, current *models.Contact) error {
	birthday := contactBirthdayImportantDate(current.ImportantDates)
	year, month, day, err := parseVCardBirthday(card)
	if err != nil {
		// A client may echo a historical invalid date, but cannot change
		// its calendar or type and still claim it is the original value.
		if err == errUnparsedBirthday && card.Value(vcard.FieldBirthday) == contactBirthdayVCardValue(current.ImportantDates) {
			return nil
		}
		return err
	}
	incoming := strings.TrimSpace(card.Value(vcard.FieldBirthday))
	// Partial dates have no BDAY projection, so omission cannot mean deletion.
	if birthday != nil && incoming == "" && formatImportantDateVCardValue(birthday) == "" {
		return nil
	}
	if birthday == nil {
		if incoming == "" {
			return nil
		}
		return ImportContactVCardFields(db, vcard.Card{vcard.FieldBirthday: card[vcard.FieldBirthday]}, current.ID, current.VaultID, "")
	}
	currentYear, currentMonth, currentDay := vCardCalendarDay(birthday)
	// A reduced BDAY explicitly removes the year, even a stored year zero.
	sameYear := (currentYear == nil && year == 0) || (currentYear != nil && year != 0 && *currentYear == year)
	if incoming != "" && sameYear && currentMonth != nil && currentDay != nil && *currentMonth == month && *currentDay == day {
		return nil
	}
	// The Gregorian projection cannot edit a lunar source or a separately synced
	// calendar event. Only that birthday is protected, never unrelated dates.
	if (birthday.CalendarType != "" && birthday.CalendarType != "gregorian") || birthday.IsAgeBased || birthday.DistantURI != nil || birthday.Vcalendar != nil {
		return fmt.Errorf("%w: edit this birthday's calendar data in Bonds", ErrVCardUnsafeReplacement)
	}
	// Both device PUT and subscription pull can supersede an editor
	// request still in transit. A mere echo above must not do so.
	if err := orderContactEdit(db, current.ID, nil, []string{dateResource(birthday.ID)}); err != nil {
		return err
	}
	if incoming == "" {
		return NewImportantDateService(db).delete(birthday.ID, current.ID, current.VaultID)
	}
	birthday.CalendarType = "gregorian"
	birthday.OriginalYear, birthday.OriginalMonth, birthday.OriginalDay = nil, nil, nil
	birthday.Year = nil
	birthday.Month, birthday.Day = &month, &day
	birthday.DatePrecision = importantDatePrecisionMonthDay
	birthday.IsYearUnknown = year == 0
	if year != 0 {
		birthday.Year = &year
		birthday.DatePrecision = importantDatePrecisionFull
	}
	if err := updateContactRecord(db, birthday, current.ID, current.VaultID, ErrImportantDateNotFound,
		"year", "month", "day", "date_precision",
		"is_year_unknown", "calendar_type", "original_year", "original_month", "original_day",
	); err != nil {
		return err
	}
	// Keep reminder identities, recipients and delivery history; pending schedules
	// must follow the edited birthday instead of continuing to notify on its old day.
	reminders, err := linkedReminders(db, birthday)
	if err != nil {
		return err
	}
	for i := range reminders {
		if err := syncLinkedReminderDate(db, current.VaultID, &reminders[i], birthday); err != nil {
			return err
		}
	}
	return nil
}

func reconcileVCardInformation(db *gorm.DB, card vcard.Card, current *models.Contact, accountID string) error {
	for _, group := range []struct{ field, kind string }{{vcard.FieldTelephone, "phone"}, {vcard.FieldEmail, "email"}} {
		var infoType models.ContactInformationType
		if err := db.Where("account_id = ? AND type = ?", accountID, group.kind).First(&infoType).Error; err != nil {
			return err
		}
		retained := map[uint]bool{}
		for _, field := range card[group.field] {
			value, err := vcardInformationValue(field, group.kind)
			if err != nil {
				return err
			}
			if value == "" {
				continue
			}
			kind, preferred := vcardInformationMetadata(field, group.kind)
			var match *models.ContactInformation
			// Semantic matching keeps IDs and user kind aliases across v3/v4 wire
			// normalization. An email edit must never recreate unrelated phone rows.
			// Accept exact legacy TEXT too: GET then PUT must preserve its row identity.
			for i := range current.ContactInformations {
				info := &current.ContactInformations[i]
				if retained[info.ID] || ptrToStr(info.ContactInformationType.Type) != group.kind || (info.Data != value && storedVCardInformationValue(info.Data, group.kind) != value) {
					continue
				}
				if match == nil {
					match = info
				}
				if normalizedInformationKind(info, group.kind) == kind && info.Pref == preferred {
					match = info
					break
				}
			}
			if match != nil {
				retained[match.ID] = true
				updates := map[string]any{}
				if match.Data != value {
					updates["data"] = value
				}
				if normalizedInformationKind(match, group.kind) != kind || match.Pref != preferred {
					updates["kind"], updates["pref"] = strPtrOrNil(kind), preferred
				}
				if len(updates) == 0 {
					continue
				}
				if err := db.Model(&models.ContactInformation{}).Where("id = ?", match.ID).Updates(updates).Error; err != nil {
					return err
				}
			} else {
				info := models.ContactInformation{ContactID: current.ID, TypeID: infoType.ID, Data: value, Kind: strPtrOrNil(kind), Pref: preferred}
				if err := db.Create(&info).Error; err != nil {
					return err
				}
				if !preferred {
					if err := db.Model(&info).Update("pref", false).Error; err != nil {
						return err
					}
				}
			}
		}
		for _, info := range current.ContactInformations {
			if ptrToStr(info.ContactInformationType.Type) == group.kind && !retained[info.ID] {
				if err := db.Delete(&info).Error; err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func normalizedInformationKind(info *models.ContactInformation, group string) string {
	mapper := phoneKindToVCardTypes
	if group == "email" {
		mapper = emailKindToVCardTypes
	}
	kind, _ := vcardInformationMetadata(&vcard.Field{Params: contactInformationParams(info, mapper)}, group)
	return kind
}

func vcardInformationMetadata(field *vcard.Field, group string) (string, bool) {
	types := map[string]bool{}
	preferred := field.Params.Get(vcard.ParamPreferred) == "1"
	// Only the wire decoder knows which commas separated TYPE values.
	// A literal suffix such as ",pref" must not make a number preferred.
	for _, value := range field.Params[vcard.ParamType] {
		types[strings.ToLower(strings.TrimSpace(value))] = true
	}
	preferred = preferred || types["pref"]
	delete(types, "pref")
	delete(types, "internet")
	delete(types, "voice")
	if types["cell"] {
		delete(types, "cell")
		types["mobile"] = true
	}
	// Kind is a user-facing label. Standard composite phone kinds use the same
	// spelling as the Bonds editor and exporter.
	if group == "phone" && types["fax"] {
		if types["home"] {
			return "home fax", preferred
		}
		if types["work"] {
			return "work fax", preferred
		}
	}
	tokens := make([]string, 0, len(types))
	for token := range types {
		tokens = append(tokens, token)
	}
	slices.Sort(tokens)
	return strings.Join(tokens, ","), preferred
}

func reconcileVCardAddresses(db *gorm.DB, card vcard.Card, current *models.Contact) error {
	pivots, addresses, err := lockLinkedAddresses(db, []string{current.ID}, current.VaultID)
	if err != nil {
		return err
	}
	addressesByID := make(map[uint]models.Address, len(addresses))
	for _, address := range addresses {
		addressesByID[address.ID] = address
	}
	// A merge can retain multiple histories for the same shared Address row.
	// Match each projected occurrence to its association, not the address ID;
	// otherwise an unchanged second ADR creates another address on every sync.
	retained := map[uint]bool{}
	var unmatched []*vcard.Address
	for _, incoming := range card.Addresses() {
		found := false
		for _, pivot := range pivots {
			if retained[pivot.ID] {
				continue
			}
			address, exists := addressesByID[pivot.AddressID]
			if exists && sameVCardAddress(&address, incoming) && maps.Equal(address.ComponentLists, addressLists(incoming)) {
				retained[pivot.ID], found = true, true
				break
			}
		}
		if !found {
			unmatched = append(unmatched, incoming)
		}
	}
	// Match exact lists first. A device can also change just the comma
	// roles: keep the address history and geocoding without changing
	// another contact's view of a shared row.
	pending := make(vcard.Card)
	for _, incoming := range unmatched {
		found := false
		for _, pivot := range pivots {
			address, exists := addressesByID[pivot.AddressID]
			if retained[pivot.ID] || !exists || !sameVCardAddress(&address, incoming) {
				continue
			}
			var links int64
			if err := db.Model(&models.ContactAddress{}).Where("address_id = ?", address.ID).Count(&links).Error; err != nil {
				return err
			}
			address.ComponentLists = addressLists(incoming)
			if links == 0 {
				return ErrAddressNotFound
			}
			if links == 1 {
				if err := db.Model(&address).Select("component_lists", "updated_at").Updates(&address).Error; err != nil {
					return err
				}
			} else {
				address.ID = 0
				if err := db.Omit(clause.Associations).Create(&address).Error; err != nil {
					return err
				}
				// The copy must roll back with a lost or replaced association.
				result := db.Model(&pivot).Where("contact_id = ? AND address_id = ?", current.ID, pivot.AddressID).Update("address_id", address.ID)
				if result.Error != nil {
					return result.Error
				}
				if result.RowsAffected != 1 {
					return ErrAddressNotFound
				}
			}
			retained[pivot.ID], found = true, true
			break
		}
		if !found {
			pending.AddAddress(incoming)
		}
	}
	for _, pivot := range pivots {
		if retained[pivot.ID] {
			continue
		}
		address := addressesByID[pivot.AddressID]
		// Reject only the removed record whose unrepresented detail would be lost.
		// Unchanged history/shared rows do not prohibit adding or editing other ADRs.
		if pivot.IsPastAddress || pivot.DateFrom != nil || pivot.DateTo != nil || address.AddressTypeID != nil || address.Line2 != nil {
			return fmt.Errorf("%w: edit this address's details or history in Bonds", ErrVCardUnsafeReplacement)
		}
		result := db.Where("contact_id = ? AND address_id = ?", current.ID, pivot.AddressID).Delete(&pivot)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return ErrAddressNotFound
		}
		var links int64
		if err := db.Model(&models.ContactAddress{}).Where("address_id = ?", address.ID).Count(&links).Error; err != nil {
			return err
		}
		// Removing a shared link must never remove another contact's address.
		if links == 0 {
			if err := db.Delete(&address).Error; err != nil {
				return err
			}
		}
	}
	return ImportContactVCardFields(db, pending, current.ID, current.VaultID, "")
}

func sameVCardAddress(address *models.Address, incoming *vcard.Address) bool {
	// Client casing/whitespace normalization must retain geocoded coordinates.
	for _, pair := range [][2]string{{ptrToStr(address.Line1), incoming.StreetAddress}, {ptrToStr(address.City), incoming.Locality}, {ptrToStr(address.Province), incoming.Region}, {ptrToStr(address.PostalCode), incoming.PostalCode}, {ptrToStr(address.Country), incoming.Country}} {
		if !strings.EqualFold(strings.Join(strings.Fields(pair[0]), " "), strings.Join(strings.Fields(pair[1]), " ")) {
			return false
		}
	}
	return true
}
