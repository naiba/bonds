package services

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/emersion/go-vcard"
	"github.com/emersion/go-webdav/carddav"
	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
	"github.com/naiba/bonds/internal/search"
	"gorm.io/gorm"
)

func openSearchIndex(t *testing.T, path string) *search.BleveEngine {
	t.Helper()
	engine, err := search.NewBleveEngine(path)
	checkDavPublication(t, err)
	return engine
}

func checkSearchCount(t *testing.T, index *SearchService, vault, user, term string, want int) {
	t.Helper()
	raw, err := index.Search(vault, term, 1, 20)
	checkDavPublication(t, err)
	visible, err := index.SearchForUser(vault, user, term, 1, 20)
	checkDavPublication(t, err)
	if raw.Total != want || visible.Total != want || len(visible.Contacts)+len(visible.Notes) != want {
		t.Errorf("%s indexed=%d visible=%d hits=%d want=%d", term, raw.Total, visible.Total, len(visible.Contacts)+len(visible.Notes), want)
	}
}

func TestSearchRemoteDeletion(t *testing.T) {
	for _, both := range []bool{true, false} {
		t.Run(fmt.Sprintf("both=%t", both), func(t *testing.T) {
			push, books, cards, contacts, vault, user, _ := setupDavPushTest(t)
			db := push.db
			engine := openSearchIndex(t, t.TempDir()+"/deletion")
			defer engine.Close()
			index := NewSearchServiceWithDB(db, engine)
			contacts.SetSearchService(index)
			cards.SetSearchService(index)
			notes := NewNoteService(db)
			notes.SetSearchService(index)
			contact, err := contacts.CreateContact(vault, user, dto.CreateContactRequest{FirstName: "Dahlia"})
			checkDavPublication(t, err)
			other, err := contacts.CreateContact(vault, user, dto.CreateContactRequest{FirstName: "Willow"})
			checkDavPublication(t, err)
			for _, id := range []string{contact.ID, contact.ID, other.ID} {
				_, err = notes.Create(id, vault, user, dto.CreateNoteRequest{Body: "Meadow"})
				checkDavPublication(t, err)
			}
			sub := createPushSubscription(t, books, vault, user, SyncWayBoth)
			createPushSubscription(t, books, vault, user, SyncWayBoth)
			puts, deletes := 0, 0
			factory := &mockCardDAVClientFactory{client: &mockCardDAVClient{
				putAddrObjFn: func(_ context.Context, path string, _ vcard.Card) (*carddav.AddressObject, error) {
					puts++
					return &carddav.AddressObject{Path: path, ETag: "confirmed"}, nil
				},
				syncCollFn: func(context.Context, string, *carddav.SyncQuery) (*carddav.SyncResponse, error) {
					return &carddav.SyncResponse{SyncToken: "removed", Deleted: []string{"/contacts/" + contact.ID + ".vcf"}}, nil
				},
				removeAllFn: func(context.Context, string) error { deletes++; return nil },
			}}
			push.SetClientFactory(factory)
			push.PushContactChange(contact.ID, vault)
			if puts != 2 {
				t.Fatalf("published %d cards", puts)
			}
			if !both {
				checkDavPublication(t, db.Model(&models.AddressBookSubscription{}).Where("id=?", sub.ID).Update("sync_way", SyncWayPull).Error)
			}
			checkDavPublication(t, db.Model(&models.AddressBookSubscription{}).Where("id=?", sub.ID).Update("distant_sync_token", "published").Error)
			pull := NewDavSyncService(db, books, cards)
			pull.SetClientFactory(factory)
			failed := false
			checkDavPublication(t, db.Callback().Delete().After("gorm:delete").Register("search:rollback", func(tx *gorm.DB) {
				if tx.Statement.Table == "contacts" && !failed {
					failed = true
					tx.AddError(errors.New("interrupt deletion"))
				}
			}))
			for pass := range 3 {
				r, err := pull.SyncSubscription(t.Context(), sub.ID, vault)
				checkDavPublication(t, err)
				t.Logf("pass=%d errors=%d deleted=%d remote deletes=%d", pass, r.Errors, r.Deleted, deletes)
				if failed != both || (r.Errors == 1) != (both && pass == 0) || (r.Deleted == 1) != (both && pass == 1) || r.Errors > 1 || r.Deleted > 1 || deletes != 0 {
					t.Fatalf("unexpected deletion result %+v", r)
				}
				want := 1
				if both && pass > 0 {
					want = 0
				}
				calendarRowCount(t, db.Where("id=?", contact.ID), &models.Contact{}, int64(want))
				calendarRowCount(t, db.Where("contact_id=? AND retiring_uid IS NOT NULL", contact.ID), &models.ContactSubscriptionState{}, 0)
				checkSearchCount(t, index, vault, user, "Dahlia", want)
				checkSearchCount(t, index, vault, user, "Meadow", 1+2*want)
				page, err := index.SearchForUser(vault, user, "Meadow", 1, 1)
				checkDavPublication(t, err)
				if page.Total != 1+2*want || len(page.Notes) != 1 || want == 0 && page.Notes[0].ContactID != other.ID {
					t.Errorf("unexpected first page %+v", page)
				}
			}
		})
	}
}

