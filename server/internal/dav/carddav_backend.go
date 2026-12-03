package dav

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/emersion/go-vcard"
	"github.com/emersion/go-webdav"
	"github.com/emersion/go-webdav/carddav"
	"github.com/naiba/bonds/internal/models"
	"github.com/naiba/bonds/internal/services"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// CardDAVBackend implements the carddav.Backend interface.
type CardDAVBackend struct {
	db        *gorm.DB
	uploadDir string
}

// NewCardDAVBackend creates a new CardDAV backend.
func NewCardDAVBackend(db *gorm.DB, uploadDir string) *CardDAVBackend {
	return &CardDAVBackend{db: db, uploadDir: uploadDir}
}

func (b *CardDAVBackend) CurrentUserPrincipal(ctx context.Context) (string, error) {
	userID := UserIDFromContext(ctx)
	if userID == "" {
		return "", fmt.Errorf("no user in context")
	}
	return "/dav/principals/" + userID + "/", nil
}

func (b *CardDAVBackend) AddressBookHomeSetPath(ctx context.Context) (string, error) {
	userID := UserIDFromContext(ctx)
	if userID == "" {
		return "", fmt.Errorf("no user in context")
	}
	return "/dav/addressbooks/" + userID + "/", nil
}

func (b *CardDAVBackend) ListAddressBooks(ctx context.Context) ([]carddav.AddressBook, error) {
	userID := UserIDFromContext(ctx)
	if userID == "" {
		return nil, fmt.Errorf("no user in context")
	}

	var userVaults []models.UserVault
	if err := b.db.Where("user_id = ?", userID).Find(&userVaults).Error; err != nil {
		return nil, err
	}

	var books []carddav.AddressBook
	for _, uv := range userVaults {
		var vault models.Vault
		if err := b.db.First(&vault, "id = ?", uv.VaultID).Error; err != nil {
			continue
		}
		ctag, err := b.addressBookCTag(vault.ID)
		if err != nil {
			return nil, err
		}
		books = append(books, carddav.AddressBook{
			Path:                 "/dav/addressbooks/" + userID + "/" + vault.ID + "/",
			Name:                 vault.Name,
			Description:          ptrToStr(vault.Description),
			SupportedAddressData: cardDAVSupportedAddressData(),
			CTag:                 ctag,
		})
	}
	return books, nil
}

func (b *CardDAVBackend) GetAddressBook(ctx context.Context, path string) (*carddav.AddressBook, error) {
	userID := UserIDFromContext(ctx)
	if userID == "" {
		return nil, fmt.Errorf("no user in context")
	}

	vaultID := extractVaultIDFromPath(path, "addressbooks", userID)
	if vaultID == "" {
		return nil, webdav.NewHTTPError(http.StatusNotFound, fmt.Errorf("address book not found"))
	}

	// Verify user has access
	var uv models.UserVault
	if err := b.db.Where("user_id = ? AND vault_id = ?", userID, vaultID).First(&uv).Error; err != nil {
		return nil, webdav.NewHTTPError(http.StatusNotFound, fmt.Errorf("address book not found"))
	}

	var vault models.Vault
	if err := b.db.First(&vault, "id = ?", vaultID).Error; err != nil {
		return nil, webdav.NewHTTPError(http.StatusNotFound, fmt.Errorf("address book not found"))
	}

	ctag, err := b.addressBookCTag(vault.ID)
	if err != nil {
		return nil, err
	}

	return &carddav.AddressBook{
		Path:                 "/dav/addressbooks/" + userID + "/" + vault.ID + "/",
		Name:                 vault.Name,
		Description:          ptrToStr(vault.Description),
		SupportedAddressData: cardDAVSupportedAddressData(),
		CTag:                 ctag,
	}, nil
}

func (b *CardDAVBackend) CreateAddressBook(_ context.Context, _ *carddav.AddressBook) error {
	return webdav.NewHTTPError(http.StatusForbidden, fmt.Errorf("creating address books is not supported"))
}

func (b *CardDAVBackend) DeleteAddressBook(_ context.Context, _ string) error {
	return webdav.NewHTTPError(http.StatusForbidden, fmt.Errorf("deleting address books is not supported"))
}

