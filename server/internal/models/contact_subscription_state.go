package models

import "time"

// ContactSubscriptionState tracks per-subscription remote state for a contact.
// This allows a single contact to be pushed to multiple remote CardDAV servers,
// each with its own URI and ETag.
type ContactSubscriptionState struct {
	ID                        uint   `json:"id" gorm:"primaryKey;autoIncrement"`
	ContactID                 string `json:"contact_id" gorm:"type:text;not null;uniqueIndex:idx_contact_sub"`
	AddressBookSubscriptionID string `json:"address_book_subscription_id" gorm:"type:text;not null;uniqueIndex:idx_contact_sub;index:idx_subscription_uri,priority:1;index:idx_subscription_filename,priority:1;index:idx_dav_retirements,priority:1,where:retiring_uid IS NOT NULL"`
	DistantURI                string `json:"distant_uri" gorm:"size:2096;not null;index:idx_subscription_uri,priority:2"`
	DavFilenameKey            int64  `json:"-" gorm:"not null;default:0;index:idx_subscription_filename,priority:2"`
	DistantEtag               string `json:"distant_etag" gorm:"size:256"`
	// A new book can use the local ID instead of an import UID, or
	// assign its own UID. Neither changes the identity in other books.
	AssignedUID *string `json:"-" gorm:"type:text;index:idx_assigned_uid,expression:substr(assigned_uid\\,1\\,128),where:assigned_uid IS NOT NULL"`
	// Only a confirmed creation can still be waiting for its first
	// readback. A version learned from a pull never grants this permission.
	AwaitingUID bool `json:"-" gorm:"not null;default:false"`
	// UIDIsText records the remote UID representation for this book.
	// Nil denotes an older mapping or a locally assigned identity.
	UIDIsText *bool `json:"-"`
	// PendingCreate reserves a first PUT before its remote revision is known.
	PendingCreate bool `json:"-" gorm:"not null;default:false"`
	// A refused PUT is no longer queued. Retain which replaceable properties
	// still contain local edits, including deletions with no surviving row.
	UnpublishedProperties uint8 `json:"-" gorm:"not null;default:0"`
	// AnniversaryID identifies the local row accepted for this book.
	// Nil means unknown (older mappings), zero means no exported anniversary.
	AnniversaryID *uint `json:"-"`
	// Rejection observes only this contact's edit and the competing birthday.
	// Neither a later book checkpoint nor a rename confirms the local date.
	RejectedLocalAt        *time.Time `json:"-"`
	RejectedBirthdayDigest string     `json:"-" gorm:"size:64;not null;default:''"`
	// CardDigest binds an unconfirmed PUT or a tagless pull to its content.
	// Mixed explicit/default email types also bind their v3 representation.
	CardDigest string `json:"-" gorm:"size:129;not null;default:''"`
	// Identifies the staged PUT even if consecutive exports are identical.
	PushAttemptID string `json:"-" gorm:"size:36;not null;default:''"`
	// The request deadline bounds a publisher that exits before releasing
	// its claim. A concurrent edit requests a new export after confirmation.
	PushLeaseUntil *time.Time `json:"-"`
	PushRequested  bool       `json:"-" gorm:"not null;default:false"`
	// Scheduled attempts belong to the current intent, across restarts.
	// Manual sync remains available when automatic recovery is paused.
	ScheduledAttempts uint8 `json:"-" gorm:"not null;default:0"`
	// A move clears the contact's remote UID. Keep it on the in-flight
	// publication until its exact revision can be withdrawn from this book.
	RetiringUID *string `json:"-" gorm:"index:idx_dav_retirements,priority:2,expression:substr(retiring_uid\\,1\\,128)"`
	// RejectedEtag remembers the last local-wins revision independently of pushes.
	RejectedEtag string `json:"-" gorm:"size:256"`
	// RejectedDigest suppresses repeated tagless conflicts. It never
	// authorizes a PUT or DELETE, even if the server later supplies a tag.
	RejectedDigest string    `json:"-" gorm:"size:64;not null;default:''"`
	CreatedAt      time.Time `json:"created_at"`
	UpdatedAt      time.Time `json:"updated_at"`
}

// DavDisplacedPath marks a preferred filename that a publication left
// behind. It may outlive the mapping, but confers no ownership or ETag.
type DavDisplacedPath struct {
	AddressBookSubscriptionID string `gorm:"primaryKey;type:text"`
	Filename                  string `gorm:"primaryKey;type:text"`
}

// DavPutRejection exists only between a definite refusal and settlement.
// Its attempt ID binds the staged path, base version and digest on the
// mapping. No contact data or history of previous attempts is needed.
type DavPutRejection struct {
	StateID   uint   `gorm:"primaryKey;autoIncrement:false"`
	AttemptID string `gorm:"size:36;not null"`
}
