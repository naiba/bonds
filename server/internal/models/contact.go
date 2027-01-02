package models

import (
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

var ErrContactTemplateOutsideVault = errors.New("contact template must belong to the contact vault")

type Contact struct {
	ID      string `json:"id" gorm:"primaryKey;type:text"`
	VaultID string `json:"vault_id" gorm:"type:text;not null;index:idx_contact_vault;index:idx_contact_distant_uuid,priority:2,where:distant_uuid IS NOT NULL;index:idx_contact_filename,priority:1,where:distant_uri IS NOT NULL;uniqueIndex:idx_book_uid,where:dav_uid IS NOT NULL"`
	// A peer may publish the same UID into two vaults. Only the second
	// book needs a public UID distinct from the global contact key.
	DavUID     *string `json:"-" gorm:"type:text;uniqueIndex:idx_book_uid,where:dav_uid IS NOT NULL"`
	GenderID   *uint   `json:"gender_id" gorm:"index"`
	PronounID  *uint   `json:"pronoun_id" gorm:"index"`
	TemplateID *uint   `json:"template_id" gorm:"index"`
	// PreferredJobID is internal selection metadata, not a second employment record.
	// Resolve it only among this contact's jobs; legacy rows may leave it NULL.
	PreferredJobID *uint `json:"-"`
	CompanyID      *uint `json:"company_id" gorm:"index"`
	FileID         *uint `json:"file_id" gorm:"index"`
	ReligionID     *uint `json:"religion_id" gorm:"index"`
	// Comma roles for multi-valued N components. NULL means plain text.
	NameLists                map[int]string `json:"-" gorm:"serializer:json;type:text"`
	FirstName                *string        `json:"first_name"`
	MiddleName               *string        `json:"middle_name"`
	LastName                 *string        `json:"last_name"`
	Nickname                 *string        `json:"nickname"`
	MaidenName               *string        `json:"maiden_name"`
	Suffix                   *string        `json:"suffix"`
	Prefix                   *string        `json:"prefix"`
	JobPosition              *string        `json:"job_position"`
	Description              *string        `json:"description" gorm:"type:text"`
	FoodPreferences          *string        `json:"food_preferences" gorm:"type:text"`
	LastTalkedTo             *time.Time     `json:"last_talked_to"`
	FirstMetIsInstant        *bool          `json:"first_met_is_instant,omitempty"`
	FirstMetAt               *time.Time     `json:"first_met_at"`
	FirstMetDatePrecision    *string        `json:"first_met_date_precision"`
	FirstMetYear             *int           `json:"first_met_year"`
	FirstMetMonth            *int           `json:"first_met_month"`
	FirstMetDay              *int           `json:"first_met_day"`
	FirstMetThroughContactID *string        `json:"first_met_through_contact_id" gorm:"type:text;index"`
	StayInTouchFrequencyDays *int           `json:"stay_in_touch_frequency_days"`
	StayInTouchTriggerDate   *time.Time     `json:"stay_in_touch_trigger_date"`
	CanBeDeleted             bool           `json:"can_be_deleted" gorm:"default:true"`
	ShowQuickFacts           bool           `json:"show_quick_facts" gorm:"default:false"`
	Listed                   bool           `json:"listed" gorm:"default:true"`
	NeedsVerification        bool           `json:"needs_verification" gorm:"default:false;index"`
	Vcard                    *string        `json:"vcard" gorm:"type:text"`
	DistantUUID              *string        `json:"distant_uuid" gorm:"size:256;index:idx_contact_distant_uuid,priority:1,where:distant_uuid IS NOT NULL"`
	DistantEtag              *string        `json:"distant_etag" gorm:"size:256"`
	DavFilenameKey           int64          `json:"-" gorm:"not null;default:0;index:idx_contact_filename,priority:2,where:distant_uri IS NOT NULL"`
	DistantURI               *string        `json:"distant_uri" gorm:"size:2096"`
	LastUpdatedAt            *time.Time     `json:"last_updated_at"`
	DeletedAt                gorm.DeletedAt `json:"deleted_at" gorm:"index"`
	CreatedAt                time.Time      `json:"created_at"`
	UpdatedAt                time.Time      `json:"updated_at"`

	Vault   Vault    `json:"vault,omitempty" gorm:"foreignKey:VaultID"`
	Gender  *Gender  `json:"gender,omitempty" gorm:"foreignKey:GenderID"`
	Pronoun *Pronoun `json:"pronoun,omitempty" gorm:"foreignKey:PronounID"`
	Company *Company `json:"company,omitempty" gorm:"foreignKey:CompanyID"`
	// Optional self-reference is cleaned on soft and hard deletes to avoid stale meeting metadata.
	FirstMetThrough     *Contact               `json:"first_met_through,omitempty" gorm:"foreignKey:FirstMetThroughContactID;references:ID;constraint:-"`
	File                *File                  `json:"file,omitempty" gorm:"foreignKey:FileID"`
	Religion            *Religion              `json:"religion,omitempty" gorm:"foreignKey:ReligionID"`
	Labels              []Label                `json:"labels,omitempty" gorm:"many2many:contact_label"`
	ContactInformations []ContactInformation   `json:"contact_informations,omitempty" gorm:"foreignKey:ContactID"`
	Notes               []Note                 `json:"notes,omitempty" gorm:"foreignKey:ContactID"`
	ImportantDates      []ContactImportantDate `json:"important_dates,omitempty" gorm:"foreignKey:ContactID"`
	Reminders           []ContactReminder      `json:"reminders,omitempty" gorm:"foreignKey:ContactID"`
	Tasks               []ContactTask          `json:"tasks,omitempty" gorm:"many2many:task_contacts;joinForeignKey:ContactID;joinReferences:ContactTaskID"`
	Calls               []Call                 `json:"calls,omitempty" gorm:"foreignKey:ContactID"`
	Pets                []Pet                  `json:"pets,omitempty" gorm:"foreignKey:ContactID"`
	Goals               []Goal                 `json:"goals,omitempty" gorm:"foreignKey:ContactID"`
	Groups              []Group                `json:"groups,omitempty" gorm:"many2many:contact_group"`
	Posts               []Post                 `json:"posts,omitempty" gorm:"many2many:contact_post"`
	Activities          []Activity             `json:"activities,omitempty" gorm:"many2many:activity_participants"`
	Addresses           []Address              `json:"addresses,omitempty" gorm:"many2many:contact_address"`
	QuickFacts          []QuickFact            `json:"quick_facts,omitempty" gorm:"foreignKey:ContactID"`
	// LifeMetrics relation removed: pivot table now used as event log, not a static association
	ContactCompanies []ContactCompany `json:"contact_companies,omitempty" gorm:"foreignKey:ContactID"`
}

func (c *Contact) AddressBookUID() string {
	if c.DavUID != nil {
		return *c.DavUID
	}
	return c.ID
}

func (c *Contact) BeforeCreate(tx *gorm.DB) error {
	if c.ID == "" {
		c.ID = uuid.New().String()
	}
	return nil
}

func (c *Contact) BeforeSave(tx *gorm.DB) error {
	if c.DistantURI != nil {
		c.DavFilenameKey = DavFilenameKey(*c.DistantURI)
	} else {
		c.DavFilenameKey = 0
	}
	if c.TemplateID == nil || c.VaultID == "" || !tx.Migrator().HasTable(&VaultContactTemplate{}) {
		return nil
	}
	var count int64
	if err := tx.Model(&VaultContactTemplate{}).
		Where("id = ? AND vault_id = ?", *c.TemplateID, c.VaultID).
		Count(&count).Error; err != nil {
		return err
	}
	if count != 1 {
		return fmt.Errorf("%w: template %d, vault %s", ErrContactTemplateOutsideVault, *c.TemplateID, c.VaultID)
	}
	return nil
}

func (c *Contact) BeforeDelete(tx *gorm.DB) error {
	if c.ID == "" {
		return nil
	}
	return tx.Model(&Contact{}).
		Where("first_met_through_contact_id = ?", c.ID).
		Update("first_met_through_contact_id", nil).Error
}