func (b *CardDAVBackend) GetAddressObject(ctx context.Context, path string, request *carddav.AddressDataRequest) (*carddav.AddressObject, error) {
	if err := validateCardDAVAddressDataRequest(request); err != nil {
		return nil, err
	}

	userID := UserIDFromContext(ctx)
	if userID == "" {
		return nil, fmt.Errorf("no user in context")
	}

	contactID := extractObjectIDFromPath(path, ".vcf")
	if contactID == "" {
		return nil, webdav.NewHTTPError(http.StatusNotFound, fmt.Errorf("address object not found"))
	}

	var contact models.Contact
	// CardDAV should not expose archived contacts.
	if err := preloadContactForCardDAV(b.db).Where("id = ? AND listed = ?", contactID, true).First(&contact).Error; err != nil {
		return nil, webdav.NewHTTPError(http.StatusNotFound, fmt.Errorf("address object not found"))
	}

	if err := b.verifyVaultAccess(userID, contact.VaultID); err != nil {
		return nil, err
	}

	// The object path and every read entry point must use the same collection
	// visibility; a cached multiget href must not bypass a vault's filter.
	if contact.VaultID != extractVaultIDFromAddressObjectPath(path, userID) {
		return nil, webdav.NewHTTPError(http.StatusNotFound, fmt.Errorf("address object not found"))
	}
	view, err := b.loadCardDAVAddressBookView(userID, contact.VaultID)
	if err != nil {
		return nil, err
	}
	if !view.matches(&contact) {
		return nil, webdav.NewHTTPError(http.StatusNotFound, fmt.Errorf("address object not found"))
	}
	object, err := b.contactToAddressObject(&contact, view, userID, request)
	if err != nil {
		return nil, err
	}
	omitUnrequestedCardDAVPhoto(object, cardDAVReportDataRequest(ctx, request))
	return object, nil
}

// ctagStamp renders an aggregated max(updated_at) consistently across the
// database drivers the project supports.
func ctagStamp(value any) string {
	switch v := value.(type) {
	case nil:
		return ""
	case time.Time:
		return v.UTC().Format(time.RFC3339Nano)
	case *time.Time:
		if v == nil {
			return ""
		}
		return v.UTC().Format(time.RFC3339Nano)
	case []byte:
		return string(v)
	case string:
		return v
	default:
		return fmt.Sprintf("%v", v)
	}
}

// addressBookCTag returns an opaque collection tag that changes whenever
// anything the generated vCards depend on changes.
//
// Clients poll an address book with a cheap Depth: 0 PROPFIND and skip the far
// more expensive Depth: 1 enumeration while the CS:getctag they already hold
// still matches. Advertising no tag means every poll re-reads every card:
// macOS Contacts and iOS both re-download the whole collection each cycle.
//
// The tag aggregates over every table BuildContactCardDAVV3 reads, not just
// contacts, because related writes do not touch contacts.updated_at --
// ContactInformationService.Update saves only the contact_information row. That
// is the same reason address object ETags are derived from the encoded card
// rather than from ModTime. Tables owned by the vault rather than the contact
// are aggregated by vault_id, which is deliberately over-inclusive: an unrelated
// edit costs one extra re-enumeration, whereas a missed edit strands a stale
// card on every client indefinitely.
func (b *CardDAVBackend) addressBookCTag(vaultID string) (string, error) {
	listedContacts := func() *gorm.DB {
		return b.db.Model(&models.Contact{}).
			Select("id").
			Where("vault_id = ? AND listed = ?", vaultID, true)
	}

	sources := []struct {
		label string
		scope func() *gorm.DB
	}{
		{"contacts", func() *gorm.DB {
			return b.db.Model(&models.Contact{}).
				Where("vault_id = ? AND listed = ?", vaultID, true)
		}},
		{"contact_information", func() *gorm.DB {
			return b.db.Table("contact_information").Where("contact_id IN (?)", listedContacts())
		}},
		{"contact_address", func() *gorm.DB {
			return b.db.Table("contact_address").Where("contact_id IN (?)", listedContacts())
		}},
		{"contact_important_dates", func() *gorm.DB {
			return b.db.Table("contact_important_dates").Where("contact_id IN (?)", listedContacts())
		}},
		{"contact_companies", func() *gorm.DB {
			return b.db.Table("contact_companies").Where("contact_id IN (?)", listedContacts())
		}},
		{"addresses", func() *gorm.DB {
			return b.db.Table("addresses").Where("vault_id = ?", vaultID)
		}},
		{"companies", func() *gorm.DB {
			return b.db.Table("companies").Where("vault_id = ?", vaultID)
		}},
		{"files", func() *gorm.DB {
			return b.db.Table("files").Where("vault_id = ?", vaultID)
		}},
	}

	digest := sha256.New()
	for _, source := range sources {
		var count int64
		// SQLite hands back max(updated_at) as a string while PostgreSQL returns
		// time.Time, and this project supports both. database/sql will scan
		// either into an any, so the value is normalised in Go rather than cast
		// in dialect-specific SQL.
		var updated any
		row := source.scope().
			Select("count(*) as count, max(updated_at) as updated").
			Row()
		if err := row.Scan(&count, &updated); err != nil {
			return "", fmt.Errorf("carddav ctag: aggregate %s: %w", source.label, err)
		}
		fmt.Fprintf(digest, "%s:%d:%s\n", source.label, count, ctagStamp(updated))
	}
	return hex.EncodeToString(digest.Sum(nil)), nil
}

