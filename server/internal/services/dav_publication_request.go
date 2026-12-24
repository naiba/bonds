package services

import (
	"errors"

	"github.com/naiba/bonds/internal/models"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Lock destinations before contacts, as in claimDavPush. An endpoint
// change must either precede the request or retire its mapping afterwards.
func lockPushSubscriptions(tx *gorm.DB, vaultID string) ([]models.AddressBookSubscription, error) {
	return pushSubscriptions(tx.Clauses(clause.Locking{Strength: clause.LockingStrengthShare}).Order("id"), vaultID)
}

// The caller holds the contact for update. Record all books together: the
// current PUT's receipt says nothing about earlier or not-yet-visited books.
// Do not select a filename or publish a digest until the worker claims it.
func queueDavPushes(tx *gorm.DB, contact *models.Contact, books []models.AddressBookSubscription) (map[string]uint, error) {
	requests := make(map[string]uint, len(books))
	for i := range books {
		book := &books[i]
		state, err := davPushMapping(tx, contact, book)
		// Ambiguous legacy owners prevent publication to this book only.
		// Do not adopt the href or roll back a valid birthday and reminder.
		if errors.Is(err, errDavObjectChanged) {
			entry := models.DavSyncLog{
				AddressBookSubscriptionID: book.ID, ContactID: &contact.ID,
				Action: "error", ErrorMessage: new(err.Error()),
			}
			if err := tx.Create(&entry).Error; err != nil {
				return nil, err
			}
			continue
		}
		if err != nil {
			return nil, err
		}
		if state.RetiringUID != nil {
			// Withdrawal completion checks whether the contact returned.
			continue
		}
		if state.ID == 0 {
			state.PendingCreate = state.ContactID == ""
			state.ContactID, state.AddressBookSubscriptionID = contact.ID, book.ID
			state.PushRequested = true
			if err := tx.Create(&state).Error; err != nil {
				return nil, err
			}
		} else if !state.PushRequested {
			if err := tx.Model(&state).UpdateColumn("push_requested", true).Error; err != nil {
				return nil, err
			}
		}
		requests[book.ID] = state.ID
	}
	return requests, nil
}

type davPublicationRequest struct {
	contactID string
	mappings  map[string]uint
}

// Batch notifications use one ordered lock pass and one worker, including
// when a shared address changes for several contacts.
func (s *DavPushService) requestDavPushes(ids []string, vault string) ([]davPublicationRequest, error) {
	var requests []davPublicationRequest
	err := CalendarWriteTransaction(s.db, func(tx *gorm.DB) error {
		books, err := lockPushSubscriptions(tx, vault)
		if err != nil || len(books) == 0 {
			return err
		}
		var contacts []models.Contact
		if err := tx.Clauses(clause.Locking{Strength: clause.LockingStrengthUpdate}).
			Where("id IN ? AND vault_id = ?", ids, vault).Order("id").Find(&contacts).Error; err != nil {
			return err
		}
		for i := range contacts {
			mappings, err := queueDavPushes(tx, &contacts[i], books)
			if err != nil {
				return err
			}
			if len(mappings) > 0 {
				requests = append(requests, davPublicationRequest{contacts[i].ID, mappings})
			}
		}
		return nil
	})
	return requests, err
}

func (s *DavPushService) publishRequestedAsync(vault string, requests []davPublicationRequest) {
	if len(requests) == 0 {
		return
	}
	go func() {
		for _, request := range requests {
			release := s.operationLocks.lock(request.contactID)
			s.pushContactRevisions(request.contactID, vault, request.mappings)
			release()
		}
	}()
}
