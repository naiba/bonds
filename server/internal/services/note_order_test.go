package services

import (
	"errors"
	"testing"
	"time"

	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
)

// createNotesAt creates one note per title; each next note is a minute newer.
func createNotesAt(t *testing.T, svc *NoteService, contactID, vaultID, userID string, titles ...string) map[string]uint {
	t.Helper()
	base := time.Date(2026, 1, 1, 9, 0, 0, 0, time.UTC)
	ids := make(map[string]uint, len(titles))
	for i, title := range titles {
		note, err := svc.Create(contactID, vaultID, userID, dto.CreateNoteRequest{Title: title, Body: title})
		if err != nil {
			t.Fatalf("Create %s failed: %v", title, err)
		}
		stamp := base.Add(time.Duration(i) * time.Minute)
		if err := svc.db.Model(&models.Note{}).Where("id = ?", note.ID).
			UpdateColumns(map[string]any{"created_at": stamp, "updated_at": stamp}).Error; err != nil {
			t.Fatalf("set timestamps of %s: %v", title, err)
		}
		ids[title] = note.ID
	}
	return ids
}

func listNoteTitles(t *testing.T, svc *NoteService, contactID, vaultID string, page, perPage int) []string {
	t.Helper()
	notes, _, err := svc.List(contactID, vaultID, page, perPage)
	if err != nil {
		t.Fatalf("List failed: %v", err)
	}
	titles := make([]string, len(notes))
	for i, note := range notes {
		titles[i] = note.Title
	}
	return titles
}

func assertNoteTitles(t *testing.T, got []string, want ...string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("expected notes %v, got %v", want, got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("expected notes %v, got %v", want, got)
		}
	}
}

func TestNoteListWithoutMovesStaysNewestFirstWithStableTies(t *testing.T) {
	svc, contactID, vaultID, userID := setupNoteTest(t)
	ids := createNotesAt(t, svc, contactID, vaultID, userID, "A", "B", "C")
	// Imported notes often share created_at; the newer id must win the tie so
	// pages never overlap or skip a note.
	same := time.Date(2026, 1, 1, 9, 0, 0, 0, time.UTC)
	if err := svc.db.Model(&models.Note{}).Where("id IN ?", []uint{ids["A"], ids["B"]}).
		UpdateColumn("created_at", same).Error; err != nil {
		t.Fatalf("set equal created_at: %v", err)
	}
	assertNoteTitles(t, listNoteTitles(t, svc, contactID, vaultID, 1, 15), "C", "B", "A")
}

// Issue #331: notes can be moved up and down; the order is stored on the
// server and does not touch the note's timestamps.
func TestMoveNoteSwapsWithNeighbourWithoutTouchingTimestamps(t *testing.T) {
	svc, contactID, vaultID, userID := setupNoteTest(t)
	ids := createNotesAt(t, svc, contactID, vaultID, userID, "A", "B", "C")
	var before models.Note
	if err := svc.db.First(&before, ids["A"]).Error; err != nil {
		t.Fatalf("load note: %v", err)
	}

	if _, err := svc.Move(ids["A"], contactID, vaultID, NoteMoveUp); err != nil {
		t.Fatalf("Move up failed: %v", err)
	}
	assertNoteTitles(t, listNoteTitles(t, svc, contactID, vaultID, 1, 15), "C", "A", "B")

	moved, err := svc.Move(ids["C"], contactID, vaultID, NoteMoveDown)
	if err != nil {
		t.Fatalf("Move down failed: %v", err)
	}
	if moved.ID != ids["C"] || moved.Title != "C" {
		t.Fatalf("expected the moved note in the response, got %+v", moved)
	}
	assertNoteTitles(t, listNoteTitles(t, svc, contactID, vaultID, 1, 15), "A", "C", "B")

	var after models.Note
	if err := svc.db.First(&after, ids["A"]).Error; err != nil {
		t.Fatalf("reload note: %v", err)
	}
	if !after.UpdatedAt.Equal(before.UpdatedAt) || !after.CreatedAt.Equal(before.CreatedAt) {
		t.Fatalf("moving changed timestamps: before %v/%v, after %v/%v",
			before.CreatedAt, before.UpdatedAt, after.CreatedAt, after.UpdatedAt)
	}
}

func TestMoveNoteAtListEndsKeepsOrder(t *testing.T) {
	svc, contactID, vaultID, userID := setupNoteTest(t)
	ids := createNotesAt(t, svc, contactID, vaultID, userID, "A", "B", "C")

	if _, err := svc.Move(ids["C"], contactID, vaultID, NoteMoveUp); err != nil {
		t.Fatalf("Move first note up failed: %v", err)
	}
	if _, err := svc.Move(ids["A"], contactID, vaultID, NoteMoveDown); err != nil {
		t.Fatalf("Move last note down failed: %v", err)
	}
	assertNoteTitles(t, listNoteTitles(t, svc, contactID, vaultID, 1, 15), "C", "B", "A")
}

