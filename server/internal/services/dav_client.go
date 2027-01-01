package services

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

var (
	ErrSubscriptionNotFound = errors.New("subscription not found")
	// ErrSubscriptionPasswordRequired 表示订阅改指向了另一台主机，必须重新提供远端密码。
	ErrSubscriptionPasswordRequired = errors.New("changing the server of a subscription requires its password")
	ErrEncryptionFailed             = errors.New("encryption failed")
	ErrDecryptionFailed             = errors.New("decryption failed")
)

type DavClientService struct {
	db            *gorm.DB
	encryptionKey []byte
}

func NewDavClientService(db *gorm.DB, jwtSecret string) *DavClientService {
	hash := sha256.Sum256([]byte(jwtSecret))
	return &DavClientService{
		db:            db,
		encryptionKey: hash[:],
	}
}

func (s *DavClientService) encryptPassword(plaintext string) (string, error) {
	block, err := aes.NewCipher(s.encryptionKey)
	if err != nil {
		return "", ErrEncryptionFailed
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", ErrEncryptionFailed
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return "", ErrEncryptionFailed
	}
	ciphertext := gcm.Seal(nonce, nonce, []byte(plaintext), nil)
	return hex.EncodeToString(ciphertext), nil
}

func (s *DavClientService) decryptPassword(ciphertextHex string) (string, error) {
	ciphertext, err := hex.DecodeString(ciphertextHex)
	if err != nil {
		return "", ErrDecryptionFailed
	}
	block, err := aes.NewCipher(s.encryptionKey)
	if err != nil {
		return "", ErrDecryptionFailed
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", ErrDecryptionFailed
	}
	nonceSize := gcm.NonceSize()
	if len(ciphertext) < nonceSize {
		return "", ErrDecryptionFailed
	}
	nonce, ciphertext := ciphertext[:nonceSize], ciphertext[nonceSize:]
	plaintext, err := gcm.Open(nil, nonce, ciphertext, nil)
	if err != nil {
		return "", ErrDecryptionFailed
	}
	return string(plaintext), nil
}

func (s *DavClientService) Create(vaultID, userID string, req dto.CreateDavSubscriptionRequest) (*dto.DavSubscriptionResponse, error) {
	encryptedPwd, err := s.encryptPassword(req.Password)
	if err != nil {
		return nil, err
	}

	syncWay := req.SyncWay
	if syncWay == 0 {
		syncWay = 2
	}
	frequency := req.Frequency
	if frequency == 0 {
		frequency = 180
	}

	sub := models.AddressBookSubscription{
		CreatedByUserID: userID,
		VaultID:         vaultID,
		URI:             req.URI,
		AddressBookPath: req.AddressBookPath,
		Username:        req.Username,
		Password:        encryptedPwd,
		CustomCAPEM:     req.CustomCAPEM,
		SkipTLSVerify:   req.SkipTLSVerify,
		SyncWay:         syncWay,
		Frequency:       frequency,
		Capabilities:    "{}",
	}
	if err := s.db.Create(&sub).Error; err != nil {
		return nil, err
	}

	resp := toDavSubscriptionResponse(&sub)
	return &resp, nil
}

func (s *DavClientService) List(vaultID string) ([]dto.DavSubscriptionResponse, error) {
	var subs []models.AddressBookSubscription
	if err := s.db.Where("vault_id = ?", vaultID).Order("created_at DESC").Find(&subs).Error; err != nil {
		return nil, err
	}
	result := make([]dto.DavSubscriptionResponse, len(subs))
	for i, sub := range subs {
		result[i] = toDavSubscriptionResponse(&sub)
	}
	return result, nil
}

func (s *DavClientService) Get(id, vaultID string) (*dto.DavSubscriptionResponse, error) {
	var sub models.AddressBookSubscription
	if err := s.db.Where("id = ? AND vault_id = ?", id, vaultID).First(&sub).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrSubscriptionNotFound
		}
		return nil, err
	}
	resp := toDavSubscriptionResponse(&sub)
	return &resp, nil
}