func (b *CardDAVBackend) ListAddressObjects(ctx context.Context, path string, request *carddav.AddressDataRequest) ([]carddav.AddressObject, error) {
	return b.collectAddressObjects(ctx, path, request, nil)
}

func (b *CardDAVBackend) collectAddressObjects(ctx context.Context, path string, request *carddav.AddressDataRequest, query *carddav.AddressBookQuery) ([]carddav.AddressObject, error) {
	if err := validateCardDAVAddressDataRequest(request); err != nil {
		return nil, err
	}

	userID := UserIDFromContext(ctx)
	if userID == "" {
		return nil, fmt.Errorf("no user in context")
	}

	vaultID := extractVaultIDFromPath(path, "addressbooks", userID)
	if vaultID == "" {
		return nil, webdav.NewHTTPError(http.StatusNotFound, fmt.Errorf("address book not found"))
	}

	if err := b.verifyVaultAccess(userID, vaultID); err != nil {
		return nil, err
	}

	view, err := b.loadCardDAVAddressBookView(userID, vaultID)
	if err != nil {
		return nil, err
	}
	var contacts []models.Contact
	// Sync only listed contacts so archived entries stay off DAV clients.
	if err := preloadContactForCardDAV(b.db).
		Where("vault_id = ? AND listed = ?", vaultID, true).Find(&contacts).Error; err != nil {
		return nil, err
	}

	objects := make([]carddav.AddressObject, 0, len(contacts))
	for i := range contacts {
		if !view.matches(&contacts[i]) {
			continue
		}
		object, err := b.contactToAddressObject(&contacts[i], view, userID, request)
		if err != nil {
			return nil, err
		}
		// Filter each complete card before retaining it. Listing the whole book
		// first would keep every unmatched base64 PHOTO alive even for a query
		// returning no contacts. PHOTO filters and ETags still need the full card.
		if query != nil && !matchesQuery(object.Card, query) {
			continue
		}
		omitUnrequestedCardDAVPhoto(object, request)
		objects = append(objects, *object)
	}
	return objects, nil
}

func (b *CardDAVBackend) QueryAddressObjects(ctx context.Context, path string, query *carddav.AddressBookQuery) ([]carddav.AddressObject, error) {
	var request *carddav.AddressDataRequest
	if query != nil {
		request = &query.DataRequest
	}
	return b.collectAddressObjects(ctx, path, cardDAVReportDataRequest(ctx, request), query)
}

