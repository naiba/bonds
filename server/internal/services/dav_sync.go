package services

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/emersion/go-vcard"
	"github.com/emersion/go-webdav/carddav"
	"github.com/icholy/digest"
	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
	"github.com/naiba/bonds/pkg/response"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	SyncWayPush = 0x1
	SyncWayPull = 0x2
	SyncWayBoth = 0x3
)

type CardDAVClient interface {
	FindCurrentUserPrincipal(ctx context.Context) (string, error)
	FindAddressBookHomeSet(ctx context.Context, principal string) (string, error)
	FindAddressBooks(ctx context.Context, homeSet string) ([]carddav.AddressBook, error)
	SyncCollection(ctx context.Context, path string, query *carddav.SyncQuery) (*carddav.SyncResponse, error)
	MultiGetAddressBook(ctx context.Context, path string, mg *carddav.AddressBookMultiGet) ([]carddav.AddressObject, error)
	QueryAddressBook(ctx context.Context, path string, query *carddav.AddressBookQuery) ([]carddav.AddressObject, error)
	GetAddressObject(ctx context.Context, path string) (*carddav.AddressObject, error)
	PutAddressObject(ctx context.Context, path string, card vcard.Card) (*carddav.AddressObject, error)
	RemoveAll(ctx context.Context, path string) error
}

type DavTLSConfig struct {
	CustomCAPEM   string
	SkipTLSVerify bool
}

type CardDAVClientFactory interface {
	NewClient(uri, username, password string, tlsConfig DavTLSConfig) (CardDAVClient, error)
}

type DefaultCardDAVClientFactory struct{}

func (f *DefaultCardDAVClientFactory) NewClient(uri, username, password string, tlsConfig DavTLSConfig) (CardDAVClient, error) {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.DialContext = (&net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second, Control: rejectLinkLocalDial}).DialContext
	transport.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12, InsecureSkipVerify: tlsConfig.SkipTLSVerify} //nolint:gosec -- explicit per-subscription opt-in
	if tlsConfig.CustomCAPEM != "" {
		roots, err := x509.SystemCertPool()
		if err != nil {
			roots = x509.NewCertPool()
		}
		if ok := roots.AppendCertsFromPEM([]byte(tlsConfig.CustomCAPEM)); !ok {
			return nil, fmt.Errorf("invalid custom CA certificate")
		}
		transport.TLSClientConfig.RootCAs = roots
	}
	httpClient := &http.Client{
		Timeout: 30 * time.Second,
		Transport: &davETagCompatibilityTransport{
			origin: davSubscriptionHost(uri),
			base: &fallbackAuthTransport{
				username: username,
				password: password,
				base:     transport,
			},
		},
	}
	client, err := carddav.NewClient(httpClient, uri)
	if err != nil {
		return nil, err
	}
	endpoint, err := url.Parse(uri)
	if err != nil {
		return nil, err
	}
	return davResourceClient{Client: client, origin: davSubscriptionHost(uri), endpoint: endpoint}, nil
}

type fallbackAuthTransport struct {
	username   string
	password   string
	useDigest  bool
	digestOnce sync.Once
	digestT    *digest.Transport
	base       http.RoundTripper
}

func (t *fallbackAuthTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if t.useDigest {
		return t.getDigestTransport().RoundTrip(req)
	}

	req.SetBasicAuth(t.username, t.password)
	resp, err := t.baseTransport().RoundTrip(req)
	if err != nil {
		return nil, err
	}

	if resp.StatusCode == http.StatusUnauthorized {
		wwwAuth := resp.Header.Get("Www-Authenticate")
		if _, parseErr := digest.ParseChallenge(wwwAuth); parseErr == nil {
			resp.Body.Close()
			t.useDigest = true
			newReq := req.Clone(req.Context())
			newReq.Header.Del("Authorization")
			return t.getDigestTransport().RoundTrip(newReq)
		}
	}
	return resp, nil
}

func (t *fallbackAuthTransport) getDigestTransport() *digest.Transport {
	t.digestOnce.Do(func() {
		t.digestT = &digest.Transport{
			Username:  t.username,
			Password:  t.password,
			Transport: t.baseTransport(),
		}
	})
	return t.digestT
}

func (t *fallbackAuthTransport) baseTransport() http.RoundTripper {
	if t.base != nil {
		return t.base
	}
	return http.DefaultTransport
}

type DavSyncService struct {
	db            *gorm.DB
	clientService *DavClientService
	vcardService  *VCardService
	clientFactory CardDAVClientFactory
}

func NewDavSyncService(db *gorm.DB, clientService *DavClientService, vcardService *VCardService) *DavSyncService {
	return &DavSyncService{
		db:            db,
		clientService: clientService,
		vcardService:  vcardService,
		clientFactory: &DefaultCardDAVClientFactory{},
	}
}

func (s *DavSyncService) SetClientFactory(factory CardDAVClientFactory) {
	s.clientFactory = factory
}