func TestSearchMoveReadRecovery(t *testing.T) {
	for _, stage := range []string{"contact", "competing edit", "competing publication", "note list", "note", "restart"} {
		t.Run(stage, func(t *testing.T) {
			move, id, source, target, user := setupContactMoveTest(t)
			db := move.db
			path := t.TempDir() + "/move"
			engine := openSearchIndex(t, path)
			index := NewSearchServiceWithDB(db, engine)
			move.SetSearchService(index)
			notes := NewNoteService(db)
			notes.SetSearchService(index)
			_, err := notes.Create(id, source, user, dto.CreateNoteRequest{Body: "Orchard"})
			checkDavPublication(t, err)
			checkSearchCount(t, index, source, user, "John", 1)
			checkSearchCount(t, index, source, user, "Orchard", 1)
			failures := 0
			edited, editing := false, false
			// Complete a newer publication between the unlocked read and the
			// revision check. Interrupt the older publisher's next read only.
			checkDavPublication(t, db.Callback().Query().After("gorm:query").Register("search:move", func(tx *gorm.DB) {
				if _, inTx := tx.Statement.ConnPool.(*sql.Tx); inTx || editing || failures > 0 && stage != "restart" {
					return
				}
				var interrupt bool
				switch rows := tx.Statement.Dest.(type) {
				case *[]models.Contact:
					if (stage == "competing edit" || stage == "competing publication") && !edited && len(*rows) == 1 && (*rows)[0].VaultID == target {
						editing = true
						if stage == "competing publication" {
							index.RefreshContacts("unrelated")
						} else {
							contacts := NewContactService(db)
							contacts.SetSearchService(index)
							_, err := contacts.UpdateContact(id, target, user, dto.UpdateContactRequest{FirstName: "Magnolia"})
							checkDavPublication(t, err)
						}
						editing = false
						edited = true
						return
					}
					interrupt = stage == "contact" || edited || stage == "restart"
				case *[]models.Note:
					interrupt = stage == "note list" || stage == "restart"
				case *models.Note:
					interrupt = stage == "note" || stage == "restart"
				}
				if interrupt {
					failures++
					tx.AddError(errors.New("search read interrupted"))
				}
			}))
			receipt, err := move.Move(id, source, target, user)
			checkDavPublication(t, err)
			checkDavPublication(t, db.Callback().Query().Remove("search:move"))
			t.Logf("interrupted reads=%d newer edit=%t", failures, edited)
			if failures == 0 || (stage == "competing edit" || stage == "competing publication") && !edited || receipt.ID != id || receipt.VaultID != target {
				t.Fatal("missing fault or move receipt")
			}
			calendarRowCount(t, db.Where("id=? AND vault_id=?", id, target), &models.Contact{}, 1)
			calendarRowCount(t, db.Where("contact_id=? AND vault_id=?", id, target), &models.Note{}, 1)
			if stage == "restart" {
				for _, term := range []string{"John", "Orchard"} {
					r, err := index.SearchForUser(source, user, term, 2, 1)
					checkDavPublication(t, err)
					if r.Total != 0 {
						t.Errorf("source still counts %s after failed reads", term)
					}
				}
				checkDavPublication(t, engine.Close())
				engine = openSearchIndex(t, path)
				index = NewSearchServiceWithDB(db, engine)
			}
			defer engine.Close()
			name := "John"
			if stage == "competing edit" {
				name = "Magnolia"
				checkSearchCount(t, index, target, user, "John", 0)
			}
			checkSearchCount(t, index, source, user, "John", 0)
			checkSearchCount(t, index, source, user, "Orchard", 0)
			checkSearchCount(t, index, target, user, name, 1)
			checkSearchCount(t, index, target, user, "Orchard", 1)
		})
	}
}

