package services

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"net/url"
	"path"

	"github.com/emersion/go-vcard"
	"github.com/google/uuid"
	"github.com/naiba/bonds/internal/models"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Lock destinations before contacts, as in claimDavPush. An endpoint
// change must either precede the request or retire its mapping afterwards.
func lockPushSubscriptions(tx *gorm.DB, vaultID string) ([]models.AddressBookSubscription, error) {
	return pushSubscriptions(tx.Clauses(clause.Locking{Strength: clause.LockingStrengthShare}).Order("id"), vaultID)
}

// The caller holds the contact for update. Record all books together: the
// current PUT's receipt says nothing about earlier or not-yet-visited books.
// Do not select a filename or publish a digest until the worker claims it.
func queueDavPushes(tx *gorm.DB, contact *models.Contact, books []models.AddressBookSubscription) (map[string]uint, error) {
	return queueDavProperties(tx, contact, books, 0)
}

// These bits are stored per subscription. A receipt from one address book
// must never acknowledge the same edit in another.
const (
	davTelephone uint8 = 1 << iota
	davEmail
	davAddress
	davBirthday
)

func queueDavProperties(tx *gorm.DB, contact *models.Contact, books []models.AddressBookSubscription, properties uint8) (map[string]uint, error) {
	requests := make(map[string]uint, len(books))
	for i := range books {
		book := &books[i]
		state, err := davPushMapping(tx, contact, book)
		// Ambiguous legacy owners prevent publication to this book only.
		// Do not adopt the href or roll back a valid birthday and reminder.
		if errors.Is(err, errDavObjectChanged) {
			entry := models.DavSyncLog{
				AddressBookSubscriptionID: book.ID, ContactID: &contact.ID,
				Action: "error", ErrorMessage: new(err.Error()),
			}
			if err := tx.Create(&entry).Error; err != nil {
				return nil, err
			}
			continue
		}
		if err != nil {
			return nil, err
		}
		if state.RetiringUID != nil {
			// A returning owner may have to resume a paused withdrawal
			// before the new publication can acquire the mapping.
			if state.ScheduledAttempts != 0 {
				if err := tx.Model(&state).UpdateColumn("scheduled_attempts", 0).Error; err != nil {
					return nil, err
				}
			}
			continue
		}
		edited := state.UnpublishedProperties | properties
		if state.ID == 0 {
			state.UnpublishedProperties = edited
			state.PendingCreate = state.ContactID == ""
			state.ContactID, state.AddressBookSubscriptionID = contact.ID, book.ID
			state.PushRequested = true
			if err := tx.Create(&state).Error; err != nil {
				return nil, err
			}
		} else if !state.PushRequested || state.ScheduledAttempts != 0 || edited != state.UnpublishedProperties {
			if err := tx.Model(&state).UpdateColumns(map[string]any{"push_requested": true, "scheduled_attempts": 0, "unpublished_properties": edited}).Error; err != nil {
				return nil, err
			}
		}
		requests[book.ID] = state.ID
	}
	return requests, nil
}

type davPublicationRequest struct {
	contactID string
	mappings  map[string]uint
}

// Batch notifications use one ordered lock pass and one worker, including
// when a shared address changes for several contacts.
func (s *DavPushService) requestDavPushes(ids []string, vault string) ([]davPublicationRequest, error) {
	var requests []davPublicationRequest
	err := CalendarWriteTransaction(s.db, func(tx *gorm.DB) error {
		books, err := lockPushSubscriptions(tx, vault)
		if err != nil || len(books) == 0 {
			return err
		}
		var contacts []models.Contact
		if err := tx.Clauses(clause.Locking{Strength: clause.LockingStrengthUpdate}).
			Where("id IN ? AND vault_id = ?", ids, vault).Order("id").Find(&contacts).Error; err != nil {
			return err
		}
		for i := range contacts {
			mappings, err := queueDavPushes(tx, &contacts[i], books)
			if err != nil {
				return err
			}
			if len(mappings) > 0 {
				requests = append(requests, davPublicationRequest{contacts[i].ID, mappings})
			}
		}
		return nil
	})
	return requests, err
}

