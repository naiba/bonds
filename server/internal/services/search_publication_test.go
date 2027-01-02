package services

import (
	"errors"
	"sync/atomic"
	"testing"

	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
	"github.com/naiba/bonds/internal/search"
	"gorm.io/gorm"
)

func TestSearchStructuredNameUpgrade(t *testing.T) {
	move, id, source, other, user := setupContactMoveTest(t)
	db := move.db
	path := t.TempDir() + "/names.bleve"
	open := func() *search.BleveEngine {
		engine, err := search.NewBleveEngine(path)
		checkDavPublication(t, err)
		return engine
	}
	checkDavPublication(t, db.Model(&models.Contact{}).Where("id=?", id).Updates(map[string]any{"middle_name": "Iris", "prefix": "Professor", "suffix": "Emeritus", "maiden_name": "Hawthorn"}).Error)
	old := open()
	checkDavPublication(t, old.IndexContact(id, source, "John", "", "", ""))
	checkDavPublication(t, old.IndexNote("1", source, id, "Memo", "Orchard"))
	checkDavPublication(t, old.Close())

	// Interrupted upgrades must not be acknowledged. Reopen the same
	// persisted index twice, without editing the contact or calling rebuild.
	var reads atomic.Int32
	checkDavPublication(t, db.Callback().Query().Before("gorm:query").Register("search:upgrade", func(tx *gorm.DB) {
		if tx.Statement.Table == "contacts" && reads.Add(1) == 1 {
			tx.AddError(errors.New("interrupted contact read"))
		}
	}))
	interrupted := open()
	NewSearchServiceWithDB(db, interrupted)
	checkDavPublication(t, interrupted.Close())
	if reads.Load() != 1 {
		t.Errorf("upgrade never read existing contacts")
	}
	for pass := range 2 {
		engine := open()
		svc := NewSearchServiceWithDB(db, engine)
		if reads.Load() != 2 {
			t.Errorf("startup %d: %d contact scans, expected one interrupted and one successful", pass, reads.Load())
		}
		for _, q := range []string{"Iris", "Professor", "Emeritus", "John", "Hawthorn"} {
			result, err := svc.Search(source, q, 1, 10)
			checkDavPublication(t, err)
			if len(result.Contacts) != 1 || result.Contacts[0].ID != id {
				t.Errorf("startup %d: missing %s", pass, q)
			}
			isolated, err := svc.Search(other, q, 1, 10)
			checkDavPublication(t, err)
			if isolated.Total != 0 {
				t.Fatal("cross-vault hit")
			}
		}
		notes, err := svc.Search(source, "Orchard", 1, 10)
		checkDavPublication(t, err)
		if len(notes.Notes) != 1 || notes.Notes[0].ID != "1" {
			t.Fatal("upgrade lost existing note")
		}
		checkDavPublication(t, engine.Close())
	}
	checkDavPublication(t, db.Callback().Query().Remove("search:upgrade"))
	current := open()
	defer current.Close()
	result, err := NewSearchServiceWithDB(db, current).SearchForUser(source, user, "Iris", 1, 10)
	checkDavPublication(t, err)
	if len(result.Contacts) != 1 || result.Contacts[0].ID != id {
		t.Fatal("stored contact not visible after upgrade")
	}
}

