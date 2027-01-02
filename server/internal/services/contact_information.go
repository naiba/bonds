package services

import (
	"errors"
	"reflect"

	"github.com/emersion/go-vcard"
	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
	"gorm.io/gorm"
)

var ErrContactInformationNotFound = errors.New("contact information not found")

type ContactInformationService struct {
	db             *gorm.DB
	davPushService *DavPushService
}

func NewContactInformationService(db *gorm.DB) *ContactInformationService {
	return &ContactInformationService{db: db}
}

func (s *ContactInformationService) SetDavPushService(push *DavPushService) {
	s.davPushService = push
}

func (s *ContactInformationService) List(contactID, vaultID string) ([]dto.ContactInformationResponse, error) {
	if err := validateContactBelongsToVault(s.db, contactID, vaultID); err != nil {
		return nil, err
	}
	var items []models.ContactInformation
	if err := s.db.Where("contact_id = ?", contactID).Order("created_at DESC").Find(&items).Error; err != nil {
		return nil, err
	}
	result := make([]dto.ContactInformationResponse, len(items))
	for i, item := range items {
		result[i] = toContactInformationResponse(&item)
	}
	return result, nil
}

func (s *ContactInformationService) Create(contactID, vaultID string, req dto.CreateContactInformationRequest) (*dto.ContactInformationResponse, error) {
	if err := validateContactBelongsToVault(s.db, contactID, vaultID); err != nil {
		return nil, err
	}
	pref := true
	if req.Pref != nil {
		pref = *req.Pref
	}
	item := models.ContactInformation{
		ContactID: contactID,
		TypeID:    req.TypeID,
		Data:      req.Data,
		Kind:      strPtrOrNil(req.Kind),
		Pref:      pref,
	}
	err := s.writeInformation(contactID, vaultID, nil, func(tx *gorm.DB, _ *models.ContactInformation) (*models.ContactInformation, error) {
		if err := tx.Create(&item).Error; err != nil {
			return nil, err
		}
		// GORM applies the default true even to an explicit false on insert.
		if !pref {
			if err := tx.Model(&item).Update("pref", false).Error; err != nil {
				return nil, err
			}
		}
		return &item, nil
	})
	if err != nil {
		return nil, err
	}
	resp := toContactInformationResponse(&item)
	return &resp, nil
}

func (s *ContactInformationService) Update(id uint, contactID, vaultID string, req dto.UpdateContactInformationRequest) (*dto.ContactInformationResponse, error) {
	if err := validateContactBelongsToVault(s.db, contactID, vaultID); err != nil {
		return nil, err
	}
	var item models.ContactInformation
	err := s.writeInformation(contactID, vaultID, &id, func(tx *gorm.DB, current *models.ContactInformation) (*models.ContactInformation, error) {
		item = *current
		item.TypeID = req.TypeID
		item.Data = req.Data
		item.Kind = strPtrOrNil(req.Kind)
		if req.Pref != nil {
			item.Pref = *req.Pref
		}
		return &item, updateContactRecord(tx, &item, contactID, vaultID, ErrContactInformationNotFound, "type_id", "data", "kind", "pref")
	})
	if err != nil {
		return nil, err
	}
	resp := toContactInformationResponse(&item)
	return &resp, nil
}

func (s *ContactInformationService) Delete(id uint, contactID, vaultID string) error {
	if err := validateContactBelongsToVault(s.db, contactID, vaultID); err != nil {
		return err
	}
	return s.writeInformation(contactID, vaultID, &id, func(tx *gorm.DB, current *models.ContactInformation) (*models.ContactInformation, error) {
		result := tx.Where("contact_id = ?", contactID).Delete(current)
		if result.Error != nil {
			return nil, result.Error
		}
		if result.RowsAffected != 1 {
			return nil, ErrContactInformationNotFound
		}
		return nil, nil
	})
}