func (s *DavClientService) Update(id, vaultID string, req dto.UpdateDavSubscriptionRequest) (*dto.DavSubscriptionResponse, error) {
	var sub models.AddressBookSubscription
	err := CalendarWriteTransaction(s.db, func(tx *gorm.DB) error {
		if err := lockDavBook(tx, id, vaultID, &sub); err != nil {
			return err
		}
		original := sub
		if req.URI != "" {
			// 保存的远端密码会发给订阅指向的主机。改主机却不重新输入密码的话，任何有权编辑
			// 订阅的成员都能把它指向自己的服务器，骗走创建者保存的远端凭据。
			if req.Password == "" && davSubscriptionHost(req.URI) != davSubscriptionHost(sub.URI) {
				return ErrSubscriptionPasswordRequired
			}
			sub.URI = req.URI
		}
		if req.Username != "" {
			sub.Username = req.Username
		}
		if req.Password != "" {
			encryptedPwd, err := s.encryptPassword(req.Password)
			if err != nil {
				return err
			}
			sub.Password = encryptedPwd
		}
		if req.SyncWay != 0 {
			sub.SyncWay = req.SyncWay
		}
		if req.Frequency != 0 {
			sub.Frequency = req.Frequency
		}
		if req.Active != nil {
			sub.Active = *req.Active
		}
		if req.CustomCAPEM != nil {
			sub.CustomCAPEM = *req.CustomCAPEM
		}
		if req.SkipTLSVerify != nil {
			sub.SkipTLSVerify = *req.SkipTLSVerify
		}

		if req.AddressBookPath != "" {
			sub.AddressBookPath = req.AddressBookPath
		}
		if (!sameDavLocation(sub.URI, original.URI) || sub.Username != original.Username) && req.AddressBookPath == "" {
			sub.AddressBookPath = ""
		}
		if !sameDavBook(&original, &sub) {
			if err := unlinkDavBook(tx, &original); err != nil {
				return err
			}
			// Keep the audit history, but fence off the old book's unlink
			// hints. Even unrelated accounts can use the same relative href.
			// Both withdrawal and pull record unlinks under this book lock.
			var lastLog uint64
			if err := tx.Model(&models.DavSyncLog{}).Where("address_book_subscription_id = ?", sub.ID).
				Select("COALESCE(MAX(id), 0)").Scan(&lastLog).Error; err != nil {
				return err
			}
			sub.CurrentLogID = &lastLog
			sub.LastSynchronizedAt = nil
			sub.DistantSyncToken = nil
		}
		// A settings edit cancels pulls started with the old settings. The row
		// lock also preserves a completed checkpoint for non-identity changes.
		sub.LastBatch = nil
		return tx.Model(&sub).Select("URI", "Username", "Password", "SyncWay", "Frequency", "Active",
			"CustomCAPEM", "SkipTLSVerify", "AddressBookPath", "CurrentLogID", "LastBatch", "LastSynchronizedAt", "DistantSyncToken").Updates(&sub).Error
	})
	if err != nil {
		return nil, err
	}
	resp := toDavSubscriptionResponse(&sub)
	return &resp, nil
}

func lockDavBook(tx *gorm.DB, id, vaultID string, sub *models.AddressBookSubscription) error {
	err := tx.Clauses(clause.Locking{Strength: clause.LockingStrengthUpdate}).Where("id = ? AND vault_id = ?", id, vaultID).First(sub).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return ErrSubscriptionNotFound
	}
	return err
}

