package services

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/emersion/go-vcard"
	"github.com/google/uuid"
	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const MonicaExportVersion = "1.0-preview.1"

var (
	ErrMonicaInvalidJSON    = errors.New("invalid Monica export JSON")
	ErrMonicaInvalidVersion = errors.New("unsupported Monica export version")
)

// ParseMonicaExport 解析 Monica 4.x JSON 导出数据
func ParseMonicaExport(data []byte) (*MonicaExport, error) {
	var export MonicaExport
	if err := json.Unmarshal(data, &export); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrMonicaInvalidJSON, err)
	}
	if export.Version != MonicaExportVersion {
		return nil, fmt.Errorf("%w: %s (expected %s)", ErrMonicaInvalidVersion, export.Version, MonicaExportVersion)
	}
	return &export, nil
}

// getCollectionByType 从 []MonicaCollection 中按 type 获取 values。
// Monica 4.x 的 CountResourceCollection 通过 Str::of(class)->afterLast('\\')->kebab()
// 生成单数形式的 type 名 (e.g. "contact", "note")，而 Bonds 代码库历史上使用
// 复数形式 (e.g. "contacts", "notes")。为兼容真实 Monica 导出 (#83)，同时接受两种。
func getCollectionByType(collections []MonicaCollection, entityType string) []json.RawMessage {
	singular := strings.TrimSuffix(entityType, "s")
	if entityType == "addresses" {
		singular = "address"
	} else if entityType == "activities" {
		singular = "activity"
	}
	for _, c := range collections {
		if c.Type == entityType || c.Type == singular {
			return c.Values
		}
	}
	return nil
}

type MonicaImportService struct {
	DB             *gorm.DB
	UploadDir      string // Storage.UploadDir — 为空时跳过文件导入
	feedRecorder   *FeedRecorder
	searchService  *SearchService
	davPushService *DavPushService
}

func NewMonicaImportService(db *gorm.DB, uploadDir string) *MonicaImportService {
	return &MonicaImportService{DB: db, UploadDir: uploadDir}
}

func (s *MonicaImportService) SetFeedRecorder(fr *FeedRecorder) {
	s.feedRecorder = fr
}

func (s *MonicaImportService) SetSearchService(index *SearchService) {
	s.searchService = index
}

func (s *MonicaImportService) SetDavPushService(push *DavPushService) {
	s.davPushService = push
}

func (s *MonicaImportService) Import(vaultID, userID string, data []byte) (*dto.MonicaImportResponse, error) {
	export, err := ParseMonicaExport(data)
	if err != nil {
		return nil, err
	}

	resp := &dto.MonicaImportResponse{Errors: []string{}}

	var vault models.Vault
	if err := s.DB.First(&vault, "id = ?", vaultID).Error; err != nil {
		return nil, fmt.Errorf("vault not found: %w", err)
	}
	accountID := vault.AccountID

	genderByUUID := buildGenderMap(export.Account.Instance.Genders)
	fieldTypeByUUID := buildFieldTypeMap(export.Account.Instance.ContactFieldTypes)
	legacyActivityTypeByUUID := buildLegacyActivityTypeMap(export.Account.Instance.LegacyActivityTypes)
	legacyActivityCategoryByUUID := buildLegacyActivityCategoryMap(export.Account.Instance.LegacyActivityCategories)
	activityTypeByUUID := buildActivityTypeMap(export.Account.Instance.ActivityTypes)

	contactUUIDMap := make(map[string]string)

	var requests []davPublicationRequest
	contactRaws := getCollectionByType(export.Account.Data, "contacts")
	for _, raw := range contactRaws {
		var mc MonicaContact
		if err := json.Unmarshal(raw, &mc); err != nil {
			resp.Errors = append(resp.Errors, fmt.Sprintf("failed to parse contact: %v", err))
			resp.SkippedCount++
			continue
		}

		// Monica tolerates individual failures. Commit each new birthday
		// with the address and phone fields that a recovering worker will
		// export, without holding locks across the whole file or file I/O.
		var publication DavPublication
		var contactID string
		var imported bool
		result := *resp
		importCard := func(tx *gorm.DB) error {
			var err error
			contactID, imported, err = s.importContact(tx, &mc, vaultID, accountID, userID, genderByUUID, &result)
			if err != nil || contactID == "" {
				return err
			}
			importFields := func(db *gorm.DB, prior models.Contact, added vcard.Card) bool {
				addressAdded := s.importAddresses(db, &mc, contactID, vaultID, accountID, prior.Addresses, &result)
				s.importContactFields(db, &mc, contactID, vaultID, accountID, fieldTypeByUUID, prior.ContactInformations, added, &result)
				return addressAdded
			}
			if imported {
				importFields(tx, models.Contact{}, nil)
				return publication.queueChangedDates(tx, contactID, davCardDates{})
			}

			// A partial import can leave some fields missing. Match each
			// stored occurrence at most once under the same owner lock.
			return CalendarWriteTransaction(tx, func(inner *gorm.DB) error {
				// A retry without a birthday has no outer publication lock.
				if publication.push == nil {
					if err := publication.LockBooks(inner, s.davPushService, vaultID); err != nil {
						return err
					}
				}
				if err := lockContactsBelongToVault(inner, []string{contactID}, vaultID); err != nil {
					return err
				}
				var prior models.Contact
				if err := inner.Preload("Addresses").Preload("ContactInformations").
					First(&prior, "id = ? AND vault_id = ?", contactID, vaultID).Error; err != nil {
					return err
				}
				// The first partial card may already be confirmed. A sync can
				// only recover additions recorded with the local write.
				added := vcard.Card{}
				addressAdded := importFields(inner, prior, added)
				if !addressAdded && len(added) == 0 {
					return nil
				}
				properties := contactInformationProperties(added)
				if addressAdded {
					properties |= davAddress
				}
				return publication.queueLocalDetail(inner, contactID, vaultID, properties)
			})
		}
		if s.davPushService != nil && mc.Properties.Birthdate != nil {
			err = CalendarWriteTransaction(s.DB, func(tx *gorm.DB) error {
				if err := publication.LockBooks(tx, s.davPushService, vaultID); err != nil {
					return err
				}
				return importCard(tx)
			})
		} else {
			err = importCard(s.DB)
		}
		if err != nil {
			resp.Errors = append(resp.Errors, fmt.Sprintf("contact %s: could not import contact", mc.UUID))
			resp.SkippedCount++
			continue
		}

		*resp = result
		if contactID == "" {
			continue
		}
		contactUUIDMap[mc.UUID] = contactID
		requests = append(requests, publication.requests...)
		if imported {
			resp.ImportedContacts++
			s.searchService.RefreshContacts(contactID)
		}
	}

	// Phase 2: 导入子资源 (需要重新遍历 contactRaws)
	for _, raw := range contactRaws {
		var mc MonicaContact
		if err := json.Unmarshal(raw, &mc); err != nil {
			continue
		}
		contactID, ok := contactUUIDMap[mc.UUID]
		if !ok {
			continue
		}
		s.importContactReferences(s.DB, &mc, contactID, vaultID, contactUUIDMap, resp)
		s.importContactSubResources(
			s.DB, &mc, contactID, vaultID, accountID, userID,
			legacyActivityTypeByUUID, legacyActivityCategoryByUUID, resp,
		)
	}
	s.importActivities(s.DB, export.Account.Data, contactRaws, contactUUIDMap, vaultID, activityTypeByUUID, resp)

	// Phase 3: 导入 Relationships (account-level, 需要 contactUUIDMap 完成)
	relRaws := getCollectionByType(export.Account.Data, "relationships")
	for _, raw := range relRaws {
		var mr MonicaRelationship
		if err := json.Unmarshal(raw, &mr); err != nil {
			continue
		}

		contactIsID, ok1 := contactUUIDMap[mr.Properties.ContactIs]
		ofContactID, ok2 := contactUUIDMap[mr.Properties.OfContact]
		if !ok1 || !ok2 {
			resp.Errors = append(resp.Errors, fmt.Sprintf("relationship: unresolved contacts %s/%s", mr.Properties.ContactIs, mr.Properties.OfContact))
			continue
		}

		// 按名称匹配 RelationshipType（先 Name 再 NameReverseRelationship，case-insensitive）
		// Monica 4.x 用 kebab-case 的类型名（如 "sibling", "significant-other"），需要
		// 先映射到 Bonds seed 翻译键再回到本地化名称。
		var relType models.RelationshipType
		typeName := mr.Properties.Type
		candidates := monicaRelationshipNameCandidates(typeName)
		found := false
		for _, candidate := range candidates {
			if err := s.DB.Where("relationship_group_type_id IN (SELECT id FROM relationship_group_types WHERE account_id = ?) AND (LOWER(name) = LOWER(?) OR LOWER(name_translation_key) = LOWER(?))", accountID, candidate, candidate).First(&relType).Error; err == nil {
				found = true
				break
			}
			if err := s.DB.Where("relationship_group_type_id IN (SELECT id FROM relationship_group_types WHERE account_id = ?) AND (LOWER(name_reverse_relationship) = LOWER(?) OR LOWER(name_reverse_relationship_translation_key) = LOWER(?))", accountID, candidate, candidate).First(&relType).Error; err == nil {
				found = true
				break
			}
		}
		if !found {
			resp.Errors = append(resp.Errors, fmt.Sprintf("relationship type not found: %s", typeName))
			continue
		}

		// 检查重复
		var existing models.Relationship
		if err := s.DB.Where("contact_id = ? AND related_contact_id = ? AND relationship_type_id = ?", contactIsID, ofContactID, relType.ID).First(&existing).Error; err != nil {
			rel := models.Relationship{
				ContactID:          contactIsID,
				RelatedContactID:   ofContactID,
				RelationshipTypeID: relType.ID,
			}
			if t, ok := parseMonicaTimestamp(mr.CreatedAt); ok {
				rel.CreatedAt = t
				rel.UpdatedAt = t
			}
			if t, ok := parseMonicaTimestamp(mr.UpdatedAt); ok {
				rel.UpdatedAt = t
			}
			if err := s.DB.Transaction(func(tx *gorm.DB) error {
				if err := lockContactsBelongToVault(tx, []string{contactIsID, ofContactID}, vaultID); err != nil {
					return err
				}
				return tx.Create(&rel).Error
			}); err == nil {
				resp.ImportedRelationships++
			} else {
				resp.Errors = append(resp.Errors, "relationship: could not import contact record")
			}
		}
	}

	// Phase 4: 导入文件 (photos + documents)
	if s.UploadDir != "" {
		s.importPhotos(export.Account.Data, contactUUIDMap, vaultID, resp)
		s.importDocuments(export.Account.Data, contactUUIDMap, vaultID, resp)
	} else {
		photoCount := len(getCollectionByType(export.Account.Data, "photos"))
		docCount := len(getCollectionByType(export.Account.Data, "documents"))
		if photoCount+docCount > 0 {
			resp.Errors = append(resp.Errors, "photo/document import skipped: no upload directory configured")
		}
	}

	s.davPushService.publishRequestedAsync(vaultID, requests)
	return resp, nil
}