func TestMoveNoteAcrossPages(t *testing.T) {
	svc, contactID, vaultID, userID := setupNoteTest(t)
	ids := createNotesAt(t, svc, contactID, vaultID, userID, "A", "B", "C", "D")
	assertNoteTitles(t, listNoteTitles(t, svc, contactID, vaultID, 2, 2), "B", "A")

	if _, err := svc.Move(ids["B"], contactID, vaultID, NoteMoveUp); err != nil {
		t.Fatalf("Move failed: %v", err)
	}
	assertNoteTitles(t, listNoteTitles(t, svc, contactID, vaultID, 1, 2), "D", "B")
	assertNoteTitles(t, listNoteTitles(t, svc, contactID, vaultID, 2, 2), "C", "A")
}

func TestNewNoteAfterMovesAppearsFirst(t *testing.T) {
	svc, contactID, vaultID, userID := setupNoteTest(t)
	ids := createNotesAt(t, svc, contactID, vaultID, userID, "A", "B")
	if _, err := svc.Move(ids["B"], contactID, vaultID, NoteMoveDown); err != nil {
		t.Fatalf("Move failed: %v", err)
	}
	createNotesAt(t, svc, contactID, vaultID, userID, "New")
	assertNoteTitles(t, listNoteTitles(t, svc, contactID, vaultID, 1, 15), "New", "A", "B")

	notes, _, err := svc.List(contactID, vaultID, 1, 15)
	if err != nil {
		t.Fatalf("List failed: %v", err)
	}
	if _, err := svc.Move(notes[0].ID, contactID, vaultID, NoteMoveDown); err != nil {
		t.Fatalf("Move new note failed: %v", err)
	}
	assertNoteTitles(t, listNoteTitles(t, svc, contactID, vaultID, 1, 15), "A", "New", "B")
}

func TestMoveNoteRejectsBadInput(t *testing.T) {
	svc, contactID, vaultID, userID := setupNoteTest(t)
	ids := createNotesAt(t, svc, contactID, vaultID, userID, "A", "B")

	if _, err := svc.Move(ids["A"], contactID, vaultID, "sideways"); !errors.Is(err, ErrInvalidNoteMoveDirection) {
		t.Fatalf("expected ErrInvalidNoteMoveDirection, got %v", err)
	}
	if _, err := svc.Move(999999, contactID, vaultID, NoteMoveUp); !errors.Is(err, ErrNoteNotFound) {
		t.Fatalf("expected ErrNoteNotFound, got %v", err)
	}
	other, err := NewContactService(svc.db).CreateContact(vaultID, userID, dto.CreateContactRequest{FirstName: "Other"})
	if err != nil {
		t.Fatalf("CreateContact failed: %v", err)
	}
	if _, err := svc.Move(ids["A"], other.ID, vaultID, NoteMoveUp); !errors.Is(err, ErrNoteNotFound) {
		t.Fatalf("expected ErrNoteNotFound for another contact's note, got %v", err)
	}
	assertNoteTitles(t, listNoteTitles(t, svc, contactID, vaultID, 1, 15), "B", "A")
}

// A merged-in note's position belonged to the duplicate's list; kept, it
// would interleave arbitrarily with the target's own order.
func TestMergeContactsClearsPositionsOfMergedNotes(t *testing.T) {
	svc, vaultID, userID, _ := setupContactTest(t)
	notes := NewNoteService(svc.db)
	target := models.Contact{VaultID: vaultID, FirstName: strPtrOrNil("Alice")}
	source := models.Contact{VaultID: vaultID, FirstName: strPtrOrNil("Alice")}
	for _, row := range []any{&target, &source} {
		if err := svc.db.Create(row).Error; err != nil {
			t.Fatal(err)
		}
	}
	targetIDs := createNotesAt(t, notes, target.ID, vaultID, userID, "T1", "T2")
	sourceIDs := createNotesAt(t, notes, source.ID, vaultID, userID, "S1", "S2")
	if _, err := notes.Move(targetIDs["T2"], target.ID, vaultID, NoteMoveDown); err != nil {
		t.Fatal(err)
	}
	if _, err := notes.Move(sourceIDs["S2"], source.ID, vaultID, NoteMoveDown); err != nil {
		t.Fatal(err)
	}

	if _, err := svc.MergeContacts(vaultID, userID, reviewedContactMerge(t, svc, vaultID, userID, target.ID, source.ID)); err != nil {
		t.Fatal(err)
	}

	var merged []models.Note
	if err := svc.db.Where("id IN ?", []uint{sourceIDs["S1"], sourceIDs["S2"]}).Find(&merged).Error; err != nil {
		t.Fatal(err)
	}
	for _, note := range merged {
		if note.ContactID != target.ID || note.Position != nil {
			t.Fatalf("expected merged note %d on the target without position, got contact %s position %v", note.ID, note.ContactID, note.Position)
		}
	}
	var kept models.Note
	if err := svc.db.First(&kept, targetIDs["T1"]).Error; err != nil {
		t.Fatal(err)
	}
	if kept.Position == nil || *kept.Position != 1 {
		t.Fatalf("expected the target's own order to stay, got position %v", kept.Position)
	}
}
