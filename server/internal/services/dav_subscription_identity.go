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

// Older clients stored decoded collections, including bare percent signs.
// Interpret valid escapes once. In particular, %252F is not %2F or a slash.
func davCollectionPrefix(prefix string) string {
	if strings.ContainsAny(prefix, "?#") {
		return prefix
	}
	u, err := url.Parse(prefix)
	if err == nil && u.EscapedPath() == prefix {
		return davEscapedPath(u)
	}
	// A decoded legacy path may contain both spaces and literal %XX.
	// Rebuilding RawPath from Path would turn an ambiguous %2F into a slash.
	for i := 0; i+2 < len(prefix); i++ {
		if prefix[i] == '%' {
			if _, err := url.PathUnescape(prefix[i : i+3]); err == nil {
				return prefix
			}
		}
	}
	return (&url.URL{Path: prefix}).EscapedPath()
}

func davObjectKey(sub *models.AddressBookSubscription, href string) string {
	return davResourceKey(davSubscriptionHost(sub.URI), href)
}

func sameDavObjectURI(sub *models.AddressBookSubscription, oldPath, newPath string) bool {
	return davObjectKey(sub, oldPath) == davObjectKey(sub, newPath)
}

// Index probes include not-yet-backfilled paths. A direct URI hit alone
// cannot rule out another owner with a differently escaped equivalent href.
func matchingDavObject(query *gorm.DB, sub *models.AddressBookSubscription, href string) (*gorm.DB, error) {
	return matchingDavPaths(query.Where("dav_filename_key IN (0, ?)", models.DavFilenameKey(href)), sub, href)
}

// Logs are already restricted by action and contact and have no ownership index.
func matchingDavPaths(query *gorm.DB, sub *models.AddressBookSubscription, href string) (*gorm.DB, error) {
	key := davObjectKey(sub, href)
	candidates := query.Session(&gorm.Session{}).Where("distant_uri IS NOT NULL")
	var stored []string
	if err := candidates.Pluck("distant_uri", &stored).Error; err != nil {
		return nil, err
	}
	// DISTINCT on distant_uri makes SQLite scan the entire ordered URI
	// index. Deduplicate the small indexed bucket after exact comparison.
	matches := stored[:0]
	for _, uri := range stored {
		if davObjectKey(sub, uri) == key && !slices.Contains(matches, uri) {
			matches = append(matches, uri)
		}
	}
	return query.Where("distant_uri IN ?", matches), nil
}

