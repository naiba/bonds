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
	startedAt := time.Now()
	sub, password, err := s.clientService.GetDecryptedPassword(subID, vaultID)
	if err != nil {
		return nil, err
	}

	// 仅推送（push-only）的订阅不能从远端读取：这个函数做的是“拉取”，
	// 会把远端的联系人导入本地，并且把远端的删除当成本地删除来执行。
	// 用户选仅推送就是要 Bonds 作为唯一的数据来源。
	if sub.SyncWay&SyncWayPull == 0 {
		return &dto.TriggerSyncResponse{}, nil
	}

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
	userID := sub.CreatedByUserID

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
		s.db.Model(&models.AddressBookSubscription{}).Where("id = ?", sub.ID).Update("address_book_path", addressBookPath)
		sub.AddressBookPath = addressBookPath
	}
	hasToken := sub.DistantSyncToken != nil && *sub.DistantSyncToken != ""
	if hasToken {
		syncResp, syncErr := client.SyncCollection(ctx, addressBookPath, &carddav.SyncQuery{
			DataRequest: carddav.AddressDataRequest{AllProp: true},
			SyncToken:   *sub.DistantSyncToken,
		})
		if syncErr == nil {
			s.processIncrementalSync(ctx, client, syncResp, sub, addressBookPath, vaultID, userID, accountID, result)
			// Failed replacements must remain pending; advancing the checkpoint
			// would acknowledge remote data that the local transaction rejected.
			if result.Errors == 0 {
				if err := s.clientService.UpdateSyncStatus(sub.ID, &syncResp.SyncToken); err != nil {
					log.Printf("[dav-sync] failed to update sync status: %v", err)
				}
			}
			return result, nil
		}
		log.Printf("[dav-sync] incremental sync failed for sub %s, falling back to full sync: %v", sub.ID, syncErr)
	}

	s.performFullSync(ctx, client, sub, addressBookPath, vaultID, userID, accountID, result)

	return result, nil
}