func cardDAVReportDataRequest(ctx context.Context, request *carddav.AddressDataRequest) *carddav.AddressDataRequest {
	if requested, known := ctx.Value(cardDAVReportDataRequestedKey{}).(bool); known && !requested {
		return &carddav.AddressDataRequest{}
	}
	// Empty address-data and direct GET/query callers request complete cards.
	// PROPFIND/list requests retain their separate empty-means-metadata meaning.
	if request != nil && len(request.Props) == 0 {
		full := *request
		full.AllProp = true
		return &full
	}
	return request
}

func omitUnrequestedCardDAVPhoto(object *carddav.AddressObject, request *carddav.AddressDataRequest) {
	// Filtering and ETags need the complete representation first. Only then
	// can metadata and explicit selections without PHOTO release the payload,
	// consistently for query, multiget and list results.
	if request != nil && !request.AllProp && !slices.ContainsFunc(request.Props, func(name string) bool {
		return strings.EqualFold(name, vcard.FieldPhoto)
	}) {
		delete(object.Card, vcard.FieldPhoto)
	}
}

func (b *CardDAVBackend) PutAddressObject(ctx context.Context, path string, card vcard.Card, options *carddav.PutAddressObjectOptions) (*carddav.AddressObject, error) {
	var result *carddav.AddressObject
	err := b.db.Transaction(func(tx *gorm.DB) error {
		backend := *b
		backend.db = tx
		var err error
		result, err = backend.putAddressObject(ctx, path, card, options)
		return err
	})
	return result, err
}

