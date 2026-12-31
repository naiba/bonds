package services

import (
	"errors"
	"fmt"
	"log"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/naiba/bonds/internal/models"
	"github.com/naiba/bonds/internal/search"
	"gorm.io/gorm"
)

type SearchService struct {
	db              *gorm.DB
	engine          search.Engine
	publish         sync.Mutex
	contactRevision atomic.Uint64
}

func NewSearchService(engine search.Engine) *SearchService {
	return &SearchService{engine: engine}
}

func NewSearchServiceWithDB(db *gorm.DB, engine search.Engine) *SearchService {
	s := &SearchService{db: db, engine: engine}
	if bleve, ok := engine.(*search.BleveEngine); ok && db != nil {
		// Upgrade only contacts, preserving notes. Failed batches are safe
		// to repeat by document ID on the next startup.
		current, err := bleve.HasStructuredNames()
		if err == nil && !current {
			_, err = s.indexAllContacts(db)
		}
		if err != nil {
			log.Print("Failed to upgrade contact search. Restart or rebuild the search index.")
		}
	}
	return s
}

func (s *SearchService) Search(vaultID, query string, page, perPage int) (*search.SearchResponse, error) {
	page, perPage = normalizeSearchPagination(page, perPage)
	offset := (page - 1) * perPage
	return s.engine.Search(vaultID, query, perPage, offset)
}

func (s *SearchService) SearchForUser(vaultID, userID, query string, page, perPage int) (*search.SearchResponse, error) {
	if userID == "" {
		return nil, ErrUserNotFound
	}
	if s.db == nil {
		return nil, fmt.Errorf("search service requires database for user-scoped result hydration")
	}
	page, perPage = normalizeSearchPagination(page, perPage)
	offset := (page - 1) * perPage
	resp, err := s.engine.Search(vaultID, query, perPage, offset)
	if err != nil || resp == nil {
		return resp, err
	}
	return s.hydrateSearchResults(resp, vaultID, userID)
}

func normalizeSearchPagination(page, perPage int) (int, int) {
	if page < 1 {
		page = 1
	}
	if perPage < 1 {
		perPage = 20
	}
	return page, perPage
}

func (s *SearchService) hydrateSearchResults(resp *search.SearchResponse, vaultID, userID string) (*search.SearchResponse, error) {
	indexedResultCount := len(resp.Contacts) + len(resp.Notes)
	contactIDs := make([]string, 0, len(resp.Contacts))
	for _, result := range resp.Contacts {
		contactIDs = append(contactIDs, result.ID)
	}
	var contacts []models.Contact
	if len(contactIDs) > 0 {
		if err := s.db.Where("id IN ? AND vault_id = ? AND listed = ?", contactIDs, vaultID, true).Find(&contacts).Error; err != nil {
			return nil, err
		}
	}
	nameByID := make(map[string]string, len(contacts))
	if len(contacts) > 0 {
		formatter, err := newContactNameFormatter(s.db, userID)
		if err != nil {
			return nil, err
		}
		for i := range contacts {
			name, err := formatter.format(&contacts[i], "")
			if err != nil {
				return nil, err
			}
			nameByID[contacts[i].ID] = name
		}
	}
	filteredContacts := resp.Contacts[:0]
	for _, result := range resp.Contacts {
		if name, ok := nameByID[result.ID]; ok {
			result.Name = name
			filteredContacts = append(filteredContacts, result)
		}
	}
	resp.Contacts = filteredContacts

	noteIDByResultID := make(map[string]uint, len(resp.Notes))
	noteIDs := make([]uint, 0, len(resp.Notes))
	for _, result := range resp.Notes {
		noteID, err := strconv.ParseUint(result.ID, 10, strconv.IntSize)
		if err != nil || noteID == 0 {
			continue
		}
		noteIDByResultID[result.ID] = uint(noteID)
		noteIDs = append(noteIDs, uint(noteID))
	}
	type visibleNote struct {
		ID        uint
		ContactID string
	}
	var notes []visibleNote
	if len(noteIDs) > 0 {
		// Note vault_id alone is insufficient: hidden, soft-deleted, or inconsistent contacts would produce invalid deep links.
		if err := s.db.Table("notes").
			Select("notes.id, notes.contact_id").
			Joins("JOIN contacts ON contacts.id = notes.contact_id").
			Where("notes.id IN ? AND notes.vault_id = ?", noteIDs, vaultID).
			Where("contacts.vault_id = ? AND contacts.listed = ? AND contacts.deleted_at IS NULL", vaultID, true).
			Scan(&notes).Error; err != nil {
			return nil, err
		}
	}
	noteByID := make(map[uint]visibleNote, len(notes))
	for _, note := range notes {
		noteByID[note.ID] = note
	}
	filteredNotes := resp.Notes[:0]
	for _, result := range resp.Notes {
		noteID, ok := noteIDByResultID[result.ID]
		if !ok {
			continue
		}
		note, ok := noteByID[noteID]
		if !ok {
			continue
		}
		result.ContactID = note.ContactID
		filteredNotes = append(filteredNotes, result)
	}
	resp.Notes = filteredNotes

	removedResultCount := indexedResultCount - len(resp.Contacts) - len(resp.Notes)
	if removedResultCount > 0 {
		resp.Total -= removedResultCount
		if resp.Total < 0 {
			resp.Total = 0
		}
	}
	return resp, nil
}

