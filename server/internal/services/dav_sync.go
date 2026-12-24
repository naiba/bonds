package services

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"log"
	"math"
	"net"
	"net/http"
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
			base: &fallbackAuthTransport{
				username: username,
				password: password,
				base:     transport,
			},
		},
	}
	return carddav.NewClient(httpClient, uri)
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

func (s *DavSyncService) SyncSubscription(ctx context.Context, subID, vaultID string) (*dto.TriggerSyncResponse, error) {
	sub, password, err := s.clientService.beginPull(subID, vaultID)
	if err != nil {
		return nil, err
	}

	// 仅推送（push-only）的订阅不能从远端读取：这个函数做的是“拉取”，
	// 会把远端的联系人导入本地，并且把远端的删除当成本地删除来执行。
	// 用户选仅推送就是要 Bonds 作为唯一的数据来源。
	if sub.SyncWay&SyncWayPull == 0 {
		return &dto.TriggerSyncResponse{}, nil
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

	result := &dto.TriggerSyncResponse{}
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
	if syncErr != nil && query.SyncToken != "" {
		log.Printf("[dav-sync] incremental sync failed for sub %s, falling back to full sync: %v", sub.ID, syncErr)
		query.SyncToken = ""
		resp, syncErr = client.SyncCollection(ctx, addressBookPath, query)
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

func (s *DavSyncService) processCollectionUpdates(
	ctx context.Context,
	client CardDAVClient,
	syncResp *carddav.SyncResponse,
	sub *models.AddressBookSubscription,
	accountID string,
	result *dto.TriggerSyncResponse,
	full bool,
) {
	changes := davCollectionPaths{full: full, paths: make(map[string]bool)}
	if !full {
		for _, path := range syncResp.Deleted {
			changes.paths[path] = true
		}
	}
	paths := make([]string, len(syncResp.Updated))
	for i, obj := range syncResp.Updated {
		paths[i] = obj.Path
		if full {
			changes.paths[obj.Path] = true
		}
	}

	for i := 0; i < len(paths); i += 50 {
		end := i + 50
		if end > len(paths) {
			end = len(paths)
		}
		batch := paths[i:end]

		objects, err := client.MultiGetAddressBook(ctx, sub.AddressBookPath, &carddav.AddressBookMultiGet{
			Paths:       batch,
			DataRequest: carddav.AddressDataRequest{AllProp: true},
		})
		if err != nil {
			log.Printf("[dav-sync] MultiGet failed for batch: %v", err)
			for _, p := range batch {
				s.logSyncAction(sub.ID, nil, p, "", "error", fmt.Sprintf("MultiGet failed: %v", err))
				result.Errors++
			}
			continue
		}

		// A successful multistatus may omit an individual card. Advancing
		// the token or applying the deleted half of a rename would lose it.
		byPath := make(map[string]carddav.AddressObject, len(objects))
		for _, obj := range objects {
			for _, path := range davObjectURIs(sub, obj.Path) {
				byPath[path] = obj
			}
		}
		for _, path := range batch {
			obj, found := byPath[path]
			if !found || obj.Card == nil {
				s.logSyncAction(sub.ID, nil, path, "", "error", "MultiGet did not return the requested card")
				result.Errors++
				continue
			}
			s.upsertFromObject(obj, sub, accountID, result, changes)
		}
	}
}

func (s *DavSyncService) queryFullAddressBook(
	ctx context.Context,
	client CardDAVClient,
	sub *models.AddressBookSubscription,
	accountID string,
	result *dto.TriggerSyncResponse,
) {
	objects, err := client.QueryAddressBook(ctx, sub.AddressBookPath, &carddav.AddressBookQuery{
		DataRequest: carddav.AddressDataRequest{AllProp: true},
	})
	if err != nil {
		log.Printf("[dav-sync] QueryAddressBook failed: %v", err)
		s.logSyncAction(sub.ID, nil, sub.AddressBookPath, "", "error", fmt.Sprintf("QueryAddressBook failed: %v", err))
		result.Errors++
		return
	}

	changes := davCollectionPaths{full: true, paths: make(map[string]bool, len(objects))}
	for _, obj := range objects {
		changes.paths[obj.Path] = true
	}
	for _, obj := range objects {
		s.upsertFromObject(obj, sub, accountID, result, changes)
	}
}

var errPullSuperseded = errors.New("subscription pull superseded")

// Checking the token only at completion is too late: an older response
// could already have replaced a birthday or deleted the newer contact.
func (s *DavSyncService) applyPullChange(sub *models.AddressBookSubscription, change func(*gorm.DB) error) error {
	return CalendarWriteTransaction(s.db, func(tx *gorm.DB) error {
		var owner models.AddressBookSubscription
		err := currentPull(tx, sub).Select("id").Clauses(clause.Locking{Strength: clause.LockingStrengthUpdate}).Take(&owner).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return errPullSuperseded
		}
		if err != nil {
			return err
		}
		return change(tx)
	})
}

func (s *DavSyncService) upsertFromObject(
	obj carddav.AddressObject,
	sub *models.AddressBookSubscription,
	accountID string,
	result *dto.TriggerSyncResponse,
	collection ...davCollectionPaths,
) {
	if obj.Card == nil || obj.Path == "" {
		result.Errors++
		return
	}
	subID, vaultID := sub.ID, sub.VaultID
	var contactID string
	var action string

	err := s.applyPullChange(sub, func(tx *gorm.DB) error {
		state, err := resolveDavObject(tx, sub, obj.Path)
		if err != nil {
			return err
		}
		incoming := obj.Card.Value(vcard.FieldUID)
		renamed := false
		if state.ContactID == "" && len(collection) > 0 {
			state, err = collection[0].renamedObject(tx, sub, incoming)
			if err != nil {
				return err
			}
			renamed = state.ContactID != ""
		}
		var owner models.Contact
		if state.ContactID != "" {
			if err := tx.Clauses(clause.Locking{Strength: clause.LockingStrengthUpdate}).
				Where("id = ? AND vault_id = ?", state.ContactID, vaultID).Take(&owner).Error; err != nil {
				return err
			}
			// An href can be reused for a different person, even with the same ETag.
			// Local cards published by Bonds use the contact ID as their UID.
			uid := ptrToStr(owner.DistantUUID)
			if uid == "" && owner.DistantURI == nil {
				uid = owner.ID
			}
			if renamed {
				if incoming != uid {
					return errDavObjectChanged
				}
				if err := moveDavMapping(tx, sub, &state, obj.Path); err != nil {
					return err
				}
			}
			if state.PendingCreate {
				// A first PUT can be visible before its response is saved.
				// Confirm its echo without reimporting the exported birthday.
				if incoming == "" {
					return errDavObjectChanged
				}
				if uid == incoming {
					contactID, action = state.ContactID, "skipped"
					return matchingDavState(tx, state).Updates(map[string]any{"pending_create": false, "distant_etag": obj.ETag}).Error
				}
			}
			if uid == "" && incoming != "" {
				// Legacy imports may predate UID storage. Learn the first known
				// UID even on an unchanged revision, without marking a local edit.
				if err := tx.Model(&owner).UpdateColumn("distant_uuid", incoming).Error; err != nil {
					return err
				}
			}
			if uid != "" && incoming != "" && incoming != uid {
				if err := unlinkDavObject(tx, sub, state); err != nil {
					return err
				}
				owner = models.Contact{}
			} else if obj.ETag != "" && (state.DistantEtag == obj.ETag || state.RejectedEtag == obj.ETag) {
				contactID, action = state.ContactID, "skipped"
				if state.ID == 0 {
					return upsertContactSubscriptionState(tx, contactID, subID, obj.Path, obj.ETag)
				}
				return nil
			}
		}
		var upsertErr error
		contactID, action, upsertErr = s.vcardService.applyVCard(
			tx, obj.Card, vaultID, sub.CreatedByUserID, accountID, owner, obj.Path, obj.ETag, sub.LastSynchronizedAt,
		)
		if upsertErr != nil {
			return upsertErr
		}
		if action == "conflict_local_wins" {
			// The subscription checkpoint advances after a successful pull. Remember
			// the rejected version separately, or the next pull can restore deleted
			// fields. Only this column may change: a concurrent push owns its URI/ETag.
			mapping := models.ContactSubscriptionState{ContactID: contactID, AddressBookSubscriptionID: subID, DistantURI: obj.Path, DistantEtag: state.DistantEtag, RejectedEtag: obj.ETag}
			return tx.Clauses(clause.OnConflict{
				Columns:   []clause.Column{{Name: "contact_id"}, {Name: "address_book_subscription_id"}},
				DoUpdates: clause.AssignmentColumns([]string{"rejected_etag"}),
			}).Create(&mapping).Error
		}

		if err := upsertContactSubscriptionState(tx, contactID, subID, obj.Path, obj.ETag); err != nil {
			return err
		}
		// A newly accepted remote version ends the previous conflict lifecycle.
		return tx.Model(&models.ContactSubscriptionState{}).
			Where("contact_id = ? AND address_book_subscription_id = ?", contactID, subID).
			UpdateColumn("rejected_etag", "").Error
	})
	if errors.Is(err, errPullSuperseded) {
		result.Skipped++
		return
	}
	if err != nil {
		errMsg := fmt.Sprintf("upsert failed: %v", err)
		s.logSyncAction(subID, nil, obj.Path, obj.ETag, "error", errMsg)
		result.Errors++
		return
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
	state := models.ContactSubscriptionState{
		ContactID:                 contactID,
		AddressBookSubscriptionID: subID,
		DistantURI:                distantURI,
		DistantEtag:               distantEtag,
	}
	return db.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "contact_id"}, {Name: "address_book_subscription_id"}},
		DoUpdates: clause.AssignmentColumns([]string{"distant_uri", "distant_etag", "updated_at"}),
	}).Create(&state).Error
}