func (s *DavSyncService) TestConnection(req dto.TestDavConnectionRequest) (*dto.TestDavConnectionResponse, error) {
	client, err := s.clientFactory.NewClient(req.URI, req.Username, req.Password, DavTLSConfig{CustomCAPEM: req.CustomCAPEM, SkipTLSVerify: req.SkipTLSVerify})
	if err != nil {
		return &dto.TestDavConnectionResponse{
			Success: false,
			Error:   fmt.Sprintf("failed to create client: %v", err),
		}, nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	// Step 1: Discover principal (SabreDAV/Baikal requires this)
	principal, principalErr := client.FindCurrentUserPrincipal(ctx)
	if principalErr != nil {
		// Fallback: try empty path for simple servers
		principal = ""
	}

	// Step 2: Find address book home set using principal
	homeSet, err := client.FindAddressBookHomeSet(ctx, principal)
	if err != nil {
		return &dto.TestDavConnectionResponse{
			Success: false,
			Error:   fmt.Sprintf("failed to find address book home set: %v", err),
		}, nil
	}

	books, err := client.FindAddressBooks(ctx, homeSet)
	if err != nil {
		return &dto.TestDavConnectionResponse{
			Success: false,
			Error:   fmt.Sprintf("failed to list address books: %v", err),
		}, nil
	}

	addressBooks := make([]dto.AddressBookInfo, len(books))
	for i, b := range books {
		addressBooks[i] = dto.AddressBookInfo{
			Name: b.Name,
			Path: b.Path,
		}
	}
	return &dto.TestDavConnectionResponse{
		Success:      true,
		AddressBooks: addressBooks,
	}, nil
}

var errDavSyncTokenExpired = errors.New("invalid DAV sync token")

var ErrNoAddressBooksFound = fmt.Errorf("no address books found on remote server")

func (s *DavSyncService) discoverAddressBookPath(ctx context.Context, client CardDAVClient) (string, error) {
	principal, principalErr := client.FindCurrentUserPrincipal(ctx)
	if principalErr != nil {
		principal = ""
	}

	homeSet, err := client.FindAddressBookHomeSet(ctx, principal)
	if err != nil {
		return "", fmt.Errorf("failed to find address book home set: %w", err)
	}

	books, err := client.FindAddressBooks(ctx, homeSet)
	if err != nil {
		return "", fmt.Errorf("failed to list address books: %w", err)
	}

	if len(books) == 0 {
		return "", ErrNoAddressBooksFound
	}

	return books[0].Path, nil
}

// If the publisher stopped before draining a concurrent edit, the next
// sync takes over. An expired lease can also be a stopped retry. Scope the
// export to this book and never use the queued content as a new revision.
func (s *DavPushService) resumeDavPushes(ctx context.Context, subID, vaultID string) (int, error) {
	var pending []models.ContactSubscriptionState
	query := s.db.WithContext(ctx).Table("contact_subscription_states AS state").Select("state.id, state.contact_id").
		Joins("JOIN addressbook_subscriptions AS book ON book.id = state.address_book_subscription_id").
		Joins("JOIN contacts ON contacts.id = state.contact_id AND contacts.vault_id = book.vault_id AND contacts.deleted_at IS NULL").
		Where("book.id = ? AND book.vault_id = ? AND book.active = ? AND (book.sync_way & ?) != 0", subID, vaultID, true, SyncWayPush).
		Where("state.retiring_uid IS NULL AND ((state.push_requested = ? AND state.push_lease_until IS NULL) OR state.push_lease_until <= ?)", true, time.Now().UTC())
	if s.scheduled {
		// Still clear an expired fence after a REPORT confirmed the PUT.
		// Discovery can invalidate a previously exhausted entry-point
		// reservation. The claim checks the exact parent before renewing it.
		query = query.Where("state.scheduled_attempts < ? OR state.push_lease_until IS NOT NULL OR (state.pending_create = ? AND state.card_digest = '' AND state.distant_uri <> '' AND book.address_book_path <> '')", maxScheduledDavAttempts, true)
	}
	err := query.Find(&pending).Error
	if err != nil || len(pending) == 0 {
		return 0, err
	}
	failures := 0
	for _, state := range pending {
		if err := ctx.Err(); err != nil {
			return failures, err
		}
		failures += s.pushContactRevisionsContext(ctx, state.ContactID, vaultID, map[string]uint{subID: state.ID})
	}
	return failures, ctx.Err()
}

func (s *DavSyncService) SyncSubscription(ctx context.Context, subID, vaultID string) (*dto.TriggerSyncResponse, error) {
	return s.syncSubscription(ctx, subID, vaultID, false)
}

func (s *DavSyncService) syncSubscription(ctx context.Context, subID, vaultID string, scheduled bool) (*dto.TriggerSyncResponse, error) {
	push := NewDavPushService(s.db, s.clientService, s.vcardService)
	push.SetClientFactory(s.clientFactory)
	push.scheduled = scheduled
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := CalendarWriteTransaction(s.db.WithContext(ctx), func(tx *gorm.DB) error {
		var sub models.AddressBookSubscription
		if err := lockDavBook(tx, subID, vaultID, &sub); err != nil {
			return err
		}
		return recoverDavRejections(tx, subID, "")
	}); err != nil {
		return nil, err
	}
	withdrawErrors, err := push.resumeDavWithdrawals(ctx, subID, vaultID)
	if err != nil {
		return nil, err
	}
	pushErrors, err := push.resumeDavPushes(ctx, subID, vaultID)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	sub, password, err := s.clientService.beginPull(subID, vaultID, scheduled)
	if err != nil {
		return nil, err
	}

	// A failed write does not invalidate an independent pull. Include it
	// in the response only after deletion and checkpoint decisions.
	result := &dto.TriggerSyncResponse{}
	defer func() { result.Errors += withdrawErrors + pushErrors }()
	// 仅推送（push-only）的订阅不能从远端读取：这个函数做的是“拉取”，
	// 会把远端的联系人导入本地，并且把远端的删除当成本地删除来执行。
	// 用户选仅推送就是要 Bonds 作为唯一的数据来源。
	if sub.SyncWay&SyncWayPull == 0 || scheduled && !sub.Active {
		return result, nil
	}

	startedAt := time.Now()
	// A first sync has no checkpoint, but must still preserve local changes
	// committed while its remote requests are in flight. This is not persisted.
	if sub.LastSynchronizedAt == nil {
		sub.LastSynchronizedAt = &startedAt
	}

	client, err := s.clientFactory.NewClient(sub.URI, sub.Username, password, DavTLSConfig{CustomCAPEM: sub.CustomCAPEM, SkipTLSVerify: sub.SkipTLSVerify})
	if err != nil {
		return nil, fmt.Errorf("failed to create CardDAV client: %w", err)
	}

	var vault models.Vault
	if err := s.db.First(&vault, "id = ?", vaultID).Error; err != nil {
		return nil, fmt.Errorf("vault not found: %w", err)
	}
	accountID := vault.AccountID

	// Discover address book path if not cached
	addressBookPath := sub.AddressBookPath
	if addressBookPath == "" {
		discovered, discoverErr := s.discoverAddressBookPath(ctx, client)
		if discoverErr != nil {
			return nil, fmt.Errorf("failed to discover address book path: %w", discoverErr)
		}
		addressBookPath = discovered
		// Cache the discovered path
		if err := currentPull(s.db, sub).Update("address_book_path", addressBookPath).Error; err != nil {
			return nil, err
		}
		sub.AddressBookPath = addressBookPath
	}
	query := &carddav.SyncQuery{
		DataRequest: carddav.AddressDataRequest{AllProp: true},
		SyncToken:   ptrToStr(sub.DistantSyncToken),
	}
	resp, syncErr := client.SyncCollection(ctx, addressBookPath, query)
	if query.SyncToken != "" && errors.Is(syncErr, errDavSyncTokenExpired) {
		log.Printf("[dav-sync] incremental sync failed for sub %s, falling back to full sync: %v", sub.ID, syncErr)
		query.SyncToken = ""
		resp, syncErr = client.SyncCollection(ctx, addressBookPath, query)
	}
	// First sync and expiry recovery can still query cards and versions
	// together if the listing lacks a usable token or a version.
	if syncErr == nil && !completeDavSyncListing(resp) {
		syncErr = errDavRevisionIncomplete
	}
	// A full query cannot replay deletion events. Keep both parts of the
	// checkpoint until an incremental retry succeeds or the server explicitly
	// rejects the token (RFC 6578, DAV:valid-sync-token).
	if syncErr != nil && (query.SyncToken != "" || errors.Is(syncErr, errDavSyncContinuation)) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		s.logSyncAction(sub.ID, nil, addressBookPath, "", "error", fmt.Sprintf("incremental sync failed: %v", syncErr))
		result.Errors++
		return result, nil
	}
	var token *string
	if syncErr == nil && (query.SyncToken != "" || len(resp.Updated) > 0) {
		s.processCollectionUpdates(ctx, client, resp, sub, accountID, result, query.SyncToken == "")
		// A failed update may be the other half of a rename. Retry both.
		if query.SyncToken != "" && len(resp.Deleted) > 0 && result.Errors == 0 {
			s.processDeletedPaths(resp.Deleted, sub, result)
		}
		token = &resp.SyncToken
	} else {
		if syncErr != nil {
			log.Printf("[dav-sync] SyncCollection failed, falling back to QueryAddressBook: %v", syncErr)
		}
		s.queryFullAddressBook(ctx, client, sub, accountID, result)
	}

	// Even an empty delta only covers the remote snapshot. A completion-time
	// checkpoint would acknowledge local edits committed while awaiting it.
	if result.Errors == 0 {
		if err := s.clientService.UpdateSyncStatus(sub, token, startedAt); err != nil {
			return result, fmt.Errorf("update sync checkpoint: %w", err)
		}
	}
	return result, nil
}