func (s *DavPushService) publishRequestedAsync(vault string, requests []davPublicationRequest) {
	if len(requests) == 0 {
		return
	}
	go func() {
		for _, request := range requests {
			release := s.operationLocks.lock(request.contactID)
			s.pushContactRevisions(request.contactID, vault, request.mappings)
			release()
		}
	}()
}

// DavPublication binds a local transaction to its destinations.
// Lock the books before the contact, queue after the final local write,
// and wake the worker only after commit. The worker is optional: a later
// sync can claim the very same mappings if the process exits.
type DavPublication struct {
	push     *DavPushService
	vault    string
	books    []models.AddressBookSubscription
	requests []davPublicationRequest
}

func (p *DavPublication) LockBooks(tx *gorm.DB, push *DavPushService, vault string) error {
	if push == nil {
		return nil
	}
	books, err := lockPushSubscriptions(tx, vault)
	if err != nil {
		return err
	}
	p.push, p.vault, p.books = push, vault, books
	return nil
}

// DavPublicationHeader distinguishes a subscriber's PUT from a device
// edit. The value is a routing hint, never an authorization or a revision.
const DavPublicationHeader = "X-Bonds-Publication"

// DavStableContactID advertises that a canonical href and UID identify
// the same contact in this book, even before any publication.
const DavStableContactID = "stable-contact-id"

func ValidDavPeerID(uid string) bool {
	id, err := uuid.Parse(uid)
	return err == nil && id.Version() == 4 && id.Variant() == uuid.RFC4122 && id.String() == uid
}

// CreateDavPeerContact reserves a canonical peer UID for a new resource.
// Two different vaults can receive their first PUT concurrently. Let the
// primary key arbitrate the first insert, then give the other vault its own
// local ID. Never attach to an existing row or reuse a tombstone in this book.
func CreateDavPeerContact(tx *gorm.DB, contact *models.Contact) error {
	insert := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(contact)
	if insert.Error != nil || insert.RowsAffected == 1 {
		return insert.Error
	}
	uid := contact.ID
	var owner models.Contact
	// A move checks explicit UIDs while holding the primary owner's row.
	// Keep that owner in its vault until the alias is visible to the mover.
	if err := tx.Unscoped().Clauses(clause.Locking{Strength: clause.LockingStrengthShare}).
		Select("vault_id").Where("id = ?", uid).Take(&owner).Error; err != nil {
		return err
	}
	if owner.VaultID == contact.VaultID {
		return gorm.ErrDuplicatedKey
	}
	contact.ID = ""
	contact.DavUID = &uid
	insert = tx.Clauses(clause.OnConflict{DoNothing: true}).Create(contact)
	if insert.Error == nil && insert.RowsAffected == 0 {
		return gorm.ErrDuplicatedKey
	}
	return insert.Error
}

func davPublicationSource(vault, contact string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(vault+"/"+contact)))
}