func (b *CardDAVBackend) putAddressObject(ctx context.Context, path string, card vcard.Card, options *carddav.PutAddressObjectOptions) (*carddav.AddressObject, error) {
	// Accept the same versions we advertise, through the same permission and
	// transactional reconciliation path; negotiation must not bypass write safety.
	if version := card.Value(vcard.FieldVersion); version != "3.0" && version != "4.0" {
		return nil, carddav.NewPreconditionError(carddav.PreconditionSupportedAddressData)
	}

	userID := UserIDFromContext(ctx)
	if userID == "" {
		return nil, fmt.Errorf("no user in context")
	}

	// Determine vault ID from path
	vaultID := extractVaultIDFromAddressObjectPath(path, userID)
	if vaultID == "" {
		return nil, webdav.NewHTTPError(http.StatusBadRequest, fmt.Errorf("invalid path"))
	}

	if err := b.verifyVaultWriteAccess(userID, vaultID); err != nil {
		return nil, err
	}

	contactID := extractObjectIDFromPath(path, ".vcf")
	now := time.Now()

	var vault models.Vault
	if err := b.db.First(&vault, "id = ?", vaultID).Error; err != nil {
		return nil, fmt.Errorf("vault not found: %w", err)
	}
	// Contact information types belong to the vault's account. The session
	// account can differ for cross-account shared vaults, and resolving types
	// from it silently dropped TEL/EMAIL values or bound foreign-account types.
	accountID := vault.AccountID
	view, err := b.loadCardDAVAddressBookView(userID, vaultID)
	if err != nil {
		return nil, err
	}

	var contact models.Contact
	if contactID != "" {
		err := b.db.Unscoped().Clauses(clause.Locking{Strength: clause.LockingStrengthUpdate}).First(&contact, "id = ?", contactID).Error
		if err == nil {
			// A global object ID must still belong to the DAV collection vault; otherwise a guessed ID could overwrite another vault's contact.
			if contact.VaultID != vaultID {
				return nil, webdav.NewHTTPError(http.StatusNotFound, fmt.Errorf("address object not found"))
			}
			// Deleted contact IDs remain tombstones. An offline client must
			// not recreate a merged source at its obsolete DAV object path.
			if contact.DeletedAt.Valid {
				return nil, webdav.NewHTTPError(http.StatusGone, fmt.Errorf("address object was deleted"))
			}
			var current models.Contact
			if err := preloadContactForCardDAV(b.db).First(&current, "id = ?", contact.ID).Error; err != nil {
				return nil, err
			}
			// Stale clients may still have excluded objects. Do not overwrite them or
			// reinterpret their existing IDs as new contacts after the filter changes.
			if !view.matches(&current) {
				return nil, webdav.NewHTTPError(http.StatusNotFound, fmt.Errorf("address object not found"))
			}
			if options != nil {
				object, err := b.contactToAddressObject(&current, view, userID, nil)
				if err != nil {
					return nil, err
				}
				// Honor conditional writes while holding the same row lock as a
				// merge. A stale ETag must not overwrite newly combined fields.
				if options.IfMatch.IsSet() {
					match, err := options.IfMatch.MatchETag(object.ETag)
					if err != nil || !match {
						return nil, webdav.NewHTTPError(http.StatusPreconditionFailed, fmt.Errorf("address object changed"))
					}
				}
				if options.IfNoneMatch.IsSet() {
					match, err := options.IfNoneMatch.MatchETag(object.ETag)
					if err != nil || match {
						return nil, webdav.NewHTTPError(http.StatusPreconditionFailed, fmt.Errorf("address object exists"))
					}
				}
			}
			// Fields excluded from this member's address book were never sent to
			// the client; reconcile them against their stored values so they stay
			// untouched even when other members do synchronize them.
			card = view.restoreExcludedProperties(card, services.BuildContactCardDAVV3(&current))
			firstName, lastName := extractNameFromCard(card)
			contact.FirstName = strPtrOrNil(firstName)
			contact.LastName = strPtrOrNil(lastName)
			contact.Nickname = strPtrOrNil(card.Value(vcard.FieldNickname))
			contact.LastUpdatedAt = &now
			if err := b.db.Transaction(func(tx *gorm.DB) error {
				// Preserve legacy employment before writing the new profile title.
				err := services.ReplaceContactVCardFields(tx, card, contact.ID, vaultID, accountID)
				if errors.Is(err, services.ErrVCardInvalidData) {
					return webdav.NewHTTPError(http.StatusBadRequest, err)
				}
				if errors.Is(err, services.ErrVCardUnsafeReplacement) {
					return webdav.NewHTTPError(http.StatusConflict, err)
				}
				if err != nil {
					return err
				}
				// Reconciliation owns company_id; never restore its old selection.
				return tx.Model(&contact).Select("first_name", "last_name", "nickname", "last_updated_at", "updated_at").Updates(&contact).Error
			}); err != nil {
				return nil, err
			}

			if err := preloadContactForCardDAV(b.db).First(&contact, "id = ?", contact.ID).Error; err != nil {
				return nil, err
			}
			if !view.matches(&contact) {
				return nil, webdav.NewHTTPError(http.StatusConflict, fmt.Errorf("contact does not match the address book filters"))
			}
			return b.contactToAddressObject(&contact, view, userID, nil)
		}
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, err
		}
	}

	if options != nil && options.IfMatch.IsSet() {
		return nil, webdav.NewHTTPError(http.StatusPreconditionFailed, fmt.Errorf("address object does not exist"))
	}

	// New contacts may only receive the fields this address book exposes.
	card = view.restoreExcludedProperties(card, nil)
	firstName, lastName := extractNameFromCard(card)
	contact = models.Contact{
		VaultID:       vaultID,
		FirstName:     strPtrOrNil(firstName),
		LastName:      strPtrOrNil(lastName),
		Nickname:      strPtrOrNil(card.Value(vcard.FieldNickname)),
		JobPosition:   strPtrOrNil(card.Value(vcard.FieldTitle)),
		LastUpdatedAt: &now,
	}
	if err := b.db.Create(&contact).Error; err != nil {
		return nil, err
	}

	cvu := models.ContactVaultUser{
		ContactID: contact.ID,
		UserID:    userID,
		VaultID:   vaultID,
	}
	if err := b.db.Create(&cvu).Error; err != nil {
		return nil, err
	}

	// A contact created in a member's label-filtered address book belongs to it:
	// tag it so it stays visible. Deleted labels are skipped here, exactly as
	// reads treat them as unmet; the final view.matches check alone decides
	// whether the create is rejected (e.g. "all" with a deleted label -> 409).
	var existingLabelIDs []uint
	if err := b.db.Model(&models.Label{}).Where("vault_id = ?", vaultID).Pluck("id", &existingLabelIDs).Error; err != nil {
		return nil, err
	}
	for _, labelID := range view.labelIDsForNewContact(existingLabelIDs) {
		if err := b.db.Create(&models.ContactLabel{ContactID: contact.ID, LabelID: labelID}).Error; err != nil {
			return nil, err
		}
	}

	if err := services.ImportContactVCardFields(b.db, card, contact.ID, vaultID, accountID); err != nil {
		// Invalid birthday metadata must reject creates just as it rejects updates.
		if errors.Is(err, services.ErrVCardInvalidData) {
			return nil, webdav.NewHTTPError(http.StatusBadRequest, err)
		}
		// Ambiguous employment can also occur on create. Preserve the same
		// conflict/rollback contract as updates, rather than reporting a 500.
		if errors.Is(err, services.ErrVCardUnsafeReplacement) {
			return nil, webdav.NewHTTPError(http.StatusConflict, err)
		}
		return nil, err
	}

	if err := preloadContactForCardDAV(b.db).First(&contact, "id = ?", contact.ID).Error; err != nil {
		return nil, err
	}
	// Reject non-matching writes in the outer transaction so successful PUTs
	// always remain readable and failed writes leave no contact or child rows.
	if !view.matches(&contact) {
		return nil, webdav.NewHTTPError(http.StatusConflict, fmt.Errorf("contact does not match the address book filters"))
	}
	return b.contactToAddressObject(&contact, view, userID, nil)
}