func completeDavSyncListing(resp *carddav.SyncResponse) bool {
	if resp == nil || strings.TrimSpace(resp.SyncToken) == "" {
		return false
	}
	for _, obj := range resp.Updated {
		if !strongDavRevision(obj.ETag) {
			return false
		}
	}
	return true
}

// Only one batch of full cards stays resident. Deferred renames need
// the UID and path during planning, then replay the same verified bytes.
type davCollectionRevision struct {
	carddav.AddressObject
	uid    string
	peer   davPeerReport
	offset int64
}

func (item davCollectionRevision) read(changes *davCollectionPaths) (carddav.AddressObject, error) {
	changes.peer, changes.offset = item.peer, item.offset
	if changes.snapshot != nil {
		card, err := vcard.ReadSnapshot(io.NewSectionReader(changes.snapshot, item.offset, math.MaxInt64-item.offset))
		if err != nil {
			return carddav.AddressObject{}, fmt.Errorf("could not read verified CardDAV snapshot: %w", err)
		}
		item.Card = card
	}
	return item.AddressObject, nil
}

func (s *DavSyncService) processCollectionUpdates(
	ctx context.Context,
	client CardDAVClient,
	syncResp *carddav.SyncResponse,
	sub *models.AddressBookSubscription,
	accountID string,
	result *dto.TriggerSyncResponse,
	full bool,
) {
	changes := davCollectionPaths{full: full, paths: make(map[string]bool), updated: make(map[string]bool, len(syncResp.Updated))}
	if !full {
		for _, path := range syncResp.Deleted {
			changes.paths[davObjectKey(sub, path)] = true
		}
	}
	paths := make([]string, len(syncResp.Updated))
	for i, obj := range syncResp.Updated {
		paths[i] = obj.Path
		changes.updated[davObjectKey(sub, obj.Path)] = true
		if full {
			changes.paths[davObjectKey(sub, obj.Path)] = true
		}
	}

	// A swap can span two batches. Validate the complete snapshot before
	// any upsert, including an apparently independent create in batch one.
	const batchSize = 50
	snapshotError := func() {
		s.logSyncAction(sub.ID, nil, sub.AddressBookPath, "", "error", "could not stage CardDAV snapshot")
		result.Errors++
	}
	if len(paths) > batchSize {
		file, err := os.CreateTemp("", "bonds-carddav-*")
		if err != nil {
			snapshotError()
			return
		}
		// Unlink the private file immediately where supported, including
		// on process interruption. Other systems require closing it first.
		if os.Remove(file.Name()) != nil {
			defer os.Remove(file.Name())
		}
		defer file.Close()
		changes.snapshot = file
	}
	verified := make([]davCollectionRevision, len(paths))
	for i := 0; i < len(paths); i += batchSize {
		end := min(i+batchSize, len(paths))
		batch := paths[i:end]

		changes.peer = davPeerReport{}
		report := context.WithValue(ctx, davPeerReportKey{}, &changes.peer)
		objects, err := client.MultiGetAddressBook(report, sub.AddressBookPath, &carddav.AddressBookMultiGet{
			Paths:       batch,
			DataRequest: carddav.AddressDataRequest{AllProp: true},
		})
		if err != nil {
			log.Printf("[dav-sync] MultiGet failed for batch: %v", err)
			for _, p := range batch {
				s.logSyncAction(sub.ID, nil, p, "", "error", fmt.Sprintf("MultiGet failed: %v", err))
				result.Errors++
			}
			return
		}
		byPath := make(map[string]carddav.AddressObject, len(objects))
		for _, obj := range objects {
			key := davObjectKey(sub, obj.Path)
			if _, duplicate := byPath[key]; duplicate {
				s.logSyncAction(sub.ID, nil, obj.Path, "", "error", "MultiGet returned a duplicate path")
				result.Errors++
				return
			}
			byPath[key] = obj
		}
		for offset, path := range batch {
			obj, found := byPath[davObjectKey(sub, path)]
			expected := syncResp.Updated[i+offset].ETag
			if !found || obj.Card == nil || obj.ETag != expected {
				s.logSyncAction(sub.ID, nil, path, "", "error", "MultiGet did not return the listed revision")
				result.Errors++
				continue
			}
			item := davCollectionRevision{AddressObject: obj, peer: changes.peer}
			if file := changes.snapshot; file != nil {
				position, err := file.Seek(0, io.SeekCurrent)
				if err != nil || vcard.WriteSnapshot(file, obj.Card) != nil {
					snapshotError()
					return
				}
				item.offset = position
				item.Card = nil
			}
			verified[i+offset] = item
		}
		if result.Errors != 0 {
			return
		}
		if len(objects) != len(batch) {
			s.logSyncAction(sub.ID, nil, sub.AddressBookPath, "", "error", "MultiGet returned unexpected cards")
			result.Errors++
			return
		}
	}
	for _, item := range verified {
		if ctx.Err() != nil {
			result.Errors++
			return
		}
		obj, err := item.read(&changes)
		if err != nil {
			s.logSyncAction(sub.ID, nil, item.Path, item.ETag, "error", err.Error())
			result.Errors++
			return
		}
		s.upsertFromObject(obj, sub, accountID, result, &changes)
	}
	s.finishCollection(&changes, sub, accountID, result)
}

func (s *DavSyncService) queryFullAddressBook(
	ctx context.Context,
	client CardDAVClient,
	sub *models.AddressBookSubscription,
	accountID string,
	result *dto.TriggerSyncResponse,
) {
	changes := davCollectionPaths{full: true}
	report := context.WithValue(ctx, davPeerReportKey{}, &changes.peer)
	objects, err := client.QueryAddressBook(report, sub.AddressBookPath, &carddav.AddressBookQuery{
		DataRequest: carddav.AddressDataRequest{AllProp: true},
	})
	if err != nil {
		log.Printf("[dav-sync] QueryAddressBook failed: %v", err)
		s.logSyncAction(sub.ID, nil, sub.AddressBookPath, "", "error", fmt.Sprintf("QueryAddressBook failed: %v", err))
		result.Errors++
		return
	}

	changes.paths = make(map[string]bool, len(objects))
	for _, obj := range objects {
		changes.paths[davObjectKey(sub, obj.Path)] = true
	}
	changes.updated = changes.paths
	for _, obj := range objects {
		s.upsertFromObject(obj, sub, accountID, result, &changes)
	}
	s.finishCollection(&changes, sub, accountID, result)
}

