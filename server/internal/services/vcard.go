package services

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"maps"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/emersion/go-vcard"
	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

var ErrVCardInvalidData = errors.New("invalid vcard data")

type VCardService struct {
	db             *gorm.DB
	davPushService *DavPushService
	searchService  *SearchService
}

func NewVCardService(db *gorm.DB) *VCardService {
	return &VCardService{db: db}
}

func (s *VCardService) ExportContactToVCard(contactID, vaultID string) (vcard.Card, error) {
	contact, err := s.loadContactForVCard(contactID, vaultID)
	if err != nil {
		return nil, err
	}
	return BuildContactVCard(contact), nil
}

func (s *VCardService) ExportContact(contactID string, vaultID string) ([]byte, error) {
	contact, err := s.loadContactForVCard(contactID, vaultID)
	if err != nil {
		return nil, err
	}
	card := BuildContactVCard(contact)

	var buf bytes.Buffer
	enc := vcard.NewEncoder(&buf)
	if err := enc.Encode(card); err != nil {
		return nil, fmt.Errorf("failed to encode vcard: %w", err)
	}
	return buf.Bytes(), nil
}

func (s *VCardService) ExportVault(vaultID string) ([]byte, error) {
	var contacts []models.Contact
	// Archived contacts are intentionally omitted from a full Vault export.
	if err := ReadCalendarSnapshot(s.db, func(tx *gorm.DB) error {
		return preloadContactVCardRelations(tx).Where("vault_id = ? AND listed = ?", vaultID, true).Find(&contacts).Error
	}); err != nil {
		return nil, err
	}

	var buf bytes.Buffer
	enc := vcard.NewEncoder(&buf)

	for _, contact := range contacts {
		card := BuildContactVCard(&contact)
		if err := enc.Encode(card); err != nil {
			return nil, fmt.Errorf("failed to encode vcard for contact %s: %w", contact.ID, err)
		}
	}

	return buf.Bytes(), nil
}

func (s *VCardService) loadContactForVCard(contactID, vaultID string) (*models.Contact, error) {
	var contact models.Contact
	if err := ReadCalendarSnapshot(s.db, func(tx *gorm.DB) error {
		return preloadContactVCardRelations(tx).
			Where("id = ? AND vault_id = ?", contactID, vaultID).
			First(&contact).Error
	}); err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrContactNotFound
		}
		return nil, err
	}
	return &contact, nil
}

func preloadContactVCardRelations(db *gorm.DB) *gorm.DB {
	return preloadVCardDetails(db).Preload("Addresses")
}

// Reconciliation loads addresses separately under the association locks.
func preloadVCardDetails(db *gorm.DB) *gorm.DB {
	return db.Preload("ContactInformations.ContactInformationType").
		Preload("ImportantDates.ContactImportantDateType").
		Preload("Company").
		Preload("ContactCompanies", func(db *gorm.DB) *gorm.DB { return db.Order("id ASC") }).
		Preload("ContactCompanies.Company").
		Preload("File")
}

func (s *VCardService) SetSearchService(index *SearchService) {
	s.searchService = index
}

func (s *VCardService) SetDavPushService(push *DavPushService) {
	s.davPushService = push
}