func TestSearchVisiblePagination(t *testing.T) {
	move, id, vault, other, user := setupContactMoveTest(t)
	db := move.db
	checkDavPublication(t, db.Model(&models.Contact{}).Where("id=?", id).Update("middle_name", "Clover").Error)
	visible := models.Note{ContactID: id, VaultID: vault, Body: "Clover"}
	checkDavPublication(t, db.Create(&visible).Error)
	hidden, err := createExternalRelationshipContact(db, vault, "Clover")
	checkDavPublication(t, err)
	private := models.Note{ContactID: hidden.ID, VaultID: vault, Body: "Clover"}
	checkDavPublication(t, db.Create(&private).Error)
	path := t.TempDir() + "/visibility"
	engine := openSearchIndex(t, path)
	seedHidden := func() {
		checkDavPublication(t, engine.IndexContact(hidden.ID, vault, "Clover", "", "", ""))
		checkDavPublication(t, engine.IndexNote(fmt.Sprint(private.ID), vault, hidden.ID, "", private.Body))
	}
	seedHidden()
	checkDavPublication(t, engine.IndexNote(fmt.Sprint(visible.ID), vault, id, "", visible.Body))
	checkDavPublication(t, engine.Close())
	engine = openSearchIndex(t, path)
	defer engine.Close()
	index := NewSearchServiceWithDB(db, engine)
	contacts := NewContactService(db)
	contacts.SetSearchService(index)
	verify := func(stage string, listed, stale bool) {
		t.Helper()
		want := 0
		if listed {
			want = 2
		}
		if !stale {
			checkSearchCount(t, index, vault, user, "Clover", want)
		}
		seenContact, seenNote := false, false
		for page := 1; page <= 3; page++ {
			r, err := index.SearchForUser(vault, user, "Clover", page, 1)
			checkDavPublication(t, err)
			count := len(r.Contacts) + len(r.Notes)
			t.Logf("%s page=%d hits=%d total=%d", stage, page, count, r.Total)
			if r.Total != want || count > 1 || (count == 1) != (page <= want) {
				t.Errorf("%s page %d total=%d count=%d want total=%d", stage, page, r.Total, count, want)
			}
			for _, hit := range r.Contacts {
				if hit.ID != id || seenContact {
					t.Errorf("wrong contact %+v", hit)
				}
				seenContact = true
			}
			for _, hit := range r.Notes {
				if hit.ID != fmt.Sprint(visible.ID) || hit.ContactID != id || seenNote {
					t.Errorf("wrong note %+v", hit)
				}
				seenNote = true
			}
		}
		if seenContact != listed || seenNote != listed {
			t.Errorf("%s missing or unexpected hits", stage)
		}
		checkSearchCount(t, index, other, user, "Clover", 0)
	}
	verify("upgrade", true, false)
	seedHidden()
	verify("stale documents", true, true)
	c, n, err := index.RebuildIndex(db)
	checkDavPublication(t, err)
	if c != 1 || n != 1 {
		t.Errorf("rebuilt %d contacts %d notes", c, n)
	}
	verify("rebuild", true, false)
	checkDavPublication(t, db.Callback().Update().After("gorm:update").Register("search:archive", func(tx *gorm.DB) {
		if tx.Statement.Table == "contacts" {
			tx.AddError(errors.New("archive interrupted"))
		}
	}))
	_, err = contacts.ToggleArchive(id, vault, user)
	if err == nil {
		t.Fatal("archive fault missed")
	}
	checkDavPublication(t, db.Callback().Update().Remove("search:archive"))
	verify("archive rollback", true, false)
	for _, listed := range []bool{false, true} {
		r, err := contacts.ToggleArchive(id, vault, user)
		checkDavPublication(t, err)
		if r.Listed != listed {
			t.Fatal("unexpected archive state")
		}
		verify("archive toggle", listed, false)
		checkDavPublication(t, index.IndexNote(&visible))
		index.RefreshContacts(id, hidden.ID)
		checkDavPublication(t, index.IndexNote(&private))
		verify("delayed publication", listed, false)
	}
	for _, listed := range []bool{false, true} {
		r, err := contacts.UpdateContact(id, vault, user, dto.UpdateContactRequest{Listed: &listed, FirstName: "John", MiddleName: "Clover"})
		checkDavPublication(t, err)
		if r.Listed != listed {
			t.Fatal("unexpected profile state")
		}
		verify("profile", listed, false)
	}
}