func (b *CardDAVBackend) DeleteAddressObject(ctx context.Context, path string) error {
	userID := UserIDFromContext(ctx)
	if userID == "" {
		return fmt.Errorf("no user in context")
	}

	contactID := extractObjectIDFromPath(path, ".vcf")
	if contactID == "" {
		return webdav.NewHTTPError(http.StatusNotFound, fmt.Errorf("address object not found"))
	}

	var contact models.Contact
	if err := b.db.First(&contact, "id = ?", contactID).Error; err != nil {
		return webdav.NewHTTPError(http.StatusNotFound, fmt.Errorf("address object not found"))
	}

	if err := b.verifyVaultWriteAccess(userID, contact.VaultID); err != nil {
		return err
	}

	if contact.VaultID != extractVaultIDFromAddressObjectPath(path, userID) {
		return webdav.NewHTTPError(http.StatusNotFound, fmt.Errorf("address object not found"))
	}
	if !contact.CanBeDeleted {
		return webdav.NewHTTPError(http.StatusForbidden, fmt.Errorf("contact cannot be deleted"))
	}

	// DAV deletion reaches the same introducer-clearing model hook as the
	// REST API. Reuse its parent lock protocol rather than locking referrers
	// inside the hook before the selected contact, opposite to merge.
	err := b.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		contacts, err := services.LockContactDeletionOwners(tx, []string{contactID}, contact.VaultID)
		if err != nil {
			return err
		}
		if !contacts[0].CanBeDeleted {
			return services.ErrContactCannotBeDeleted
		}
		var current models.Contact
		if err := preloadContactForCardDAV(tx).First(&current, "id = ?", contactID).Error; err != nil {
			return err
		}
		backend := *b
		backend.db = tx
		view, err := backend.loadCardDAVAddressBookView(userID, current.VaultID)
		if err != nil {
			return err
		}
		if !view.matches(&current) {
			return webdav.NewHTTPError(http.StatusNotFound, fmt.Errorf("address object not found"))
		}
		return tx.Delete(&contacts[0]).Error
	})
	switch {
	case errors.Is(err, services.ErrContactNotFound):
		return webdav.NewHTTPError(http.StatusNotFound, fmt.Errorf("address object not found"))
	case errors.Is(err, services.ErrContactCannotBeDeleted):
		return webdav.NewHTTPError(http.StatusForbidden, fmt.Errorf("contact cannot be deleted"))
	case errors.Is(err, services.ErrContactDeleteChanged):
		return webdav.NewHTTPError(http.StatusConflict, fmt.Errorf("contact references changed; retry deletion"))
	default:
		return err
	}
}