func (s *DavSyncService) finishCollection(changes *davCollectionPaths, sub *models.AddressBookSubscription, accountID string, result *dto.TriggerSyncResponse) {
	if result.Errors != 0 || len(changes.deferred) == 0 {
		return
	}
	changes.updated = nil
	// Moving an href can detach another contact. A later field validation
	// or database failure must roll back both the move and every card in
	// the plan. Keep only small outcomes until the transaction commits.
	outcomes := make([]davPullOutcome, len(changes.deferred))
	path, tag := sub.AddressBookPath, ""
	err := s.applyPullChange(sub, func(tx *gorm.DB) error {
		if err := changes.reconcileReplacements(tx, sub); err != nil {
			return err
		}
		for i, item := range changes.deferred {
			path, tag = item.Path, item.ETag
			obj, err := item.read(changes)
			if err != nil {
				return err
			}
			if err := s.applyDavObject(tx, obj, sub, accountID, *changes, &outcomes[i]); err != nil {
				return err
			}
		}
		return nil
	})
	if errors.Is(err, errPullSuperseded) {
		result.Skipped += len(changes.deferred)
		return
	}
	if err != nil {
		result.Errors++
		s.logSyncAction(sub.ID, nil, path, tag, "error", fmt.Sprintf("reconcile renamed cards: %v", err))
		return
	}
	for i, item := range changes.deferred {
		s.recordDavOutcome(sub.ID, item.AddressObject, outcomes[i], result)
	}
}

var errPullSuperseded = errors.New("subscription pull superseded")

// Checking the token only at completion is too late: an older response
// could already have replaced a birthday or deleted the newer contact.
func (s *DavSyncService) applyPullChange(sub *models.AddressBookSubscription, change func(*gorm.DB) error) error {
	err := CalendarWriteTransaction(s.db, func(tx *gorm.DB) error {
		var owner models.AddressBookSubscription
		err := currentPull(tx, sub).Select("id").Clauses(clause.Locking{Strength: clause.LockingStrengthUpdate}).Take(&owner).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return errPullSuperseded
		}
		if err != nil {
			return err
		}
		if err := recoverDavRejections(tx, sub.ID, ""); err != nil {
			return err
		}
		return change(tx)
	})
	if errors.Is(err, errAwaitDavPublication) {
		// Roll back any partial ownership changes before giving up this
		// batch. A concurrent pull may already own a newer checkpoint.
		if err := currentPull(s.db, sub).UpdateColumn("last_batch", nil).Error; err != nil {
			return err
		}
		return errPullSuperseded
	}
	return err
}

// A new ETag can describe a second rename with the same stale phone.
// Check only the unacknowledged properties. Once those agree, an independent
// update (including a change to another property) can be imported normally.
func davPropertyConflict(tx *gorm.DB, owner models.Contact, properties uint8, incoming vcard.Card) (bool, error) {
	query := tx
	if properties&(davTelephone|davEmail) != 0 {
		query = query.Preload("ContactInformations.ContactInformationType")
	}
	if properties&davAddress != 0 {
		query = query.Preload("Addresses")
	}
	if err := query.Take(&owner, "id = ? AND vault_id = ?", owner.ID, owner.VaultID).Error; err != nil {
		return false, err
	}
	projection := func(card vcard.Card) vcard.Card {
		selected := vcard.Card{}
		if properties&davTelephone != 0 {
			selected[vcard.FieldTelephone] = card[vcard.FieldTelephone]
		}
		if properties&davEmail != 0 {
			selected[vcard.FieldEmail] = card[vcard.FieldEmail]
		}
		if properties&davAddress != 0 {
			selected[vcard.FieldAddress] = card[vcard.FieldAddress]
		}
		return selected
	}
	exact, projected, _ := strings.Cut(davProjectionDigest(projection(BuildContactVCard(&owner)), func(c vcard.Card) string { return davPropertyDigest(c, false) }), ":")
	return !matchesDavFields(projection(incoming), davCardVersion(incoming), exact, projected, davPropertyDigest), nil
}

// A book checkpoint can advance without seeing this card. Compare local
// edits against the accepted resource, including a later successful PUT.
func davConflictBaseline(state models.ContactSubscriptionState, checkpoint *time.Time) *time.Time {
	if state.RejectedLocalAt != nil && (state.RejectedLocalAt.After(state.UpdatedAt) || !strongDavRevision(state.DistantEtag)) {
		return state.RejectedLocalAt
	}
	if state.UpdatedAt.IsZero() || !strongDavRevision(state.DistantEtag) {
		return checkpoint
	}
	// Until the first matching readback confirms the server-assigned
	// identity, a PUT alone cannot supersede a prior pull baseline.
	if checkpoint != nil && state.AwaitingUID && state.UpdatedAt.After(*checkpoint) {
		return checkpoint
	}
	return &state.UpdatedAt
}

// Only the calendar day matters for a birthday conflict. Servers may
// reformat the same date, including an omitted year, on every rename.
func davBirthdayDigest(card vcard.Card) string {
	year, month, day, err := parseVCardBirthday(card)
	if err != nil {
		return ""
	}
	return fmt.Sprintf("%x", sha256.Sum256([]byte(fmt.Sprintf("%04d%02d%02d", year, month, day))))
}

// Track a competing value only when it could actually undo a local day.
// A name-only conflict with an identical birthday should not block a rename.
func rejectedDavBirthday(tx *gorm.DB, state models.ContactSubscriptionState, card vcard.Card) (string, error) {
	if state.UnpublishedProperties&davBirthday == 0 {
		return "", nil
	}
	dates, err := projectedCardDates(tx, state.ContactID)
	if err != nil {
		return "", err
	}
	local := vcard.Card{}
	if dates.birthday != "" {
		local.SetValue(vcard.FieldBirthday, dates.birthday)
	}
	incoming := davBirthdayDigest(card)
	if davBirthdayDigest(local) == incoming {
		return "", nil
	}
	return incoming, nil
}