// Optional references can fall back to another key or a default. A SQL
// error during a lookup must not invalidate the enclosing birthday import.
func lookupMonicaReference(tx *gorm.DB, target any, condition string, args ...any) error {
	lookup := func(db *gorm.DB) error { return db.Where(condition, args...).First(target).Error }
	if _, inTransaction := tx.Statement.ConnPool.(gorm.TxCommitter); inTransaction && tx.Dialector.Name() == "postgres" {
		return tx.Transaction(lookup)
	}
	return lookup(tx)
}

func (s *MonicaImportService) importContact(
	tx *gorm.DB, mc *MonicaContact, vaultID, accountID, userID string,
	genderByUUID map[string]MonicaGenderRef, resp *dto.MonicaImportResponse,
) (string, bool, error) {
	var existingContact models.Contact
	// A deleted source UUID is still an import identity. Reimporting it must not
	// recreate a merged contact or attach fresh child rows to its tombstone.
	err := tx.Unscoped().Where("vault_id = ? AND distant_uuid = ?", vaultID, mc.UUID).First(&existingContact).Error
	if err == nil {
		resp.SkippedCount++
		if existingContact.DeletedAt.Valid {
			return "", false, nil
		}
		return existingContact.ID, false, nil
	}
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		return "", false, err
	}

	var genderID *uint
	if mc.Properties.Gender != "" {
		if ref, ok := genderByUUID[mc.Properties.Gender]; ok {
			var gender models.Gender
			// Try exact name match first (works when Monica and Bonds use
			// the same locale), then fall back to the translation key which
			// is locale-independent (M/F/O → seed.genders.*).
			if lookupMonicaReference(tx, &gender, "account_id = ? AND name = ?", accountID, ref.Properties.Name) == nil {
				genderID = &gender.ID
			} else if key, ok := monicaTypeToKey[ref.Properties.Type]; ok {
				if lookupMonicaReference(tx, &gender, "account_id = ? AND name_translation_key = ?", accountID, key) == nil {
					genderID = &gender.ID
				}
			}
		}
	}

	var companyID *uint
	if companyName := strings.TrimSpace(mc.Properties.Company); companyName != "" {
		company, err := s.findOrCreateCompany(tx, vaultID, companyName)
		if err != nil {
			resp.Errors = append(resp.Errors, fmt.Sprintf("company %q: could not import company", companyName))
		} else {
			companyID = &company.ID
		}
	}

	var lastTalkedTo *time.Time
	if t, ok := parseMonicaTimestamp(mc.Properties.LastTalkedTo); ok {
		lastTalkedTo = &t
	}
	var firstMetAt *time.Time
	var firstMetIsInstant *bool
	if date := mc.Properties.FirstMetDate; date != nil && date.Date != "" {
		if t, ok := date.ParsedDate(); ok && ValidCalendarYear(t.Year()) {
			// Match profile edits for date-only midnights before storing timestamptz.
			firstMetAt, firstMetIsInstant = contactFirstMetInput(t)
		} else {
			resp.Errors = append(resp.Errors, fmt.Sprintf("contact %s: invalid first_met_date", mc.UUID))
		}
	}
	var stayInTouchFrequencyDays *int
	if mc.Properties.StayInTouchFrequency > 0 {
		freq := mc.Properties.StayInTouchFrequency
		stayInTouchFrequencyDays = &freq
	}
	var stayInTouchTriggerDate *time.Time
	if t, ok := parseMonicaTimestamp(mc.Properties.StayInTouchTriggerDate); ok {
		stayInTouchTriggerDate = &t
	}

	listed := !mc.Properties.IsPartial
	contact := models.Contact{
		VaultID:                  vaultID,
		FirstName:                strPtrOrNil(mc.Properties.FirstName),
		MiddleName:               strPtrOrNil(mc.Properties.MiddleName),
		LastName:                 strPtrOrNil(mc.Properties.LastName),
		Nickname:                 strPtrOrNil(mc.Properties.Nickname),
		JobPosition:              strPtrOrNil(mc.Properties.Job),
		Description:              strPtrOrNil(mc.Properties.Description),
		FoodPreferences:          strPtrOrNil(mc.Properties.FoodPreferences),
		LastTalkedTo:             lastTalkedTo,
		FirstMetAt:               firstMetAt,
		FirstMetIsInstant:        firstMetIsInstant,
		StayInTouchFrequencyDays: stayInTouchFrequencyDays,
		StayInTouchTriggerDate:   stayInTouchTriggerDate,
		GenderID:                 genderID,
		CompanyID:                companyID,
		DistantUUID:              strPtrOrNil(mc.UUID),
		Listed:                   listed,
	}
	if t, ok := parseMonicaTimestamp(mc.CreatedAt); ok {
		contact.CreatedAt = t
		contact.UpdatedAt = t
	}
	if t, ok := parseMonicaTimestamp(mc.UpdatedAt); ok {
		contact.UpdatedAt = t
	}
	if err := tx.Transaction(func(inner *gorm.DB) error {
		// Imported legacy company references participate in the same deletion
		// boundary as interactive jobs; an earlier lookup is not a write lock.
		if companyID != nil {
			if err := lockCompanyForJobWrite(inner, *companyID, vaultID); err != nil {
				return err
			}
		}
		if err := inner.Create(&contact).Error; err != nil {
			return err
		}
		if s.feedRecorder != nil {
			if err := NewFeedRecorder(inner).Record(contact.ID, userID, ActionContactCreated, "", nil, nil); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return "", false, fmt.Errorf("create contact: %w", err)
	}
	// GORM zero-value bool 陷阱：Listed default:true，要设为 false 必须先 Create 再 Update
	if !listed {
		tx.Model(&contact).Update("listed", false)
	}

	var lastConsultedAt *time.Time
	if t, ok := parseMonicaTimestamp(mc.Properties.LastConsultedAt); ok {
		lastConsultedAt = &t
	}
	cvu := models.ContactVaultUser{
		ContactID:       contact.ID,
		VaultID:         vaultID,
		UserID:          userID,
		NumberOfViews:   mc.Properties.NumberOfViews,
		IsFavorite:      mc.Properties.IsStarred,
		LastConsultedAt: lastConsultedAt,
	}
	if err := createMonicaContactRecord(tx, &cvu, contact.ID, vaultID, "contact history", resp); err != nil {
		return "", false, fmt.Errorf("create contact_vault_user: %w", err)
	}
	if companyID != nil {
		// Current company APIs read ContactCompany; keep it in sync with legacy Contact.CompanyID.
		contactCompany := models.ContactCompany{
			ContactID:   contact.ID,
			CompanyID:   *companyID,
			JobPosition: strPtrOrNil(mc.Properties.Job),
		}
		if err := createContactJobRecord(tx, &contactCompany, contact.ID, vaultID); err != nil {
			resp.Errors = append(resp.Errors, fmt.Sprintf("company job %q: could not import company job", mc.Properties.Company))
		}
	}

	for _, tagName := range mc.Properties.Tags {
		if tagName == "" {
			continue
		}
		// A failed optional tag must roll back to its own savepoint.
		// Otherwise PostgreSQL rejects the later birthday and commit.
		var label *models.Label
		err := tx.Transaction(func(inner *gorm.DB) error {
			var err error
			label, err = s.findOrCreateLabel(inner, vaultID, tagName)
			return err
		})
		if err != nil {
			resp.Errors = append(resp.Errors, fmt.Sprintf("tag %q: could not import tag", tagName))
			continue
		}
		cl := models.ContactLabel{
			ContactID: contact.ID,
			LabelID:   label.ID,
		}
		createMonicaContactRecord(tx, &cl, contact.ID, vaultID, "contact label", resp)
	}

	if mc.Properties.Birthdate != nil {
		s.importSpecialDate(tx, contact.ID, vaultID, mc.Properties.Birthdate, "birthdate", "Birthdate", resp)
	}
	if mc.Properties.DeceasedDate != nil {
		s.importSpecialDate(tx, contact.ID, vaultID, mc.Properties.DeceasedDate, "deceased_date", "Deceased date", resp)
	}

	return contact.ID, true, nil
}

func (s *MonicaImportService) importContactReferences(
	tx *gorm.DB, mc *MonicaContact, contactID, vaultID string, contactUUIDMap map[string]string, resp *dto.MonicaImportResponse,
) {
	if mc.Properties.FirstMetThrough == "" {
		return
	}
	throughContactID, ok := contactUUIDMap[mc.Properties.FirstMetThrough]
	if !ok {
		resp.Errors = append(resp.Errors, fmt.Sprintf("first_met_through: unresolved contact %s", mc.Properties.FirstMetThrough))
		return
	}
	if err := CalendarWriteTransaction(tx, func(inner *gorm.DB) error {
		if err := lockContactsBelongToVault(inner, []string{contactID, throughContactID}, vaultID); err != nil {
			return err
		}
		// Reimport can link an existing owner. Equal references are not edits.
		return updateIntroducers(inner, inner.Where("id = ? AND (first_met_through_contact_id IS NULL OR first_met_through_contact_id <> ?)", contactID, throughContactID), &throughContactID)
	}); err != nil {
		resp.Errors = append(resp.Errors, fmt.Sprintf("first_met_through %s: could not link contact", mc.Properties.FirstMetThrough))
	}
}

func (s *MonicaImportService) findOrCreateCompany(db *gorm.DB, vaultID, name string) (*models.Company, error) {
	var company models.Company
	// Import may pass an ordinary DB or the birthday transaction. Own
	// this boundary so the lock protects both lookup and creation;
	// otherwise it is released after the lock statement and concurrent vCard
	// import can create a second identity. Keep company failure isolated from
	// Monica's existing partial contact import and case-insensitive matching.
	err := db.Transaction(func(tx *gorm.DB) error {
		if err := lockCompanyResolution(tx, vaultID); err != nil {
			return err
		}
		err := tx.Where("vault_id = ? AND LOWER(name) = LOWER(?)", vaultID, name).First(&company).Error
		if err == nil {
			return nil
		}
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
		company = models.Company{VaultID: vaultID, Name: name}
		return createResolvedCompany(tx, &company)
	})
	if err != nil {
		return nil, err
	}
	return &company, nil
}

func (s *MonicaImportService) findOrCreateLabel(tx *gorm.DB, vaultID, name string) (*models.Label, error) {
	slug := slugify(name)
	var label models.Label
	err := tx.Where("vault_id = ? AND slug = ?", vaultID, slug).First(&label).Error
	if err == nil {
		return &label, nil
	}
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, err
	}
	// Race-safe insert: another concurrent import could create the same
	// (vault_id, slug) between our SELECT above and CREATE below. The
	// uniqueIndex on Label (vault_id, slug) makes the conflict deterministic;
	// DoNothing lets us re-SELECT the winning row instead of bubbling up an
	// error. Without this, duplicate labels accumulate under concurrent imports.
	label = models.Label{
		VaultID: vaultID,
		Name:    name,
		Slug:    slug,
	}
	if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&label).Error; err != nil {
		return nil, err
	}
	if label.ID == 0 {
		if err := tx.Where("vault_id = ? AND slug = ?", vaultID, slug).First(&label).Error; err != nil {
			return nil, err
		}
	}
	return &label, nil
}

