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
	push      *services.DavPushService
	search    *services.SearchService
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

// An alternate UID is a collection-local resource, never a second
// path to the same contact or a link to the owner in a different vault.
func addressBookContact(db *gorm.DB, vault, uid string) *gorm.DB {
	return db.Where("vault_id = ? AND ((dav_uid IS NULL AND id = ?) OR dav_uid = ?)", vault, uid, uid)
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
	var view cardDAVAddressBookView
	err := services.ReadCalendarSnapshot(b.db, func(tx *gorm.DB) error {
		// Keep membership filters, contact ownership and BDAY on the same
		// side of a move, including for cached multiget hrefs.
		reader := *b
		reader.db = tx
		if err := addressBookContact(preloadContactForCardDAV(tx), extractVaultIDFromAddressObjectPath(path, userID), contactID).Where("listed = ?", true).First(&contact).Error; err != nil {
			return webdav.NewHTTPError(http.StatusNotFound, fmt.Errorf("address object not found"))
		}
		if err := reader.verifyVaultAccess(userID, contact.VaultID); err != nil {
			return err
		}
		var err error
		view, err = reader.loadCardDAVAddressBookView(userID, contact.VaultID)
		return err
	})
	if err != nil {
		return nil, err
	}
	if !view.matches(&contact) {
		return nil, webdav.NewHTTPError(http.StatusNotFound, fmt.Errorf("address object not found"))
	}
	reportVisibleProperties(ctx, view)
	object, err := b.contactToAddressObject(&contact, view, userID, request)
	if err != nil {
		return nil, err
	}
	omitUnrequestedCardDAVPhoto(object, cardDAVReportDataRequest(ctx, request))
	return object, nil
}

// A missing field only means deletion in a complete view. Use the same
// membership snapshot that produced the data, intersecting multiget views.
func reportVisibleProperties(ctx context.Context, view cardDAVAddressBookView) {
	headers, ok := ctx.Value(cardDAVReportHeaders{}).(http.Header)
	if !ok {
		return
	}
	excluded := view.excludedProperties()
	report := func(header string, properties []string) {
		previous := headers.Get(header)
		visible := []string{}
		for _, key := range properties {
			if !slices.Contains(excluded, key) && (previous == "" || slices.Contains(strings.Split(previous, ","), key)) {
				visible = append(visible, key)
			}
		}
		if len(visible) == 0 {
			visible = append(visible, "none")
		}
		headers.Set(header, strings.Join(visible, ","))
	}
	report(services.DavVisibleDatesHeader, []string{vcard.FieldBirthday, vcard.FieldAnniversary})
	report(services.DavVisiblePropertiesHeader, services.DavReplaceableProperties)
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

	var view cardDAVAddressBookView
	var contacts []models.Contact
	err := services.ReadCalendarSnapshot(b.db, func(tx *gorm.DB) error {
		reader := *b
		reader.db = tx
		if err := reader.verifyVaultAccess(userID, vaultID); err != nil {
			return err
		}
		var err error
		view, err = reader.loadCardDAVAddressBookView(userID, vaultID)
		if err != nil {
			return err
		}
		// Sync only listed contacts so archived entries stay off DAV clients.
		return preloadContactForCardDAV(tx).Where("vault_id = ? AND listed = ?", vaultID, true).Find(&contacts).Error
	})
	if err != nil {
		return nil, err
	}

	reportVisibleProperties(ctx, view)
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
	var publication services.DavPublication
	var before, owner models.Contact
	err := services.CalendarWriteTransaction(b.db, func(tx *gorm.DB) error {
		backend := *b
		backend.db = tx
		var err error
		result, err = backend.putAddressObject(ctx, path, card, options, &publication, &before, &owner)
		if err != nil {
			return err
		}
		if source, ok := ctx.Value(cardDAVPublicationSource{}).(string); ok {
			return publication.QueueFromPeer(tx, &owner, source, card)
		}
		return publication.QueueDeviceEdit(tx, &before, &owner)
	})
	if err == nil {
		publication.PublishAsync()
		b.search.RefreshContacts(owner.ID)
	}
	return result, err
}