// A local edit made during the first pull has no prior checkpoint. If we
// forget the rejected revision, replaying it can restore the old card on
// the next sync. Never run import, rename or ownership cleanup here.
func (s *DavSyncService) rejectPublishedConflict(sub *models.AddressBookSubscription, obj carddav.AddressObject) (string, error) {
	uid := obj.Card.Value(vcard.FieldUID)
	if sub.LastBatch == nil || sub.LastSynchronizedAt == nil || uid == "" || !strongDavRevision(obj.ETag) || davCardVersion(obj.Card) == "" {
		return "", nil
	}
	if _, _, _, err := parseVCardBirthday(obj.Card); err != nil {
		return "", nil
	}
	var rejected string
	err := CalendarWriteTransaction(s.db, func(tx *gorm.DB) error {
		var book models.AddressBookSubscription
		// This acknowledgement does not own the book checkpoint. An
		// exclusive lock here would block a concurrent PUT refusal from
		// settling between the owner read and the conditional update.
		locked := tx.Select("id").Clauses(clause.Locking{Strength: clause.LockingStrengthShare}).
			Where("id = ? AND last_batch = ?", sub.ID, publishedDavBatch+*sub.LastBatch).Limit(1).Find(&book)
		if locked.Error != nil || locked.RowsAffected == 0 {
			return locked.Error
		}
		var states []models.ContactSubscriptionState
		query := davPublicationCandidates(tx).Where("state.address_book_subscription_id = ?", sub.ID)
		query, err := matchingDavObject(query, sub, obj.Path)
		if err != nil {
			return err
		}
		if err := query.Limit(2).Find(&states).Error; err != nil || len(states) != 1 {
			return err
		}
		state := states[0]
		// A staged PUT may still receive 412. Remember the competing
		// revision before this batch loses its first-sync reference, but
		// never reject a readback of the exact staged representation.
		if state.PendingCreate || state.RejectedEtag != "" || !strongDavRevision(state.DistantEtag) || state.DistantEtag == obj.ETag ||
			state.CardDigest != "" && (state.PushLeaseUntil == nil && !state.PushRequested || matchesDavCard(state.CardDigest, obj.Card)) {
			return nil
		}
		// This REPORT predates the competing publication. Its snapshot
		// cannot acknowledge a subsequent PUT, even a successful one.
		baseline := davConflictBaseline(state, sub.LastSynchronizedAt)
		if baseline.After(*sub.LastSynchronizedAt) {
			baseline = sub.LastSynchronizedAt
		}
		var owner models.Contact
		found := tx.Clauses(clause.Locking{Strength: clause.LockingStrengthShare}).
			Where("id = ? AND vault_id = ?", state.ContactID, sub.VaultID).Limit(1).Find(&owner)
		if found.Error != nil || found.RowsAffected == 0 || davMappingUID(state, &owner) != uid ||
			owner.LastUpdatedAt == nil || !owner.LastUpdatedAt.After(*baseline) {
			return found.Error
		}
		// The book lock excludes a new publication, but a failed PUT
		// can release its lease and clear its digest during this read.
		// Neither action invalidates a conflict on the same base revision.
		birthday, err := rejectedDavBirthday(tx, state, obj.Card)
		if err != nil {
			return err
		}
		changed := matchingDavResource(tx, state).
			Where("COALESCE(rejected_etag, '') = ''").
			Where("push_lease_until IS NULL OR push_lease_until = ?", state.PushLeaseUntil).
			Where("card_digest = '' OR card_digest = ?", state.CardDigest).
			UpdateColumns(map[string]any{"rejected_etag": obj.ETag, "rejected_digest": davCardDigest(obj.Card), "rejected_local_at": owner.LastUpdatedAt, "rejected_birthday_digest": birthday})
		if changed.RowsAffected == 1 {
			rejected = owner.ID
		}
		return changed.Error
	})
	return rejected, err
}

type davPullOutcome struct {
	contactID string
	action    string
}

func davAnniversaryID(dates []models.ContactImportantDate) uint {
	if date := contactAnniversaryImportantDate(dates); date != nil {
		return date.ID
	}
	return 0
}

func currentDavAnniversaryID(tx *gorm.DB, contactID string) (*uint, error) {
	var dates []models.ContactImportantDate
	if err := tx.Preload("ContactImportantDateType").Where("contact_id = ?", contactID).Find(&dates).Error; err != nil {
		return nil, err
	}
	return new(davAnniversaryID(dates)), nil
}

// A local deletion or reclassification must not hand ownership to the
// next export candidate. Older books retain the soft-deletion safeguard.
func peerAnniversaryConflict(tx *gorm.DB, owner *models.Contact, state models.ContactSubscriptionState, incoming string) (bool, error) {
	date := contactAnniversaryImportantDate(owner.ImportantDates)
	if state.AnniversaryID != nil {
		if *state.AnniversaryID != 0 && *state.AnniversaryID != davAnniversaryID(owner.ImportantDates) {
			return date != nil || incoming != "", nil
		}
	} else if date == nil {
		var removed []models.ContactImportantDate
		if err := tx.Unscoped().Preload("ContactImportantDateType").Where("contact_id=? AND deleted_at > ?", owner.ID, state.UpdatedAt).Find(&removed).Error; err != nil {
			return false, err
		}
		for i := range removed {
			if isAnniversaryImportantDate(&removed[i]) {
				return true, nil
			}
		}
	}
	return date != nil && date.UpdatedAt.After(state.UpdatedAt) && formatImportantDateVCardValue(date) != incoming, nil
}