func matchesDavBook(path string, sub *models.AddressBookSubscription) bool {
	// A legacy relative name can contain a bare percent, including the
	// collection itself. Check ownership using its unambiguous URI spelling.
	if strings.HasPrefix(path, "/") && !strings.HasPrefix(path, "//") {
		start := strings.LastIndexByte(path, '/') + 1
		prefix := davCollectionPrefix(path[:start])
		path = prefix + (&url.URL{Path: path[start:]}).EscapedPath()
	}
	u, err := url.Parse(path)
	if err != nil || u.Host != "" && davSubscriptionHost(path) != davSubscriptionHost(sub.URI) {
		return false
	}
	book := sub.AddressBookPath
	if strings.HasPrefix(book, "/") && !strings.HasPrefix(book, "//") {
		book = davCollectionPrefix(book)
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
	var states []models.ContactSubscriptionState
	query := davPublicationCandidates(tx).Where("state.address_book_subscription_id = ?", sub.ID)
	query, err := matchingDavObject(query, sub, path)
	if err != nil {
		return match, err
	}
	if err := query.Find(&states).Error; err != nil {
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
	return resolveLegacyDavObject(tx, sub, path)
}

func resolveLegacyDavObject(tx *gorm.DB, sub *models.AddressBookSubscription, path string) (models.ContactSubscriptionState, error) {
	query, err := matchingDavObject(legacyDavContacts(tx, sub), sub, path)
	if err != nil {
		return models.ContactSubscriptionState{}, err
	}
	return legacyDavOwner(tx, sub, query)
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

func davContactAtMapping(tx *gorm.DB, sub *models.AddressBookSubscription, state models.ContactSubscriptionState) (*gorm.DB, error) {
	owner := tx.Model(&models.Contact{}).Where("id = ? AND vault_id = ?", state.ContactID, sub.VaultID)
	return matchingDavObject(owner, sub, state.DistantURI)
}

func unlinkDavObject(tx *gorm.DB, sub *models.AddressBookSubscription, state models.ContactSubscriptionState) error {
	// Take the contact before its mapping, as in move and deletion. Only
	// clear the UID when no other book still publishes the same card.
	other := tx.Model(&models.ContactSubscriptionState{}).Select("1").Where("contact_id = ? AND id <> ?", state.ContactID, state.ID)
	owner, err := davContactAtMapping(tx, sub, state)
	if err != nil {
		return err
	}
	if err := owner.
		UpdateColumns(map[string]any{"distant_uri": nil, "dav_filename_key": 0, "distant_etag": nil, "distant_uuid": gorm.Expr("CASE WHEN EXISTS (?) THEN distant_uuid ELSE NULL END", other)}).Error; err != nil {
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

const DavVisibleDatesHeader = "X-Bonds-Visible-Dates"

const DavVisiblePropertiesHeader = "X-Bonds-Visible-Properties"

// Properties whose omission in a complete peer representation can clear
// existing contact data. Date visibility has its own backwards-compatible header.
var DavReplaceableProperties = []string{vcard.FieldNickname, vcard.FieldOrganization, vcard.FieldTitle, vcard.FieldTelephone, vcard.FieldEmail, vcard.FieldAddress}

type davPeerReport struct {
	visible     []string
	stableID    bool
	birthday    bool
	anniversary bool
}

type davCollectionPaths struct {
	peer     davPeerReport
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
	return p.paths[davObjectKey(sub, path)] != p.full
}

func (p davCollectionPaths) renamedObject(tx *gorm.DB, sub *models.AddressBookSubscription, uid string) (models.ContactSubscriptionState, error) {
	var match models.ContactSubscriptionState
	if uid == "" {
		return match, nil
	}
	var candidates []models.ContactSubscriptionState
	// COALESCE across a join alone scans the book for every new href.
	// Probe each possible UID source, then enforce precedence and exact
	// equality below. External UIDs are unbounded, so only index a prefix.
	candidatesByUID := tx.Raw(`SELECT ? UNION ALL
        SELECT id FROM contacts WHERE distant_uuid = ? AND vault_id = ? UNION ALL
        SELECT contact_id FROM contact_subscription_states
            WHERE assigned_uid IS NOT NULL AND substr(assigned_uid,1,128) = substr(?,1,128)
                AND assigned_uid = ? AND address_book_subscription_id = ?`, uid, uid, sub.VaultID, uid, uid, sub.ID)
	query := davPublicationCandidates(tx).Select("state.*").
		Where("state.contact_id IN (?)", candidatesByUID).
		// Start with the candidate mappings. SQLite otherwise visits every
		// contact in the vault before testing the UID.
		Joins("CROSS JOIN contacts").Where("contacts.id = state.contact_id").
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
	if p.updated[davObjectKey(sub, candidates[0].DistantURI)] {
		return match, errAwaitDavCollection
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

	owner, err := davContactAtMapping(tx, sub, *state)
	if err != nil {
		return err
	}
	return owner.
		UpdateColumns(map[string]any{"distant_uri": path, "dav_filename_key": models.DavFilenameKey(path), "distant_etag": nil}).Error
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
		"distant_uri": path, "dav_filename_key": models.DavFilenameKey(path), "distant_etag": "", "rejected_etag": "",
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
	// Remote order is independent of MoveMany's contact order. Discover
	// both ends of each possible rename, then verify ownership again under
	// the ordered locks before changing any mapping.
	candidates := p
	candidates.paths = maps.Clone(p.paths)
	owners := make(map[string]bool)
	for _, obj := range p.deferred {
		state, err := resolveDavObject(tx, sub, obj.Path)
		if err != nil {
			return err
		}
		if state.ContactID != "" {
			owners[state.ContactID] = true
			candidates.paths[davObjectKey(sub, obj.Path)] = !p.full
		}
	}
	for _, obj := range p.deferred {
		source, err := candidates.renamedObject(tx, sub, obj.uid)
		if err != nil {
			return err
		}
		if source.ContactID != "" {
			owners[source.ContactID] = true
		}
	}
	ids := slices.Collect(maps.Keys(owners))
	if err := lockContactsBelongToVault(tx, ids, sub.VaultID); err != nil {
		return err
	}
	if len(p.deferred) > 1 && tx.Dialector.Name() == "postgres" {
		// A rename and reuse can have just one existing owner.
		// All cards commit together. A later card must not request
		// publication or a smaller reminder after locking recipients.
		if err := models.LockCalendarPublicationShared(tx, sub.VaultID); err != nil {
			return err
		}
		if _, err := lockReminderIDs(tx.Where("contact_id IN ? AND important_date_id IS NOT NULL", ids)); err != nil {
			return err
		}
	}
	displaced := make(map[string]models.ContactSubscriptionState)
	for _, obj := range p.deferred {
		state, err := resolveDavObject(tx, sub, obj.Path)
		if err != nil {
			return err
		}
		if state.ContactID == "" {
			continue
		}
		if !owners[state.ContactID] {
			return errDavObjectChanged
		}
		var contact models.Contact
		if err := tx.Where("id = ? AND vault_id = ?", state.ContactID, sub.VaultID).Take(&contact).Error; err != nil {
			return err
		}
		uid := davMappingUID(state, &contact)
		if uid == "" || uid == obj.uid {
			continue
		}
		displaced[obj.Path] = state
		p.paths[davObjectKey(sub, obj.Path)] = !p.full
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
		if !owners[source.ContactID] || moving[source.ContactID] {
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