func (s *SearchService) IndexContact(contact *models.Contact) error {
	return s.publishContact(contact, false)
}

func (s *SearchService) publishContact(contact *models.Contact, moved bool) error {
	// A post-commit callback can be overtaken by an edit or move.
	if s.db != nil {
		return s.refreshBatch([]string{contact.ID}, moved)
	}
	s.publish.Lock()
	defer s.publish.Unlock()
	err := s.indexContact(contact)
	if err != nil && moved {
		// Invalidate the former vault's document before the next publisher.
		return errors.Join(err, s.engine.DeleteDocument("contact:"+contact.ID))
	}
	return err
}

func (s *SearchService) indexContact(contact *models.Contact) error {
	// Index all structured name terms. SearchForUser still formats the
	// result from the original components using the viewer's preferences.
	firstName := strings.TrimSpace(ptrToStr(contact.Prefix) + " " + ptrToStr(contact.FirstName) + " " + ptrToStr(contact.MiddleName))
	lastName := strings.TrimSpace(ptrToStr(contact.LastName) + " " + ptrToStr(contact.Suffix))
	nickname := strings.TrimSpace(ptrToStr(contact.Nickname) + " " + ptrToStr(contact.MaidenName))
	jobPosition := ptrToStr(contact.JobPosition)
	return s.engine.IndexContact(contact.ID, contact.VaultID, firstName, lastName, nickname, jobPosition)
}

// RefreshContacts runs after commit, never inside a rollback-capable
// import. Index failure must not invite a retry of an already saved batch.
func (s *SearchService) RefreshContacts(ids ...string) {
	if s == nil || s.engine == nil || len(ids) == 0 {
		return
	}
	if _, disabled := s.engine.(*search.NoopEngine); disabled {
		return
	}
	if s.db == nil {
		log.Print("Cannot refresh search without a database. Rebuild the search index.")
		return
	}
	for len(ids) > 0 {
		n := min(len(ids), 100)
		if err := s.refreshBatch(ids[:n], false); err != nil {
			log.Print("Failed to refresh imported contacts. Rebuild the search index.")
		}
		ids = ids[n:]
	}
}

func (s *SearchService) refreshBatch(ids []string, moved bool) error {
	if _, disabled := s.engine.(*search.NoopEngine); disabled {
		return nil
	}
	var contacts []models.Contact
	load := func() error {
		return s.db.Select("id", "vault_id", "prefix", "first_name", "middle_name", "last_name", "suffix", "nickname", "maiden_name", "job_position").Where("id IN ?", ids).Find(&contacts).Error
	}
	// Keep bulk reads outside the publication lock. A competing publisher
	// invalidates the snapshot, so refresh under the lock in that case.
	revision := s.contactRevision.Load()
	if err := load(); err != nil {
		return err
	}
	s.publish.Lock()
	defer s.publish.Unlock()
	defer s.contactRevision.Add(1)
	if revision != s.contactRevision.Load() {
		if err := load(); err != nil {
			return err
		}
	}
	var failures []error
	live := make(map[string]bool, len(contacts))
	for i := range contacts {
		live[contacts[i].ID] = true
		if err := s.indexContact(&contacts[i]); err != nil {
			if moved {
				err = errors.Join(err, s.engine.DeleteDocument("contact:"+contacts[i].ID))
			}
			failures = append(failures, err)
		}
	}
	for _, id := range ids {
		if !live[id] {
			if err := s.engine.DeleteDocument("contact:" + id); err != nil {
				failures = append(failures, err)
			}
		}
	}
	return errors.Join(failures...)
}