// QueueFromPeer still publishes to other books. For a reciprocal book,
// remember the incoming version without granting a write: a subsequent
// edit must first GET the exact representation and a strong version.
func (p *DavPublication) QueueFromPeer(tx *gorm.DB, contact *models.Contact, source string, card vcard.Card) error {
	id, uid := contact.ID, contact.AddressBookUID()
	destinations := p.books[:0]
	for i := range p.books {
		book := &p.books[i]
		href := davCreatePath(book, uid)
		// Query values can contain slashes. Use only the collection path
		// for the source, keeping escaped separators and the original href.
		target, err := url.Parse(href)
		if err != nil || source != davPublicationSource(path.Base(path.Dir(davEscapedPath(target))), uid) {
			destinations = append(destinations, *book)
			continue
		}
		if card.Value(vcard.FieldUID) != uid {
			continue
		}
		occupied, err := davPathOccupied(tx, book, href, id)
		if err != nil {
			return err
		}
		if occupied {
			continue
		}
		mapping := models.ContactSubscriptionState{
			ContactID: id, AddressBookSubscriptionID: book.ID, DistantURI: href,
			CardDigest: davExportDigest(card), UIDIsText: davUIDIsText(card), AnniversaryID: new(davAnniversaryID(contact.ImportantDates)),
		}
		if mapping.CardDigest == "" {
			continue
		}
		if uid != davOwnerUID(contact) {
			mapping.AssignedUID = &uid
		}
		// A later accepted PUT supersedes the first digest, not a queued
		// local edit, an uncertain attempt, or a different remote resource.
		// Drop the old tag: a reverse PUT must verify this card by GET.
		var previous models.ContactSubscriptionState
		found := tx.Clauses(clause.Locking{Strength: clause.LockingStrengthUpdate}).
			Where("contact_id = ? AND address_book_subscription_id = ?", id, book.ID).Limit(1).Find(&previous)
		if found.Error != nil {
			return found.Error
		}
		if found.RowsAffected == 0 {
			if err := tx.Create(&mapping).Error; err != nil {
				return err
			}
			continue
		}
		if previous.PushRequested || previous.PendingCreate || previous.PushLeaseUntil != nil || previous.PushAttemptID != "" ||
			previous.RetiringUID != nil || !sameDavObjectURI(book, previous.DistantURI, href) || davMappingUID(previous, contact) != uid {
			continue
		}
		// Receiving a new PUT accepts this book's anniversary as of this
		// transaction. Its timestamp must advance along with the digest.
		if err := tx.Model(&previous).Updates(map[string]any{
			"card_digest": mapping.CardDigest, "uid_is_text": mapping.UIDIsText, "awaiting_uid": false,
			"distant_etag": "", "rejected_etag": "", "rejected_digest": "", "unpublished_properties": 0,
			"anniversary_id": mapping.AnniversaryID, "rejected_local_at": nil, "rejected_birthday_digest": "",
		}).Error; err != nil {
			return err
		}
	}
	p.books = destinations
	return p.Queue(tx, id)
}

// Queue uses the live owner, including any URI assigned by this write.
func (p *DavPublication) Queue(tx *gorm.DB, contactID string) error {
	return p.queueProperties(tx, contactID, 0)
}

func (p *DavPublication) queueProperties(tx *gorm.DB, contactID string, properties uint8) error {
	if len(p.books) == 0 {
		return nil
	}
	var contact models.Contact
	if err := tx.Take(&contact, "id = ? AND vault_id = ?", contactID, p.vault).Error; err != nil {
		return err
	}
	mappings, err := queueDavProperties(tx, &contact, p.books, properties)
	if err != nil {
		return err
	}
	if len(mappings) > 0 {
		p.requests = append(p.requests, davPublicationRequest{contactID, mappings})
	}
	return nil
}

// An unsuccessful conditional PUT consumes its request but never confirms
// the local edit. Commit the conflict marker and request with the detail.
func (p *DavPublication) queueLocalDetail(tx *gorm.DB, contactID, vaultID string, properties uint8) error {
	if err := markLocalVCardChanged(tx, contactID, vaultID); err != nil {
		return err
	}
	return p.queueProperties(tx, contactID, properties)
}

// QueueDeviceEdit compares stored projections, not the incoming card: a
// device can omit hidden fields or reorder them without editing them.
// Keep this outside the reconciliation shared with subscription pulls.
func (p *DavPublication) QueueDeviceEdit(tx *gorm.DB, before, after *models.Contact) error {
	if before.ID == "" {
		return p.Queue(tx, after.ID)
	}
	var changed uint8
	if contactBirthdayVCardValue(before.ImportantDates) != contactBirthdayVCardValue(after.ImportantDates) {
		// The device already updated LastUpdatedAt under the contact lock.
		if err := recordUnpublishedBirthday(tx, after.ID); err != nil {
			return err
		}
		changed |= davBirthday
	}
	if len(p.books) == 0 {
		return nil
	}
	previous, current := BuildContactVCard(before), BuildContactVCard(after)
	for key, bit := range map[string]uint8{
		vcard.FieldTelephone: davTelephone, vcard.FieldEmail: davEmail, vcard.FieldAddress: davAddress,
	} {
		if davPropertyDigest(vcard.Card{key: previous[key]}, false) != davPropertyDigest(vcard.Card{key: current[key]}, false) {
			changed |= bit
		}
	}
	return p.queueProperties(tx, after.ID, changed)
}

