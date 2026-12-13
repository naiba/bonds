package services

import (
	"errors"
	"math"
	"strings"

	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/markdown"
	"github.com/naiba/bonds/internal/models"
	"github.com/naiba/bonds/pkg/response"
	"gorm.io/gorm"
)

var ErrNoteNotFound = errors.New("note not found")
var ErrInvalidNoteMoveDirection = errors.New("invalid note move direction")

const (
	NoteMoveUp   = "up"
	NoteMoveDown = "down"
)

// noteListOrder is the order of a contact's notes. Notes that were never
// reordered (position NULL: new, imported or merged in) come first, newest
// first, exactly as before reordering existed; reordered notes follow in the
// user's order. The id breaks created_at ties so pages never overlap.
const noteListOrder = "CASE WHEN position IS NULL THEN 0 ELSE 1 END, position ASC, created_at DESC, id DESC"

type NoteService struct {
	db            *gorm.DB
	feedRecorder  *FeedRecorder
	searchService *SearchService
}

func NewNoteService(db *gorm.DB) *NoteService {
	return &NoteService{db: db}
}

func (s *NoteService) SetFeedRecorder(fr *FeedRecorder) {
	s.feedRecorder = fr
}

func (s *NoteService) SetSearchService(ss *SearchService) {
	s.searchService = ss
}

func (s *NoteService) List(contactID, vaultID string, page, perPage int) ([]dto.NoteResponse, response.Meta, error) {
	if err := validateContactBelongsToVault(s.db, contactID, vaultID); err != nil {
		return nil, response.Meta{}, err
	}

	query := s.db.Where("contact_id = ?", contactID)

	var total int64
	if err := query.Model(&models.Note{}).Count(&total).Error; err != nil {
		return nil, response.Meta{}, err
	}

	if page < 1 {
		page = 1
	}
	if perPage < 1 {
		perPage = 15
	}
	offset := (page - 1) * perPage

	var notes []models.Note
	if err := query.Offset(offset).Limit(perPage).Order(noteListOrder).Find(&notes).Error; err != nil {
		return nil, response.Meta{}, err
	}
	result := make([]dto.NoteResponse, len(notes))
	for i, n := range notes {
		result[i] = toNoteResponse(&n)
	}

	meta := response.Meta{
		Page:       page,
		PerPage:    perPage,
		Total:      total,
		TotalPages: int(math.Ceil(float64(total) / float64(perPage))),
	}
	return result, meta, nil
}

