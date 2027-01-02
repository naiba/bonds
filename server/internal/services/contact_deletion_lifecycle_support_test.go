package services

import (
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/naiba/bonds/internal/models"
	"github.com/naiba/bonds/internal/search"
	"gorm.io/gorm"
)

type contactDeletionRecordingSearchEngine struct {
	mu                 sync.Mutex
	deletedIDs         []string
	sideEffectObserver func() contactDeletionSideEffectState
	sideEffectStates   chan<- contactDeletionSideEffectState
}

func (e *contactDeletionRecordingSearchEngine) IndexContact(string, string, string, string, string, string) error {
	return nil
}

func (e *contactDeletionRecordingSearchEngine) IndexNote(string, string, string, string, string) error {
	return nil
}

func (e *contactDeletionRecordingSearchEngine) DeleteDocument(id string) error {
	e.mu.Lock()
	e.deletedIDs = append(e.deletedIDs, id)
	e.mu.Unlock()
	if e.sideEffectObserver != nil && strings.HasPrefix(id, "contact:") {
		e.sideEffectStates <- e.sideEffectObserver()
	}
	return nil
}

func (e *contactDeletionRecordingSearchEngine) Search(string, string, int, int) (*search.SearchResponse, error) {
	return &search.SearchResponse{}, nil
}

func (e *contactDeletionRecordingSearchEngine) Rebuild() error { return nil }

func (e *contactDeletionRecordingSearchEngine) Close() error { return nil }

func (e *contactDeletionRecordingSearchEngine) deleted(id string) bool {
	for _, deletedID := range e.deleteIDs() {
		if deletedID == id {
			return true
		}
	}
	return false
}

func (e *contactDeletionRecordingSearchEngine) deleteIDs() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.deletedIDs...)
}

type contactDeletionSideEffectState struct {
	source            string
	contactDeleted    bool
	withdrawalPending bool
	err               error
}

func observeContactDeletionSideEffect(db *gorm.DB, contactID string, before models.ContactSubscriptionState, source string) contactDeletionSideEffectState {
	session := db.Session(&gorm.Session{NewDB: true})
	var deletedContact models.Contact
	contactErr := session.Unscoped().First(&deletedContact, "id = ?", contactID).Error
	var state models.ContactSubscriptionState
	stateErr := session.First(&state, "id = ?", before.ID).Error
	// Both callbacks must see a committed deletion and the exact pending
	// withdrawal. Only the DELETE receipt may remove the latter.
	pending := ptrToStr(state.RetiringUID) == contactID && state.ContactID == contactID &&
		state.AddressBookSubscriptionID == before.AddressBookSubscriptionID &&
		state.DistantURI == before.DistantURI && state.DistantEtag == before.DistantEtag
	return contactDeletionSideEffectState{source: source, contactDeleted: deletedContact.DeletedAt.Valid, withdrawalPending: pending, err: errors.Join(contactErr, stateErr)}
}

func assertContactDeletionSideEffectState(t *testing.T, state contactDeletionSideEffectState, source string) {
	t.Helper()
	if state.source != source || state.err != nil || !state.contactDeleted || !state.withdrawalPending {
		t.Fatalf("%s side effect state = %+v, want committed deleted contact and pending withdrawal of its original revision", source, state)
	}
}