func TestSearchDelayedImportPublication(t *testing.T) {
	for _, operation := range []string{"move", "rename", "delete"} {
		t.Run(operation, func(t *testing.T) {
			move, id, source, target, user := setupContactMoveTest(t)
			db := move.db
			engine, err := search.NewBleveEngine(t.TempDir() + "/publication.bleve")
			checkDavPublication(t, err)
			defer engine.Close()
			index := NewSearchServiceWithDB(db, engine)
			svc := NewContactService(db)
			svc.SetSearchService(index)
			move.SetSearchService(index)
			var original models.Contact
			checkDavPublication(t, db.First(&original, "id=?", id).Error)
			read, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
			var held atomic.Bool
			checkDavPublication(t, db.Callback().Query().After("gorm:query").Register("search:read", func(tx *gorm.DB) {
				if tx.Statement.Table == "contacts" && tx.RowsAffected == 1 && held.CompareAndSwap(false, true) {
					close(read)
					<-release
				}
			}))
			go func() { defer close(done); index.RefreshContacts(id) }()
			select {
			case <-read:
			case <-done:
				t.Fatal("no import read")
			}
			wantVault, wantName := target, "John"
			switch operation {
			case "move":
				_, err = move.Move(id, source, target, user)
			case "delete":
				err = svc.DeleteContact(id, source)
			case "rename":
				_, err = svc.UpdateContact(id, source, user, dto.UpdateContactRequest{FirstName: "Iris"})
				wantVault, wantName = source, "Iris"
			}
			close(release)
			<-done
			checkDavPublication(t, err)
			checkDavPublication(t, db.Callback().Query().Remove("search:read"))
			verify := func(stage string) {
				for _, vault := range []string{source, target} {
					for _, query := range []string{"John", "Iris"} {
						want := 0
						if operation != "delete" && vault == wantVault && query == wantName {
							want = 1
						}
						raw, err := index.Search(vault, query, 1, 20)
						checkDavPublication(t, err)
						visible, err := index.SearchForUser(vault, user, query, 1, 20)
						checkDavPublication(t, err)
						if raw.Total != want || len(visible.Contacts) != want || want == 1 && visible.Contacts[0].ID != id {
							t.Errorf("%s source=%t %s indexed=%d visible=%d want=%d", stage, vault == source, query, raw.Total, len(visible.Contacts), want)
						}
					}
				}
			}
			verify("delayed import")
			checkDavPublication(t, index.IndexContact(&original))
			verify("delayed profile")
		})
	}
}

func TestSearchDelayedNotePublication(t *testing.T) {
	move, id, source, target, user := setupContactMoveTest(t)
	db := move.db
	engine, err := search.NewBleveEngine(t.TempDir() + "/notes.bleve")
	checkDavPublication(t, err)
	defer engine.Close()
	index := NewSearchServiceWithDB(db, engine)
	move.SetSearchService(index)
	contacts := NewContactService(db)
	contacts.SetSearchService(index)
	notes := NewNoteService(db)
	notes.SetSearchService(index)
	note, err := notes.Create(id, source, user, dto.CreateNoteRequest{Body: "Orchard"})
	checkDavPublication(t, err)
	var snapshot models.Note
	checkDavPublication(t, db.First(&snapshot, note.ID).Error)
	_, err = move.Move(id, source, target, user)
	checkDavPublication(t, err)
	for _, deleted := range []bool{false, true} {
		if deleted {
			checkDavPublication(t, contacts.DeleteContact(id, target))
		}
		// A CSV or note callback may still hold the pre-move document.
		checkDavPublication(t, index.IndexNote(&snapshot))
		for _, vault := range []string{source, target} {
			raw, err := index.Search(vault, "Orchard", 1, 10)
			checkDavPublication(t, err)
			visible, err := index.SearchForUser(vault, user, "Orchard", 1, 10)
			checkDavPublication(t, err)
			want := 0
			if !deleted && vault == target {
				want = 1
			}
			if raw.Total != want || len(visible.Notes) != want || want == 1 && visible.Notes[0].ContactID != id {
				t.Errorf("deleted=%t target=%t indexed=%d visible=%d want=%d", deleted, vault == target, raw.Total, len(visible.Notes), want)
			}
		}
	}
	contactsIndexed, notesIndexed, err := index.RebuildIndex(db)
	checkDavPublication(t, err)
	if contactsIndexed != 0 || notesIndexed != 0 {
		t.Fatalf("rebuilt deleted documents: %d contacts and %d notes", contactsIndexed, notesIndexed)
	}
}