func (s *SearchService) IndexNote(note *models.Note) error {
	return s.publishNote(note, false)
}

// A contact is soft deleted; its notes can still exist when an old
// import callback completes or an administrator rebuilds the index.
func searchableNotes(db *gorm.DB) *gorm.DB {
	return db.Model(&models.Note{}).Joins("JOIN contacts c ON c.id = notes.contact_id AND c.vault_id = notes.vault_id AND c.deleted_at IS NULL")
}

func (s *SearchService) publishNote(note *models.Note, moved bool) error {
	s.publish.Lock()
	defer s.publish.Unlock()
	if s.db != nil {
		var current models.Note
		err := searchableNotes(s.db).First(&current, "notes.id = ?", note.ID).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return s.engine.DeleteDocument(fmt.Sprintf("note:%d", note.ID))
		}
		if err != nil {
			return err
		}
		note = &current
	}
	err := s.indexNote(note)
	if err != nil && moved {
		return errors.Join(err, s.engine.DeleteDocument(fmt.Sprintf("note:%d", note.ID)))
	}
	return err
}

func (s *SearchService) indexNote(note *models.Note) error {
	return s.engine.IndexNote(fmt.Sprintf("%d", note.ID), note.VaultID, note.ContactID, ptrToStr(note.Title), note.Body)
}

func (s *SearchService) DeleteContact(id string) error {
	s.publish.Lock()
	defer s.publish.Unlock()
	defer s.contactRevision.Add(1)
	return s.engine.DeleteDocument("contact:" + id)
}

func (s *SearchService) DeleteNote(id uint) error {
	s.publish.Lock()
	defer s.publish.Unlock()
	return s.engine.DeleteDocument(fmt.Sprintf("note:%d", id))
}

func (s *SearchService) indexAllContacts(db *gorm.DB) (int, error) {
	var contacts []models.Contact
	count := 0
	err := db.FindInBatches(&contacts, 100, func(_ *gorm.DB, _ int) error {
		for i := range contacts {
			if err := s.indexContact(&contacts[i]); err != nil {
				return fmt.Errorf("failed to index contact %s: %w", contacts[i].ID, err)
			}
			count++
		}
		return nil
	}).Error
	if bleve, ok := s.engine.(*search.BleveEngine); ok && err == nil {
		err = bleve.MarkStructuredNames()
	}
	return count, err
}

// RebuildIndex clears the search index and re-indexes all contacts and notes.
func (s *SearchService) RebuildIndex(db *gorm.DB) (int, int, error) {
	s.publish.Lock()
	defer s.publish.Unlock()
	defer s.contactRevision.Add(1)
	if err := s.engine.Rebuild(); err != nil {
		return 0, 0, fmt.Errorf("failed to rebuild index: %w", err)
	}

	contactCount, err := s.indexAllContacts(db)
	if err != nil {
		return contactCount, 0, fmt.Errorf("failed to rebuild contact index: %w", err)
	}
	var notes []models.Note
	if err := searchableNotes(db).Find(&notes).Error; err != nil {
		return contactCount, 0, fmt.Errorf("failed to load notes: %w", err)
	}
	noteCount := 0
	for i := range notes {
		if err := s.indexNote(&notes[i]); err != nil {
			return contactCount, noteCount, fmt.Errorf("failed to index note %d: %w", notes[i].ID, err)
		}
		noteCount++
	}

	return contactCount, noteCount, nil
}
