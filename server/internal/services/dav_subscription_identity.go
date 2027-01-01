package services

import (
	"errors"
	"maps"
	"net/url"
	"os"
	"slices"
	"sort"
	"strings"

	"github.com/emersion/go-vcard"
	"github.com/emersion/go-webdav/carddav"
	"github.com/google/uuid"
	"github.com/naiba/bonds/internal/models"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

var errDavObjectChanged = errors.New("CardDAV object ownership changed")

// The old client saved URL.Path for the whole href. New mappings keep the
// collection escaped and the filename decoded. Accept the old spelling only
// when re-encoding it preserves every separator and reserved character.
func davCollectionPrefixes(prefix string) (wire, alias string) {
	decoded, err := url.PathUnescape(prefix)
	if err != nil {
		decoded = prefix
	} // old discovery could store a bare percent
	if strings.ContainsAny(decoded, "?#") {
		return prefix, ""
	}
	// A decoded %XX could name another collection under the new convention.
	for i := 0; i+2 < len(decoded); i++ {
		if decoded[i] == '%' {
			if _, err := url.PathUnescape(decoded[i : i+3]); err == nil {
				return prefix, ""
			}
		}
	}
	plain := &url.URL{Path: decoded}
	if decoded == prefix {
		if escaped := plain.EscapedPath(); escaped != prefix {
			return escaped, escaped
		}
		return prefix, ""
	}
	parsed, err := url.Parse(prefix)
	if err != nil || davEscapedPath(parsed) != davEscapedPath(plain) {
		return prefix, ""
	}
	return prefix, decoded
}

// PUT can return an absolute href for a path later seen in REPORT.
// Only expand spellings within the subscription's own origin.
func davObjectURIs(sub *models.AddressBookSubscription, path string) []string {
	uris := []string{path}
	origin := davSubscriptionHost(sub.URI)
	local := path
	if !strings.HasPrefix(path, "/") || strings.HasPrefix(path, "//") {
		u, err := url.Parse(path)
		if err != nil || u.Host == "" || u.User != nil || davSubscriptionHost(path) != origin {
			return uris
		}
		var ok bool
		local, ok = davObjectPath(u)
		if !ok || !strings.HasPrefix(local, "/") || strings.HasPrefix(local, "//") {
			return uris
		}
		uris = append(uris, local)
	}
	start := strings.LastIndexByte(local, '/') + 1
	prefix, alias := davCollectionPrefixes(local[:start])
	name := local[start:]
	if local == path {
		escapedName := (&url.URL{Path: name}).EscapedPath()
		uris = append(uris, origin+prefix+escapedName)
		if prefix != local[:start] {
			uris = append(uris, origin+local[:start]+escapedName)
		}
	}
	if alias != "" {
		uris = append(uris, alias+name)
	}
	return uris
}

func sameDavObjectURI(sub *models.AddressBookSubscription, oldPath, newPath string) bool {
	return slices.Contains(davObjectURIs(sub, oldPath), newPath)
}

func matchesDavBook(path string, sub *models.AddressBookSubscription) bool {
	// A legacy relative name can contain a bare percent, including the
	// collection itself. Check ownership using its unambiguous URI spelling.
	if strings.HasPrefix(path, "/") && !strings.HasPrefix(path, "//") {
		start := strings.LastIndexByte(path, '/') + 1
		prefix, _ := davCollectionPrefixes(path[:start])
		path = prefix + (&url.URL{Path: path[start:]}).EscapedPath()
	}
	u, err := url.Parse(path)
	if err != nil || u.Host != "" && davSubscriptionHost(path) != davSubscriptionHost(sub.URI) {
		return false
	}
	book := sub.AddressBookPath
	if strings.HasPrefix(book, "/") && !strings.HasPrefix(book, "//") {
		book, _ = davCollectionPrefixes(book)
	}
	if davURIHasBase(path, book) {
		return true
	}
	// A service root used for discovery is not evidence of ownership of
	// every address book. Older records can also name a direct book URI.
	base, err := url.Parse(sub.URI)
	if err != nil || !davURIHasBase(path, sub.URI) {
		return false
	}
	objectPath := davEscapedPath(u)
	parent := strings.LastIndex(objectPath, "/")
	return sub.AddressBookPath == "" || parent > 0 && strings.TrimRight(davEscapedPath(base), "/") == objectPath[:parent]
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

// A claimed filename can still refer to a previous occupant. Until a
// first PUT has been staged, neither a pull nor a withdrawal has any
// remote revision to reconcile, even if a UID or the content matches.
func davPublicationCandidates(tx *gorm.DB) *gorm.DB {
	return tx.Table("contact_subscription_states AS state").
		Where("state.retiring_uid IS NULL AND (state.pending_create = ? OR state.card_digest <> '')", false)
}

// An exhausted create has no scheduled worker left to settle it.
// Preserve its staged digest for explicit recovery, without holding
// unrelated pull changes behind a checkpoint that can never advance.
func exhaustedDavCreate(state models.ContactSubscriptionState) bool {
	return state.PendingCreate && state.PushRequested && state.PushLeaseUntil == nil &&
		state.ScheduledAttempts >= maxScheduledDavAttempts
}

func unsentDavCreate(state models.ContactSubscriptionState) bool {
	return state.PendingCreate && state.CardDigest == ""
}

// A zero state ID denotes an unambiguous legacy match. An empty contact ID
// denotes a new object. Never pick an arbitrary owner for a duplicate mapping.
func resolveDavObject(tx *gorm.DB, sub *models.AddressBookSubscription, path string) (models.ContactSubscriptionState, error) {
	var match models.ContactSubscriptionState
	uris := davObjectURIs(sub, path)
	var states []models.ContactSubscriptionState
	if err := davPublicationCandidates(tx).Where("state.address_book_subscription_id = ? AND state.distant_uri IN ?", sub.ID, uris).Find(&states).Error; err != nil {
		return match, err
	}
	for _, state := range states {
		var count int64
		if err := tx.Model(&models.Contact{}).Where("id = ? AND vault_id = ?", state.ContactID, sub.VaultID).Count(&count).Error; err != nil {
			return match, err
		}
		if count == 0 {
			if err := removeDavMappings(tx, tx.Where("id = ?", state.ID)); err != nil {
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
	return legacyDavOwner(tx, sub, legacyDavContacts(tx, sub).Where("distant_uri IN ?", uris))
}

func legacyDavOwner(tx *gorm.DB, sub *models.AddressBookSubscription, query *gorm.DB) (models.ContactSubscriptionState, error) {
	var match models.ContactSubscriptionState
	var candidates []models.Contact
	if err := query.Select("id", "distant_uri", "distant_etag").Find(&candidates).Error; err != nil || len(candidates) == 0 {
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
	return tx.Where("state_id = ?", state.ID).Delete(&models.DavPutRejection{}).Error
}

// Retire the old book before changing its endpoint or deleting the subscription.
// Keep the local contacts, including their birthdays and pending deliveries.
func unlinkDavBook(tx *gorm.DB, sub *models.AddressBookSubscription) error {
	if err := tx.Where("address_book_subscription_id = ?", sub.ID).Delete(&models.DavDisplacedPath{}).Error; err != nil {
		return err
	}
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

// A replacement may be the source of a rename in a later MultiGet.
// Defer only ambiguous cards, keeping ordinary batches streaming.
var errAwaitDavCollection = errors.New("waiting for CardDAV replacement identities")

var errAwaitDavPublication = errors.New("waiting for CardDAV publication verification")

type davPeerReportKey struct{}

type davCollectionPaths struct {
	peer     bool
	full     bool
	paths    map[string]bool
	updated  map[string]bool
	snapshot *os.File
	offset   int64
	deferred []davCollectionRevision
}

func (p davCollectionPaths) removed(sub *models.AddressBookSubscription, path string) bool {
	if p.paths == nil {
		return false
	}
	for _, spelling := range davObjectURIs(sub, path) {
		if p.paths[spelling] {
			return !p.full
		}
	}
	return p.full
}

func (p davCollectionPaths) renamedObject(tx *gorm.DB, sub *models.AddressBookSubscription, uid string) (models.ContactSubscriptionState, error) {
	var match models.ContactSubscriptionState
	if uid == "" {
		return match, nil
	}
	var candidates []models.ContactSubscriptionState
	query := davPublicationCandidates(tx).Select("state.*").
		Joins("JOIN contacts ON contacts.id = state.contact_id").
		Where("state.address_book_subscription_id = ? AND contacts.vault_id = ? AND contacts.deleted_at IS NULL", sub.ID, sub.VaultID).
		Where("COALESCE(state.assigned_uid, NULLIF(contacts.distant_uuid, ''), contacts.id) = ?", uid)
	// Without a deletion or a second changed href, only unfinished
	// publications can explain a new Location in this delta.
	onlyPending := !p.full && len(p.paths) == 0 && len(p.updated) <= 1
	if onlyPending {
		query = query.Where("state.pending_create OR (state.card_digest <> '' AND (state.push_requested OR state.push_lease_until IS NOT NULL))")
	}
	if err := query.Limit(2).Find(&candidates).Error; err != nil {
		return match, err
	}
	if len(candidates) > 1 {
		return match, errDavObjectChanged
	}
	if len(candidates) == 0 {
		if onlyPending {
			return match, nil
		}
		// A rename may be the first sync after an upgrade. Require a unique
		// legacy book as well as the UID before moving its old href.
		legacy, err := legacyDavOwner(tx, sub, legacyDavContacts(tx, sub).Where("distant_uuid = ?", uid))
		if err != nil || legacy.ContactID == "" {
			return match, err
		}
		candidates = append(candidates, legacy)
	}
	for _, path := range davObjectURIs(sub, candidates[0].DistantURI) {
		if p.updated[path] {
			return match, errAwaitDavCollection
		}
	}
	source := candidates[0]
	if source.PendingCreate || p.removed(sub, source.DistantURI) {
		match = source
	} else if !p.full && sub.SyncWay&SyncWayPush != 0 && source.CardDigest != "" &&
		(source.PushRequested || source.PushLeaseUntil != nil) {
		// A location assigned and replaced between checkpoints may never
		// appear in a delta. Neither import a duplicate nor infer a move
		// from the UID alone. Let the publisher check the original href.
		return match, errAwaitDavPublication
	}
	return match, nil
}

// Staging, a server-assigned Location and a REPORT rename all leave
// the same name behind. Remember it in the transaction that changes
// the href, even if a subsequent rejection or withdrawal removes the
// mapping. An unsent reservation has no remote history of its own.
func recordDavPathChange(tx *gorm.DB, sub *models.AddressBookSubscription, state *models.ContactSubscriptionState, path string) error {
	if !unsentDavCreate(*state) && sameDavObjectURI(sub, state.DistantURI, davCreatePath(sub, state.ContactID)) && !sameDavObjectURI(sub, state.DistantURI, path) {
		name := preferredDavFilename(sub, state.ContactID)
		if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&name).Error; err != nil {
			return err
		}
	}

	return tx.Model(&models.Contact{}).Where("id = ? AND vault_id = ? AND distant_uri IN ?", state.ContactID, sub.VaultID, davObjectURIs(sub, state.DistantURI)).
		UpdateColumns(map[string]any{"distant_uri": path, "distant_etag": nil}).Error
}

func moveDavMapping(tx *gorm.DB, sub *models.AddressBookSubscription, state *models.ContactSubscriptionState, path string) error {
	if err := recordDavPathChange(tx, sub, state, path); err != nil {
		return err
	}
	// The destination may reuse the old ETag for different content.
	// Carry the person's identity and pending digest, never the old href's tags.
	before := *state
	state.DistantURI, state.DistantEtag, state.RejectedEtag = path, "", ""
	if state.ID == 0 {
		return tx.Create(state).Error
	}
	moved := matchingDavState(tx, before).UpdateColumns(map[string]any{
		"distant_uri": path, "distant_etag": "", "rejected_etag": "",
	})
	if moved.Error != nil {
		return moved.Error
	}
	if moved.RowsAffected != 1 {
		return errDavObjectChanged
	}
	return nil
}

// The same UID bytes can represent text in one address book and a URI in
// another. Only an accepted card can tell us which representation to use.
func davUIDIsText(card vcard.Card) *bool {
	uid := card.Get(vcard.FieldUID)
	if uid == nil || uid.Value == "" {
		return nil
	}
	kind := uid.Params.Get(vcard.ParamValue)
	if kind == "" {
		if davCardVersion(card) == "3.0" {
			return new(true)
		}
		// We also accept opaque v4 IDs. Treating one as a confirmed URI
		// can turn a literal backslash into "%5C" and change the UID.
		if !strings.Contains(uid.Value, ":") {
			return nil
		}
	}
	return new(strings.EqualFold(kind, "text"))
}

// Use the same v4 projection for the wire, staging and receipt checks. An
// older mapping can contain a text UID that cannot be encoded as a URI.
// Preserve bare local identifiers and the exact spelling of real URIs.
func davSubscriptionCard(base vcard.Card, owner *models.Contact, state models.ContactSubscriptionState) vcard.Card {
	uid := ptrToStr(owner.DistantUUID)
	if state.AssignedUID != nil {
		uid = *state.AssignedUID
	}
	if strings.TrimSpace(uid) == "" {
		// A remote book can explicitly declare our local UUID as text.
		if state.UIDIsText == nil || !*state.UIDIsText {
			return base
		}
		uid = base.Value(vcard.FieldUID)
	}
	card := maps.Clone(base)
	field := &vcard.Field{Value: uid}
	text := state.UIDIsText
	if text != nil && *text || text == nil && strings.ContainsAny(uid, ": ,\\\t\r\n") && vcard.ValidateURI(uid) != nil {
		field.Params = vcard.Params{vcard.ParamValue: {"text"}}
	}
	card.Set(vcard.FieldUID, field)
	return card
}

func davMappingUID(state models.ContactSubscriptionState, owner *models.Contact) string {
	if state.AssignedUID != nil {
		return *state.AssignedUID
	}
	return davOwnerUID(owner)
}

func davOwnerUID(owner *models.Contact) string {
	if uid := ptrToStr(owner.DistantUUID); uid != "" || owner.DistantURI != nil {
		return uid
	}
	return owner.ID
}

// Resolve a reused destination and a disappearing source together. Treating
// them independently would create a duplicate, then delete the original
// contact and its scheduled reminders when processing the old href.
func (p davCollectionPaths) claimDavObject(tx *gorm.DB, sub *models.AddressBookSubscription, obj carddav.AddressObject) (models.ContactSubscriptionState, models.Contact, error) {
	path, incoming := obj.Path, obj.Card.Value(vcard.FieldUID)
	var owner models.Contact
	state, err := resolveDavObject(tx, sub, path)
	if err != nil {
		return state, owner, err
	}
	load := func() error {
		return tx.Clauses(clause.Locking{Strength: clause.LockingStrengthUpdate}).
			Where("id = ? AND vault_id = ?", state.ContactID, sub.VaultID).Take(&owner).Error
	}
	if state.ContactID != "" {
		if err := load(); err != nil {
			return state, owner, err
		}
		uid := davMappingUID(state, &owner)
		// A creation receipt can establish the server's UID exactly
		// once, at its acknowledged href and strong version. A tag
		// learned by pulling an existing card cannot identify a new UID.
		if state.AwaitingUID && incoming != "" && confirmedDavVersion(state) &&
			state.DistantEtag == obj.ETag && state.RejectedEtag == "" && state.PushLeaseUntil == nil {
			if incoming != uid {
				state.AssignedUID = &incoming
			}
			state.AwaitingUID = false
			state.UIDIsText = davUIDIsText(obj.Card)
			err := tx.Model(&state).UpdateColumns(map[string]any{
				"assigned_uid": state.AssignedUID, "uid_is_text": state.UIDIsText, "awaiting_uid": false,
			}).Error
			return state, owner, err
		}
		if incoming == "" || uid == "" || incoming == uid {
			return state, owner, nil
		}
		if p.updated != nil {
			return state, owner, errAwaitDavCollection
		}
		if err := unlinkDavObject(tx, sub, state); err != nil {
			return state, owner, err
		}
		owner = models.Contact{}
	}
	state, err = p.renamedObject(tx, sub, incoming)
	if err != nil || state.ContactID == "" {
		return state, owner, err
	}
	if err := load(); err != nil {
		return state, owner, err
	}
	if davMappingUID(state, &owner) != incoming {
		return state, owner, errDavObjectChanged
	}
	err = moveDavMapping(tx, sub, &state, path)
	return state, owner, err
}

// A reused href has lost its old UID even if the server never reports a
// deletion. Plan every move before changing any mapping so swaps and chains
// preserve identities regardless of response order. The caller locks the book.
func (p davCollectionPaths) reconcileReplacements(tx *gorm.DB, sub *models.AddressBookSubscription) error {
	displaced := make(map[string]models.ContactSubscriptionState)
	for _, obj := range p.deferred {
		state, err := resolveDavObject(tx, sub, obj.Path)
		if err != nil {
			return err
		}
		if state.ContactID == "" {
			continue
		}
		var contact models.Contact
		if err := tx.Clauses(clause.Locking{Strength: clause.LockingStrengthUpdate}).Where("id = ? AND vault_id = ?", state.ContactID, sub.VaultID).Take(&contact).Error; err != nil {
			return err
		}
		uid := davMappingUID(state, &contact)
		if uid == "" || uid == obj.uid {
			continue
		}
		displaced[obj.Path] = state
		for _, path := range davObjectURIs(sub, obj.Path) {
			if p.full {
				delete(p.paths, path)
			} else {
				p.paths[path] = true
			}
		}
	}
	if len(displaced) == 0 {
		return nil
	}
	moves := make(map[string]models.ContactSubscriptionState)
	moving := make(map[string]bool)
	for _, obj := range p.deferred {
		source, err := p.renamedObject(tx, sub, obj.uid)
		if err != nil {
			return err
		}
		if source.ContactID == "" {
			continue
		}
		if moving[source.ContactID] {
			return errDavObjectChanged
		}
		moving[source.ContactID] = true
		moves[obj.Path] = source
	}
	// A different UID displaces the candidate href, not the pending
	// creation. Unless this batch also locates its owner, let the
	// publisher verify the lost PUT before unlinking or importing the
	// replacement. Keep the checkpoint and defer the entire move plan.
	for _, old := range displaced {
		if !moving[old.ContactID] && old.PendingCreate && sub.SyncWay&SyncWayPush != 0 &&
			(old.PushRequested || old.PushLeaseUntil != nil) && !exhaustedDavCreate(old) {
			return errAwaitDavPublication
		}
	}
	for path, old := range displaced {
		if !moving[old.ContactID] && sub.SyncWay&SyncWayPush != 0 && exhaustedDavCreate(old) {
			// The old name has a different owner. Move only the reservation,
			// as for a reused href on PUT recovery. Explicit recovery must
			// still check the UID and digest before creating another card.
			if err := moveDavMapping(tx, sub, &old, davCreatePath(sub, uuid.NewString())); err != nil {
				return err
			}
			delete(displaced, path)
		}
	}
	for path, state := range moves {
		if old, ok := displaced[path]; ok && !moving[old.ContactID] {
			if err := unlinkDavObject(tx, sub, old); err != nil {
				return err
			}
		}
		if err := moveDavMapping(tx, sub, &state, path); err != nil {
			return err
		}
	}
	return nil
}