func (s *DavSyncService) processDeletedPaths(deletedPaths []string, sub *models.AddressBookSubscription, result *dto.TriggerSyncResponse) {
	for _, path := range deletedPaths {
		var contactID string
		err := s.applyPullChange(sub, func(tx *gorm.DB) error {
			state, err := resolveDavObject(tx, sub, path)
			if err != nil || state.ContactID == "" {
				return err
			}
			contactID = state.ContactID
			if state.PendingCreate {
				contactID = ""
				return unlinkDavObject(tx, sub, state)
			}
			if sub.SyncWay == SyncWayPull {
				return unlinkDavObject(tx, sub, state)
			}
			// The local deletion transaction also retires pending deliveries and
			// mappings. Do not echo a remote delete to the other subscriptions.
			owners, err := LockContactDeletionOwners(tx, []string{contactID}, sub.VaultID)
			if err != nil {
				return err
			}
			_, err = NewContactService(tx).deleteContactInTransaction(tx, &owners[0])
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
			s.logSyncAction(sub.ID, &contactID, path, "", "unlinked", "")
			result.Skipped++
		default:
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
		if _, err := s.SyncSubscription(ctx, sub.ID, sub.VaultID); err != nil {
			log.Printf("[dav-sync] sync failed for subscription %s: %v", sub.ID, err)
		}
	}
	return nil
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