func TestSearchInterruptedNoteUpgrade(t *testing.T) {
	move, id, vault, _, user := setupContactMoveTest(t)
	db := move.db
	note := models.Note{ContactID: id, VaultID: vault, Body: "Cypress"}
	checkDavPublication(t, db.Create(&note).Error)
	path := t.TempDir() + "/upgrade"
	reads := 0
	checkDavPublication(t, db.Callback().Query().Before("gorm:query").Register("search:notes", func(tx *gorm.DB) {
		if tx.Statement.Table == "notes" {
			reads++
			if reads == 1 {
				tx.AddError(errors.New("interrupted note scan"))
			}
		}
	}))
	for pass := range 3 {
		engine := openSearchIndex(t, path)
		index := NewSearchServiceWithDB(db, engine)
		done, err := engine.HasStructuredNames()
		checkDavPublication(t, err)
		t.Logf("startup %d note scans=%d confirmed=%t", pass, reads, done)
		if reads != min(pass+1, 2) || done != (pass != 0) {
			t.Errorf("incorrect upgrade acknowledgement")
		}
		hits, err := index.Search(vault, "Cypress", 1, 1)
		checkDavPublication(t, err)
		if hits.Total != min(pass, 1) {
			t.Errorf("notes after startup=%d", hits.Total)
		}
		if pass == 2 {
			checkSearchCount(t, index, vault, user, "Cypress", 1)
		}
		checkDavPublication(t, engine.Close())
	}
}