func (b *CardDAVBackend) verifyVaultAccess(userID, vaultID string) error {
	var uv models.UserVault
	if err := b.db.Where("user_id = ? AND vault_id = ?", userID, vaultID).First(&uv).Error; err != nil {
		return webdav.NewHTTPError(http.StatusForbidden, fmt.Errorf("access denied"))
	}
	return nil
}

// DAV membership permits reads, not writes. Apply the same Editor boundary as
// REST before contact, company, employment or deletion side effects can occur.
func (b *CardDAVBackend) verifyVaultWriteAccess(userID, vaultID string) error {
	var uv models.UserVault
	if err := b.db.Where("user_id = ? AND vault_id = ?", userID, vaultID).First(&uv).Error; err != nil || uv.Permission > models.PermissionEditor {
		return webdav.NewHTTPError(http.StatusForbidden, fmt.Errorf("write access denied"))
	}
	return nil
}

func cardDAVSupportedAddressData() []carddav.AddressDataType {
	return []carddav.AddressDataType{
		{ContentType: vcard.MIMEType, Version: "3.0"},
		{ContentType: vcard.MIMEType, Version: "4.0"},
	}
}

func validateCardDAVAddressDataRequest(request *carddav.AddressDataRequest) error {
	if request == nil {
		return nil
	}
	if request.ContentType != "" && request.ContentType != vcard.MIMEType {
		return carddav.NewPreconditionError(carddav.PreconditionSupportedAddressData)
	}
	if request.Version != "" && request.Version != "3.0" && request.Version != "4.0" {
		return carddav.NewPreconditionError(carddav.PreconditionSupportedAddressData)
	}
	return nil
}

// contactToAddressObject converts a Contact model to a CardDAV AddressObject.
// Fields excluded for the requesting member are removed before hashing, so the
// ETag and every read entry point describe only what that address book exposes.
func (b *CardDAVBackend) contactToAddressObject(c *models.Contact, view cardDAVAddressBookView, userID string, request *carddav.AddressDataRequest) (*carddav.AddressObject, error) {
	// A stale or invalid avatar reference must never expose another vault's file.
	projection := *c
	if projection.File != nil && projection.File.VaultID != c.VaultID {
		projection.File = nil
	}
	excluded := view.excludedProperties()
	if slices.Contains(excluded, vcard.FieldPhoto) {
		// Never read image payloads that this address book does not expose.
		projection.File = nil
	}
	card := services.BuildContactCardDAVV3(&projection)
	if err := b.addContactPhoto(card, &projection); err != nil {
		// go-webdav sends error text to clients; keep local storage paths private.
		return nil, webdav.NewHTTPError(http.StatusInternalServerError, errors.New("contact photo unavailable"))
	}
	for _, name := range excluded {
		delete(card, name)
	}
	hash := sha256.New()
	if err := vcard.NewEncoder(hash).Encode(card); err != nil {
		return nil, fmt.Errorf("encode CardDAV v3 card: %w", err)
	}
	// REPORT getetag identifies the default GET resource, not its requested
	// address-data conversion. Hash the full v3 card before projecting v4 so
	// clients can use either REPORT's ETag for subsequent conditional writes.
	if request != nil && request.Version == "4.0" {
		cardV4 := services.BuildContactVCard(&projection)
		for _, name := range excluded {
			delete(cardV4, name)
		}
		if photo := card.Get(vcard.FieldPhoto); photo != nil && photo.Params.Get("ENCODING") == "b" {
			// v4 removed ENCODING=b: embedded bytes belong in a data URI.
			// Reuse the bounded, vault-confined read above rather than reopening.
			mediaType := "image/" + strings.ToLower(photo.Params.Get(vcard.ParamType))
			cardV4.Set(vcard.FieldPhoto, &vcard.Field{
				Value:  "data:" + mediaType + ";base64," + photo.Value,
				Params: vcard.Params{vcard.ParamValue: {"uri"}},
			})
		}
		card = cardV4
	}
	// Content-derived ETags keep DAV caches coherent when related fields change.
	return &carddav.AddressObject{
		Path:    "/dav/addressbooks/" + userID + "/" + c.VaultID + "/" + c.ID + ".vcf",
		ModTime: c.UpdatedAt,
		ETag:    "v3-" + hex.EncodeToString(hash.Sum(nil)),
		Card:    card,
	}, nil
}