func (s *MonicaImportService) importSpecialDate(
	tx *gorm.DB, contactID, vaultID string,
	sd *MonicaSpecialDate, internalType, label string,
	resp *dto.MonicaImportResponse,
) {
	var dateType models.ContactImportantDateType
	if err := lookupMonicaReference(tx, &dateType, "vault_id = ? AND internal_type = ?", vaultID, internalType); err != nil {
		return
	}

	var year, month, day *int
	if t, ok := parseMonicaTimestamp(sd.Date); ok {
		if !sd.IsYearUnknown {
			y := t.Year()
			year = &y
		}
		m := int(t.Month())
		d := t.Day()
		month = &m
		day = &d
	}

	dtID := dateType.ID
	cid := models.ContactImportantDate{
		ContactID:                  contactID,
		ContactImportantDateTypeID: &dtID,
		Label:                      label,
		Year:                       year,
		Month:                      month,
		Day:                        day,
		DistantUUID:                strPtrOrNil(sd.UUID),
		IsAgeBased:                 sd.IsAgeBased,
		IsYearUnknown:              sd.IsYearUnknown,
	}
	// Monica may use year zero for a month/day. Only the explicit
	// unknown-year flag permits dropping that year before validation.
	if sd.Date != "" && (day == nil || !validCalendarParts(year, month, day)) {
		resp.Errors = append(resp.Errors, fmt.Sprintf("importantdate %s: invalid date", internalType))
		return
	}
	if err := createMonicaContactRecord(tx, &cid, contactID, vaultID, "important date", resp); err != nil {
		resp.Errors = append(resp.Errors, fmt.Sprintf("importantdate %s: could not import important date", internalType))
	}
}

func (s *MonicaImportService) importContactSubResources(
	tx *gorm.DB,
	mc *MonicaContact,
	contactID, vaultID, accountID, userID string,
	legacyActivityTypeByUUID map[string]MonicaLegacyActivityTypeRef,
	legacyActivityCategoryByUUID map[string]MonicaLegacyActivityCategoryRef,
	resp *dto.MonicaImportResponse,
) {
	s.importNotes(tx, mc, contactID, vaultID, userID, resp)
	s.importCalls(tx, mc, contactID, vaultID, userID, resp)
	s.importTasks(tx, mc, contactID, vaultID, userID, resp)
	s.importReminders(tx, mc, contactID, vaultID, userID, resp)
	s.importPets(tx, mc, contactID, vaultID, accountID, resp)
	s.importGifts(tx, mc, contactID, vaultID, accountID, resp)
	s.recordSkippedDebts(mc, resp)
	s.importLegacyActivities(tx, mc, contactID, vaultID, legacyActivityTypeByUUID, legacyActivityCategoryByUUID, resp)
	s.importConversationsAsNotes(tx, mc, contactID, vaultID, userID, resp)
}

// Phase two also creates notes from conversations and reminder descriptions.
// Publish only after the owning transaction (including scheduling) commits.
func (s *MonicaImportService) recordImportedNote(note *models.Note, resp *dto.MonicaImportResponse) {
	resp.ImportedNotes++
	if s.searchService != nil {
		s.searchService.IndexNote(note)
	}
}

func (s *MonicaImportService) importNotes(
	tx *gorm.DB, mc *MonicaContact, contactID, vaultID, userID string,
	resp *dto.MonicaImportResponse,
) {
	for _, raw := range getCollectionByType(mc.Data, "notes") {
		var mn MonicaNote
		if err := json.Unmarshal(raw, &mn); err != nil {
			continue
		}
		note := models.Note{
			ContactID: contactID,
			VaultID:   vaultID,
			Body:      mn.Properties.Body,
			AuthorID:  &userID,
		}
		if t, ok := parseMonicaTimestamp(mn.CreatedAt); ok {
			note.CreatedAt = t
			note.UpdatedAt = t
		}
		if t, ok := parseMonicaTimestamp(mn.UpdatedAt); ok {
			note.UpdatedAt = t
		}
		if err := createMonicaContactRecord(tx, &note, contactID, vaultID, "note", resp); err == nil {
			s.recordImportedNote(&note, resp)
		}
	}
}

