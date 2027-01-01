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
		// Upgrade in place. Repeating a failed batch by ID is safe and
		// preserves unrelated documents in an existing index.
		current, err := bleve.HasStructuredNames()
		if err == nil && !current {
			_, _, err = s.indexDocuments(db)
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
	var resp *search.SearchResponse
	err := ReadCalendarSnapshot(s.db, func(tx *gorm.DB) error {
		var err error
		if engine, ok := s.engine.(*search.BleveEngine); ok {
			resp, err = engine.SearchVisible(vaultID, query, perPage, offset, func(ids []string) (map[string]bool, error) {
				return visibleDocumentIDs(tx, vaultID, ids)
			})
		} else {
			resp, err = s.engine.Search(vaultID, query, perPage, offset)
		}
		if err != nil || resp == nil {
			return err
		}
		resp, err = hydrateSearchResults(tx, resp, vaultID, userID)
		return err
	})
	if err != nil {
		return nil, err
	}
	return resp, nil
}

func visibleDocumentIDs(db *gorm.DB, vaultID string, candidates []string) (map[string]bool, error) {
	var contacts []string
	var notes []uint
	for _, key := range candidates {
		kind, id, _ := strings.Cut(key, ":")
		switch kind {
		case "contact":
			contacts = append(contacts, id)
		case "note":
			if n, err := strconv.ParseUint(id, 10, strconv.IntSize); err == nil && n != 0 {
				notes = append(notes, uint(n))
			}
		}
	}
	visible := make(map[string]bool, len(candidates))
	if len(contacts) > 0 {
		var ids []string
		if err := db.Model(&models.Contact{}).Where("id IN ? AND vault_id = ? AND listed = ?", contacts, vaultID, true).Pluck("id", &ids).Error; err != nil {
			return nil, err
		}
		for _, id := range ids {
			visible["contact:"+id] = true
		}
	}
	if len(notes) > 0 {
		var ids []uint
		if err := searchableNotes(db).Where("notes.id IN ? AND notes.vault_id = ?", notes, vaultID).Pluck("notes.id", &ids).Error; err != nil {
			return nil, err
		}
		for _, id := range ids {
			visible[fmt.Sprintf("note:%d", id)] = true
		}
	}
	return visible, nil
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

func hydrateSearchResults(db *gorm.DB, resp *search.SearchResponse, vaultID, userID string) (*search.SearchResponse, error) {
	indexedResultCount := len(resp.Contacts) + len(resp.Notes)
	contactIDs := make([]string, 0, len(resp.Contacts))
	for _, result := range resp.Contacts {
		contactIDs = append(contactIDs, result.ID)
	}
	var contacts []models.Contact
	if len(contactIDs) > 0 {
		if err := db.Where("id IN ? AND vault_id = ? AND listed = ?", contactIDs, vaultID, true).Find(&contacts).Error; err != nil {
			return nil, err
		}
	}
	nameByID := make(map[string]string, len(contacts))
	if len(contacts) > 0 {
		formatter, err := newContactNameFormatter(db, userID)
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
		if err := searchableNotes(db).
			Select("notes.id, notes.contact_id").
			Where("notes.id IN ? AND notes.vault_id = ?", noteIDs, vaultID).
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
		return s.refreshBatch([]string{contact.ID})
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
		if err := s.refreshBatch(ids[:n]); err != nil {
			log.Print("Failed to refresh imported contacts. Rebuild the search index.")
		}
		ids = ids[n:]
	}
}

func (s *SearchService) refreshBatch(ids []string) error {
	return s.retryPublication(func() error { return s.publishContacts(ids) })
}

func (s *SearchService) publishContacts(ids []string) error {
	if _, disabled := s.engine.(*search.NoopEngine); disabled {
		return nil
	}
	var contacts []models.Contact
	load := func() error {
		return s.db.Select("id", "vault_id", "prefix", "first_name", "middle_name", "last_name", "suffix", "nickname", "maiden_name", "job_position").Where("id IN ? AND listed = ?", ids, true).Find(&contacts).Error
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

// Publication happens after commit. Retry from the current database state,
// never by replaying the write or publishing a stale callback payload.
// A second failure must invalidate even a previously complete Bleve index.
func (s *SearchService) retryPublication(publish func() error) error {
	err := publish()
	if err == nil || s.db == nil {
		return err
	}
	if err = publish(); err != nil {
		if engine, ok := s.engine.(*search.BleveEngine); ok {
			err = errors.Join(err, engine.RequireRefresh())
		}
		log.Print("Search publication failed. Restart or rebuild the search index.")
	}
	return err
}

func (s *SearchService) refreshOwnership(ids []string) error {
	if _, disabled := s.engine.(*search.NoopEngine); disabled {
		return nil
	}
	return errors.Join(s.refreshBatch(ids), s.refreshContactNotes(ids))
}

// Include hidden notes: publishing them evicts their old documents.
func (s *SearchService) refreshContactNotes(ids []string) error {
	var notes []models.Note
	if err := s.retryPublication(func() error {
		return s.db.Select("id").Where("contact_id IN ?", ids).Find(&notes).Error
	}); err != nil {
		return err
	}
	var failures []error
	for i := range notes {
		if err := s.IndexNote(&notes[i]); err != nil {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}

func (s *SearchService) IndexNote(note *models.Note) error {
	if _, disabled := s.engine.(*search.NoopEngine); disabled {
		return nil
	}
	return s.retryPublication(func() error { return s.publishNote(note, false) })
}

const visibleNoteOwner = "c.id = notes.contact_id AND c.vault_id = notes.vault_id AND c.deleted_at IS NULL AND c.listed = ?"

// A contact is soft deleted; its notes can still exist when an old
// import callback completes or an administrator rebuilds the index.
func searchableNotes(db *gorm.DB) *gorm.DB {
	return db.Model(&models.Note{}).Joins("JOIN contacts c ON "+visibleNoteOwner, true)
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

// Upgrading an existing index must also evict previously indexed hidden
// rows. Rebuilding and upgrading use the same ownership rules.
func (s *SearchService) indexDocuments(db *gorm.DB) (int, int, error) {
	var contacts []models.Contact
	contactCount, noteCount := 0, 0
	err := db.Unscoped().FindInBatches(&contacts, 100, func(_ *gorm.DB, _ int) error {
		for i := range contacts {
			c := &contacts[i]
			if !c.Listed || c.DeletedAt.Valid {
				if err := s.engine.DeleteDocument("contact:" + c.ID); err != nil {
					return err
				}
				continue
			}
			if err := s.indexContact(c); err != nil {
				return fmt.Errorf("failed to index contact %s: %w", c.ID, err)
			}
			contactCount++
		}
		return nil
	}).Error
	if err != nil {
		return contactCount, 0, fmt.Errorf("failed to rebuild contact index: %w", err)
	}

	var notes []struct {
		models.Note
		Visible bool
	}
	// Let GORM derive the batch cursor from the projection. Using Note as
	// the model reads the embedded struct instead of its ID after row 100.
	err = db.Table("notes").Select("notes.*, c.id IS NOT NULL AS visible").
		Joins("LEFT JOIN contacts c ON "+visibleNoteOwner, true).
		FindInBatches(&notes, 100, func(_ *gorm.DB, _ int) error {
			for i := range notes {
				n := &notes[i]
				if !n.Visible {
					if err := s.engine.DeleteDocument(fmt.Sprintf("note:%d", n.ID)); err != nil {
						return err
					}
					continue
				}
				if err := s.indexNote(&n.Note); err != nil {
					return fmt.Errorf("failed to index note %d: %w", n.ID, err)
				}
				noteCount++
			}
			return nil
		}).Error
	if err != nil {
		return contactCount, noteCount, fmt.Errorf("failed to rebuild note index: %w", err)
	}
	if bleve, ok := s.engine.(*search.BleveEngine); ok {
		err = bleve.MarkStructuredNames()
	}
	return contactCount, noteCount, err
}

// RebuildIndex clears the search index and re-indexes all contacts and notes.
func (s *SearchService) RebuildIndex(db *gorm.DB) (int, int, error) {
	s.publish.Lock()
	defer s.publish.Unlock()
	defer s.contactRevision.Add(1)
	if err := s.engine.Rebuild(); err != nil {
		return 0, 0, fmt.Errorf("failed to rebuild index: %w", err)
	}

	return s.indexDocuments(db)
}