// Compare the exported fields under the parent lock. A kind alias or an
// unexported custom type must not block an independent remote change.
func (s *ContactInformationService) writeInformation(contactID, vaultID string, id *uint, write func(*gorm.DB, *models.ContactInformation) (*models.ContactInformation, error)) error {
	if id != nil {
		var found models.ContactInformation
		if err := s.db.Select("id").Where("id = ? AND contact_id = ?", *id, contactID).First(&found).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrContactInformationNotFound
			}
			return err
		}
	}
	return s.davPushService.writeContact(s.db, vaultID, func(tx *gorm.DB, pub *DavPublication) error {
		if err := LockContactForWrite(tx, contactID, vaultID); err != nil {
			if id != nil && errors.Is(err, ErrContactNotFound) {
				return ErrContactInformationNotFound
			}
			return err
		}
		var current models.ContactInformation
		before, after := vcard.Card{}, vcard.Card{}
		if id != nil {
			if err := tx.Preload("ContactInformationType").Where("id = ? AND contact_id = ?", *id, contactID).First(&current).Error; err != nil {
				if errors.Is(err, gorm.ErrRecordNotFound) {
					return ErrContactInformationNotFound
				}
				return err
			}
			addContactInformation(before, &current)
		}
		next, err := write(tx, &current)
		if err != nil {
			return err
		}
		if next != nil {
			if next.TypeID != current.TypeID {
				next.ContactInformationType = models.ContactInformationType{}
				if err := tx.Where("id = ?", next.TypeID).Find(&next.ContactInformationType).Error; err != nil {
					return err
				}
			}
			addContactInformation(after, next)
		}
		if reflect.DeepEqual(before, after) {
			return nil
		}
		// A type change can delete one property and insert another.
		properties := contactInformationProperties(before) | contactInformationProperties(after)
		return pub.queueLocalDetail(tx, contactID, vaultID, properties)
	})
}

func contactInformationProperties(card vcard.Card) uint8 {
	var properties uint8
	if card.Get(vcard.FieldTelephone) != nil {
		properties |= davTelephone
	}
	if card.Get(vcard.FieldEmail) != nil {
		properties |= davEmail
	}
	return properties
}

// FindByIdentity locates contact_information rows in a vault whose data
// matches a given identity value (case-insensitive). When typeID > 0 the
// search is further constrained to that ContactInformationType.
func (s *ContactInformationService) FindByIdentity(vaultID, data string, typeID uint) ([]dto.ContactInformationByIdentityMatch, error) {
	if vaultID == "" || data == "" {
		return []dto.ContactInformationByIdentityMatch{}, nil
	}

	type joinedRow struct {
		models.ContactInformation
		FirstName, MiddleName, LastName, Prefix, Suffix, Nickname, MaidenName string
	}

	q := s.db.
		Table("contact_information AS ci").
		Select("ci.*, c.first_name, c.middle_name, c.last_name, c.prefix, c.suffix, c.nickname, c.maiden_name").
		Joins("JOIN contacts c ON c.id = ci.contact_id").
		Where("c.vault_id = ? AND c.deleted_at IS NULL", vaultID).
		Where("LOWER(ci.data) = LOWER(?)", data)
	if typeID > 0 {
		q = q.Where("ci.type_id = ?", typeID)
	}

	var rows []joinedRow
	if err := q.Order("ci.created_at DESC").Find(&rows).Error; err != nil {
		return nil, err
	}

	out := make([]dto.ContactInformationByIdentityMatch, len(rows))
	for i, r := range rows {
		ci := r.ContactInformation
		out[i] = dto.ContactInformationByIdentityMatch{
			ContactID:          ci.ContactID,
			ContactFirstName:   r.FirstName,
			ContactMiddleName:  r.MiddleName,
			ContactPrefix:      r.Prefix,
			ContactSuffix:      r.Suffix,
			ContactNickname:    r.Nickname,
			ContactMaidenName:  r.MaidenName,
			ContactLastName:    r.LastName,
			ContactInformation: toContactInformationResponse(&ci),
		}
	}
	return out, nil
}

func toContactInformationResponse(ci *models.ContactInformation) dto.ContactInformationResponse {
	return dto.ContactInformationResponse{
		ID:        ci.ID,
		ContactID: ci.ContactID,
		TypeID:    ci.TypeID,
		Data:      ci.Data,
		Kind:      ptrToStr(ci.Kind),
		Pref:      ci.Pref,
		CreatedAt: ci.CreatedAt,
		UpdatedAt: ci.UpdatedAt,
	}
}
