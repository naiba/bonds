package services

import (
	"errors"
	"net/url"
	"sort"
	"strings"

	"github.com/naiba/bonds/internal/models"
	"gorm.io/gorm"
)

var errDavObjectChanged = errors.New("CardDAV object ownership changed")

// A server may return an absolute href for PUT and a path for REPORT.
// Only expand the two spellings within this subscription's own origin.
func davObjectURIs(sub *models.AddressBookSubscription, path string) []string {
	uris := []string{path}
	u, err := url.Parse(path)
	if err != nil || !strings.HasPrefix(u.Path, "/") {
		return uris
	}
	if u.Host == "" {
		return append(uris, davSubscriptionHost(sub.URI)+path)
	}
	if davSubscriptionHost(path) == davSubscriptionHost(sub.URI) {
		return append(uris, u.RequestURI())
	}
	return uris
}

func matchesDavBook(path string, sub *models.AddressBookSubscription) bool {
	u, err := url.Parse(path)
	if err != nil || u.Host != "" && davSubscriptionHost(path) != davSubscriptionHost(sub.URI) {
		return false
	}
	if davURIHasBase(path, sub.AddressBookPath) {
		return true
	}
	// A service root used for discovery is not evidence of ownership of
	// every address book. Older records can also name a direct book URI.
	base, err := url.Parse(sub.URI)
	if err != nil || !davURIHasBase(path, sub.URI) {
		return false
	}
	parent := strings.LastIndex(u.Path, "/")
	return sub.AddressBookPath == "" || parent > 0 && strings.TrimRight(base.Path, "/") == u.Path[:parent]
}

func subscriptionBooks(db *gorm.DB, vaultID string) ([]models.AddressBookSubscription, error) {
	var books []models.AddressBookSubscription
	err := db.Select("id", "uri", "address_book_path").Where("vault_id = ?", vaultID).Find(&books).Error
	return books, err
}

func legacyBookOwner(path string, books []models.AddressBookSubscription) string {
	owner := ""
	for i := range books {
		if matchesDavBook(path, &books[i]) {
			if owner != "" {
				return ""
			}
			owner = books[i].ID
		}
	}
	return owner
}

// The contact columns predate per-subscription mappings. Never adopt another
// book's object, even if both servers use the same relative path and ETag.
func legacyDavContacts(db *gorm.DB, sub *models.AddressBookSubscription) *gorm.DB {
	mapped := db.Model(&models.ContactSubscriptionState{}).Select("1").
		Where("contact_id = contacts.id AND (address_book_subscription_id = ? OR distant_uri = contacts.distant_uri)", sub.ID)
	return db.Model(&models.Contact{}).Where("vault_id = ? AND distant_uri IS NOT NULL AND NOT EXISTS (?)", sub.VaultID, mapped)
}

// A zero state ID denotes an unambiguous legacy match. An empty contact ID
// denotes a new object. Never pick an arbitrary owner for a duplicate mapping.
func resolveDavObject(tx *gorm.DB, sub *models.AddressBookSubscription, path string) (models.ContactSubscriptionState, error) {
	var match models.ContactSubscriptionState
	uris := davObjectURIs(sub, path)
	var states []models.ContactSubscriptionState
	if err := tx.Where("address_book_subscription_id = ? AND distant_uri IN ?", sub.ID, uris).Find(&states).Error; err != nil {
		return match, err
	}
	for _, state := range states {
		var count int64
		if err := tx.Model(&models.Contact{}).Where("id = ? AND vault_id = ?", state.ContactID, sub.VaultID).Count(&count).Error; err != nil {
			return match, err
		}
		if count == 0 {
			if err := tx.Delete(&state).Error; err != nil {
				return match, err
			}
			continue
		}
		if match.ID != 0 {
			return match, errDavObjectChanged
		}
		match = state
	}
	if match.ID != 0 {
		return match, nil
	}
	return resolveLegacyDavObject(tx, sub, uris)
}

func resolveLegacyDavObject(tx *gorm.DB, sub *models.AddressBookSubscription, uris []string) (models.ContactSubscriptionState, error) {
	var match models.ContactSubscriptionState
	var candidates []models.Contact
	if err := legacyDavContacts(tx, sub).Select("id", "distant_uri", "distant_etag").Where("distant_uri IN ?", uris).Find(&candidates).Error; err != nil || len(candidates) == 0 {
		return match, err
	}
	books, err := subscriptionBooks(tx, sub.VaultID)
	if err != nil {
		return match, err
	}
	for _, c := range candidates {
		if legacyBookOwner(*c.DistantURI, books) != sub.ID {
			continue
		}
		if match.ContactID != "" {
			return match, errDavObjectChanged
		}
		match = models.ContactSubscriptionState{ContactID: c.ID, AddressBookSubscriptionID: sub.ID, DistantURI: *c.DistantURI, DistantEtag: ptrToStr(c.DistantEtag)}
	}
	return match, nil
}

func unlinkDavObject(tx *gorm.DB, sub *models.AddressBookSubscription, state models.ContactSubscriptionState) error {
	// Take the contact before its mapping, as in move and deletion. Only
	// clear the UID when no other book still publishes the same card.
	other := tx.Model(&models.ContactSubscriptionState{}).Select("1").Where("contact_id = ? AND id <> ?", state.ContactID, state.ID)
	if err := tx.Model(&models.Contact{}).Where("id = ? AND vault_id = ? AND distant_uri IN ?", state.ContactID, sub.VaultID, davObjectURIs(sub, state.DistantURI)).
		UpdateColumns(map[string]any{"distant_uri": nil, "distant_etag": nil, "distant_uuid": gorm.Expr("CASE WHEN EXISTS (?) THEN distant_uuid ELSE NULL END", other)}).Error; err != nil {
		return err
	}
	if state.ID == 0 {
		return nil
	}
	removed := tx.Where("id = ? AND contact_id = ? AND distant_uri = ?", state.ID, state.ContactID, state.DistantURI).Delete(&models.ContactSubscriptionState{})
	if removed.Error != nil {
		return removed.Error
	}
	if removed.RowsAffected != 1 {
		return errDavObjectChanged
	}
	return nil
}

// Retire the old book before changing its endpoint or deleting the subscription.
// Keep the local contacts, including their birthdays and pending deliveries.
func unlinkDavBook(tx *gorm.DB, sub *models.AddressBookSubscription) error {
	var legacy []models.Contact
	if err := legacyDavContacts(tx, sub).Select("id", "distant_uri").Find(&legacy).Error; err != nil {
		return err
	}
	books, err := subscriptionBooks(tx, sub.VaultID)
	if err != nil {
		return err
	}
	var states []models.ContactSubscriptionState
	if err := tx.Where("address_book_subscription_id = ?", sub.ID).Find(&states).Error; err != nil {
		return err
	}
	for _, c := range legacy {
		if legacyBookOwner(*c.DistantURI, books) == sub.ID {
			states = append(states, models.ContactSubscriptionState{ContactID: c.ID, DistantURI: *c.DistantURI})
		}
	}
	sort.Slice(states, func(i, j int) bool { return states[i].ContactID < states[j].ContactID })
	for _, state := range states {
		if err := unlinkDavObject(tx, sub, state); err != nil {
			return err
		}
	}
	return nil
}