func (s *DavSyncService) processIncrementalSync(
	ctx context.Context,
	client CardDAVClient,
	syncResp *carddav.SyncResponse,
	sub *models.AddressBookSubscription,
	addressBookPath string,
	vaultID, userID, accountID string,
	result *dto.TriggerSyncResponse,
) {
	if len(syncResp.Updated) > 0 {
		paths := make([]string, len(syncResp.Updated))
		for i, obj := range syncResp.Updated {
			paths[i] = obj.Path
		}

		for i := 0; i < len(paths); i += 50 {
			end := i + 50
			if end > len(paths) {
				end = len(paths)
			}
			batch := paths[i:end]

			objects, err := client.MultiGetAddressBook(ctx, addressBookPath, &carddav.AddressBookMultiGet{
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

			for _, obj := range objects {
				if obj.Card == nil {
					continue
				}
				s.upsertFromObject(obj, sub.ID, vaultID, userID, accountID, sub.LastSynchronizedAt, result)
			}
		}
	}

	if len(syncResp.Deleted) > 0 {
		s.processDeletedPaths(syncResp.Deleted, sub.ID, sub.SyncWay, vaultID, result)
	}
}

func (s *DavSyncService) performFullSync(
	ctx context.Context,
	client CardDAVClient,
	sub *models.AddressBookSubscription,
	addressBookPath string,
	vaultID, userID, accountID string,
	result *dto.TriggerSyncResponse,
) {
	syncResp, syncErr := client.SyncCollection(ctx, addressBookPath, &carddav.SyncQuery{
		DataRequest: carddav.AddressDataRequest{AllProp: true},
		SyncToken:   "",
	})

	if syncErr == nil && len(syncResp.Updated) > 0 {
		paths := make([]string, len(syncResp.Updated))
		etagMap := make(map[string]string)
		for i, obj := range syncResp.Updated {
			paths[i] = obj.Path
			etagMap[obj.Path] = obj.ETag
		}

		for i := 0; i < len(paths); i += 50 {
			end := i + 50
			if end > len(paths) {
				end = len(paths)
			}
			batch := paths[i:end]

			objects, err := client.MultiGetAddressBook(ctx, addressBookPath, &carddav.AddressBookMultiGet{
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

			for _, obj := range objects {
				if obj.Card == nil {
					continue
				}
				s.upsertFromObject(obj, sub.ID, vaultID, userID, accountID, sub.LastSynchronizedAt, result)
			}
		}

		if result.Errors == 0 {
			if err := s.clientService.UpdateSyncStatus(sub.ID, &syncResp.SyncToken); err != nil {
				log.Printf("[dav-sync] failed to update sync status: %v", err)
			}
		}
		return
	}

	if syncErr != nil {
		log.Printf("[dav-sync] SyncCollection failed, falling back to QueryAddressBook: %v", syncErr)
	}

	objects, err := client.QueryAddressBook(ctx, addressBookPath, &carddav.AddressBookQuery{
		DataRequest: carddav.AddressDataRequest{AllProp: true},
	})
	if err != nil {
		log.Printf("[dav-sync] QueryAddressBook failed: %v", err)
		s.logSyncAction(sub.ID, nil, addressBookPath, "", "error", fmt.Sprintf("QueryAddressBook failed: %v", err))
		result.Errors++
		return
	}

	for _, obj := range objects {
		if obj.Card == nil {
			continue
		}
		s.upsertFromObject(obj, sub.ID, vaultID, userID, accountID, sub.LastSynchronizedAt, result)
	}

	if result.Errors == 0 {
		if err := s.clientService.UpdateSyncStatus(sub.ID, nil); err != nil {
			log.Printf("[dav-sync] failed to update sync status: %v", err)
		}
	}
}

func (s *DavSyncService) upsertFromObject(
	obj carddav.AddressObject,
	subID, vaultID, userID, accountID string,
	lastSyncAt *time.Time,
	result *dto.TriggerSyncResponse,
) {
	var contactID string
	var action string

	err := CalendarWriteTransaction(s.db, func(tx *gorm.DB) error {
		var state models.ContactSubscriptionState
		stateErr := tx.Where("address_book_subscription_id = ? AND distant_uri = ?", subID, obj.Path).First(&state).Error
		if stateErr != nil && !errors.Is(stateErr, gorm.ErrRecordNotFound) {
			return stateErr
		}
		if stateErr == nil && obj.ETag != "" && (state.DistantEtag == obj.ETag || state.RejectedEtag == obj.ETag) {
			var mappedContact models.Contact
			findErr := tx.Select("id").Where("id = ? AND vault_id = ?", state.ContactID, vaultID).First(&mappedContact).Error
			if findErr == nil {
				contactID = state.ContactID
				action = "skipped"
				return nil
			}
			if !errors.Is(findErr, gorm.ErrRecordNotFound) {
				return findErr
			}
			if err := tx.Delete(&state).Error; err != nil {
				return err
			}
			state = models.ContactSubscriptionState{}
			stateErr = gorm.ErrRecordNotFound
		}

		existingContactID := ""
		if stateErr == nil {
			existingContactID = state.ContactID
		}

		var upsertErr error
		contactID, action, upsertErr = s.vcardService.UpsertContactFromVCard(
			tx, obj.Card, vaultID, userID, accountID, existingContactID, obj.Path, obj.ETag, lastSyncAt,
		)
		if upsertErr != nil {
			return upsertErr
		}
		if stateErr == nil && state.ContactID != contactID {
			if err := tx.Delete(&state).Error; err != nil {
				return err
			}
			state = models.ContactSubscriptionState{}
			stateErr = gorm.ErrRecordNotFound
		}

		if action == "conflict_local_wins" {
			// The subscription checkpoint advances after a successful pull. Remember
			// the rejected version separately, or the next pull can restore deleted
			// fields. Only this column may change: a concurrent push owns its URI/ETag.
			var contact models.Contact
			if err := tx.Select("distant_etag").First(&contact, "id = ?", contactID).Error; err != nil {
				return err
			}
			mapping := models.ContactSubscriptionState{ContactID: contactID, AddressBookSubscriptionID: subID, DistantURI: obj.Path, DistantEtag: ptrToStr(contact.DistantEtag), RejectedEtag: obj.ETag}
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

func (s *DavSyncService) processDeletedPaths(
	deletedPaths []string,
	subID string,
	syncWay uint8,
	vaultID string,
	result *dto.TriggerSyncResponse,
) {
	if len(deletedPaths) == 0 {
		return
	}

	var contacts []models.Contact
	s.db.Where("vault_id = ? AND distant_uri IN ?", vaultID, deletedPaths).Find(&contacts)

	for _, contact := range contacts {
		contactID := contact.ID

		// Pull-only 模式下远端删除不应删除本地联系人，只解除同步关联。
		// 用户选择 pull-only 意味着 Bonds 是数据主副本，远端删除不应传播为本地删除。
		if syncWay == SyncWayPull {
			if err := s.db.Model(&contact).Updates(map[string]interface{}{
				"distant_uri":  nil,
				"distant_etag": nil,
				"distant_uuid": nil,
			}).Error; err != nil {
				errMsg := fmt.Sprintf("unlink failed: %v", err)
				s.logSyncAction(subID, &contactID, ptrToStr(contact.DistantURI), "", "error", errMsg)
				result.Errors++
				continue
			}
			s.logSyncAction(subID, &contactID, ptrToStr(contact.DistantURI), "", "unlinked", "")
			result.Skipped++
			continue
		}

		// Remote deletion also invokes the introducer cleanup hook. Keep the
		// same ordered parent locks as local deletion without adding REST-only
		// cleanup or changing pull-only unlink semantics.
		if err := s.db.Transaction(func(tx *gorm.DB) error {
			owners, err := LockContactDeletionOwners(tx, []string{contactID}, vaultID)
			if err != nil {
				return err
			}
			return tx.Delete(&owners[0]).Error
		}); err != nil {
			errMsg := fmt.Sprintf("delete failed: %v", err)
			s.logSyncAction(subID, &contactID, ptrToStr(contact.DistantURI), "", "error", errMsg)
			result.Errors++
			continue
		}
		s.logSyncAction(subID, &contactID, ptrToStr(contact.DistantURI), "", "deleted", "")
		result.Deleted++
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