func (s *VCardService) ImportVCard(vaultID, userID string, data io.Reader) (*dto.VCardImportResponse, error) {
	dec := vcard.NewDecoder(data)
	formatter, err := newContactNameFormatter(s.db, userID)
	if err != nil {
		return nil, err
	}

	var imported []dto.ContactResponse
	var skippedCount int
	var importErrors []string
	var publication DavPublication

	err = CalendarWriteTransaction(s.db, func(tx *gorm.DB) error {
		var vault models.Vault
		if err := tx.First(&vault, "id = ?", vaultID).Error; err != nil {
			return fmt.Errorf("vault not found: %w", err)
		}
		accountID := vault.AccountID
		if err := publication.LockBooks(tx, s.davPushService, vaultID); err != nil {
			return err
		}

		for {
			card, err := dec.DecodeImport()
			if err == io.EOF {
				break
			}
			if err != nil {
				// A failed input may have more cards. Roll back the staged
				// contacts and publications instead of reporting a partial import.
				var readErr *vcard.ReadError
				if errors.As(err, &readErr) {
					return err
				}
				// Invalid TEL and BDAY values abort the import transaction even
				// when detected before vcardInformationValue or parseVCardBirthday.
				var invalid *vcard.ValueError
				if errors.As(err, &invalid) && (invalid.Property == vcard.FieldTelephone || invalid.Property == vcard.FieldBirthday) {
					return ErrVCardInvalidData
				}
				skippedCount++
				importErrors = append(importErrors, fmt.Sprintf("decode error: %v", err))
				continue
			}

			if versions := card[vcard.FieldVersion]; len(versions) > 1 || len(versions) == 1 && (versions[0].Group != "" || len(versions[0].Params) != 0) {
				skippedCount++
				importErrors = append(importErrors, "decode error: ambiguous vCard version")
				continue
			}
			// Only file import may omit a single unrepresentable optional birthday.
			if _, _, _, err := parseVCardBirthday(card); err == errUnsupportedBirthday || err == errUnparsedBirthday {
				delete(card, vcard.FieldBirthday)
			}
			nameComponents := ContactNameFromVCard(card, nil)
			nickname := card.Value(vcard.FieldNickname)

			title := card.Value(vcard.FieldTitle)

			now := time.Now()
			contact := models.Contact{
				VaultID:       vaultID,
				NameLists:     nameComponents.Field.ListSeparators(),
				FirstName:     strPtrOrNil(nameComponents.GivenName),
				LastName:      strPtrOrNil(nameComponents.FamilyName),
				MiddleName:    strPtrOrNil(nameComponents.AdditionalName),
				Prefix:        strPtrOrNil(nameComponents.HonorificPrefix),
				Suffix:        strPtrOrNil(nameComponents.HonorificSuffix),
				Nickname:      strPtrOrNil(nickname),
				JobPosition:   strPtrOrNil(title),
				LastUpdatedAt: &now,
			}
			if err := tx.Create(&contact).Error; err != nil {
				return err
			}

			cvu := models.ContactVaultUser{
				ContactID: contact.ID,
				UserID:    userID,
				VaultID:   vaultID,
			}
			if err := tx.Create(&cvu).Error; err != nil {
				return err
			}

			if err := ImportContactVCardFields(tx, card, contact.ID, vaultID, accountID); err != nil {
				return err
			}
			if err := tx.Preload("FirstMetThrough", "vault_id = ?", vaultID).First(&contact, "id = ?", contact.ID).Error; err != nil {
				return err
			}

			resp, err := toContactResponse(&contact, false, formatter)
			if err != nil {
				return err
			}
			// Only local file imports originate changes. The shared field
			// decoder is also used for incoming subscription cards.
			if err := publication.queueChangedDates(tx, contact.ID, davCardDates{}); err != nil {
				return err
			}
			imported = append(imported, resp)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	publication.PublishAsync()
	if s.searchService != nil {
		ids := make([]string, len(imported))
		for i := range imported {
			ids[i] = imported[i].ID
		}
		s.searchService.RefreshContacts(ids...)
	}
	return &dto.VCardImportResponse{
		ImportedCount: len(imported),
		SkippedCount:  skippedCount,
		Errors:        importErrors,
		Contacts:      imported,
	}, nil
}

// The decoder removes ENCODING after decoding legacy quoted-printable,
// but retains validated base64 and newer quoted-printable as wire text.
// Neither can be used verbatim as a phone number or a birthday.
func vcardTextDecoded(field *vcard.Field) bool {
	enc, declared := field.Params["ENCODING"]
	return !declared || len(enc) == 1 && (strings.EqualFold(enc[0], "7bit") || strings.EqualFold(enc[0], "8bit"))
}

// ImportContactVCardFields parses the shared ORG, TEL, EMAIL, ADR and BDAY projection.
// Callers must use their contact transaction so invalid fields cannot partially commit.
func ImportContactVCardFields(tx *gorm.DB, card vcard.Card, contactID, vaultID, accountID string) error {
	if err := reconcileVCardOrganization(tx, card, contactID, vaultID, false); err != nil {
		return err
	}
	// TEL → ContactInformation
	if fields := card[vcard.FieldTelephone]; len(fields) > 0 {
		var phoneType models.ContactInformationType
		if err := tx.Where("account_id = ? AND type = ?", accountID, "phone").First(&phoneType).Error; err == nil {
			for _, f := range fields {
				value, err := vcardInformationValue(f, "phone")
				if err != nil {
					return err
				}
				if value == "" {
					continue
				}
				kind, preferred := vcardInformationMetadata(f, "phone")
				ci := models.ContactInformation{
					Kind: strPtrOrNil(kind), Pref: preferred,
					ContactID: contactID,
					TypeID:    phoneType.ID,
					Data:      value,
				}
				if err := tx.Create(&ci).Error; err != nil {
					return err
				}
				if !preferred {
					if err := tx.Model(&ci).Update("pref", false).Error; err != nil {
						return err
					}
				}
			}
		}
	}

	// EMAIL → ContactInformation
	if fields := card[vcard.FieldEmail]; len(fields) > 0 {
		var emailType models.ContactInformationType
		if err := tx.Where("account_id = ? AND type = ?", accountID, "email").First(&emailType).Error; err == nil {
			for _, f := range fields {
				if f.Value == "" {
					continue
				}
				kind, preferred := vcardInformationMetadata(f, "email")
				ci := models.ContactInformation{
					Kind: strPtrOrNil(kind), Pref: preferred,
					ContactID: contactID,
					TypeID:    emailType.ID,
					Data:      f.Value,
				}
				if err := tx.Create(&ci).Error; err != nil {
					return err
				}
				if !preferred {
					if err := tx.Model(&ci).Update("pref", false).Error; err != nil {
						return err
					}
				}
			}
		}
	}

	// ADR → Address + ContactAddress
	if addrs := card.Addresses(); len(addrs) > 0 {
		for _, addr := range addrs {
			if addr.StreetAddress == "" && addr.Locality == "" && addr.Region == "" && addr.PostalCode == "" && addr.Country == "" {
				continue
			}
			a := models.Address{
				VaultID:        vaultID,
				ComponentLists: addressLists(addr),
				Line1:          strPtrOrNil(addr.StreetAddress),
				City:           strPtrOrNil(addr.Locality),
				Province:       strPtrOrNil(addr.Region),
				PostalCode:     strPtrOrNil(addr.PostalCode),
				Country:        strPtrOrNil(addr.Country),
			}
			if err := tx.Create(&a).Error; err != nil {
				return err
			}
			ca := models.ContactAddress{
				ContactID: contactID,
				AddressID: a.ID,
			}
			if err := tx.Create(&ca).Error; err != nil {
				return err
			}
		}
	}

	// BDAY → ContactImportantDate
	year, month, day, birthdayErr := parseVCardBirthday(card)
	if birthdayErr != nil {
		return birthdayErr
	}
	if month > 0 && day > 0 {
		var bdayType models.ContactImportantDateType
		if err := tx.Where("vault_id = ? AND internal_type = ?", vaultID, "birthdate").First(&bdayType).Error; err != nil {
			return err
		}
		cid := models.ContactImportantDate{
			ContactID:                  contactID,
			ContactImportantDateTypeID: &bdayType.ID,
			Label:                      "Birthdate",
			Day:                        &day,
			Month:                      &month,
			IsYearUnknown:              year == 0,
			DatePrecision:              importantDatePrecisionMonthDay,
		}
		if year > 0 {
			cid.Year = &year
			cid.DatePrecision = importantDatePrecisionFull
		}
		if err := models.CreateCalendarRecord(tx, vaultID, &cid); err != nil {
			return err
		}
	}

	return nil
}

// parseBirthdayString parses vCard BDAY formats: "19900115", "1990-01-15", "--0115" (no year)
func parseBirthdayString(bday string) (year, month, day int) {
	bday = strings.TrimSpace(bday)
	for _, layout := range []string{"2006-01-02", "20060102"} {
		if date, err := time.Parse(layout, bday); err == nil && ValidCalendarYear(date.Year()) {
			return date.Year(), int(date.Month()), date.Day()
		}
	}
	if strings.HasPrefix(bday, "--") {
		for _, layout := range []string{"20060102", "200601-02"} {
			if date, err := time.Parse(layout, "2000"+bday[2:]); err == nil {
				return 0, int(date.Month()), date.Day()
			}
		}
	}
	return 0, 0, 0
}

const unnamedContactDisplay = "Unknown"

// ContactFieldsWithoutDisplayFallback separates our required FN display fallback from the
// persisted name on peer cards and device echoes of our empty structured N.
// Keep the original card intact for revision comparisons.
func ContactFieldsWithoutDisplayFallback(card vcard.Card) vcard.Card {
	if card.Value(vcard.FieldName) == ";;;;" && card.Value(vcard.FieldFormattedName) == unnamedContactDisplay {
		card = maps.Clone(card)
		delete(card, vcard.FieldFormattedName)
	}
	return card
}

// BuildContactVCard builds the canonical vCard 4.0 representation for a contact.
func BuildContactVCard(contact *models.Contact) vcard.Card {
	card := make(vcard.Card)
	card.SetValue(vcard.FieldVersion, "4.0")
	card.SetKind(vcard.KindIndividual)

	firstName := ptrToStr(contact.FirstName)
	lastName := ptrToStr(contact.LastName)
	middleName := ptrToStr(contact.MiddleName)
	prefix := ptrToStr(contact.Prefix)
	suffix := ptrToStr(contact.Suffix)

	card.SetName(&vcard.Name{
		FamilyName:      lastName,
		GivenName:       firstName,
		AdditionalName:  middleName,
		HonorificPrefix: prefix,
		HonorificSuffix: suffix,
	})
	if len(contact.NameLists) > 0 {
		card.Get(vcard.FieldName).SetListSeparators(contact.NameLists)
	}
	formattedName := buildVCardFormattedName(prefix, firstName, middleName, lastName, suffix)
	if formattedName == "" {
		formattedName = unnamedContactDisplay
	}
	card.SetValue(vcard.FieldFormattedName, formattedName)

	if contact.Nickname != nil && *contact.Nickname != "" {
		card.SetValue(vcard.FieldNickname, *contact.Nickname)
	}
	employments := ContactVCardEmployments(contact)
	for i, employment := range employments {
		group := ""
		if len(employments) > 1 {
			group = fmt.Sprintf("employment%d", i+1)
		}
		if employment.Company != "" {
			field := vcard.NewOrganization([]string{employment.Company})
			field.Group = group
			card.Add(vcard.FieldOrganization, field)
		}
		if employment.Title != "" {
			card.Add(vcard.FieldTitle, &vcard.Field{Value: employment.Title, Group: group})
		}
	}
	if contact.Description != nil && *contact.Description != "" {
		card.SetValue(vcard.FieldNote, *contact.Description)
	}
	if contact.ID != "" {
		card.SetValue(vcard.FieldUID, contact.ID)
	}
	if !contact.UpdatedAt.IsZero() {
		card.SetRevision(contact.UpdatedAt.UTC())
	}
	if birthday := contactBirthdayVCardValue(contact.ImportantDates); birthday != "" {
		card.SetValue(vcard.FieldBirthday, birthday)
	}
	if anniversary := contactAnniversaryVCardValue(contact.ImportantDates); anniversary != "" {
		card.SetValue(vcard.FieldAnniversary, anniversary)
	}
	if photoURL, mediaType := contactPhotoVCardValue(contact.File); photoURL != "" {
		params := vcard.Params{}
		if mediaType != "" {
			params.Set(vcard.ParamMediaType, mediaType)
		}
		card.Set(vcard.FieldPhoto, &vcard.Field{Value: photoURL, Params: params})
	}

	for _, info := range contact.ContactInformations {
		addContactInformation(card, &info)
	}

	for _, addr := range contact.Addresses {
		address := &vcard.Address{
			StreetAddress: ptrToStr(addr.Line1),
			Locality:      ptrToStr(addr.City),
			Region:        ptrToStr(addr.Province),
			PostalCode:    ptrToStr(addr.PostalCode),
			Country:       ptrToStr(addr.Country),
		}
		card.AddAddress(address)
		if len(addr.ComponentLists) > 0 {
			address.SetListSeparators(addr.ComponentLists)
		}
	}

	return card
}

func addContactInformation(card vcard.Card, info *models.ContactInformation) {
	typeName := ptrToStr(info.ContactInformationType.Type)
	switch typeName {
	case "phone":
		params := contactInformationParams(info, phoneKindToVCardTypes)
		if !paramHasType(params) {
			params.Add(vcard.ParamType, vcard.TypeVoice)
		}
		card.Add(vcard.FieldTelephone, &vcard.Field{
			Value:  info.Data,
			Params: params,
		})
	case "email":
		card.Add(vcard.FieldEmail, &vcard.Field{
			Value:  info.Data,
			Params: contactInformationParams(info, emailKindToVCardTypes),
		})
	case "social":
		addSocialVCardFields(card, info)
	}
}

// Bonds projects street through country. Never attach list boundaries
// from the unrepresented PO box or extended address to another component.
func addressLists(address *vcard.Address) map[int]string {
	lists := address.Field.ListSeparators()
	for i := range lists {
		if i < 2 || i > 6 {
			delete(lists, i)
		}
	}
	if len(lists) == 0 {
		return nil
	}
	return lists
}

const vcardFieldSocialProfile = "X-SOCIALPROFILE"

func contactInformationParams(info *models.ContactInformation, kindMapper func(string) []string) vcard.Params {
	params := vcard.Params{}
	if info.Kind != nil && strings.TrimSpace(*info.Kind) != "" {
		kind := strings.ToLower(strings.TrimSpace(*info.Kind))
		types := []string{kind}
		if kindMapper != nil {
			if mapped := kindMapper(kind); len(mapped) > 0 {
				types = mapped
			}
		}
		for _, t := range types {
			params.Add(vcard.ParamType, t)
		}
	}
	if info.Pref {
		params.Set(vcard.ParamPreferred, "1")
	}
	return params
}

func paramHasType(params vcard.Params) bool {
	return len(params[vcard.ParamType]) > 0
}

// phoneKindToVCardTypes maps a user kind to RFC 6350 TEL TYPE values (e.g. mobile -> cell).
func phoneKindToVCardTypes(kind string) []string {
	switch kind {
	case "mobile", "cell", "cellphone", "cell phone":
		return []string{vcard.TypeCell, vcard.TypeVoice}
	case "home":
		return []string{vcard.TypeHome, vcard.TypeVoice}
	case "work", "office":
		return []string{vcard.TypeWork, vcard.TypeVoice}
	case "main":
		return []string{"main", vcard.TypeVoice}
	case "fax":
		return []string{vcard.TypeFax}
	case "home fax", "home_fax":
		return []string{vcard.TypeHome, vcard.TypeFax}
	case "work fax", "work_fax":
		return []string{vcard.TypeWork, vcard.TypeFax}
	case "pager":
		return []string{vcard.TypePager}
	case "voice":
		return []string{vcard.TypeVoice}
	default:
		return nil
	}
}

// emailKindToVCardTypes maps a user kind to RFC 6350 EMAIL TYPE values (home/work).
func emailKindToVCardTypes(kind string) []string {
	switch kind {
	case "home", "personal":
		return []string{vcard.TypeHome}
	case "work", "office":
		return []string{vcard.TypeWork}
	default:
		return nil
	}
}

func addSocialVCardFields(card vcard.Card, info *models.ContactInformation) {
	if strings.TrimSpace(info.Data) == "" {
		return
	}
	platform := contactInformationPlatform(info.ContactInformationType)
	params := contactInformationParams(info, nil)
	if platform != "" {
		params.Add(vcard.ParamType, platform)
	}

	card.Add(vcardFieldSocialProfile, &vcard.Field{Value: info.Data, Params: params})
	// A handle is free text. Derive reference properties only if they
	// can be read back as complete URIs by another client.
	if vcard.ValidateURI(info.Data) != nil {
		return
	}
	card.Add(vcard.FieldIMPP, &vcard.Field{Value: info.Data, Params: params})
	if isWebURL(info.Data) {
		card.Add(vcard.FieldURL, &vcard.Field{Value: info.Data, Params: params})
	}
}

func contactInformationPlatform(infoType models.ContactInformationType) string {
	if infoType.NameTranslationKey != nil {
		parts := strings.Split(*infoType.NameTranslationKey, ".")
		return normalizeVCardToken(parts[len(parts)-1])
	}
	return normalizeVCardToken(ptrToStr(infoType.Name))
}

func normalizeVCardToken(value string) string {
	value = strings.ToLower(strings.TrimSpace(value))
	var b strings.Builder
	for _, r := range value {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func isWebURL(value string) bool {
	value = strings.ToLower(strings.TrimSpace(value))
	return strings.HasPrefix(value, "http://") || strings.HasPrefix(value, "https://")
}

func contactPhotoVCardValue(file *models.File) (string, string) {
	if file == nil || file.ID == 0 {
		return "", ""
	}
	for _, candidate := range []string{ptrToStr(file.CdnURL), ptrToStr(file.OriginalURL)} {
		if isWebURL(candidate) || strings.HasPrefix(strings.ToLower(candidate), "data:") {
			return candidate, file.MimeType
		}
	}
	return "", ""
}

func contactBirthdayVCardValue(dates []models.ContactImportantDate) string {
	if birthday := contactBirthdayImportantDate(dates); birthday != nil {
		return formatImportantDateVCardValue(birthday)
	}
	return ""
}

func contactBirthdayImportantDate(dates []models.ContactImportantDate) *models.ContactImportantDate {
	// Only the explicit singleton type is a birthday. Label fallback would
	// re-promote an ordinary merged date after deletion and a repeated DAV PUT
	// would then delete that date and its reminders. Legacy labels are classified
	// once by the database migration, preserving their former BDAY projection.
	for i := range dates {
		date := &dates[i]
		if date.ContactImportantDateType != nil && date.ContactImportantDateType.InternalType != nil && *date.ContactImportantDateType.InternalType == "birthdate" {
			return date
		}
	}

	return nil
}

func contactAnniversaryVCardValue(dates []models.ContactImportantDate) string {
	if date := contactAnniversaryImportantDate(dates); date != nil {
		return formatImportantDateVCardValue(date)
	}
	return ""
}

func contactAnniversaryImportantDate(dates []models.ContactImportantDate) *models.ContactImportantDate {
	// Preload order can change after an UPDATE. Keep the earliest
	// eligible record consistent across export, sync and receipt checks.
	var first *models.ContactImportantDate
	for i := range dates {
		date := &dates[i]
		if isAnniversaryImportantDate(date) && (first == nil || date.ID < first.ID) && formatImportantDateVCardValue(date) != "" {
			first = date
		}
	}
	return first
}

func formatImportantDateVCardValue(date *models.ContactImportantDate) string {
	year, month, day := vCardCalendarDay(date)
	if month == nil || day == nil {
		return ""
	}
	if year != nil {
		return fmt.Sprintf("%04d-%02d-%02d", *year, *month, *day)
	}
	// RFC 6350 reduced dates omit the separator between month and day.
	return fmt.Sprintf("--%02d%02d", *month, *day)
}

func isAnniversaryImportantDate(date *models.ContactImportantDate) bool {
	if date.ContactImportantDateType != nil && date.ContactImportantDateType.InternalType != nil {
		return *date.ContactImportantDateType.InternalType == "anniversary"
	}
	return strings.EqualFold(date.Label, "Anniversary")
}

func buildVCardFormattedName(prefix, firstName, middleName, lastName, suffix string) string {
	parts := []string{prefix, firstName, middleName, lastName, suffix}
	filled := make([]string, 0, len(parts))
	for _, part := range parts {
		if strings.TrimSpace(part) != "" {
			filled = append(filled, strings.TrimSpace(part))
		}
	}
	return strings.Join(filled, " ")
}

// ContactNameFromVCard keeps the wire field for list roles and component
// counts. Only a partial device PUT inherits omitted components.
func ContactNameFromVCard(card vcard.Card, deviceContact *models.Contact) *vcard.Name {
	name := card.Name()
	if name == nil {
		name = new(vcard.Name)
	}
	if deviceContact != nil {
		count := name.ComponentCount()
		if count < 3 {
			name.AdditionalName = ptrToStr(deviceContact.MiddleName)
		}
		if count < 4 {
			name.HonorificPrefix = ptrToStr(deviceContact.Prefix)
		}
		if count < 5 {
			name.HonorificSuffix = ptrToStr(deviceContact.Suffix)
		}
	}
	if name.GivenName == "" && name.FamilyName == "" {
		// FN may already include the retained N components. Undo only
		// one occurrence at each position used by buildVCardFormattedName.
		// Explicit given names and repetitions inside the name are data.
		given := card.Value(vcard.FieldFormattedName)
		given = trimFormattedComponent(given, name.HonorificPrefix, true)
		given = trimFormattedComponent(given, name.HonorificSuffix, false)
		name.GivenName, name.FamilyName = splitFormattedName(given, name.AdditionalName)
	}
	return name
}

// A partial N can have only a middle name even when FN includes a
// family name. Split at the last whole match in display order so earlier
// repetitions survive. With no match there is no basis for guessing a split.
func splitFormattedName(formatted, middle string) (string, string) {
	middle = strings.TrimSpace(middle)
	if middle != "" {
		for end := len(formatted); end >= len(middle); {
			i := strings.LastIndex(formatted[:end], middle)
			if i < 0 {
				break
			}
			before, after := formatted[:i], formatted[i+len(middle):]
			left, _ := utf8.DecodeLastRuneInString(before)
			right, _ := utf8.DecodeRuneInString(after)
			if (before == "" || unicode.IsSpace(left)) && (after == "" || unicode.IsSpace(right)) {
				return strings.TrimSpace(before), strings.TrimSpace(after)
			}
			end = i
		}
	}
	return formatted, ""
}

// Require a whole component at the edge, so Dr cannot shorten Drake.
// Preserve the original text, including spacing, when there is no match.
func trimFormattedComponent(formatted, part string, prefix bool) string {
	part = strings.TrimSpace(part)
	if part == "" {
		return formatted
	}
	text := strings.TrimSpace(formatted)
	if text == part {
		return ""
	}
	if prefix {
		if rest, ok := strings.CutPrefix(text, part); ok {
			if given := strings.TrimLeftFunc(rest, unicode.IsSpace); given != rest {
				return given
			}
		}
	} else if rest, ok := strings.CutSuffix(text, part); ok {
		if given := strings.TrimRightFunc(rest, unicode.IsSpace); given != rest {
			return given
		}
	}
	return formatted
}

// UpsertContactFromVCard supports direct imports without a subscription.
// A legacy URI can identify a contact only outside subscribed books. DAV
// callers resolve the contact and the revision within their own book first.
func (s *VCardService) UpsertContactFromVCard(tx *gorm.DB, card vcard.Card, vaultID, userID, accountID, existingContactID, distantURI, distantEtag string, lastSyncAt *time.Time) (contactID string, action string, err error) {
	var existing models.Contact
	query := tx.Clauses(clause.Locking{Strength: clause.LockingStrengthUpdate}).Where("vault_id = ?", vaultID)
	if existingContactID != "" {
		if err := query.Where("id = ?", existingContactID).First(&existing).Error; err != nil {
			return "", "", err
		}
	} else if distantURI != "" {
		books := tx.Model(&models.AddressBookSubscription{}).Select("1").Where("vault_id = ?", vaultID)
		var matches []models.Contact
		if err := query.Where("distant_uri = ? AND NOT EXISTS (?)", distantURI, books).Limit(2).Find(&matches).Error; err != nil {
			return "", "", err
		}
		if len(matches) == 1 {
			existing = matches[0]
		}
	}
	_, _, _, parseErr := parseVCardBirthday(card)
	if err := validateIncomingBirthday(tx, card, vaultID, models.ContactSubscriptionState{ContactID: existing.ID}, parseErr); err != nil {
		return "", "", err
	}
	if distantEtag != "" && ptrToStr(existing.DistantEtag) == distantEtag {
		return existing.ID, "skipped", nil
	}
	return s.applyVCard(tx, card, vaultID, userID, accountID, existing, "", distantURI, distantEtag, lastSyncAt)
}

// The caller locks the contact before comparing its revision, so a local
// edit cannot be overwritten between conflict detection and reconciliation.
func (s *VCardService) applyVCard(tx *gorm.DB, card vcard.Card, vaultID, userID, accountID string, existing models.Contact, createID, distantURI, distantEtag string, lastSyncAt *time.Time) (contactID string, action string, err error) {
	if existing.ID != "" {
		// Conflict detection: if contact was locally modified since last sync, local wins
		if lastSyncAt != nil && existing.LastUpdatedAt != nil && existing.LastUpdatedAt.After(*lastSyncAt) {
			return existing.ID, "conflict_local_wins", nil
		}

		before := existing
		nameComponents := ContactNameFromVCard(card, nil)
		nickname := card.Value(vcard.FieldNickname)
		existing.NameLists = nameComponents.Field.ListSeparators()
		existing.FirstName = strPtrOrNil(nameComponents.GivenName)
		existing.LastName = strPtrOrNil(nameComponents.FamilyName)
		existing.MiddleName = strPtrOrNil(nameComponents.AdditionalName)
		existing.Prefix = strPtrOrNil(nameComponents.HonorificPrefix)
		existing.Suffix = strPtrOrNil(nameComponents.HonorificSuffix)
		existing.Nickname = strPtrOrNil(nickname)
		existing.DistantEtag = strPtrOrNil(distantEtag)
		if err := OrderContactProfileChanges(tx, &before, &existing); err != nil {
			return "", "", err
		}
		// Reconcile against the old profile before overwriting its legacy title.
		if err := ReplaceContactVCardFields(tx, card, existing.ID, vaultID, accountID); err != nil {
			return "", "", err
		}
		// Remote updates must neither overwrite local conflict metadata nor restore
		// the old company selection changed by employment reconciliation.
		if err := updateContactProfile(tx, &existing, vaultID, "name_lists", "first_name", "last_name", "middle_name", "prefix", "suffix", "nickname", "distant_etag"); err != nil {
			return "", "", err
		}

		return existing.ID, "updated", nil
	}

	nameComponents := ContactNameFromVCard(card, nil)
	nickname := card.Value(vcard.FieldNickname)
	title := card.Value(vcard.FieldTitle)
	uid := card.Value("UID")

	contact := models.Contact{
		ID:          createID,
		VaultID:     vaultID,
		NameLists:   nameComponents.Field.ListSeparators(),
		FirstName:   strPtrOrNil(nameComponents.GivenName),
		LastName:    strPtrOrNil(nameComponents.FamilyName),
		MiddleName:  strPtrOrNil(nameComponents.AdditionalName),
		Prefix:      strPtrOrNil(nameComponents.HonorificPrefix),
		Suffix:      strPtrOrNil(nameComponents.HonorificSuffix),
		Nickname:    strPtrOrNil(nickname),
		JobPosition: strPtrOrNil(title),
		DistantUUID: strPtrOrNil(uid),
		DistantURI:  strPtrOrNil(distantURI),
		DistantEtag: strPtrOrNil(distantEtag),
	}
	if createID != "" {
		err = CreateDavPeerContact(tx, &contact)
	} else {
		err = tx.Create(&contact).Error
	}
	if err != nil {
		return "", "", err
	}

	cvu := models.ContactVaultUser{
		ContactID: contact.ID,
		UserID:    userID,
		VaultID:   vaultID,
	}
	if err := tx.Create(&cvu).Error; err != nil {
		return "", "", err
	}

	if err := ImportContactVCardFields(tx, card, contact.ID, vaultID, accountID); err != nil {
		return "", "", err
	}

	return contact.ID, "created", nil
}