func (s *DavSyncService) applyDavObject(tx *gorm.DB, obj carddav.AddressObject, sub *models.AddressBookSubscription, accountID string, paths davCollectionPaths, outcome *davPullOutcome) error {
	subID, vaultID := sub.ID, sub.VaultID
	if !ValidDavCardIdentity(obj.Card) {
		// Older tagless echoes can only suppress a duplicate. They
		// must never claim an href or settle a pending publication.
		if len(obj.Card[vcard.FieldVersion]) == 0 && validDavUID(obj.Card) && !strongDavRevision(obj.ETag) {
			state, err := resolveDavObject(tx, sub, obj.Path)
			if err != nil {
				return err
			}
			if state.CardDigest != "" && !state.PendingCreate && !state.PushRequested && state.PushLeaseUntil == nil && state.CardDigest == davCardDigest(obj.Card) {
				outcome.contactID, outcome.action = state.ContactID, "skipped"
				return nil
			}
		}
		return ErrVCardInvalidData
	}
	// A broken revision must never be staged for a path swap, even
	// when the local edit would otherwise win the conflict.
	if _, _, _, err := parseVCardBirthday(obj.Card); err != nil {
		if err != errUnparsedBirthday {
			return err
		}
		owner, lookupErr := resolveDavObject(tx, sub, obj.Path)
		if lookupErr != nil {
			return lookupErr
		}
		if err := validateIncomingBirthday(tx, obj.Card, vaultID, owner, err); err != nil {
			return err
		}
	}
	incoming := obj.Card.Value(vcard.FieldUID)
	// A PUT can already be visible at a server-assigned href while
	// its issuing process is still waiting for the response.
	if echo, err := retiringDavEcho(tx, sub, obj); err != nil || echo {
		return err
	}
	state, owner, err := paths.claimDavObject(tx, sub, obj)
	if err != nil {
		return err
	}
	if state.ContactID != "" {
		uid := davMappingUID(state, &owner)
		if state.PendingCreate && incoming == "" {
			return errDavObjectChanged
		}
		if uid == "" && incoming != "" {
			// Legacy imports may predate UID storage. Learn the first known
			// UID even on an unchanged revision, without marking a local edit.
			if err := tx.Model(&owner).UpdateColumn("distant_uuid", incoming).Error; err != nil {
				return err
			}
		}
		echo := uid == incoming && matchesDavCard(state.CardDigest, obj.Card)
		// A rename invalidates both ETags. Replaying the rejected card
		// still cannot undo a local edit after the checkpoint advanced.
		if !echo && state.RejectedDigest != "" && state.RejectedDigest == davCardDigest(obj.Card) {
			outcome.contactID, outcome.action = state.ContactID, "skipped"
			return nil
		}
		if obj.ETag != "" && (state.DistantEtag == obj.ETag || state.RejectedEtag == obj.ETag) && !echo {
			outcome.contactID, outcome.action = state.ContactID, "skipped"
			if state.ID == 0 {
				return acceptDavRevision(tx, outcome.contactID, subID, obj.Path, obj.ETag, "", davUIDIsText(obj.Card))
			}
			// Older pull conflicts stored only the tag. Learn the content
			// while the original href and its strong tag still match.
			if state.RejectedDigest == "" && state.RejectedEtag == obj.ETag && strongDavRevision(obj.ETag) {
				return matchingDavState(tx, state).UpdateColumn("rejected_digest", davCardDigest(obj.Card)).Error
			}
			// Backfill a legacy type only from its accepted revision. A
			// rejected edit or an in-flight PUT is not evidence of the type.
			if state.UIDIsText == nil && incoming != "" && (uid == "" || uid == incoming) &&
				state.DistantEtag == obj.ETag && strongDavRevision(obj.ETag) && state.RejectedEtag != obj.ETag &&
				state.CardDigest == "" && state.PushLeaseUntil == nil && !state.PendingCreate {
				return matchingDavState(tx, state).Where("uid_is_text IS NULL").UpdateColumn("uid_is_text", davUIDIsText(obj.Card)).Error
			}
			return nil
		}
		// A matching UID alone does not acknowledge a PUT. Independent
		// edits (including BDAY removal) need the normal reconciliation.
		if echo {
			outcome.contactID, outcome.action = state.ContactID, "skipped"
			if !strongDavRevision(obj.ETag) {
				return nil
			}
			updates := map[string]any{"pending_create": false, "distant_etag": obj.ETag, "card_digest": ""}
			// The strong receipt settles the staged PUT, not a later
			// edit. Keep the deadline as a withdrawal fence until the
			// original request returns or expires. With no digest or
			// request it cannot cause another PUT on takeover.
			if state.PushRequested || state.PushLeaseUntil != nil {
				changed, err := davExportChanged(tx, state, vaultID, state.CardDigest)
				if err != nil {
					return err
				}
				updates["push_requested"] = changed
				if !changed {
					updates["updated_at"] = tx.NowFunc()
					if err := confirmDavProperties(tx, state.ContactID, updates); err != nil {
						return err
					}
				}
			}
			// A readback of an accepted peer PUT confirms only that
			// version, not a local anniversary edited after receipt.
			return matchingDavState(tx, state).UpdateColumns(updates).Error
		}
		// A failed recovery GET can be followed by a successful pull.
		// Do not replay that uncertain PUT against an independent ETag.
		// An active publisher owns any edit queued during its lease.
		if state.PushRequested && state.PushLeaseUntil == nil && state.CardDigest != "" &&
			uid == incoming && strongDavRevision(obj.ETag) && davCardDigest(obj.Card) != "" {
			if err := matchingDavState(tx, state).UpdateColumn("push_requested", false).Error; err != nil {
				return err
			}
		}
	}
	// A pull can precede the first push. Allocating a second ID here
	// makes the following edit look like a new person to the sender.
	// Only reserve a free ID. Never link an existing row, including
	// tombstones and contacts owned by a different vault, by UID alone.
	var createID string
	if owner.ID == "" && paths.peer.stableID && ValidDavPeerID(incoming) &&
		sameDavObjectURI(sub, obj.Path, davCreatePath(sub, incoming)) {
		var count int64
		if err := tx.Unscoped().Model(&models.Contact{}).Where("vault_id = ? AND (id = ? OR dav_uid = ?)", vaultID, incoming, incoming).Count(&count).Error; err != nil {
			return err
		}
		if count == 0 {
			createID = incoming
		}
	}
	// A peer may hide either property independently of the other.
	var anniversary string
	fields := obj.Card
	if paths.peer.stableID {
		fields = ContactFieldsWithoutDisplayFallback(obj.Card)
		anniversary, err = peerAnniversaryValue(obj.Card)
		if err != nil {
			return err
		}
	}
	reconcileAnniversary := anniversary != ""
	var conflict bool
	if paths.peer.stableID && owner.ID != "" {
		if err := tx.Preload("ContactImportantDateType").Where("contact_id = ?", owner.ID).Find(&owner.ImportantDates).Error; err != nil {
			return err
		}
		// Do not accept a replacement ETag for an ambiguous omission. A
		// later unrelated edit would otherwise republish the retained date.
		reconcileAnniversary = reconcileAnniversary || paths.peer.anniversary && state.AnniversaryID != nil && *state.AnniversaryID != 0
		if !paths.peer.birthday && len(obj.Card[vcard.FieldBirthday]) == 0 && contactBirthdayVCardValue(owner.ImportantDates) != "" ||
			!reconcileAnniversary && contactAnniversaryImportantDate(owner.ImportantDates) != nil {
			outcome.contactID, outcome.action = owner.ID, "skipped"
			return nil
		}
		// A hidden field (including an omission from an older peer) is not
		// evidence of a deletion. Keep the accepted revision until we can
		// distinguish a real deletion from an incomplete view.
		var local vcard.Card
		for _, key := range DavReplaceableProperties {
			if len(obj.Card[key]) > 0 || slices.Contains(paths.peer.visible, key) {
				continue
			}
			if local == nil {
				var contact models.Contact
				if err := preloadContactVCardRelations(tx).First(&contact, "id = ? AND vault_id = ?", owner.ID, vaultID).Error; err != nil {
					return err
				}
				local = BuildContactVCard(&contact)
			}
			if len(local[key]) > 0 {
				outcome.contactID, outcome.action = owner.ID, "skipped"
				return nil
			}
		}
		if reconcileAnniversary {
			conflict, err = peerAnniversaryConflict(tx, &owner, state, anniversary)
			if err != nil {
				return err
			}
		}
	}
	if !conflict && state.RejectedBirthdayDigest != "" && state.RejectedBirthdayDigest == davBirthdayDigest(obj.Card) {
		birthday, err := rejectedDavBirthday(tx, state, obj.Card)
		if err != nil {
			return err
		}
		conflict = birthday != ""
	}
	if !conflict && state.UnpublishedProperties&(davTelephone|davEmail|davAddress) != 0 && owner.ID != "" {
		conflict, err = davPropertyConflict(tx, owner, state.UnpublishedProperties, obj.Card)
		if err != nil {
			return err
		}
	}
	if conflict {
		outcome.contactID, outcome.action = owner.ID, "conflict_local_wins"
	} else {
		outcome.contactID, outcome.action, err = s.vcardService.applyVCard(
			tx, fields, vaultID, sub.CreatedByUserID, accountID, owner, createID, obj.Path, obj.ETag, davConflictBaseline(state, sub.LastSynchronizedAt),
		)
		if err != nil {
			return err
		}
		if reconcileAnniversary && outcome.action != "conflict_local_wins" {
			owner.ID, owner.VaultID = outcome.contactID, vaultID
			if err := reconcileAnniversaryDate(tx, &owner, anniversary); err != nil {
				return err
			}
		}
	}
	digest := ""
	// A strong ETag identifies an accepted revision at this href.
	// Rejections also need a digest to survive a change of href.
	if outcome.action == "conflict_local_wins" || !strongDavRevision(obj.ETag) {
		digest = davCardDigest(obj.Card)
	}
	if outcome.action == "conflict_local_wins" {
		// The subscription checkpoint advances after a successful pull. Remember
		// the rejected version separately, or the next pull can restore deleted
		// fields. Preserve the last accepted URI and ETag across this conflict.
		birthday, err := rejectedDavBirthday(tx, state, obj.Card)
		if err != nil {
			return err
		}
		mapping := models.ContactSubscriptionState{
			RejectedLocalAt: owner.LastUpdatedAt, RejectedBirthdayDigest: birthday,
			ContactID: outcome.contactID, AddressBookSubscriptionID: subID, DistantURI: obj.Path,
			DistantEtag: state.DistantEtag, RejectedEtag: obj.ETag, RejectedDigest: digest,
		}
		return tx.Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "contact_id"}, {Name: "address_book_subscription_id"}},
			DoUpdates: clause.AssignmentColumns([]string{"rejected_etag", "rejected_digest", "rejected_local_at", "rejected_birthday_digest", "pending_create"}),
		}).Create(&mapping).Error
	}

	// A definite refusal (e.g. HTTP 429) leaves a request but no
	// digest. Only an accepted independent revision supersedes that
	// request. The book and contact locks order later edits after this
	// transaction. A live publisher still owns its queued changes.
	if state.ContactID == outcome.contactID && state.PushRequested && state.PushLeaseUntil == nil && state.CardDigest == "" {
		if err := matchingDavState(tx, state).UpdateColumn("push_requested", false).Error; err != nil {
			return err
		}
	}
	uidType := davUIDIsText(obj.Card)
	// applyVCard keeps the known UID when an update omits it. Keep the
	// same book's accepted type too. A reused href has a different owner.
	if incoming == "" && state.ContactID == outcome.contactID {
		uidType = state.UIDIsText
	}
	return acceptDavRevision(tx, outcome.contactID, subID, obj.Path, obj.ETag, digest, uidType)
}

