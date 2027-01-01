package services

import (
	"context"
	"net/http"

	"github.com/emersion/go-vcard"
	"github.com/google/uuid"
	"github.com/naiba/bonds/internal/models"
	"gorm.io/gorm"
)

// Relative and absolute hrefs share this key. Identity changes clear the
// book's names in unlinkDavBook, while moves and settings edits keep them.
func preferredDavFilename(sub *models.AddressBookSubscription, id string) models.DavDisplacedPath {
	return models.DavDisplacedPath{AddressBookSubscriptionID: sub.ID, Filename: id + ".vcf"}
}

// An unlink or displacement only warrants a fresh check. Never reuse
// an occupant's ETag for an update. A normal first creation still relies
// on If-None-Match alone and ends on a definitive conflict.
func (c *davWriteCondition) checkCreationPath(ctx context.Context, db *gorm.DB, client CardDAVClient, sub *models.AddressBookSubscription, state models.ContactSubscriptionState, uid string) error {
	name := preferredDavFilename(sub, state.ContactID)
	var displaced int64
	if err := db.Model(&name).Where(&name).Count(&displaced).Error; err != nil {
		return err
	}
	if sameDavObjectURI(sub, c.path, davCreatePath(sub, state.ContactID)) {
		var previous models.DavSyncLog
		if displaced == 0 {
			history := db
			if sub.CurrentLogID != nil {
				history = history.Where("id > ?", *sub.CurrentLogID)
			}
			history = history.Model(&models.DavSyncLog{}).
				Where("address_book_subscription_id = ? AND action = ?", sub.ID, "unlinked").
				Where("contact_id IS NULL OR contact_id = ?", state.ContactID)
			history, err := matchingDavObject(history, sub, c.path)
			if err != nil {
				return err
			}
			found := history.Select("distant_etag").Order("id DESC").Limit(1).Find(&previous)
			if found.Error != nil || found.RowsAffected == 0 {
				return found.Error
			}
		}
		obj, err := client.GetAddressObject(ctx, c.path)
		if err != nil {
			if c.status != http.StatusNotFound {
				return err
			}
		} else {
			if obj == nil || !ValidDavCardIdentity(obj.Card) || !sameDavObjectURI(sub, c.path, obj.Path) || !strongDavRevision(obj.ETag) || obj.ETag == previous.DistantEtag || obj.Card.Value(vcard.FieldUID) == "" {
				return errDavRevisionIncomplete
			}
			if obj.Card.Value(vcard.FieldUID) == uid {
				return errDavIndependentRevision
			}
			c.path = davCreatePath(sub, uuid.NewString())
		}
	}
	if displaced == 0 {
		return nil
	}

	// A displaced publication could already exist elsewhere in this
	// collection. This fresh request has no staged digest to prove it owns
	// such a revision. Only an empty exact UID search permits creation.
	obj, err := findPublishedDavCard(ctx, client, sub, uid)
	if err != nil || obj == nil {
		return err
	}
	if !strongDavRevision(obj.ETag) {
		return errDavRevisionIncomplete
	}
	return errDavIndependentRevision
}