func (b *CardDAVBackend) putAddressObject(ctx context.Context, path string, card vcard.Card, options *carddav.PutAddressObjectOptions, publication *services.DavPublication, before, owner *models.Contact) (*carddav.AddressObject, error) {
	// Accept the same versions we advertise, through the same permission and
	// transactional reconciliation path; negotiation must not bypass write safety.
	if version := card.Value(vcard.FieldVersion); version != "3.0" && version != "4.0" {
		return nil, carddav.NewPreconditionError(carddav.PreconditionSupportedAddressData)
	}
	if !services.ValidDavCardIdentity(card) {
		return nil, webdav.NewHTTPError(http.StatusBadRequest, services.ErrVCardInvalidData)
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

	if err := publication.LockBooks(b.db, b.push, vaultID); err != nil {
		return nil, err
	}
	contactID := extractObjectIDFromPath(path, ".vcf")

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

	// Lock public identities in merge order, including hidden contacts and
	// tombstones. A matching ETag only proves the requested resource.
	uid := strings.TrimSpace(card.Value(vcard.FieldUID))
	_, peer := ctx.Value(cardDAVPublicationSource{}).(string)
	excluded := view.excludedProperties()
	acceptAnniversary := peer && !slices.Contains(excluded, vcard.FieldAnniversary)
	// QueueFromPeer must not confirm a different set of contact details.
	// A filtered date in the request must also be rejected, but an omitted
	// hidden date is preserved by the existing date reconciliation rules.
	rejectFiltered := func(c vcard.Card, incoming bool) error {
		if peer {
			for _, key := range excluded {
				if len(c[key]) == 0 {
					continue
				}
				date := key == vcard.FieldBirthday || key == vcard.FieldAnniversary || key == "X-ANNIVERSARY"
				if (incoming && date) || slices.Contains(services.DavReplaceableProperties, key) {
					// A 409 would retry the same inadmissible representation.
					return webdav.NewHTTPError(http.StatusUnprocessableEntity, services.ErrVCardUnsafeReplacement)
				}
			}
		}
		return nil
	}
	if err := rejectFiltered(card, true); err != nil {
		return nil, err
	}
	if peer {
		card = services.ContactFieldsWithoutDisplayFallback(card)
	}
	peerCreate := peer && options != nil && options.IfNoneMatch == "*" && contactID == uid && services.ValidDavPeerID(uid)
	var locked []models.Contact
	if err := b.db.Unscoped().Clauses(clause.Locking{Strength: clause.LockingStrengthUpdate}).
		Where("id IN ? OR (vault_id = ? AND dav_uid IN ?)", []string{contactID, uid}, vaultID, []string{contactID, uid}).Order("id").Find(&locked).Error; err != nil {
		return nil, err
	}
	// A pull-only subscription can accept a revision while we wait for
	// the owner. Dating this edit before that receipt loses the next conflict.
	now := time.Now()
	var contact models.Contact
	var conflict, occupied bool
	for _, row := range locked {
		if row.ID == contactID {
			occupied = true
		}
		if row.VaultID != vaultID {
			continue
		}
		if row.AddressBookUID() == contactID {
			contact = row
		} else if row.AddressBookUID() == uid && !row.DeletedAt.Valid {
			conflict = true
		}
	}
	if contact.ID == "" && occupied && !peerCreate {
		return nil, webdav.NewHTTPError(http.StatusNotFound, fmt.Errorf("address object not found"))
	}
	if contact.ID != "" {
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
		if conflict {
			return nil, webdav.NewHTTPError(http.StatusConflict, services.ErrVCardUnsafeReplacement)
		}
		// Fields excluded from this member's address book were never sent to
		// the client; reconcile them against their stored values so they stay
		// untouched even when other members do synchronize them.
		stored := services.BuildContactCardDAVV3(&current)
		if err := rejectFiltered(stored, false); err != nil {
			return nil, err
		}
		// Devices may echo our placeholder FN when editing an unrelated field.
		// Only discount it if the stored card also had an empty structured name.
		if !peer && stored.Value(vcard.FieldName) == ";;;;" {
			card = services.ContactFieldsWithoutDisplayFallback(card)
		}
		card = view.restoreExcludedProperties(card, stored)
		applyDeviceName(&contact, card)
		contact.Nickname = strPtrOrNil(card.Value(vcard.FieldNickname))
		contact.LastUpdatedAt = &now
		if err := b.db.Transaction(func(tx *gorm.DB) error {
			if err := services.OrderContactProfileChanges(tx, &current, &contact); err != nil {
				return err
			}
			// Preserve legacy employment before writing the new profile title.
			err := services.ReplaceContactVCardFields(tx, card, contact.ID, vaultID, accountID)
			if err == nil && acceptAnniversary {
				err = services.ReconcilePeerAnniversary(tx, card, &current)
			}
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
			return tx.Model(&contact).Select("name_lists", "first_name", "last_name", "middle_name", "prefix", "suffix", "nickname", "last_updated_at", "updated_at").Updates(&contact).Error
		}); err != nil {
			return nil, err
		}

		if err := preloadContactForCardDAV(b.db).First(&contact, "id = ?", contact.ID).Error; err != nil {
			return nil, err
		}
		if !view.matches(&contact) {
			return nil, webdav.NewHTTPError(http.StatusConflict, fmt.Errorf("contact does not match the address book filters"))
		}
		*before = current
		*owner = contact
		return b.contactToAddressObject(&contact, view, userID, nil)
	}

	if options != nil && options.IfMatch.IsSet() {
		return nil, webdav.NewHTTPError(http.StatusPreconditionFailed, fmt.Errorf("address object does not exist"))
	}

	if conflict {
		return nil, webdav.NewHTTPError(http.StatusConflict, services.ErrVCardUnsafeReplacement)
	}
	// New contacts may only receive the fields this address book exposes.
	card = view.restoreExcludedProperties(card, nil)
	contact = models.Contact{
		VaultID:       vaultID,
		Nickname:      strPtrOrNil(card.Value(vcard.FieldNickname)),
		JobPosition:   strPtrOrNil(card.Value(vcard.FieldTitle)),
		LastUpdatedAt: &now,
	}
	// A conditional peer create must remain discoverable at the same
	// href after a lost response. Never adopt a device-supplied UID or
	// bypass the existing owner, member filter and tombstone checks above.
	applyDeviceName(&contact, card)
	if peerCreate {
		contact.ID = uid
		if err := services.CreateDavPeerContact(b.db, &contact); err != nil {
			if errors.Is(err, gorm.ErrDuplicatedKey) {
				return nil, webdav.NewHTTPError(http.StatusPreconditionFailed, fmt.Errorf("address object exists"))
			}
			return nil, err
		}
	} else if err := b.db.Create(&contact).Error; err != nil {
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

	err = services.ImportContactVCardFields(b.db, card, contact.ID, vaultID, accountID)
	if err == nil && acceptAnniversary {
		err = services.ReconcilePeerAnniversary(b.db, card, &contact)
	}
	if err != nil {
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
	*owner = contact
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
	if err := addressBookContact(b.db, extractVaultIDFromAddressObjectPath(path, userID), contactID).First(&contact).Error; err != nil {
		return webdav.NewHTTPError(http.StatusNotFound, fmt.Errorf("address object not found"))
	}

	if err := b.verifyVaultWriteAccess(userID, contact.VaultID); err != nil {
		return err
	}

	if !contact.CanBeDeleted {
		return webdav.NewHTTPError(http.StatusForbidden, fmt.Errorf("contact cannot be deleted"))
	}

	contactID = contact.ID
	contacts := services.NewContactService(b.db.WithContext(ctx))
	contacts.SetDavPushService(b.push)
	contacts.SetSearchService(b.search)
	err := contacts.DeleteVisibleContact(contactID, contact.VaultID, func(tx *gorm.DB) error {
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
		if current.AddressBookUID() != contact.AddressBookUID() || !view.matches(&current) {
			return webdav.NewHTTPError(http.StatusNotFound, fmt.Errorf("address object not found"))
		}
		options, _ := ctx.Value(cardDAVDeleteConditions{}).(*carddav.PutAddressObjectOptions)
		if options != nil && (options.IfMatch.IsSet() || options.IfNoneMatch.IsSet()) {
			object, err := backend.contactToAddressObject(&current, view, userID, nil)
			if err != nil {
				return err
			}
			return checkDavPreconditions(options.IfMatch, options.IfNoneMatch, object.ETag)
		}
		return nil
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
	projection.ID = c.AddressBookUID()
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
		Path:    "/dav/addressbooks/" + userID + "/" + c.VaultID + "/" + projection.ID + ".vcf",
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

// Devices send either a complete structured name or just the fields
// they support. Update supplied components (including explicit blanks)
// without dropping stored names on an FN-only or shortened PUT.
func applyDeviceName(contact *models.Contact, card vcard.Card) {
	name := services.ContactNameFromVCard(card, contact)
	contact.FirstName = strPtrOrNil(name.GivenName)
	contact.LastName = strPtrOrNil(name.FamilyName)
	count := name.ComponentCount()
	// A shortened N does not replace omitted middle names or honorifics.
	lists := name.Field.ListSeparators()
	for i, roles := range contact.NameLists {
		if i >= max(count, 2) {
			if lists == nil {
				lists = make(map[int]string)
			}
			lists[i] = roles
		}
	}
	contact.NameLists = lists
	if count >= 3 {
		contact.MiddleName = strPtrOrNil(name.AdditionalName)
	}
	if count >= 4 {
		contact.Prefix = strPtrOrNil(name.HonorificPrefix)
	}
	if count >= 5 {
		contact.Suffix = strPtrOrNil(name.HonorificSuffix)
	}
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