// Read just the date fields of the exported card under the contact lock.
// A label edit can add or remove ANNIVERSARY, and deleting the first
// anniversary can reveal another. Neither is a local BDAY conflict.
type davCardDates struct {
	birthday, anniversary string
}

func projectedCardDates(tx *gorm.DB, contactID string) (davCardDates, error) {
	var dates []models.ContactImportantDate
	if err := tx.Where("contact_id = ?", contactID).Preload("ContactImportantDateType").Find(&dates).Error; err != nil {
		return davCardDates{}, err
	}
	return davCardDates{contactBirthdayVCardValue(dates), contactAnniversaryVCardValue(dates)}, nil
}

// Pull-only books and CalDAV edits may never queue a PUT. Remember which
// local field changed even when the birthday row itself has been removed.
func markLocalBirthdayChanged(tx *gorm.DB, contactID, vaultID string) error {
	if err := markLocalVCardChanged(tx, contactID, vaultID); err != nil {
		return err
	}
	return recordUnpublishedBirthday(tx, contactID)
}

func recordUnpublishedBirthday(tx *gorm.DB, contactID string) error {
	return tx.Model(&models.ContactSubscriptionState{}).
		Where("contact_id = ? AND retiring_uid IS NULL", contactID).
		UpdateColumn("unpublished_properties", gorm.Expr("unpublished_properties | ?", davBirthday)).Error
}

// Both single and mixed local edits must compare the final BDAY, even on
// pull-only subscriptions. A partial birthday may have no wire value, and
// a batch can replace it with an equivalent record before commit.
func (p *DavPublication) writeLocalDates(tx *gorm.DB, contactID, vaultID string, nameChanged bool, write func() error) error {
	before, err := projectedCardDates(tx, contactID)
	if err != nil {
		return err
	}
	if err := write(); err != nil {
		return err
	}
	after, err := projectedCardDates(tx, contactID)
	if err != nil || (!nameChanged && before == after) {
		return err
	}
	if before.birthday != after.birthday {
		if err := markLocalBirthdayChanged(tx, contactID, vaultID); err != nil {
			return err
		}
		return p.queueProperties(tx, contactID, davBirthday)
	}
	return p.Queue(tx, contactID)
}

// WriteCalendarDate compares actual projections, including reclassification
// without a DTSTART change. Ordinary events must not cause a remote write.
func (p *DavPublication) WriteCalendarDate(tx *gorm.DB, contactID string, write func() error) error {
	if len(p.books) == 0 {
		return write()
	}
	before, err := projectedCardDates(tx, contactID)
	if err != nil {
		return err
	}
	if err := write(); err != nil {
		return err
	}
	return p.queueChangedDates(tx, contactID, before)
}

// For a newly imported contact the previous projection is empty. Ignore
// skipped or undated records and never enqueue an incoming subscription pull.
func (p *DavPublication) queueChangedDates(tx *gorm.DB, contactID string, before davCardDates) error {
	if len(p.books) == 0 {
		return nil
	}
	after, err := projectedCardDates(tx, contactID)
	if err != nil || before == after {
		return err
	}
	return p.Queue(tx, contactID)
}

func (p *DavPublication) PublishAsync() {
	if len(p.requests) > 0 {
		p.push.publishRequestedAsync(p.vault, p.requests)
	}
}

// Lock destinations before the contact. The writer decides whether the
// exported card changed while it still holds the contact lock.
func (s *DavPushService) writeContact(db *gorm.DB, vault string, write func(*gorm.DB, *DavPublication) error) error {
	var publication DavPublication
	err := CalendarWriteTransaction(db, func(tx *gorm.DB) error {
		if err := publication.LockBooks(tx, s, vault); err != nil {
			return err
		}
		return write(tx, &publication)
	})
	if err == nil {
		publication.PublishAsync()
	}
	return err
}