func (s *DavSyncService) upsertFromObject(
	obj carddav.AddressObject,
	sub *models.AddressBookSubscription,
	accountID string,
	result *dto.TriggerSyncResponse,
	collection ...*davCollectionPaths,
) {
	if obj.Card == nil || obj.Path == "" {
		result.Errors++
		return
	}
	var paths davCollectionPaths
	if len(collection) > 0 {
		paths = *collection[0]
	}
	var outcome davPullOutcome
	err := s.applyPullChange(sub, func(tx *gorm.DB) error {
		return s.applyDavObject(tx, obj, sub, accountID, paths, &outcome)
	})
	if errors.Is(err, errAwaitDavCollection) {
		paths := collection[0]
		item := davCollectionRevision{AddressObject: obj, peer: paths.peer, offset: paths.offset, uid: strings.Clone(obj.Card.Value(vcard.FieldUID))}
		if paths.snapshot != nil {
			item.Card = nil
		}
		paths.deferred = append(paths.deferred, item)
		return
	}
	if errors.Is(err, errPullSuperseded) {
		outcome.contactID, err = s.rejectPublishedConflict(sub, obj)
		if err == nil && outcome.contactID == "" {
			result.Skipped++
			return
		}
		outcome.action = "conflict_local_wins"
	}
	if err != nil {
		errMsg := fmt.Sprintf("upsert failed: %v", err)
		s.logSyncAction(sub.ID, nil, obj.Path, obj.ETag, "error", errMsg)
		result.Errors++
		return
	}

	s.recordDavOutcome(sub.ID, obj, outcome, result)
}

func (s *DavSyncService) recordDavOutcome(subID string, obj carddav.AddressObject, outcome davPullOutcome, result *dto.TriggerSyncResponse) {
	action, contactID := outcome.action, outcome.contactID
	// Both ordinary pulls and coordinated path swaps reach this point
	// only after the contact and subscription mapping have committed.
	if action == "created" || action == "updated" {
		s.vcardService.searchService.RefreshContacts(contactID)
	}
	switch action {
	case "created":
		result.Created++
		s.logSyncAction(subID, &contactID, obj.Path, obj.ETag, "created", "")
	case "updated":
		result.Updated++
		s.logSyncAction(subID, &contactID, obj.Path, obj.ETag, "updated", "")
	case "conflict_local_wins":
		result.Skipped++
		s.logSyncAction(subID, &contactID, obj.Path, obj.ETag, "conflict_local_wins", "local contact modified after last sync, keeping local version")
	default:
		result.Skipped++
		s.logSyncAction(subID, nil, obj.Path, obj.ETag, "skipped", "")
	}
}

func upsertContactSubscriptionState(db *gorm.DB, contactID, subID, distantURI, distantEtag string) error {
	return acceptDavRevision(db, contactID, subID, distantURI, distantEtag, "", nil)
}

// An accepted pull supersedes pending publications and prior conflicts.
func acceptDavRevision(db *gorm.DB, contactID, subID, distantURI, distantEtag, digest string, uidIsText *bool) error {
	anniversary, err := currentDavAnniversaryID(db, contactID)
	if err != nil {
		return err
	}
	state := models.ContactSubscriptionState{
		AnniversaryID:             anniversary,
		UIDIsText:                 uidIsText,
		CardDigest:                digest,
		ContactID:                 contactID,
		AddressBookSubscriptionID: subID,
		DistantURI:                distantURI,
		DistantEtag:               distantEtag,
	}
	return db.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "contact_id"}, {Name: "address_book_subscription_id"}},
		DoUpdates: clause.AssignmentColumns([]string{"distant_uri", "dav_filename_key", "distant_etag", "uid_is_text", "awaiting_uid", "anniversary_id", "rejected_etag", "rejected_digest", "rejected_local_at", "rejected_birthday_digest", "pending_create", "card_digest", "unpublished_properties", "updated_at"}),
	}).Create(&state).Error
}