// Host case and collection trailing slashes do not select a different
// address book. Preserve the mapping and checkpoint on such settings edits.
// Compare escaped paths before trimming literal separators. RFC 3986
// permits folding hex case and decoding unreserved characters, but an
// escaped slash is data inside a segment, not a collection boundary.
func davEscapedPath(u *url.URL) string {
	path := u.EscapedPath()
	if !strings.Contains(path, "%") {
		return path
	}
	var out strings.Builder
	for i := 0; i < len(path); i++ {
		if path[i] != '%' {
			out.WriteByte(path[i])
			continue
		}
		escape := path[i : i+3] // EscapedPath guarantees valid escapes.
		decoded, _ := url.PathUnescape(escape)
		c := decoded[0]
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.ContainsRune("-._~", rune(c)) {
			out.WriteByte(c)
		} else {
			out.WriteString(strings.ToUpper(escape))
		}
		i += 2
	}
	return out.String()
}

func sameDavLocation(a, b string) bool {
	if a == b {
		return true
	}
	left, err := url.Parse(a)
	if err != nil {
		return false
	}
	right, err := url.Parse(b)
	if err != nil {
		return false
	}
	left.Host, right.Host = strings.ToLower(left.Host), strings.ToLower(right.Host)
	if strings.TrimSuffix(davEscapedPath(left), "/") != strings.TrimSuffix(davEscapedPath(right), "/") {
		return false
	}
	left.Path, left.RawPath, right.Path, right.RawPath = "", "", "", ""
	return left.String() == right.String()
}

func sameDavBook(a, b *models.AddressBookSubscription) bool {
	if a.Username != b.Username || !sameDavLocation(a.URI, b.URI) {
		return false
	}
	if (a.AddressBookPath == "") == (b.AddressBookPath == "") {
		return sameDavLocation(a.AddressBookPath, b.AddressBookPath)
	}
	// An omitted push directory uses the endpoint path, not necessarily
	// the site root. For pull, discovery can still choose a different book.
	if a.AddressBookPath != "" {
		a, b = b, a
	}
	if a.SyncWay != SyncWayPush {
		return false
	}
	target := b.AddressBookPath
	if strings.HasPrefix(target, "/") && !strings.HasPrefix(target, "//") {
		target = davSubscriptionHost(b.URI) + target
	}
	return sameDavLocation(a.URI, target)
}

func (s *DavClientService) Delete(id, vaultID string) error {
	return CalendarWriteTransaction(s.db, func(tx *gorm.DB) error {
		var sub models.AddressBookSubscription
		if err := lockDavBook(tx, id, vaultID, &sub); err != nil {
			return err
		}
		if err := unlinkDavBook(tx, &sub); err != nil {
			return err
		}
		return tx.Delete(&sub).Error
	})
}

func (s *DavClientService) GetDecryptedPassword(id, vaultID string) (sub *models.AddressBookSubscription, password string, err error) {
	sub = &models.AddressBookSubscription{}
	if err = s.db.Where("id = ? AND vault_id = ?", id, vaultID).First(sub).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, "", ErrSubscriptionNotFound
		}
		return nil, "", err
	}
	password, err = s.decryptPassword(sub.Password)
	if err != nil {
		return nil, "", err
	}
	return sub, password, nil
}

func (s *DavClientService) ListDue() ([]models.AddressBookSubscription, error) {
	var subs []models.AddressBookSubscription
	if err := s.db.Where("active = ?", true).Find(&subs).Error; err != nil {
		return nil, err
	}
	now := time.Now()
	due := make([]models.AddressBookSubscription, 0, len(subs))
	for _, sub := range subs {
		if sub.LastSynchronizedAt == nil {
			due = append(due, sub)
			continue
		}
		nextSync := sub.LastSynchronizedAt.Add(time.Duration(sub.Frequency) * time.Minute)
		if !now.Before(nextSync) {
			due = append(due, sub)
		}
	}
	return due, nil
}