func TestSearchVisibleNoteBatches(t *testing.T) {
	move, id, vault, other, user := setupContactMoveTest(t)
	db := move.db
	hidden, err := createExternalRelationshipContact(db, vault, "Unlisted")
	checkDavPublication(t, err)
	notes := make([]models.Note, 205)
	for i := range notes {
		c := id
		if i%2 == 1 {
			c = hidden.ID
		}
		notes[i] = models.Note{ContactID: c, VaultID: vault, Body: "Redwood"}
	}
	checkDavPublication(t, db.CreateInBatches(notes, 40).Error)
	path := t.TempDir() + "/notes"
	e := openSearchIndex(t, path)
	for _, n := range notes {
		checkDavPublication(t, e.IndexNote(fmt.Sprint(n.ID), vault, n.ContactID, "", n.Body))
	}
	checkDavPublication(t, e.Close())
	scans := 0
	checkDavPublication(t, db.Callback().Query().After("gorm:query").Register("visibility:cursor", func(tx *gorm.DB) {
		if tx.Statement.Table == "notes" && tx.Error != nil {
			t.Logf("scan=%d query=%s error=%v", scans, tx.Statement.SQL.String(), tx.Error)
		}
	}))
	checkDavPublication(t, db.Callback().Query().Before("gorm:query").Register("visibility:batches", func(tx *gorm.DB) {
		if tx.Statement.Table == "notes" && tx.Statement.Joins != nil {
			scans++
			if scans == 2 {
				tx.AddError(errors.New("second note page failure"))
			}
		}
	}))
	for pass := range 3 {
		e = openSearchIndex(t, path)
		index := NewSearchServiceWithDB(db, e)
		ready, err := e.HasStructuredNames()
		checkDavPublication(t, err)
		t.Logf("pass=%d scans=%d marked=%t", pass, scans, ready)
		if ready != (pass > 0) || scans != []int{2, 5, 5}[pass] {
			t.Fatal("incorrect marker or rescanning")
		}
		if pass == 2 {
			checkDavPublication(t, db.Callback().Query().Remove("visibility:batches"))
			for step := range 2 {
				if step == 1 {
					c, n, err := index.RebuildIndex(db)
					checkDavPublication(t, err)
					if c != 1 || n != 103 {
						t.Fatalf("rebuilt %d %d", c, n)
					}
				}
				seen := map[string]bool{}
				for page := 1; page <= 8; page++ {
					found, err := index.SearchForUser(vault, user, "Redwood", page, 17)
					checkDavPublication(t, err)
					if found.Total != 103 || len(found.Contacts) != 0 || len(found.Notes) != max(0, min(17, 103-(page-1)*17)) {
						t.Fatalf("page %d count=%d total=%d", page, len(found.Notes), found.Total)
					}
					for _, n := range found.Notes {
						if seen[n.ID] || n.ContactID != id {
							t.Fatalf("bad result %+v", n)
						}
						seen[n.ID] = true
					}
				}
				if len(seen) != 103 {
					t.Fatal("missing notes")
				}
				raw, err := index.Search(vault, "Redwood", 1, 205)
				checkDavPublication(t, err)
				if raw.Total != 103 {
					t.Fatalf("hidden notes remain %d", raw.Total)
				}
				checkSearchCount(t, index, other, user, "Redwood", 0)
				t.Logf("step=%d eligible=%d unique=%d hidden=0 other vault=0", step, raw.Total, len(seen))
			}
		}
		checkDavPublication(t, e.Close())
	}
}

func TestArchiveSearchAfterResponseFailure(t *testing.T) {
	for _, table := range []string{"contacts", "users"} {
		t.Run(table, func(t *testing.T) {
			move, id, vault, other, user := setupContactMoveTest(t)
			db := move.db
			check := func(err error) { t.Helper(); checkDavPublication(t, err) }
			contacts := NewContactService(db)
			introducer, err := contacts.CreateContact(vault, user, dto.CreateContactRequest{FirstName: "Willow"})
			check(err)
			check(db.Model(&models.Contact{}).Where("id = ?", id).Updates(map[string]any{"first_name": "Clover", "first_met_through_contact_id": introducer.ID}).Error)
			note := models.Note{VaultID: vault, ContactID: id, Body: "Clover"}
			check(db.Create(&note).Error)
			path := t.TempDir() + "/archive"
			engine := openSearchIndex(t, path)
			defer func() { check(engine.Close()) }()
			index := NewSearchServiceWithDB(db, engine)
			contacts.SetSearchService(index)
			checkSearchCount(t, index, vault, user, "Clover", 2)
			for _, listed := range []bool{false, true} {
				if listed {
					// Start the restore with an actually unindexed contact, as after
					// a successful archive. Stale hits must not mask a missed refresh.
					_, _, err := index.RebuildIndex(db)
					check(err)
					checkSearchCount(t, index, vault, user, "Clover", 0)
				}
				fault := errors.New("archive response read failed")
				fired := 0
				check(db.Callback().Query().Before("gorm:query").Register("archive:response", func(tx *gorm.DB) {
					if tx.Statement.Table == table && (table == "users" || tx.Statement.Preloads["FirstMetThrough"] != nil) {
						fired++
						tx.AddError(fault)
					}
				}))
				_, err := contacts.ToggleArchive(id, vault, user)
				check(db.Callback().Query().Remove("archive:response"))
				if !errors.Is(err, fault) || fired != 1 {
					t.Fatalf("response error=%v injections=%d", err, fired)
				}
				var stored models.Contact
				check(db.First(&stored, "id=?", id).Error)
				if stored.Listed != listed {
					t.Fatal("toggle did not commit")
				}
				want := 0
				if listed {
					want = 2
				}
				for _, stage := range []string{"committed", "reopened"} {
					if stage == "reopened" {
						check(engine.Close())
						engine = openSearchIndex(t, path)
						index = NewSearchServiceWithDB(db, engine)
						contacts.SetSearchService(index)
					}
					checkSearchCount(t, index, vault, user, "Clover", want)
					checkSearchCount(t, index, other, user, "Clover", 0)
					hits, err := index.SearchForUser(vault, user, "Clover", 1, 10)
					check(err)
					t.Logf("%s listed=%t contacts=%d notes=%d", stage, stored.Listed, len(hits.Contacts), len(hits.Notes))
					if listed && (len(hits.Contacts) != 1 || hits.Contacts[0].ID != id || len(hits.Notes) != 1 || hits.Notes[0].ID != fmt.Sprint(note.ID)) {
						t.Error("restored documents missing or duplicated")
					}
				}
			}
			_, err = contacts.UpdateContact(id, vault, user, dto.UpdateContactRequest{FirstName: "Juniper", ChangedFields: &[]string{"first_name"}})
			check(err)
			checkSearchCount(t, index, vault, user, "Clover", 1)
			checkSearchCount(t, index, vault, user, "Juniper", 1)
		})
	}
}