func (s *DavSyncService) processDeletedPaths(deletedPaths []string, sub *models.AddressBookSubscription, result *dto.TriggerSyncResponse) {
	for _, path := range deletedPaths {
		var work contactDeletionWork
		var contactID string
		err := s.applyPullChange(sub, func(tx *gorm.DB) error {
			state, err := resolveDavObject(tx, sub, path)
			if err != nil || state.ContactID == "" {
				return err
			}
			// The delta cannot prove whose card disappeared at an
			// unconfirmed create path. Once automatic retries have stopped,
			// keep its digest for manual readback, but consume this tombstone.
			// Otherwise the same delta blocks unrelated deletions forever.
			if sub.SyncWay&SyncWayPush != 0 && exhaustedDavCreate(state) {
				return nil
			}
			// A previous occupant can disappear while our first PUT is
			// still in flight. Keep the reservation and replay the delta
			// after the outcome is known, including any real deletion.
			// Pull-only subscriptions have no publisher to resume after
			// a direction change. They must still unlink and advance.
			if sub.SyncWay&SyncWayPush != 0 && (state.PushLeaseUntil != nil || state.PendingCreate && state.PushRequested) {
				return invalidateDavPull(tx, sub)
			}
			contactID = state.ContactID
			if state.PendingCreate {
				contactID = ""
				return unlinkDavObject(tx, sub, state)
			}
			if sub.SyncWay == SyncWayPull {
				if err := unlinkDavObject(tx, sub, state); err != nil {
					return err
				}
				// This entry informs future pushes. It must not arrive after
				// a concurrent change of address book has closed this one.
				return tx.Create(&models.DavSyncLog{
					AddressBookSubscriptionID: sub.ID, ContactID: &contactID,
					DistantURI: path, Action: "unlinked",
				}).Error
			}
			// The local deletion transaction also retires pending deliveries and
			// mappings. Do not echo a remote delete to the other subscriptions.
			owners, err := LockContactDeletionOwners(tx, []string{contactID}, sub.VaultID)
			if err != nil {
				return err
			}
			work, err = NewContactService(tx).deleteContactInTransaction(tx, &owners[0])
			return err
		})
		switch {
		case errors.Is(err, errPullSuperseded):
			result.Skipped++
		case err != nil:
			s.logSyncAction(sub.ID, strPtrOrNil(contactID), path, "", "error", err.Error())
			result.Errors++
		case contactID == "":
			continue
		case sub.SyncWay == SyncWayPull:
			result.Skipped++
		default:
			work.removeFromSearch(s.vcardService.searchService)
			s.logSyncAction(sub.ID, &contactID, path, "", "deleted", "")
			result.Deleted++
		}
	}
}

func (s *DavSyncService) logSyncAction(subID string, contactID *string, distantURI, distantEtag, action, errMsg string) {
	logEntry := models.DavSyncLog{
		AddressBookSubscriptionID: subID,
		ContactID:                 contactID,
		DistantURI:                distantURI,
		DistantEtag:               distantEtag,
		Action:                    action,
	}
	if errMsg != "" {
		logEntry.ErrorMessage = &errMsg
	}
	if err := s.db.Create(&logEntry).Error; err != nil {
		log.Printf("[dav-sync] failed to create sync log: %v", err)
	}
}

func (s *DavSyncService) SyncAllDue(ctx context.Context) error {
	subs, err := s.clientService.ListDue()
	if err != nil {
		return fmt.Errorf("failed to list due subscriptions: %w", err)
	}

	for _, sub := range subs {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if _, err := s.syncSubscription(ctx, sub.ID, sub.VaultID, true); err != nil {
			log.Printf("[dav-sync] sync failed for subscription %s: %v", sub.ID, err)
		}
	}
	return ctx.Err()
}

func (s *DavSyncService) GetSyncLogs(subID, vaultID string, page, perPage int) ([]dto.DavSyncLogResponse, response.Meta, error) {
	var sub models.AddressBookSubscription
	if err := s.db.Where("id = ? AND vault_id = ?", subID, vaultID).First(&sub).Error; err != nil {
		return nil, response.Meta{}, ErrSubscriptionNotFound
	}

	query := s.db.Where("address_book_subscription_id = ?", subID)

	var total int64
	if err := query.Model(&models.DavSyncLog{}).Count(&total).Error; err != nil {
		return nil, response.Meta{}, err
	}

	if page < 1 {
		page = 1
	}
	if perPage < 1 {
		perPage = 15
	}
	offset := (page - 1) * perPage

	var logs []models.DavSyncLog
	if err := query.Offset(offset).Limit(perPage).Order("created_at DESC").Find(&logs).Error; err != nil {
		return nil, response.Meta{}, err
	}

	result := make([]dto.DavSyncLogResponse, len(logs))
	for i, l := range logs {
		result[i] = dto.DavSyncLogResponse{
			ID:         l.ID,
			ContactID:  l.ContactID,
			DistantURI: l.DistantURI,
			Action:     l.Action,
			Error:      l.ErrorMessage,
			CreatedAt:  l.CreatedAt,
		}
	}

	meta := response.Meta{
		Page:       page,
		PerPage:    perPage,
		Total:      total,
		TotalPages: int(math.Ceil(float64(total) / float64(perPage))),
	}
	return result, meta, nil
}

// rejectLinkLocalDial 拒绝连接链路本地地址（169.254.0.0/16、fe80::/10）
// 以及几家云厂商不在链路本地网段里的元数据地址。
// 订阅地址由用户填写，而云厂商的实例元数据服务（含临时凭据）就在 169.254.169.254：
// 不拦的话任何注册用户都能让服务器替他去读，并从同步日志里看到返回内容。
// 这里在连接建立时检查解析后的 IP，域名解析到该网段同样会被拦下。
// 回环和局域网地址不拦：自建环境里通讯录服务器常常就在内网。
func rejectLinkLocalDial(_, address string, _ syscall.RawConn) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		host = address
	}
	if zone := strings.IndexByte(host, '%'); zone >= 0 {
		host = host[:zone]
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return nil
	}
	if ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() {
		return fmt.Errorf("refusing to connect to link-local address %s", host)
	}
	for _, metadataAddress := range instanceMetadataAddresses {
		if ip.Equal(metadataAddress) {
			return fmt.Errorf("refusing to connect to instance metadata address %s", host)
		}
	}
	return nil
}

// 不在链路本地网段里的实例元数据地址：AWS 的 IPv6 端点、阿里云、Oracle Cloud。
var instanceMetadataAddresses = []net.IP{
	net.ParseIP("fd00:ec2::254"),
	net.ParseIP("100.100.100.200"),
	net.ParseIP("192.0.0.192"),
}