// Claim the subscription and read the corresponding checkpoint together.
// A new pull replaces even an interrupted batch. No locks span remote I/O.
func (s *DavClientService) beginPull(id, vaultID string, scheduled bool) (*models.AddressBookSubscription, string, error) {
	var sub *models.AddressBookSubscription
	var password string
	err := CalendarWriteTransaction(s.db, func(tx *gorm.DB) error {
		// A push-only book has already handled preparation under the
		// publication lease. Do not retry it here after the budget expires.
		sub = &models.AddressBookSubscription{}
		// Recovery can spend several network round trips outside the lock.
		// Disabling the book during that time revokes only scheduled pulls.
		if err := lockDavBook(tx, id, vaultID, sub); err != nil || sub.SyncWay&SyncWayPull == 0 || scheduled && !sub.Active {
			return err
		}
		var err error
		password, err = s.decryptPassword(sub.Password)
		if err != nil {
			return err
		}
		sub.LastBatch = new(uuid.NewString())
		return tx.Model(sub).UpdateColumn("last_batch", sub.LastBatch).Error
	})
	return sub, password, err
}

// A REPORT can predate a committed PUT or DELETE. A missing href has
// no ETag to compare. Fence the entire batch under the same book lock,
// retaining the old token so unrelated changes can be fetched again.
// Keep the batch identity only for local-wins conflict accounting.
// Settings changes, withdrawals and new pulls revoke even that right.
const publishedDavBatch = "published:"

func supersedeDavPull(tx *gorm.DB, sub *models.AddressBookSubscription) error {
	return tx.Model(&models.AddressBookSubscription{}).
		Where("id = ? AND last_batch NOT LIKE ?", sub.ID, publishedDavBatch+"%").
		UpdateColumn("last_batch", gorm.Expr("? || last_batch", publishedDavBatch)).Error
}

func invalidateDavPull(tx *gorm.DB, sub *models.AddressBookSubscription) error {
	return tx.Model(&models.AddressBookSubscription{}).
		Where("id = ? AND last_batch IS NOT NULL", sub.ID).UpdateColumn("last_batch", nil).Error
}

func currentPull(db *gorm.DB, sub *models.AddressBookSubscription) *gorm.DB {
	return db.Model(&models.AddressBookSubscription{}).Where("id = ?", sub.ID).
		Where(map[string]any{"last_batch": sub.LastBatch})
}

func (s *DavClientService) UpdateSyncStatus(sub *models.AddressBookSubscription, syncToken *string, startedAt time.Time) error {
	// Query fallback has no token. Clear the expired one atomically with
	// the checkpoint, only if this batch still owns the subscription.
	saved := currentPull(s.db, sub).Updates(map[string]any{
		"last_synchronized_at": startedAt,
		"distant_sync_token":   syncToken,
		"last_batch":           nil,
	})
	if saved.Error != nil || saved.RowsAffected != 0 || sub.LastBatch == nil {
		return saved.Error
	}
	// Release only our superseded batch. Its checkpoint must be replayed.
	return s.db.Model(&models.AddressBookSubscription{}).
		Where("id = ? AND last_batch = ?", sub.ID, publishedDavBatch+*sub.LastBatch).
		UpdateColumn("last_batch", nil).Error
}

func toDavSubscriptionResponse(sub *models.AddressBookSubscription) dto.DavSubscriptionResponse {
	return dto.DavSubscriptionResponse{
		ID:                 sub.ID,
		VaultID:            sub.VaultID,
		URI:                sub.URI,
		Username:           sub.Username,
		CustomCAPEM:        sub.CustomCAPEM,
		SkipTLSVerify:      sub.SkipTLSVerify,
		AddressBookPath:    sub.AddressBookPath,
		Active:             sub.Active,
		SyncWay:            sub.SyncWay,
		Frequency:          sub.Frequency,
		LastSynchronizedAt: sub.LastSynchronizedAt,
		CreatedAt:          sub.CreatedAt,
		UpdatedAt:          sub.UpdatedAt,
	}
}

// davSubscriptionHost 返回订阅地址里决定“凭据发给谁”的部分：协议、主机和端口。
// 解析不了的地址原样返回，保证它只和自己相等。
func davSubscriptionHost(rawURI string) string {
	parsed, err := url.Parse(strings.TrimSpace(rawURI))
	if err != nil || parsed.Host == "" {
		return rawURI
	}
	return strings.ToLower(parsed.Scheme + "://" + parsed.Host)
}