func TestSearchPublicationRecovery(t *testing.T) {
	for _, op := range []string{"Monica", "CSV", "contact", "create note", "update note", "import note"} {
		for _, restart := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/restart=%t", op, restart), func(t *testing.T) {
				move, id, vault, other, user := setupContactMoveTest(t)
				db := move.db
				path := t.TempDir() + "/publication"
				engine := openSearchIndex(t, path)
				defer func() { engine.Close() }()
				index := NewSearchServiceWithDB(db, engine)
				contacts := NewContactService(db)
				contacts.SetSearchService(index)
				notes := NewNoteService(db)
				notes.SetSearchService(index)
				importer := NewMonicaImportService(db, "")
				importer.SetSearchService(index)
				contactPublication := op == "Monica" || op == "CSV" || op == "contact"
				var noteID uint
				if op == "update note" {
					n, err := notes.Create(id, vault, user, dto.CreateNoteRequest{Body: "Cypress"})
					checkDavPublication(t, err)
					noteID = n.ID
					checkSearchCount(t, index, vault, user, "Cypress", 1)
				}
				// Fail only the post-commit read, leaving both the business
				// transaction and the subsequent search snapshot intact.
				failures := 0
				checkDavPublication(t, db.Callback().Query().After("gorm:query").Register("search:publish", func(tx *gorm.DB) {
					if _, ok := tx.Statement.ConnPool.(*sql.Tx); ok || failures > 0 && !restart {
						return
					}
					switch tx.Statement.Dest.(type) {
					case *[]models.Contact:
						if !contactPublication {
							return
						}
					case *models.Note:
						if contactPublication {
							return
						}
					default:
						return
					}
					failures++
					tx.AddError(errors.New("publication read unavailable"))
				}))
				data := []byte(`{"version":"1.0-preview.1","account":{"data":[{"type":"contacts","values":[{"uuid":"orchard","properties":{"first_name":"Magnolia"},"data":[]}]}]}}`)
				term := "Magnolia"
				switch op {
				case "Monica", "import note":
					if op == "import note" {
						term = "Orchid"
						data = []byte(`{"version":"1.0-preview.1","account":{"data":[{"type":"contacts","values":[{"uuid":"orchard","properties":{"first_name":"Magnolia"},"data":[
							{"type":"notes","values":[{"uuid":"petal","properties":{"body":"Orchid"}}]},
							{"type":"reminders","values":[{"uuid":"bloom","properties":{"title":"Plant","description":"Iris","initial_date":"2099-01-01"}}]},
							{"type":"conversations","values":[{"uuid":"garden","properties":{"messages":[{"properties":{"content":"Peony"}}]}}]}
						]}]}]}}`)
					}
					r, err := importer.Import(vault, user, data)
					checkDavPublication(t, err)
					if len(r.Errors) > 0 || r.ImportedContacts != 1 || op == "import note" && (r.ImportedNotes != 3 || r.ImportedReminders != 1) {
						t.Fatalf("import %+v", r)
					}
				case "CSV":
					csv := NewCSVImportService(db)
					csv.SetSearchService(index)
					_, err := csv.Import(vault, user, []byte("first_name\nMagnolia\n"), defaultMapping())
					checkDavPublication(t, err)
				case "contact":
					_, err := contacts.CreateContact(vault, user, dto.CreateContactRequest{FirstName: term})
					checkDavPublication(t, err)
				case "create note":
					_, err := notes.Create(id, vault, user, dto.CreateNoteRequest{Body: term})
					checkDavPublication(t, err)
				case "update note":
					_, err := notes.Update(noteID, id, vault, dto.UpdateNoteRequest{Body: term})
					checkDavPublication(t, err)
				}
				checkDavPublication(t, db.Callback().Query().Remove("search:publish"))
				marked, err := engine.HasStructuredNames()
				checkDavPublication(t, err)
				t.Logf("failed reads=%d index confirmed=%t", failures, marked)
				if failures == 0 || marked == restart {
					t.Error("index confirmation does not reflect publication outcome")
				}
				if op == "Monica" {
					r, err := importer.Import(vault, user, data)
					checkDavPublication(t, err)
					if r.ImportedContacts != 0 || r.SkippedCount != 1 || len(r.Errors) != 0 {
						t.Fatalf("repeat %+v", r)
					}
				}
				if contactPublication {
					calendarRowCount(t, db.Where("vault_id=? AND first_name=?", vault, term), &models.Contact{}, 1)
				} else {
					calendarRowCount(t, db.Where("vault_id=? AND body=?", vault, term), &models.Note{}, 1)
				}
				if restart {
					checkDavPublication(t, engine.Close())
					engine = openSearchIndex(t, path)
					index = NewSearchServiceWithDB(db, engine)
					if ok, err := engine.HasStructuredNames(); err != nil || !ok {
						t.Fatalf("index still unconfirmed: %v", err)
					}
				}
				if op == "import note" {
					for _, extra := range []string{"Iris", "Peony"} {
						checkSearchCount(t, index, vault, user, extra, 1)
						checkSearchCount(t, index, other, user, extra, 0)
					}
				}
				checkSearchCount(t, index, vault, user, term, 1)
				checkSearchCount(t, index, other, user, term, 0)
				checkSearchCount(t, index, vault, user, "Cypress", 0)
			})
		}
	}
}

func TestSearchMergeNoteReadRecovery(t *testing.T) {
	f := setupContactMergeContent(t)
	engine := &contentMergeSearchRecorder{}
	db := f.svc.db
	f.svc.SetSearchService(NewSearchServiceWithDB(db, engine))
	request := reviewedContactMerge(t, f.svc, f.vault, f.user, f.target, f.source)
	failed := false
	checkDavPublication(t, db.Callback().Query().After("gorm:query").Register("merge:note_publication", func(tx *gorm.DB) {
		if _, inTx := tx.Statement.ConnPool.(*sql.Tx); inTx || failed {
			return
		}
		if _, ok := tx.Statement.Dest.(*[]models.Note); ok {
			failed = true
			tx.AddError(errors.New("index note list unavailable"))
		}
	}))
	_, err := f.svc.MergeContacts(f.vault, f.user, request)
	checkDavPublication(t, err)
	checkDavPublication(t, db.Callback().Query().Remove("merge:note_publication"))
	if !failed || len(engine.notes) != 1 || engine.notes[0].ContactID != f.owner || engine.notes[0].Body != strings.ReplaceAll(f.body, f.source, f.target) {
		t.Errorf("merge read interrupted=%t updated notes=%d", failed, len(engine.notes))
	}
}