func (s *NoteService) Create(contactID, vaultID, authorID string, req dto.CreateNoteRequest) (*dto.NoteResponse, error) {
	if !markdown.IsValidFormat(req.BodyFormat) {
		return nil, ErrInvalidContentFormat
	}
	if err := validateContactBelongsToVault(s.db, contactID, vaultID); err != nil {
		return nil, err
	}
	note := models.Note{
		ContactID:  contactID,
		VaultID:    vaultID,
		AuthorID:   strPtrOrNil(authorID),
		Title:      strPtrOrNil(strings.TrimSpace(req.Title)),
		Body:       req.Body,
		BodyFormat: markdown.NormalizeFormat(req.BodyFormat),
		EmotionID:  req.EmotionID,
	}
	if err := s.db.Transaction(func(tx *gorm.DB) error {
		live, err := lockContentContacts(tx, vaultID, []string{contactID}, req.Body, note.BodyFormat)
		if err != nil {
			return err
		}
		if err := validateContentMentions(req.Body, note.BodyFormat, "", "", live); err != nil {
			return err
		}
		if err := tx.Create(&note).Error; err != nil {
			return err
		}
		if err := syncContentFileReferences(tx, vaultID, models.ContentOwnerNote, note.ID, note.Body, note.BodyFormat); err != nil {
			return err
		}
		if s.feedRecorder != nil {
			entityType := "Note"
			if err := NewFeedRecorder(tx).Record(contactID, authorID, ActionNoteCreated, "Created a note", &note.ID, &entityType); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return nil, err
	}

	if s.searchService != nil {
		s.searchService.IndexNote(&note)
	}

	resp := toNoteResponse(&note)
	return &resp, nil
}

func (s *NoteService) Update(id uint, contactID, vaultID string, req dto.UpdateNoteRequest) (*dto.NoteResponse, error) {
	if !markdown.IsValidFormat(req.BodyFormat) {
		return nil, ErrInvalidContentFormat
	}
	if err := validateContactBelongsToVault(s.db, contactID, vaultID); err != nil {
		return nil, err
	}
	var note models.Note
	if err := s.db.Transaction(func(tx *gorm.DB) error {
		live, err := lockContentContacts(tx, vaultID, []string{contactID}, req.Body, req.BodyFormat)
		if err != nil {
			return err
		}
		if err := tx.Where("id = ? AND contact_id = ? AND vault_id = ?", id, contactID, vaultID).First(&note).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrNoteNotFound
			}
			return err
		}
		format := req.BodyFormat
		if format == "" {
			format = note.BodyFormat
		}
		if err := validateContentMentions(req.Body, format, note.Body, note.BodyFormat, live); err != nil {
			return err
		}
		note.Title = strPtrOrNil(strings.TrimSpace(req.Title))
		note.Body = req.Body
		if req.BodyFormat != "" {
			note.BodyFormat = markdown.NormalizeFormat(req.BodyFormat)
		} else {
			note.BodyFormat = markdown.NormalizeFormat(note.BodyFormat)
		}
		note.EmotionID = req.EmotionID
		if err := updateContactRecord(tx, &note, contactID, vaultID, ErrNoteNotFound, "title", "body", "body_format", "emotion_id"); err != nil {
			return err
		}
		if err := syncContentFileReferences(tx, vaultID, models.ContentOwnerNote, note.ID, note.Body, note.BodyFormat); err != nil {
			return err
		}

		if s.feedRecorder != nil {
			entityType := "Note"
			if err := NewFeedRecorder(tx).Record(contactID, "", ActionNoteUpdated, "Updated a note", &note.ID, &entityType); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return nil, err
	}

	if s.searchService != nil {
		s.searchService.IndexNote(&note)
	}

	resp := toNoteResponse(&note)
	return &resp, nil
}

// Move swaps a note with its neighbour in the contact's list. The whole list is
// renumbered 1..n in the new order, so the order holds across pages and notes
// that were never ordered get a position at the first move. Moving the first
// note up or the last note down changes nothing. Timestamps stay untouched.
func (s *NoteService) Move(id uint, contactID, vaultID, direction string) (*dto.NoteResponse, error) {
	if direction != NoteMoveUp && direction != NoteMoveDown {
		return nil, ErrInvalidNoteMoveDirection
	}
	if err := validateContactBelongsToVault(s.db, contactID, vaultID); err != nil {
		return nil, err
	}
	var moved models.Note
	if err := s.db.Transaction(func(tx *gorm.DB) error {
		// Serializes concurrent moves of the same contact's notes.
		if err := lockContactsBelongToVault(tx, []string{contactID}, vaultID); err != nil {
			return err
		}
		var notes []models.Note
		if err := tx.Select("id", "position").Where("contact_id = ? AND vault_id = ?", contactID, vaultID).
			Order(noteListOrder).Find(&notes).Error; err != nil {
			return err
		}
		index := -1
		for i := range notes {
			if notes[i].ID == id {
				index = i
				break
			}
		}
		if index < 0 {
			return ErrNoteNotFound
		}
		neighbour := index - 1
		if direction == NoteMoveDown {
			neighbour = index + 1
		}
		if neighbour >= 0 && neighbour < len(notes) {
			notes[index], notes[neighbour] = notes[neighbour], notes[index]
		}
		for i := range notes {
			position := i + 1
			if notes[i].Position != nil && *notes[i].Position == position {
				continue
			}
			// UpdateColumn: reordering is not an edit, updated_at must not change.
			if err := tx.Model(&models.Note{}).Where("id = ?", notes[i].ID).
				UpdateColumn("position", position).Error; err != nil {
				return err
			}
		}
		return tx.First(&moved, id).Error
	}); err != nil {
		return nil, err
	}
	resp := toNoteResponse(&moved)
	return &resp, nil
}

func (s *NoteService) Delete(id uint, contactID, vaultID string) error {
	if err := validateContactBelongsToVault(s.db, contactID, vaultID); err != nil {
		return err
	}
	if err := s.db.Transaction(func(tx *gorm.DB) error {
		if err := lockContactsBelongToVault(tx, []string{contactID}, vaultID); err != nil {
			return err
		}
		var note models.Note
		if err := tx.Where("id = ? AND contact_id = ? AND vault_id = ?", id, contactID, vaultID).First(&note).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrNoteNotFound
			}
			return err
		}
		if err := tx.Where("vault_id = ? AND owner_type = ? AND owner_id = ?", vaultID, models.ContentOwnerNote, id).
			Delete(&models.ContentFileReference{}).Error; err != nil {
			return err
		}
		if err := tx.Delete(&note).Error; err != nil {
			return err
		}

		if s.feedRecorder != nil {
			entityType := "Note"
			if err := NewFeedRecorder(tx).Record(contactID, "", ActionNoteDeleted, "Deleted a note", &id, &entityType); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return err
	}

	if s.searchService != nil {
		s.searchService.DeleteNote(id)
	}

	return nil
}

func toNoteResponse(n *models.Note) dto.NoteResponse {
	return dto.NoteResponse{
		ID:           n.ID,
		ContactID:    n.ContactID,
		VaultID:      n.VaultID,
		AuthorID:     ptrToStr(n.AuthorID),
		Title:        ptrToStr(n.Title),
		Body:         n.Body,
		BodyFormat:   markdown.NormalizeFormat(n.BodyFormat),
		RenderedBody: markdown.Render(n.Body, n.BodyFormat),
		EmotionID:    n.EmotionID,
		CreatedAt:    n.CreatedAt,
		UpdatedAt:    n.UpdatedAt,
	}
}