func preloadContactForCardDAV(db *gorm.DB) *gorm.DB {
	return db.Preload("ContactInformations.ContactInformationType").
		Preload("Addresses").
		Preload("Labels").
		Preload("ImportantDates.ContactImportantDateType").
		Preload("Company").
		Preload("ContactCompanies", func(db *gorm.DB) *gorm.DB { return db.Order("id ASC") }).
		Preload("ContactCompanies.Company").
		Preload("File")
}

// extractNameFromCard extracts first name and last name from a vCard.
func extractNameFromCard(card vcard.Card) (string, string) {
	name := card.Name()
	if name != nil && (name.GivenName != "" || name.FamilyName != "") {
		return name.GivenName, name.FamilyName
	}
	fn := card.Value(vcard.FieldFormattedName)
	if fn != "" {
		return fn, ""
	}
	return "", ""
}

// matchesQuery checks if a vCard matches a CardDAV address book query.
func matchesQuery(card vcard.Card, query *carddav.AddressBookQuery) bool {
	for _, pf := range query.PropFilters {
		values := card[pf.Name]
		if pf.IsNotDefined {
			if len(values) > 0 {
				return false
			}
			continue
		}
		if len(values) == 0 {
			return false
		}
		for _, tm := range pf.TextMatches {
			match := false
			for _, v := range values {
				if textMatchField(v.Value, tm) {
					match = true
					break
				}
			}
			if !match {
				return false
			}
		}
	}
	return true
}

func textMatchField(value string, tm carddav.TextMatch) bool {
	v := strings.ToLower(value)
	t := strings.ToLower(tm.Text)
	var result bool
	switch tm.MatchType {
	case carddav.MatchEquals:
		result = v == t
	case carddav.MatchStartsWith:
		result = strings.HasPrefix(v, t)
	case carddav.MatchEndsWith:
		result = strings.HasSuffix(v, t)
	default: // MatchContains
		result = strings.Contains(v, t)
	}
	if tm.NegateCondition {
		return !result
	}
	return result
}

// Path parsing helpers

// extractVaultIDFromPath extracts the vault ID from a DAV path like
// /dav/{collection}/{userID}/{vaultID}/
func extractVaultIDFromPath(path, collection, userID string) string {
	prefix := "/dav/" + collection + "/" + userID + "/"
	path = strings.TrimSuffix(path, "/")
	if !strings.HasPrefix(path, prefix) {
		return ""
	}
	rest := strings.TrimPrefix(path, prefix)
	// rest could be "vaultID" or "vaultID/objectID.ext"
	parts := strings.SplitN(rest, "/", 2)
	if len(parts) == 0 || parts[0] == "" {
		return ""
	}
	return parts[0]
}

// extractObjectIDFromPath extracts the object ID from a path like
// .../objectID.vcf or .../objectID.ics
func extractObjectIDFromPath(path, suffix string) string {
	parts := strings.Split(strings.TrimSuffix(path, "/"), "/")
	if len(parts) == 0 {
		return ""
	}
	last := parts[len(parts)-1]
	if !strings.HasSuffix(last, suffix) {
		return ""
	}
	return strings.TrimSuffix(last, suffix)
}

// extractVaultIDFromAddressObjectPath extracts vault ID from a full object path
// like /dav/addressbooks/{userID}/{vaultID}/{objectID}.vcf
func extractVaultIDFromAddressObjectPath(path, userID string) string {
	prefix := "/dav/addressbooks/" + userID + "/"
	if !strings.HasPrefix(path, prefix) {
		return ""
	}
	rest := strings.TrimPrefix(path, prefix)
	parts := strings.SplitN(rest, "/", 2)
	if len(parts) < 2 || parts[0] == "" {
		return ""
	}
	return parts[0]
}

// String helpers

func ptrToStr(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func strPtrOrNil(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}