func parseMonicaTimestamp(s string) (time.Time, bool) {
	if s == "" {
		return time.Time{}, false
	}
	for _, layout := range []string{time.RFC3339, time.RFC3339Nano, "2006-01-02T15:04:05.000000Z", "2006-01-02 15:04:05", "2006-01-02"} {
		if t, err := time.Parse(layout, s); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

func activityDateOnly(value time.Time) time.Time {
	year, month, day := value.Date()
	return time.Date(year, month, day, 0, 0, 0, 0, time.UTC)
}

func (s *MonicaImportService) importCalls(
	tx *gorm.DB, mc *MonicaContact, contactID, vaultID, userID string,
	resp *dto.MonicaImportResponse,
) {
	for _, raw := range getCollectionByType(mc.Data, "calls") {
		var mcall MonicaCall
		if err := json.Unmarshal(raw, &mcall); err != nil {
			continue
		}
		calledAt := time.Now()
		if t, ok := parseMonicaTimestamp(mcall.Properties.CalledAt); ok {
			calledAt = t
		}
		whoInitiated := "user"
		if mcall.Properties.ContactCalled {
			whoInitiated = "contact"
		}
		call := models.Call{
			ContactID:    contactID,
			AuthorID:     &userID,
			AuthorName:   "Monica Import",
			CalledAt:     calledAt,
			Type:         "phone",
			WhoInitiated: whoInitiated,
			Answered:     true,
			Description:  strPtrOrNil(monicaCallDescription(mcall.Properties.Content, mcall.Properties.Emotions)),
		}
		if t, ok := parseMonicaTimestamp(mcall.CreatedAt); ok {
			call.CreatedAt = t
			call.UpdatedAt = t
		}
		if t, ok := parseMonicaTimestamp(mcall.UpdatedAt); ok {
			call.UpdatedAt = t
		}
		if err := createMonicaContactRecord(tx, &call, contactID, vaultID, "call", resp); err == nil {
			resp.ImportedCalls++
		}
	}
}

func monicaCallDescription(content string, emotions []string) string {
	seen := make(map[string]struct{}, len(emotions))
	uniqueEmotions := make([]string, 0, len(emotions))
	for _, emotion := range emotions {
		emotion = strings.TrimSpace(emotion)
		if emotion == "" {
			continue
		}
		if _, seenBefore := seen[emotion]; seenBefore {
			continue
		}
		seen[emotion] = struct{}{}
		uniqueEmotions = append(uniqueEmotions, emotion)
	}
	if len(uniqueEmotions) == 0 {
		return content
	}
	emotionSummary := "Monica emotions: " + strings.Join(uniqueEmotions, ", ")
	if content == "" {
		return emotionSummary
	}
	return content + "\n\n" + emotionSummary
}

func (s *MonicaImportService) importTasks(
	tx *gorm.DB, mc *MonicaContact, contactID, vaultID, userID string,
	resp *dto.MonicaImportResponse,
) {
	for _, raw := range getCollectionByType(mc.Data, "tasks") {
		var mt MonicaTask
		if err := json.Unmarshal(raw, &mt); err != nil {
			continue
		}
		task := models.ContactTask{
			VaultID:    vaultID,
			Label:      mt.Properties.Title,
			AuthorID:   &userID,
			AuthorName: "Monica Import",
			Completed:  mt.Properties.Completed,
		}
		if mt.Properties.Description != "" {
			task.Description = strPtrOrNil(mt.Properties.Description)
		}
		if mt.Properties.CompletedAt != "" {
			if t, err := time.Parse(time.RFC3339, mt.Properties.CompletedAt); err == nil {
				task.CompletedAt = &t
			}
		}
		if err := CalendarWriteTransaction(tx, func(itx *gorm.DB) error {
			if err := lockContactsBelongToVault(itx, []string{contactID}, vaultID); err != nil {
				return err
			}
			if err := models.CreateCalendarRecord(itx, vaultID, &task); err != nil {
				return err
			}
			return itx.Create(&models.TaskContact{ContactTaskID: task.ID, ContactID: contactID}).Error
		}); err != nil {
			resp.Errors = append(resp.Errors, "task: could not import contact record")
			continue
		}
		resp.ImportedTasks++
	}
}

func (s *MonicaImportService) importReminders(
	tx *gorm.DB, mc *MonicaContact, contactID, vaultID, userID string,
	resp *dto.MonicaImportResponse,
) {
	freqMap := map[string]string{
		"one_time": "one_time",
		"week":     "recurring_week",
		"month":    "recurring_month",
		"year":     "recurring_year",
	}
	for _, raw := range getCollectionByType(mc.Data, "reminders") {
		var mr MonicaReminder
		if err := json.Unmarshal(raw, &mr); err != nil {
			continue
		}
		rType := "one_time"
		if t, ok := freqMap[mr.Properties.FrequencyType]; ok {
			rType = t
		}
		reminder := models.ContactReminder{
			ContactID:       contactID,
			Label:           mr.Properties.Title,
			Type:            rType,
			FrequencyNumber: &mr.Properties.FrequencyNumber,
		}
		if mr.Properties.InitialDate != "" {
			for _, layout := range []string{"2006-01-02", time.RFC3339} {
				if t, err := time.Parse(layout, mr.Properties.InitialDate); err == nil {
					d := t.Day()
					m := int(t.Month())
					y := t.Year()
					reminder.Day = &d
					reminder.Month = &m
					reminder.Year = &y
					break
				}
			}
			// Preserve undated imports such as "unknown". A parsed year
			// zero, however, would store an uneditable calendar date.
			if reminder.Year != nil && !ValidCalendarYear(*reminder.Year) {
				resp.Errors = append(resp.Errors, fmt.Sprintf("reminder %s: invalid initial_date", mr.UUID))
				continue
			}
		}
		if t, ok := parseMonicaTimestamp(mr.CreatedAt); ok {
			reminder.CreatedAt = t
			reminder.UpdatedAt = t
		}
		if t, ok := parseMonicaTimestamp(mr.UpdatedAt); ok {
			reminder.UpdatedAt = t
		}
		// Keep a reminder, its description and its first schedules inside the
		// owner lock. A merge between insert and scheduling would leave a
		// successfully imported reminder that never sends a notification.
		var note models.Note
		if err := CalendarWriteTransaction(tx, func(itx *gorm.DB) error {
			if err := lockContactsBelongToVault(itx, []string{contactID}, vaultID); err != nil {
				return err
			}
			if err := createScheduledReminder(itx, vaultID, &reminder, nil); err != nil {
				return err
			}
			if mr.Properties.Description != "" {
				sourceType := "monica_reminder_description"
				sourceUUID := mr.UUID
				note = models.Note{
					ContactID:  contactID,
					VaultID:    vaultID,
					AuthorID:   &userID,
					Title:      strPtrOrNil(mr.Properties.Title),
					Body:       mr.Properties.Description,
					SourceType: &sourceType,
					SourceUUID: &sourceUUID,
				}
				if t, ok := parseMonicaTimestamp(mr.CreatedAt); ok {
					note.CreatedAt = t
					note.UpdatedAt = t
				}
				if t, ok := parseMonicaTimestamp(mr.UpdatedAt); ok {
					note.UpdatedAt = t
				}
				if err := itx.Create(&note).Error; err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			resp.Errors = append(resp.Errors, fmt.Sprintf("reminder %s: could not import and schedule reminder", mr.UUID))
			continue
		}
		resp.ImportedReminders++
		if mr.Properties.Description != "" {
			s.recordImportedNote(&note, resp)
		}
	}
}

func (s *MonicaImportService) importAddresses(
	tx *gorm.DB, mc *MonicaContact, contactID, vaultID, accountID string,
	prior []models.Address, resp *dto.MonicaImportResponse,
) bool {
	added := false
	for _, raw := range getCollectionByType(mc.Data, "addresses") {
		var ma MonicaAddress
		if err := json.Unmarshal(raw, &ma); err != nil {
			continue
		}
		var addrType models.AddressType
		if err := lookupMonicaReference(tx, &addrType, "account_id = ? AND LOWER(name) = LOWER(?)", accountID, ma.Properties.Name); err != nil {
			lookupMonicaReference(tx, &addrType, "account_id = ?", accountID)
		}
		addr := models.Address{
			VaultID:       vaultID,
			AddressTypeID: &addrType.ID,
			Line1:         strPtrOrNil(ma.Properties.Street),
			City:          strPtrOrNil(ma.Properties.City),
			Province:      strPtrOrNil(ma.Properties.Province),
			PostalCode:    strPtrOrNil(ma.Properties.PostalCode),
			Country:       strPtrOrNil(ma.Properties.Country),
		}
		if ma.Properties.Latitude != 0 {
			addr.Latitude = &ma.Properties.Latitude
		}
		if ma.Properties.Longitude != 0 {
			addr.Longitude = &ma.Properties.Longitude
		}
		if i := slices.IndexFunc(prior, func(old models.Address) bool {
			return sameProfileValue(old.AddressTypeID, addr.AddressTypeID) &&
				sameProfileValue(old.Line1, addr.Line1) && sameProfileValue(old.City, addr.City) &&
				sameProfileValue(old.Province, addr.Province) && sameProfileValue(old.Country, addr.Country) &&
				sameProfileValue(old.PostalCode, addr.PostalCode) && sameProfileValue(old.Latitude, addr.Latitude) &&
				sameProfileValue(old.Longitude, addr.Longitude)
		}); i >= 0 {
			prior = slices.Delete(prior, i, i+1)
			continue
		}
		if err := tx.Transaction(func(inner *gorm.DB) error {
			if err := lockContactsBelongToVault(inner, []string{contactID}, vaultID); err != nil {
				return err
			}
			if err := inner.Create(&addr).Error; err != nil {
				return err
			}
			return inner.Create(&models.ContactAddress{ContactID: contactID, AddressID: addr.ID}).Error
		}); err != nil {
			resp.Errors = append(resp.Errors, "address: could not import contact record")
		} else {
			resp.ImportedAddresses++
			added = true
		}
	}
	return added
}

func (s *MonicaImportService) importContactFields(
	tx *gorm.DB, mc *MonicaContact, contactID, vaultID, accountID string,
	fieldTypeByUUID map[string]MonicaContactFieldTypeRef,
	prior []models.ContactInformation, added vcard.Card, resp *dto.MonicaImportResponse,
) {
	for _, raw := range getCollectionByType(mc.Data, "contact_fields") {
		var mcf MonicaContactField
		if err := json.Unmarshal(raw, &mcf); err != nil {
			continue
		}
		fieldTypeRef, ok := fieldTypeByUUID[mcf.Properties.Type]
		if !ok {
			resp.Errors = append(resp.Errors, fmt.Sprintf("unknown contact_field type UUID: %s", mcf.Properties.Type))
			continue
		}
		var ciType models.ContactInformationType
		found := false
		if fieldTypeRef.Properties.Protocol != "" {
			if err := lookupMonicaReference(tx, &ciType, "account_id = ? AND protocol = ?", accountID, fieldTypeRef.Properties.Protocol); err == nil {
				found = true
			}
		}
		if !found && fieldTypeRef.Properties.Type != "" {
			if err := lookupMonicaReference(tx, &ciType, "account_id = ? AND type = ?", accountID, fieldTypeRef.Properties.Type); err == nil {
				found = true
			}
		}
		if !found {
			resp.Errors = append(resp.Errors, fmt.Sprintf("unmatched contact_field type: %s", fieldTypeRef.Properties.Name))
			continue
		}
		if i := slices.IndexFunc(prior, func(old models.ContactInformation) bool {
			return old.TypeID == ciType.ID && old.Data == mcf.Properties.Data
		}); i >= 0 {
			prior = slices.Delete(prior, i, i+1)
			continue
		}
		ci := models.ContactInformation{
			ContactID: contactID,
			TypeID:    ciType.ID,
			Data:      mcf.Properties.Data,
		}
		if err := createMonicaContactRecord(tx, &ci, contactID, vaultID, "contact information", resp); err == nil && added != nil {
			ci.ContactInformationType = ciType
			addContactInformation(added, &ci)
		}
	}
}

func (s *MonicaImportService) importPets(
	tx *gorm.DB, mc *MonicaContact, contactID, vaultID, accountID string,
	resp *dto.MonicaImportResponse,
) {
	for _, raw := range getCollectionByType(mc.Data, "pets") {
		var mp MonicaPet
		if err := json.Unmarshal(raw, &mp); err != nil {
			continue
		}
		var petCat models.PetCategory
		if err := tx.Where("account_id = ? AND LOWER(name) = LOWER(?)", accountID, mp.Properties.Category).First(&petCat).Error; err != nil {
			tx.Where("account_id = ?", accountID).First(&petCat)
		}
		name := strPtrOrNil(mp.Properties.Name)
		pet := models.Pet{
			ContactID:     contactID,
			Name:          name,
			PetCategoryID: petCat.ID,
		}
		createMonicaContactRecord(tx, &pet, contactID, vaultID, "pet", resp)
	}
}

func (s *MonicaImportService) importGifts(
	tx *gorm.DB, mc *MonicaContact, contactID, vaultID, accountID string,
	resp *dto.MonicaImportResponse,
) {
	for _, raw := range getCollectionByType(mc.Data, "gifts") {
		var mg MonicaGift
		if err := json.Unmarshal(raw, &mg); err != nil {
			continue
		}
		status := strings.ToLower(strings.TrimSpace(mg.Properties.Status))
		giftType := "given"
		if status == "received" {
			giftType = "received"
		}
		var giftStateID *uint
		if key := monicaGiftStatusTranslationKey(status); key != "" {
			var state models.GiftState
			if err := tx.Where("account_id = ? AND label_translation_key = ?", accountID, key).First(&state).Error; err == nil {
				giftStateID = &state.ID
			}
		}
		gift := models.Gift{
			ContactID:   contactID,
			Name:        mg.Properties.Name,
			Type:        giftType,
			GiftStateID: giftStateID,
			Description: strPtrOrNil(mg.Properties.Comment),
		}
		if mg.Properties.Amount > 0 {
			amt := int(mg.Properties.Amount * 100)
			gift.EstimatedPrice = &amt
		}
		if t, ok := parseMonicaTimestamp(mg.Properties.Date); ok {
			gift.StatusDate = &t
			switch status {
			case "received":
				gift.ReceivedAt = &t
			case "bought":
				gift.BoughtAt = &t
			default:
				gift.GivenAt = &t
			}
		}
		if t, ok := parseMonicaTimestamp(mg.CreatedAt); ok {
			gift.CreatedAt = t
			gift.UpdatedAt = t
		}
		if t, ok := parseMonicaTimestamp(mg.UpdatedAt); ok {
			gift.UpdatedAt = t
		}
		createMonicaContactRecord(tx, &gift, contactID, vaultID, "gift", resp)
	}
}

func monicaGiftStatusTranslationKey(status string) string {
	switch status {
	case "idea":
		return "seed.gift_states.idea"
	case "searched", "searching", "inprogress", "in_progress", "in-progress":
		return "seed.gift_states.searched"
	case "found":
		return "seed.gift_states.found"
	case "bought":
		return "seed.gift_states.bought"
	case "offered", "given":
		return "seed.gift_states.offered"
	default:
		return ""
	}
}

func (s *MonicaImportService) recordSkippedDebts(mc *MonicaContact, resp *dto.MonicaImportResponse) {
	for _, raw := range getCollectionByType(mc.Data, "debts") {
		var md MonicaDebt
		if err := json.Unmarshal(raw, &md); err != nil {
			continue
		}
		resp.Errors = append(resp.Errors, "debt: skipped because a system user is not a contact")
		resp.SkippedCount++
	}
}

func (s *MonicaImportService) importLegacyActivities(
	tx *gorm.DB, mc *MonicaContact, contactID, vaultID string,
	legacyActivityTypeByUUID map[string]MonicaLegacyActivityTypeRef,
	legacyActivityCategoryByUUID map[string]MonicaLegacyActivityCategoryRef,
	resp *dto.MonicaImportResponse,
) {
	lifeRaws := getCollectionByType(mc.Data, "life_events")
	if len(lifeRaws) == 0 {
		return
	}
	now := time.Now()
	for _, raw := range lifeRaws {
		var ml MonicaLegacyActivity
		if err := json.Unmarshal(raw, &ml); err != nil {
			continue
		}
		happenedAt := activityDateOnly(now)
		if t, ok := parseMonicaTimestamp(ml.Properties.HappenedAt); ok {
			happenedAt = activityDateOnly(t)
		}
		typeRef, typeFound := legacyActivityTypeByUUID[ml.Properties.Type]
		if !typeFound {
			// Missing source metadata previously dropped this event; use a stable fallback and expose the incomplete input.
			resp.Errors = append(resp.Errors, fmt.Sprintf("legacy activity %s: missing type reference %q", ml.UUID, ml.Properties.Type))
			typeRef.Properties.TranslationKey = "monica_import"
		}
		if _, categoryFound := legacyActivityCategoryByUUID[typeRef.Properties.Category]; !categoryFound && typeRef.Properties.Category != "" {
			resp.Errors = append(resp.Errors, fmt.Sprintf("legacy activity %s: missing category reference %q", ml.UUID, typeRef.Properties.Category))
		}
		let, err := resolveMonicaLegacyActivityType(tx, vaultID, typeRef, legacyActivityCategoryByUUID)
		if err != nil {
			continue
		}
		le := models.Activity{
			VaultID: vaultID, ActivityTypeID: &let.ID, StartDate: &happenedAt,
			StartPrecision: "day", EndStatus: "none", Title: ml.Properties.Name,
			Description: strPtrOrNil(ml.Properties.Note),
		}
		if t, ok := parseMonicaTimestamp(ml.CreatedAt); ok {
			le.CreatedAt = t
			le.UpdatedAt = t
		}
		if t, ok := parseMonicaTimestamp(ml.UpdatedAt); ok {
			le.UpdatedAt = t
		}
		if err := CalendarWriteTransaction(tx, func(inner *gorm.DB) error {
			if err := lockContactsBelongToVault(inner, []string{contactID}, vaultID); err != nil {
				return err
			}
			if err := models.CreateCalendarRecord(inner, vaultID, &le); err != nil {
				return err
			}
			return inner.Create(&models.ActivityParticipant{ActivityID: le.ID, ContactID: contactID}).Error
		}); err != nil {
			resp.Errors = append(resp.Errors, "activity: could not import contact record")
		} else {
			resp.ImportedActivities++
		}
	}
}

func resolveMonicaLegacyActivityType(
	tx *gorm.DB,
	vaultID string,
	typeRef MonicaLegacyActivityTypeRef,
	categoryByUUID map[string]MonicaLegacyActivityCategoryRef,
) (models.ActivityType, error) {
	categoryRef := categoryByUUID[typeRef.Properties.Category]
	category, err := resolveMonicaLegacyActivityCategory(tx, vaultID, categoryRef)
	if err != nil {
		return models.ActivityType{}, err
	}

	var lifeEventType models.ActivityType
	for _, candidate := range monicaLegacyActivityTypeCandidates(typeRef) {
		if err := tx.Where("activity_category_id = ? AND (LOWER(label) = LOWER(?) OR LOWER(label_translation_key) = LOWER(?))", category.ID, candidate, candidate).
			First(&lifeEventType).Error; err == nil {
			return lifeEventType, nil
		}
	}

	label := monicaLegacyActivityLabel(typeRef.Properties.Name, typeRef.Properties.TranslationKey, "Monica import")
	lifeEventType = models.ActivityType{
		ActivityCategoryID: category.ID,
		Label:              &label,
		CanBeDeleted:       true,
	}
	if translationKey := monicaTranslationKey(typeRef.Properties.TranslationKey); translationKey != "" {
		lifeEventType.LabelTranslationKey = &translationKey
	}
	if err := tx.Create(&lifeEventType).Error; err != nil {
		return models.ActivityType{}, err
	}
	return lifeEventType, nil
}

func resolveMonicaLegacyActivityCategory(tx *gorm.DB, vaultID string, categoryRef MonicaLegacyActivityCategoryRef) (models.ActivityCategory, error) {
	var category models.ActivityCategory
	for _, candidate := range monicaLegacyActivityCategoryCandidates(categoryRef) {
		if err := tx.Where("vault_id = ? AND (LOWER(label) = LOWER(?) OR LOWER(label_translation_key) = LOWER(?))", vaultID, candidate, candidate).First(&category).Error; err == nil {
			return category, nil
		}
	}
	label := monicaLegacyActivityLabel(categoryRef.Properties.Name, categoryRef.Properties.TranslationKey, "Monica import")
	category = models.ActivityCategory{VaultID: vaultID, Label: &label, CanBeDeleted: true}
	translationKey := monicaTranslationKey(categoryRef.Properties.TranslationKey)
	if translationKey == "" {
		translationKey = "monica_import"
	}
	category.LabelTranslationKey = &translationKey
	if err := tx.Create(&category).Error; err != nil {
		return models.ActivityCategory{}, err
	}
	return category, nil
}

func monicaLegacyActivityTypeCandidates(typeRef MonicaLegacyActivityTypeRef) []string {
	candidates := []string{typeRef.Properties.Name, monicaLegacyActivityLabel("", typeRef.Properties.TranslationKey, ""), typeRef.Properties.TranslationKey}
	if typeRef.Properties.TranslationKey != "" {
		candidates = append(candidates, "seed.activity_types."+typeRef.Properties.TranslationKey, "seed.life_event_types."+typeRef.Properties.TranslationKey)
	}
	return monicaNonEmptyUniqueStrings(candidates)
}

func monicaLegacyActivityCategoryCandidates(categoryRef MonicaLegacyActivityCategoryRef) []string {
	candidates := []string{categoryRef.Properties.Name, monicaLegacyActivityLabel("", categoryRef.Properties.TranslationKey, ""), categoryRef.Properties.TranslationKey}
	if categoryRef.Properties.TranslationKey != "" {
		candidates = append(candidates, "seed.activity_categories."+categoryRef.Properties.TranslationKey, "seed.life_event_categories."+categoryRef.Properties.TranslationKey)
	}
	candidates = monicaNonEmptyUniqueStrings(candidates)
	if len(candidates) == 0 {
		return []string{"Monica import", "monica_import"}
	}
	return candidates
}

func monicaNonEmptyUniqueStrings(values []string) []string {
	seen := make(map[string]struct{}, len(values))
	uniqueValues := make([]string, 0, len(values))
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value == "" {
			continue
		}
		if _, seenBefore := seen[value]; seenBefore {
			continue
		}
		seen[value] = struct{}{}
		uniqueValues = append(uniqueValues, value)
	}
	return uniqueValues
}

func monicaLegacyActivityLabel(name, translationKey, fallback string) string {
	if name = strings.TrimSpace(name); name != "" {
		return name
	}
	if translationKey = strings.TrimSpace(translationKey); translationKey != "" {
		label := strings.ReplaceAll(translationKey, "_", " ")
		return strings.ToUpper(label[:1]) + label[1:]
	}
	return fallback
}

func monicaTranslationKey(translationKey string) string {
	return strings.TrimSpace(translationKey)
}

func (s *MonicaImportService) importActivities(tx *gorm.DB, accountData []MonicaCollection, contactRaws []json.RawMessage, contactUUIDMap map[string]string, vaultID string, activityTypes map[string]string, resp *dto.MonicaImportResponse) {
	participants := make(map[string][]string)
	for _, raw := range contactRaws {
		var contact MonicaContact
		if json.Unmarshal(raw, &contact) != nil {
			continue
		}
		contactID := contactUUIDMap[contact.UUID]
		for _, activityRaw := range getCollectionByType(contact.Data, "activities") {
			var activityUUID string
			if json.Unmarshal(activityRaw, &activityUUID) == nil && activityUUID != "" && contactID != "" {
				participants[activityUUID] = append(participants[activityUUID], contactID)
			}
		}
	}
	category, err := resolveImportedActivityCategory(tx, vaultID)
	if err != nil {
		resp.Errors = append(resp.Errors, "activities: could not resolve category")
		return
	}
	for _, raw := range getCollectionByType(accountData, "activities") {
		var activity MonicaActivity
		if json.Unmarshal(raw, &activity) != nil || len(participants[activity.UUID]) == 0 {
			continue
		}
		var exists int64
		if err := tx.Model(&models.Activity{}).Where("vault_id = ? AND source_type = ? AND source_uuid = ?", vaultID, "monica_activity", activity.UUID).Count(&exists).Error; err != nil || exists > 0 {
			continue
		}
		typeName := strings.TrimSpace(activityTypes[activity.Properties.Type])
		if typeName == "" {
			typeName = "Imported activity"
		}
		var eventType models.ActivityType
		if err := tx.Where("activity_category_id = ? AND label = ?", category.ID, typeName).First(&eventType).Error; errors.Is(err, gorm.ErrRecordNotFound) {
			eventType = models.ActivityType{ActivityCategoryID: category.ID, Label: strPtrOrNil(typeName), CanBeDeleted: true}
			if tx.Create(&eventType).Error != nil {
				continue
			}
		} else if err != nil {
			continue
		}
		happenedAt := activityDateOnly(time.Now())
		if parsed, ok := parseMonicaTimestamp(activity.Properties.HappenedAt); ok {
			happenedAt = activityDateOnly(parsed)
		}
		sourceType, sourceUUID := "monica_activity", activity.UUID
		event := models.Activity{VaultID: vaultID, ActivityTypeID: &eventType.ID, Title: strings.TrimSpace(activity.Properties.Summary), Description: strPtrOrNil(activity.Properties.Description), StartDate: &happenedAt, StartPrecision: "day", EndStatus: "none", CalendarType: "gregorian", SourceType: &sourceType, SourceUUID: &sourceUUID}
		if event.Title == "" {
			event.Title = typeName
		}
		if parsed, ok := parseMonicaTimestamp(activity.CreatedAt); ok {
			event.CreatedAt, event.UpdatedAt = parsed, parsed
		}
		if parsed, ok := parseMonicaTimestamp(activity.UpdatedAt); ok {
			event.UpdatedAt = parsed
		}
		if err := CalendarWriteTransaction(tx, func(inner *gorm.DB) error {
			if err := lockContactsBelongToVault(inner, participants[activity.UUID], vaultID); err != nil {
				return err
			}
			if err := models.CreateCalendarRecord(inner, vaultID, &event); err != nil {
				return err
			}
			return replaceActivityParticipants(inner, event.ID, participants[activity.UUID])
		}); err == nil {
			resp.ImportedActivities++
		} else {
			resp.Errors = append(resp.Errors, "activity: could not import contact record")
		}
	}
}

func resolveImportedActivityCategory(tx *gorm.DB, vaultID string) (models.ActivityCategory, error) {
	const key = "system.imported_activities"
	var category models.ActivityCategory
	err := tx.Where("vault_id = ? AND label_translation_key = ?", vaultID, key).First(&category).Error
	if err == nil {
		return category, nil
	}
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		return category, err
	}
	label := "Imported activities"
	category = models.ActivityCategory{VaultID: vaultID, Label: &label, LabelTranslationKey: strPtrOrNil(key), CanBeDeleted: true}
	err = tx.Create(&category).Error
	return category, err
}

func (s *MonicaImportService) importConversationsAsNotes(
	tx *gorm.DB, mc *MonicaContact, contactID, vaultID, userID string,
	resp *dto.MonicaImportResponse,
) {
	for _, raw := range getCollectionByType(mc.Data, "conversations") {
		var mconv MonicaConversation
		if err := json.Unmarshal(raw, &mconv); err != nil {
			continue
		}

		var lines []string
		if mconv.Properties.ContactFieldType != "" {
			lines = append(lines, fmt.Sprintf("[contact_field_type: %s]", mconv.Properties.ContactFieldType))
		}
		for _, msg := range mconv.Properties.Messages {
			sender := "Contact"
			if msg.Properties.WrittenByMe {
				sender = "Me"
			}
			line := fmt.Sprintf("[%s] %s: %s", msg.Properties.WrittenAt, sender, msg.Properties.Content)
			if msg.UUID != "" {
				line += fmt.Sprintf(" (message_uuid: %s)", msg.UUID)
			}
			lines = append(lines, line)
		}
		body := strings.Join(lines, "\n")
		title := fmt.Sprintf("Conversation (%s)", mconv.Properties.HappenedAt)
		sourceType := "monica_conversation"
		sourceUUID := mconv.UUID
		var happenedAt *time.Time
		if t, ok := parseMonicaTimestamp(mconv.Properties.HappenedAt); ok {
			happenedAt = &t
		}

		note := models.Note{
			ContactID:  contactID,
			VaultID:    vaultID,
			Title:      strPtrOrNil(title),
			Body:       body,
			AuthorID:   &userID,
			SourceType: &sourceType,
			SourceUUID: &sourceUUID,
			HappenedAt: happenedAt,
		}
		if t, ok := parseMonicaTimestamp(mconv.CreatedAt); ok {
			note.CreatedAt = t
			note.UpdatedAt = t
		}
		if t, ok := parseMonicaTimestamp(mconv.UpdatedAt); ok {
			note.UpdatedAt = t
		}
		if err := createMonicaContactRecord(tx, &note, contactID, vaultID, "note", resp); err == nil {
			s.recordImportedNote(&note, resp)
		}
	}
}

func slugify(name string) string {
	return strings.ToLower(strings.ReplaceAll(strings.TrimSpace(name), " ", "-"))
}

// monicaRelationshipTypeAliases maps Monica 4.x relationship type strings
// (kebab/snake form, see Monica's RelationshipType seeder) to the Bonds
// seed translation keys defined in seed_account.go. Anything not listed
// here falls back to a direct localized-name match.
var monicaRelationshipTypeAliases = map[string]string{
	"sibling":           "seed.relationship_types.brother_sister",
	"siblings":          "seed.relationship_types.brother_sister",
	"brother":           "seed.relationship_types.brother_sister",
	"sister":            "seed.relationship_types.brother_sister",
	"partner":           "seed.relationship_types.significant_other",
	"significant_other": "seed.relationship_types.significant_other",
	"significant-other": "seed.relationship_types.significant_other",
	"parent":            "seed.relationship_types.parent",
	"child":             "seed.relationship_types.child",
	"grandparent":       "seed.relationship_types.grand_parent",
	"grand_parent":      "seed.relationship_types.grand_parent",
	"grandchild":        "seed.relationship_types.grand_child",
	"grand_child":       "seed.relationship_types.grand_child",
	"uncle":             "seed.relationship_types.uncle_aunt",
	"aunt":              "seed.relationship_types.uncle_aunt",
	"uncle_aunt":        "seed.relationship_types.uncle_aunt",
	"nephew":            "seed.relationship_types.nephew_niece",
	"niece":             "seed.relationship_types.nephew_niece",
	"nephew_niece":      "seed.relationship_types.nephew_niece",
	"cousin":            "seed.relationship_types.cousin",
	"godparent":         "seed.relationship_types.godparent",
	"godchild":          "seed.relationship_types.godchild",
	"friend":            "seed.relationship_types.friend",
	"bestfriend":        "seed.relationship_types.best_friend",
	"best-friend":       "seed.relationship_types.best_friend",
	"best_friend":       "seed.relationship_types.best_friend",
	"colleague":         "seed.relationship_types.colleague",
	"boss":              "seed.relationship_types.boss",
	"subordinate":       "seed.relationship_types.subordinate",
	"mentor":            "seed.relationship_types.mentor",
	"protege":           "seed.relationship_types.protege",
	"spouse":            "seed.relationship_types.spouse",
	"date":              "seed.relationship_types.date",
	"lover":             "seed.relationship_types.lover",
	"in_love_with":      "seed.relationship_types.in_love_with",
	"loved_by":          "seed.relationship_types.loved_by",
	"ex":                "seed.relationship_types.ex_boyfriend",
	"ex_boyfriend":      "seed.relationship_types.ex_boyfriend",
	"ex_girlfriend":     "seed.relationship_types.ex_boyfriend",
}

func monicaRelationshipNameCandidates(monicaType string) []string {
	normalized := strings.ToLower(strings.TrimSpace(monicaType))
	candidates := []string{normalized}
	if alias, ok := monicaRelationshipTypeAliases[normalized]; ok {
		candidates = append(candidates, alias)
	}
	if dashed := strings.ReplaceAll(normalized, "_", "-"); dashed != normalized {
		candidates = append(candidates, dashed)
		if alias, ok := monicaRelationshipTypeAliases[dashed]; ok {
			candidates = append(candidates, alias)
		}
	}
	if underscored := strings.ReplaceAll(normalized, "-", "_"); underscored != normalized {
		candidates = append(candidates, underscored)
		if alias, ok := monicaRelationshipTypeAliases[underscored]; ok {
			candidates = append(candidates, alias)
		}
	}
	return candidates
}

func buildGenderMap(refs []MonicaGenderRef) map[string]MonicaGenderRef {
	m := make(map[string]MonicaGenderRef, len(refs))
	for _, r := range refs {
		m[r.UUID] = r
	}
	return m
}

// monicaTypeToKey maps Monica's canonical gender type codes to the Bonds
// seeded gender translation keys, used as a locale-independent fallback.
var monicaTypeToKey = map[string]string{
	"M": "seed.genders.male",
	"F": "seed.genders.female",
	"O": "seed.genders.other",
}

func buildFieldTypeMap(refs []MonicaContactFieldTypeRef) map[string]MonicaContactFieldTypeRef {
	m := make(map[string]MonicaContactFieldTypeRef, len(refs))
	for _, r := range refs {
		m[r.UUID] = r
	}
	return m
}

func buildLegacyActivityTypeMap(refs []MonicaLegacyActivityTypeRef) map[string]MonicaLegacyActivityTypeRef {
	m := make(map[string]MonicaLegacyActivityTypeRef, len(refs))
	for _, r := range refs {
		m[r.UUID] = r
	}
	return m
}

func buildLegacyActivityCategoryMap(refs []MonicaLegacyActivityCategoryRef) map[string]MonicaLegacyActivityCategoryRef {
	m := make(map[string]MonicaLegacyActivityCategoryRef, len(refs))
	for _, r := range refs {
		m[r.UUID] = r
	}
	return m
}

func buildActivityTypeMap(refs []MonicaActivityTypeRef) map[string]string {
	m := make(map[string]string, len(refs))
	for _, r := range refs {
		m[r.UUID] = r.Properties.Name
	}
	return m
}

// MIME 白名单 — 仅允许安全的文件类型导入
var monicaImportAllowedMimeTypes = map[string]string{
	"image/jpeg":      ".jpg",
	"image/png":       ".png",
	"image/gif":       ".gif",
	"image/webp":      ".webp",
	"application/pdf": ".pdf",
}

func (s *MonicaImportService) importPhotos(
	accountData []MonicaCollection,
	contactUUIDMap map[string]string,
	vaultID string,
	resp *dto.MonicaImportResponse,
) {
	photoFileMap := make(map[string]uint)

	for _, raw := range getCollectionByType(accountData, "photos") {
		var mp MonicaPhoto
		if err := json.Unmarshal(raw, &mp); err != nil {
			continue
		}

		fileID, err := s.saveBase64File(
			mp.Properties.DataURL, mp.Properties.OriginalFilename,
			mp.Properties.MimeType, mp.Properties.Filesize, vaultID, "photo",
		)
		if err != nil {
			resp.Errors = append(resp.Errors, fmt.Sprintf("photo %s: %v", mp.UUID, err))
			continue
		}
		photoFileMap[mp.UUID] = fileID
		resp.ImportedPhotos++
	}

	for _, raw := range getCollectionByType(accountData, "contacts") {
		var mc MonicaContact
		if err := json.Unmarshal(raw, &mc); err != nil {
			continue
		}
		contactID, ok := contactUUIDMap[mc.UUID]
		if !ok {
			continue
		}

		// contact.data[type="photos"] values 是 UUID string 数组
		photoUUIDs := getCollectionByType(mc.Data, "photos")
		for i, puRaw := range photoUUIDs {
			var photoUUID string
			if err := json.Unmarshal(puRaw, &photoUUID); err != nil {
				continue
			}

			fileID, ok := photoFileMap[photoUUID]
			if !ok {
				continue
			}

			fileType := "photo"
			isAvatar := mc.Properties.Avatar != nil && mc.Properties.Avatar.HasAvatar &&
				mc.Properties.Avatar.AvatarSource == "photo" && mc.Properties.Avatar.AvatarPhotoUUID == photoUUID
			if isAvatar || (i == 0 && (mc.Properties.Avatar == nil || mc.Properties.Avatar.AvatarPhotoUUID == "")) {
				fileType = "avatar"
			}
			if err := s.attachImportedFile(fileID, contactID, vaultID, fileType); err != nil {
				resp.Errors = append(resp.Errors, "photo: could not attach to contact; file remains in vault files")
			}

		}
	}
}

func (s *MonicaImportService) importDocuments(
	accountData []MonicaCollection,
	contactUUIDMap map[string]string,
	vaultID string,
	resp *dto.MonicaImportResponse,
) {
	docFileMap := make(map[string]uint)

	for _, raw := range getCollectionByType(accountData, "documents") {
		var md MonicaDocument
		if err := json.Unmarshal(raw, &md); err != nil {
			continue
		}

		fileID, err := s.saveBase64File(
			md.Properties.DataURL, md.Properties.OriginalFilename,
			md.Properties.MimeType, md.Properties.Filesize, vaultID, "document",
		)
		if err != nil {
			resp.Errors = append(resp.Errors, fmt.Sprintf("document %s: %v", md.UUID, err))
			continue
		}
		docFileMap[md.UUID] = fileID
		resp.ImportedDocuments++
	}

	for _, raw := range getCollectionByType(accountData, "contacts") {
		var mc MonicaContact
		if err := json.Unmarshal(raw, &mc); err != nil {
			continue
		}
		contactID, ok := contactUUIDMap[mc.UUID]
		if !ok {
			continue
		}

		for _, duRaw := range getCollectionByType(mc.Data, "documents") {
			var docUUID string
			if err := json.Unmarshal(duRaw, &docUUID); err != nil {
				continue
			}

			fileID, ok := docFileMap[docUUID]
			if !ok {
				continue
			}

			if err := s.attachImportedFile(fileID, contactID, vaultID, "document"); err != nil {
				resp.Errors = append(resp.Errors, "document: could not attach to contact; file remains in vault files")
			}

		}
	}
}

func (s *MonicaImportService) saveBase64File(
	dataURL, originalFilename, mimeType string, filesize int, vaultID, fileType string,
) (uint, error) {
	if dataURL == "" {
		return 0, fmt.Errorf("empty dataUrl")
	}

	// 解析 data:{mime};base64,{payload}
	parts := strings.SplitN(dataURL, ",", 2)
	if len(parts) != 2 {
		return 0, fmt.Errorf("invalid dataUrl format")
	}

	decoded, err := base64.StdEncoding.DecodeString(parts[1])
	if err != nil {
		return 0, fmt.Errorf("base64 decode failed: %w", err)
	}

	_, ok := monicaImportAllowedMimeTypes[mimeType]
	if !ok {
		return 0, fmt.Errorf("unsupported mime type: %s", mimeType)
	}

	// Keep the same canonical layout used by VaultFileService.Upload.
	if err := os.MkdirAll(s.UploadDir, 0o755); err != nil {
		return 0, fmt.Errorf("create dir: %w", err)
	}

	fileUUID := uuid.New().String()
	fileName := fileUUID
	filePath := filepath.Join(s.UploadDir, fileName)
	if err := os.WriteFile(filePath, decoded, 0644); err != nil {
		return 0, fmt.Errorf("write file: %w", err)
	}

	name := originalFilename
	if name == "" {
		name = fileName
	}
	size := filesize
	if size == 0 {
		size = len(decoded)
	}

	file := models.File{
		VaultID:  vaultID,
		UUID:     fileUUID,
		Name:     name,
		MimeType: mimeType,
		Size:     size,
		Type:     fileType,
	}
	if err := s.DB.Create(&file).Error; err != nil {
		os.Remove(filePath)
		return 0, fmt.Errorf("create file record: %w", err)
	}
	return file.ID, nil
}

// ==== Top-level structs ====

type MonicaExport struct {
	Version    string        `json:"version"`
	AppVersion string        `json:"app_version"`
	ExportDate string        `json:"export_date"`
	URL        string        `json:"url"`
	ExportedBy string        `json:"exported_by"`
	Account    MonicaAccount `json:"account"`
}

type MonicaAccount struct {
	UUID       string                  `json:"uuid"`
	CreatedAt  string                  `json:"created_at"`
	UpdatedAt  string                  `json:"updated_at"`
	Data       []MonicaCollection      `json:"data"`
	Properties MonicaAccountProperties `json:"properties"`
	Instance   MonicaInstance          `json:"instance"`
}

type MonicaCollection struct {
	Count  int               `json:"count"`
	Type   string            `json:"type"`
	Values []json.RawMessage `json:"values"`
}

type MonicaAccountProperties struct {
	DefaultGender string `json:"default_gender"`
	// journal_entries, modules, reminder_rules, audit_logs 收到忽略
}

type MonicaInstance struct {
	Genders                  []MonicaGenderRef                 `json:"genders"`
	ContactFieldTypes        []MonicaContactFieldTypeRef       `json:"contact_field_types"`
	ActivityTypes            []MonicaActivityTypeRef           `json:"activity_types"`
	ActivityTypeCategories   []MonicaActivityTypeRef           `json:"activity_type_categories"`
	LegacyActivityTypes      []MonicaLegacyActivityTypeRef     `json:"life_event_types"`
	LegacyActivityCategories []MonicaLegacyActivityCategoryRef `json:"life_event_categories"`
}

// ==== Instance reference structs ====

type MonicaGenderRef struct {
	UUID       string `json:"uuid"`
	Properties struct {
		Name string `json:"name"`
		Type string `json:"type"`
	} `json:"properties"`
}

type MonicaContactFieldTypeRef struct {
	UUID       string `json:"uuid"`
	Properties struct {
		Name     string `json:"name"`
		Protocol string `json:"protocol"`
		Type     string `json:"type"`
	} `json:"properties"`
}

type MonicaLegacyActivityTypeRef struct {
	UUID       string `json:"uuid"`
	Properties struct {
		Name           string `json:"name"`
		TranslationKey string `json:"translation_key"`
		Category       string `json:"category"`
	} `json:"properties"`
}

type MonicaActivityTypeRef struct {
	UUID       string `json:"uuid"`
	Properties struct {
		Name           string `json:"name"`
		TranslationKey string `json:"translation_key"`
		Category       string `json:"category"`
	} `json:"properties"`
}

type MonicaLegacyActivityCategoryRef struct {
	UUID       string `json:"uuid"`
	Properties struct {
		Name           string `json:"name"`
		TranslationKey string `json:"translation_key"`
	} `json:"properties"`
}

// ==== Contact entity ====

type MonicaContact struct {
	UUID       string             `json:"uuid"`
	CreatedAt  string             `json:"created_at"`
	UpdatedAt  string             `json:"updated_at"`
	Properties MonicaContactProps `json:"properties"`
	Data       []MonicaCollection `json:"data"`
}

type MonicaContactProps struct {
	FirstName              string             `json:"first_name"`
	MiddleName             string             `json:"middle_name"`
	LastName               string             `json:"last_name"`
	Nickname               string             `json:"nickname"`
	Description            string             `json:"description"`
	IsStarred              bool               `json:"is_starred"`
	IsPartial              bool               `json:"is_partial"`
	IsActive               bool               `json:"is_active"`
	IsDead                 bool               `json:"is_dead"`
	NumberOfViews          int                `json:"number_of_views"`
	Job                    string             `json:"job"`
	Company                string             `json:"company"`
	FoodPreferences        string             `json:"food_preferences"`
	LastTalkedTo           string             `json:"last_talked_to"`
	Gender                 string             `json:"gender"`
	Tags                   []string           `json:"tags"`
	Birthdate              *MonicaSpecialDate `json:"birthdate"`
	DeceasedDate           *MonicaSpecialDate `json:"deceased_date"`
	FirstMetDate           *MonicaSpecialDate `json:"first_met_date"`
	FirstMetThrough        string             `json:"first_met_through"`
	StayInTouchFrequency   int                `json:"stay_in_touch_frequency"`
	StayInTouchTriggerDate string             `json:"stay_in_touch_trigger_date"`
	LastConsultedAt        string             `json:"last_consulted_at"`
	Avatar                 *MonicaAvatar      `json:"avatar"`
}

type MonicaSpecialDate struct {
	UUID          string `json:"uuid"`
	IsAgeBased    bool   `json:"is_age_based"`
	IsYearUnknown bool   `json:"is_year_unknown"`
	Date          string `json:"date"`
}

func (sd *MonicaSpecialDate) UnmarshalJSON(data []byte) error {
	if strings.TrimSpace(string(data)) == "null" {
		return nil
	}

	var date string
	if err := json.Unmarshal(data, &date); err == nil {
		sd.Date = date
		return nil
	}

	type monicaSpecialDate MonicaSpecialDate
	var parsed monicaSpecialDate
	if err := json.Unmarshal(data, &parsed); err != nil {
		return errors.New("unsupported Monica special date shape")
	}
	*sd = MonicaSpecialDate(parsed)
	return nil
}

func (sd *MonicaSpecialDate) ParsedDate() (time.Time, bool) {
	if sd == nil || !dto.ValidFirstMeetingOffset(sd.Date) {
		return time.Time{}, false
	}
	return parseMonicaTimestamp(sd.Date)
}

type MonicaAvatar struct {
	AvatarSource    string `json:"avatar_source"`
	AvatarPhotoUUID string `json:"avatar_photo"`
	HasAvatar       bool   `json:"has_avatar"`
}

// ==== Sub-resource entity structs ====

type MonicaNote struct {
	UUID       string `json:"uuid"`
	CreatedAt  string `json:"created_at"`
	UpdatedAt  string `json:"updated_at"`
	Properties struct {
		Body       string `json:"body"`
		IsFavorite bool   `json:"is_favorite"`
	} `json:"properties"`
}

type MonicaCall struct {
	UUID       string `json:"uuid"`
	CreatedAt  string `json:"created_at"`
	UpdatedAt  string `json:"updated_at"`
	Properties struct {
		CalledAt      string   `json:"called_at"`
		Content       string   `json:"content"`
		ContactCalled bool     `json:"contact_called"`
		Emotions      []string `json:"emotions"`
	} `json:"properties"`
}

type MonicaTask struct {
	UUID       string `json:"uuid"`
	CreatedAt  string `json:"created_at"`
	UpdatedAt  string `json:"updated_at"`
	Properties struct {
		Title       string `json:"title"`
		Description string `json:"description"`
		Completed   bool   `json:"completed"`
		CompletedAt string `json:"completed_at"`
	} `json:"properties"`
}

type MonicaReminder struct {
	UUID       string `json:"uuid"`
	CreatedAt  string `json:"created_at"`
	UpdatedAt  string `json:"updated_at"`
	Properties struct {
		InitialDate     string `json:"initial_date"`
		Title           string `json:"title"`
		Description     string `json:"description"`
		FrequencyType   string `json:"frequency_type"`
		FrequencyNumber int    `json:"frequency_number"`
		Inactive        bool   `json:"inactive"`
	} `json:"properties"`
}

type MonicaAddress struct {
	UUID       string `json:"uuid"`
	CreatedAt  string `json:"created_at"`
	UpdatedAt  string `json:"updated_at"`
	Properties struct {
		Name       string  `json:"name"`
		Street     string  `json:"street"`
		City       string  `json:"city"`
		Province   string  `json:"province"`
		PostalCode string  `json:"postal_code"`
		Latitude   float64 `json:"latitude"`
		Longitude  float64 `json:"longitude"`
		Country    string  `json:"country"`
	} `json:"properties"`
}

type MonicaGift struct {
	UUID       string `json:"uuid"`
	CreatedAt  string `json:"created_at"`
	UpdatedAt  string `json:"updated_at"`
	Properties struct {
		Name      string   `json:"name"`
		Comment   string   `json:"comment"`
		URL       string   `json:"url"`
		Amount    float64  `json:"amount"`
		Status    string   `json:"status"`
		Date      string   `json:"date"`
		Recipient string   `json:"recipient"`
		Photos    []string `json:"photos"`
	} `json:"properties"`
}

type MonicaDebt struct {
	UUID       string `json:"uuid"`
	CreatedAt  string `json:"created_at"`
	UpdatedAt  string `json:"updated_at"`
	Properties struct {
		Amount   float64 `json:"amount"`
		Currency string  `json:"currency"`
		Status   string  `json:"status"`
		InDebt   bool    `json:"in_debt"`
	} `json:"properties"`
}

type MonicaContactField struct {
	UUID       string `json:"uuid"`
	CreatedAt  string `json:"created_at"`
	UpdatedAt  string `json:"updated_at"`
	Properties struct {
		Data string `json:"data"`
		Type string `json:"type"` // Monica ContactFieldType UUID
	} `json:"properties"`
}

type MonicaPet struct {
	UUID       string `json:"uuid"`
	CreatedAt  string `json:"created_at"`
	UpdatedAt  string `json:"updated_at"`
	Properties struct {
		Name     string `json:"name"`
		Category string `json:"category"` // category name string, NOT UUID
	} `json:"properties"`
}

type MonicaLegacyActivity struct {
	UUID       string `json:"uuid"`
	CreatedAt  string `json:"created_at"`
	UpdatedAt  string `json:"updated_at"`
	Properties struct {
		Name       string `json:"name"`
		Note       string `json:"note"`
		HappenedAt string `json:"happened_at"`
		Type       string `json:"type"` // Monica legacy activity-type UUID
	} `json:"properties"`
}

type MonicaConversation struct {
	UUID       string `json:"uuid"`
	CreatedAt  string `json:"created_at"`
	UpdatedAt  string `json:"updated_at"`
	Properties struct {
		HappenedAt       string          `json:"happened_at"`
		ContactFieldType string          `json:"contact_field_type"`
		Messages         []MonicaMessage `json:"messages"`
	} `json:"properties"`
}

type MonicaMessage struct {
	UUID       string `json:"uuid"`
	CreatedAt  string `json:"created_at"`
	UpdatedAt  string `json:"updated_at"`
	Properties struct {
		Content     string `json:"content"`
		WrittenAt   string `json:"written_at"`
		WrittenByMe bool   `json:"written_by_me"`
	} `json:"properties"`
}

type MonicaActivity struct {
	UUID       string `json:"uuid"`
	CreatedAt  string `json:"created_at"`
	UpdatedAt  string `json:"updated_at"`
	Properties struct {
		Summary     string `json:"summary"`
		Description string `json:"description"`
		HappenedAt  string `json:"happened_at"`
		Type        string `json:"type"` // Monica ActivityType UUID
	} `json:"properties"`
}

type MonicaRelationship struct {
	UUID       string `json:"uuid"`
	CreatedAt  string `json:"created_at"`
	UpdatedAt  string `json:"updated_at"`
	Properties struct {
		Type      string `json:"type"`       // relationship type name e.g. "partner"
		ContactIs string `json:"contact_is"` // contact UUID
		OfContact string `json:"of_contact"` // contact UUID
	} `json:"properties"`
}

type MonicaPhoto struct {
	UUID       string `json:"uuid"`
	CreatedAt  string `json:"created_at"`
	UpdatedAt  string `json:"updated_at"`
	Properties struct {
		OriginalFilename string `json:"original_filename"`
		Filesize         int    `json:"filesize"`
		MimeType         string `json:"mime_type"`
		DataURL          string `json:"dataUrl"`
	} `json:"properties"`
}

type MonicaDocument struct {
	UUID       string `json:"uuid"`
	CreatedAt  string `json:"created_at"`
	UpdatedAt  string `json:"updated_at"`
	Properties struct {
		OriginalFilename string `json:"original_filename"`
		Filesize         int    `json:"filesize"`
		Type             string `json:"type"`
		MimeType         string `json:"mime_type"`
		DataURL          string `json:"dataUrl"`
	} `json:"properties"`
}

// Import resolves IDs in an earlier phase, so each later write must recheck the
// live owner. Keep failures per record and report them instead of counting hidden
// rows as successful imports or rolling back unrelated valid imported records.
func createMonicaContactRecord(db *gorm.DB, record any, contactID, vaultID, kind string, response *dto.MonicaImportResponse) error {
	err := createContactRecord(db, record, contactID, vaultID)
	if err != nil {
		response.Errors = append(response.Errors, kind+": could not import contact record")
	}
	return err
}

func (s *MonicaImportService) attachImportedFile(fileID uint, contactID, vaultID, fileType string) error {
	return s.DB.Transaction(func(tx *gorm.DB) error {
		if err := lockContactsBelongToVault(tx, []string{contactID}, vaultID); err != nil {
			return err
		}
		if err := tx.Model(&models.File{}).Where("id = ? AND vault_id = ?", fileID, vaultID).Updates(map[string]any{"ufileable_id": contactID, "fileable_type": "Contact", "type": fileType}).Error; err != nil {
			return err
		}
		if fileType == "avatar" {
			return tx.Model(&models.Contact{}).Where("id = ?", contactID).Update("file_id", fileID).Error
		}
		return nil
	})
}
